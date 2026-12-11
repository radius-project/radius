// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package ucp

import (
	"testing"

	"github.com/stretchr/testify/require"
)

const backendsConfig = `
authorization:
  mode: enforce
  namespace: radius-system
routing:
  componentOwners:
    - component: applications-rp.radius-system.svc
      namespaces: [Applications.Core]
    - component: dynamic-rp.radius-system.svc
      namespaces: [Radius.Compute]
dataAccess:
  backends:
    - component: applications-rp.radius-system.svc
      databaseProvider:
        provider: postgresql
        postgresql:
          url: postgresql://applications_rp:${APPLICATIONS_RP_POSTGRES_PASSWORD}@database:5432/applications_rp
    - component: dynamic-rp.radius-system.svc
      databaseProvider:
        provider: apiserver
        apiserver:
          context: ""
          namespace: radius-system
`

func TestValidateDataAccessBackends(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*Config)
		want string
	}{
		"valid":                             {func(*Config) {}, ""},
		"UCP cannot be a component backend": {func(c *Config) { c.DataAccess.Backends[0].Component = "ucp.radius-system.svc" }, "UCP"},
		"unverified identity":               {func(c *Config) { c.DataAccess.Backends[0].Component = "attacker.radius-system.svc" }, "verified"},
		"other namespace":                   {func(c *Config) { c.DataAccess.Backends[0].Component = "applications-rp.other.svc" }, "verified"},
		"duplicate":                         {func(c *Config) { c.DataAccess.Backends[1].Component = c.DataAccess.Backends[0].Component }, "duplicate"},
		"component owns nothing":            {func(c *Config) { c.Routing.ComponentOwners = c.Routing.ComponentOwners[:1] }, "owns no resource types"},
		"missing provider":                  {func(c *Config) { c.DataAccess.Backends[0].Database.Provider = "" }, "databaseProvider"},
		"backends in off mode":              {func(c *Config) { c.Authorization.Mode = "off" }, "off"},
		"backends in dryRun mode":           {func(c *Config) { c.Authorization.Mode = "dryRun" }, "dryRun"},
	} {
		t.Run(name, func(t *testing.T) {
			config, err := LoadConfig([]byte(backendsConfig))
			require.NoError(t, err)
			require.Len(t, config.DataAccess.Backends, 2)
			require.Equal(t, "postgresql", string(config.DataAccess.Backends[0].Database.Provider))
			require.Contains(t, config.DataAccess.Backends[0].Database.PostgreSQL.URL, "${APPLICATIONS_RP_POSTGRES_PASSWORD}")
			tc.edit(config)
			if err := ValidateDataAccessBackends(config); tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}
