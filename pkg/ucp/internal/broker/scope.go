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
// ID; Radius.Core stores its parts.
type environmentProviders struct {
	Properties struct {
		Providers struct {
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
// identity's permissions, and Azure decides what it can reach.
func (b *Broker) checkAzureProvider(ctx context.Context, approval execution.Approval) error {
	providers, err := b.environmentProviders(ctx, approval.Environment)
	if err != nil {
		return err
	}
	if providers.Properties.Providers.Azure == nil {
		return errors.New("environment has no Azure provider")
	}
	return nil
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
// target names no environment is denied.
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
		if errors.Is(err, &database.ErrNotFound{}) {
			return execution.Approval{}, fmt.Errorf("direct target's application not found: %w", err)
		}
		if err != nil {
			return execution.Approval{}, err
		}
		switch {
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
