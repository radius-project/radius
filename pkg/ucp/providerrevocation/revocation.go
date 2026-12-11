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

// Package providerrevocation verifies that resource providers have lost their direct store write
// paths before UCP activates enforce. In enforce mode, providers skip the delete fence and rely on
// having no credentials; this package checks the live backend state that makes that true.
package providerrevocation

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	authorizationclient "k8s.io/client-go/kubernetes/typed/authorization/v1"
)

// ErrNotRevoked reports that a provider can still write to a store backend.
var ErrNotRevoked = errors.New("provider store write access is not revoked")

// Check verifies one backend. It returns an error wrapping ErrNotRevoked when a provider can still
// write, and any other error when the backend cannot be verified.
type Check interface {
	Verify(ctx context.Context) error
}

// Gate runs every Check before UCP activates enforce. A check that fails, or that cannot reach
// its backend, blocks activation; callers retry.
type Gate struct {
	checks []Check
}

// NewGate returns a gate over checks. It requires at least one check.
func NewGate(checks ...Check) (*Gate, error) {
	if len(checks) == 0 {
		return nil, errors.New("provider revocation gate requires at least one check")
	}
	for i, check := range checks {
		if check == nil {
			return nil, fmt.Errorf("provider revocation check %d is nil", i)
		}
	}
	return &Gate{checks: checks}, nil
}

// Verify runs every check and joins their errors.
func (g *Gate) Verify(ctx context.Context) error {
	var errs []error
	for _, check := range g.checks {
		if err := check.Verify(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ServiceAccount identifies a provider's Kubernetes service account.
type ServiceAccount struct {
	Namespace string `yaml:"namespace"`
	Name      string `yaml:"name"`
}

// storeWriteVerbs are the verbs that change ucp.dev resources.
var storeWriteVerbs = []string{"create", "update", "patch", "delete", "deletecollection"}

// KubernetesCheck asks the API server's authorizer whether each provider service account can still
// write ucp.dev resources in the store namespace.
type KubernetesCheck struct {
	Reviews         authorizationclient.SubjectAccessReviewInterface
	StoreNamespace  string
	ServiceAccounts []ServiceAccount
}

// Verify implements Check.
func (c *KubernetesCheck) Verify(ctx context.Context) error {
	if c.Reviews == nil || c.StoreNamespace == "" || len(c.ServiceAccounts) == 0 {
		return errors.New("kubernetes provider revocation check is incomplete")
	}
	var errs []error
	for _, account := range c.ServiceAccounts {
		if account.Namespace == "" || account.Name == "" {
			return fmt.Errorf("kubernetes provider revocation check has an incomplete service account %q/%q", account.Namespace, account.Name)
		}
		user := fmt.Sprintf("system:serviceaccount:%s:%s", account.Namespace, account.Name)
		for _, verb := range storeWriteVerbs {
			review, err := c.Reviews.Create(ctx, &authorizationv1.SubjectAccessReview{
				Spec: authorizationv1.SubjectAccessReviewSpec{
					User:   user,
					Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + account.Namespace, "system:authenticated"},
					ResourceAttributes: &authorizationv1.ResourceAttributes{
						Namespace: c.StoreNamespace,
						Verb:      verb,
						Group:     "ucp.dev",
						Resource:  "resources",
					},
				},
			}, metav1.CreateOptions{})
			if err != nil {
				return fmt.Errorf("reviewing %s %s ucp.dev resources: %w", user, verb, err)
			}
			switch {
			case review.Status.Allowed:
				errs = append(errs, fmt.Errorf("%w: %s can %s ucp.dev resources in %s", ErrNotRevoked, user, verb, c.StoreNamespace))
			case !review.Status.Denied && review.Status.EvaluationError != "":
				// An authorizer failed, so a later authorizer might have allowed the write. Only an explicit
				// denial is definitive despite an evaluation error.
				return fmt.Errorf("reviewing %s %s ucp.dev resources: authorizer evaluation failed: %s", user, verb, review.Status.EvaluationError)
			}
		}
	}
	return errors.Join(errs...)
}

// RowQuerier runs a single-row query. *pgx.Conn and *pgxpool.Pool implement it.
type RowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// revocationQuery returns the listed roles that can still log in and those with open sessions.
// A role that does not exist counts as revoked.
const revocationQuery = `SELECT
  coalesce((SELECT array_agg(rolname::text ORDER BY rolname) FROM pg_catalog.pg_roles WHERE rolname = ANY($1) AND rolcanlogin), '{}'),
  coalesce((SELECT array_agg(DISTINCT usename::text) FROM pg_catalog.pg_stat_activity WHERE usename = ANY($1)), '{}')`

// PostgreSQLCheck verifies that provider roles cannot log in and have no open sessions.
type PostgreSQLCheck struct {
	DB    RowQuerier
	Roles []string
}

// Verify implements Check.
func (c *PostgreSQLCheck) Verify(ctx context.Context) error {
	if c.DB == nil || len(c.Roles) == 0 {
		return errors.New("postgresql provider revocation check is incomplete")
	}
	var login, sessions []string
	if err := c.DB.QueryRow(ctx, revocationQuery, c.Roles).Scan(&login, &sessions); err != nil {
		return fmt.Errorf("checking provider PostgreSQL roles: %w", err)
	}
	var errs []error
	for _, role := range login {
		errs = append(errs, fmt.Errorf("%w: PostgreSQL role %s can log in", ErrNotRevoked, role))
	}
	for _, role := range sessions {
		errs = append(errs, fmt.Errorf("%w: PostgreSQL role %s has open sessions", ErrNotRevoked, role))
	}
	return errors.Join(errs...)
}
