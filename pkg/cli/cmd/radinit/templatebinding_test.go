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

package radinit

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/radius-project/radius/pkg/cli/output"
)

func Test_templateServiceAccountName(t *testing.T) {
	// The example in deploy/Chart/README.md, which matches UCP's credential broker.
	require.Equal(t, "radius-template-8816ee8b8f751ae8e365",
		templateServiceAccountName("/planes/radius/local/resourceGroups/default/providers/Radius.Core/environments/dev"))
}

func Test_ensureTemplateBinding(t *testing.T) {
	const (
		namespace     = "default"
		environmentID = "/planes/radius/local/resourceGroups/default/providers/Radius.Core/environments/dev"
		account       = "radius-template-8816ee8b8f751ae8e365"
	)
	enforce := `
authorization:
  mode: "enforce"
credentialBroker:
  kubernetes:
    enabled: true
    templateNamespace: "radius-deployers"
`
	ucpConfig := func(data string) runtime.Object {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: ucpConfigMapName, Namespace: "radius-system"},
			Data:       map[string]string{ucpConfigMapKey: data},
		}
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
	wantSubject := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: account, Namespace: "radius-deployers"}
	templateRole := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "radius-template"}

	tests := []struct {
		name     string
		objects  []runtime.Object
		reactor  k8stesting.ReactionFunc
		wantErr  string
		bindings []string
	}{
		{name: "no Radius configuration", objects: []runtime.Object{ns}},
		{name: "off", objects: []runtime.Object{ns, ucpConfig("routing: {}\n")}},
		{name: "dryRun", objects: []runtime.Object{ns, ucpConfig("authorization:\n  mode: dryRun\n")}},
		{name: "enforce creates the binding", objects: []runtime.Object{ns, ucpConfig(enforce)}, bindings: []string{account}},
		{
			name: "enforce keeps an administrator binding",
			objects: []runtime.Object{ns, ucpConfig(enforce), &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "admin-binding", Namespace: namespace},
				RoleRef:    templateRole,
				Subjects:   []rbacv1.Subject{wantSubject},
			}},
			bindings: []string{"admin-binding"},
		},
		{
			name: "enforce rejects a conflicting binding",
			objects: []runtime.Object{ns, ucpConfig(enforce), &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: account, Namespace: namespace},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"},
				Subjects:   []rbacv1.Subject{wantSubject},
			}},
			wantErr:  "already exists but does not bind ClusterRole radius-template",
			bindings: []string{account},
		},
		{
			name:    "enforce never creates a missing namespace",
			objects: []runtime.Object{ucpConfig(enforce)},
			wantErr: "Namespace 'default' does not exist in the Kubernetes cluster. Please create it before proceeding.",
		},
		{
			name:    "enforce explains a forbidden binding",
			objects: []runtime.Object{ns, ucpConfig(enforce)},
			reactor: func(action k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "rbac.authorization.k8s.io", Resource: "rolebindings"}, account, nil)
			},
			wantErr: "Ask a cluster administrator to bind ClusterRole radius-template to service account radius-deployers/" + account + " in that namespace",
		},
		{
			name: "enforce leaves a target cluster to its administrator",
			objects: []runtime.Object{ns, ucpConfig(enforce + `    remoteTarget:
      kubeconfig: /var/target/kubeconfig
      namespace: radius-system
`)},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientset(tc.objects...)
			if tc.reactor != nil {
				client.PrependReactor("create", "rolebindings", tc.reactor)
			}
			err := ensureTemplateBinding(t.Context(), client, &output.MockOutput{}, namespace, environmentID)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}

			list, err := client.RbacV1().RoleBindings(namespace).List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			names := []string{}
			for _, binding := range list.Items {
				names = append(names, binding.Name)
				if binding.Name == account && tc.wantErr == "" {
					require.Equal(t, templateRole, binding.RoleRef)
					require.Equal(t, []rbacv1.Subject{wantSubject}, binding.Subjects)
				}
			}
			require.ElementsMatch(t, tc.bindings, names)
		})
	}
}
