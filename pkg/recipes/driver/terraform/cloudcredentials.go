// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package terraform

import (
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/recipes/terraform"
	ucpconfig "github.com/radius-project/radius/pkg/ucp/config"
)

// NewCloudCredentials selects how Terraform recipes authenticate to cloud providers and state
// storage. In off and dryRun modes they keep reading registered UCP credentials. In enforce mode
// they use AWS and Kubernetes tokens the UCP credential broker issues for the held operation, and
// startup fails if the broker origin is not configured.
func NewCloudCredentials(ucp *ucpconfig.UCPOptions, authorization authz.Options) (terraform.CloudCredentials, error) {
	mode := authorization.EffectiveMode()
	if mode != authz.ModeEnforce {
		return terraform.CloudCredentials{Mode: mode}, nil
	}
	client, err := ucpconfig.NewCredentialBrokerClientFromUCPConfig(ucp, authorization)
	if err != nil {
		return terraform.CloudCredentials{}, err
	}
	return terraform.CloudCredentials{Mode: mode, Broker: client, Kubernetes: client}, nil
}
