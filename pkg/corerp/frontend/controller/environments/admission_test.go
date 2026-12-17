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

package environments

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/rpctest"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/kubeutil"
	rpv1 "github.com/radius-project/radius/pkg/rp/v1"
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
	}{
		{name: "off", opts: authz.Options{ControlPlaneNamespace: "default"}},
		{name: "dryRun", opts: authz.Options{Mode: authz.ModeDryRun, ControlPlaneNamespace: "default"}, wantWouldDeny: true},
		{name: "enforce", opts: authz.Options{Mode: authz.ModeEnforce, ControlPlaneNamespace: "default"}, wantCode: v1.CodeAdmissionPolicyDenied},
		{name: "enforce other namespace", opts: authz.Options{Mode: authz.ModeEnforce, ControlPlaneNamespace: "radius-system"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Legacy environments still create namespaces on the control-plane client.
			// A configured external target must not exempt these local operations.
			t.Setenv(kubeutil.TargetKubeconfigEnvVar, "external-kubeconfig-not-used-for-legacy-environment")
			mctrl := gomock.NewController(t)
			databaseClient := database.NewMockClient(mctrl)

			envInput, envDataModel, _ := getTestModels20231001preview()
			w := httptest.NewRecorder()
			req, err := rpctest.NewHTTPRequestFromJSON(t.Context(), http.MethodPut, testHeaderfile, envInput)
			require.NoError(t, err)
			core, logs := observer.New(zap.DebugLevel)
			ctx := logr.NewContext(rpctest.NewARMRequestContext(req), zapr.NewLogger(zap.New(core)))

			databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).
				DoAndReturn(func(ctx context.Context, id string, _ ...database.GetOptions) (*database.Object, error) {
					return nil, &database.ErrNotFound{ID: id}
				})
			if tt.wantCode == "" {
				databaseClient.EXPECT().Query(gomock.Any(), gomock.Any()).Return(&database.ObjectQueryResult{}, nil)
				databaseClient.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).
					DoAndReturn(func(ctx context.Context, obj *database.Object, _ ...database.SaveOptions) error {
						obj.ETag = "new-resource-etag"
						obj.Data = envDataModel
						return nil
					})
			}

			kubeClient := k8sutil.NewFakeKubeClient(nil)
			ctl, err := NewCreateOrUpdateEnvironment(ctrl.Options{DatabaseClient: databaseClient, KubeClient: kubeClient, Authorization: tt.opts})
			require.NoError(t, err)

			_, err = ctl.Run(ctx, w, req)
			nsErr := kubeClient.Get(ctx, client.ObjectKey{Name: "default"}, &corev1.Namespace{})
			if tt.wantCode != "" {
				denied, ok := errors.AsType[*authz.DeniedError](err)
				require.True(t, ok, "expected a denial, got %v", err)
				require.Equal(t, tt.wantCode, denied.Code)
				require.Equal(t, authz.RuleControlPlaneNamespace, denied.Rule)
				require.True(t, apierrors.IsNotFound(nsErr), "the namespace must not be created")
				return
			}
			require.NoError(t, err)
			require.NoError(t, nsErr)

			wouldDeny := logs.FilterField(zap.String(authz.LogFieldRule, authz.RuleControlPlaneNamespace)).FilterField(zap.Bool(authz.LogFieldWouldDeny, true))
			require.Equal(t, tt.wantWouldDeny, wouldDeny.Len() == 1)
		})
	}
}

type fakeNamespaceEnsurer struct {
	requests []credentialbroker.KubernetesNamespaceRequest
	result   *credentialbroker.KubernetesNamespace
	err      error
}

func (f *fakeNamespaceEnsurer) EnsureKubernetesNamespace(_ context.Context, request credentialbroker.KubernetesNamespaceRequest) (*credentialbroker.KubernetesNamespace, error) {
	f.requests = append(f.requests, request)
	if f.err != nil {
		return nil, f.err
	}
	if f.result != nil {
		return f.result, nil
	}
	return &credentialbroker.KubernetesNamespace{UID: "uid"}, nil
}

// In enforce UCP creates the environment namespace and applies the control-plane-namespace rule on
// the deployment target, so the frontend neither creates it locally nor denies the name itself.
func TestCreateOrUpdateEnvironment_EnforceEnsuresNamespaceThroughUCP(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantCode string
	}{
		{name: "created"},
		{name: "UCP admission denial", err: &credentialbroker.ResponseError{StatusCode: http.StatusForbidden, Code: v1.CodeAdmissionPolicyDenied}, wantCode: v1.CodeAdmissionPolicyDenied},
		{name: "UCP failure", err: errors.New("unavailable")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mctrl := gomock.NewController(t)
			databaseClient := database.NewMockClient(mctrl)
			envInput, envDataModel, _ := getTestModels20231001preview()
			w := httptest.NewRecorder()
			req, err := rpctest.NewHTTPRequestFromJSON(t.Context(), http.MethodPut, testHeaderfile, envInput)
			require.NoError(t, err)
			ctx := rpctest.NewARMRequestContext(req)

			databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).
				DoAndReturn(func(ctx context.Context, id string, _ ...database.GetOptions) (*database.Object, error) {
					return nil, &database.ErrNotFound{ID: id}
				})
			databaseClient.EXPECT().Query(gomock.Any(), gomock.Any()).Return(&database.ObjectQueryResult{}, nil)
			if tt.err == nil {
				databaseClient.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).
					DoAndReturn(func(ctx context.Context, obj *database.Object, _ ...database.SaveOptions) error {
						obj.ETag = "new-resource-etag"
						obj.Data = envDataModel
						return nil
					})
			}

			ensurer := &fakeNamespaceEnsurer{err: tt.err}
			kubeClient := k8sutil.NewFakeKubeClient(nil)
			ctl, err := NewCreateOrUpdateEnvironment(ctrl.Options{
				DatabaseClient: databaseClient, KubeClient: kubeClient, Namespaces: ensurer,
				Authorization: authz.Options{Mode: authz.ModeEnforce, ControlPlaneNamespace: "default"},
			})
			require.NoError(t, err)

			_, err = ctl.Run(ctx, w, req)
			require.Equal(t, []credentialbroker.KubernetesNamespaceRequest{{
				Environment: v1.ARMRequestContextFromContext(ctx).ResourceID.String(), Namespace: "default", Create: true, PodSecurityLevel: "baseline",
			}}, ensurer.requests)
			require.True(t, apierrors.IsNotFound(kubeClient.Get(ctx, client.ObjectKey{Name: "default"}, &corev1.Namespace{})), "the namespace must not be created locally")
			switch {
			case tt.wantCode != "":
				denied, ok := errors.AsType[*authz.DeniedError](err)
				require.True(t, ok, "expected a denial, got %v", err)
				require.Equal(t, tt.wantCode, denied.Code)
			case tt.err != nil:
				require.ErrorContains(t, err, "unavailable")
			default:
				require.NoError(t, err)
			}
		})
	}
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
			envInput, _, _ := getTestModels20231001preview()
			w := httptest.NewRecorder()
			req, err := rpctest.NewHTTPRequestFromJSON(t.Context(), http.MethodPut, testHeaderfile, envInput)
			require.NoError(t, err)
			ctx := rpctest.NewARMRequestContext(req)
			resourceID := v1.ARMRequestContextFromContext(ctx).ResourceID.String()

			databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).
				DoAndReturn(func(ctx context.Context, id string, _ ...database.GetOptions) (*database.Object, error) {
					if id != resourceID || tt.previous == nil {
						return nil, &database.ErrNotFound{ID: id}
					}
					old := &datamodel.Environment{
						BaseResource: v1.BaseResource{TrackedResource: v1.TrackedResource{ID: resourceID}},
						Properties: datamodel.EnvironmentProperties{Compute: rpv1.EnvironmentCompute{
							Kind:              rpv1.KubernetesComputeKind,
							KubernetesCompute: rpv1.KubernetesComputeProperties{Namespace: "default", NamespaceUID: *tt.previous},
						}},
					}
					return &database.Object{Metadata: database.Metadata{ID: id, ETag: "old"}, Data: old}, nil
				}).AnyTimes()
			databaseClient.EXPECT().Query(gomock.Any(), gomock.Any()).Return(&database.ObjectQueryResult{}, nil).AnyTimes()
			var saved *datamodel.Environment
			databaseClient.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(ctx context.Context, obj *database.Object, _ ...database.SaveOptions) error {
					saved = obj.Data.(*datamodel.Environment)
					obj.ETag = "new-resource-etag"
					return nil
				})

			ctl, err := NewCreateOrUpdateEnvironment(ctrl.Options{
				DatabaseClient: databaseClient, KubeClient: k8sutil.NewFakeKubeClient(nil), Namespaces: &fakeNamespaceEnsurer{result: &tt.ensured},
				Authorization: authz.Options{Mode: authz.ModeEnforce, ControlPlaneNamespace: "radius-system"},
			})
			require.NoError(t, err)

			_, err = ctl.Run(ctx, w, req)
			require.NoError(t, err)
			require.NotNil(t, saved)
			require.Equal(t, tt.wantUID, saved.Properties.Compute.KubernetesCompute.NamespaceUID)
		})
	}
}
