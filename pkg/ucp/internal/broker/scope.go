// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

var (
	awsAccountPattern = regexp.MustCompile(`^\d{12}$`)
	awsRegionPattern  = regexp.MustCompile(`^[a-z0-9-]+$`)
)

type awsScope struct {
	account string
	region  string
}

// environmentProviders is the subset of Applications.Core and Radius.Core
// environment properties the broker reads. Applications.Core stores a scope
// ID; Radius.Core stores its parts. Applications.Core stores its Kubernetes
// namespace under compute; Radius.Core under providers.
type environmentProviders struct {
	Properties struct {
		Compute struct {
			Kubernetes *struct {
				Namespace    string `json:"namespace"`
				NamespaceUID string `json:"namespaceUid"`
			} `json:"kubernetes"`
		} `json:"compute"`
		Providers struct {
			Kubernetes *struct {
				Namespace    string `json:"namespace"`
				NamespaceUID string `json:"namespaceUid"`
			} `json:"kubernetes"`
			AWS *struct {
				Scope     string `json:"scope"`
				AccountID string `json:"accountId"`
				Region    string `json:"region"`
			} `json:"aws"`
			Azure *struct{} `json:"azure"`
		} `json:"providers"`
	} `json:"properties"`
}

// parseAWSTarget returns the scope of resourceID and whether it names a
// resource in the AWS plane.
func parseAWSTarget(resourceID string) (awsScope, bool) {
	id, err := resources.ParseResource(resourceID)
	if err != nil || !id.IsUCPQualified() {
		return awsScope{}, false
	}
	segments := id.ScopeSegments()
	if len(segments) == 0 || !execution.SameID(segments[0].Type, "aws") {
		return awsScope{}, false
	}
	return awsScope{account: id.FindScope("accounts"), region: id.FindScope("regions")}, true
}

// awsScope returns the account the issued principal must be in and the region
// to issue for. The account is the environment's. An AWS target may be in any
// account or region the registered credential can reach, and the token is
// issued for the target's region. A delete-only record cleans up resources a
// source created, which UCP already bound to their inventoried targets. Its
// environment may have been deleted since, so when the environment or its AWS
// provider is gone the AWS target's own account is used instead.
func (b *Broker) awsScope(ctx context.Context, approval execution.Approval, resourceID string) (awsScope, error) {
	target, isAWS := parseAWSTarget(resourceID)
	scope, err := b.environmentAWSScope(ctx, approval.Environment)
	if isAWS && approval.DeleteOnly && (errors.Is(err, &database.ErrNotFound{}) || errors.Is(err, errNoAWSProvider)) {
		scope, err = target, nil
	}
	if err != nil {
		return awsScope{}, err
	}
	if isAWS {
		scope.region = target.region
	}
	if !awsAccountPattern.MatchString(scope.account) || !awsRegionPattern.MatchString(scope.region) {
		return awsScope{}, errors.New("AWS scope has an invalid account or region")
	}
	return scope, nil
}

var errNoAWSProvider = errors.New("environment has no AWS provider")

// environmentAWSScope returns the account and region of the environment's AWS provider.
func (b *Broker) environmentAWSScope(ctx context.Context, environmentID string) (awsScope, error) {
	providers, err := b.environmentProviders(ctx, environmentID)
	if err != nil {
		return awsScope{}, err
	}
	aws := providers.Properties.Providers.AWS
	if aws == nil {
		return awsScope{}, errNoAWSProvider
	}
	if aws.Scope != "" {
		return parseAWSScope(aws.Scope)
	}
	return awsScope{account: aws.AccountID, region: aws.Region}, nil
}

func parseAWSScope(scope string) (awsScope, error) {
	id, err := resources.ParseScope(scope)
	if err != nil {
		return awsScope{}, fmt.Errorf("parse AWS scope: %w", err)
	}
	if !id.IsUCPQualified() || !execution.SameID(id.PlaneNamespace(), "aws/aws") {
		return awsScope{}, errors.New("AWS scope is outside the AWS plane")
	}
	return awsScope{account: id.FindScope("accounts"), region: id.FindScope("regions")}, nil
}

// checkAzureProvider requires the record's environment to have an Azure
// provider, so the registered Azure credential belongs to it. It does not limit
// the target's subscription or resource group: the token carries the registered
// identity's permissions, and Azure decides what it can reach. An environment
// that is not saved yet passes only when record's own deployment writes it
// with an Azure provider, which UCP checked when it approved that write. The
// deployment's own operation passes when the deployment names at most one
// environment and plans no cloud work, whatever that environment declares:
// under it the engine reads only its providerConfig scope's subscription and
// resource group, the lookup UCP already made with this credential to
// preflight it. A resource's work, such as a recipe's, deploys with the
// credential, so its environment must declare Azure.
func (b *Broker) checkAzureProvider(ctx context.Context, read *execution.OperationRead, approval execution.Approval) error {
	record := read.Record.Approval
	if !record.Direct && read.Operation != nil && execution.SameID(read.Operation.Approval.Action, execution.NestedDeploymentAction) &&
		len(record.EnvironmentIDs()) <= 1 && !plansCloudWork(record) {
		return nil
	}
	providers, err := b.environmentProviders(ctx, approval.Environment)
	if errors.Is(err, &database.ErrNotFound{}) && execution.ContainsID(record.PlannedAzureEnvironments, approval.Environment) {
		return nil
	}
	if err != nil {
		return err
	}
	if providers.Properties.Providers.Azure == nil {
		return errors.New("environment has no Azure provider")
	}
	return nil
}

// plansCloudWork reports whether record approves an action on an AWS or Azure
// resource. Credential use on a cloud plane is a catalog permission, not cloud
// work, as the planner classifies it. Targets carry no action and derive from
// the bounds, so the bounds and routes decide.
func plansCloudWork(record execution.Approval) bool {
	cloudWork := func(p execution.ActionTarget) bool {
		return isCloudTarget(p.Target) && !execution.IsCredentialUse(p.Action)
	}
	return slices.ContainsFunc(record.Bounds, cloudWork) || slices.ContainsFunc(record.Routes, cloudWork)
}

func (b *Broker) environmentProviders(ctx context.Context, environmentID string) (environmentProviders, error) {
	id, err := resources.ParseResource(environmentID)
	if err != nil || !isEnvironmentType(strings.ToLower(id.Type())) {
		return environmentProviders{}, errors.New("record environment is not an environment resource")
	}
	obj, err := b.database.Get(ctx, id.String())
	if errors.Is(err, &database.ErrNotFound{}) {
		return environmentProviders{}, fmt.Errorf("environment not found: %w", err)
	}
	if err != nil {
		return environmentProviders{}, fmt.Errorf("%w: %w", errScopeUnavailable, err)
	}
	// Data is a decoded map; a JSON round trip honors the json tags above.
	raw, err := json.Marshal(obj.Data)
	if err != nil {
		return environmentProviders{}, fmt.Errorf("%w: encode environment: %w", errScopeUnavailable, err)
	}
	var providers environmentProviders
	if err := json.Unmarshal(raw, &providers); err != nil {
		return environmentProviders{}, fmt.Errorf("decode environment providers: %w", err)
	}
	return providers, nil
}

var applicationTypes = []string{"applications.core/applications", "radius.core/applications"}

// resourceReferences is the subset of a Radius resource's properties that
// names its environment and application.
type resourceReferences struct {
	Properties struct {
		Environment string `json:"environment"`
		Application string `json:"application"`
		Status      struct {
			OutputResources []struct {
				ID string `json:"id"`
			} `json:"outputResources"`
		} `json:"status"`
	} `json:"properties"`
}

// scopedApproval returns the record's approval with the environment and
// application whose scope its tokens use. A deployment record carries both, or
// sets of each that workApproval narrows to the grant's work item. A
// direct record carries neither (see execution.ValidateDirect), so they are
// resolved from trusted data: for a PUT or PATCH, the references its bound body
// names, which UCP checked for the initiator when it issued the record, else
// those of the stored target, which its provider admitted when it was written.
// A delete or action uses the stored target's. An application without an
// environment resolves to its stored application's environment, and an
// environment and application that disagree are denied. A direct record whose
// target names no environment is denied. A delete whose application was
// deleted first resolves through its outputs' namespace (see orphanEnvironment).
func (b *Broker) scopedApproval(ctx context.Context, read *execution.OperationRead, work execution.RoutedWork) (execution.Approval, error) {
	approval := read.Record.Approval
	if !approval.Direct {
		return b.workApproval(ctx, read, work)
	}
	if len(approval.Bounds) != 1 {
		return execution.Approval{}, errors.New("direct record is malformed")
	}
	var refs resourceReferences
	stored, err := b.readReferences(ctx, approval.Bounds[0].Target)
	switch {
	case errors.Is(err, &database.ErrNotFound{}):
	case err != nil:
		return execution.Approval{}, err
	default:
		refs = stored
	}
	if work.Input.Method == http.MethodPut || work.Input.Method == http.MethodPatch {
		var body resourceReferences
		if len(work.Input.Body) > 0 {
			if err := json.Unmarshal(work.Input.Body, &body); err != nil {
				return execution.Approval{}, fmt.Errorf("decode direct body: %w", err)
			}
		}
		if body.Properties.Environment != "" || body.Properties.Application != "" || work.Input.Method == http.MethodPut {
			refs = body
		}
	}
	environment, application := refs.Properties.Environment, refs.Properties.Application
	if application != "" {
		id, err := resources.ParseResource(application)
		if err != nil || !slices.Contains(applicationTypes, strings.ToLower(id.Type())) {
			return execution.Approval{}, errors.New("direct target's application is not an application resource")
		}
		owner, err := b.readReferences(ctx, id.String())
		deleted := errors.Is(err, &database.ErrNotFound{})
		switch {
		case deleted && work.Input.Method == http.MethodDelete && environment == "":
			if environment, err = b.orphanEnvironment(ctx, approval.Bounds[0].Target, id.Name(), refs); err != nil {
				return execution.Approval{}, err
			}
		case deleted && work.Input.Method == http.MethodDelete:
			// The stored target names its environment; its application is gone.
		case deleted:
			return execution.Approval{}, fmt.Errorf("direct target's application not found: %w", err)
		case err != nil:
			return execution.Approval{}, err
		case environment == "":
			environment = owner.Properties.Environment
		case !strings.EqualFold(environment, owner.Properties.Environment):
			return execution.Approval{}, errors.New("direct target's application belongs to another environment")
		}
	}
	if environment == "" {
		return execution.Approval{}, errors.New("direct target names no environment")
	}
	approval.Environment, approval.Application = environment, application
	return approval, nil
}

// readReferences reads the environment and application the stored resource id names.
func (b *Broker) readReferences(ctx context.Context, id string) (resourceReferences, error) {
	parsed, err := resources.ParseResource(id)
	if err != nil {
		return resourceReferences{}, fmt.Errorf("invalid resource ID: %w", err)
	}
	obj, err := b.database.Get(ctx, parsed.String())
	if errors.Is(err, &database.ErrNotFound{}) {
		return resourceReferences{}, err
	}
	if err != nil {
		return resourceReferences{}, fmt.Errorf("%w: read %s: %w", errScopeUnavailable, parsed.Type(), err)
	}
	raw, err := json.Marshal(obj.Data)
	if err != nil {
		return resourceReferences{}, fmt.Errorf("%w: encode %s: %w", errScopeUnavailable, parsed.Type(), err)
	}
	var refs resourceReferences
	if err := json.Unmarshal(raw, &refs); err != nil {
		return resourceReferences{}, fmt.Errorf("decode %s: %w", parsed.Type(), err)
	}
	return refs, nil
}

// environmentNamespaceFields are the database fields that hold an
// environment's Kubernetes namespace.
var environmentNamespaceFields = []struct{ resourceType, field string }{
	{"Applications.Core/environments", "properties.compute.kubernetes.namespace"},
	{"Radius.Core/environments", "properties.providers.kubernetes.namespace"},
}

// orphanEnvironment resolves the environment of a direct delete whose
// application was deleted first. The target's provider-written Kubernetes
// outputs must all be in one namespace, and that namespace must be the default
// <environment namespace>-<application> namespace of exactly one environment in
// the plane. Only Applications.* resources qualify: their providers write
// status and never accept it from a client. A target whose application used a
// kubernetesNamespace override cannot be resolved and is denied.
func (b *Broker) orphanEnvironment(ctx context.Context, target, application string, refs resourceReferences) (string, error) {
	unresolved := errors.New("direct target's application was deleted and its environment cannot be resolved")
	id, err := resources.ParseResource(target)
	if err != nil || !strings.HasPrefix(strings.ToLower(id.Type()), "applications.") {
		return "", unresolved
	}
	namespace := ""
	for _, output := range refs.Properties.Status.OutputResources {
		parsed, err := resources.ParseResource(output.ID)
		if err != nil || !parsed.IsUCPQualified() || !strings.EqualFold(parsed.ScopeSegments()[0].Type, "kubernetes") {
			continue
		}
		ns := parsed.FindScope("namespaces")
		if ns == "" || (namespace != "" && ns != namespace) {
			return "", unresolved
		}
		namespace = ns
	}
	envNamespace, ok := strings.CutSuffix(namespace, "-"+application)
	if !ok || envNamespace == "" {
		return "", unresolved
	}
	var owners []string
	for _, claim := range environmentNamespaceFields {
		result, err := b.database.Query(ctx, database.Query{
			RootScope: id.PlaneScope(), ScopeRecursive: true, ResourceType: claim.resourceType,
			Filters: []database.QueryFilter{{Field: claim.field, Value: envNamespace}},
		})
		if err != nil {
			return "", fmt.Errorf("%w: query environments: %w", errScopeUnavailable, err)
		}
		for _, item := range result.Items {
			owners = append(owners, item.ID)
		}
	}
	if len(owners) != 1 {
		return "", unresolved
	}
	return owners[0], nil
}
