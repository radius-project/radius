// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	pt "github.com/radius-project/radius/pkg/ucp/internal/execution/preflight/preflighttest"
	"github.com/stretchr/testify/require"
)

const (
	pfConfigMap   = "/planes/kubernetes/local/namespaces/dev-app/providers/core/ConfigMap/settings"
	pfClusterRole = "/planes/kubernetes/local/providers/rbac.authorization.k8s.io/ClusterRole/reader"
)

func TestKubernetesTarget(t *testing.T) {
	t.Parallel()
	k, err := kubernetesTarget(pfConfigMap)
	require.NoError(t, err)
	require.Equal(t, KubernetesOperation{Namespace: "dev-app", Type: "core/ConfigMap", Name: "settings"}, k)

	k, err = kubernetesTarget("/planes/kubernetes/local/namespaces/dev/providers/apps/Deployment/web")
	require.NoError(t, err)
	require.Equal(t, KubernetesOperation{Namespace: "dev", Type: "apps/Deployment", Name: "web"}, k)

	_, err = kubernetesTarget(pfClusterRole)
	require.ErrorIs(t, err, ErrKubernetesNamespaceUnbound, "a cluster-scoped kind has no namespace")
	for _, id := range []string{
		"/planes/kubernetes/local/namespaces/Dev/providers/core/ConfigMap/settings",
		"/planes/kubernetes/other/namespaces/dev/providers/core/ConfigMap/settings",
		"/planes/kubernetes/local/namespaces/dev/providers/core/configMap/settings",
		"/planes/kubernetes/local/namespaces/dev/providers/core/ConfigMap/settings/extra",
		"/planes/kubernetes/local/namespaces/dev/providers/core/ConfigMap/%2e%2e",
	} {
		_, err := kubernetesTarget(id)
		require.Error(t, err, id)
		require.NotErrorIs(t, err, ErrKubernetesNamespaceUnbound, id)
	}
}

// UCP binds no Kubernetes namespace to an environment yet, so every
// Kubernetes extension operation denies the deployment as a caller error.
func TestPreflightDeniesKubernetesOperations(t *testing.T) {
	t.Parallel()
	write := kubernetesOp(preflight.KindWrite, pfConfigMap).WithBody(`{"data":{"a":"b"}}`)
	write.References = []pt.Reference{pt.Ref(preflight.ReferenceDependency, pfApplication)}
	unknown := kubernetesOp(preflight.KindWrite, pfConfigMap)
	unknown.ID, unknown.Unknown = nil, &pt.Unknown{Reason: "unresolvedIdentity"}
	for name, test := range map[string]struct {
		op     pt.Operation
		reason string
	}{
		"write":                {op: write, reason: ErrKubernetesNamespaceUnbound.Error()},
		"write without a body": {op: kubernetesOp(preflight.KindWrite, pfConfigMap), reason: ErrKubernetesNamespaceUnbound.Error()},
		"existing read":        {op: kubernetesOp(preflight.KindRead, pfConfigMap), reason: ErrKubernetesNamespaceUnbound.Error()},
		"cluster-scoped":       {op: kubernetesOp(preflight.KindWrite, pfClusterRole), reason: ErrKubernetesNamespaceUnbound.Error()},
		"unknown namespace":    {op: unknown, reason: "unresolvedIdentity"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, a := newAuthorityFixture(t)
			ops := func() []pt.Operation { return append(pfOperations(), test.op) }
			a.options.Work = pfResolver(t, pfEngine(t, ops, nil), *f.now)
			req := pfRequest(pfBody("s1"))
			record, err := a.Issue(t.Context(), req)
			require.Nil(t, record)
			w := httptest.NewRecorder()
			require.NoError(t, ErrorResponse(t.Context(), err, req.Method, req.URL.Path).Apply(t.Context(), w, req))
			requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
			require.Contains(t, w.Body.String(), test.reason)
		})
	}
}

func TestPreflightRejectsMalformedKubernetesOperations(t *testing.T) {
	t.Parallel()
	action := kubernetesOp(preflight.KindAction, pfConfigMap)
	action.ActionName = str("list")
	wrongType := kubernetesOp(preflight.KindWrite, pfConfigMap)
	wrongType.Type = str("core/Secret")
	readRef := pt.Op(preflight.KindWrite, pfContainer)
	readRef.References = []pt.Reference{pt.Ref(preflight.ReferenceRead, pfConfigMap)}
	propRef := kubernetesOp(preflight.KindWrite, pfConfigMap)
	propRef.References = []pt.Reference{pt.Prop("data.app", pfApplication)}
	readBody := kubernetesOp(preflight.KindRead, pfConfigMap).WithBody(`{}`)
	otherExtension := kubernetesOp(preflight.KindWrite, pfConfigMap)
	otherExtension.Extension = str("Radius")
	for name, op := range map[string]pt.Operation{
		"action": action, "type mismatch": wrongType, "radius read of a Kubernetes target": readRef,
		"property reference": propRef, "read with a body": readBody,
		"no extension": pt.Op(preflight.KindWrite, pfConfigMap), "another extension": otherExtension,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ops := func() []pt.Operation { return append(pfOperations(), op) }
			_, err := pfResolver(t, pfEngine(t, ops, nil), time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)).Expand(t.Context(), pfRequest(pfBody("s1")))
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrKubernetesNamespaceUnbound)
		})
	}
}

// kubernetesOp is a Kubernetes extension operation as the engine reports it,
// without a body.
func kubernetesOp(kind, id string) pt.Operation {
	op := pt.Op(kind, id)
	op.Extension, op.Body = str(kubernetesExtension), nil
	return op
}
