// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"net/http"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// newTwoEnvironmentFixture is a remote-target fixture whose environment owns
// namespace team and whose second environment owns team-b; Radius created both.
func newTwoEnvironmentFixture(t *testing.T) *remoteFixture {
	t.Helper()
	tokens := &tokenRequests{objects: []runtime.Object{namespaceObject("team-b", "uid-team-b")}}
	f := newRemoteFixture(t, remoteConfig{tokens: tokens})
	require.NoError(t, f.db.Save(t.Context(), &database.Object{
		Metadata: database.Metadata{ID: secondEnvironmentID}, Data: ownedEnvironment("team-b", "uid-team-b"),
	}))
	return f
}

func (f *remoteFixture) requireBound(t *testing.T, namespace, environment string, bound bool) {
	t.Helper()
	binding, err := f.tokens.client.RbacV1().RoleBindings(namespace).Get(t.Context(), TemplateRoleBinding, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		require.False(t, bound, "%s has no template binding", namespace)
		return
	}
	require.NoError(t, err)
	found := false
	for _, subject := range binding.Subjects {
		found = found || subject.Name == TemplateServiceAccountName(environment)
	}
	require.Equal(t, bound, found, "binding in %s for %s", namespace, environment)
}

// TestKubernetesTokenPerWorkItemEnvironment checks that a deployment naming two
// environments issues each work item a token for its own environment's
// namespace and identity, and never binds one environment's identity in the
// other's namespace.
func TestKubernetesTokenPerWorkItemEnvironment(t *testing.T) {
	environments := []string{environmentID, secondEnvironmentID}
	f := newTwoEnvironmentFixture(t)

	f.useDeployment(t, nil, environments, radiusTarget, http.MethodPut, `{"properties":{"environment":"`+secondEnvironmentID+`"}}`)
	token, err := f.broker.KubernetesToken(f.ctx, f.grant)
	require.NoError(t, err)
	require.Equal(t, "team-b", token.Namespace)
	require.Equal(t, []string{DefaultTemplateNamespace + "/" + TemplateServiceAccountName(secondEnvironmentID)}, f.tokens.names)
	f.requireBound(t, "team-b", secondEnvironmentID, true)
	f.requireBound(t, "team", secondEnvironmentID, false)

	f.useDeployment(t, nil, environments, radiusTarget, http.MethodPut, `{"properties":{"environment":"`+environmentID+`"}}`)
	token, err = f.broker.KubernetesToken(f.ctx, f.grant)
	require.NoError(t, err)
	require.Equal(t, "team", token.Namespace)
	f.requireBound(t, "team", environmentID, true)
	f.requireBound(t, "team-b", environmentID, false)

	t.Run("a work item naming neither environment gets no credential", func(t *testing.T) {
		f := newTwoEnvironmentFixture(t)
		f.useDeployment(t, nil, environments, radiusTarget, http.MethodPut, `{"properties":{}}`)
		requireKubernetesDenied(t, f.brokerFixture, func() int { return len(f.tokens.requests) }, v1.CodeCredentialIssuanceDenied)
	})

	t.Run("a deployment that names no environment gets no credential", func(t *testing.T) {
		f := newTwoEnvironmentFixture(t)
		f.useDeployment(t, nil, nil, radiusTarget, http.MethodPut, `{"properties":{}}`)
		requireKubernetesDenied(t, f.brokerFixture, func() int { return len(f.tokens.requests) }, v1.CodeCredentialIssuanceDenied)
	})
}

// TestKubernetesTokenNewEnvironmentBesideExisting is the acceptance case of a
// template that creates environment B, and an application in it, while it
// references environment A, which already exists. By the time a step depends on B, B's record
// and the namespace Radius created for it exist, so B's work is issued a token
// for B's namespace under B's lazily created identity, and A is untouched.
func TestKubernetesTokenNewEnvironmentBesideExisting(t *testing.T) {
	f := newTwoEnvironmentFixture(t)
	_, err := f.tokens.client.CoreV1().ServiceAccounts(DefaultTemplateNamespace).Get(t.Context(), TemplateServiceAccountName(secondEnvironmentID), metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "B has no identity before its first token")

	f.useDeployment(t, []string{secondApplicationID}, []string{environmentID, secondEnvironmentID}, radiusTarget, http.MethodPut,
		`{"properties":{"environment":"`+secondEnvironmentID+`","application":"`+secondApplicationID+`"}}`)
	token, err := f.broker.KubernetesToken(f.ctx, f.grant)
	require.NoError(t, err)
	require.Equal(t, "team-b", token.Namespace)
	_, err = f.tokens.client.CoreV1().ServiceAccounts(DefaultTemplateNamespace).Get(t.Context(), TemplateServiceAccountName(secondEnvironmentID), metav1.GetOptions{})
	require.NoError(t, err, "B's identity is created on its first token")
	f.requireBound(t, "team-b", secondEnvironmentID, true)
	f.requireBound(t, "team", secondEnvironmentID, false)
	f.requireBound(t, "team", environmentID, false)
}
