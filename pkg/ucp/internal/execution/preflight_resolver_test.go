// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	pt "github.com/radius-project/radius/pkg/ucp/internal/execution/preflight/preflighttest"
	"github.com/stretchr/testify/require"
)

const (
	pfScope       = "/planes/radius/local/resourcegroups/dev"
	pfDeployment  = pfScope + "/providers/Microsoft.Resources/deployments/app"
	pfNested      = pfScope + "/providers/Microsoft.Resources/deployments/inner"
	pfApplication = pfScope + "/providers/Applications.Core/applications/app"
	pfEnvironment = pfScope + "/providers/Applications.Core/environments/env"
	pfContainer   = pfScope + "/providers/Applications.Core/containers/web"
	pfDatabase    = pfScope + "/providers/Applications.Datastores/redisCaches/db"
	pfSecret      = pfScope + "/providers/Applications.Core/secretStores/s"
)

func pfBody(secret string) []byte {
	return []byte(`{"location":"global","properties":{"mode":"Incremental","providerconfig":{"radius":{"type":"Radius","value":{"scope":"` + pfScope + `"}}},` +
		`"template":{"parameters":{"password":{"type":"secureString"}}},"parameters":{"password":{"value":"` + secret + `"}}},"tags":null}`)
}

func pfRequest(body []byte) *http.Request {
	return httptest.NewRequest(http.MethodPut, pfDeployment+"?api-version=2020-10-01", strings.NewReader(string(body)))
}

func str(s string) *string { return &s }

// pfOperations is a complete expansion that exercises every approvable kind.
func pfOperations() []pt.Operation {
	app := pt.Op(preflight.KindWrite, pfApplication)
	app.References = []pt.Reference{pt.Ref(preflight.ReferenceRead, pfEnvironment)}
	web := pt.Op(preflight.KindWrite, pfContainer)
	web.References = []pt.Reference{pt.Ref(preflight.ReferenceDependency, pfApplication)}
	web.DependsOn = []string{"app"}
	list := pt.Ref(preflight.ReferenceAction, pfSecret)
	list.ActionName = str("listSecrets")
	inner := pt.Op(preflight.KindNestedDeployment, pfNested)
	db := pt.Op(preflight.KindWrite, pfDatabase)
	db.References = []pt.Reference{list}
	inner.Children = []pt.Operation{db}
	read := pt.Op(preflight.KindRead, pfSecret)
	return []pt.Operation{app, web, inner, read}
}

// pfEngine serves the deployment-engine preflight contract for ops.
func pfEngine(t *testing.T, ops func() []pt.Operation, mutate func(*pt.Result)) *pt.Server {
	return pt.NewServer(t, func(w http.ResponseWriter, req pt.Request) {
		result := pt.Respond(pfDeployment, req.Body, ops())
		if mutate != nil {
			mutate(&result)
		}
		pt.JSON(w, http.StatusOK, result)
	})
}

func pfResolver(t *testing.T, server *pt.Server, now time.Time) *PreflightResolver {
	t.Helper()
	client, err := preflight.NewClient(server.URL, http.DefaultTransport, time.Second)
	require.NoError(t, err)
	r, err := NewPreflightResolver(map[string]PreflightClient{"local": client}, func() time.Time { return now })
	require.NoError(t, err)
	return r
}

func TestPreflightResolverExpand(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	server := pfEngine(t, pfOperations, nil)
	body := pfBody("s1")
	req := pfRequest(body)
	plan, err := pfResolver(t, server, now).Expand(t.Context(), req)
	require.NoError(t, err)

	input, err := preflight.ParseInput(body)
	require.NoError(t, err)
	expected := pt.Respond(pfDeployment, body, pfOperations())
	require.Equal(t, WorkBounds{
		Application: pfApplication, Environment: pfEnvironment,
		TemplateDigest: input.Digest, ExpansionDigest: expected.ExpansionDigest,
	}, plan.Bounds)
	require.Equal(t, []Route{
		{http.MethodPut, pfDeployment},
		{http.MethodPut, pfApplication},
		{http.MethodPut, pfContainer},
		{http.MethodPut, pfNested},
		{http.MethodPut, pfDatabase},
		{http.MethodPost, pfSecret + "/listSecrets"},
	}, plan.Requests)
	require.Equal(t, []Route{
		{http.MethodGet, pfEnvironment},
		{http.MethodGet, pfSecret},
	}, plan.Reads, "engine reads are read prerequisites, not executable routes")
	require.Empty(t, plan.Checks)
	require.Equal(t, now.Add(DefaultLifetime), plan.ExpiresAt)

	require.Equal(t, []pt.Request{{
		Method: http.MethodPost, Path: pfDeployment + "/preflight", Query: "api-version=2020-10-01",
		ContentType: "application/json", Body: body,
	}}, server.Requests(), "UCP sends the exact body it will PUT")
	restored, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	require.Equal(t, body, restored, "the deployment body is still readable")
}

func TestPreflightResolverSecureParameterSets(t *testing.T) {
	t.Parallel()
	body := []byte(strings.ReplaceAll(string(pfBody("s1")), "password", "key"))
	for name, tc := range map[string]struct {
		names []string
		valid bool
	}{
		"ASCII case":       {names: []string{"KEY"}, valid: true},
		"duplicate":        {names: []string{"key", "KEY"}},
		"missing":          {names: []string{}},
		"unexpected":       {names: []string{"other"}},
		"empty":            {names: []string{""}},
		"Unicode folding":  {names: []string{"\u212aey"}},
		"Unicode distinct": {names: []string{"k\u00e9y"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := pfEngine(t, pfOperations, func(r *pt.Result) { r.SecureParameterNames = tc.names })
			plan, err := pfResolver(t, server, time.Now()).Expand(t.Context(), pfRequest(body))
			if tc.valid {
				require.NoError(t, err)
				require.NotEmpty(t, plan.Requests)
				return
			}
			require.ErrorContains(t, err, "secure parameters do not match")
			require.Empty(t, plan.Requests)
			require.Empty(t, plan.Bounds)
		})
	}

	t.Run("wide reordered successful response", func(t *testing.T) {
		const count = 2048
		var declarations strings.Builder
		for i := range count {
			if i != 0 {
				declarations.WriteByte(',')
			}
			fmt.Fprintf(&declarations, `"p%d":{"type":"secureString"}`, i)
		}
		wide := []byte(strings.Replace(string(pfBody("s1")), `"password":{"type":"secureString"}`, declarations.String(), 1))
		wide = []byte(strings.Replace(string(wide), `"password":{"value":"s1"}`, "", 1))
		server := pfEngine(t, pfOperations, func(r *pt.Result) {
			for i, j := 0, len(r.SecureParameterNames)-1; i < j; i, j = i+1, j-1 {
				r.SecureParameterNames[i], r.SecureParameterNames[j] = r.SecureParameterNames[j], r.SecureParameterNames[i]
			}
			for i := range r.SecureParameterNames {
				r.SecureParameterNames[i] = strings.ToUpper(r.SecureParameterNames[i])
			}
			require.Len(t, r.SecureParameterNames, count)
		})
		plan, err := pfResolver(t, server, time.Now()).Expand(t.Context(), pfRequest(wide))
		require.NoError(t, err)
		require.NotEmpty(t, plan.Requests)
		input, err := preflight.ParseInput(wide)
		require.NoError(t, err)
		require.Equal(t, input.Digest, plan.Bounds.TemplateDigest)
	})
}

func TestPreflightResolverCanonicalIdentity(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*pt.Result)
		deny   string
	}{
		"ASCII deployment case": {change: func(r *pt.Result) {
			r.Deployment.ID = strings.ToUpper(r.Deployment.ID)
			r.Deployment.Scope = strings.ToUpper(r.Deployment.Scope)
		}},
		"long s deployment": {change: func(r *pt.Result) {
			r.Deployment.ID = strings.Replace(r.Deployment.ID, "Resources", "Re\u017fources", 1)
		}, deny: "describes another deployment"},
		"long s scope": {change: func(r *pt.Result) {
			r.Deployment.Scope = strings.Replace(r.Deployment.Scope, "resourcegroups", "re\u017fourcegroups", 1)
		}, deny: "describes another deployment"},
		"long s operation type": {change: func(r *pt.Result) {
			r.Deployment.Operations[1].Type = str("Applications.Core/container\u017f")
		}, deny: "type does not match"},
		"long s nested type": {change: func(r *pt.Result) {
			r.Deployment.Operations[2].ID = str(strings.Replace(pfNested, "Resources", "Re\u017fources", 1))
			r.Deployment.Operations[2].Type = nil
		}, deny: "is not a deployment"},
		"long s distinct applications": {change: func(r *pt.Result) {
			r.Deployment.Operations[0].ID = str(pfApplication + "s")
			r.Deployment.Operations[1].References[0].ID = str(pfApplication + "s")
			r.Deployment.Operations = append(r.Deployment.Operations, pt.Op(preflight.KindWrite, pfApplication+"\u017f"))
		}, deny: ErrPlanScope.Error()},
		"Kelvin canonical applications": {change: func(r *pt.Result) {
			r.Deployment.Operations[0].ID = str(pfApplication + "key")
			r.Deployment.Operations[1].References[0].ID = str(pfApplication + "key")
			r.Deployment.Operations = append(r.Deployment.Operations, pt.Op(preflight.KindWrite, pfApplication+"\u212aey"))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := pfEngine(t, pfOperations, func(r *pt.Result) {
				tc.change(r)
				r.Seal()
			})
			plan, err := pfResolver(t, server, time.Now()).Expand(t.Context(), pfRequest(pfBody("s1")))
			require.Len(t, server.Requests(), 1)
			if tc.deny != "" {
				require.ErrorContains(t, err, tc.deny)
				require.Empty(t, plan.Requests)
				require.Empty(t, plan.Bounds)
				return
			}
			require.NoError(t, err)
			require.NotEmpty(t, plan.Requests)
		})
	}
}

func BenchmarkSecureParameterSetComparison(b *testing.B) {
	for _, count := range []int{128, 256, 4096} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			request, response := make([]string, count), make([]string, count)
			for i := range count {
				request[i] = fmt.Sprintf("parameter%d", i)
				response[count-1-i] = strings.ToUpper(request[i])
			}
			b.ResetTimer()
			for b.Loop() {
				if !sameFold(response, request) {
					b.Fatal("valid secure parameter names did not match")
				}
			}
		})
	}
}

// recordingClient captures the context the resolver calls preflight with.
type recordingClient struct {
	ctx    context.Context
	result *preflight.Result
	err    error
}

func (c *recordingClient) Preflight(ctx context.Context, _ string, _ []byte) (*preflight.Result, error) {
	c.ctx = ctx
	return c.result, c.err
}

func TestPreflightResolverCallsUnbound(t *testing.T) {
	t.Parallel()
	client := &recordingClient{err: errors.New("engine unavailable")}
	r, err := NewPreflightResolver(map[string]PreflightClient{"Local": client}, time.Now)
	require.NoError(t, err)
	ctx := WithRoutedOperation(t.Context(), &model.Operation{ID: "op"})
	_, err = r.Expand(ctx, pfRequest(pfBody("s1")))
	require.ErrorContains(t, err, "engine unavailable")
	_, bound := client.ctx.Value(routedOperationKey{}).(routedOperation)
	require.False(t, bound, "preflight is not routed work for the caller's operation")

	_, _, err = r.Callback(t.Context(), pfRequest(nil))
	require.ErrorIs(t, err, ErrAdapterUnavailable)
}

func TestPreflightResolverUnusablePlaneShadowsClient(t *testing.T) {
	t.Parallel()
	client := &recordingClient{}
	r, err := NewPreflightResolver(map[string]PreflightClient{"local": client}, time.Now)
	require.NoError(t, err)
	_, err = r.WithUnusablePlanes("LOCAL").Expand(t.Context(), pfRequest(pfBody("s1")))
	require.ErrorIs(t, err, ErrAdapterUnavailable)
	require.Nil(t, client.ctx, "a plane with an unusable endpoint never reaches an engine")
}

// A plane with no deployment engine client is an unavailable adapter for that
// plane even while another plane has a client, as when work is missing.
func TestPreflightResolverPlaneWithoutClient(t *testing.T) {
	t.Parallel()
	client := &recordingClient{}
	r, err := NewPreflightResolver(map[string]PreflightClient{"other": client}, time.Now)
	require.NoError(t, err)
	_, err = r.Expand(t.Context(), pfRequest(pfBody("s1")))
	var unusable *UnusablePlaneError
	require.ErrorAs(t, err, &unusable)
	require.Equal(t, "local", unusable.Plane)
	require.Nil(t, client.ctx)
}

// TestPreflightAuthorityUnusablePlane checks that a deployment in a plane whose
// engine endpoint UCP cannot use reaches the caller as an unavailable adapter
// that names the plane, through the authority and the serialized response,
// while an engine failure that wraps the same sentinel stays generic.
func TestPreflightAuthorityUnusablePlane(t *testing.T) {
	const endpoint = "http://bicep-de.radius-system.svc:6443?token=s3cret"
	f, a := newAuthorityFixture(t)
	parent, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	client := &recordingClient{}
	r, err := NewPreflightResolver(map[string]PreflightClient{"local": client}, func() time.Time { return *f.now })
	require.NoError(t, err)
	a.options.Work = r.WithUnusablePlanes("LOCAL")

	for api, issue := range map[string]func(*http.Request) error{
		"root": func(req *http.Request) error {
			_, err := a.Issue(t.Context(), req)
			return err
		},
		"nested": func(req *http.Request) error {
			_, err := a.IssueNested(t.Context(), parent.ID, req)
			return err
		},
	} {
		req := pfRequest(pfBody("s1"))
		err := issue(req)
		require.ErrorIs(t, err, ErrAdapterUnavailable, api)
		var denied *authz.DeniedError
		require.False(t, errors.As(err, &denied), "%s: a configuration error is not an authorization denial", api)

		w := httptest.NewRecorder()
		require.NoError(t, ErrorResponse(t.Context(), err, req.Method, req.URL.Path).Apply(t.Context(), w, req))
		requireHTTPCode(t, w, http.StatusServiceUnavailable, CodeExecutionAdapterUnavailable)
		require.Contains(t, w.Body.String(), `\"local\"`, api)
		require.NotContains(t, w.Body.String(), "bicep-de", api)
	}
	require.Nil(t, client.ctx, "an unusable plane never reaches an engine")

	// An engine failure that happens to wrap the sentinel keeps the generic
	// response, so its text, such as an endpoint, is never exposed.
	client = &recordingClient{err: fmt.Errorf("post %s: %w", endpoint, ErrAdapterUnavailable)}
	a.options.Work, err = NewPreflightResolver(map[string]PreflightClient{"local": client}, func() time.Time { return *f.now })
	require.NoError(t, err)
	req := pfRequest(pfBody("s1"))
	_, err = a.Issue(t.Context(), req)
	requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
	w := httptest.NewRecorder()
	require.NoError(t, ErrorResponse(t.Context(), err, req.Method, req.URL.Path).Apply(t.Context(), w, req))
	requireHTTPCode(t, w, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable)
	require.NotContains(t, w.Body.String(), "s3cret")
}

func TestPreflightResolverDenies(t *testing.T) {
	t.Parallel()
	withOps := func(change func([]pt.Operation) []pt.Operation) func() []pt.Operation {
		return func() []pt.Operation { return change(pfOperations()) }
	}
	unknown := func(reason string) func() []pt.Operation {
		return withOps(func(ops []pt.Operation) []pt.Operation {
			op := pt.Op(preflight.KindWrite, pfContainer)
			op.ID, op.Unknown = nil, &pt.Unknown{Reason: reason, KnownScope: str(pfScope)}
			return append(ops, op)
		})
	}
	cases := map[string]struct {
		ops    func() []pt.Operation
		mutate func(*pt.Result)
		req    func() *http.Request
		handle func(w http.ResponseWriter, req pt.Request)
	}{
		"deferred name":       {ops: unknown("deferredName")},
		"deferred parameters": {ops: unknown("deferredParameters")},
		"secret reference":    {ops: unknown("secretReference")},
		"linked template":     {ops: unknown("linkedTemplateNotFetched")},
		"expansion limit":     {ops: unknown("expansionLimitReached")},
		"unaddressable scope": {ops: unknown("unaddressableScope")},
		"unresolved identity": {ops: unknown("unresolvedIdentity")},
		"nested unknown": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			op := pt.Op(preflight.KindWrite, pfContainer)
			op.ID, op.Unknown = nil, &pt.Unknown{Reason: "deferredName"}
			ops[2].Children = append(ops[2].Children, op)
			return ops
		})},
		"unsupported kind": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			op := pt.Op(preflight.KindUnsupported, pfContainer)
			op.Method = nil
			return append(ops, op)
		})},
		"skipped kind": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			op := pt.Op(preflight.KindSkipped, pfContainer)
			op.Method = nil
			return append(ops, op)
		})},
		"method does not match kind": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			ops[1].Method = str(http.MethodGet)
			return ops
		})},
		"null method": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			ops[1].Method = nil
			return ops
		})},
		"type does not match id": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			ops[1].Type = str("Applications.Core/gateways")
			return ops
		})},
		"children on a write": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			ops[1].Children = []pt.Operation{pt.Op(preflight.KindWrite, pfDatabase)}
			return ops
		})},
		"nested deployment of another type": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			ops[2].ID, ops[2].Type = str(pfDatabase), nil
			return ops
		})},
		"action without name": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			return append(ops, pt.Op(preflight.KindAction, pfSecret))
		})},
		"action name on a write": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			ops[1].ActionName = str("listSecrets")
			return ops
		})},
		"invalid action name": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			op := pt.Op(preflight.KindAction, pfSecret)
			op.ActionName = str("list/../secrets")
			return append(ops, op)
		})},
		"read reference without id": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			ops[1].References = append(ops[1].References, pt.Reference{Kind: preflight.ReferenceRead, SymbolicName: str("x")})
			return ops
		})},
		"action reference without name": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			ops[1].References = append(ops[1].References, pt.Ref(preflight.ReferenceAction, pfSecret))
			return ops
		})},
		"non-UCP id": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			return append(ops, pt.Op(preflight.KindWrite, "/subscriptions/s/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/a"))
		})},
		"escaped id": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			return append(ops, pt.Op(preflight.KindWrite, pfScope+"/providers/Applications.Core/containers/w%2Fx"))
		})},
		"scope id": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			op := pt.Op(preflight.KindWrite, pfScope)
			op.Type = nil
			return append(ops, op)
		})},
		"trailing slash id": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			op := pt.Op(preflight.KindWrite, pfContainer)
			op.ID = str(pfContainer + "/")
			return append(ops, op)
		})},
		"dependency with malformed id": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			ops[1].References = append(ops[1].References, pt.Ref(preflight.ReferenceDependency, "web"))
			return ops
		})},
		"no environment": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			ops[0].References = []pt.Reference{}
			return ops
		})},
		"two applications": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			return append(ops, pt.Op(preflight.KindRead, pfApplication+"2"))
		})},
		"two environments": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			return append(ops, pt.Op(preflight.KindRead, pfEnvironment+"2"))
		})},
		"input digest mismatch": {mutate: func(r *pt.Result) {
			r.InputDigest = "sha256:" + strings.Repeat("0", 64)
		}},
		"secure parameters mismatch": {mutate: func(r *pt.Result) { r.SecureParameterNames = []string{} }},
		"extra secure parameter": {mutate: func(r *pt.Result) {
			r.SecureParameterNames = append(r.SecureParameterNames, "other")
		}},
		"other deployment": {mutate: func(r *pt.Result) {
			r.Deployment.ID = pfNested
			r.Seal()
		}},
		"broader scope": {mutate: func(r *pt.Result) {
			r.Deployment.Scope = "/planes/radius/local"
			r.Seal()
		}},
		"incomplete flag": {mutate: func(r *pt.Result) { r.Complete = false }},
		"expansion digest mismatch": {mutate: func(r *pt.Result) {
			r.ExpansionDigest = "sha256:" + strings.Repeat("0", 64)
		}},
		"invalid deployment": {handle: func(w http.ResponseWriter, _ pt.Request) { pt.InvalidDeployment(w, "Invalid") }},
		"side effect blocked": {handle: func(w http.ResponseWriter, _ pt.Request) {
			pt.InvalidDeployment(w, "PreflightSideEffectBlocked")
		}},
		"engine error": {handle: func(w http.ResponseWriter, _ pt.Request) { w.WriteHeader(http.StatusBadGateway) }},
		"GET request": {req: func() *http.Request {
			return httptest.NewRequest(http.MethodGet, pfDeployment+"?api-version=2020-10-01", nil)
		}},
		"other api version": {req: func() *http.Request {
			return httptest.NewRequest(http.MethodPut, pfDeployment+"?api-version=2022-09-01", strings.NewReader(string(pfBody("s1"))))
		}},
		"extra query": {req: func() *http.Request {
			return httptest.NewRequest(http.MethodPut, pfDeployment+"?api-version=2020-10-01&x=1", strings.NewReader(string(pfBody("s1"))))
		}},
		"escaped path": {req: func() *http.Request {
			return httptest.NewRequest(http.MethodPut, pfScope+"/providers/Microsoft.Resources/deployments/a%2Fb?api-version=2020-10-01",
				strings.NewReader(string(pfBody("s1"))))
		}},
		"not a deployment": {req: func() *http.Request {
			return httptest.NewRequest(http.MethodPut, pfContainer+"?api-version=2020-10-01", strings.NewReader(string(pfBody("s1"))))
		}},
		"unconfigured plane": {req: func() *http.Request {
			return httptest.NewRequest(http.MethodPut, strings.Replace(pfDeployment, "/local/", "/other/", 1)+"?api-version=2020-10-01",
				strings.NewReader(string(pfBody("s1"))))
		}},
		"complete mode": {req: func() *http.Request {
			return pfRequest([]byte(strings.Replace(string(pfBody("s1")), "Incremental", "Complete", 1)))
		}},
		"oversized body": {req: func() *http.Request {
			return pfRequest([]byte(`{"properties":{"mode":"Incremental","template":{"x":"` + strings.Repeat("x", int(model.MaxRoutedBodyBytes)) + `"}}}`))
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ops := tc.ops
			if ops == nil {
				ops = pfOperations
			}
			var server *pt.Server
			if tc.handle != nil {
				server = pt.NewServer(t, tc.handle)
			} else {
				server = pfEngine(t, ops, tc.mutate)
			}
			req := pfRequest(pfBody("s1"))
			if tc.req != nil {
				req = tc.req()
			}
			_, err := pfResolver(t, server, time.Now()).Expand(t.Context(), req)
			require.Error(t, err)
		})
	}
}

// TestPreflightAuthorityIssue checks that a real Authority records the
// preflight approval with both digests and the mapped permissions.
func TestPreflightAuthorityIssue(t *testing.T) {
	expansions := 0
	server := pt.NewServer(t, func(w http.ResponseWriter, req pt.Request) {
		ops := pfOperations()
		expansions++
		if expansions > 1 {
			// The engine derived a different name from a changed secure value.
			ops[1].ID = str(pfContainer + "2")
		}
		pt.JSON(w, http.StatusOK, pt.Respond(pfDeployment, req.Body, ops))
	})
	f, a := newAuthorityFixture(t)
	a.options.Work = pfResolver(t, server, *f.now)

	first, err := a.Issue(t.Context(), pfRequest(pfBody("s1")))
	require.NoError(t, err)
	input, err := preflight.ParseInput(pfBody("s1"))
	require.NoError(t, err)
	require.Equal(t, input.Digest, first.Approval.TemplateDigest)
	require.Equal(t, pt.Respond(pfDeployment, pfBody("s1"), pfOperations()).ExpansionDigest, first.Approval.ExpansionDigest)
	require.Equal(t, pfApplication, first.Approval.Application)
	require.Equal(t, pfEnvironment, first.Approval.Environment)
	for _, bound := range []model.ActionTarget{
		{Action: "Microsoft.Resources/deployments/write", Target: strings.ToLower(pfDeployment)},
		{Action: "Applications.Core/containers/write", Target: strings.ToLower(pfContainer)},
		{Action: "Applications.Core/environments/read", Target: strings.ToLower(pfEnvironment)},
		{Action: "Applications.Datastores/redisCaches/write", Target: strings.ToLower(pfDatabase)},
		{Action: "Applications.Core/secretStores/listSecrets/action", Target: strings.ToLower(pfSecret)},
	} {
		require.Contains(t, first.Approval.Bounds, bound)
	}
	read := model.ActionTarget{Action: "Applications.Core/environments/read", Target: strings.ToLower(pfEnvironment)}
	require.NotContains(t, first.Approval.Routes, read, "an engine read is a prerequisite, not an executable route")
	require.Contains(t, first.Approval.Routes, model.ActionTarget{Action: "Applications.Core/containers/write", Target: strings.ToLower(pfContainer)})

	second, err := a.Issue(t.Context(), pfRequest(pfBody("s2")))
	require.NoError(t, err)
	require.Equal(t, first.Approval.TemplateDigest, second.Approval.TemplateDigest, "a secure value is not part of the input digest")
	require.NotEqual(t, first.Approval.ExpansionDigest, second.Approval.ExpansionDigest, "a different expansion is different work")

	server = pt.NewServer(t, func(w http.ResponseWriter, _ pt.Request) { pt.InvalidDeployment(w, "PreflightSideEffectBlocked") })
	a.options.Work = pfResolver(t, server, *f.now)
	_, err = a.Issue(t.Context(), pfRequest(pfBody("s1")))
	var invalid *invalidRequestError
	require.ErrorAs(t, err, &invalid)
}

func TestCallbackRequiresExpansionDigest(t *testing.T) {
	f, a := newAuthorityFixture(t)
	f.bounds.ExpansionDigest = "sha256:" + strings.Repeat("1", 64)
	f.plan.Bounds = f.bounds
	record, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	require.Equal(t, f.bounds.ExpansionDigest, record.Approval.ExpansionDigest)
	require.NoError(t, a.CheckCallback(t.Context(), record.ID, authorityRequest()))

	for _, digest := range []string{"", "sha256:" + strings.Repeat("2", 64)} {
		f.bounds.ExpansionDigest = digest
		requireAuthorityCode(t, a.CheckCallback(t.Context(), record.ID, authorityRequest()), v1.CodeGrantScopeExceeded)
	}

	f.plan.Bounds.ExpansionDigest = "sha256:ABC"
	_, err = a.Issue(t.Context(), authorityRequest())
	requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
}

func TestPreflightSecureDeploymentOutputs(t *testing.T) {
	const permission = "Microsoft.Resources/deployments/listOutputsWithSecureValues/action"
	for _, approved := range []bool{false, true} {
		t.Run(fmt.Sprintf("approved=%t", approved), func(t *testing.T) {
			ops := func() []pt.Operation {
				operations := pfOperations()
				if approved {
					action := pt.Op(preflight.KindAction, pfNested)
					action.ActionName = str("listOutputsWithSecureValues")
					operations = append(operations, action)
				}
				return operations
			}
			f, a := newAuthorityFixture(t)
			a.options.Work = pfResolver(t, pfEngine(t, ops, nil), *f.now)
			record, err := a.Issue(t.Context(), pfRequest(pfBody("secret-sentinel")))
			require.NoError(t, err)
			check := authorization.Check{Permission: permission, Target: strings.ToLower(pfNested)}
			bound := model.ActionTarget{Action: permission, Target: strings.ToLower(pfNested)}
			if approved {
				require.Contains(t, record.Approval.Bounds, bound)
				require.Contains(t, f.policyChecks, check)
			} else {
				require.NotContains(t, record.Approval.Bounds, bound)
			}
			// A later callback resolver supplies the already pinned bounds.
			f.bounds = approvedBounds(record.Approval)
			a.options.Work = f
			callback := httptest.NewRequest(http.MethodPost, pfNested+"/listOutputsWithSecureValues?api-version=2025-04-01", nil)
			err = a.CheckCallback(t.Context(), record.ID, callback)
			if approved {
				require.NoError(t, err)
				require.Contains(t, f.policyChecks, check)
				f.denied = true
				requireAuthorityCode(t, a.CheckCallback(t.Context(), record.ID, callback), v1.CodeAuthorizationFailed)
			} else {
				requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
			}
		})
	}
}

func TestPreflightAuthorityIncompleteIsCallerError(t *testing.T) {
	const secret = "secret-preflight-sentinel"
	for _, entry := range []string{"operation", "nested operation", "property", "nested property"} {
		t.Run(entry, func(t *testing.T) {
			reason := "deferredName"
			if strings.Contains(entry, "property") {
				reason = "secureValue"
			}
			ops := func() []pt.Operation {
				operations := pfOperations()
				op := pt.Op(preflight.KindWrite, pfContainer)
				unknown := &pt.Unknown{Reason: reason, Detail: str(secret), KnownScope: str(secret)}
				if strings.Contains(entry, "property") {
					ref := pt.Prop("properties.application", pfApplication)
					ref.ID, ref.Unknown = nil, unknown
					op.References = []pt.Reference{ref}
				} else {
					op.ID, op.Unknown = nil, unknown
					op.SymbolicName = str(secret)
				}
				if strings.HasPrefix(entry, "nested") {
					operations[2].Children = append(operations[2].Children, op)
				} else {
					operations = append(operations, op)
				}
				return operations
			}
			f, a := newAuthorityFixture(t)
			parent, err := a.Issue(t.Context(), authorityRequest())
			require.NoError(t, err)
			a.options.Work = pfResolver(t, pfEngine(t, ops, nil), *f.now)
			for api, issue := range map[string]func(*http.Request) error{
				"root": func(req *http.Request) error {
					record, err := a.Issue(t.Context(), req)
					require.Nil(t, record)
					return err
				},
				"nested": func(req *http.Request) error {
					record, err := a.IssueNested(t.Context(), parent.ID, req)
					require.Nil(t, record)
					return err
				},
			} {
				req := pfRequest(pfBody(secret))
				err := issue(req)
				var invalid *invalidRequestError
				require.ErrorAs(t, err, &invalid, api)
				w := httptest.NewRecorder()
				require.NoError(t, ErrorResponse(t.Context(), err, req.Method, req.URL.Path).Apply(t.Context(), w, req))
				requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
				require.Contains(t, w.Body.String(), reason)
				require.NotContains(t, w.Body.String(), secret)
				require.NotContains(t, w.Body.String(), "Try again later")
				require.Empty(t, w.Header().Get("Retry-After"))
			}
		})
	}
}

func TestPreflightAuthorityEngineErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		code   string
		want   int
	}{
		{"invalid deployment", 400, "Invalid", 400},
		{"side effect", 400, "PreflightSideEffectBlocked", 400},
		{"engine failure", 500, "Invalid", 503},
		{"unknown rejection", 400, "secret-error-code", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := pt.NewServer(t, func(w http.ResponseWriter, _ pt.Request) {
				pt.JSON(w, tc.status, map[string]any{"error": map[string]any{"code": tc.code, "message": "secret-message"}})
			})
			f, a := newAuthorityFixture(t)
			a.options.Work = pfResolver(t, server, *f.now)
			req := pfRequest(pfBody("secret-parameter"))
			_, err := a.Issue(t.Context(), req)
			require.Error(t, err)
			w := httptest.NewRecorder()
			require.NoError(t, ErrorResponse(t.Context(), err, req.Method, req.URL.Path).Apply(t.Context(), w, req))
			code := v1.CodeInvalid
			if tc.want == http.StatusServiceUnavailable {
				code = v1.CodeAuthorizationUnavailable
			}
			requireHTTPCode(t, w, tc.want, code)
			require.NotContains(t, w.Body.String(), "secret-")
		})
	}
}

func TestPreflightAuthorityAssociationsAreCallerError(t *testing.T) {
	const secret = "secret-association-name"
	for _, missing := range []bool{false, true} {
		for _, kind := range []string{"application", "environment"} {
			t.Run(fmt.Sprintf("%s/missing=%t", kind, missing), func(t *testing.T) {
				ops := func() []pt.Operation {
					operations := pfOperations()
					if missing {
						if kind == "application" {
							operations = operations[1:]
							operations[0].References = []pt.Reference{}
						} else {
							operations[0].References = []pt.Reference{}
						}
					} else {
						id := pfApplication
						if kind == "environment" {
							id = pfEnvironment
						}
						operations = append(operations, pt.Op(preflight.KindRead, id+secret))
					}
					return operations
				}
				f, a := newAuthorityFixture(t)
				parent, err := a.Issue(t.Context(), authorityRequest())
				require.NoError(t, err)
				a.options.Work = pfResolver(t, pfEngine(t, ops, nil), *f.now)
				for api, issue := range map[string]func(*http.Request) (*model.Record, error){
					"root": func(req *http.Request) (*model.Record, error) {
						return a.Issue(t.Context(), req)
					},
					"nested": func(req *http.Request) (*model.Record, error) {
						return a.IssueNested(t.Context(), parent.ID, req)
					},
				} {
					req := pfRequest(pfBody(secret))
					record, err := issue(req)
					require.Nil(t, record, api)
					require.ErrorIs(t, err, ErrPlanScope, api)
					w := httptest.NewRecorder()
					require.NoError(t, ErrorResponse(t.Context(), err, req.Method, req.URL.Path).Apply(t.Context(), w, req))
					requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
					require.Contains(t, w.Body.String(), "exactly one application and one environment")
					require.NotContains(t, w.Body.String(), secret)
					require.NotContains(t, w.Body.String(), "Try again later")
					require.Empty(t, w.Header().Get("Retry-After"))
				}
			})
		}
	}
	t.Run("input digest mismatch remains unavailable", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		server := pfEngine(t, pfOperations, func(result *pt.Result) {
			result.InputDigest = "sha256:" + strings.Repeat("0", 64)
		})
		a.options.Work = pfResolver(t, server, *f.now)
		req := pfRequest(pfBody(secret))
		record, err := a.Issue(t.Context(), req)
		require.Nil(t, record)
		requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
		w := httptest.NewRecorder()
		require.NoError(t, ErrorResponse(t.Context(), err, req.Method, req.URL.Path).Apply(t.Context(), w, req))
		requireHTTPCode(t, w, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable)
		require.NotContains(t, w.Body.String(), secret)
	})
}

func TestPreflightRejectsUnboundCredentialWrites(t *testing.T) {
	const secret = "credential-reference-sentinel"
	for _, resource := range []struct {
		typ, path, credential string
	}{
		{"Applications.Core/gateways", "properties.tls.certificateFrom", pfSecret},
		{"Radius.Core/bicepSettings", "properties.registryAuthentications['registry.example'].basicAuthSecretId", pfScope + "/providers/Radius.Security/secrets/" + secret},
		{"Radius.Core/terraformSettings", "properties.terraformrc.credentials['registry.example'].secret", pfScope + "/providers/Radius.Security/secrets/" + secret},
	} {
		for _, variant := range []string{"direct", "nested", "no references", "no type", "mixed case"} {
			t.Run(resource.typ+"/"+variant, func(t *testing.T) {
				ops := func() []pt.Operation {
					operations := pfOperations()
					typ := resource.typ
					if variant == "mixed case" {
						typ = strings.ToUpper(typ)
					}
					op := pt.Op(preflight.KindWrite, pfScope+"/providers/"+typ+"/target")
					op.References = []pt.Reference{pt.Prop(resource.path, resource.credential)}
					if variant == "no references" {
						op.References = []pt.Reference{}
					}
					if variant == "no type" {
						op.Type = nil
					}
					if variant == "nested" {
						operations[2].Children = append(operations[2].Children, op)
					} else {
						operations = append(operations, op)
					}
					return operations
				}
				f, a := newAuthorityFixture(t)
				parent, err := a.Issue(t.Context(), authorityRequest())
				require.NoError(t, err)
				a.options.Work = pfResolver(t, pfEngine(t, ops, nil), *f.now)
				for api, issue := range map[string]func(*http.Request) (*model.Record, error){
					"root": func(req *http.Request) (*model.Record, error) { return a.Issue(t.Context(), req) },
					"nested": func(req *http.Request) (*model.Record, error) {
						return a.IssueNested(t.Context(), parent.ID, req)
					},
				} {
					req := pfRequest(pfBody(secret))
					record, err := issue(req)
					require.Nil(t, record, api)
					require.ErrorIs(t, err, ErrUnboundCredentialWrite, api)
					var invalid *invalidRequestError
					require.ErrorAs(t, err, &invalid, api)
					w := httptest.NewRecorder()
					require.NoError(t, ErrorResponse(t.Context(), err, req.Method, req.URL.Path).Apply(t.Context(), w, req))
					requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
					require.Contains(t, w.Body.String(), "credential-reference permission checks")
					require.NotContains(t, w.Body.String(), secret)
					require.NotContains(t, w.Body.String(), resource.credential)
					require.NotContains(t, w.Body.String(), "Try again later")
					require.Empty(t, w.Header().Get("Retry-After"))
				}
			})
		}
		t.Run(resource.typ+"/read", func(t *testing.T) {
			ops := func() []pt.Operation {
				return append(pfOperations(), pt.Op(preflight.KindRead, pfScope+"/providers/"+resource.typ+"/target"))
			}
			f, a := newAuthorityFixture(t)
			a.options.Work = pfResolver(t, pfEngine(t, ops, nil), *f.now)
			record, err := a.Issue(t.Context(), pfRequest(pfBody(secret)))
			require.NoError(t, err)
			require.Contains(t, record.Approval.Bounds, model.ActionTarget{
				Action: resource.typ + "/read", Target: strings.ToLower(pfScope + "/providers/" + resource.typ + "/target"),
			})
		})
	}
}

func TestNewPreflightResolverRejects(t *testing.T) {
	t.Parallel()
	client := &recordingClient{}
	for name, clients := range map[string]map[string]PreflightClient{
		"none":      nil,
		"nil":       {"local": nil},
		"bad plane": {"a/b": client},
		"duplicate": {"local": client, "LOCAL": client},
	} {
		_, err := NewPreflightResolver(clients, time.Now)
		require.Error(t, err, name)
	}
	_, err := NewPreflightResolver(map[string]PreflightClient{"local": client}, nil)
	require.Error(t, err)
}

// pfLegacyOperations writes only a container whose body names the
// application and environment, as legacy Applications.Core templates do.
func pfLegacyOperations() []pt.Operation {
	web := pt.Op(preflight.KindWrite, pfContainer)
	web.References = []pt.Reference{
		pt.Prop("properties.application", pfApplication),
		pt.Prop("properties.environment", pfEnvironment),
		pt.Prop("properties.connections.db.source", pfDatabase),
		pt.Prop("properties.environment", pfEnvironment),
	}
	return []pt.Operation{web}
}

func TestPreflightResolverRejectsUnboundPropertyReferences(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	server := pfEngine(t, pfLegacyOperations, nil)
	plan, err := pfResolver(t, server, now).Expand(t.Context(), pfRequest(pfBody("s1")))
	require.ErrorIs(t, err, ErrUnboundPropertyWrite)
	require.Empty(t, plan)

	plan, err = pfResolver(t, pfEngine(t, pfOperations, nil), now).Expand(t.Context(), pfRequest(pfBody("s1")))
	require.NoError(t, err)
	require.Nil(t, plan.Bounds.PropertyReferences, "no property references is nil, not empty")
}

func TestPreflightResolverPropertyReferenceDenies(t *testing.T) {
	t.Parallel()
	legacy := func(refs ...pt.Reference) func() []pt.Operation {
		return func() []pt.Operation {
			ops := pfLegacyOperations()
			ops[0].References = append(ops[0].References, refs...)
			return ops
		}
	}
	// raw rewrites the first property reference as the engine would send it.
	raw := func(change func(ref map[string]any)) func(w http.ResponseWriter, req pt.Request) {
		return func(w http.ResponseWriter, req pt.Request) {
			result := pt.Respond(pfDeployment, req.Body, pfLegacyOperations())
			data, err := json.Marshal(result)
			require.NoError(t, err)
			var out map[string]any
			require.NoError(t, json.Unmarshal(data, &out))
			deployment := out["deployment"].(map[string]any)
			change(deployment["operations"].([]any)[0].(map[string]any)["references"].([]any)[0].(map[string]any))
			digest, err := preflight.Digest(must(json.Marshal(deployment)))
			require.NoError(t, err)
			out["expansionDigest"] = digest
			pt.JSON(w, http.StatusOK, out)
		}
	}
	readWithProperty := func() []pt.Operation {
		ops := pfLegacyOperations()
		read := pt.Op(preflight.KindRead, pfSecret)
		read.References = []pt.Reference{pt.Prop("properties.environment", pfEnvironment)}
		return append(ops, read)
	}
	cases := map[string]struct {
		ops    func() []pt.Operation
		handle func(w http.ResponseWriter, req pt.Request)
	}{
		"unknown property":          {ops: legacy(pt.UnknownProp("properties.environment", "deferredValue"))},
		"secure value property":     {ops: legacy(pt.UnknownProp("properties.environment", "secureValue"))},
		"secret reference property": {ops: legacy(pt.UnknownProp("properties.environment", "secretReference"))},
		"two environments":          {ops: legacy(pt.Prop("properties.other", pfEnvironment+"2"))},
		"two applications":          {ops: legacy(pt.Prop("properties.other", pfApplication+"2"))},
		"subscription id": {ops: legacy(pt.Prop("properties.storage",
			"/subscriptions/s/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/a"))},
		"other plane":        {ops: legacy(pt.Prop("properties.bucket", "/planes/aws/aws/accounts/1/regions/r/providers/AWS.S3/Bucket/b"))},
		"malformed id":       {ops: legacy(pt.Prop("properties.target", "/planes/radius/local/resourcegroups"))},
		"escaped id":         {ops: legacy(pt.Prop("properties.target", pfScope+"/providers/Applications.Core/containers/a%2Fb"))},
		"property on a read": {ops: readWithProperty},
		"missing path field": {handle: raw(func(ref map[string]any) { delete(ref, "path") })},
		"missing unknown":    {handle: raw(func(ref map[string]any) { delete(ref, "unknown") })},
		"extra field":        {handle: raw(func(ref map[string]any) { ref["value"] = pfEnvironment })},
		"invalid path":       {handle: raw(func(ref map[string]any) { ref["path"] = "environment" })},
		"incomplete property": {handle: raw(func(ref map[string]any) {
			ref["id"], ref["unknown"] = nil, map[string]any{"reason": "secureValue", "knownScope": nil, "detail": nil}
		})},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var server *pt.Server
			if tc.handle != nil {
				server = pt.NewServer(t, tc.handle)
			} else {
				server = pfEngine(t, tc.ops, nil)
			}
			_, err := pfResolver(t, server, time.Now()).Expand(t.Context(), pfRequest(pfBody("s1")))
			require.Error(t, err)
		})
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// TestPreflightResolverDeploymentEngineResponses serves responses the real
// deployment engine (b1b8f0b0) returned for these bodies.
func TestPreflightResolverDeploymentEngineResponses(t *testing.T) {
	t.Parallel()
	var vectors struct {
		Inputs []struct {
			Name string `json:"name"`
			Body string `json:"body"`
		} `json:"inputs"`
		Response   string `json:"response"`
		Properties []struct {
			Name     string `json:"name"`
			Body     string `json:"body"`
			Response string `json:"response"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(must(os.ReadFile("preflight/testdata/de_vectors.json")), &vectors))
	const (
		scope      = "/planes/radius/local/resourceGroups/rg"
		deployment = scope + "/providers/Microsoft.Resources/deployments/d"
	)
	expand := func(body, response string) (DeploymentPlan, error) {
		server := pt.NewServer(t, func(w http.ResponseWriter, _ pt.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write([]byte(response))
		})
		req := httptest.NewRequest(http.MethodPut, deployment+"?api-version=2020-10-01", strings.NewReader(body))
		return pfResolver(t, server, time.Now()).Expand(t.Context(), req)
	}

	plan, err := expand(vectors.Inputs[0].Body, vectors.Response)
	require.ErrorIs(t, err, ErrUnboundPropertyWrite)
	require.Empty(t, plan)

	for _, v := range vectors.Properties {
		plan, err := expand(v.Body, v.Response)
		switch v.Name {
		case "property-literal":
			require.ErrorIs(t, err, ErrUnboundPropertyWrite)
			require.Empty(t, plan)
		case "property-secure":
			require.Error(t, err, "a secure-derived id denies")
		default:
			t.Fatalf("unexpected vector %q", v.Name)
		}
	}
}

func TestPreflightAuthorityRejectsUnboundPropertyReferences(t *testing.T) {
	for _, ref := range []pt.Reference{
		pt.Prop("properties.environment", pfEnvironment),
		pt.Prop("properties.application", pfApplication),
		pt.Prop("properties.connections.db.source", pfDatabase),
	} {
		for _, nested := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/nested=%t", *ref.Path, nested), func(t *testing.T) {
				ops := func() []pt.Operation {
					operations := pfOperations()
					op := pt.Op(preflight.KindWrite, pfContainer)
					op.References = []pt.Reference{ref}
					if nested {
						operations[2].Children = append(operations[2].Children, op)
					} else {
						operations = append(operations, op)
					}
					return operations
				}
				f, a := newAuthorityFixture(t)
				a.options.Work = pfResolver(t, pfEngine(t, ops, nil), *f.now)
				req := pfRequest(pfBody("s1"))
				record, err := a.Issue(t.Context(), req)
				require.Nil(t, record)
				require.ErrorIs(t, err, ErrUnboundPropertyWrite)
				w := httptest.NewRecorder()
				require.NoError(t, ErrorResponse(t.Context(), err, req.Method, req.URL.Path).Apply(t.Context(), w, req))
				requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
				require.NotContains(t, w.Body.String(), *ref.ID)
			})
		}
	}
}

// TestCallbackRequiresPropertyReferences checks that a callback must resolve
// the same property references the record approved.
func TestCallbackRequiresPropertyReferences(t *testing.T) {
	f, a := newAuthorityFixture(t)
	refs := []model.PropertyReference{
		{Source: authorityTarget, Path: "properties.environment", Target: f.bounds.Environment},
		{Source: authorityTarget, Path: "properties.application", Target: f.bounds.Application},
	}
	f.bounds.PropertyReferences = refs
	f.plan.Bounds = f.bounds
	record, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	require.Equal(t, refs, record.Approval.PropertyReferences)
	require.NoError(t, a.CheckCallback(t.Context(), record.ID, authorityRequest()))

	for _, changed := range [][]model.PropertyReference{nil, refs[:1], {refs[1], refs[0]}} {
		f.bounds.PropertyReferences = changed
		requireAuthorityCode(t, a.CheckCallback(t.Context(), record.ID, authorityRequest()), v1.CodeGrantScopeExceeded)
	}

	f.plan.Bounds.PropertyReferences = []model.PropertyReference{}
	_, err = a.Issue(t.Context(), authorityRequest())
	requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
}

var _ WorkResolver = (*PreflightResolver)(nil)

// TestPreflightAuthorityMalformedDeployment checks that a deployment UCP can
// reject locally is a caller error that names no value, not an outage, and is
// never sent to the deployment engine.
func TestPreflightAuthorityMalformedDeployment(t *testing.T) {
	const secret = "s3cr3t-value"
	server := pfEngine(t, pfOperations, nil)
	f, a := newAuthorityFixture(t)
	parent, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	a.options.Work = pfResolver(t, server, *f.now)

	for name, body := range map[string]string{
		"non-object template": `{"properties":{"mode":"Incremental","template":[],"parameters":{}}}`,
		"complete mode":       strings.Replace(string(pfBody("s1")), "Incremental", "Complete", 1),
		"value case variants": strings.Replace(string(pfBody(secret)), `{"value":"`+secret+`"}`, `{"value":"`+secret+`","Value":"`+secret+`"}`, 1),
		"duplicate key":       `{"properties":{"mode":"Incremental","mode":"Incremental"}}`,
		"empty body":          ``,
		"too large":           `{"x":"` + strings.Repeat("a", int(model.MaxRoutedBodyBytes)) + `"}`,
	} {
		for api, issue := range map[string]func() error{
			"root": func() error {
				_, err := a.Issue(t.Context(), pfRequest([]byte(body)))
				return err
			},
			"nested": func() error {
				_, err := a.IssueNested(t.Context(), parent.ID, pfRequest([]byte(body)))
				return err
			},
		} {
			err := issue()
			var invalid *invalidRequestError
			require.ErrorAs(t, err, &invalid, "%s %s", name, api)
			require.ErrorIs(t, err, ErrMalformedDeployment, "%s %s", name, api)
			require.NotContains(t, invalid.Error(), secret, "%s %s", name, api)
		}
	}
	require.Empty(t, server.Requests())

	// A deterministic engine rejection of a well-formed deployment is also a caller error.
	rejecting := pt.NewServer(t, func(w http.ResponseWriter, _ pt.Request) { pt.InvalidDeployment(w, "Invalid") })
	a.options.Work = pfResolver(t, rejecting, *f.now)
	_, err = a.Issue(t.Context(), pfRequest(pfBody("s1")))
	var invalid *invalidRequestError
	require.ErrorAs(t, err, &invalid)
	require.NotErrorIs(t, err, ErrMalformedDeployment)
}
