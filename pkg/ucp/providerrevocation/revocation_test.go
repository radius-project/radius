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

package providerrevocation

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

type checkFunc func(context.Context) error

func (f checkFunc) Verify(ctx context.Context) error { return f(ctx) }

func TestGateVerifiesEveryCheck(t *testing.T) {
	_, err := NewGate()
	require.Error(t, err, "a gate requires checks")
	_, err = NewGate(nil)
	require.Error(t, err, "a gate requires non-nil checks")

	pass := checkFunc(func(context.Context) error { return nil })
	fail := checkFunc(func(context.Context) error {
		return errors.Join(ErrNotRevoked, errors.New("applications_rp can log in"))
	})
	backendDown := checkFunc(func(context.Context) error { return errors.New("connection refused") })

	gate, err := NewGate(pass, fail, backendDown)
	require.NoError(t, err)
	err = gate.Verify(t.Context())
	require.ErrorIs(t, err, ErrNotRevoked)
	require.ErrorContains(t, err, "applications_rp can log in")
	require.ErrorContains(t, err, "connection refused", "an unverifiable backend must not count as revoked")

	gate, err = NewGate(pass, pass)
	require.NoError(t, err)
	require.NoError(t, gate.Verify(t.Context()))
}

// requireFailure asserts whether err wraps ErrNotRevoked, since an unverifiable
// backend must fail without counting as a revocation result, and its message.
func requireFailure(t *testing.T, err error, notRevoked bool, contains ...string) {
	t.Helper()
	if notRevoked {
		require.ErrorIs(t, err, ErrNotRevoked)
	} else {
		require.NotErrorIs(t, err, ErrNotRevoked)
	}
	for _, s := range contains {
		require.ErrorContains(t, err, s)
	}
}

func TestKubernetesCheck(t *testing.T) {
	accounts := []ServiceAccount{{Namespace: "radius-system", Name: "applications-rp"}, {Namespace: "radius-system", Name: "dynamic-rp"}}
	newCheck := func(allowed func(authorizationv1.SubjectAccessReviewSpec) bool, failWith error, status ...authorizationv1.SubjectAccessReviewStatus) (*KubernetesCheck, *[]authorizationv1.SubjectAccessReviewSpec) {
		client := fake.NewClientset()
		seen := []authorizationv1.SubjectAccessReviewSpec{}
		client.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if failWith != nil {
				return true, nil, failWith
			}
			review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).DeepCopy()
			seen = append(seen, review.Spec)
			if len(status) > 0 {
				review.Status = status[0]
			} else {
				review.Status.Allowed = allowed(review.Spec)
			}
			return true, review, nil
		})
		return &KubernetesCheck{Reviews: client.AuthorizationV1().SubjectAccessReviews(), StoreNamespace: "radius-system", ServiceAccounts: accounts}, &seen
	}

	t.Run("revoked", func(t *testing.T) {
		check, seen := newCheck(func(authorizationv1.SubjectAccessReviewSpec) bool { return false }, nil)
		require.NoError(t, check.Verify(t.Context()))

		verbs := map[string][]string{}
		for _, spec := range *seen {
			require.Equal(t, []string{"system:serviceaccounts", "system:serviceaccounts:radius-system", "system:authenticated"}, spec.Groups)
			require.Equal(t, "ucp.dev", spec.ResourceAttributes.Group)
			require.Equal(t, "resources", spec.ResourceAttributes.Resource)
			require.Equal(t, "radius-system", spec.ResourceAttributes.Namespace)
			verbs[spec.User] = append(verbs[spec.User], spec.ResourceAttributes.Verb)
		}
		writes := []string{"create", "update", "patch", "delete", "deletecollection"}
		require.Equal(t, map[string][]string{
			"system:serviceaccount:radius-system:applications-rp": writes,
			"system:serviceaccount:radius-system:dynamic-rp":      writes,
		}, verbs)
	})

	check, _ := newCheck(func(spec authorizationv1.SubjectAccessReviewSpec) bool {
		return spec.User == "system:serviceaccount:radius-system:dynamic-rp" && spec.ResourceAttributes.Verb == "patch"
	}, nil)
	requireFailure(t, check.Verify(t.Context()), true, "dynamic-rp", "patch")

	check, _ = newCheck(nil, errors.New("forbidden"))
	requireFailure(t, check.Verify(t.Context()), false, "forbidden")

	// A failed authorizer leaves the result unknown unless another one denied explicitly.
	check, _ = newCheck(nil, nil, authorizationv1.SubjectAccessReviewStatus{EvaluationError: "webhook unavailable"})
	requireFailure(t, check.Verify(t.Context()), false, "evaluation failed", "webhook unavailable")
	check, _ = newCheck(nil, nil, authorizationv1.SubjectAccessReviewStatus{Denied: true, EvaluationError: "webhook unavailable"})
	require.NoError(t, check.Verify(t.Context()))

	reviews := fake.NewClientset().AuthorizationV1().SubjectAccessReviews()
	for _, check := range []*KubernetesCheck{
		{StoreNamespace: "radius-system", ServiceAccounts: accounts},
		{Reviews: reviews, ServiceAccounts: accounts},
		{Reviews: reviews, StoreNamespace: "radius-system"},
		{Reviews: reviews, StoreNamespace: "radius-system", ServiceAccounts: []ServiceAccount{{Name: "applications-rp"}}},
	} {
		require.ErrorContains(t, check.Verify(t.Context()), "incomplete")
	}
}

// fakeQuerier answers the PostgreSQL check's single row and records its arguments.
type fakeQuerier struct {
	login, sessions []string
	err             error
	args            []any
}

func (q *fakeQuerier) QueryRow(_ context.Context, _ string, args ...any) pgx.Row {
	q.args = args
	return q
}

func (q *fakeQuerier) Scan(dest ...any) error {
	*dest[0].(*[]string), *dest[1].(*[]string) = q.login, q.sessions
	return q.err
}

func TestPostgreSQLCheck(t *testing.T) {
	roles := []string{"applications_rp", "dynamic_rp"}
	for name, test := range map[string]struct {
		db         fakeQuerier
		notRevoked bool
		message    string
	}{
		"revoked":          {},
		"role can log in":  {db: fakeQuerier{login: []string{"dynamic_rp"}}, notRevoked: true, message: "dynamic_rp can log in"},
		"session survives": {db: fakeQuerier{sessions: []string{"applications_rp"}}, notRevoked: true, message: "applications_rp has open sessions"},
		"backend down":     {db: fakeQuerier{err: errors.New("connection refused")}, message: "connection refused"},
	} {
		t.Run(name, func(t *testing.T) {
			db := &test.db
			err := (&PostgreSQLCheck{DB: db, Roles: roles}).Verify(t.Context())
			require.Equal(t, []any{roles}, db.args)
			if test.message == "" {
				require.NoError(t, err)
				return
			}
			requireFailure(t, err, test.notRevoked, test.message)
		})
	}

	require.ErrorContains(t, (&PostgreSQLCheck{Roles: roles}).Verify(t.Context()), "incomplete")
	require.ErrorContains(t, (&PostgreSQLCheck{DB: &fakeQuerier{}}).Verify(t.Context()), "incomplete")
}
