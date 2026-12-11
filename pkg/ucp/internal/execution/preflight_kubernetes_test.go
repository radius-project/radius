// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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

// A Kubernetes extension operation is approved only in the namespace of an
// environment the deployment binds; here the existing environment's.
func TestPreflightKubernetesOperations(t *testing.T) {
	t.Parallel()
	write := kubernetesOp(preflight.KindWrite, pfConfigMap).WithBody(`{"data":{"a":"b"}}`)
	write.References = []pt.Reference{pt.Ref(preflight.ReferenceDependency, pfApplication)}
	unknown := kubernetesOp(preflight.KindWrite, pfConfigMap)
	unknown.ID, unknown.Unknown = nil, &pt.Unknown{Reason: "unresolvedIdentity"}
	for name, test := range map[string]struct {
		op     pt.Operation
		reason string // empty when approved
	}{
		"write":                {op: write},
		"write without a body": {op: kubernetesOp(preflight.KindWrite, pfConfigMap)},
		"existing read":        {op: kubernetesOp(preflight.KindRead, pfConfigMap)},
		"another namespace":    {op: kubernetesOp(preflight.KindWrite, "/planes/kubernetes/local/namespaces/other-env/providers/core/ConfigMap/settings"), reason: ErrKubernetesNamespaceUnbound.Error()},
		"cluster-scoped":       {op: kubernetesOp(preflight.KindWrite, pfClusterRole), reason: ErrKubernetesNamespaceUnbound.Error()},
		"unknown namespace":    {op: unknown, reason: "unresolvedIdentity"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, a := newAuthorityFixture(t)
			a.options.Environments = &fakeEnvironments{namespaces: map[string]string{pfEnvironment: "dev-app"}}
			ops := func() []pt.Operation { return append(pfOperations(), test.op) }
			a.options.Work = pfResolver(t, pfEngine(t, ops, nil), *f.now)
			req := pfRequest(pfBody("s1"))
			record, err := a.Issue(t.Context(), req)
			if test.reason == "" {
				require.NoError(t, err)
				require.Equal(t, []string{"dev-app"}, record.Approval.KubernetesNamespaces)
				return
			}
			require.Nil(t, record)
			w := httptest.NewRecorder()
			require.NoError(t, ErrorResponse(t.Context(), err, req.Method, req.URL.Path).Apply(t.Context(), w, req))
			requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
			require.Contains(t, w.Body.String(), test.reason)
		})
	}
}

// An environment the deployment writes binds the namespace its write names;
// an unusable one denies only a deployment with Kubernetes operations.
func TestPreflightKubernetesWrittenEnvironment(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	expand := func(environment string, extra ...pt.Operation) (DeploymentPlan, error) {
		env := pt.Op(preflight.KindWrite, pfEnvironment).WithBody(environment)
		ops := func() []pt.Operation { return append(append(pfOperations(), env), extra...) }
		return pfResolver(t, pfEngine(t, ops, nil), now).Expand(t.Context(), pfRequest(pfBody("s1")))
	}
	cm := kubernetesOp(preflight.KindWrite, pfConfigMap)

	plan, err := expand(`{"properties":{"compute":{"kind":"kubernetes","namespace":"dev-app"}}}`, cm)
	require.NoError(t, err)
	require.Equal(t, []KubernetesOperation{{Method: http.MethodPut, Namespace: "dev-app", Type: "core/ConfigMap", Name: "settings"}}, plan.Kubernetes)
	require.Equal(t, map[string]EnvironmentNamespace{strings.ToLower(pfEnvironment): {Name: "dev-app"}}, plan.EnvironmentNamespaces)

	plan, err = expand(`{"properties":{"compute":{"kind":"kubernetes","namespace":"dev-app"}}}`)
	require.NoError(t, err)
	require.Nil(t, plan.EnvironmentNamespaces, "a plan without Kubernetes operations carries no namespaces")

	invalid := `{"properties":{"compute":{"kind":"kubernetes","namespace":"Not_A_Namespace"}}}`
	_, err = expand(invalid)
	require.NoError(t, err)
	_, err = expand(invalid, cm)
	require.ErrorIs(t, err, ErrKubernetesNamespaceUnbound)
}

func TestEnvironmentKubernetesNamespace(t *testing.T) {
	t.Parallel()
	const core, radius = "Applications.Core/environments", "Radius.Core/environments"
	for name, tc := range map[string]struct {
		typ, body string
		namespace string
		defaulted bool
		err       bool
	}{
		"compute":               {typ: core, body: `{"properties":{"compute":{"kind":"kubernetes","namespace":"dev"}}}`, namespace: "dev"},
		"compute case variants": {typ: core, body: `{"properties":{"compute":{"kind":"kubernetes","namespace":"dev","Namespace":"dev"}}}`, namespace: "dev"},
		"conflicting variants":  {typ: core, body: `{"properties":{"compute":{"kind":"kubernetes","namespace":"dev","Namespace":"prod"}}}`, err: true},
		"other compute kind":    {typ: core, body: `{"properties":{"compute":{"kind":"aci","namespace":"dev"}}}`},
		"no compute":            {typ: core, body: `{"properties":{}}`},
		"provider":              {typ: radius, body: `{"properties":{"providers":{"kubernetes":{"namespace":"dev"}}}}`, namespace: "dev"},
		"provider default":      {typ: radius, body: `{"properties":{"providers":{"kubernetes":{}}}}`, defaulted: true},
		"no provider":           {typ: radius, body: `{"properties":{"providers":{}}}`},
		"invalid name":          {typ: radius, body: `{"properties":{"providers":{"kubernetes":{"namespace":"Dev"}}}}`, err: true},
		"not a string":          {typ: radius, body: `{"properties":{"providers":{"kubernetes":{"namespace":1}}}}`, err: true},
		"not an environment":    {typ: "Applications.Core/applications", body: `{}`, err: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			namespace, defaulted, err := EnvironmentKubernetesNamespace(tc.typ, []byte(tc.body))
			if tc.err {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.namespace, namespace)
			require.Equal(t, tc.defaulted, defaulted)
		})
	}
}

func TestAuthorityKubernetesNamespaces(t *testing.T) {
	t.Parallel()
	op := func(namespace string) KubernetesOperation {
		return KubernetesOperation{Method: http.MethodPut, Namespace: namespace, Type: "core/ConfigMap", Name: "settings"}
	}
	for name, tc := range map[string]struct {
		ops        []KubernetesOperation
		written    *EnvironmentNamespace
		stored     string
		storedErr  error
		noReader   bool
		defaultNS  string
		namespaces []string
		code       string
		invalid    bool
	}{
		"existing environment":       {ops: []KubernetesOperation{op("dev"), {Method: http.MethodGet, Namespace: "dev", Type: "core/Secret", Name: "s"}}, stored: "dev", namespaces: []string{"dev"}},
		"written environment":        {ops: []KubernetesOperation{op("new")}, written: &EnvironmentNamespace{Name: "new"}, stored: "dev", namespaces: []string{"new"}},
		"written default":            {ops: []KubernetesOperation{op("target")}, written: &EnvironmentNamespace{Defaulted: true}, defaultNS: "target", namespaces: []string{"target"}},
		"written without default":    {ops: []KubernetesOperation{op("target")}, written: &EnvironmentNamespace{Defaulted: true}, code: v1.CodeAuthorizationUnavailable},
		"written without Kubernetes": {ops: []KubernetesOperation{op("dev")}, written: &EnvironmentNamespace{}, stored: "dev", invalid: true},
		"another namespace":          {ops: []KubernetesOperation{op("dev"), op("other")}, stored: "dev", invalid: true},
		"environment without one":    {ops: []KubernetesOperation{op("default")}, invalid: true},
		"no environment reader":      {ops: []KubernetesOperation{op("dev")}, noReader: true, code: v1.CodeAuthorizationUnavailable},
		"missing environment":        {ops: []KubernetesOperation{op("dev")}, storedErr: ErrEnvironmentNotFound, code: v1.CodeGrantScopeExceeded},
		"unreadable environment":     {ops: []KubernetesOperation{op("dev")}, storedErr: errors.New("unavailable"), code: v1.CodeAuthorizationUnavailable},
		"no Kubernetes operations":   {stored: "dev"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, a := newAuthorityFixture(t)
			f.plan.Kubernetes = tc.ops
			if tc.written != nil {
				f.plan.EnvironmentNamespaces = map[string]EnvironmentNamespace{strings.ToLower(f.bounds.Environment): *tc.written}
			}
			if !tc.noReader {
				a.options.Environments = &fakeEnvironments{namespaces: map[string]string{f.bounds.Environment: tc.stored}, namespaceErr: tc.storedErr}
			}
			a.options.DefaultKubernetesNamespace = tc.defaultNS
			record, err := a.Issue(t.Context(), authorityRequest())
			switch {
			case tc.invalid:
				require.Nil(t, record)
				require.ErrorIs(t, err, ErrKubernetesNamespaceUnbound)
				_, ok := errors.AsType[*invalidRequestError](err)
				require.True(t, ok, "a namespace outside the environments is a caller error")
			case tc.code != "":
				require.Nil(t, record)
				requireAuthorityCode(t, err, tc.code)
			default:
				require.NoError(t, err)
				require.Equal(t, tc.namespaces, record.Approval.KubernetesNamespaces)
			}
		})
	}
}

// A nested deployment inherits its parent's approved namespaces and may use
// only those.
func TestAuthorityIssueNestedKubernetesNamespaces(t *testing.T) {
	t.Parallel()
	f, a := newAuthorityFixture(t)
	a.options.Environments = &fakeEnvironments{namespaces: map[string]string{f.bounds.Environment: "dev"}}
	f.plan.Kubernetes = []KubernetesOperation{{Method: http.MethodPut, Namespace: "dev", Type: "core/ConfigMap", Name: "settings"}}
	parent := issueParent(t, f, a)
	require.Equal(t, []string{"dev"}, parent.Approval.KubernetesNamespaces)

	child, err := a.IssueNested(t.Context(), parent.ID, authorityRequest())
	require.NoError(t, err)
	require.Equal(t, []string{"dev"}, child.Approval.KubernetesNamespaces)

	f.plan.Kubernetes = []KubernetesOperation{{Method: http.MethodPut, Namespace: "other", Type: "core/ConfigMap", Name: "settings"}}
	_, err = a.IssueNested(t.Context(), parent.ID, authorityRequest())
	requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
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
