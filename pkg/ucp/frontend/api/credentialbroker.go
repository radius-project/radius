// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package api

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	azcred "github.com/radius-project/radius/pkg/azure/credential"
	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	"github.com/radius-project/radius/pkg/ucp"
	sdk_cred "github.com/radius-project/radius/pkg/ucp/credentials"
	"github.com/radius-project/radius/pkg/ucp/internal/broker"
	"github.com/radius-project/radius/pkg/ucp/internal/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
)

// initializeCredentialBroker builds the internal token broker. It is built
// only in enforce mode: off and dryRun bind no execution records for a grant,
// so consumers keep reading registered credentials. A configuration that
// enables no issuer builds no broker, so its paths return 503 rather than
// issuing anything.
func (s *Service) initializeCredentialBroker(ctx context.Context) error {
	if s.options.Config.Authorization.EffectiveMode() != authz.ModeEnforce {
		return nil
	}
	config := s.options.Config.CredentialBroker
	if config.AWS == nil || config.Azure == nil {
		return errors.New("credentialBroker.aws and credentialBroker.azure must be configured in authorization mode enforce")
	}
	identity, err := dataaccess.NewContextIdentity(s.options.Config.Authorization.Namespace)
	if err != nil {
		return err
	}
	if !config.AWS.Enabled && !config.Azure.Enabled {
		return nil
	}
	if s.options.Config.Identity.AuthMethod != ucp.AuthUCPCredential {
		return fmt.Errorf("credential broker issuers require identity.authMethod %q", ucp.AuthUCPCredential)
	}

	options := broker.Options{Identity: identity, Now: time.Now}
	if config.AWS.Enabled {
		provider, err := sdk_cred.NewAWSCredentialProvider(s.options.SecretProvider, s.options.UCP, &aztoken.AnonymousCredential{})
		if err != nil {
			return fmt.Errorf("create AWS credential provider: %w", err)
		}
		options.AWS, err = broker.NewSTSIssuer(broker.STSIssuerOptions{Provider: provider})
		if err != nil {
			return err
		}
	}
	if config.Azure.Enabled {
		provider, err := sdk_cred.NewAzureCredentialProvider(s.options.SecretProvider, s.options.UCP, &aztoken.AnonymousCredential{})
		if err != nil {
			return fmt.Errorf("create Azure credential provider: %w", err)
		}
		// An empty token file path uses AZURE_FEDERATED_TOKEN_FILE, which the
		// workload identity webhook sets on the UCP pod.
		options.Azure, err = azcred.NewUCPCredential(azcred.UCPCredentialOptions{Provider: provider})
		if err != nil {
			return err
		}
	}

	options.Database, err = s.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return err
	}
	options.Reader = execution.NewStore(options.Database, time.Now).Reader
	b, err := broker.New(options)
	if err != nil {
		return err
	}
	s.credentialBroker = broker.NewHandler(b)
	return nil
}
