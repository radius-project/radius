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

package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/go-logr/zapr"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/dynamicrp/backend/secret"
	"github.com/radius-project/radius/pkg/middleware"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const (
	providerEnvironment  = authorityScope + "/providers/Applications.Core/environments/env"
	recipeDeploymentPath = authorityScope + "/providers/Microsoft.Resources/deployments/recipe1"
	recipeResource       = authorityScope + "/providers/Applications.Core/containers/made-by-recipe"
	recipeTemplatePath   = "registry.example/recipes/redis:1.0"
	recipeBody           = `{"properties":{"mode":"Incremental","template":{"resources":{}},"parameters":{}}}`
	secretComponent      = "dynamic-rp.radius-system.svc"
)

var recipeDigest = "sha256:" + strings.Repeat("d", 64)

// providerHarness issues a deployment record, binds the engine's callback for
// authorityTarget to applications-rp and claims it there, so the provider
// holds an operation it may make provider requests under.
type providerHarness struct {
	*contractHarness
	record *model.Record
	held   CallbackAnchor
	envs   *fakeEnvironments
	rp     context.Context
}

// newProviderHarness takes options that change the deployment's bounds before
// UCP issues its record.
func newProviderHarness(t *testing.T, options ...func(*WorkBounds)) *providerHarness {
	t.Helper()
	return newProviderHarnessPlan(t, nil, options...)
}

// newProviderHarnessPlan is newProviderHarness whose parent's plan edit
// changes after options apply.
func newProviderHarnessPlan(t *testing.T, edit func(*DeploymentPlan), options ...func(*WorkBounds)) *providerHarness {
	t.Helper()
	h := newContractHarness(t)
	for _, option := range options {
		option(&h.f.bounds)
	}
	h.f.plan.Bounds = h.f.bounds
	if edit != nil {
		edit(&h.f.plan)
	}
	owners := h.r.options.Router.(*routerFake).owners
	owners["microsoft.resources/deployments"] = h.f.component
	owners["radius.security/secrets"] = secretComponent
	envs := &fakeEnvironments{recipes: map[string]RecipeRegistration{
		strings.ToLower(providerEnvironment + " Applications.Core/containers default"): {Kind: "bicep", TemplatePath: recipeTemplatePath},
	}}
	h.r.options.Environments = envs
	record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
	anchor := rootAnchor(t, h.r.options.Store, record.ID)
	held := claimRouted(t, h, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
	// The recipe's preflight.
	h.f.plan = DeploymentPlan{
		Bounds: WorkBounds{
			TemplateDigest:  "sha256:" + strings.Repeat("e", 64),
			ExpansionDigest: "sha256:" + strings.Repeat("f", 64),
		},
		Requests:  []Route{{Method: http.MethodPut, Path: recipeDeploymentPath}, {Method: http.MethodPut, Path: recipeResource}},
		ExpiresAt: h.f.now.Add(time.Hour),
	}
	*h.next = recordingTransport{}
	return &providerHarness{
		contractHarness: h, record: record, envs: envs, rp: componentContext(t.Context(), "applications-rp"),
		held: held,
	}
}

// claimRouted binds the engine's callback req and claims its operation as
// applications-rp.
func claimRouted(t *testing.T, h *contractHarness, req *http.Request) CallbackAnchor {
	t.Helper()
	out, response := bindProxy(h.r, req)
	require.Nil(t, response)
	op := routedOp(out)
	require.Equal(t, testOwner, op.Approval.AssignedComponent)
	input, err := model.InputFromRequest(out, "", model.MaxRoutedBodyBytes)
	require.NoError(t, err)
	claim, err := unwrapStore(h.r.options.Store).ClaimOperation(t.Context(), op.Envelope(), testOwner,
		model.RoutedWork{ResourceID: op.Approval.ResourceID, Action: op.Approval.Action, Input: input}, DefaultLeaseDuration)
	require.NoError(t, err)
	require.Equal(t, ClaimAcquired, claim.Outcome)
	return CallbackAnchor{Envelope: op.Envelope(), Attempt: claim.Attempt()}
}

func declaration() model.RecipeDeclaration {
	return model.RecipeDeclaration{
		Environment: providerEnvironment, ResourceType: "Applications.Core/containers", Name: "default",
		TemplatePath: recipeTemplatePath, Digest: recipeDigest,
	}
}

// providerPut returns a request ctx makes under anchor, declaring decl when
// it is not nil.
func providerPut(t *testing.T, ctx context.Context, anchor CallbackAnchor, method, path, body string, decl *model.RecipeDeclaration) *http.Request {
	t.Helper()
	host := "applications-rp"
	switch {
	case strings.Contains(path, "/Microsoft.Resources/deployments/"):
		host = "bicep-de"
	case strings.Contains(path, "/Radius.Security/secrets/"):
		host = "dynamic-rp"
	}
	req := httptest.NewRequest(method, "http://"+host+path+"?api-version=2020-10-01", strings.NewReader(body)).WithContext(ctx)
	header, err := model.CallbackHeaders(anchor.Envelope, anchor.Attempt)
	require.NoError(t, err)
	req.Header = header
	if decl != nil {
		value, err := decl.MarshalHeader()
		require.NoError(t, err)
		req.Header.Set(model.RecipeHeader, value)
	}
	return req
}

func (h *providerHarness) recipePut(t *testing.T, decl model.RecipeDeclaration) *http.Request {
	t.Helper()
	return providerPut(t, h.rp, h.held, http.MethodPut, recipeDeploymentPath, recipeBody, &decl)
}

func (h *providerHarness) nestedRecord(t *testing.T, op *model.Operation) *model.Record {
	t.Helper()
	nested, _, err := h.r.options.Store.GetRecord(t.Context(), op.RecordID)
	require.NoError(t, err)
	return nested
}

// A provider holding an operation may request the environment's registered
// Bicep recipe: UCP issues a nested record the deployment engine runs, pinned
// to the declared digest and the submitted template.
func TestProviderRequestRecipe(t *testing.T) {
	h := newProviderHarness(t)
	h.next.status = http.StatusCreated
	out, status, code := h.send(t, h.recipePut(t, declaration()))
	require.NotNil(t, out, "%d %s", status, code)
	require.Empty(t, out.Header.Values(model.RecipeHeader), "UCP removes the declaration before forwarding")

	op := routedOp(out)
	require.NotNil(t, op)
	require.Empty(t, op.ParentOperationID, "the engine runs the recipe as a root deployment")
	requireInputFields(t, h.r.options.Store, op, h.next.req)
	require.Equal(t, h.f.component, op.Approval.AssignedComponent)
	nested := h.nestedRecord(t, op)
	require.Equal(t, h.record.ID, nested.Approval.ParentRecordID)
	require.Equal(t, h.record.Approval.Submitter, nested.Approval.Submitter)
	require.Equal(t, h.record.Approval.Subject, nested.Approval.Subject)
	require.Equal(t, h.record.Approval.EnvironmentIDs(), nested.Approval.EnvironmentIDs())
	require.Equal(t, &model.ProviderRequest{Kind: model.ProviderRequestRecipe, Component: testOwner,
		OperationID: h.held.Envelope.OperationID, Resource: strings.ToLower(authorityTarget)}, nested.Approval.ProviderRequest)
	checksum, err := templateChecksum([]byte(recipeBody))
	require.NoError(t, err)
	require.Equal(t, &model.RecipeReference{Reference: "registry.example/recipes/redis@" + recipeDigest, Checksum: checksum}, nested.Approval.Recipe)
	// The recipe may write what its preflight plans, which the parent did not.
	require.Contains(t, nested.Approval.Routes, model.ActionTarget{Action: containerWrite, Target: strings.ToLower(recipeResource)})
	require.NotContains(t, h.record.Approval.Targets, strings.ToLower(recipeResource))
	require.Equal(t, model.RecordActive, nested.Status)
	require.Equal(t, []string{providerEnvironment + " Applications.Core/containers default"}, h.envs.recipeReads)

	// The engine runs the recipe under the nested record without the user's
	// rights: the environment's registration, not the user, limits it.
	h.f.denied = true
	// The work resolver recomputes the recipe's bounds from its template.
	h.f.bounds = approvedBounds(nested.Approval)
	recipeAnchor := rootAnchor(t, h.r.options.Store, nested.ID)
	*h.next = recordingTransport{}
	req := stamped(t, h.submitter, recipeAnchor, http.MethodPut, "http://applications-rp"+recipeResource+"?api-version="+testAPIVersion, `{"properties":{}}`)
	out, response := bindProxy(h.r, req)
	if response != nil {
		rec := httptest.NewRecorder()
		_ = response.Apply(h.submitter, rec, httptest.NewRequest(http.MethodPut, "/", nil))
		t.Fatal(rec.Body.String())
	}
	require.NotNil(t, out)

	// UCP records the recipe's write for the recipe's owner, and not the
	// deployment's own write of the owner.
	store := unwrapStore(h.r.options.Store)
	entry, err := store.readRecipeOutput(t.Context(), recipeResource)
	require.NoError(t, err)
	require.NotNil(t, entry)
	require.Equal(t, strings.ToLower(authorityTarget), entry.Owner)
	require.Equal(t, nested.ID, entry.RecordID)
	entry, err = store.readRecipeOutput(t.Context(), authorityTarget)
	require.NoError(t, err)
	require.Nil(t, entry)
}

// A recipe deployment the engine rejected revokes its nested record; one
// whose outcome is unknown may have reached the engine, so it is kept.
func TestProviderRequestRecipeOutcome(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		next    recordingTransport
		want    model.RecordStatus
		outcome string
		status  int
		notSent bool
	}{
		"engine error":    {next: recordingTransport{status: http.StatusInternalServerError}, want: model.RecordRevoked, outcome: "response", status: http.StatusInternalServerError},
		"unknown outcome": {next: recordingTransport{err: errors.New("private upstream error")}, want: model.RecordActive, outcome: "unknown"},
		"not sent":        {want: model.RecordRevoked, outcome: "notSent", notSent: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newProviderHarness(t)
			var logs bytes.Buffer
			encoder := zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig())
			core := zapcore.NewCore(encoder, zapcore.AddSync(&logs), zap.InfoLevel)
			h.rp = logr.NewContext(h.rp, zapr.NewLogger(zap.New(core)))
			*h.next = tc.next
			var out *http.Request
			middleware.WithLogger(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
				bound, denial := bindProxy(h.r, req)
				require.Nil(t, denial)
				out = bound
			})).ServeHTTP(httptest.NewRecorder(), h.recipePut(t, declaration()))
			require.NotNil(t, out)
			op := routedOp(out)
			if tc.notSent {
				out.URL.Path += "/changed"
			}
			resp, err := h.transport.RoundTrip(out)
			switch {
			case tc.notSent:
				require.ErrorIs(t, err, ErrEnvelopeBindingMismatch)
				require.Zero(t, h.next.calls)
			case tc.next.err != nil:
				require.ErrorIs(t, err, tc.next.err)
				require.Equal(t, 1, h.next.calls)
			default:
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				require.Equal(t, 1, h.next.calls)
			}
			require.Equal(t, tc.want, h.nestedRecord(t, op).Status)
			logText := logs.String()
			require.NotContains(t, logText, "private upstream error")
			require.NotContains(t, logText, h.held.Attempt.Proof)
			var binding, dispatch map[string]any
			for line := range strings.SplitSeq(strings.TrimSpace(logText), "\n") {
				var event map[string]any
				require.NoError(t, json.Unmarshal([]byte(line), &event))
				switch event["msg"] {
				case "Bound Bicep recipe deployment to engine operation":
					require.Nil(t, binding)
					binding = event
				case "Bicep recipe deployment dispatch finished":
					require.Nil(t, dispatch)
					dispatch = event
				default:
					continue
				}
				require.Equal(t, 1, strings.Count(line, `"resourceId":`), "each event must contain one request resource ID")
				require.Equal(t, recipeDeploymentPath, event["resourceId"])
				require.Equal(t, strings.ToLower(authorityTarget), event["recipeResourceId"])
				require.Equal(t, op.Approval.ResourceID, event["deploymentId"])
				require.Equal(t, op.RecordID, event["recordId"])
				require.Equal(t, op.ID, event["operationId"])
				require.Equal(t, h.held.Envelope.OperationID, event["parentOperationId"])
			}
			require.NotNil(t, binding)
			require.NotNil(t, dispatch)
			require.Equal(t, tc.outcome, dispatch["outcome"])
			require.EqualValues(t, tc.status, dispatch["statusCode"])
		})
	}
}

func TestProviderRequestRecipeLeaseDiagnostics(t *testing.T) {
	t.Parallel()

	h := newProviderHarness(t)
	var events []map[string]any
	var lines []string
	ctx := logr.NewContext(h.submitter, funcr.NewJSON(func(line string) {
		if strings.Contains(line, "Deployment engine lease result") {
			var event map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &event))
			events = append(events, event)
			lines = append(lines, line)
		}
	}, funcr.Options{}))
	out, status, code := h.send(t, h.recipePut(t, declaration()))
	require.NotNil(t, out, "%d %s", status, code)
	op := routedOp(out)
	env := op.Envelope()
	input, err := model.InputFromRequest(h.next.req, "", model.MaxRoutedBodyBytes)
	require.NoError(t, err)
	claim := claimBody(t, env, model.RoutedWork{ResourceID: op.Approval.ResourceID, Action: op.Approval.Action, Input: input})

	w := serve(t, h.r, ctx, http.MethodPost, "/leases/claim", claim)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var acquired claimResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &acquired))
	require.NotNil(t, acquired.Attempt)
	require.NotEmpty(t, acquired.Attempt.Proof)

	w = serve(t, h.r, ctx, http.MethodPost, "/leases/claim", claim)
	requireHTTPCode(t, w, http.StatusConflict, v1.CodeConflict)
	w = serve(t, h.r, ctx, http.MethodPost, "/leases/release", leaseBody(t, leaseRequest{Envelope: env, Attempt: *acquired.Attempt}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	require.Len(t, events, 3)
	for _, ev := range events {
		require.Equal(t, env.RecordID, ev["recordId"])
		require.Equal(t, env.OperationID, ev["operationId"])
	}
	require.Equal(t, "claim", events[0]["action"])
	require.Equal(t, "acquired", events[0]["outcome"])
	require.Equal(t, "failed", events[1]["outcome"])
	require.Equal(t, ErrLeaseHeld.Error(), events[1]["cause"])
	require.NotContains(t, events[1], "attemptId")
	require.Equal(t, "release", events[2]["action"])
	require.Equal(t, "accepted", events[2]["outcome"])
	for _, ev := range []map[string]any{events[0], events[2]} {
		require.Equal(t, acquired.Attempt.ID, ev["attemptId"])
		require.EqualValues(t, acquired.Attempt.Generation, ev["generation"])
	}
	require.NotContains(t, strings.Join(lines, "\n"), acquired.Attempt.Proof)
}

// The recipe record is scoped to the declared environment and its owner's
// application, the one the owner's approved body references, so the broker
// issues for that owner when the parent names several.
func TestProviderRequestRecipeOwnerScope(t *testing.T) {
	other := authorityScope + "/providers/Applications.Core/applications/other"
	app := authorityScope + "/providers/Applications.Core/applications/app"
	widen := func(refs ...model.PropertyReference) func(*WorkBounds) {
		return func(b *WorkBounds) {
			b.Application, b.Applications = "", []string{app, other}
			b.Environment = ""
			b.Environments = []string{providerEnvironment, authorityScope + "/providers/Applications.Core/environments/second"}
			b.PropertyReferences = refs
		}
	}
	ref := func(target string) model.PropertyReference {
		return model.PropertyReference{Source: strings.ToLower(authorityTarget), Path: "/properties/application", Target: target}
	}
	t.Run("referenced application", func(t *testing.T) {
		h := newProviderHarness(t, widen(ref(app)))
		h.next.status = http.StatusCreated
		out, status, code := h.send(t, h.recipePut(t, declaration()))
		require.NotNil(t, out, "%d %s", status, code)
		nested := h.nestedRecord(t, routedOp(out)).Approval
		require.Equal(t, []string{providerEnvironment}, nested.EnvironmentIDs())
		require.Equal(t, []string{app}, nested.ApplicationIDs())
	})
	t.Run("no reference among several applications", func(t *testing.T) {
		h := newProviderHarness(t, widen())
		h.next.status = http.StatusCreated
		out, status, code := h.send(t, h.recipePut(t, declaration()))
		require.NotNil(t, out, "%d %s", status, code)
		require.Empty(t, h.nestedRecord(t, routedOp(out)).Approval.ApplicationIDs())
	})
	t.Run("referenced application of another environment", func(t *testing.T) {
		h := newProviderHarness(t, widen(ref(app)))
		h.envs.applicationEnvironment = authorityScope + "/providers/Applications.Core/environments/second"
		out, _, code := h.send(t, h.recipePut(t, declaration()))
		require.Nil(t, out)
		require.Equal(t, v1.CodeGrantScopeExceeded, code)
	})
	// The recipe child keeps the parent's planned Azure environments in its
	// own scope, so a parent planning another environment does not deny it.
	second := authorityScope + "/providers/Applications.Core/environments/second"
	azure := CloudScope{Azure: "/planes/azure/azure/subscriptions/00000000-0000-0000-0000-000000000000"}
	for name, tc := range map[string]struct {
		scopes map[string]CloudScope
		want   []string
	}{
		"another environment planned": {map[string]CloudScope{strings.ToLower(second): azure}, nil},
		"both environments planned": {
			map[string]CloudScope{strings.ToLower(second): azure, strings.ToLower(providerEnvironment): azure},
			[]string{providerEnvironment},
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newProviderHarnessPlan(t, func(p *DeploymentPlan) { p.EnvironmentScopes = tc.scopes }, widen(ref(app)))
			require.NotEmpty(t, h.record.Approval.PlannedAzureEnvironments)
			h.next.status = http.StatusCreated
			out, status, code := h.send(t, h.recipePut(t, declaration()))
			require.NotNil(t, out, "%d %s", status, code)
			nested := h.nestedRecord(t, routedOp(out)).Approval
			require.Equal(t, []string{providerEnvironment}, nested.EnvironmentIDs())
			require.Equal(t, tc.want, nested.PlannedAzureEnvironments)
		})
	}
}

func TestProviderRequestRecipeDenials(t *testing.T) {
	for name, tc := range map[string]struct {
		setup func(*testing.T, *providerHarness) *http.Request
		code  string
	}{
		"not the holder": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				return providerPut(t, componentContext(t.Context(), "dynamic-rp"), h.held, http.MethodPut, recipeDeploymentPath, recipeBody, to.Ptr(declaration()))
			},
			code: v1.CodeOperationNotAssigned,
		},
		"unverified caller": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				return providerPut(t, t.Context(), h.held, http.MethodPut, recipeDeploymentPath, recipeBody, to.Ptr(declaration()))
			},
			code: v1.CodeInvalidAuthenticationInfo,
		},
		"the deployment engine": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				anchor := rootAnchor(t, h.r.options.Store, h.record.ID)
				return providerPut(t, h.submitter, anchor, http.MethodPut, recipeDeploymentPath, recipeBody, to.Ptr(declaration()))
			},
			code: v1.CodeGrantScopeExceeded,
		},
		"stale attempt": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				stale := h.held
				stale.Attempt.Generation++
				return providerPut(t, h.rp, stale, http.MethodPut, recipeDeploymentPath, recipeBody, to.Ptr(declaration()))
			},
			code: v1.CodeOperationNotAssigned,
		},
		"unregistered recipe": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				d := declaration()
				d.Name = "other"
				return h.recipePut(t, d)
			},
			code: v1.CodeGrantScopeExceeded,
		},
		"another resource type": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				d := declaration()
				d.ResourceType = "Applications.Datastores/redisCaches"
				h.envs.recipes[strings.ToLower(d.Environment+" "+d.ResourceType+" default")] = RecipeRegistration{Kind: "bicep", TemplatePath: recipeTemplatePath}
				return h.recipePut(t, d)
			},
			code: v1.CodeGrantScopeExceeded,
		},
		"a UCP of another release runs": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				h.r.options.ReleaseGate = fakeGate{reason: "waiting for pods that run another release of Radius to stop: ucp-old"}
				return h.recipePut(t, declaration())
			},
			code: v1.CodeAuthorizationUnavailable,
		},
		"release gate unreadable": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				h.r.options.ReleaseGate = fakeGate{err: errors.New("pods are forbidden")}
				return h.recipePut(t, declaration())
			},
			code: v1.CodeAuthorizationUnavailable,
		},
		"environment reads unconfigured": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				h.r.options.Environments = nil
				return h.recipePut(t, declaration())
			},
			code: v1.CodeAuthorizationUnavailable,
		},
		"swapped template path": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				d := declaration()
				d.TemplatePath = "attacker.example/recipes/redis:1.0"
				return h.recipePut(t, d)
			},
			code: v1.CodeGrantScopeExceeded,
		},
		"terraform registration": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				for key, reg := range h.envs.recipes {
					reg.Kind = "terraform"
					h.envs.recipes[key] = reg
				}
				return h.recipePut(t, declaration())
			},
			code: v1.CodeGrantScopeExceeded,
		},
		"digest other than the registered pin": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				for key, reg := range h.envs.recipes {
					reg.TemplatePath = "registry.example/recipes/redis@sha256:" + strings.Repeat("1", 64)
					h.envs.recipes[key] = reg
				}
				d := declaration()
				d.TemplatePath = "registry.example/recipes/redis@sha256:" + strings.Repeat("1", 64)
				return h.recipePut(t, d)
			},
			code: v1.CodeGrantScopeExceeded,
		},
		"environment not the record's": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				d := declaration()
				d.Environment = authorityScope + "/providers/Applications.Core/environments/other"
				h.envs.recipes[strings.ToLower(d.Environment+" Applications.Core/containers default")] = RecipeRegistration{Kind: "bicep", TemplatePath: recipeTemplatePath}
				return h.recipePut(t, d)
			},
			code: v1.CodeGrantScopeExceeded,
		},
		"recipe writes another environment": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				h.f.plan.Bounds.Environment = authorityScope + "/providers/Applications.Core/environments/other"
				return h.recipePut(t, declaration())
			},
			code: v1.CodeGrantScopeExceeded,
		},
		"malformed declaration": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				req := h.recipePut(t, declaration())
				req.Header.Set(model.RecipeHeader, "environment=x")
				return req
			},
			code: v1.CodeOperationInputMismatch,
		},
		"two declarations": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				req := h.recipePut(t, declaration())
				req.Header.Add(model.RecipeHeader, req.Header.Get(model.RecipeHeader))
				return req
			},
			code: v1.CodeOperationInputMismatch,
		},
		"not a deployment": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				return providerPut(t, h.rp, h.held, http.MethodPut, recipeResource, recipeBody, to.Ptr(declaration()))
			},
			code: v1.CodeGrantScopeExceeded,
		},
		"no inline template": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				return providerPut(t, h.rp, h.held, http.MethodPut, recipeDeploymentPath, `{"properties":{"mode":"Incremental"}}`, to.Ptr(declaration()))
			},
			code: v1.CodeOperationInputMismatch,
		},
		"revoked parent": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				_, err := unwrapStore(h.r.options.Store).revoke(t.Context(), h.record.ID)
				require.NoError(t, err)
				return h.recipePut(t, declaration())
			},
			code: v1.CodeExecutionRecordNotActive,
		},
		// Only a provider's recipe deployment PUT declares a recipe.
		"declaration on a callback read": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				anchor := rootAnchor(t, h.r.options.Store, h.record.ID)
				req := stamped(t, h.submitter, anchor, http.MethodGet, "http://applications-rp"+authorityTarget+"?api-version="+testAPIVersion, "")
				value, err := declaration().MarshalHeader()
				require.NoError(t, err)
				req.Header.Set(model.RecipeHeader, value)
				return req
			},
			code: v1.CodeOperationInputMismatch,
		},
		"recipe within a recipe": {
			setup: func(t *testing.T, h *providerHarness) *http.Request {
				out, status, code := h.send(t, h.recipePut(t, declaration()))
				require.NotNil(t, out, "%d %s", status, code)
				nested := h.nestedRecord(t, routedOp(out))
				// The engine's callback under the recipe is assigned to
				// applications-rp, which then declares a recipe under it.
				anchor := rootAnchor(t, h.r.options.Store, nested.ID)
				h.f.plan.Requests = append(h.f.plan.Requests, Route{Method: http.MethodPut, Path: authorityTarget})
				h.f.bounds = approvedBounds(nested.Approval)
				inner := claimRouted(t, h.contractHarness, stamped(t, h.submitter, anchor, http.MethodPut, "http://applications-rp"+recipeResource+"?api-version="+testAPIVersion, `{"properties":{}}`))
				return providerPut(t, h.rp, inner, http.MethodPut, recipeDeploymentPath, recipeBody, to.Ptr(declaration()))
			},
			code: v1.CodeGrantScopeExceeded,
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newProviderHarness(t)
			req := tc.setup(t, h)
			*h.next = recordingTransport{}
			out, status, code := h.send(t, req)
			require.Nil(t, out)
			require.Equal(t, tc.code, code, "%d %s", status, code)
			require.Nil(t, h.next.req, "a denied request is not forwarded")
		})
	}
}

// fakeGate is a hashmigration.Gate that returns reason and err.
type fakeGate struct {
	reason string
	err    error
}

func (g fakeGate) Wait(context.Context) (string, error) { return g.reason, g.err }

func managedSecretPath(t *testing.T) string {
	t.Helper()
	owner, err := resources.ParseResource(authorityTarget)
	require.NoError(t, err)
	return authorityScope + "/providers/" + secret.SecuritySecretsResourceType + "/" + secret.ManagedSecretName(owner)
}

// A provider holding an operation may write and delete the one managed
// secret its resource owns; the secret type's provider runs it.
func TestProviderRequestManagedSecret(t *testing.T) {
	body := `{"properties":{"environment":"` + providerEnvironment + `","data":{}}}`
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			h := newProviderHarness(t)
			h.r.options.ReleaseGate = fakeGate{}
			h.next.status = http.StatusOK
			b := body
			if method == http.MethodDelete {
				b = ""
			}
			out, status, code := h.send(t, providerPut(t, h.rp, h.held, method, managedSecretPath(t), b, nil))
			require.NotNil(t, out, "%d %s", status, code)
			op := routedOp(out)
			require.Equal(t, secretComponent, op.Approval.AssignedComponent)
			nested := h.nestedRecord(t, op)
			require.Equal(t, model.ProviderRequestManagedSecret, nested.Approval.ProviderRequest.Kind)
			require.Equal(t, h.record.Approval.Submitter, nested.Approval.Submitter)
			require.Nil(t, nested.Approval.Recipe)
			require.Len(t, nested.Approval.Bounds, 1)
			require.Equal(t, model.RecordActive, nested.Status)
		})
	}

	for name, tc := range map[string]struct {
		path, body string
	}{
		"another secret":            {path: authorityScope + "/providers/Radius.Security/secrets/other", body: body},
		"another environment":       {path: managedSecretPath(t), body: `{"properties":{"environment":"` + authorityScope + `/providers/Applications.Core/environments/other"}}`},
		"no environment":            {path: managedSecretPath(t), body: `{"properties":{}}`},
		"a resource the record has": {path: authorityTarget, body: body},
	} {
		t.Run(name, func(t *testing.T) {
			h := newProviderHarness(t)
			out, _, code := h.send(t, providerPut(t, h.rp, h.held, http.MethodPut, tc.path, tc.body, nil))
			require.Nil(t, out)
			require.Equal(t, v1.CodeGrantScopeExceeded, code)
		})
	}
}

// A provider-requested recipe runs as its environment's template identity, so
// UCP approves its Kubernetes extension resources in that environment's
// namespace, or with an application, in the application's.
func TestProviderRequestRecipeKubernetesNamespaces(t *testing.T) {
	kubernetes := func(namespaces ...string) []KubernetesOperation {
		var ops []KubernetesOperation
		for _, ns := range namespaces {
			ops = append(ops, KubernetesOperation{Method: http.MethodPut, Namespace: ns, Type: "apps/Deployment", Name: "redis"})
		}
		return ops
	}
	t.Run("approves the environment namespace", func(t *testing.T) {
		h := newProviderHarness(t)
		h.envs.namespaces = map[string]string{providerEnvironment: "team"}
		h.f.plan.Kubernetes = kubernetes("team", "team")
		h.next.status = http.StatusCreated
		out, status, code := h.send(t, h.recipePut(t, declaration()))
		require.NotNil(t, out, "%d %s", status, code)
		op := routedOp(out)
		require.Equal(t, model.OperationOrigin{Kind: model.OriginTemplate}, op.Origin, "the recipe runs as the environment's template identity")
		require.Equal(t, []string{"team"}, h.nestedRecord(t, op).Approval.KubernetesNamespaces)
	})
	t.Run("approves the application namespace", func(t *testing.T) {
		h := newProviderHarness(t)
		require.NotEmpty(t, h.record.Approval.ApplicationIDs())
		h.envs.namespaces = map[string]string{providerEnvironment: "team"}
		h.envs.appNamespaces = map[string]string{h.record.Approval.ApplicationIDs()[0]: "team-app"}
		h.f.plan.Kubernetes = kubernetes("team-app", "team")
		h.next.status = http.StatusCreated
		out, status, code := h.send(t, h.recipePut(t, declaration()))
		require.NotNil(t, out, "%d %s", status, code)
		require.Equal(t, []string{"team", "team-app"}, h.nestedRecord(t, routedOp(out)).Approval.KubernetesNamespaces)
	})
	t.Run("denies a namespace other than the application's", func(t *testing.T) {
		h := newProviderHarness(t)
		h.envs.namespaces = map[string]string{providerEnvironment: "team"}
		h.envs.appNamespaces = map[string]string{h.record.Approval.ApplicationIDs()[0]: "team-app"}
		h.f.plan.Kubernetes = kubernetes("other")
		out, status, code := h.send(t, h.recipePut(t, declaration()))
		require.Nil(t, out)
		require.Equal(t, http.StatusBadRequest, status, code)
	})
	t.Run("denies an unreadable environment", func(t *testing.T) {
		h := newProviderHarness(t)
		h.envs.namespaceErr = ErrEnvironmentNotFound
		h.f.plan.Kubernetes = kubernetes("team")
		out, _, code := h.send(t, h.recipePut(t, declaration()))
		require.Nil(t, out)
		require.Equal(t, v1.CodeGrantScopeExceeded, code)
	})
}

// directDeleteHeld binds a user's direct delete of authorityTarget and claims
// its operation as testOwner, the provider that also owns the managed secret.
func directDeleteHeld(t *testing.T) (*authorityFixture, *Runtime, *model.Operation, CallbackAnchor) {
	t.Helper()
	return directDeleteHeldForce(t, false)
}

// directDeleteHeldForce is directDeleteHeld for a user's delete with or
// without force.
func directDeleteHeldForce(t *testing.T, force bool) (*authorityFixture, *Runtime, *model.Operation, CallbackAnchor) {
	t.Helper()
	f, r := directRuntime(t)
	r.options.Router.(*routerFake).owners["radius.security/secrets"] = testOwner
	req := directRequest(aliceContext(t), http.MethodDelete, authorityTarget, "")
	if force {
		req.URL.RawQuery += "&force=true"
	}
	out, response := bindProxy(r, req)
	require.Nil(t, response)
	op, work := directWork(t, out)
	return f, r, op, CallbackAnchor{Envelope: op.Envelope(), Attempt: claimWork(t, f, op, work)}
}

// A provider that holds a user's direct delete of a resource may delete the
// managed secret that resource owns. UCP issues the delete its own direct
// record for the user, run by the secret type's provider.
func TestProviderRequestDirectManagedSecretDelete(t *testing.T) {
	f, r, parent, held := directDeleteHeld(t)
	rp := componentContext(t.Context(), "applications-rp")
	out, response := bindProxy(r, providerPut(t, rp, held, http.MethodDelete, managedSecretPath(t), "", nil))
	if response != nil {
		status, code := denialOf(t, rp, response)
		t.Fatalf("%d %s", status, code)
	}
	op := routedOp(out)
	require.NotNil(t, op)
	require.NotEqual(t, parent.RecordID, op.RecordID)
	require.Equal(t, testOwner, op.Approval.AssignedComponent)
	require.Equal(t, model.ManagedSecretDeleteAction, op.Approval.Action)
	requireInputFields(t, f.store, op, out)
	record, _, err := f.store.GetRecord(t.Context(), op.RecordID)
	require.NoError(t, err)
	bound := []model.ActionTarget{{Action: model.ManagedSecretDeleteAction, Target: strings.ToLower(managedSecretPath(t))}}
	require.True(t, record.Approval.Direct)
	require.Equal(t, testOwner, record.Approval.Submitter)
	parentRecord, _, err := f.store.GetRecord(t.Context(), parent.RecordID)
	require.NoError(t, err)
	require.Equal(t, parentRecord.Approval.Subject, record.Approval.Subject)
	require.Equal(t, parentRecord.ExpiresAt, record.ExpiresAt)
	require.Equal(t, bound, record.Approval.Bounds)
	require.Equal(t, bound, record.Approval.Routes)
}

func TestProviderRequestDirectManagedSecretDeleteDenials(t *testing.T) {
	rp := func(t *testing.T) context.Context { return componentContext(t.Context(), "applications-rp") }
	for name, setup := range map[string]func(*testing.T) (*Runtime, *http.Request){
		"another secret": func(t *testing.T) (*Runtime, *http.Request) {
			_, r, _, held := directDeleteHeld(t)
			return r, providerPut(t, rp(t), held, http.MethodDelete, authorityScope+"/providers/Radius.Security/secrets/other", "", nil)
		},
		"a write of the managed secret": func(t *testing.T) (*Runtime, *http.Request) {
			_, r, _, held := directDeleteHeld(t)
			body := `{"properties":{"environment":"` + directEnvironment + `","data":{}}}`
			return r, providerPut(t, rp(t), held, http.MethodPut, managedSecretPath(t), body, nil)
		},
		"a stale attempt": func(t *testing.T) (*Runtime, *http.Request) {
			_, r, _, held := directDeleteHeld(t)
			held.Attempt.Proof = strings.Repeat("A", len(held.Attempt.Proof))
			return r, providerPut(t, rp(t), held, http.MethodDelete, managedSecretPath(t), "", nil)
		},
		"another component": func(t *testing.T) (*Runtime, *http.Request) {
			_, r, _, held := directDeleteHeld(t)
			return r, providerPut(t, componentContext(t.Context(), "dynamic-rp"), held, http.MethodDelete, managedSecretPath(t), "", nil)
		},
		"under a direct write": func(t *testing.T) (*Runtime, *http.Request) {
			f, r := directRuntime(t)
			r.options.Router.(*routerFake).owners["radius.security/secrets"] = testOwner
			out, response := bindProxy(r, directRequest(aliceContext(t), http.MethodPut, authorityTarget, `{"properties":{"environment":"`+directEnvironment+`"}}`))
			require.Nil(t, response)
			op, work := directWork(t, out)
			held := CallbackAnchor{Envelope: op.Envelope(), Attempt: claimWork(t, f, op, work)}
			return r, providerPut(t, rp(t), held, http.MethodDelete, managedSecretPath(t), "", nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, req := setup(t)
			out, response := bindProxy(r, req)
			require.Nil(t, out)
			require.NotNil(t, response)
			status, code := denialOf(t, rp(t), response)
			require.GreaterOrEqual(t, status, http.StatusBadRequest, code)
			if name == "under a direct write" {
				require.Equal(t, http.StatusForbidden, status, code)
			}
		})
	}
}

// A provider's delete of a managed secret or recipe output under a user's
// direct delete may carry force only when UCP bound the user's delete with
// force; the delete UCP issues then pins force, and otherwise does not.
func TestProviderRequestCascadedDeleteForce(t *testing.T) {
	rp := func(t *testing.T) context.Context { return componentContext(t.Context(), "applications-rp") }
	for _, target := range []string{"managed secret", "recipe output"} {
		for _, tc := range []struct {
			name          string
			parent, child bool
		}{
			{name: "unforced owner delete, unforced child"},
			{name: "unforced owner delete, forced child", child: true},
			{name: "forced owner delete, unforced child", parent: true},
			{name: "forced owner delete, forced child", parent: true, child: true},
		} {
			t.Run(target+"/"+tc.name, func(t *testing.T) {
				f, r, _, held := directDeleteHeldForce(t, tc.parent)
				path := managedSecretPath(t)
				if target == "recipe output" {
					path = recipeResource
					recordRecipeWrite(t, r, recipeResource, authorityTarget)
				}
				req := providerPut(t, rp(t), held, http.MethodDelete, path, "", nil)
				if tc.child {
					req.URL.RawQuery += "&force=true"
				}
				out, response := bindProxy(r, req)
				if tc.child && !tc.parent {
					require.Nil(t, out)
					status, code := denialOf(t, rp(t), response)
					require.Equal(t, http.StatusForbidden, status, code)
					require.Equal(t, v1.CodeGrantScopeExceeded, code)
					return
				}
				if response != nil {
					status, code := denialOf(t, rp(t), response)
					t.Fatalf("%d %s", status, code)
				}
				op := routedOp(out)
				require.NotNil(t, op)
				requireInputFields(t, f.store, op, out)
				stored, err := f.store.GetOperation(t.Context(), op.RecordID, op.ID)
				require.NoError(t, err)
				require.Equal(t, tc.child, model.BoundForce(stored.Operation), "the issued delete pins the provider's force")
			})
		}
	}
}

// recordRecipeWrite records that the recipe of owner wrote resource.
func recordRecipeWrite(t *testing.T, r *Runtime, resource, owner string) {
	t.Helper()
	require.NoError(t, unwrapStore(r.options.Store).recordRecipeOutput(t.Context(),
		recipeOutput{ResourceID: resource, Owner: owner, RecordID: "recipe-record", RecordedAt: time.Now()}))
}

// A provider that holds a user's direct delete of a resource may delete what
// that resource's recipe wrote, as UCP recorded it. UCP issues the delete its
// own direct record for the user, run by the output's provider, and removes
// the entry once the delete has finished, so the delete is not admitted twice.
func TestProviderRequestRecipeOutputDelete(t *testing.T) {
	for _, tc := range []struct {
		name    string
		next    recordingTransport
		removed bool
	}{
		{name: "deleted", next: recordingTransport{status: http.StatusNoContent}, removed: true},
		{name: "already gone", next: recordingTransport{status: http.StatusNotFound}, removed: true},
		{name: "accepted", next: recordingTransport{status: http.StatusAccepted}},
		{name: "rejected", next: recordingTransport{status: http.StatusConflict}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r, parent, held := directDeleteHeld(t)
			recordRecipeWrite(t, r, recipeResource, authorityTarget)
			rp := componentContext(t.Context(), "applications-rp")
			out, response := bindProxy(r, providerPut(t, rp, held, http.MethodDelete, recipeResource, "", nil))
			if response != nil {
				status, code := denialOf(t, rp, response)
				t.Fatalf("%d %s", status, code)
			}
			op := routedOp(out)
			require.NotNil(t, op)
			require.NotEqual(t, parent.RecordID, op.RecordID)
			require.Equal(t, testOwner, op.Approval.AssignedComponent)
			record, _, err := f.store.GetRecord(t.Context(), op.RecordID)
			require.NoError(t, err)
			bound := []model.ActionTarget{{Action: op.Approval.Action, Target: strings.ToLower(recipeResource)}}
			require.True(t, model.IsDeleteAction(op.Approval.Action))
			require.True(t, record.Approval.Direct)
			require.Equal(t, testOwner, record.Approval.Submitter)
			require.Equal(t, bound, record.Approval.Bounds)
			require.Equal(t, bound, record.Approval.Routes)
			parentRecord, _, err := f.store.GetRecord(t.Context(), parent.RecordID)
			require.NoError(t, err)
			require.Equal(t, parentRecord.Approval.Subject, record.Approval.Subject)
			require.Equal(t, parentRecord.ExpiresAt, record.ExpiresAt)

			next := tc.next
			transport, err := NewEnvelopeTransport(&next, "radius-system", []string{"applications-rp"})
			require.NoError(t, err)
			_, _ = transport.RoundTrip(out)
			entry, err := unwrapStore(r.options.Store).readRecipeOutput(t.Context(), recipeResource)
			require.NoError(t, err)
			if !tc.removed {
				require.NotNil(t, entry)
				return
			}
			require.Nil(t, entry)

			// A replay of the delete finds no entry.
			out, response = bindProxy(r, providerPut(t, rp, held, http.MethodDelete, recipeResource, "", nil))
			require.Nil(t, out)
			status, code := denialOf(t, rp, response)
			require.Equal(t, http.StatusNotFound, status, code)
		})
	}
}

func TestProviderRequestRecipeOutputDeleteDenials(t *testing.T) {
	rp := func(t *testing.T) context.Context { return componentContext(t.Context(), "applications-rp") }
	for _, tc := range []struct {
		name   string
		setup  func(*testing.T) (*Runtime, *http.Request)
		status int
		code   string
	}{
		{
			name: "an unrecorded target is not found",
			setup: func(t *testing.T) (*Runtime, *http.Request) {
				_, r, _, held := directDeleteHeld(t)
				return r, providerPut(t, rp(t), held, http.MethodDelete, recipeResource, "", nil)
			},
			status: http.StatusNotFound, code: v1.CodeNotFound,
		},
		{
			name: "another resource's output",
			setup: func(t *testing.T) (*Runtime, *http.Request) {
				_, r, _, held := directDeleteHeld(t)
				recordRecipeWrite(t, r, recipeResource, authorityScope+"/providers/Applications.Core/containers/other")
				return r, providerPut(t, rp(t), held, http.MethodDelete, recipeResource, "", nil)
			},
			status: http.StatusForbidden, code: v1.CodeGrantScopeExceeded,
		},
		{
			name: "the deleted resource itself",
			setup: func(t *testing.T) (*Runtime, *http.Request) {
				_, r, _, held := directDeleteHeld(t)
				recordRecipeWrite(t, r, authorityTarget, authorityTarget)
				return r, providerPut(t, rp(t), held, http.MethodDelete, authorityTarget, "", nil)
			},
			status: http.StatusForbidden, code: v1.CodeGrantScopeExceeded,
		},
		{
			name: "a write of a recorded output",
			setup: func(t *testing.T) (*Runtime, *http.Request) {
				_, r, _, held := directDeleteHeld(t)
				recordRecipeWrite(t, r, recipeResource, authorityTarget)
				return r, providerPut(t, rp(t), held, http.MethodPut, recipeResource, `{"properties":{}}`, nil)
			},
			status: http.StatusForbidden,
		},
		{
			name: "a stale attempt",
			setup: func(t *testing.T) (*Runtime, *http.Request) {
				_, r, _, held := directDeleteHeld(t)
				recordRecipeWrite(t, r, recipeResource, authorityTarget)
				held.Attempt.Proof = strings.Repeat("A", len(held.Attempt.Proof))
				return r, providerPut(t, rp(t), held, http.MethodDelete, recipeResource, "", nil)
			},
		},
		{
			name: "another component",
			setup: func(t *testing.T) (*Runtime, *http.Request) {
				_, r, _, held := directDeleteHeld(t)
				recordRecipeWrite(t, r, recipeResource, authorityTarget)
				return r, providerPut(t, componentContext(t.Context(), "dynamic-rp"), held, http.MethodDelete, recipeResource, "", nil)
			},
		},
		{
			name: "under a direct write",
			setup: func(t *testing.T) (*Runtime, *http.Request) {
				f, r := directRuntime(t)
				recordRecipeWrite(t, r, recipeResource, authorityTarget)
				out, response := bindProxy(r, directRequest(aliceContext(t), http.MethodPut, authorityTarget, `{"properties":{"environment":"`+directEnvironment+`"}}`))
				require.Nil(t, response)
				op, work := directWork(t, out)
				held := CallbackAnchor{Envelope: op.Envelope(), Attempt: claimWork(t, f, op, work)}
				return r, providerPut(t, rp(t), held, http.MethodDelete, recipeResource, "", nil)
			},
			status: http.StatusForbidden,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, req := tc.setup(t)
			out, response := bindProxy(r, req)
			require.Nil(t, out)
			require.NotNil(t, response)
			status, code := denialOf(t, rp(t), response)
			require.GreaterOrEqual(t, status, http.StatusBadRequest, code)
			if tc.status != 0 {
				require.Equal(t, tc.status, status, code)
			}
			if tc.code != "" {
				require.Equal(t, tc.code, code)
			}
		})
	}
}
