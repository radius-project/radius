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
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/rest"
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
	inner := pt.Op(preflight.KindNestedDeployment, pfNested).WithBody(nestedBody)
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
	r, err := NewPreflightResolver(map[string]PreflightClient{"local": client}, testCatalog(t), func() time.Time { return now })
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
		Applications: []string{pfApplication}, Environments: []string{pfEnvironment},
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
	require.ElementsMatch(t, []model.ApprovedBody{
		approvedBody(t, http.MethodPut, pfApplication, "{}"),
		approvedBody(t, http.MethodPut, pfContainer, "{}"),
		approvedBody(t, http.MethodPut, pfNested, nestedBody),
		approvedBody(t, http.MethodPut, pfDatabase, "{}"),
	}, plan.Bodies, "every write pins the body the engine reported")

	require.Equal(t, []pt.Request{{
		Method: http.MethodPost, Path: pfDeployment + "/preflight", Query: "api-version=2020-10-01",
		ContentType: "application/json", Body: body,
	}}, server.Requests(), "UCP sends the exact body it will PUT")
	restored, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	require.Equal(t, body, restored, "the deployment body is still readable")
}

// A secure parameter's value reaches the engine only in the deployment body
// UCP forwards. The engine reports it masked, and UCP pins only the masked
// body's digest and where the secure values go, so no plan, pin or record
// carries the value.
func TestPreflightResolverExpandKeepsSecureValuesOut(t *testing.T) {
	t.Parallel()
	const secret = "s3cret-7f3a91"
	masked := `{"properties":{"image":"x","password":{"$secure":true}}}`
	nestedMasked := `{"properties":{"mode":"Incremental","template":{},"parameters":{"password":{"value":{"$secure":true}}}}}`
	ops := func() []pt.Operation {
		app := pt.Op(preflight.KindWrite, pfApplication)
		app.References = []pt.Reference{pt.Ref(preflight.ReferenceRead, pfEnvironment)}
		web := pt.Op(preflight.KindWrite, pfContainer).WithBody(masked)
		web.References = []pt.Reference{pt.Ref(preflight.ReferenceDependency, pfApplication)}
		web.DependsOn = []string{"app"}
		inner := pt.Op(preflight.KindNestedDeployment, pfNested).WithBody(nestedMasked)
		return []pt.Operation{app, web, inner}
	}
	var responses [][]byte
	server := pt.NewServer(t, func(w http.ResponseWriter, req pt.Request) {
		data, err := json.Marshal(pt.Respond(pfDeployment, req.Body, ops()))
		require.NoError(t, err)
		responses = append(responses, data)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	})
	plan, err := pfResolver(t, server, time.Now()).Expand(t.Context(), pfRequest(pfBody(secret)))
	require.NoError(t, err)
	require.Len(t, responses, 1)
	require.NotContains(t, string(responses[0]), secret)
	require.Contains(t, string(server.Requests()[0].Body), secret, "the engine needs the value to deploy")

	require.Subset(t, plan.Bodies, []model.ApprovedBody{
		approvedBody(t, http.MethodPut, pfContainer, masked),
		approvedBody(t, http.MethodPut, pfNested, nestedMasked),
	})
	pinned := func(target string) model.ApprovedBody {
		return plan.Bodies[slices.IndexFunc(plan.Bodies, func(b model.ApprovedBody) bool { return b.Target == target })]
	}
	require.Equal(t, []string{"/properties/password"}, pinned(pfContainer).SecurePaths)
	require.Equal(t, []string{"/properties/parameters/password/value"}, pinned(pfNested).SecurePaths, "nested parameter bindings are masked too")
	record, err := json.Marshal(model.Record{Approval: model.Approval{Bodies: plan.Bodies}})
	require.NoError(t, err)
	planJSON, err := json.Marshal(plan)
	require.NoError(t, err)
	for _, data := range [][]byte{record, planJSON} {
		require.NotContains(t, string(data), secret)
		require.NotContains(t, string(data), `"image"`, "no body content is kept")
	}

	r := pfResolver(t, server, time.Now())
	w := callbackWork(http.MethodPut, pfContainer, "", nil)
	w.Record.Approval.Bodies = plan.Bodies
	w.Request = httptest.NewRequest(http.MethodPut, pfContainer, strings.NewReader(`{"properties":{"image":"x","password":"`+secret+`"}}`))
	_, _, err = r.Callback(t.Context(), w)
	require.NoError(t, err, "the callback carrying the plaintext matches the masked pin")
}

// A write the engine plans without reporting its exact body, or with values it
// resolves only while running, cannot be approved: UCP could not bind its
// callback.
func TestPreflightResolverExpandRequiresBodies(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		ops  func() []pt.Operation
		want error
	}{
		"write without body": {func() []pt.Operation {
			web := pt.Op(preflight.KindWrite, pfContainer)
			web.Body = nil
			return []pt.Operation{web}
		}, ErrUnreportedBody},
		"nested without body": {func() []pt.Operation {
			inner := pt.Op(preflight.KindNestedDeployment, pfNested)
			inner.Body = nil
			inner.Children = []pt.Operation{pt.Op(preflight.KindWrite, pfDatabase)}
			return []pt.Operation{inner}
		}, ErrUnreportedBody},
		"runtime slot not a dependency": {func() []pt.Operation {
			web, db := slotted(pfDatabase)
			web.DependsOn = []string{}
			return []pt.Operation{web, db}
		}, ErrRuntimeSlot},
		"runtime slot from another level": {func() []pt.Operation {
			web, db := slotted(pfDatabase)
			inner := pt.Op(preflight.KindNestedDeployment, pfNested).WithBody(`{"properties":{}}`)
			inner.Children = []pt.Operation{web}
			return []pt.Operation{inner, db}
		}, ErrRuntimeSlot},
		"runtime slot from itself": {func() []pt.Operation {
			web, _ := slotted(pfDatabase)
			web.Body.RuntimeSlots[0].Source = web.OperationID
			web.DependsOn = []string{web.OperationID}
			return []pt.Operation{web}
		}, ErrRuntimeSlot},
		"runtime slot from a read of a resource the level writes": {func() []pt.Operation {
			web, db := slotted(pfDatabase)
			read := pt.Op(preflight.KindRead, pfDatabase)
			web.Body.RuntimeSlots[0].Source, web.DependsOn = read.OperationID, []string{read.OperationID, db.OperationID}
			return []pt.Operation{web, read, db}
		}, ErrRuntimeSlot},
		"runtime slot from a read off the Radius plane": {func() []pt.Operation {
			web, _ := slotted(pfDatabase)
			read := pt.Op(preflight.KindRead, "/planes/aws/aws/accounts/1/regions/r/providers/AWS.S3/Bucket/b")
			web.Body.RuntimeSlots[0].Source, web.DependsOn = read.OperationID, []string{read.OperationID}
			return []pt.Operation{web, read}
		}, ErrRuntimeSlot},
		"runtime slot from AWS": {func() []pt.Operation {
			web, db := slotted("/planes/aws/aws/accounts/1/regions/r/providers/AWS.S3/Bucket/b")
			return []pt.Operation{web, db}
		}, ErrRuntimeSlot},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := pfResolver(t, pfEngine(t, tc.ops, nil), time.Now()).Expand(t.Context(), pfRequest(pfBody("s1")))
			require.ErrorIs(t, err, tc.want)
		})
	}
	t.Run("read with body", func(t *testing.T) {
		t.Parallel()
		ops := func() []pt.Operation { return []pt.Operation{pt.Op(preflight.KindRead, pfSecret).WithBody("{}")} }
		_, err := pfResolver(t, pfEngine(t, ops, nil), time.Now()).Expand(t.Context(), pfRequest(pfBody("s1")))
		require.Error(t, err)
	})
	t.Run("issuance is a bad request", func(t *testing.T) {
		t.Parallel()
		for _, cause := range []error{ErrUnreportedBody, ErrRuntimeSlot} {
			_, ok := errors.AsType[*invalidRequestError](expandError(authorityRequest(), fmt.Errorf("x: %w", cause)))
			require.True(t, ok, cause.Error())
		}
	})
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
		// applications is the number of applications an accepted plan names.
		applications int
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
		}, applications: 2},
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
			if tc.applications != 0 {
				require.Len(t, plan.Bounds.Applications, tc.applications)
			}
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
	azure  []preflight.AzureTarget
	ctx    context.Context
	result *preflight.Result
	err    error
}

func (c *recordingClient) Preflight(ctx context.Context, _ string, _ []byte, azure []preflight.AzureTarget) (*preflight.Result, error) {
	c.ctx, c.azure = ctx, azure
	return c.result, c.err
}

func TestPreflightResolverCallsUnbound(t *testing.T) {
	t.Parallel()
	client := &recordingClient{err: errors.New("engine unavailable")}
	r, err := NewPreflightResolver(map[string]PreflightClient{"Local": client}, testCatalog(t), time.Now)
	require.NoError(t, err)
	ctx := WithRoutedOperation(t.Context(), &model.Operation{ID: "op"})
	_, err = r.Expand(ctx, pfRequest(pfBody("s1")))
	require.ErrorContains(t, err, "engine unavailable")
	_, bound := client.ctx.Value(routedOperationKey{}).(routedOperation)
	require.False(t, bound, "preflight is not routed work for the caller's operation")
}

func TestPreflightResolverUnusablePlaneShadowsClient(t *testing.T) {
	t.Parallel()
	client := &recordingClient{}
	r, err := NewPreflightResolver(map[string]PreflightClient{"local": client}, testCatalog(t), time.Now)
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
	r, err := NewPreflightResolver(map[string]PreflightClient{"other": client}, testCatalog(t), time.Now)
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
	r, err := NewPreflightResolver(map[string]PreflightClient{"local": client}, testCatalog(t), func() time.Time { return *f.now })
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
	a.options.Work, err = NewPreflightResolver(map[string]PreflightClient{"local": client}, testCatalog(t), func() time.Time { return *f.now })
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
			return append(ops, pt.Op(preflight.KindWrite, "/tenants/t/providers/Microsoft.Storage/storageAccounts/a"))
		})},
		"cloud collection write": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			return append(ops, pt.Op(preflight.KindWrite, "/planes/aws/aws/accounts/1/regions/r/providers/AWS.S3/Bucket"))
		})},
		"cloud get on a collection": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			return append(ops, pt.Op(preflight.KindRead, "/planes/aws/aws/accounts/1/regions/r/providers/AWS.S3/Bucket"))
		})},
		"aws lookup on a resource": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			read := pt.Op(preflight.KindRead, "/planes/aws/aws/accounts/1/regions/r/providers/AWS.S3/Bucket/b").WithBody(`{}`)
			read.Method = str(http.MethodPost)
			return append(ops, read)
		})},
		"aws lookup without a body": {ops: withOps(func(ops []pt.Operation) []pt.Operation {
			read := pt.Op(preflight.KindRead, "/planes/aws/aws/accounts/1/regions/r/providers/AWS.S3/Bucket")
			read.Method = str(http.MethodPost)
			return append(ops, read)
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
	require.Contains(t, first.Approval.Routes, read, "an engine read is a planned read route")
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
	require.NoError(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()))

	for _, digest := range []string{"", "sha256:" + strings.Repeat("2", 64)} {
		f.bounds.ExpansionDigest = digest
		requireAuthorityCode(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()), v1.CodeGrantScopeExceeded)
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
			anchor := anchorFor(t, a, record.ID)
			err = a.CheckCallback(t.Context(), anchor, callback)
			if approved {
				require.NoError(t, err)
				require.Contains(t, f.policyChecks, check)
				f.denied = true
				requireAuthorityCode(t, a.CheckCallback(t.Context(), anchor, callback), v1.CodeAuthorizationFailed)
			} else {
				requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
			}
		})
	}
}

func TestCallbackSecureDeploymentOutputs(t *testing.T) {
	const permission = "Microsoft.Resources/deployments/listOutputsWithSecureValues/action"
	for _, scenario := range []string{"approved", "nested record", "unapproved", "policy denied", "wrong host", "wrong method", "other submitter action"} {
		t.Run(scenario, func(t *testing.T) {
			h := newContractHarness(t)
			h.r.options.Router.(*routerFake).owners["microsoft.resources/deployments"] = h.f.component
			ops := func() []pt.Operation {
				operations := pfOperations()
				if scenario != "unapproved" {
					action := pt.Op(preflight.KindAction, pfNested)
					action.ActionName = str("listOutputsWithSecureValues")
					operations = append(operations, action)
				}
				return operations
			}
			server := pt.NewServer(t, func(w http.ResponseWriter, req pt.Request) {
				pt.JSON(w, http.StatusOK, pt.Respond(strings.TrimSuffix(req.Path, "/preflight"), req.Body, ops()))
			})
			h.r.options.Work = pfResolver(t, server, *h.f.now)
			a, err := h.r.authority()
			require.NoError(t, err)
			ctx := requestHeaderContext(t, t.Context(), "alice")
			record, err := a.Issue(ctx, pfRequest(pfBody("secret")))
			require.NoError(t, err)
			anchor := rootAnchor(t, h.r.options.Store, record.ID)
			if scenario == "nested record" {
				req := stamped(t, h.submitter, anchor, http.MethodPut, "http://bicep-de"+pfNested+"?api-version=2020-10-01", nestedBody)
				out, response := bindProxy(h.r, req)
				require.Nil(t, response)
				op := routedOp(out)
				require.NotNil(t, op)
				input, err := model.InputFromRequest(out, "", model.MaxRoutedBodyBytes)
				require.NoError(t, err)
				claim, err := h.r.options.Store.ClaimOperation(t.Context(), op.Envelope(), h.f.component,
					model.RoutedWork{ResourceID: op.Approval.ResourceID, Action: op.Approval.Action, Input: input}, DefaultLeaseDuration)
				require.NoError(t, err)
				require.Equal(t, ClaimAcquired, claim.Outcome)
				anchor = CallbackAnchor{Envelope: op.Envelope(), Attempt: claim.Attempt()}
			}
			h.f.denied = scenario == "policy denied"
			host, method := "bicep-de", http.MethodPost
			if scenario == "wrong host" {
				host = "applications-rp"
			}
			if scenario == "wrong method" {
				method = http.MethodGet
			}
			path := pfNested + "/listOutputsWithSecureValues"
			if scenario == "other submitter action" {
				path = pfSecret + "/listSecrets"
				h.r.options.Router.(*routerFake).owners["applications.core/secretstores"] = h.f.component
			}
			req := stamped(t, h.submitter, anchor, method, "http://"+host+path+"?api-version=2025-04-01", "")
			out, response := bindProxy(h.r, req)
			if scenario == "other submitter action" {
				require.NotNil(t, response)
				status, code := denialOf(t, h.submitter, response)
				require.Equal(t, http.StatusServiceUnavailable, status, code)
				require.Zero(t, h.next.calls)
				return
			}
			if scenario == "unapproved" || scenario == "policy denied" || scenario == "wrong method" {
				require.NotNil(t, response)
				status, code := denialOf(t, h.submitter, response)
				require.Equal(t, http.StatusForbidden, status)
				if scenario == "policy denied" {
					require.Equal(t, v1.CodeAuthorizationFailed, code)
				} else {
					require.Equal(t, v1.CodeGrantScopeExceeded, code)
				}
				require.Zero(t, h.next.calls)
				return
			}
			require.Nil(t, response, "an approved secure-output callback must bind")
			require.Nil(t, routedOp(out), "a read-like action reserves no write operation")
			resp, err := h.transport.RoundTrip(out)
			if scenario == "wrong host" {
				require.ErrorIs(t, err, ErrEnvelopeBindingMismatch)
				require.Nil(t, resp)
				require.Zero(t, h.next.calls)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, resp)
			require.Equal(t, 1, h.next.calls)
			require.Empty(t, h.next.req.Header.Get(model.EnvelopeHeader))
			require.Contains(t, h.f.policyChecks, authorization.Check{Permission: permission, Target: strings.ToLower(pfNested)})
		})
	}
}

func TestPreflightInvalidPropertyReferenceIsCallerError(t *testing.T) {
	const secret = "secret-invalid-reference"
	for _, entry := range []string{"root", "nested callback", "root fallback", "nested callback fallback", "root known fallback"} {
		t.Run(entry, func(t *testing.T) {
			h, _, anchor := nestedHarness(t)
			server := pt.NewServer(t, func(w http.ResponseWriter, req pt.Request) {
				ops := pfOperations()
				ref := pt.Prop("properties.environment", pfContainer+secret)
				if strings.HasSuffix(entry, "fallback") {
					target := pfScope + "/providers/Applications.Core/containerz/" + secret
					if strings.Contains(entry, "known") {
						target = pfContainer + secret
					}
					ref = pt.Prop("properties.container.env.TARGET.value", target)
				}
				ops[1].References = append(ops[1].References, ref)
				pt.JSON(w, http.StatusOK, pt.Respond(strings.TrimSuffix(req.Path, "/preflight"), req.Body, ops))
			})
			h.r.options.Work = pfResolver(t, server, *h.f.now)
			var response rest.Response
			if strings.HasPrefix(entry, "root") {
				a, err := h.r.authority()
				require.NoError(t, err)
				req := pfRequest(pfBody(secret))
				record, err := a.Issue(requestHeaderContext(t, t.Context(), "alice"), req)
				require.Nil(t, record)
				require.Error(t, err)
				response = ErrorResponse(t.Context(), err, req.Method, req.URL.Path)
			} else {
				_, response = bindProxy(h.r, nestedPut(t, h, anchor, "?api-version=2020-10-01", nestedBody))
			}
			require.NotNil(t, response)
			w := httptest.NewRecorder()
			req := pfRequest(nil)
			require.NoError(t, response.Apply(t.Context(), w, req))
			requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
			require.NotContains(t, w.Body.String(), secret)
			require.NotContains(t, w.Body.String(), "Try again later")
			require.Zero(t, h.next.calls)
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
				require.Contains(t, w.Body.String(), "provide concrete deployment inputs")
				require.NotContains(t, w.Body.String(), "Kubernetes")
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
		{"invalid template", 400, "InvalidTemplate", 400},
		{"engine failure", 500, "Invalid", 503},
		{"template engine failure", 500, "InvalidTemplate", 503},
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
			switch {
			case tc.want == http.StatusServiceUnavailable:
				code = v1.CodeAuthorizationUnavailable
			case tc.code == "InvalidTemplate":
				// The recipe driver reports the engine's code, so a caller sees
				// the same code enforce or not, with a fixed message.
				code = "InvalidTemplate"
				require.Contains(t, w.Body.String(), "Deployment template validation failed:")
			}
			requireHTTPCode(t, w, tc.want, code)
			require.NotContains(t, w.Body.String(), "secret-")
			// A provider's recipe deployment is refused through the binding path.
			bound := httptest.NewRecorder()
			require.NoError(t, bindErrorResponse(req, err).Apply(t.Context(), bound, req))
			requireHTTPCode(t, bound, tc.want, code)
		})
	}
}

// A root deployment may name more, or fewer, applications and environments
// than one of each. A nested record may name only its parent's, and one that
// names another is refused without echoing the template.
func TestPreflightAuthorityAssociationScopes(t *testing.T) {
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
				a.options.Environments = &fakeEnvironments{applicationEnvironment: pfEnvironment}

				record, err := a.Issue(t.Context(), pfRequest(pfBody(secret)))
				require.NoError(t, err)
				require.NotNil(t, record)
				if missing {
					return
				}
				req := pfRequest(pfBody(secret))
				record, err = a.IssueNested(t.Context(), parent.ID, req)
				require.Nil(t, record)
				requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
				w := httptest.NewRecorder()
				require.NoError(t, ErrorResponse(t.Context(), err, req.Method, req.URL.Path).Apply(t.Context(), w, req))
				require.Equal(t, http.StatusForbidden, w.Code)
				require.NotContains(t, w.Body.String(), secret)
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

// An Enforce deployment is accepted in the shapes Off deploys: any number of
// applications and environments, including none. A template that references
// an existing application also names the environment UCP reads from that
// application's stored record.
func TestPreflightAuthorityDeploymentScope(t *testing.T) {
	const (
		otherApplication  = pfScope + "/providers/Applications.Core/applications/other"
		otherEnvironment  = pfScope + "/providers/Applications.Core/environments/other"
		radiusEnvironment = pfScope + "/providers/Radius.Core/environments/env"
	)
	container := func(refs ...string) pt.Operation {
		op := pt.Op(preflight.KindWrite, pfContainer)
		for _, ref := range refs {
			op.References = append(op.References, pt.Ref(preflight.ReferenceDependency, ref))
		}
		return op
	}
	writtenApplication := func(refs ...string) pt.Operation {
		op := pt.Op(preflight.KindWrite, pfApplication)
		for _, ref := range refs {
			op.References = append(op.References, pt.Ref(preflight.ReferenceRead, ref))
		}
		return op
	}
	for name, tc := range map[string]struct {
		ops []pt.Operation
		// stored is the environment the existing application's record names.
		stored    string
		storedErr error
		noReader  bool
		// application and environment are the issued bounds; an empty
		// environment expects a denial.
		application, environment string
		// applications and environments are the issued sets when the
		// bounds name several.
		applications, environments []string
		reads                      []string
		status                     int
		code                       string
		err                        error
		message                    string
	}{
		"existing application by ID": {
			ops: []pt.Operation{container(pfApplication)}, stored: pfEnvironment,
			application: pfApplication, environment: pfEnvironment, reads: []string{pfApplication},
		},
		"existing application with its own environment": {
			ops: []pt.Operation{container(pfApplication, pfEnvironment)}, stored: strings.Replace(pfEnvironment, "/resourceGroups/", "/RESOURCEGROUPS/", 1),
			application: pfApplication, environment: pfEnvironment, reads: []string{pfApplication},
		},
		"existing application in another environment": {
			ops: []pt.Operation{container(pfApplication, otherEnvironment)}, stored: pfEnvironment, reads: []string{pfApplication},
			application: pfApplication, environments: []string{otherEnvironment, pfEnvironment},
		},
		"existing application that does not exist": {
			ops: []pt.Operation{container(pfApplication)}, storedErr: ErrApplicationNotFound, reads: []string{pfApplication},
			status: http.StatusBadRequest, code: v1.CodeInvalid, err: ErrApplicationNotFound, message: "application does not exist",
		},
		"existing application whose record names no environment": {
			ops: []pt.Operation{container(pfApplication)}, stored: pfScope + "/providers/Applications.Core/containers/env", reads: []string{pfApplication},
			status: http.StatusBadRequest, code: v1.CodeInvalid, err: ErrApplicationEnvironment, message: "names no environment",
		},
		"existing application read unavailable": {
			ops: []pt.Operation{container(pfApplication)}, storedErr: errors.New("secret-transport-failure"), reads: []string{pfApplication},
			status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable,
		},
		"existing application without a reader": {
			ops: []pt.Operation{container(pfApplication)}, noReader: true,
			status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable,
		},
		"environment only": {
			ops:         []pt.Operation{pt.Op(preflight.KindWrite, pfEnvironment)},
			environment: pfEnvironment,
		},
		"Radius.Core environment only": {
			ops:         []pt.Operation{pt.Op(preflight.KindWrite, radiusEnvironment)},
			environment: radiusEnvironment,
		},
		"written application with its environment": {
			ops:         []pt.Operation{writtenApplication(pfEnvironment), container(pfApplication)},
			application: pfApplication, environment: pfEnvironment,
		},
		"written application without an environment": {
			ops:         []pt.Operation{writtenApplication(), container(pfApplication)},
			application: pfApplication,
		},
		"written and existing applications": {
			ops: []pt.Operation{writtenApplication(pfEnvironment), container(pfApplication, otherApplication)}, stored: pfEnvironment,
			reads: []string{otherApplication}, applications: []string{pfApplication, otherApplication}, environment: pfEnvironment,
		},
		"two existing applications": {
			ops: []pt.Operation{container(pfApplication, otherApplication)}, stored: pfEnvironment,
			reads: []string{pfApplication, otherApplication}, applications: []string{pfApplication, otherApplication}, environment: pfEnvironment,
		},
		"two environments": {
			ops:          []pt.Operation{pt.Op(preflight.KindWrite, pfEnvironment), pt.Op(preflight.KindWrite, otherEnvironment)},
			environments: []string{pfEnvironment, otherEnvironment},
		},
		"shared resource with neither application nor environment": {
			ops: []pt.Operation{pt.Op(preflight.KindRead, pfSecret)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			a.options.Work = pfResolver(t, pfEngine(t, func() []pt.Operation { return tc.ops }, nil), *f.now)
			environments := &fakeEnvironments{applicationEnvironment: tc.stored, applicationErr: tc.storedErr}
			if !tc.noReader {
				a.options.Environments = environments
			}
			req := pfRequest(pfBody("secret-scope"))
			record, err := a.Issue(t.Context(), req)
			require.Equal(t, tc.reads, environments.applicationReads)
			if tc.status == 0 {
				require.NoError(t, err)
				require.Equal(t, tc.application, record.Approval.Application)
				require.Equal(t, tc.environment, record.Approval.Environment)
				if tc.applications == nil && tc.application != "" {
					tc.applications = []string{tc.application}
				}
				if tc.environments == nil && tc.environment != "" {
					tc.environments = []string{tc.environment}
				}
				require.Equal(t, tc.applications, record.Approval.Applications)
				require.Equal(t, tc.environments, record.Approval.Environments)
				return
			}
			require.Nil(t, record)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
			}
			w := httptest.NewRecorder()
			require.NoError(t, ErrorResponse(t.Context(), err, req.Method, req.URL.Path).Apply(t.Context(), w, req))
			requireHTTPCode(t, w, tc.status, tc.code)
			require.Contains(t, w.Body.String(), tc.message)
			require.NotContains(t, w.Body.String(), "secret-")
		})
	}
}

// An environment inferred from an existing application's stored record is
// checked for use, as a properties.environment reference is: a policy that
// denies the environment's use/action denies the deployment.
func TestPreflightAuthorityInferredEnvironmentUse(t *testing.T) {
	for name, denied := range map[string]string{"allowed": "", "environment use denied": pfEnvironment} {
		t.Run(name, func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			container := pt.Op(preflight.KindWrite, pfContainer)
			container.References = []pt.Reference{pt.Ref(preflight.ReferenceDependency, pfApplication)}
			a.options.Work = pfResolver(t, pfEngine(t, func() []pt.Operation { return []pt.Operation{container} }, nil), *f.now)
			a.options.Environments = &fakeEnvironments{applicationEnvironment: pfEnvironment}
			f.deniedTarget = denied
			req := pfRequest(pfBody("secret-inferred"))
			record, err := a.Issue(t.Context(), req)
			if denied == "" {
				require.NoError(t, err)
				require.Contains(t, record.Approval.Bounds, model.ActionTarget{Action: "Applications.Core/environments/use/action", Target: strings.ToLower(pfEnvironment)})
				return
			}
			require.Nil(t, record, "a denied plan creates no record")
			w := httptest.NewRecorder()
			require.NoError(t, ErrorResponse(t.Context(), err, req.Method, req.URL.Path).Apply(t.Context(), w, req))
			requireHTTPCode(t, w, http.StatusForbidden, v1.CodeAuthorizationFailed)
		})
	}
}

// With environment A already deployed, a template that reads A and creates
// environment B with an application in B is approved with both environments
// when the caller may write B, and denied without creating a record when the
// caller may not write B or the application in it.
func TestPreflightAuthorityNewEnvironmentBesideExisting(t *testing.T) {
	const (
		environmentB = pfScope + "/providers/Applications.Core/environments/b"
		applicationB = pfScope + "/providers/Applications.Core/applications/b"
	)
	ops := func() []pt.Operation {
		app := pt.Op(preflight.KindWrite, applicationB)
		app.References = []pt.Reference{pt.Ref(preflight.ReferenceRead, environmentB)}
		container := pt.Op(preflight.KindWrite, pfScope+"/providers/Applications.Core/containers/b")
		container.References = []pt.Reference{pt.Ref(preflight.ReferenceDependency, applicationB)}
		return []pt.Operation{
			pt.Op(preflight.KindRead, pfEnvironment),
			pt.Op(preflight.KindWrite, environmentB),
			app, container,
		}
	}
	for name, denied := range map[string]string{
		"approved":                  "",
		"no write on environment B": environmentB,
		"no write on application B": applicationB,
		"no read on environment A":  pfEnvironment,
	} {
		t.Run(name, func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			a.options.Work = pfResolver(t, pfEngine(t, ops, nil), *f.now)
			a.options.Environments = &fakeEnvironments{}
			f.deniedTarget = denied
			req := pfRequest(pfBody("secret-new-environment"))
			record, err := a.Issue(t.Context(), req)
			if denied == "" {
				require.NoError(t, err)
				require.Equal(t, applicationB, record.Approval.Application)
				require.Equal(t, []string{applicationB}, record.Approval.Applications)
				require.ElementsMatch(t, []string{pfEnvironment, environmentB}, record.Approval.Environments)
				require.Empty(t, record.Approval.Environment, "no single environment bounds the plan")
				return
			}
			require.Error(t, err)
			require.Nil(t, record, "a denied plan creates no record")
			w := httptest.NewRecorder()
			require.NoError(t, ErrorResponse(t.Context(), err, req.Method, req.URL.Path).Apply(t.Context(), w, req))
			requireHTTPCode(t, w, http.StatusForbidden, v1.CodeAuthorizationFailed)
		})
	}
}

// A gateway or settings write that names a credential is approved with the
// credential as a planned read of the deployment and its use checked as a
// reference of the write. A write that reports no credential is approved
// without one, and a callback naming one is refused.
func TestPreflightApprovesCredentialWrites(t *testing.T) {
	const secret = "credential-reference-sentinel"
	for _, resource := range []struct {
		typ, path, credential, targetType string
	}{
		{"Applications.Core/gateways", "properties.tls.certificateFrom", pfSecret, "Applications.Core/secretStores"},
		{"Radius.Core/bicepSettings", "properties.registryAuthentications['registry.example'].basicAuthSecretId", pfScope + "/providers/Radius.Security/secrets/registry", "Radius.Security/secrets"},
		{"Radius.Core/terraformSettings", "properties.terraformrc.credentials['registry.example'].secret", pfScope + "/providers/Radius.Security/secrets/registry", "Radius.Security/secrets"},
		{"Radius.Core/bicepSettings", "properties.registryAuthentications['registry.example'].basicAuthSecretId", pfSecret, "Applications.Core/secretStores"},
		{"Radius.Core/terraformSettings", "properties.terraformrc.credentials['registry.example'].secret", pfSecret, "Applications.Core/secretStores"},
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
				a.options.Work = pfResolver(t, pfEngine(t, ops, nil), *f.now)
				record, err := a.Issue(t.Context(), pfRequest(pfBody(secret)))
				require.NoError(t, err)
				connect := model.ActionTarget{Action: resource.targetType + "/connect/action", Target: strings.ToLower(resource.credential)}
				if variant == "no references" {
					require.Empty(t, record.Approval.PropertyReferences)
					require.NotContains(t, record.Approval.Bounds, connect)
					return
				}
				require.Len(t, record.Approval.PropertyReferences, 1)
				require.Equal(t, resource.credential, record.Approval.PropertyReferences[0].Target)
				require.Contains(t, record.Approval.Bounds, connect)
				require.True(t, slices.ContainsFunc(record.Approval.Targets, func(target string) bool { return model.SameID(target, resource.credential) }),
					"the credential is a planned read")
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
		_, err := NewPreflightResolver(clients, testCatalog(t), time.Now)
		require.Error(t, err, name)
	}
	_, err := NewPreflightResolver(map[string]PreflightClient{"local": client}, testCatalog(t), nil)
	require.Error(t, err)
	_, err = NewPreflightResolver(map[string]PreflightClient{"local": client}, nil, time.Now)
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
	require.NoError(t, err)
	require.Equal(t, pfApplication, plan.Bounds.Application, "derived from a property reference")
	require.Equal(t, pfEnvironment, plan.Bounds.Environment, "derived from a property reference")
	require.Equal(t, []model.PropertyReference{
		{Source: pfContainer, Path: "properties.application", Target: pfApplication},
		{Source: pfContainer, Path: "properties.environment", Target: pfEnvironment},
		{Source: pfContainer, Path: "properties.connections.db.source", Target: pfDatabase},
	}, plan.Bounds.PropertyReferences)
	require.Equal(t, []Route{{http.MethodPut, pfDeployment}, {http.MethodPut, pfContainer}}, plan.Requests,
		"property references add no routes")
	require.Equal(t, []authorization.Check{
		{Permission: "Applications.Core/applications/write", Target: strings.ToLower(pfApplication)},
		{Permission: "Applications.Core/environments/use/action", Target: strings.ToLower(pfEnvironment)},
		{Permission: "Applications.Datastores/redisCaches/connect/action", Target: strings.ToLower(pfDatabase)},
	}, plan.Checks, "each property reference adds its semantic check")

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
		"azure resource group":      {ops: legacy(pt.Prop("properties.storage", "/subscriptions/s/resourceGroups/rg"))},
		"aws global resource":       {ops: legacy(pt.Prop("properties.role", "/planes/aws/aws/accounts/1/providers/AWS.IAM/Role/r"))},
		"aws collection":            {ops: legacy(pt.Prop("properties.bucket", "/planes/aws/aws/accounts/1/regions/r/providers/AWS.S3/Bucket"))},
		"escaped cloud id": {ops: legacy(pt.Prop("properties.bucket",
			"/planes/aws/aws/accounts/1/regions/r/providers/AWS.S3/Bucket/a%2Fb"))},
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

// withReportedBodies adds an empty reported body to each write and nested
// deployment of a preflight response that has none, and repins its
// expansion digest, so a response recorded before the body contract still
// exercises the rest of the contract.
func withReportedBodies(t *testing.T, response string) string {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(response))
	decoder.UseNumber()
	var doc map[string]any
	require.NoError(t, decoder.Decode(&doc))
	var walk func([]any)
	walk = func(ops []any) {
		for _, raw := range ops {
			op := raw.(map[string]any)
			if _, ok := op["body"]; !ok && (op["kind"] == "write" || op["kind"] == "nestedDeployment") {
				op["body"] = map[string]any{"content": map[string]any{}, "runtimeSlots": []any{}}
			}
			children, _ := op["children"].([]any)
			walk(children)
		}
	}
	deployment := doc["deployment"].(map[string]any)
	walk(deployment["operations"].([]any))
	wire, err := json.Marshal(deployment)
	require.NoError(t, err)
	doc["expansionDigest"] = must(preflight.Digest(wire))
	out, err := json.Marshal(doc)
	require.NoError(t, err)
	return string(out)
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
		Kubernetes []struct {
			Name     string `json:"name"`
			Body     string `json:"body"`
			Response string `json:"response"`
		} `json:"kubernetes"`
	}
	require.NoError(t, json.Unmarshal(must(os.ReadFile("preflight/testdata/de_vectors.json")), &vectors))
	const (
		scope       = "/planes/radius/local/resourceGroups/rg"
		deployment  = scope + "/providers/Microsoft.Resources/deployments/d"
		application = scope + "/providers/Applications.Core/applications/myapp"
		environment = scope + "/providers/Applications.Core/environments/myenv"
	)
	expand := func(body, response string) (DeploymentPlan, error) {
		server := pt.NewServer(t, func(w http.ResponseWriter, _ pt.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write([]byte(response))
		})
		req := httptest.NewRequest(http.MethodPut, deployment+"?api-version=2020-10-01", strings.NewReader(body))
		return pfResolver(t, server, time.Now()).Expand(t.Context(), req)
	}

	// These responses predate the request-body contract, so the engine that
	// returned them reports no bodies and UCP cannot bind its writes.
	_, err := expand(vectors.Inputs[0].Body, vectors.Response)
	require.ErrorIs(t, err, ErrUnreportedBody)

	plan, err := expand(vectors.Inputs[0].Body, withReportedBodies(t, vectors.Response))
	require.NoError(t, err)
	require.Equal(t, application, plan.Bounds.Application)
	require.Equal(t, environment, plan.Bounds.Environment)
	require.Equal(t, []model.PropertyReference{{Source: application, Path: "properties.environment", Target: environment}},
		plan.Bounds.PropertyReferences)

	for _, v := range vectors.Properties {
		plan, err := expand(v.Body, withReportedBodies(t, v.Response))
		switch v.Name {
		case "property-literal":
			require.ErrorIs(t, err, ErrUnboundPropertyWrite, "properties.extra has no catalog check")
			require.Empty(t, plan)
		case "property-secure":
			require.Error(t, err, "a secure-derived id denies")
		default:
			t.Fatalf("unexpected vector %q", v.Name)
		}
	}

	// The engine names the namespace of each Kubernetes extension resource.
	for _, v := range vectors.Kubernetes {
		plan, err := expand(v.Body, v.Response)
		require.NoError(t, err, v.Name)
		require.Equal(t, []KubernetesOperation{
			{Method: http.MethodGet, Namespace: "env-ns", Type: "core/ConfigMap", Name: "shared"},
			{Method: http.MethodPut, Namespace: "env-ns", Type: "core/ConfigMap", Name: "tbcm"},
		}, plan.Kubernetes, v.Name)
	}
}

// TestPreflightAuthorityPropertyReferences checks that the record keeps the
// property references and bounds their semantic checks, but routes no
// request to them.
func TestPreflightAuthorityPropertyReferences(t *testing.T) {
	server := pfEngine(t, pfLegacyOperations, nil)
	f, a := newAuthorityFixture(t)
	a.options.Work = pfResolver(t, server, *f.now)
	a.options.Environments = &fakeEnvironments{applicationEnvironment: pfEnvironment}
	record, err := a.Issue(t.Context(), pfRequest(pfBody("s1")))
	require.NoError(t, err)
	require.Len(t, record.Approval.PropertyReferences, 3)
	for _, route := range record.Approval.Routes {
		require.NotEqual(t, strings.ToLower(pfDatabase), strings.ToLower(route.Target), "a property reference routes nothing")
	}
	require.Contains(t, record.Approval.Bounds, model.ActionTarget{
		Action: "Applications.Datastores/redisCaches/connect/action", Target: strings.ToLower(pfDatabase),
	})
}

// TestPreflightAuthorityPropertyReferenceChecks checks that root and nested
// issuance bind each property reference to the semantic check the catalog
// requires of it, and reject a reference no catalog rule checks, since route
// write permission alone does not authorize what it grants.
func TestPreflightAuthorityPropertyReferenceChecks(t *testing.T) {
	for _, tc := range []struct {
		ref   pt.Reference
		check model.ActionTarget
	}{
		{pt.Prop("properties.environment", pfEnvironment), model.ActionTarget{Action: "Applications.Core/environments/use/action", Target: strings.ToLower(pfEnvironment)}},
		{pt.Prop("properties.application", pfApplication), model.ActionTarget{Action: "Applications.Core/applications/write", Target: strings.ToLower(pfApplication)}},
		{pt.Prop("properties.connections.db.source", pfDatabase), model.ActionTarget{Action: "Applications.Datastores/redisCaches/connect/action", Target: strings.ToLower(pfDatabase)}},
		{pt.Prop("properties.container.env.DB.value", pfDatabase), model.ActionTarget{}},
	} {
		for _, nested := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/nested=%t", *tc.ref.Path, nested), func(t *testing.T) {
				ops := func() []pt.Operation {
					operations := pfOperations()
					op := pt.Op(preflight.KindWrite, pfContainer)
					op.References = []pt.Reference{tc.ref}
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
				if tc.check != (model.ActionTarget{}) {
					require.NoError(t, err)
					require.Contains(t, record.Approval.Bounds, tc.check)
					return
				}
				require.Nil(t, record)
				require.ErrorIs(t, err, ErrUnboundPropertyWrite)
				w := httptest.NewRecorder()
				require.NoError(t, ErrorResponse(t.Context(), err, req.Method, req.URL.Path).Apply(t.Context(), w, req))
				requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
				require.NotContains(t, w.Body.String(), *tc.ref.ID)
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
	require.NoError(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()))

	for _, changed := range [][]model.PropertyReference{nil, refs[:1], {refs[1], refs[0]}} {
		f.bounds.PropertyReferences = changed
		requireAuthorityCode(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()), v1.CodeGrantScopeExceeded)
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

func testCatalog(t *testing.T) *authorization.Catalog {
	t.Helper()
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	return catalog
}

// An environment that declares a cloud provider needs credential use on the
// trusted cloud plane. A callback requires that check exactly when the
// catalog would, so it must be among the record's bounds and the user's
// policy evaluates it.
func TestCallbackCloudProviders(t *testing.T) {
	t.Parallel()
	r := pfResolver(t, pfEngine(t, pfOperations, nil), time.Now())
	cloudPlanes := map[string]string{"aws": "/planes/aws/aws", "azure": "/planes/azure/azure"}
	for _, typ := range []string{"Applications.Core/environments", "Radius.Core/environments"} {
		target := authorityScope + "/providers/" + typ + "/env"
		for name, tc := range map[string]struct {
			body    string
			checked bool
		}{
			"no cloud":      {body: `{"properties":{"compute":{"kind":"kubernetes","namespace":"default"}}}`},
			"aws scope":     {body: `{"properties":{"providers":{"aws":{"scope":"/planes/aws/aws/accounts/123456789012/regions/us-west-2"}}}}`, checked: true},
			"azure scope":   {body: `{"properties":{"providers":{"azure":{"scope":"/subscriptions/sub/resourceGroups/rg"}}}}`, checked: true},
			"other casing":  {body: `{"Properties":{"Providers":{"AWS":{"scope":"/planes/aws/aws/accounts/123456789012/regions/us-west-2"}}}}`, checked: true},
			"no providers":  {body: `{"properties":{"providers":{}}}`},
			"empty request": {body: ``}, // a PUT always sends an approved body
		} {
			req := httptest.NewRequest(http.MethodPut, "http://applications-rp"+target+"?api-version="+testAPIVersion, strings.NewReader(tc.body))
			_, extra, err := r.Callback(t.Context(), CallbackWork{Record: pinnedRecord(http.MethodPut, target, tc.body), Anchor: &model.Operation{RecordID: "record"}, Request: req})
			if tc.body == "" {
				require.ErrorIs(t, err, ErrUnplannedBody, "%s %s", typ, name)
				continue
			}
			require.NoError(t, err, "%s %s", typ, name)
			require.Equal(t, tc.checked, hasCredentialCheck(extra), "%s %s", typ, name)

			// The catalog's own decision requires the credential check exactly
			// when the callback does.
			if tc.body == "" || strings.Contains(tc.body, "Properties") {
				continue
			}
			var doc map[string]any
			require.NoError(t, json.Unmarshal([]byte(tc.body), &doc))
			checks, err := r.catalog.ReferenceChecks(http.MethodPut, target, doc, authorization.ReferenceOptions{CloudPlanes: cloudPlanes})
			require.NoError(t, err, "%s %s", typ, name)
			require.Equal(t, tc.checked, hasCredentialCheck(checks), "%s %s", typ, name)
			for _, check := range checks {
				if strings.HasSuffix(check.Permission, "/credentials/use/action") {
					require.Contains(t, extra, check, "%s %s", typ, name)
				}
			}
		}
	}
}

// hasCredentialCheck reports whether checks include credential use on a cloud
// plane.
func hasCredentialCheck(checks []authorization.Check) bool {
	return slices.ContainsFunc(checks, func(c authorization.Check) bool { return strings.HasSuffix(c.Permission, "/credentials/use/action") })
}

// A gateway or settings callback may name in a credential field only a secret
// approved as the write's property reference, under any member spelling.
func TestCallbackCredentialFields(t *testing.T) {
	t.Parallel()
	r := pfResolver(t, pfEngine(t, pfOperations, nil), time.Now())
	gateway := pfScope + "/providers/Applications.Core/gateways/g"
	other := pfScope + "/providers/Applications.Core/secretStores/other"
	approved := []model.PropertyReference{{Source: gateway, Path: "properties.tls.certificateFrom", Target: pfSecret}}
	for name, tc := range map[string]struct {
		body    string
		refs    []model.PropertyReference
		allowed bool
	}{
		"approved":           {body: `{"properties":{"tls":{"certificateFrom":"` + pfSecret + `"}}}`, refs: approved, allowed: true},
		"none":               {body: `{"properties":{"tls":{}}}`, allowed: true},
		"unapproved":         {body: `{"properties":{"tls":{"certificateFrom":"` + other + `"}}}`, refs: approved},
		"unapproved variant": {body: `{"properties":{"tls":{"certificateFrom":"` + pfSecret + `","CertificateFrom":"` + other + `"}}}`, refs: approved},
		"not a string":       {body: `{"properties":{"tls":{"certificateFrom":7}}}`, refs: approved},
	} {
		_, _, err := r.Callback(t.Context(), callbackWork(http.MethodPut, gateway, tc.body, tc.refs))
		if tc.allowed {
			require.NoError(t, err, name)
		} else {
			require.ErrorIs(t, err, ErrUnplannedBody, name)
		}
	}
}

// An environment write that declares a cloud plans credential use on that
// cloud's trusted plane, so its callback is within bounds and the user's
// policy evaluates the check at issue.
func TestPreflightPlansCloudCredentialUse(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		checks []model.ActionTarget
	}{
		"none":  {body: `{"properties":{"compute":{"kind":"kubernetes","namespace":"default"}}}`},
		"azure": {body: `{"properties":{"providers":{"Azure":{"scope":"/subscriptions/sub/resourceGroups/rg"}}}}`, checks: []model.ActionTarget{{Action: "System.Azure/credentials/use/action", Target: "/planes/azure/azure"}}},
		"both": {body: `{"properties":{"providers":{"azure":{"scope":"/subscriptions/sub/resourceGroups/rg"},"aws":{"scope":"/planes/aws/aws/accounts/123456789012/regions/us-west-2"}}}}`, checks: []model.ActionTarget{
			{Action: "System.AWS/credentials/use/action", Target: "/planes/aws/aws"}, {Action: "System.Azure/credentials/use/action", Target: "/planes/azure/azure"},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			ops := func() []pt.Operation {
				return append(pfOperations(), pt.Op(preflight.KindWrite, pfEnvironment).WithBody(tc.body))
			}
			f, a := newAuthorityFixture(t)
			a.options.Work = pfResolver(t, pfEngine(t, ops, nil), *f.now)
			record, err := a.Issue(t.Context(), pfRequest(pfBody("s")))
			require.NoError(t, err)
			var credentials []model.ActionTarget
			for _, bound := range record.Approval.Bounds {
				if strings.HasSuffix(bound.Action, "/credentials/use/action") {
					credentials = append(credentials, bound)
				}
			}
			require.Equal(t, tc.checks, credentials)
			require.NotContains(t, record.Approval.Routes, model.ActionTarget{Action: "System.AWS/credentials/use/action", Target: "/planes/aws/aws"}, "credential use routes no request")
		})
	}
}

type fakeAzureMetadata struct {
	target preflight.AzureTarget
	err    error
	calls  [][2]string
}

func (f *fakeAzureMetadata) Lookup(_ context.Context, subscriptionID, resourceGroupName string) (preflight.AzureTarget, error) {
	f.calls = append(f.calls, [2]string{subscriptionID, resourceGroupName})
	return f.target, f.err
}

func TestPreflightResolverAzureMetadata(t *testing.T) {
	t.Parallel()
	azureBody := []byte(strings.Replace(string(pfBody("s1")), `"providerconfig":{`,
		`"providerconfig":{"az":{"type":"AzureResourceManager","value":{"scope":"/subscriptions/Sub/resourceGroups/RG"}},`, 1))
	target := preflight.AzureTarget{
		SubscriptionID: "Sub", ResourceGroupName: "RG", TenantID: "tenant",
		Subscription: preflight.AzureSubscription{ID: "/subscriptions/sub"},
		ResourceGroup: preflight.AzureResourceGroup{
			ID: "/subscriptions/sub/resourceGroups/rg", Name: "rg", Location: "eastus", Type: "Microsoft.Resources/resourceGroups",
		},
	}
	now := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)

	t.Run("sends the metadata of the named group", func(t *testing.T) {
		t.Parallel()
		server := pfEngine(t, pfOperations, nil)
		lookup := &fakeAzureMetadata{target: target}
		plan, err := pfResolver(t, server, now).WithAzureMetadata(lookup).Expand(allowAzureLookup(t.Context()), pfRequest(azureBody))
		require.NoError(t, err)
		require.Equal(t, [][2]string{{"Sub", "RG"}}, lookup.calls)
		want, err := preflight.EncodeAzureMetadata(target)
		require.NoError(t, err)
		require.Equal(t, []string{want}, server.Requests()[0].AzureMetadata)
		require.Equal(t, "/planes/azure/azure/subscriptions/sub/resourcegroups/rg", plan.AzureScope)
	})

	t.Run("no Azure provider reads nothing", func(t *testing.T) {
		t.Parallel()
		server := pfEngine(t, pfOperations, nil)
		lookup := &fakeAzureMetadata{err: errors.New("unexpected")}
		plan, err := pfResolver(t, server, now).WithAzureMetadata(lookup).Expand(t.Context(), pfRequest(pfBody("s1")))
		require.NoError(t, err)
		require.Empty(t, lookup.calls)
		require.Nil(t, server.Requests()[0].AzureMetadata)
		require.Empty(t, plan.AzureScope)
	})
}

// allowAzureLookup returns ctx with a gate that admits every Azure metadata
// lookup, as an authorized caller's Issue sets.
func allowAzureLookup(ctx context.Context) context.Context {
	return withAzureLookupGate(ctx, func(context.Context) error { return nil })
}

// slotted returns a container write whose body takes /properties/url from the
// output of a write to source, which it depends on.
func slotted(source string) (web, db pt.Operation) {
	db = pt.Op(preflight.KindWrite, source)
	web = pt.Op(preflight.KindWrite, pfContainer).WithBody(`{"properties":{"image":"x","url":{"$runtime":true}}}`)
	web.Body.RuntimeSlots = []pt.RuntimeSlot{{Path: "/properties/url", Source: db.OperationID, Output: "/properties/host"}}
	web.DependsOn = []string{db.OperationID}
	return web, db
}

// A body value the engine takes from the output of a Radius write it depends
// on at its level is approved as a slot, which names that write's target, so
// the callback can check the value against what UCP saw the write return.
func TestPreflightResolverExpandRuntimeSlots(t *testing.T) {
	t.Parallel()
	ops := func() []pt.Operation {
		web, db := slotted(pfDatabase)
		app := pt.Op(preflight.KindWrite, pfApplication)
		app.References = []pt.Reference{pt.Ref(preflight.ReferenceRead, pfEnvironment)}
		web.References = []pt.Reference{pt.Ref(preflight.ReferenceDependency, pfApplication)}
		return []pt.Operation{app, db, web}
	}
	plan, err := pfResolver(t, pfEngine(t, ops, nil), time.Now()).Expand(t.Context(), pfRequest(pfBody("s1")))
	require.NoError(t, err)
	i := slices.IndexFunc(plan.Bodies, func(b model.ApprovedBody) bool { return b.Target == pfContainer })
	require.GreaterOrEqual(t, i, 0)
	body := plan.Bodies[i]
	require.Equal(t, []model.BodySlot{{Path: "/properties/url", Source: pfDatabase, Output: "/properties/host"}}, body.Slots)
	require.Nil(t, body.SecurePaths)
	want, err := preflight.Digest([]byte(`{"properties":{"image":"x","url":{"$runtime":true}}}`))
	require.NoError(t, err)
	require.Equal(t, want, body.Digest, "the pin masks the runtime value")
}

// A body value the engine takes from the read of an existing Radius resource
// it depends on at its level is approved as a read slot, whose evidence is
// the first response UCP proxies to that read.
func TestPreflightResolverExpandReadRuntimeSlots(t *testing.T) {
	t.Parallel()
	ops := func() []pt.Operation {
		web, _ := slotted(pfDatabase)
		read := pt.Op(preflight.KindRead, pfDatabase)
		web.Body.RuntimeSlots = []pt.RuntimeSlot{{Path: "/properties/url", Parts: []pt.SlotPart{{Text: "host="}, {Source: read.OperationID, Output: "/properties/host"}}, Render: model.RenderConcat}}
		web.DependsOn = []string{read.OperationID}
		return []pt.Operation{read, web}
	}
	plan, err := pfResolver(t, pfEngine(t, ops, nil), time.Now()).Expand(t.Context(), pfRequest(pfBody("s1")))
	require.NoError(t, err)
	i := slices.IndexFunc(plan.Bodies, func(b model.ApprovedBody) bool { return b.Target == pfContainer })
	require.GreaterOrEqual(t, i, 0)
	require.Equal(t, []model.BodySlot{{Path: "/properties/url", Render: model.RenderConcat, Parts: []model.SlotPart{
		{Text: "host="}, {Source: pfDatabase, SourceKind: model.SlotSourceRead, Output: "/properties/host"},
	}}}, plan.Bodies[i].Slots)
	require.Contains(t, plan.Reads, Route{Method: http.MethodGet, Path: pfDatabase})
}

// A Radius.Core environment may name a recipe pack by bare name, which the
// environments frontend resolves in the environment's resource group. The
// plan approves use of that pack, and a callback may name only a pack the
// approval holds.
func TestPreflightPlansRecipePackNames(t *testing.T) {
	env := pfScope + "/providers/Radius.Core/environments/env"
	named := authorization.Check{Permission: "Radius.Core/recipePacks/use/action", Target: strings.ToLower(pfScope + "/providers/Radius.Core/recipePacks/named")}
	other := authorization.Check{Permission: "Radius.Core/recipePacks/use/action", Target: strings.ToLower(pfScope + "/providers/Radius.Core/recipePacks/other")}
	ops := func() []pt.Operation {
		return append(pfOperations(), pt.Op(preflight.KindWrite, env).WithBody(`{"properties":{"recipePacks":["named"]}}`))
	}
	f, a := newAuthorityFixture(t)
	a.options.Work = pfResolver(t, pfEngine(t, ops, nil), *f.now)
	record, err := a.Issue(t.Context(), pfRequest(pfBody("s")))
	require.NoError(t, err)
	require.Contains(t, record.Approval.Bounds, model.ActionTarget{Action: named.Permission, Target: named.Target})
	require.Contains(t, f.policyChecks, named)

	f.bounds = approvedBounds(record.Approval)
	a.options.Work = f
	callback := httptest.NewRequest(http.MethodPut, env+"?api-version=2025-08-01-preview", nil)
	f.extra = []authorization.Check{named}
	require.NoError(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), callback))
	f.extra = []authorization.Check{other}
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), callback), v1.CodeGrantScopeExceeded)
}

func TestCallbackRecipePackNames(t *testing.T) {
	t.Parallel()
	r := pfResolver(t, pfEngine(t, pfOperations, nil), time.Now())
	env := pfScope + "/providers/Radius.Core/environments/env"
	named := authorization.Check{Permission: "Radius.Core/recipePacks/use/action", Target: strings.ToLower(pfScope + "/providers/Radius.Core/recipePacks/named")}
	_, extra, err := r.Callback(t.Context(), callbackWork(http.MethodPut, env, `{"properties":{"recipePacks":["named"]}}`, nil))
	require.NoError(t, err)
	require.Equal(t, []authorization.Check{named}, extra)
	for name, body := range map[string]string{
		"reserved character":   `{"properties":{"recipePacks":["named?x"]}}`,
		"neither name nor ID":  `{"properties":{"recipePacks":["team/named"]}}`,
		"unapproved reference": `{"properties":{"recipePacks":["` + pfScope + `/providers/Radius.Core/recipePacks/named"]}}`,
	} {
		_, _, err := r.Callback(t.Context(), callbackWork(http.MethodPut, env, body, nil))
		require.ErrorIs(t, err, ErrUnplannedBody, name)
	}
}
