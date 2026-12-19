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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"go.yaml.in/yaml/v3"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sclient "k8s.io/client-go/kubernetes"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/helm"
	"github.com/radius-project/radius/pkg/cli/output"
)

const (
	// The names below mirror the chart and UCP's credential broker
	// (pkg/ucp/internal/broker/templateidentity.go).
	ucpConfigMapName                 = "ucp-config"
	ucpConfigMapKey                  = "ucp-config.yaml"
	templateClusterRole              = "radius-template"
	templateServiceAccountPrefix     = "radius-template-"
	defaultTemplateIdentityNamespace = "radius-deployers"

	namespacesRadiusDidNotCreateDoc = "https://github.com/radius-project/radius/blob/main/deploy/Chart/README.md#namespaces-radius-did-not-create"
)

// ucpTemplateIdentityConfig is the part of UCP's configuration that decides whether an
// environment needs a template identity binding in its namespace.
type ucpTemplateIdentityConfig struct {
	Authorization struct {
		Mode authz.Mode `yaml:"mode"`
	} `yaml:"authorization"`
	CredentialBroker struct {
		Kubernetes *struct {
			Enabled           bool      `yaml:"enabled"`
			RemoteTarget      *struct{} `yaml:"remoteTarget"`
			TemplateNamespace string    `yaml:"templateNamespace"`
		} `yaml:"kubernetes"`
	} `yaml:"credentialBroker"`
}

// templateServiceAccountName is the template service account UCP deploys environmentID's
// resources as in enforce: the prefix and the first 20 hex characters of the SHA-256 of the
// lowercased environment ID.
func templateServiceAccountName(environmentID string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(environmentID)))
	return templateServiceAccountPrefix + hex.EncodeToString(sum[:])[:20]
}

// ensureTemplateBinding prepares namespace for environmentID when Radius enforces component
// authorization. Enforce deploys an environment's resources as its template service account,
// which can act only in a namespace with a RoleBinding to ClusterRole radius-template, and
// Radius creates that binding only in namespaces it creates itself. rad init uses a namespace
// that already exists, so it creates the binding as the user running rad init. It never creates
// the namespace. Off and DryRun need no binding, so it does nothing there.
func ensureTemplateBinding(ctx context.Context, client k8sclient.Interface, out output.Interface, namespace, environmentID string) error {
	if namespace == "" {
		return nil
	}
	configMap, err := client.CoreV1().ConfigMaps(helm.RadiusSystemNamespace).Get(ctx, ucpConfigMapName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		// Radius still checks the binding when it creates the environment, so a user who
		// cannot read the configuration gets that error instead.
		out.LogInfo("Unable to read the Radius authorization mode, so the environment namespace was not prepared: %v", err)
		return nil
	}

	var config ucpTemplateIdentityConfig
	if err := yaml.Unmarshal([]byte(configMap.Data[ucpConfigMapKey]), &config); err != nil {
		return clierrors.MessageWithCause(err, "Failed to read the Radius configuration in ConfigMap %s/%s.", helm.RadiusSystemNamespace, ucpConfigMapName)
	}
	kubernetesIssuer := config.CredentialBroker.Kubernetes
	if config.Authorization.Mode != authz.ModeEnforce || kubernetesIssuer == nil || !kubernetesIssuer.Enabled {
		return nil
	}

	serviceAccount := templateServiceAccountName(environmentID)
	identityNamespace := kubernetesIssuer.TemplateNamespace
	if identityNamespace == "" {
		identityNamespace = defaultTemplateIdentityNamespace
	}
	if kubernetesIssuer.RemoteTarget != nil {
		// The namespace is on the target cluster, which rad init's context does not reach.
		out.LogInfo("Radius deploys to a target cluster. Make sure a cluster administrator has bound service account %s/%s in namespace %s on that cluster. See %s.",
			identityNamespace, serviceAccount, namespace, namespacesRadiusDidNotCreateDoc)
		return nil
	}

	if _, err := client.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			return clierrors.Message("Namespace '%s' does not exist in the Kubernetes cluster. Please create it before proceeding.", namespace)
		}
		return templateBindingError(err, namespace, identityNamespace, serviceAccount)
	}

	bindings := client.RbacV1().RoleBindings(namespace)
	existing, err := bindings.List(ctx, metav1.ListOptions{})
	if err != nil {
		return templateBindingError(err, namespace, identityNamespace, serviceAccount)
	}
	roleRef := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: templateClusterRole}
	subject := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: serviceAccount, Namespace: identityNamespace}
	for _, binding := range existing.Items {
		if binding.RoleRef != roleRef {
			continue
		}
		for _, s := range binding.Subjects {
			if s.Kind == subject.Kind && s.Name == subject.Name && s.Namespace == subject.Namespace {
				return nil
			}
		}
	}

	// Name the binding after the service account so environments that share a namespace
	// each get their own.
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      serviceAccount,
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":       templateClusterRole,
				"app.kubernetes.io/part-of":    "radius",
				"app.kubernetes.io/managed-by": "rad",
			},
		},
		RoleRef:  roleRef,
		Subjects: []rbacv1.Subject{subject},
	}
	if _, err := bindings.Create(ctx, binding, metav1.CreateOptions{}); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return clierrors.Message("RoleBinding %s/%s already exists but does not bind ClusterRole %s to service account %s/%s. Remove or correct it, then run rad init again.",
				namespace, serviceAccount, templateClusterRole, identityNamespace, serviceAccount)
		}
		return templateBindingError(err, namespace, identityNamespace, serviceAccount)
	}
	return nil
}

func templateBindingError(err error, namespace, identityNamespace, serviceAccount string) error {
	if apierrors.IsForbidden(err) {
		return clierrors.MessageWithCause(err,
			"Radius enforces component authorization, and you cannot create the RoleBinding the environment needs in namespace %s. Ask a cluster administrator to bind ClusterRole %s to service account %s/%s in that namespace. See %s.",
			namespace, templateClusterRole, identityNamespace, serviceAccount, namespacesRadiusDidNotCreateDoc)
	}
	return clierrors.MessageWithCause(err, "Failed to bind ClusterRole %s to service account %s/%s in namespace %s.",
		templateClusterRole, identityNamespace, serviceAccount, namespace)
}
