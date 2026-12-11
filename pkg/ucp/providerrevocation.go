/*
Copyright 2026 The Radius Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package ucp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/ucp/providerrevocation"
	"k8s.io/client-go/kubernetes"
	authorizationclient "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/client-go/rest"
)

// ProviderRevocationConfig names the provider write paths that must be revoked before enforce.
// Providers skip the delete fence outside enforce because they hold no store credentials there;
// UCP checks the live backends, not a timer, before it trusts that.
type ProviderRevocationConfig struct {
	// Kubernetes checks provider service accounts against ucp.dev resources.
	Kubernetes *KubernetesProviderRevocation `yaml:"kubernetes,omitempty"`

	// PostgreSQL checks provider database roles. It is required when any store is PostgreSQL.
	PostgreSQL *PostgreSQLProviderRevocation `yaml:"postgresql,omitempty"`
}

// KubernetesProviderRevocation lists the provider service accounts to review.
type KubernetesProviderRevocation struct {
	// StoreNamespace is the namespace holding ucp.dev resources.
	StoreNamespace string `yaml:"storeNamespace"`

	// ServiceAccounts are the provider service accounts that must not write the store.
	ServiceAccounts []providerrevocation.ServiceAccount `yaml:"serviceAccounts"`
}

// PostgreSQLProviderRevocation lists the provider roles that must not log in.
type PostgreSQLProviderRevocation struct {
	Roles []string `yaml:"roles"`
}

func (c ProviderRevocationConfig) isZero() bool {
	return c.Kubernetes == nil && c.PostgreSQL == nil
}

func usesPostgreSQL(config *Config) bool {
	if config.Database.Provider == databaseprovider.TypePostgreSQL {
		return true
	}
	for _, backend := range config.DataAccess.Backends {
		if backend.Database.Provider == databaseprovider.TypePostgreSQL {
			return true
		}
	}
	return false
}

// databaseUser returns the user name in a PostgreSQL URL without expanding its password.
func databaseUser(url string) string {
	_, rest, ok := strings.Cut(url, "://")
	if !ok {
		return ""
	}
	userinfo, _, ok := strings.Cut(rest, "@")
	if !ok {
		return ""
	}
	user, _, _ := strings.Cut(userinfo, ":")
	return user
}

// ValidateProviderRevocation checks that the revocation checks cover every store backend.
func ValidateProviderRevocation(config *Config) error {
	if config == nil {
		return errors.New("provider revocation requires configuration")
	}
	revocation := config.ProviderRevocation
	// DryRun keeps the providers' own store paths, so only enforce revokes them.
	if mode := config.Authorization.EffectiveMode(); mode != authz.ModeEnforce {
		if !revocation.isZero() {
			return fmt.Errorf("providerRevocation must not be set in %s mode", mode)
		}
		return nil
	}

	kube := revocation.Kubernetes
	if kube == nil {
		return errors.New("providerRevocation.kubernetes is required in enforce mode")
	}
	if kube.StoreNamespace == "" {
		return errors.New("providerRevocation.kubernetes.storeNamespace is required")
	}
	if len(kube.ServiceAccounts) == 0 {
		return errors.New("providerRevocation.kubernetes.serviceAccounts must not be empty")
	}
	seen := map[providerrevocation.ServiceAccount]bool{}
	for i, account := range kube.ServiceAccounts {
		switch {
		case account.Namespace == "" || account.Name == "":
			return fmt.Errorf("providerRevocation.kubernetes.serviceAccounts[%d] needs a namespace and a name", i)
		case seen[account]:
			return fmt.Errorf("providerRevocation.kubernetes.serviceAccounts[%d] is a duplicate", i)
		}
		seen[account] = true
	}

	postgres := revocation.PostgreSQL
	switch {
	case usesPostgreSQL(config) && postgres == nil:
		return errors.New("providerRevocation.postgresql is required when a store uses PostgreSQL")
	case postgres == nil:
		return nil
	case config.Database.Provider != databaseprovider.TypePostgreSQL || config.Database.PostgreSQL.URL == "":
		return errors.New("providerRevocation.postgresql requires UCP's own databaseProvider to be PostgreSQL")
	case len(postgres.Roles) == 0:
		return errors.New("providerRevocation.postgresql.roles must not be empty")
	}
	ucpRole := databaseUser(config.Database.PostgreSQL.URL)
	for i, role := range postgres.Roles {
		switch {
		case role == "":
			return fmt.Errorf("providerRevocation.postgresql.roles[%d] is empty", i)
		case role == ucpRole:
			return fmt.Errorf("providerRevocation.postgresql.roles[%d] is UCP's own role", i)
		case slices.Index(postgres.Roles, role) != i:
			return fmt.Errorf("providerRevocation.postgresql.roles[%d] is a duplicate", i)
		}
	}
	return nil
}

// NewProviderRevocationGate builds the gate UCP passes enforce activation through. reviews runs
// the Kubernetes check as UCP; db is UCP's own PostgreSQL connection, required only when the
// configuration has a PostgreSQL check.
func NewProviderRevocationGate(config *Config, reviews authorizationclient.SubjectAccessReviewInterface, db providerrevocation.RowQuerier) (*providerrevocation.Gate, error) {
	if err := ValidateProviderRevocation(config); err != nil {
		return nil, err
	}
	revocation := config.ProviderRevocation
	if revocation.Kubernetes == nil {
		return nil, errors.New("provider revocation is configured only in enforce mode")
	}
	if reviews == nil {
		return nil, errors.New("provider revocation requires a SubjectAccessReview client")
	}
	checks := []providerrevocation.Check{&providerrevocation.KubernetesCheck{
		Reviews:         reviews,
		StoreNamespace:  revocation.Kubernetes.StoreNamespace,
		ServiceAccounts: revocation.Kubernetes.ServiceAccounts,
	}}
	if revocation.PostgreSQL != nil {
		if db == nil {
			return nil, errors.New("provider revocation requires UCP's PostgreSQL connection")
		}
		checks = append(checks, &providerrevocation.PostgreSQLCheck{DB: db, Roles: revocation.PostgreSQL.Roles})
	}
	return providerrevocation.NewGate(checks...)
}

// OpenProviderRevocationGate creates the clients the gate needs from UCP's own credentials. The
// clients live as long as the gate.
func OpenProviderRevocationGate(ctx context.Context, config *Config, restConfig *rest.Config) (*providerrevocation.Gate, error) {
	if restConfig == nil {
		return nil, errors.New("provider revocation requires a Kubernetes client configuration")
	}
	if err := ValidateProviderRevocation(config); err != nil {
		return nil, err
	}
	client, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("creating the provider revocation Kubernetes client: %w", err)
	}
	var db providerrevocation.RowQuerier
	if config.ProviderRevocation.PostgreSQL != nil {
		url, err := databaseprovider.ExpandURL(config.Database.PostgreSQL.URL)
		if err != nil {
			return nil, fmt.Errorf("provider revocation database URL: %w", err)
		}
		// pgxpool connects lazily; an unreachable database fails the check, not startup.
		pool, err := pgxpool.New(ctx, url)
		if err != nil {
			return nil, fmt.Errorf("creating the provider revocation PostgreSQL pool: %w", err)
		}
		db = pool
	}
	return NewProviderRevocationGate(config, client.AuthorizationV1().SubjectAccessReviews(), db)
}
