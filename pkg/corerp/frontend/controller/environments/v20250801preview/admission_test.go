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

package v20250801preview

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/rpctest"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/kubeutil"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/test/k8sutil"
)

// The test environment uses namespace "default", so the tests configure it as the control-plane
// namespace.
func TestCreateOrUpdateEnvironment_ControlPlaneNamespace(t *testing.T) {
	tests := []struct {
		name          string
		opts          authz.Options
		wantCode      string
		wantWouldDeny bool
		targetUID     types.UID
		wantError     string
		// wantUnavailable expects dryRun to log that it could not identify the target cluster.
		wantUnavailable bool
	}{
		{name: "off", opts: authz.Options{ControlPlaneNamespace: "default"}},
		{name: "dryRun", opts: authz.Options{Mode: authz.ModeDryRun, ControlPlaneNamespace: "default"}, wantWouldDeny: true},
		{name: "enforce", opts: authz.Options{Mode: authz.ModeEnforce, ControlPlaneNamespace: "default"}, wantCode: v1.CodeAdmissionPolicyDenied},
		{name: "enforce other namespace", opts: authz.Options{Mode: authz.ModeEnforce, ControlPlaneNamespace: "radius-system"}},
		{name: "off distinct cluster", opts: authz.Options{ControlPlaneNamespace: "default"}, targetUID: "external"},
		{name: "dryRun distinct cluster", opts: authz.Options{Mode: authz.ModeDryRun, ControlPlaneNamespace: "default"}, targetUID: "external"},
		{name: "enforce distinct cluster", opts: authz.Options{Mode: authz.ModeEnforce, ControlPlaneNamespace: "default"}, targetUID: "external"},
		{name: "enforce same-cluster alias", opts: authz.Options{Mode: authz.ModeEnforce, ControlPlaneNamespace: "default"}, targetUID: "control-plane", wantCode: v1.CodeAdmissionPolicyDenied},
		{name: "dryRun same-cluster alias", opts: authz.Options{Mode: authz.ModeDryRun, ControlPlaneNamespace: "default"}, targetUID: "control-plane", wantWouldDeny: true},
		{name: "enforce target identity error", opts: authz.Options{Mode: authz.ModeEnforce, ControlPlaneNamespace: "default"}, targetUID: "unreadable", wantError: "failed to identify deployment-target cluster"},
		{name: "dryRun target identity error", opts: authz.Options{Mode: authz.ModeDryRun, ControlPlaneNamespace: "default"}, targetUID: "unreadable", wantWouldDeny: true, wantUnavailable: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mctrl := gomock.NewController(t)
			databaseClient := database.NewMockClient(mctrl)

			envInput, envDataModel, _ := getTestModelsv20250801preview()
			w := httptest.NewRecorder()
			req, err := rpctest.NewHTTPRequestFromJSON(t.Context(), http.MethodPut, testHeaderfilev20250801preview, envInput)
			require.NoError(t, err)
			core, logs := observer.New(zap.DebugLevel)
			ctx := logr.NewContext(rpctest.NewARMRequestContext(req), zapr.NewLogger(zap.New(core)))

			databaseClient.EXPECT().Get(gomock.Any(), testRecipePackID).Return(testRecipePackObject(), nil).AnyTimes()
			databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).
				DoAndReturn(func(ctx context.Context, id string, _ ...database.GetOptions) (*database.Object, error) {
					return nil, &database.ErrNotFound{ID: id}
				}).AnyTimes()
			if tt.wantCode == "" && tt.wantError == "" {
				databaseClient.EXPECT().Query(gomock.Any(), gomock.Any()).Return(&database.ObjectQueryResult{}, nil).AnyTimes()
				databaseClient.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).
					DoAndReturn(func(ctx context.Context, obj *database.Object, _ ...database.SaveOptions) error {
						obj.ETag = "new-resource-etag"
						obj.Data = envDataModel
						return nil
					})
			}

			t.Setenv(kubeutil.TargetKubeconfigEnvVar, "")
			kubeClient := k8sutil.NewFakeKubeClient(nil, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}})
			var controlPlaneClient client.Client = kubeClient
			namespaceClient := kubeClient
			if tt.targetUID != "" {
				require.NoError(t, kubeClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "control-plane"}}))
				controlPlaneServer := k8sutil.NewNamespaceAPIServer(t, kubeClient)
				controlPlaneClient, err = kubeutil.NewRuntimeClient(&rest.Config{Host: controlPlaneServer.URL})
				require.NoError(t, err)
				if tt.targetUID != "control-plane" {
					namespaceClient = k8sutil.NewFakeKubeClient(nil, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}})
					if tt.targetUID != "unreadable" {
						require.NoError(t, namespaceClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: tt.targetUID}}))
					}
				}
				targetServer := k8sutil.NewNamespaceAPIServer(t, namespaceClient)
				require.NotEqual(t, controlPlaneServer.URL, targetServer.URL)
				path := filepath.Join(t.TempDir(), "target.kubeconfig")
				k8sutil.WriteKubeconfig(t, path, "target", map[string]string{"target": targetServer.URL})
				t.Setenv(kubeutil.TargetKubeconfigEnvVar, path)
			}
			ctl, err := NewCreateOrUpdateEnvironmentv20250801preview(ctrl.Options{
				DatabaseClient: databaseClient,
				KubeClient:     controlPlaneClient,
				Authorization:  tt.opts,
			})
			require.NoError(t, err)

			resp, err := ctl.Run(ctx, w, req)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				return
			}
			if tt.wantCode != "" {
				denied, ok := errors.AsType[*authz.DeniedError](err)
				require.True(t, ok, "expected a denial, got %v", err)
				require.Equal(t, tt.wantCode, denied.Code)
				require.Equal(t, authz.RuleControlPlaneNamespace, denied.Rule)
				return
			}
			require.NoError(t, err)
			require.NoError(t, resp.Apply(ctx, w, req))
			require.Equal(t, http.StatusOK, w.Result().StatusCode)
			if tt.wantUnavailable {
				ns := &corev1.Namespace{}
				require.NoError(t, namespaceClient.Get(ctx, client.ObjectKey{Name: "default"}, ns))
				require.Empty(t, ns.Labels, "an unidentified target must be treated as in off mode")
			}
			if tt.targetUID == "external" {
				ns := &corev1.Namespace{}
				require.NoError(t, namespaceClient.Get(ctx, client.ObjectKey{Name: "default"}, ns))
				require.Equal(t, tt.opts.PodSecurityLabels("application"), ns.Labels)
				require.NoError(t, kubeClient.Get(ctx, client.ObjectKey{Name: "default"}, ns))
				require.Empty(t, ns.Labels, "the control-plane namespace must not be relabeled")
			}

			wouldDeny := logs.FilterField(zap.String(authz.LogFieldRule, authz.RuleControlPlaneNamespace)).FilterField(zap.Bool(authz.LogFieldWouldDeny, true))
			require.Equal(t, tt.wantWouldDeny, wouldDeny.FilterField(zap.String(authz.LogFieldCode, v1.CodeAdmissionPolicyDenied)).Len() == 1)
			require.Equal(t, tt.wantUnavailable, wouldDeny.FilterField(zap.String(authz.LogFieldCode, v1.CodeAuthorizationUnavailable)).Len() == 1)
		})
	}
}

type fakeNamespaceEnsurer struct {
	requests []credentialbroker.KubernetesNamespaceRequest
	result   credentialbroker.KubernetesNamespace
	err      error
	// defaultNamespace answers ResolveDefault requests.
	defaultNamespace string
}

func (f *fakeNamespaceEnsurer) EnsureKubernetesNamespace(_ context.Context, request credentialbroker.KubernetesNamespaceRequest) (*credentialbroker.KubernetesNamespace, error) {
	f.requests = append(f.requests, request)
	if f.err != nil {
		return nil, f.err
	}
	if request.ResolveDefault {
		return &credentialbroker.KubernetesNamespace{Namespace: f.defaultNamespace}, nil
	}
	return &f.result, nil
}

// In enforce UCP validates the environment namespace on the deployment target and applies the
// control-plane-namespace rule there, so the frontend neither reads a cluster nor denies the
// control-plane namespace name itself. The namespace and its radius-template RoleBinding must
// already exist: UCP creates neither.
func TestCreateOrUpdateEnvironment_EnforceValidatesNamespaceThroughUCP(t *testing.T) {
	tests := []struct {
		name       string
		ensurer    *fakeNamespaceEnsurer
		wantStatus int
		wantCode   string
		wantError  string
		wantBody   string
	}{
		{name: "exists and bound", ensurer: &fakeNamespaceEnsurer{result: credentialbroker.KubernetesNamespace{UID: "uid", TemplateServiceAccount: "radius-deployers/radius-template-0123456789abcdef0123"}}, wantStatus: http.StatusOK},
		{name: "missing", ensurer: &fakeNamespaceEnsurer{}, wantStatus: http.StatusBadRequest, wantBody: "Namespace 'default' does not exist in the Kubernetes cluster. Please create it before proceeding."},
		{
			name: "template binding missing",
			ensurer: &fakeNamespaceEnsurer{result: credentialbroker.KubernetesNamespace{
				UID: "uid", TemplateServiceAccount: "radius-deployers/radius-template-0123456789abcdef0123", TemplateUnbound: true,
			}},
			wantStatus: http.StatusBadRequest,
			wantBody:   "Namespace 'default' has no RoleBinding that grants ClusterRole 'radius-template' to service account 'radius-deployers/radius-template-0123456789abcdef0123'.",
		},
		{name: "UCP admission denial", ensurer: &fakeNamespaceEnsurer{err: &credentialbroker.ResponseError{StatusCode: http.StatusForbidden, Code: v1.CodeAdmissionPolicyDenied}}, wantCode: v1.CodeAdmissionPolicyDenied},
		{name: "UCP failure", ensurer: &fakeNamespaceEnsurer{err: errors.New("unavailable")}, wantError: "unavailable"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mctrl := gomock.NewController(t)
			databaseClient := database.NewMockClient(mctrl)
			envInput, envDataModel, _ := getTestModelsv20250801preview()
			w := httptest.NewRecorder()
			req, err := rpctest.NewHTTPRequestFromJSON(t.Context(), http.MethodPut, testHeaderfilev20250801preview, envInput)
			require.NoError(t, err)
			ctx := rpctest.NewARMRequestContext(req)

			databaseClient.EXPECT().Get(gomock.Any(), testRecipePackID).Return(testRecipePackObject(), nil).AnyTimes()
			databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).
				DoAndReturn(func(ctx context.Context, id string, _ ...database.GetOptions) (*database.Object, error) {
					return nil, &database.ErrNotFound{ID: id}
				}).AnyTimes()
			databaseClient.EXPECT().Query(gomock.Any(), gomock.Any()).Return(&database.ObjectQueryResult{}, nil).AnyTimes()
			if tt.wantStatus == http.StatusOK {
				databaseClient.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).
					DoAndReturn(func(ctx context.Context, obj *database.Object, _ ...database.SaveOptions) error {
						obj.ETag = "new-resource-etag"
						obj.Data = envDataModel
						return nil
					})
			}

			// The control-plane namespace matches the environment's, and no cluster client is set.
			ctl, err := NewCreateOrUpdateEnvironmentv20250801preview(ctrl.Options{
				DatabaseClient: databaseClient,
				Namespaces:     tt.ensurer,
				Authorization:  authz.Options{Mode: authz.ModeEnforce, ControlPlaneNamespace: "default"},
			})
			require.NoError(t, err)

			resp, err := ctl.Run(ctx, w, req)
			require.Equal(t, []credentialbroker.KubernetesNamespaceRequest{{
				Environment: v1.ARMRequestContextFromContext(ctx).ResourceID.String(), Namespace: "default", RequireTemplateBinding: true, PodSecurityLevel: "baseline",
			}}, tt.ensurer.requests)
			switch {
			case tt.wantError != "":
				require.ErrorContains(t, err, tt.wantError)
			case tt.wantCode != "":
				denied, ok := errors.AsType[*authz.DeniedError](err)
				require.True(t, ok, "expected a denial, got %v", err)
				require.Equal(t, tt.wantCode, denied.Code)
				require.Equal(t, authz.RuleControlPlaneNamespace, denied.Rule)
			default:
				require.NoError(t, err)
				require.NoError(t, resp.Apply(ctx, w, req))
				require.Equal(t, tt.wantStatus, w.Result().StatusCode)
				require.Contains(t, w.Body.String(), tt.wantBody)
			}
		})
	}
}

// In enforce the frontend holds no target kubeconfig, so an environment that omits its namespace
// takes the deployment target's default namespace that UCP resolves from its target kubeconfig.
func TestCreateOrUpdateEnvironment_EnforceDefaultsNamespaceThroughUCP(t *testing.T) {
	mctrl := gomock.NewController(t)
	databaseClient := database.NewMockClient(mctrl)
	envInput, envDataModel, _ := getTestModelsv20250801preview()
	envInput.Properties.Providers.Kubernetes.Namespace = nil
	w := httptest.NewRecorder()
	req, err := rpctest.NewHTTPRequestFromJSON(t.Context(), http.MethodPut, testHeaderfilev20250801preview, envInput)
	require.NoError(t, err)
	ctx := rpctest.NewARMRequestContext(req)

	databaseClient.EXPECT().Get(gomock.Any(), testRecipePackID).Return(testRecipePackObject(), nil).AnyTimes()
	databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, id string, _ ...database.GetOptions) (*database.Object, error) {
			return nil, &database.ErrNotFound{ID: id}
		}).AnyTimes()
	databaseClient.EXPECT().Query(gomock.Any(), gomock.Any()).Return(&database.ObjectQueryResult{}, nil).AnyTimes()
	var saved string
	databaseClient.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, obj *database.Object, _ ...database.SaveOptions) error {
			saved = obj.Data.(*datamodel.Environment_v20250801preview).Properties.Providers.Kubernetes.Namespace
			obj.ETag = "new-resource-etag"
			obj.Data = envDataModel
			return nil
		})

	ensurer := &fakeNamespaceEnsurer{defaultNamespace: "workloads", result: credentialbroker.KubernetesNamespace{UID: "uid"}}
	ctl, err := NewCreateOrUpdateEnvironmentv20250801preview(ctrl.Options{
		DatabaseClient: databaseClient,
		Namespaces:     ensurer,
		Authorization:  authz.Options{Mode: authz.ModeEnforce, ControlPlaneNamespace: "radius-system"},
	})
	require.NoError(t, err)

	resp, err := ctl.Run(ctx, w, req)
	require.NoError(t, err)
	require.NoError(t, resp.Apply(ctx, w, req))
	require.Equal(t, http.StatusOK, w.Result().StatusCode)
	environment := v1.ARMRequestContextFromContext(ctx).ResourceID.String()
	require.Equal(t, []credentialbroker.KubernetesNamespaceRequest{
		{Environment: environment, ResolveDefault: true},
		{Environment: environment, Namespace: "workloads", RequireTemplateBinding: true, PodSecurityLevel: "baseline"},
	}, ensurer.requests)
	require.Equal(t, "workloads", saved)
}

// A reference the environment's request names is validated before UCP ensures the namespace, so a
// rejected request creates no namespace that a corrected retry would see as pre-existing.
func TestCreateOrUpdateEnvironment_EnforceValidatesReferencesBeforeNamespace(t *testing.T) {
	mctrl := gomock.NewController(t)
	databaseClient := database.NewMockClient(mctrl)
	envInput, _, _ := getTestModelsv20250801preview()
	w := httptest.NewRecorder()
	req, err := rpctest.NewHTTPRequestFromJSON(t.Context(), http.MethodPut, testHeaderfilev20250801preview, envInput)
	require.NoError(t, err)
	ctx := rpctest.NewARMRequestContext(req)

	databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, id string, _ ...database.GetOptions) (*database.Object, error) {
			return nil, &database.ErrNotFound{ID: id}
		}).AnyTimes()
	databaseClient.EXPECT().Query(gomock.Any(), gomock.Any()).Return(&database.ObjectQueryResult{}, nil).AnyTimes()

	ensurer := &fakeNamespaceEnsurer{result: credentialbroker.KubernetesNamespace{UID: "uid", Created: true}}
	ctl, err := NewCreateOrUpdateEnvironmentv20250801preview(ctrl.Options{
		DatabaseClient: databaseClient,
		Namespaces:     ensurer,
		Authorization:  authz.Options{Mode: authz.ModeEnforce, ControlPlaneNamespace: "radius-system"},
	})
	require.NoError(t, err)

	resp, err := ctl.Run(ctx, w, req)
	require.NoError(t, err)
	require.NoError(t, resp.Apply(ctx, w, req))
	require.Equal(t, http.StatusBadRequest, w.Result().StatusCode)
	require.Contains(t, w.Body.String(), "could not be found")
	require.Empty(t, ensurer.requests, "a rejected reference must not ensure the namespace")
}

// In enforce UCP binds the environment's template identity in its namespace only while the live UID
// matches the one recorded here, so the environment records it only for a namespace Radius created
// for it and keeps it only while the live namespace is that same one.
func TestCreateOrUpdateEnvironment_EnforceRecordsOwnedNamespaceUID(t *testing.T) {
	tests := []struct {
		name     string
		ensured  credentialbroker.KubernetesNamespace
		previous *string
		wantUID  string
	}{
		{name: "created by Radius", ensured: credentialbroker.KubernetesNamespace{UID: "uid-1", Created: true}, wantUID: "uid-1"},
		{name: "pre-existing", ensured: credentialbroker.KubernetesNamespace{UID: "uid-1"}},
		{name: "kept while it matches", ensured: credentialbroker.KubernetesNamespace{UID: "uid-1"}, previous: new("uid-1"), wantUID: "uid-1"},
		{name: "recreated outside Radius", ensured: credentialbroker.KubernetesNamespace{UID: "uid-2"}, previous: new("uid-1")},
		{name: "pre-existing on update", ensured: credentialbroker.KubernetesNamespace{UID: "uid-1"}, previous: new("")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mctrl := gomock.NewController(t)
			databaseClient := database.NewMockClient(mctrl)
			envInput, _, _ := getTestModelsv20250801preview()
			w := httptest.NewRecorder()
			req, err := rpctest.NewHTTPRequestFromJSON(t.Context(), http.MethodPut, testHeaderfilev20250801preview, envInput)
			require.NoError(t, err)
			ctx := rpctest.NewARMRequestContext(req)
			resourceID := v1.ARMRequestContextFromContext(ctx).ResourceID.String()

			databaseClient.EXPECT().Get(gomock.Any(), testRecipePackID).Return(testRecipePackObject(), nil).AnyTimes()
			databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).
				DoAndReturn(func(ctx context.Context, id string, _ ...database.GetOptions) (*database.Object, error) {
					if id != resourceID || tt.previous == nil {
						return nil, &database.ErrNotFound{ID: id}
					}
					old := &datamodel.Environment_v20250801preview{
						BaseResource: v1.BaseResource{TrackedResource: v1.TrackedResource{ID: resourceID}},
						Properties: datamodel.EnvironmentProperties_v20250801preview{Providers: &datamodel.Providers_v20250801preview{
							Kubernetes: &datamodel.ProvidersKubernetes_v20250801preview{Namespace: "default", NamespaceUID: *tt.previous},
						}},
					}
					return &database.Object{Metadata: database.Metadata{ID: id, ETag: "old"}, Data: old}, nil
				}).AnyTimes()
			databaseClient.EXPECT().Query(gomock.Any(), gomock.Any()).Return(&database.ObjectQueryResult{}, nil).AnyTimes()
			var saved *datamodel.Environment_v20250801preview
			databaseClient.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(ctx context.Context, obj *database.Object, _ ...database.SaveOptions) error {
					saved = obj.Data.(*datamodel.Environment_v20250801preview)
					obj.ETag = "new-resource-etag"
					return nil
				})

			ctl, err := NewCreateOrUpdateEnvironmentv20250801preview(ctrl.Options{
				DatabaseClient: databaseClient,
				Namespaces:     &fakeNamespaceEnsurer{result: tt.ensured},
				Authorization:  authz.Options{Mode: authz.ModeEnforce, ControlPlaneNamespace: "radius-system"},
			})
			require.NoError(t, err)

			_, err = ctl.Run(ctx, w, req)
			require.NoError(t, err)
			require.NotNil(t, saved)
			require.Equal(t, tt.wantUID, saved.Properties.Providers.Kubernetes.NamespaceUID)
		})
	}
}
