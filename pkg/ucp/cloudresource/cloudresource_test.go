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

package cloudresource

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	armrpc_controller "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/rpctest"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

const testID = "/planes/gcp/gcp/projects/p/locations/l/providers/GCP.Test/Widget/w1"

// testHandler is a handler whose operations finish when done is set.
type testHandler struct {
	done    atomic.Bool
	polls   atomic.Int32
	mu      sync.Mutex
	exists  map[string]map[string]any
	creates int

	// tokens are the client tokens of the creates, and failure, when set, is how the operations end.
	tokens  []string
	failure *Failure
}

func (h *testHandler) TypeName() string { return "GCP.Test/Widget" }
func (h *testHandler) Options() Options { return Options{} }
func (h *testHandler) Read(_ context.Context, _ Scope, identifier string) (map[string]any, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if p, ok := h.exists[identifier]; ok {
		return p, nil
	}
	return nil, ErrNotFound
}
func (h *testHandler) Create(_ context.Context, request CreateRequest) (Started, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.creates++
	h.tokens = append(h.tokens, request.ClientToken)
	if h.failure != nil {
		return Started{Token: "op-1"}, nil
	}
	stored := map[string]any{}
	for k, v := range request.Properties {
		if k != "password" {
			stored[k] = v
		}
	}
	h.exists[request.Identifier] = stored
	return Started{Token: "op-1"}, nil
}
func (h *testHandler) Update(context.Context, UpdateRequest) (Started, error) { return Started{}, nil }
func (h *testHandler) Delete(context.Context, Scope, string) (Started, error) { return Started{}, nil }
func (h *testHandler) List(context.Context, Scope) ([]Resource, error)        { return nil, nil }
func (h *testHandler) Progress(_ context.Context, request ProgressRequest) (Progress, error) {
	h.polls.Add(1)
	if request.Token != "op-1" {
		return Progress{}, &Failure{Message: "unknown operation"}
	}
	return Progress{Done: h.done.Load(), Failure: h.failure}, nil
}

var testSchema = &Schema{
	TypeName:             "GCP.Test/Widget",
	Properties:           map[string]any{"name": map[string]any{"type": "string"}},
	PrimaryIdentifier:    []string{"/properties/name"},
	CreateOnlyProperties: []string{"/properties/name"},
	ReadOnlyProperties:   []string{"/properties/config/state"},
	WriteOnlyProperties:  []string{"/properties/password"},
}

func testPlane(t *testing.T, h *testHandler) *Plane {
	registry, err := NewRegistry(&Type{Schema: testSchema, Handler: h})
	require.NoError(t, err)
	key, err := NewFingerprintKey(bytes.Repeat([]byte{7}, MinFingerprintKeyLength))
	require.NoError(t, err)
	return &Plane{Type: "gcp", DisplayName: "GCP", ScopeSegments: []string{"projects", "locations"}, Registry: registry,
		FingerprintKey: func() (*FingerprintKey, error) { return key, nil }}
}

// queued records the operations the engine queues.
type queued struct {
	statusmanager.StatusManager
	mu  sync.Mutex
	ops []*v1.ARMRequestContext
}

func (q *queued) QueueAsyncOperation(_ context.Context, sCtx *v1.ARMRequestContext, _ statusmanager.QueueOperationOptions) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.ops = append(q.ops, sCtx)
	return nil
}

func put(t *testing.T, e *Engine, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPut, testID, bytes.NewBufferString(body))
	req.Header.Set(sdkclients.AWSResourceOwnerHeader, "owner")
	req = req.WithContext(rpctest.NewARMRequestContext(req))
	resp, err := e.Put(req.Context(), req)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	require.NoError(t, resp.Apply(t.Context(), w, req))
	return w
}

// A worker that UCP stops while it polls leaves the record as it is, and a new worker that gets the same operation
// again polls the same cloud operation and finishes it.
func TestWorker_SurvivesRestart(t *testing.T) {
	previous := PollInterval
	PollInterval = time.Millisecond
	t.Cleanup(func() { PollInterval = previous })

	h := &testHandler{exists: map[string]map[string]any{}}
	plane := testPlane(t, h)
	db := inmemory.NewClient()
	sm := &queued{}
	e := NewEngine(plane, db, sm, "")

	w := put(t, e, `{"properties": {"name": "w1", "password": "secret"}}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	require.Len(t, sm.ops, 1)
	request := &ctrl.Request{ResourceID: testID, OperationID: sm.ops[0].OperationID}

	// The first worker polls until UCP stops it.
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error)
	go func() {
		_, err := NewWorker(ctrl.Options{DatabaseClient: db}, func(context.Context, string) *Plane { return plane }, v1.OperationPut).Run(ctx, request)
		result <- err
	}()
	require.Eventually(t, func() bool { return h.polls.Load() > 3 }, 5*time.Second, time.Millisecond)
	cancel()
	require.ErrorIs(t, <-result, context.Canceled)

	id, _ := resources.ParseResource(testID)
	rec, _, err := NewStore(db).Get(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, v1.ProvisioningStateProvisioning, rec.ProvisioningState())
	require.Equal(t, "op-1", rec.Properties.OperationToken)
	require.NotContains(t, rec.Properties.PendingLastApplied, "password", "write-only values are never stored")
	require.NotEmpty(t, rec.Properties.PendingFingerprints.Digests["password"])

	// After the restart, the operation is delivered again, and the cloud operation finished meanwhile.
	h.done.Store(true)
	res, err := NewWorker(ctrl.Options{DatabaseClient: db}, func(context.Context, string) *Plane { return plane }, v1.OperationPut).Run(t.Context(), request)
	require.NoError(t, err)
	require.Nil(t, res.Error)
	rec, _, err = NewStore(db).Get(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, v1.ProvisioningStateSucceeded, rec.ProvisioningState())
	require.Equal(t, map[string]any{"name": "w1"}, rec.Properties.LastApplied)
	require.Empty(t, rec.Properties.ClientToken)
	require.Equal(t, request.OperationID.String(), rec.Properties.LastOperationID)

	// A redelivery of the finished operation reports its result without polling.
	polls := h.polls.Load()
	res, err = NewWorker(ctrl.Options{DatabaseClient: db}, func(context.Context, string) *Plane { return plane }, v1.OperationPut).Run(t.Context(), request)
	require.NoError(t, err)
	require.Nil(t, res.Error)
	require.Equal(t, polls, h.polls.Load())

	// The same template again changes nothing: the write-only value's fingerprint matches.
	w = put(t, e, `{"properties": {"name": "w1", "password": "secret"}}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	// A template that sets a read-only value doesn't change it.
	w = put(t, e, `{"properties": {"name": "w1", "password": "secret", "config": {"state": "ACTIVE"}}}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, 1, h.creates)
}

// A record whose operation the cloud accepted, but that nothing polls, such as when UCP stopped before the queue
// kept the operation, is queued again by the next request once it goes stale.
func TestEngine_ResumesStaleOperation(t *testing.T) {
	h := &testHandler{exists: map[string]map[string]any{}}
	plane := testPlane(t, h)
	db := inmemory.NewClient()
	sm := &queued{}
	e := NewEngine(plane, db, sm, "")

	w := put(t, e, `{"properties": {"name": "w1"}}`)
	require.Equal(t, http.StatusCreated, w.Code)
	operationID := sm.ops[0].OperationID

	// Another request while the operation runs gets 409.
	w = put(t, e, `{"properties": {"name": "w1"}}`)
	require.Equal(t, http.StatusConflict, w.Code)

	// Once the record goes stale, the next request queues the same operation again.
	previous := Now
	Now = func() time.Time { return time.Now().Add(StaleAfter + time.Minute) }
	t.Cleanup(func() { Now = previous })
	w = put(t, e, `{"properties": {"name": "w1"}}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	require.Len(t, sm.ops, 2)
	require.Equal(t, operationID, sm.ops[1].OperationID)
	require.Equal(t, 1, h.creates)
}

// The next deploy after a failed create sends a new client token. With the same one, a cloud that keeps idempotency keys
// answers with the first failure again, and never tries.
func TestWorker_NewClientTokenAfterAFailedCreate(t *testing.T) {
	h := &testHandler{exists: map[string]map[string]any{}, failure: &Failure{Message: "the zone has no capacity"}}
	h.done.Store(true)
	plane := testPlane(t, h)
	db := inmemory.NewClient()
	sm := &queued{}
	e := NewEngine(plane, db, sm, "")

	for i := range 2 {
		w := put(t, e, `{"properties": {"name": "w1"}}`)
		require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
		res, err := NewWorker(ctrl.Options{DatabaseClient: db}, func(context.Context, string) *Plane { return plane }, v1.OperationPut).Run(t.Context(), &ctrl.Request{ResourceID: testID, OperationID: sm.ops[i].OperationID})
		require.NoError(t, err)
		require.Contains(t, res.Error.Message, "no capacity")
	}
	require.Len(t, h.tokens, 2)
	require.NotEqual(t, h.tokens[0], h.tokens[1])
}

// A create that finishes without saying which resource it made fails, because the next deploy would make another.
func TestWorker_FailsACreateWithNoIdentifier(t *testing.T) {
	h := &testHandler{exists: map[string]map[string]any{}}
	h.done.Store(true)
	schema := *testSchema
	schema.ServerAssignedName = true
	registry, err := NewRegistry(&Type{Schema: &schema, Handler: h})
	require.NoError(t, err)
	plane := testPlane(t, h)
	plane.Registry = registry
	db := inmemory.NewClient()
	sm := &queued{}

	w := put(t, NewEngine(plane, db, sm, ""), `{"properties": {}}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	res, err := NewWorker(ctrl.Options{DatabaseClient: db}, func(context.Context, string) *Plane { return plane }, v1.OperationPut).Run(t.Context(), &ctrl.Request{ResourceID: testID, OperationID: sm.ops[0].OperationID})
	require.NoError(t, err)
	require.NotNil(t, res.Error)
	require.Contains(t, res.Error.Message, "doesn't say which one")
}

func TestEngine_OwnerAndAlias(t *testing.T) {
	h := &testHandler{exists: map[string]map[string]any{}}
	e := NewEngine(testPlane(t, h), inmemory.NewClient(), &queued{}, "")

	req := httptest.NewRequest(http.MethodPut, testID, bytes.NewBufferString(`{"properties": {"name": "w1"}}`))
	req = req.WithContext(rpctest.NewARMRequestContext(req))
	resp, err := e.Put(req.Context(), req)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	require.NoError(t, resp.Apply(t.Context(), w, req))
	require.Equal(t, http.StatusBadRequest, w.Code, "the owner header is required")

	w = put(t, e, `{"properties": {}}`)
	require.Equal(t, http.StatusBadRequest, w.Code, "the identifier is required")

	req = httptest.NewRequest(http.MethodPut, "/planes/gcp/gcp/projects/p/locations/l/providers/GCP.Test/Widget/a%2Fb", bytes.NewBufferString(`{"properties": {"name": "w1"}}`))
	req.Header.Set(sdkclients.AWSResourceOwnerHeader, "owner")
	req = req.WithContext(rpctest.NewARMRequestContext(req))
	resp, err = e.Put(req.Context(), req)
	require.NoError(t, err)
	w = httptest.NewRecorder()
	require.NoError(t, resp.Apply(t.Context(), w, req))
	require.Equal(t, http.StatusBadRequest, w.Code, "an alias can't hold /")
}

func TestScopeOf(t *testing.T) {
	id, err := resources.ParseResource(testID)
	require.NoError(t, err)
	scope, err := ScopeOf(id, "gcp", []string{"projects", "locations"})
	require.NoError(t, err)
	require.Equal(t, "p", scope.Value("projects"))
	require.Equal(t, "/planes/gcp/gcp/projects/p/locations/l", scope.String())
	require.Equal(t, "/planes/gcp/gcp/projects/p", scope.Through("projects"))

	_, err = ScopeOf(id, "aws", []string{"accounts", "regions"})
	require.Error(t, err)
	_, err = ScopeOf(id, "gcp", []string{"projects"})
	require.Error(t, err)
}

func TestFingerprints(t *testing.T) {
	key, err := NewFingerprintKey(bytes.Repeat([]byte{1}, MinFingerprintKeyLength))
	require.NoError(t, err)
	a, err := fingerprintsOf(key, testID, testSchema, map[string]any{"password": "x"})
	require.NoError(t, err)
	b, err := fingerprintsOf(key, testID, testSchema, map[string]any{"password": "x"})
	require.NoError(t, err)
	c, err := fingerprintsOf(key, testID, testSchema, map[string]any{"password": "y"})
	require.NoError(t, err)
	require.Equal(t, []string{"password"}, unchangedWriteOnly(a, b))
	require.Empty(t, unchangedWriteOnly(a, c))

	none, err := fingerprintsOf(nil, testID, testSchema, map[string]any{"name": "w1"})
	require.NoError(t, err)
	require.Nil(t, none)
	_, err = fingerprintsOf(nil, testID, testSchema, map[string]any{"password": "x"})
	require.Error(t, err, "a write-only value needs the key")

	_, err = NewFingerprintKey([]byte("short"))
	require.Error(t, err)
}

// A property the template leaves out takes its default from the scope before UCP reads the identifier, so a resource
// placed in another location, from any project, is known by the same identifier.
func TestSchema_DefaultsAndPlaneWideIdentity(t *testing.T) {
	schema := &Schema{TypeName: "GCP.Test/Widget", PrimaryIdentifier: []string{"/properties/location", "/properties/name"}, Defaults: map[string]string{"/properties/location": "{location}"}}
	require.NoError(t, schema.Validate())
	id, err := resources.ParseResource(testID)
	require.NoError(t, err)
	scope, err := ScopeOf(id, "gcp", []string{"projects", "locations"})
	require.NoError(t, err)

	identifier, err := schema.Identifier(schema.WithDefaults(map[string]any{"name": "w1"}, scope))
	require.NoError(t, err)
	require.Equal(t, "l|w1", identifier)
	identifier, err = schema.Identifier(schema.WithDefaults(map[string]any{"name": "w1", "location": "global"}, scope))
	require.NoError(t, err)
	require.Equal(t, "global|w1", identifier)

	store := NewStore(inmemory.NewClient())
	other := "/planes/gcp/gcp/projects/other/locations/elsewhere/providers/GCP.Test/Widget/w2"
	otherID, err := resources.ParseResource(other)
	require.NoError(t, err)
	rec := NewRecord(otherID, "owner")
	rec.Properties.Identifier = "global|w1"
	_, err = store.Save(t.Context(), rec, "")
	require.NoError(t, err)

	holder, err := store.FindByIdentifier(t.Context(), id, scope, "global|w1", IdentityScopePlane)
	require.NoError(t, err)
	require.Equal(t, other, holder)
	holder, err = store.FindByIdentifier(t.Context(), id, scope, "global|w1", IdentityScopeProject)
	require.NoError(t, err)
	require.Empty(t, holder)

	schema.Defaults = map[string]string{"/properties/a/b": "x"}
	require.ErrorContains(t, schema.Validate(), "not a top-level property")
}

// A value the cloud takes only at create, and never returns, isn't a change after a failed update, when UCP no longer
// knows its fingerprint. A template that really changes it is refused.
func TestCompare_ValuesSetAtCreate(t *testing.T) {
	schema := &Schema{
		TypeName: "GCP.Test/VM", PrimaryIdentifier: []string{"/properties/name"},
		Properties:           map[string]any{"name": map[string]any{"type": "string"}, "disks": map[string]any{"type": "array", "items": map[string]any{"type": "object"}}},
		WriteOnlyProperties:  []string{"/properties/disks/*/initializeParams"},
		CreateOnlyProperties: []string{"/properties/disks/*/initializeParams"},
	}
	key, err := NewFingerprintKey(bytes.Repeat([]byte{1}, MinFingerprintKeyLength))
	require.NoError(t, err)
	template := func(image string) map[string]any {
		return map[string]any{"name": "vm", "disks": []any{map[string]any{"boot": true, "initializeParams": map[string]any{"sourceImage": image}}}}
	}
	prints := func(image string) *Fingerprints {
		f, err := fingerprintsOf(key, testID, schema, template(image))
		require.NoError(t, err)
		return f
	}
	current := map[string]any{"name": "vm", "disks": []any{map[string]any{"boot": true, "source": "disk-1"}}}
	rec := &Record{}
	rec.Properties.LastApplied = map[string]any{"name": "vm", "disks": []any{map[string]any{"boot": true}}}

	for name, last := range map[string]*Fingerprints{"known": prints("debian-12"), "lost": {KeyID: key.ID(), Digests: map[string]string{}, Partial: true}} {
		rec.Properties.Fingerprints = last
		cmp, err := compare(rec, Scope{}, schema, current, template("debian-12"), prints("debian-12"))
		require.NoError(t, err, name)
		require.Empty(t, cmp.patch, name)
		require.Empty(t, cmp.createOnly, name)
	}

	rec.Properties.Fingerprints = prints("debian-12")
	cmp, err := compare(rec, Scope{}, schema, current, template("debian-13"), prints("debian-13"))
	require.NoError(t, err)
	require.Equal(t, []string{"disks/*/initializeParams"}, cmp.createOnly)
}

func TestSameReference(t *testing.T) {
	const url = "https://www.googleapis.com/compute/v1/projects/p/global/networks/n"
	for _, tt := range []struct {
		a, b string
		same bool
	}{
		{"projects/p/global/networks/n", url, true},
		{"global/networks/n", url, true},
		{"projects/p/secrets/s", "projects/123/secrets/s", true},
		{"projects/p/global/networks/n", "https://www.googleapis.com/compute/v1/projects/123/global/networks/n", true},
		{"projects/q/global/networks/n", url, false},
		{"projects/p/global/networks/other", url, false},
		{"projects/p/zones/1", "projects/p/zones/2", false},
		{"", url, false},
	} {
		require.Equal(t, tt.same, sameReference(tt.a, tt.b), tt.a)
		require.Equal(t, tt.same, sameReference(tt.b, tt.a), tt.a)
	}
}

// GCP returns a project's number for its ID in some full names, wherever they are.
func TestCompare_ProjectNumberInAFullName(t *testing.T) {
	schema := &Schema{TypeName: "GCP.Test/Certificate", PrimaryIdentifier: []string{"/properties/name"}, Properties: map[string]any{"name": map[string]any{"type": "string"}, "managed": map[string]any{"type": "object"}, "image": map[string]any{"type": "string"}}}
	scope := Scope{PlaneType: "gcp", PlaneName: "gcp", Segments: []resources.ScopeSegment{{Type: "projects", Name: "p"}}}
	managed := func(project string) map[string]any {
		return map[string]any{"authorizations": []any{"projects/" + project + "/locations/global/dnsAuthorizations/a"}}
	}
	rec := &Record{}
	cmp, err := compare(rec, scope, schema, map[string]any{"name": "c", "managed": managed("123"), "image": "gcr.io/team/app/web"}, map[string]any{"name": "c", "managed": managed("p"), "image": "gcr.io/team/app/web"}, nil)
	require.NoError(t, err)
	require.Empty(t, cmp.patch)

	// The project itself, by its number.
	cmp, err = compare(rec, scope, schema, map[string]any{"name": "c", "managed": map[string]any{"host": "projects/123", "allowed": []any{"123"}}}, map[string]any{"name": "c", "managed": map[string]any{"host": "projects/p", "allowed": []any{"p"}}}, nil)
	require.NoError(t, err)
	require.Empty(t, cmp.patch)

	// A longer value that isn't a full name is a real change.
	cmp, err = compare(rec, scope, schema, map[string]any{"name": "c", "image": "gcr.io/team/app/web"}, map[string]any{"name": "c", "image": "team/app/web"}, nil)
	require.NoError(t, err)
	require.Len(t, cmp.patch, 1)
}

// rejectedStep is a handler whose create takes a second step, which the cloud rejects.
type rejectedStep struct{ *testHandler }

func (h *rejectedStep) Progress(_ context.Context, request ProgressRequest) (Progress, error) {
	if request.Token == "op-1" {
		return Progress{Next: "set-tags"}, nil
	}
	return Progress{Done: true, Failure: &Failure{Message: "403: no permission to set tags", ClientError: true, Outcome: OutcomeRejected}}, nil
}

// A create's first call made the resource once a next step was saved, so a later step the cloud rejects leaves the
// record, and the next deploy finds the resource instead of creating another.
func TestWorker_RejectedStepAfterCreateKeepsTheRecord(t *testing.T) {
	previous := PollInterval
	PollInterval = time.Millisecond
	t.Cleanup(func() { PollInterval = previous })

	h := &rejectedStep{testHandler: &testHandler{exists: map[string]map[string]any{}}}
	plane := testPlane(t, h.testHandler)
	registry, err := NewRegistry(&Type{Schema: testSchema, Handler: h})
	require.NoError(t, err)
	plane.Registry = registry
	db := inmemory.NewClient()
	sm := &queued{}
	e := NewEngine(plane, db, sm, "")

	w := put(t, e, `{"properties": {"name": "w1"}}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	request := &ctrl.Request{ResourceID: testID, OperationID: sm.ops[0].OperationID}
	res, err := NewWorker(ctrl.Options{DatabaseClient: db}, func(context.Context, string) *Plane { return plane }, v1.OperationPut).Run(t.Context(), request)
	require.NoError(t, err)
	require.NotNil(t, res.Error)

	id, _ := resources.ParseResource(testID)
	rec, _, err := NewStore(db).Get(t.Context(), id)
	require.NoError(t, err, "the record must stay, because the cloud made the resource")
	require.Equal(t, v1.ProvisioningStateFailed, rec.ProvisioningState())
	require.False(t, rec.Properties.SteppedOn)
}

// limited is a handler whose first polls the cloud refuses.
type limited struct {
	*testHandler
	refusals int
}

func (h *limited) Progress(context.Context, ProgressRequest) (Progress, error) {
	if h.refusals > 0 {
		h.refusals--
		return Progress{}, errors.New("429: too many requests a minute")
	}
	return Progress{Done: true}, nil
}

// Each refused poll makes the next wait longer, so a limit on calls a minute has time to pass.
func TestWait_LongerAfterEachError(t *testing.T) {
	previous := PollInterval
	PollInterval = 2 * time.Millisecond
	t.Cleanup(func() { PollInterval = previous })

	start := time.Now()
	progress, err := wait(t.Context(), &limited{testHandler: &testHandler{}, refusals: 4}, ProgressRequest{Operation: OperationUpdate}, nil)
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.GreaterOrEqual(t, time.Since(start), (4+8+16+32)*time.Millisecond)
}

// expiring is a handler whose credential is refused until a new one is registered.
type expiring struct {
	*testHandler
	renewed atomic.Bool
}

func (h *expiring) Progress(ctx context.Context, request ProgressRequest) (Progress, error) {
	if !h.renewed.Load() {
		return Progress{}, &CredentialError{Err: errors.New("401 Unauthorized: the token expired")}
	}
	return h.testHandler.Progress(ctx, request)
}

// A credential the cloud refuses while Radius polls fails the deploy with a message that says what to do. The record
// keeps the cloud's operation, and the next deploy, after a new credential, resumes it rather than creating again.
func TestWorker_CredentialErrorFailsAndResumes(t *testing.T) {
	previous := PollInterval
	PollInterval = time.Millisecond
	t.Cleanup(func() { PollInterval = previous })

	h := &expiring{testHandler: &testHandler{exists: map[string]map[string]any{}}}
	h.done.Store(true)
	plane := testPlane(t, h.testHandler)
	registry, err := NewRegistry(&Type{Schema: testSchema, Handler: h})
	require.NoError(t, err)
	plane.Registry = registry
	db := inmemory.NewClient()
	sm := &queued{}
	e := NewEngine(plane, db, sm, "")
	run := func(op *v1.ARMRequestContext) ctrl.Result {
		res, err := NewWorker(ctrl.Options{DatabaseClient: db}, func(context.Context, string) *Plane { return plane }, v1.OperationPut).
			Run(t.Context(), &ctrl.Request{ResourceID: testID, OperationID: op.OperationID})
		require.NoError(t, err)
		return res
	}

	w := put(t, e, `{"properties": {"name": "w1"}}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	res := run(sm.ops[0])
	require.NotNil(t, res.Error)
	require.Contains(t, res.Error.Message, "rad credential register cloud gcp")

	id, _ := resources.ParseResource(testID)
	rec, _, err := NewStore(db).Get(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, v1.ProvisioningStateFailed, rec.ProvisioningState())
	require.Equal(t, "op-1", rec.Properties.OperationToken)

	h.renewed.Store(true)
	w = put(t, e, `{"properties": {"name": "w1"}}`)
	require.Less(t, w.Code, 300, w.Body.String())
	require.Len(t, sm.ops, 2)
	require.Equal(t, sm.ops[0].OperationID, sm.ops[1].OperationID)
	res = run(sm.ops[1])
	require.Nil(t, res.Error)
	rec, _, err = NewStore(db).Get(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, v1.ProvisioningStateSucceeded, rec.ProvisioningState())
	require.Nil(t, rec.Properties.LastError)
	require.Equal(t, 1, h.creates)
}

// A template that drops an object the last deploy set clears the whole object, and keeps the keys others added to a map.
func TestCompare_ADroppedObjectIsRemovedAsAWhole(t *testing.T) {
	text := map[string]any{"type": "string"}
	schema := &Schema{
		TypeName: "GCP.Test/HealthCheck", PrimaryIdentifier: []string{"/properties/name"},
		Properties: map[string]any{
			"name": text, "labels": map[string]any{"type": "object", "additionalProperties": text}, "http": map[string]any{"$ref": "#/definitions/Http"},
			"valueType": map[string]any{"type": "string", "enum": []any{"STRING", "BOOL"}},
			"trigger":   map[string]any{"type": "object", "properties": map[string]any{"onDemand": map[string]any{"type": "object"}, "daily": map[string]any{"type": "object"}}},
			"source":    map[string]any{"type": "object", "properties": map[string]any{"system": text, "origin": text}},
			"expiry":    map[string]any{"type": "object", "properties": map[string]any{"ttl": text}},
		},
		Definitions:          map[string]any{"Http": map[string]any{"type": "object", "properties": map[string]any{"port": map[string]any{"type": "integer"}, "header": text, "state": text}}},
		ReadOnlyProperties:   []string{"/properties/http/state"},
		CreateOnlyProperties: []string{"/properties/source/origin"},
	}
	scope := Scope{PlaneType: "gcp", PlaneName: "gcp", Segments: []resources.ScopeSegment{{Type: "projects", Name: "p"}}}
	rec := &Record{}
	rec.Properties.LastApplied = map[string]any{"name": "c", "http": map[string]any{"port": 80}, "labels": map[string]any{"a": "b"}, "valueType": "STRING", "trigger": map[string]any{"onDemand": map[string]any{}}, "source": map[string]any{"system": "s"}, "expiry": map[string]any{"ttl": "1d"}}
	current := map[string]any{"name": "c", "http": map[string]any{"port": 80, "header": "NONE", "state": "UP"}, "labels": map[string]any{"a": "b", "added": "x"}, "trigger": map[string]any{"onDemand": map[string]any{}}, "source": map[string]any{"system": "s"}, "expiry": map[string]any{"ttl": "1d"}}

	cmp, err := compare(rec, scope, schema, current, map[string]any{"name": "c", "valueType": "STRING", "trigger": map[string]any{"daily": map[string]any{}}, "expiry": map[string]any{}}, nil)
	require.NoError(t, err)
	// No source had the create-only origin.
	require.Empty(t, cmp.createOnly)
	paths := []string{}
	for _, op := range cmp.patch {
		paths = append(paths, op.Type+" "+op.Path)
	}
	// The enum's first value, which the cloud leaves out, isn't a change, and an emptied object stays.
	require.ElementsMatch(t, []string{"remove /http", "remove /labels/a", "remove /source", "remove /trigger/onDemand", "add /trigger/daily", "remove /expiry/ttl"}, paths)
}

// A client polls an operation's status as often as Retry-After says, so a status in progress carries it. Without it,
// an SDK poller waits its own default of 30 seconds, as rad resource delete did.
func TestOperationStatus_RetryAfterWhileInProgress(t *testing.T) {
	for _, tt := range []struct {
		state v1.ProvisioningState
		want  string
	}{
		{v1.ProvisioningStateDeleting, strconv.Itoa(int(RetryAfter.Seconds()))},
		{v1.ProvisioningStateSucceeded, ""},
	} {
		t.Run(string(tt.state), func(t *testing.T) {
			mctrl := gomock.NewController(t)
			sm := statusmanager.NewMockStatusManager(mctrl)
			sm.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(&statusmanager.Status{AsyncOperationStatus: v1.AsyncOperationStatus{Status: tt.state}}, nil)
			c, err := NewOperationStatusController(armrpc_controller.Options{StatusManager: sm})
			require.NoError(t, err)

			req := httptest.NewRequest(http.MethodGet, "/planes/gcp/gcp/projects/p/locations/l/providers/GCP.Test/locations/global/operationStatuses/"+uuid.NewString(), nil)
			req = req.WithContext(rpctest.NewARMRequestContext(req))
			resp, err := c.Run(req.Context(), nil, req)
			require.NoError(t, err)
			w := httptest.NewRecorder()
			require.NoError(t, resp.Apply(t.Context(), w, req))
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, tt.want, w.Header().Get("Retry-After"))
		})
	}
}
