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

package authz

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	k8s "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/azure/tokencredentials"
	corerp "github.com/radius-project/radius/pkg/corerp/api/v20231001preview"
	radiuscore "github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/test/rp"
)

const (
	admissionPolicyName = "radius-control-plane-isolation"
	applicationsRPUser  = "system:serviceaccount:" + radiusNamespace + ":applications-rp"
	dynamicRPUser       = "system:serviceaccount:" + radiusNamespace + ":dynamic-rp"
)

// Test_AdmissionPolicy_Rules sends server-side dry-run workloads of every matched kind to the API
// server, mostly as the applications-rp identity, and checks which admission rule each one triggers.
func Test_AdmissionPolicy_Rules(t *testing.T) {
	options := rp.NewRPTestOptions(t)
	ctx := t.Context()
	mode := expectedInstalledMode(t)
	skipWithoutAdmissionPolicyAPI(t, options.K8sClient)

	_, err := options.K8sClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, admissionPolicyName, metav1.GetOptions{})
	if mode == authz.ModeOff {
		require.True(t, apierrors.IsNotFound(err), "expected no admission policy in off mode, got %v", err)
		return
	}
	require.NoError(t, err)
	grantAdmissionTestWorkloadCreate(t, options.K8sClient, radiusNamespace, "default", "kube-system")

	tests := []struct {
		name      string
		namespace string
		user      string
		unlabeled bool
		spec      corev1.PodSpec
		rule      string
	}{
		{name: "control-plane service account", namespace: radiusNamespace, user: applicationsRPUser, spec: corev1.PodSpec{ServiceAccountName: "ucp"}, rule: "control-plane-service-account"},
		{name: "deprecated serviceAccount field", namespace: radiusNamespace, user: applicationsRPUser, spec: corev1.PodSpec{DeprecatedServiceAccount: "dynamic-rp"}, rule: "control-plane-service-account"},
		{name: "control-plane secret volume", namespace: radiusNamespace, user: applicationsRPUser, spec: secretVolumeSpec("database-secret"), rule: "control-plane-secret"},
		{name: "control-plane secret env", namespace: radiusNamespace, user: applicationsRPUser, spec: secretEnvSpec("radius-encryption-key"), rule: "control-plane-secret"},
		{name: "other workload in control-plane namespace", namespace: radiusNamespace, user: applicationsRPUser, rule: "control-plane-namespace"},
		{name: "application namespace", namespace: "default", user: applicationsRPUser, spec: secretVolumeSpec("database-secret")},
		{name: "unlabeled workload", namespace: radiusNamespace, user: applicationsRPUser, unlabeled: true, spec: corev1.PodSpec{ServiceAccountName: "ucp"}, rule: "control-plane-service-account"},
		{name: "dynamic-rp identity", namespace: radiusNamespace, user: dynamicRPUser, spec: corev1.PodSpec{ServiceAccountName: "ucp"}, rule: "control-plane-service-account"},
		{name: "other identity", namespace: radiusNamespace, spec: corev1.PodSpec{ServiceAccountName: "ucp"}},
		{name: "system namespace", namespace: "kube-system", user: applicationsRPUser, rule: "system-namespace"},
		{name: "system namespace as dynamic-rp", namespace: "kube-system", user: dynamicRPUser, rule: "system-namespace"},
		{name: "system namespace as other identity", namespace: "kube-system"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, kind := range []string{"Pod", "ReplicationController", "Deployment", "StatefulSet", "ReplicaSet", "DaemonSet", "Job", "CronJob"} {
				t.Run(kind, func(t *testing.T) {
					client, warnings := admissionTestClient(t, options.K8sConfig, tt.user)
					err := createAdmissionTestWorkload(ctx, client, kind, tt.namespace, admissionTestDeployment(tt.spec, !tt.unlabeled))
					requireAdmissionRule(t, mode, tt.rule, err, warnings)
				})
			}
		})
	}

	// An UPDATE is checked like a CREATE: an existing Deployment in the control-plane namespace,
	// created by another identity, cannot be repointed at a control-plane service account.
	t.Run("update to control-plane service account", func(t *testing.T) {
		deployment := admissionTestDeployment(corev1.PodSpec{}, false)
		deployment.Name = "authz-admission-update"
		existing, err := options.K8sClient.AppsV1().Deployments(radiusNamespace).Create(ctx, deployment, metav1.CreateOptions{})
		require.NoError(t, err)
		t.Cleanup(func() {
			// t.Context() is cancelled before cleanup runs.
			err := options.K8sClient.AppsV1().Deployments(radiusNamespace).Delete(context.Background(), existing.Name, metav1.DeleteOptions{}) //nolint:usetesting
			if !apierrors.IsNotFound(err) {
				assert.NoError(t, err)
			}
		})

		client, warnings := admissionTestClient(t, options.K8sConfig, applicationsRPUser)
		existing.Spec.Template.Spec.ServiceAccountName = "ucp"
		_, err = client.AppsV1().Deployments(radiusNamespace).Update(ctx, existing, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}})
		requireAdmissionRule(t, mode, "control-plane-service-account", err, warnings)
	})
}

const controlPlaneObjectsPolicyName = "radius-control-plane-objects"

// Test_AdmissionPolicy_ControlPlaneObjects sends server-side dry-run writes as the provider
// identities and checks that radius-control-plane-objects rejects (enforce) or warns on (dryRun)
// writes to the control-plane and protected namespaces and service account token Secrets, while
// Terraform state, locks, migration status and application-namespace writes stay allowed.
func Test_AdmissionPolicy_ControlPlaneObjects(t *testing.T) {
	options := rp.NewRPTestOptions(t)
	ctx := t.Context()
	mode := expectedInstalledMode(t)
	skipWithoutAdmissionPolicyAPI(t, options.K8sClient)

	_, err := options.K8sClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, controlPlaneObjectsPolicyName, metav1.GetOptions{})
	if mode == authz.ModeOff {
		require.True(t, apierrors.IsNotFound(err), "expected no admission policy in off mode, got %v", err)
		return
	}
	require.NoError(t, err)

	dryRunCreate := metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}
	dryRunDelete := metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}}
	configMap := func(namespace string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "authz-admission-objects", Namespace: namespace}}
	}

	tests := []struct {
		name string
		user string
		rule string
		run  func(client k8s.Interface) error
	}{
		{name: "configmap in control-plane namespace", user: applicationsRPUser, rule: "control-plane-namespace-write", run: func(client k8s.Interface) error {
			_, err := client.CoreV1().ConfigMaps(radiusNamespace).Create(ctx, configMap(radiusNamespace), dryRunCreate)
			return err
		}},
		{name: "configmap in protected namespace", user: dynamicRPUser, rule: "protected-namespace-write", run: func(client k8s.Interface) error {
			_, err := client.CoreV1().ConfigMaps("kube-public").Create(ctx, configMap("kube-public"), dryRunCreate)
			return err
		}},
		{name: "delete control-plane namespace", user: applicationsRPUser, rule: "control-plane-namespace-write", run: func(client k8s.Interface) error {
			return client.CoreV1().Namespaces().Delete(ctx, radiusNamespace, dryRunDelete)
		}},
		{name: "delete protected namespace", user: dynamicRPUser, rule: "protected-namespace-write", run: func(client k8s.Interface) error {
			// Kubernetes refuses to delete kube-system and kube-public before admission policies run.
			return client.CoreV1().Namespaces().Delete(ctx, "kube-node-lease", dryRunDelete)
		}},
		{name: "delete control-plane workload", user: dynamicRPUser, rule: "control-plane-namespace-write", run: func(client k8s.Interface) error {
			// radius-control-plane-isolation does not match deletes, so this policy must reject them.
			return client.AppsV1().Deployments(radiusNamespace).Delete(ctx, "ucp", dryRunDelete)
		}},
		{name: "non-terraform lease in control-plane namespace", user: applicationsRPUser, rule: "control-plane-namespace-write", run: func(client k8s.Interface) error {
			_, err := client.CoordinationV1().Leases(radiusNamespace).Create(ctx, &coordinationv1.Lease{
				// Not lock-tfstate-*, like the radius-identity-operation lock rad takes.
				ObjectMeta: metav1.ObjectMeta{Name: "authz-admission-objects", Namespace: radiusNamespace},
			}, dryRunCreate)
			return err
		}},
		{name: "service account token secret", user: dynamicRPUser, rule: "control-plane-service-account-token", run: func(client k8s.Interface) error {
			_, err := client.CoreV1().Secrets(radiusNamespace).Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "authz-admission-objects-token",
					Namespace:   radiusNamespace,
					Annotations: map[string]string{corev1.ServiceAccountNameKey: "ucp"},
				},
				Type: corev1.SecretTypeServiceAccountToken,
			}, dryRunCreate)
			return err
		}},
		{name: "terraform state secret", user: applicationsRPUser, run: func(client k8s.Interface) error {
			_, err := client.CoreV1().Secrets(radiusNamespace).Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "tfstate-default-authz-admission-objects", Namespace: radiusNamespace},
			}, dryRunCreate)
			return err
		}},
		{name: "terraform lock lease", user: dynamicRPUser, run: func(client k8s.Interface) error {
			_, err := client.CoordinationV1().Leases(radiusNamespace).Create(ctx, &coordinationv1.Lease{
				ObjectMeta: metav1.ObjectMeta{Name: "lock-tfstate-default-authz-admission-objects", Namespace: radiusNamespace},
			}, dryRunCreate)
			return err
		}},
		{name: "sha256 migration status", user: applicationsRPUser, run: func(client k8s.Interface) error {
			configMaps := client.CoreV1().ConfigMaps(radiusNamespace)
			_, err := configMaps.Patch(ctx, "radius-sha256-migration", types.MergePatchType, []byte(`{"data":{"authz-admission-objects":"{}"}}`),
				metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}})
			if apierrors.IsNotFound(err) {
				migration := configMap(radiusNamespace)
				migration.Name = "radius-sha256-migration"
				_, err = configMaps.Create(ctx, migration, dryRunCreate)
			}
			return err
		}},
		{name: "configmap in application namespace", user: applicationsRPUser, run: func(client k8s.Interface) error {
			_, err := client.CoreV1().ConfigMaps("default").Create(ctx, configMap("default"), dryRunCreate)
			return err
		}},
		{name: "configmap in control-plane namespace as other identity", run: func(client k8s.Interface) error {
			_, err := client.CoreV1().ConfigMaps(radiusNamespace).Create(ctx, configMap(radiusNamespace), dryRunCreate)
			return err
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, warnings := admissionTestClient(t, options.K8sConfig, tt.user)
			requireAdmissionRule(t, mode, tt.rule, tt.run(client), warnings)
		})
	}
}

const admissionTestRBACName = "radius-authz-admission-test-workloads"

// grantAdmissionTestWorkloadCreate lets the applications-rp and dynamic-rp service accounts create
// the workload kinds that the admission policy matches but the chart's roles do not grant, in
// namespaces, for the duration of the test. Without it, Kubernetes RBAC rejects those requests
// before admission evaluates them.
func grantAdmissionTestWorkloadCreate(t *testing.T, client k8s.Interface, namespaces ...string) {
	t.Helper()
	ctx := t.Context()
	role := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: admissionTestRBACName},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"replicationcontrollers"}, Verbs: []string{"create"}},
			{APIGroups: []string{"apps"}, Resources: []string{"daemonsets"}, Verbs: []string{"create"}},
			{APIGroups: []string{"batch"}, Resources: []string{"jobs", "cronjobs"}, Verbs: []string{"create"}},
		},
	}
	_, err := client.RbacV1().ClusterRoles().Create(ctx, role, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		// t.Context() is cancelled before cleanup runs.
		err := client.RbacV1().ClusterRoles().Delete(context.Background(), admissionTestRBACName, metav1.DeleteOptions{}) //nolint:usetesting
		if !apierrors.IsNotFound(err) {
			assert.NoError(t, err)
		}
	})

	for _, namespace := range namespaces {
		binding := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: admissionTestRBACName, Namespace: namespace},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: admissionTestRBACName},
			Subjects: []rbacv1.Subject{
				{Kind: rbacv1.ServiceAccountKind, Name: "applications-rp", Namespace: radiusNamespace},
				{Kind: rbacv1.ServiceAccountKind, Name: "dynamic-rp", Namespace: radiusNamespace},
			},
		}
		_, err := client.RbacV1().RoleBindings(namespace).Create(ctx, binding, metav1.CreateOptions{})
		require.NoError(t, err)
		t.Cleanup(func() {
			err := client.RbacV1().RoleBindings(namespace).Delete(context.Background(), admissionTestRBACName, metav1.DeleteOptions{}) //nolint:usetesting
			if !apierrors.IsNotFound(err) {
				assert.NoError(t, err)
			}
		})
	}
}

// createAdmissionTestWorkload sends a server-side dry-run CREATE of kind in namespace, with the
// metadata and pod template of deployment.
func createAdmissionTestWorkload(ctx context.Context, client k8s.Interface, kind, namespace string, deployment *appsv1.Deployment) error {
	createOptions := metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}
	meta, template := deployment.ObjectMeta, deployment.Spec.Template
	jobTemplate := template.DeepCopy()
	jobTemplate.Spec.RestartPolicy = corev1.RestartPolicyNever
	jobSpec := batchv1.JobSpec{Template: *jobTemplate}
	var err error
	switch kind {
	case "Pod":
		_, err = client.CoreV1().Pods(namespace).Create(ctx, &corev1.Pod{ObjectMeta: meta, Spec: template.Spec}, createOptions)
	case "ReplicationController":
		_, err = client.CoreV1().ReplicationControllers(namespace).Create(ctx, &corev1.ReplicationController{ObjectMeta: meta, Spec: corev1.ReplicationControllerSpec{
			Replicas: new(int32(0)), Selector: template.Labels, Template: &template,
		}}, createOptions)
	case "Deployment":
		_, err = client.AppsV1().Deployments(namespace).Create(ctx, deployment, createOptions)
	case "StatefulSet":
		_, err = client.AppsV1().StatefulSets(namespace).Create(ctx, &appsv1.StatefulSet{ObjectMeta: meta, Spec: appsv1.StatefulSetSpec{
			Replicas: new(int32(0)), ServiceName: meta.Name, Selector: deployment.Spec.Selector, Template: template,
		}}, createOptions)
	case "ReplicaSet":
		_, err = client.AppsV1().ReplicaSets(namespace).Create(ctx, &appsv1.ReplicaSet{ObjectMeta: meta, Spec: appsv1.ReplicaSetSpec{
			Replicas: new(int32(0)), Selector: deployment.Spec.Selector, Template: template,
		}}, createOptions)
	case "DaemonSet":
		_, err = client.AppsV1().DaemonSets(namespace).Create(ctx, &appsv1.DaemonSet{ObjectMeta: meta, Spec: appsv1.DaemonSetSpec{
			Selector: deployment.Spec.Selector, Template: template,
		}}, createOptions)
	case "Job":
		_, err = client.BatchV1().Jobs(namespace).Create(ctx, &batchv1.Job{ObjectMeta: meta, Spec: jobSpec}, createOptions)
	case "CronJob":
		_, err = client.BatchV1().CronJobs(namespace).Create(ctx, &batchv1.CronJob{ObjectMeta: meta, Spec: batchv1.CronJobSpec{
			Schedule: "0 0 1 1 *", JobTemplate: batchv1.JobTemplateSpec{Spec: jobSpec},
		}}, createOptions)
	default:
		return fmt.Errorf("unknown kind %q", kind)
	}
	return err
}

// admissionTestClient returns a client that impersonates user and records the API server's warnings.
func admissionTestClient(t *testing.T, config *rest.Config, user string) (k8s.Interface, *warningRecorder) {
	t.Helper()

	warnings := &warningRecorder{}
	cfg := rest.CopyConfig(config)
	cfg.WarningHandler = warnings
	cfg.Impersonate = rest.ImpersonationConfig{UserName: user}
	client, err := k8s.NewForConfig(cfg)
	require.NoError(t, err)
	return client, warnings
}

// requireAdmissionRule checks that a request triggered rule, or no rule when rule is empty: in dryRun
// the request succeeds with a warning, and in enforce it is rejected as Forbidden.
func requireAdmissionRule(t *testing.T, mode authz.Mode, rule string, err error, warnings *warningRecorder) {
	t.Helper()

	admissionWarnings := strings.Join(warnings.matching("AdmissionPolicyDenied"), "\n")
	switch {
	case rule == "":
		require.NoError(t, err)
		require.Empty(t, admissionWarnings)
	case mode == authz.ModeDryRun:
		require.NoError(t, err, "dryRun must not reject")
		require.Contains(t, admissionWarnings, "AdmissionPolicyDenied: "+rule)
	default:
		require.True(t, apierrors.IsForbidden(err), "expected Forbidden, got %v", err)
		require.Contains(t, err.Error(), "AdmissionPolicyDenied: "+rule)
	}
}

// Expected: an environment or application whose Kubernetes namespace is the Radius control-plane
// namespace is rejected with AdmissionPolicyDenied (403) naming rule control-plane-namespace.
//
// Runs only in enforce. In dryRun the requests succeed and log a would-deny, which the CI
// would-deny check treats as a failure, and in off mode they create resources in the control-plane
// namespace. Workloads in the control-plane namespace that use a control-plane service account or
// Secret are covered at the admission layer by Test_AdmissionPolicy_Rules; the applications-rp
// provider check for them is covered by unit tests and manual testing.
func Test_Boundary_ControlPlaneNamespaceDenied(t *testing.T) {
	options := rp.NewRPTestOptions(t)
	ctx := t.Context()
	if mode := expectedInstalledMode(t); mode != authz.ModeEnforce {
		t.Skipf("requires enforce mode, installed mode is %s", mode)
	}

	name := fmt.Sprintf("authz-adm-%d", time.Now().UnixNano())
	scope := strings.TrimPrefix(options.Workspace.Scope, "/")
	connection, err := options.Workspace.Connect(ctx)
	require.NoError(t, err)
	clientOptions := sdk.NewClientOptions(connection)
	envClient, err := corerp.NewEnvironmentsClient(&tokencredentials.AnonymousCredential{}, clientOptions)
	require.NoError(t, err)
	radiusEnvClient, err := radiuscore.NewEnvironmentsClient(&tokencredentials.AnonymousCredential{}, clientOptions)
	require.NoError(t, err)
	appClient, err := corerp.NewApplicationsClient(&tokencredentials.AnonymousCredential{}, clientOptions)
	require.NoError(t, err)

	// Never delete the control-plane namespace here; only resources this test created.
	t.Cleanup(func() {
		ctx := context.Background() //nolint:usetesting // t.Context() is cancelled before cleanup runs.
		_, _ = appClient.Delete(ctx, scope, name, nil)
		_, _ = envClient.Delete(ctx, scope, name, nil)
		_, _ = envClient.Delete(ctx, scope, name+"-cp", nil)
		_, _ = radiusEnvClient.Delete(ctx, scope, name+"-cp", nil)
		_ = options.K8sClient.CoreV1().Namespaces().Delete(ctx, name, metav1.DeleteOptions{})
		_ = options.K8sClient.CoreV1().ServiceAccounts(radiusNamespace).Delete(ctx, name, metav1.DeleteOptions{})
		// Failed deployments may have no output inventory, so remove partially applied resources explicitly.
		err := options.K8sClient.RbacV1().RoleBindings(radiusNamespace).Delete(ctx, name, metav1.DeleteOptions{})
		assert.True(t, err == nil || apierrors.IsNotFound(err), "delete generated RoleBinding: %v", err)
		err = options.K8sClient.RbacV1().Roles(radiusNamespace).Delete(ctx, name, metav1.DeleteOptions{})
		assert.True(t, err == nil || apierrors.IsNotFound(err), "delete generated Role: %v", err)
		err = options.K8sClient.AppsV1().Deployments(radiusNamespace).Delete(ctx, name, metav1.DeleteOptions{})
		assert.True(t, err == nil || apierrors.IsNotFound(err), "delete generated Deployment: %v", err)
	})

	requireNamespaceDenied := func(t *testing.T, err error) {
		t.Helper()
		var respErr *azcore.ResponseError
		require.ErrorAs(t, err, &respErr)
		require.Equal(t, http.StatusForbidden, respErr.StatusCode)
		require.Equal(t, v1.CodeAdmissionPolicyDenied, respErr.ErrorCode)
		// err.Error() includes the raw JSON body, which escapes the %q-quoted rule.
		require.Contains(t, err.Error(), `admission rule \"`+authz.RuleControlPlaneNamespace+`\"`)
	}

	t.Run("Applications.Core environment", func(t *testing.T) {
		_, err := envClient.CreateOrUpdate(ctx, scope, name+"-cp", corerp.EnvironmentResource{
			Location:   new("global"),
			Properties: &corerp.EnvironmentProperties{Compute: &corerp.KubernetesCompute{Kind: new("kubernetes"), Namespace: new(radiusNamespace)}},
		}, nil)
		requireNamespaceDenied(t, err)
	})

	t.Run("Radius.Core environment", func(t *testing.T) {
		_, err := radiusEnvClient.CreateOrUpdate(ctx, scope, name+"-cp", radiuscore.EnvironmentResource{
			Location:   new("global"),
			Properties: &radiuscore.EnvironmentProperties{Providers: &radiuscore.Providers{Kubernetes: &radiuscore.ProvidersKubernetes{Namespace: new(radiusNamespace)}}},
		}, nil)
		requireNamespaceDenied(t, err)
	})

	t.Run("application namespace", func(t *testing.T) {
		env, err := envClient.CreateOrUpdate(ctx, scope, name, corerp.EnvironmentResource{
			Location:   new("global"),
			Properties: &corerp.EnvironmentProperties{Compute: &corerp.KubernetesCompute{Kind: new("kubernetes"), Namespace: new(name)}},
		}, nil)
		require.NoError(t, err)
		_, err = appClient.CreateOrUpdate(ctx, scope, name, corerp.ApplicationResource{
			Location: new("global"),
			Properties: &corerp.ApplicationProperties{
				Environment: env.ID,
				Extensions:  []corerp.ExtensionClassification{&corerp.KubernetesNamespaceExtension{Kind: new("kubernetesNamespace"), Namespace: new(radiusNamespace)}},
			},
		}, nil)
		requireNamespaceDenied(t, err)
	})
}

func skipWithoutAdmissionPolicyAPI(t *testing.T, client k8s.Interface) {
	t.Helper()

	resources, err := client.Discovery().ServerResourcesForGroupVersion("admissionregistration.k8s.io/v1")
	require.NoError(t, err)
	for _, resource := range resources.APIResources {
		if resource.Name == "validatingadmissionpolicies" {
			return
		}
	}
	t.Skip("cluster does not serve ValidatingAdmissionPolicy (requires Kubernetes 1.30+)")
}

// admissionTestDeployment returns a Deployment with spec as its pod spec, labeled as rendered by
// applications-rp when labeled is true.
func admissionTestDeployment(spec corev1.PodSpec, labeled bool) *appsv1.Deployment {
	labels := map[string]string{"app": "authz-admission"}
	metadataLabels := map[string]string{}
	if labeled {
		metadataLabels["radapp.io/resource-type"] = "applications.core-containers"
	}
	spec.Containers = []corev1.Container{{Name: "app", Image: "busybox"}}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "authz-admission", Labels: metadataLabels},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(0)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: spec},
		},
	}
}

func secretVolumeSpec(secret string) corev1.PodSpec {
	return corev1.PodSpec{Volumes: []corev1.Volume{{
		Name:         "secret",
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secret}},
	}}}
}

func secretEnvSpec(secret string) corev1.PodSpec {
	return corev1.PodSpec{InitContainers: []corev1.Container{{
		Name:  "init",
		Image: "busybox",
		Env: []corev1.EnvVar{{Name: "VALUE", ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: "value"},
		}}},
	}}}
}
