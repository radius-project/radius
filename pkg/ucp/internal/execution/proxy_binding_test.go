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
			"containers": {APIVersions: map[string]datamodel.LocationAPIVersionConfiguration{testAPIVersion: {}}},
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

// The proxy controller passes the caller's escaped path to the binder, so a
// named callback that escapes a character its canonical form does not is
// refused before an operation is created or the request is forwarded, while
// the canonical spelling binds. Unnamed engine mutations are refused, while
// unnamed user traffic is proxied unchanged.
func TestProxyControllerBindsCallbackEscapedPath(t *testing.T) {
	_, r := enforcedRuntime(t)
	record := issueRecord(t, r, requestHeaderContext(t, t.Context(), "alice"))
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
			req.Header.Set(RecordHeader, record.ID)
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

	w = run(requestHeaderContext(t, t.Context(), "alice"), escaped, false)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Len(t, downstream.forwards, 1, "unnamed traffic keeps the proxy's normalization")
	require.Nil(t, downstream.forwards[0].Context().Value(routedOperationKey{}))
}

// bindProxy binds req as the proxy controller does for a caller whose escaped
// path is req's canonical escaping.
func bindProxy(r *Runtime, req *http.Request) (*http.Request, rest.Response) {
	return r.BindProxyRequest(req, req.URL.EscapedPath())
}
