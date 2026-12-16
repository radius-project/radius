// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

const (
	testEnvironment  = "/planes/radius/local/resourceGroups/rg/providers/Radius.Core/environments/env"
	otherEnvironment = "/planes/radius/local/resourceGroups/rg/providers/Radius.Core/environments/other"
)

var (
	templateRoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: TemplateClusterRole}
	templateAccount = TemplateServiceAccountName(testEnvironment)
	templateSubject = []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: templateAccount, Namespace: DefaultTemplateNamespace}}
)

func namespaceObject(name, uid string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid)}}
}

func TestTemplateServiceAccountName(t *testing.T) {
	name := TemplateServiceAccountName(testEnvironment)
	require.Regexp(t, `^radius-template-[0-9a-f]{20}$`, name)
	require.Equal(t, name, TemplateServiceAccountName(strings.ToUpper(testEnvironment)), "environment IDs are case-insensitive")
	require.NotEqual(t, name, TemplateServiceAccountName(otherEnvironment))
}

func TestTemplateIdentitiesSweep(t *testing.T) {
	identities := func(objects ...runtime.Object) (templateIdentities, *fake.Clientset) {
		client := fake.NewClientset(objects...)
		return templateIdentities{client: client, namespace: DefaultTemplateNamespace, createNamespace: true}, client
	}
	templates, client := identities(namespaceObject("team", "uid-team"), namespaceObject("team-app", "uid-app"))
	for _, environment := range []string{testEnvironment, otherEnvironment} {
		account, err := templates.ensureServiceAccount(t.Context(), environment)
		require.NoError(t, err)
		require.NoError(t, templates.ensureBinding(t.Context(), "ns-"+account, account))
	}
	require.NoError(t, templates.ensureBinding(t.Context(), "team-app", templateAccount))
	// An administrator's binding that also grants a user is not deleted with the identity.
	shared := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: TemplateRoleBinding, Namespace: "shared", Labels: bindingLabels(templateAccount)},
		RoleRef:    templateRoleRef, Subjects: append([]rbacv1.Subject{{Kind: rbacv1.UserKind, Name: "admin"}}, templateSubject...),
	}
	_, err := client.RbacV1().RoleBindings("shared").Create(t.Context(), shared, metav1.CreateOptions{})
	require.NoError(t, err)

	deleted := map[string]bool{testEnvironment: true}
	exists := func(_ context.Context, environment string) (bool, error) { return !deleted[environment], nil }
	require.NoError(t, templates.sweep(t.Context(), exists))

	_, err = client.CoreV1().ServiceAccounts(DefaultTemplateNamespace).Get(t.Context(), templateAccount, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "the deleted environment's service account is removed")
	for _, namespace := range []string{"ns-" + templateAccount, "team-app"} {
		_, err = client.RbacV1().RoleBindings(namespace).Get(t.Context(), TemplateRoleBinding, metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "binding in %s is removed", namespace)
	}
	_, err = client.RbacV1().RoleBindings("shared").Get(t.Context(), TemplateRoleBinding, metav1.GetOptions{})
	require.NoError(t, err)

	other := TemplateServiceAccountName(otherEnvironment)
	_, err = client.CoreV1().ServiceAccounts(DefaultTemplateNamespace).Get(t.Context(), other, metav1.GetOptions{})
	require.NoError(t, err, "a live environment's service account is kept")
	_, err = client.RbacV1().RoleBindings("ns-"+other).Get(t.Context(), TemplateRoleBinding, metav1.GetOptions{})
	require.NoError(t, err)

	t.Run("an unreadable environment keeps its identity", func(t *testing.T) {
		templates, client := identities()
		account, err := templates.ensureServiceAccount(t.Context(), testEnvironment)
		require.NoError(t, err)
		err = templates.sweep(t.Context(), func(context.Context, string) (bool, error) { return false, errors.New("database down") })
		require.ErrorContains(t, err, "database down")
		_, err = client.CoreV1().ServiceAccounts(DefaultTemplateNamespace).Get(t.Context(), account, metav1.GetOptions{})
		require.NoError(t, err)
	})

	t.Run("no identity namespace yet", func(t *testing.T) {
		templates, _ := identities()
		require.NoError(t, templates.sweep(t.Context(), exists))
	})
}

// TestBrokerSweepTemplateIdentities removes a deleted environment's identity after
// the broker has refused it new tokens.
func TestBrokerSweepTemplateIdentities(t *testing.T) {
	f := newRemoteFixture(t, remoteConfig{})
	_, err := f.broker.KubernetesToken(f.ctx, f.grant)
	require.NoError(t, err)
	account := TemplateServiceAccountName(environmentID)

	require.NoError(t, f.broker.SweepTemplateIdentities(t.Context()))
	_, err = f.tokens.client.CoreV1().ServiceAccounts(DefaultTemplateNamespace).Get(t.Context(), account, metav1.GetOptions{})
	require.NoError(t, err, "a live environment keeps its identity")

	require.NoError(t, f.db.Delete(t.Context(), environmentID))
	_, err = f.broker.KubernetesToken(f.ctx, f.grant)
	require.Error(t, err)
	require.NoError(t, f.broker.SweepTemplateIdentities(t.Context()))
	_, err = f.tokens.client.CoreV1().ServiceAccounts(DefaultTemplateNamespace).Get(t.Context(), account, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
	_, err = f.tokens.client.RbacV1().RoleBindings("team").Get(t.Context(), TemplateRoleBinding, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
}
