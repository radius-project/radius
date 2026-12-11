// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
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
				Namespace string `json:"namespace"`
			} `json:"kubernetes"`
		} `json:"compute"`
		Providers struct {
			Kubernetes *struct {
				Namespace string `json:"namespace"`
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
// identity's permissions, and Azure decides what it can reach.
func (b *Broker) checkAzureProvider(ctx context.Context, read *execution.OperationRead) error {
	providers, err := b.environmentProviders(ctx, read.Record.Approval.Environment)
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
