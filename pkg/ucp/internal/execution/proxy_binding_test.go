package execution

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	armrpc_controller "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	radius_ctrl "github.com/radius-project/radius/pkg/ucp/frontend/controller/radius"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// downstreamRecorder records every mutating request the proxy forwards.
type downstreamRecorder struct {
	mu       sync.Mutex
	forwards []*http.Request
}

func (d *downstreamRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet {
		d.mu.Lock()
		d.forwards = append(d.forwards, req)
		d.mu.Unlock()
	}
	return &http.Response{StatusCode: http.StatusAccepted, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader([]byte("{}"))), Request: req}, nil
}

func seedRoute(t *testing.T, db database.Client, id resources.ID) {
	t.Helper()
	typeID, err := datamodel.ResourceTypeIDFromResourceID(id)
	require.NoError(t, err)
	locationID, err := datamodel.ResourceProviderLocationIDFromResourceID(id, v1.LocationGlobal)
	require.NoError(t, err)
	for key, data := range map[string]any{
		id.PlaneScope(): datamodel.RadiusPlane{},
		id.RootScope():  datamodel.ResourceGroup{},
		typeID.String(): datamodel.ResourceType{},
		locationID.String(): datamodel.Location{Properties: datamodel.LocationProperties{ResourceTypes: map[string]datamodel.LocationResourceTypeConfiguration{
			strings.TrimPrefix(id.Type(), id.ProviderNamespace()+"/"): {APIVersions: map[string]datamodel.LocationAPIVersionConfiguration{testAPIVersion: {}, "2020-10-01": {}}},
		}}},
	} {
		require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: data}))
	}
}

func countOperations(t *testing.T, s *Store) int {
	t.Helper()
	n := 0
	require.NoError(t, s.each(t.Context(), model.OperationType, func(database.Object) error { n++; return nil }))
	return n
}

func TestProxySubmitsOnlyTheServerPlannedTemplate(t *testing.T) {
	t.Parallel()
	server := pfEngine(t, groupOperations, nil)
	db := inmemory.NewClient()
	id := resources.MustParse(pfDeployment)
	seedRoute(t, db, id)
	sm := statusmanager.NewMockStatusManager(gomock.NewController(t))
	sm.EXPECT().QueueAsyncOperation(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	downstream := &downstreamRecorder{}
	registry := groupRegistry{groupEnv: groupEnvBody, groupPack: groupPackBody}
	controller, err := radius_ctrl.NewProxyController(armrpc_controller.Options{DatabaseClient: db, StatusManager: sm},
		downstream, server.URL, radius_ctrl.WithDeploymentPlanner(func(req *http.Request, endpoint string) rest.Response {
			if err := PrepareUnboundDeployment(req, endpoint, http.DefaultTransport, registry, false); err != nil {
				return ErrorResponse(req.Context(), err, req.Method, req.URL.Path)
			}
			return nil
		}))
	require.NoError(t, err)
	run := func() *httptest.ResponseRecorder {
		req := pfRequest(notificationDeployment(t))
		ctx := v1.WithARMRequestContext(t.Context(), &v1.ARMRequestContext{APIVersion: "2020-10-01", ResourceID: id, OriginalURL: *req.URL})
		w := httptest.NewRecorder()
		resp, err := controller.Run(ctx, w, req.WithContext(ctx))
		require.NoError(t, err)
		if resp != nil {
			require.NoError(t, resp.Apply(ctx, w, req))
		}
		return w
	}
	require.Equal(t, http.StatusAccepted, run().Code)
	require.Len(t, downstream.forwards, 1)
	body, err := io.ReadAll(downstream.forwards[0].Body)
	require.NoError(t, err)
	require.Contains(t, string(body), "__radiusDelegatingResources")
	require.NotContains(t, string(server.Requests()[0].Body), "__radiusDelegatingResources")
	delete(registry, groupPack)
	require.NotEqual(t, http.StatusAccepted, run().Code)
	require.Len(t, downstream.forwards, 1, "a failed lookup must stop the original PUT")
}

// The proxy controller passes the caller's escaped path to the binder, so a
// named callback that escapes a character its canonical form does not is
// refused before an operation is created or the request is forwarded, while
// the canonical spelling binds. Unnamed engine mutations are refused, while
// unnamed user traffic is proxied unchanged.
func TestProxyControllerBindsCallbackEscapedPath(t *testing.T) {
	_, r := enforcedRuntime(t)
	record := issueRecord(t, r, requestHeaderContext(t, t.Context(), "alice"))
	anchor := rootAnchor(t, r.options.Store, record.ID)
	submitter := componentContext(t.Context(), "bicep-de")
	id := resources.MustParse(authorityTarget)
	routes := inmemory.NewClient()
	seedRoute(t, routes, id)
	sm := statusmanager.NewMockStatusManager(gomock.NewController(t))
	sm.EXPECT().QueueAsyncOperation(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	downstream := &downstreamRecorder{}
	p, err := radius_ctrl.NewProxyController(armrpc_controller.Options{DatabaseClient: routes, StatusManager: sm},
		downstream, "http://applications-rp", radius_ctrl.WithRequestBinder(r))
	require.NoError(t, err)

	run := func(caller context.Context, path string, named bool) *httptest.ResponseRecorder {
		t.Helper()
		downstream.forwards = nil
		req := httptest.NewRequest(http.MethodPut, path+"?api-version="+testAPIVersion, strings.NewReader(`{"properties":{}}`))
		if named {
			stamped := callbackRequest(t, submitter, anchor, "")
			for _, name := range []string{model.EnvelopeHeader, AttemptHeader, RecordHeader} {
				req.Header.Set(name, stamped.Header.Get(name))
			}
		}
		ctx := v1.WithARMRequestContext(caller, &v1.ARMRequestContext{APIVersion: testAPIVersion, ResourceID: id, OriginalURL: *req.URL})
		w := httptest.NewRecorder()
		response, err := p.Run(ctx, w, req.WithContext(ctx))
		require.NoError(t, err)
		if response != nil {
			require.NoError(t, response.Apply(ctx, w, req))
		}
		return w
	}
	escaped := strings.Replace(authorityTarget, "/web", "/w%65b", 1)

	before := countOperations(t, r.options.Store)
	w := run(submitter, escaped, true)
	requireHTTPCode(t, w, http.StatusConflict, v1.CodeOperationInputMismatch)
	require.Empty(t, downstream.forwards, "a refused callback is not forwarded")
	require.Equal(t, before, countOperations(t, r.options.Store), "a refused callback creates no operation")

	w = run(submitter, authorityTarget, true)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Len(t, downstream.forwards, 1)
	bound, ok := downstream.forwards[0].Context().Value(routedOperationKey{}).(routedOperation)
	require.True(t, ok, "the canonical callback is bound")
	require.NotNil(t, bound.op)
	require.Equal(t, before+1, countOperations(t, r.options.Store))

	w = run(submitter, escaped, false)
	requireHTTPCode(t, w, http.StatusForbidden, v1.CodeExecutionRecordNotActive)
	require.Empty(t, downstream.forwards, "an unanchored engine mutation is not forwarded")
	require.Equal(t, before+1, countOperations(t, r.options.Store))

	// A user's direct write binds the path the user sent, so it must be the
	// canonical spelling too.
	alice := requestHeaderContext(t, t.Context(), "alice")
	w = run(alice, escaped, false)
	requireHTTPCode(t, w, http.StatusConflict, v1.CodeOperationInputMismatch)
	require.Empty(t, downstream.forwards, "a refused direct write is not forwarded")

	w = run(alice, authorityTarget, false)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Len(t, downstream.forwards, 1)
	require.NotNil(t, downstream.forwards[0].Context().Value(routedOperationKey{}), "the canonical direct write is bound")
}

// A nested deployment's status resource is recorded only in a shape the
// proxy controller dispatches: the deployment engine's
// deployments/{name}/operationStatuses/{n} poll passes the frontend, reaches
// the engine once and ends the parent operation, while a shape the frontend
// refuses, such as deploymentOperationStatuses, is never recorded as one.
func TestProxyControllerDispatchesDeploymentPoll(t *testing.T) {
	const apiVersion = "2020-10-01"
	controller := func(t *testing.T, h *contractHarness) armrpc_controller.Controller {
		routes := inmemory.NewClient()
		seedRoute(t, routes, resources.MustParse(nestedDeploymentPath))
		sm := statusmanager.NewMockStatusManager(gomock.NewController(t))
		sm.EXPECT().QueueAsyncOperation(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		p, err := radius_ctrl.NewProxyController(armrpc_controller.Options{DatabaseClient: routes, StatusManager: sm},
			h.transport, "http://bicep-de", radius_ctrl.WithRequestBinder(h.r))
		require.NoError(t, err)
		return p
	}
	poll := func(t *testing.T, h *contractHarness, p armrpc_controller.Controller, anchor CallbackAnchor, path string) (*httptest.ResponseRecorder, error) {
		t.Helper()
		req := stamped(t, h.submitter, anchor, http.MethodGet, path+"?api-version="+apiVersion, "")
		ctx := v1.WithARMRequestContext(h.submitter, &v1.ARMRequestContext{APIVersion: apiVersion, ResourceID: resources.MustParse(path), OriginalURL: *req.URL})
		w := httptest.NewRecorder()
		response, err := p.Run(ctx, w, req.WithContext(ctx))
		if err == nil && response != nil {
			require.NoError(t, response.Apply(ctx, w, req))
		}
		return w, err
	}
	accept := func(t *testing.T, statusPath string) (*contractHarness, CallbackAnchor, *model.Operation) {
		h, _, anchor := nestedHarness(t)
		h.next.status = http.StatusCreated
		h.next.header = http.Header{"Azure-Asyncoperation": {"http://bicep-de" + statusPath + "?api-version=" + apiVersion}}
		out, status, code := h.send(t, nestedPut(t, h, anchor, "?api-version="+apiVersion, nestedBody))
		require.NotNil(t, out, "%d %s", status, code)
		*h.next = recordingTransport{}
		parents := callbackOps(t, h.r.options.Store, anchor.Envelope.RecordID, anchor.Envelope.OperationID)
		require.Len(t, parents, 1)
		return h, anchor, &parents[0]
	}

	t.Run("engine status", func(t *testing.T) {
		statusPath := nestedDeploymentPath + "/operationStatuses/1"
		h, anchor, parent := accept(t, statusPath)
		require.Equal(t, []string{statusPath}, parent.StatusPaths)
		p := controller(t, h)

		w, err := poll(t, h, p, anchor, nestedDeploymentPath+"/operationStatuses/2")
		require.NoError(t, err)
		require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
		require.Zero(t, h.next.calls, "an unadvertised sibling is not sent")

		h.next.status, h.next.body = http.StatusOK, `{"status":"Failed"}`
		w, err = poll(t, h, p, anchor, statusPath)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Equal(t, 1, h.next.calls)
		read, err := h.r.options.Store.GetOperation(t.Context(), anchor.Envelope.RecordID, parent.ID)
		require.NoError(t, err)
		require.Equal(t, model.OperationFailed, read.Operation.Status)
	})
	t.Run("undispatchable shape", func(t *testing.T) {
		statusPath := nestedDeploymentPath + "/deploymentOperationStatuses/1"
		h, anchor, parent := accept(t, statusPath)
		_, err := poll(t, h, controller(t, h), anchor, statusPath)
		require.Error(t, err, "the frontend cannot dispatch this shape")
		require.Zero(t, h.next.calls)
		require.Empty(t, parent.StatusPaths, "a status resource the frontend cannot dispatch is not recorded")
	})
}

// bindProxy binds req as the proxy controller does for a caller whose escaped
// path is req's canonical escaping.
func bindProxy(r *Runtime, req *http.Request) (*http.Request, rest.Response) {
	return r.BindProxyRequest(req, req.URL.EscapedPath())
}
