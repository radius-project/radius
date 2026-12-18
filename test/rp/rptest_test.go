/*
Copyright 2023 The Radius Authors.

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

package rp

import (
	"testing"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func Test_BindEnvironmentTemplateIdentity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	// UCP named this service account for this environment in an enforce CI run.
	environmentID := "/planes/radius/local/resourceGroups/kind-radius/providers/Radius.Core/environments/corerp-application-simple1-env"
	client := fake.NewClientset(&rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "radius-template", Namespace: "app"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"},
	})

	require.NoError(t, bindEnvironmentTemplateIdentity(ctx, client, authz.ModeEnforce, "app", environmentID))

	binding, err := client.RbacV1().RoleBindings("app").Get(ctx, "radius-template", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "radius-template"}, binding.RoleRef)
	require.Equal(t, []rbacv1.Subject{{
		Kind: rbacv1.ServiceAccountKind, Name: "radius-template-fec2aec466ef5ed34312", Namespace: "radius-deployers",
	}}, binding.Subjects)
}

func Test_BindEnvironmentTemplateIdentity_Off(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := fake.NewClientset()

	require.NoError(t, bindEnvironmentTemplateIdentity(ctx, client, authz.ModeOff, "app", "/planes/radius/local/resourceGroups/rg/providers/Radius.Core/environments/env"))

	_, err := client.RbacV1().RoleBindings("app").Get(ctx, "radius-template", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "off mode must not create the binding: %v", err)
}
