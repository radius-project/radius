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
		"unknown namespace":    {op: unknown, reason: "preflight is incomplete (unresolvedIdentity): a Kubernetes resource has no concrete metadata.name and namespace"},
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

// An Applications.Core application the deployment writes carries the
// namespace its kubernetesNamespace extension names, empty when it names
// none; an unusable one denies only a deployment with Kubernetes operations.
func TestPreflightKubernetesWrittenApplication(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	expand := func(application string, extra ...pt.Operation) (DeploymentPlan, error) {
		ops := func() []pt.Operation {
			base := pfOperations()
			base[0] = base[0].WithBody(application)
			return append(base, extra...)
		}
		return pfResolver(t, pfEngine(t, ops, nil), now).Expand(t.Context(), pfRequest(pfBody("s1")))
	}
	cm := kubernetesOp(preflight.KindWrite, pfConfigMap)

	plan, err := expand(`{"properties":{"environment":"env"}}`, cm)
	require.NoError(t, err)
	require.Equal(t, map[string]string{strings.ToLower(pfApplication): ""}, plan.ApplicationNamespaces)

	plan, err = expand(`{"properties":{"extensions":[{"kind":"kubernetesNamespace","namespace":"custom"}]}}`, cm)
	require.NoError(t, err)
	require.Equal(t, map[string]string{strings.ToLower(pfApplication): "custom"}, plan.ApplicationNamespaces)

	plan, err = expand(`{"properties":{"extensions":[{"kind":"kubernetesNamespace","namespace":"custom"}]}}`)
	require.NoError(t, err)
	require.Nil(t, plan.ApplicationNamespaces, "a plan without Kubernetes operations carries no namespaces")

	invalid := `{"properties":{"extensions":[{"kind":"kubernetesNamespace","namespace":"Not_A_Namespace"}]}}`
	_, err = expand(invalid)
	require.NoError(t, err)
	_, err = expand(invalid, cm)
	require.ErrorIs(t, err, ErrKubernetesNamespaceUnbound)
}

func TestApplicationNamespaceExtension(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		body, namespace string
		err             bool
	}{
		"none":                {body: `{"properties":{}}`},
		"other extension":     {body: `{"properties":{"extensions":[{"kind":"daprSidecar","appId":"a"}]}}`},
		"extension":           {body: `{"properties":{"extensions":[{"kind":"kubernetesNamespace","namespace":"custom"}]}}`, namespace: "custom"},
		"agreeing extensions": {body: `{"properties":{"extensions":[{"kind":"kubernetesNamespace","namespace":"custom"},{"kind":"kubernetesNamespace","Namespace":"custom"}]}}`, namespace: "custom"},
		"conflicting":         {body: `{"properties":{"extensions":[{"kind":"kubernetesNamespace","namespace":"a"},{"kind":"kubernetesNamespace","namespace":"b"}]}}`, err: true},
		"conflicting cases":   {body: `{"properties":{"Extensions":[{"kind":"kubernetesNamespace","namespace":"a"}],"extensions":[{"kind":"kubernetesNamespace","namespace":"b"}]}}`, err: true},
		"invalid name":        {body: `{"properties":{"extensions":[{"kind":"kubernetesNamespace","namespace":"Custom"}]}}`, err: true},
		"not a string":        {body: `{"properties":{"extensions":[{"kind":"kubernetesNamespace","namespace":1}]}}`, err: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			namespace, err := ApplicationNamespaceExtension([]byte(tc.body))
			if tc.err {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.namespace, namespace)
		})
	}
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
		// appWritten is the kubernetesNamespace extension namespace of the
		// plan's write of its application; nil when the plan does not write it.
		appWritten *string
		appStored  string
		appOwner   string
		appErr     error
		noApp      bool
		noEnv      bool
		message    string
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
		// A template of only Kubernetes extension resources binds no environment, and the
		// error tells the user how to bind one.
		"no environment": {ops: []KubernetesOperation{op("dev")}, stored: "dev", noEnv: true, invalid: true, message: "must also declare or reference a Radius environment or application"},
		// An application namespace Applications RP creates for the bound
		// application of the bound environment is bound too.
		"written application":                 {ops: []KubernetesOperation{op("dev-app")}, stored: "dev", appWritten: new(""), namespaces: []string{"dev-app"}},
		"written application extension":       {ops: []KubernetesOperation{op("custom")}, stored: "dev", appWritten: new("custom"), namespaces: []string{"custom"}},
		"written application and environment": {ops: []KubernetesOperation{op("dev-app"), op("dev")}, stored: "dev", appWritten: new(""), namespaces: []string{"dev", "dev-app"}},
		"written application other namespace": {ops: []KubernetesOperation{op("other")}, stored: "dev", appWritten: new(""), invalid: true},
		"written application, no env ns":      {ops: []KubernetesOperation{op("-app")}, appWritten: new(""), invalid: true},
		"existing application":                {ops: []KubernetesOperation{op("dev-app")}, stored: "dev", appStored: "dev-app", appOwner: "env", namespaces: []string{"dev-app"}},
		"existing application elsewhere":      {ops: []KubernetesOperation{op("dev-app")}, stored: "dev", appStored: "dev-app", appOwner: "other", invalid: true},
		"existing application other ns":       {ops: []KubernetesOperation{op("other")}, stored: "dev", appStored: "dev-app", appOwner: "env", invalid: true},
		"missing application":                 {ops: []KubernetesOperation{op("dev-app")}, stored: "dev", appErr: ErrApplicationNotFound, invalid: true},
		"unreadable application":              {ops: []KubernetesOperation{op("dev-app")}, stored: "dev", appErr: errors.New("unavailable"), code: v1.CodeAuthorizationUnavailable},
		"no bound application":                {ops: []KubernetesOperation{op("dev-app")}, stored: "dev", appWritten: new(""), noApp: true, invalid: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, a := newAuthorityFixture(t)
			f.plan.Kubernetes = tc.ops
			if tc.written != nil {
				f.plan.EnvironmentNamespaces = map[string]EnvironmentNamespace{strings.ToLower(f.bounds.Environment): *tc.written}
			}
			if tc.appWritten != nil {
				f.plan.ApplicationNamespaces = map[string]string{strings.ToLower(f.bounds.Application): *tc.appWritten}
			}
			if tc.noApp {
				f.plan.Bounds.Application = ""
			}
			if tc.noEnv {
				f.plan.Bounds.Environment, f.plan.Bounds.Environments, f.plan.Bounds.Application = "", nil, ""
			}
			if !tc.noReader {
				owner := ""
				if tc.appOwner != "" {
					owner = authorityScope + "/providers/Applications.Core/environments/" + tc.appOwner
				}
				a.options.Environments = &fakeEnvironments{
					namespaces: map[string]string{f.bounds.Environment: tc.stored}, namespaceErr: tc.storedErr,
					appNamespaces: map[string]string{f.bounds.Application: tc.appStored}, applicationEnvironment: owner, applicationErr: tc.appErr,
				}
			}
			a.options.DefaultKubernetesNamespace = tc.defaultNS
			record, err := a.Issue(t.Context(), authorityRequest())
			switch {
			case tc.invalid:
				require.Nil(t, record)
				require.ErrorIs(t, err, ErrKubernetesNamespaceUnbound)
				_, ok := errors.AsType[*invalidRequestError](err)
				require.True(t, ok, "a namespace outside the environments is a caller error")
				require.ErrorContains(t, err, tc.message)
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
