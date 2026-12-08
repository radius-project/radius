/*
Copyright 2023 The Radius Authors.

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

package nativetest

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/frontend/controller/awsproxy"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// Deployment deploys templates of one alias through UCP's controllers and worker, as the suite's cases do, with the
// handler the suite's NewHandler returns. A handler's own tests use it to check what a deploy sends to AWS, such as
// the write-only values UCP passes on.
type Deployment struct {
	h *harness
}

// NewDeployment returns a Deployment for s, with an in-memory AWS of its own.
func NewDeployment(t *testing.T, s Suite) *Deployment {
	return &Deployment{h: s.newHarness(t)}
}

// Deploy sends a PUT of properties and finishes the operation it starts. It fails the test unless the deploy succeeds.
func (d *Deployment) Deploy(properties map[string]any) {
	d.h.t.Helper()
	d.h.deploy(properties)
}

// Put sends a PUT of properties and finishes the operation it starts. It returns the PUT's HTTP status, and the AWS
// identifier the alias's record holds, or "" when UCP has no record.
func (d *Deployment) Put(properties map[string]any) (int, string) {
	d.h.t.Helper()
	resp := d.h.put(properties)
	if resp.status < http.StatusBadRequest {
		d.h.finish()
	}
	rec := d.h.record()
	if rec == nil {
		return resp.status, ""
	}
	require.NotNil(d.h.t, rec.Properties)
	return resp.status, rec.Properties.AWSIdentifier
}

// Delete sends a DELETE of the alias and finishes the operation it starts. It returns the DELETE's HTTP status.
func (d *Deployment) Delete() int {
	d.h.t.Helper()
	resp := d.h.do(awsproxy.NewDeleteAWSResource, http.MethodDelete, d.h.path(), owner, nil)
	if resp.status < http.StatusBadRequest {
		d.h.finish()
	}
	return resp.status
}

// Remove deletes the alias, sending the DELETE again while another operation holds the record, and finishes the
// operation it starts. It fails the test unless UCP removes the record.
func (d *Deployment) Remove() {
	d.h.t.Helper()
	d.h.removeEventually()
	require.Nil(d.h.t, d.h.record())
}

// Edit changes the alias's record as change says and saves it, such as to stand for a record an older UCP saved.
func (d *Deployment) Edit(change func(rec *datamodel.AWSResource)) {
	d.h.t.Helper()
	id, err := resources.ParseResource(d.h.path())
	require.NoError(d.h.t, err)
	store := records.NewStore(d.h.db)
	rec, etag, err := store.Get(d.h.t.Context(), id)
	require.NoError(d.h.t, err)
	change(rec)
	_, err = store.Save(d.h.t.Context(), rec, etag)
	require.NoError(d.h.t, err)
}

// StopAt makes UCP stop at the point hook runs the function it is given, during the next request: every later save of
// that request fails, as when UCP stops, and the record keeps what it had.
func (d *Deployment) StopAt(hook func(stop func())) {
	d.h.t.Helper()
	stop(d.h.t, d.h, hook)
}

// DeployStale deploys properties once the operation UCP stopped in has gone stale, as a request after UCP restarts
// does, and fails the test unless the deploy succeeds.
func (d *Deployment) DeployStale(properties map[string]any) {
	d.h.t.Helper()
	records.Now = func() time.Time { return time.Now().Add(records.StaleAfter + time.Minute) }
	defer func() { records.Now = time.Now }()
	d.h.deployEventually(properties)
}

// StopAfterReserve makes UCP stop right after the next request reserves the alias's record for an update, before the
// update saves anything more: every later save of that request fails, and the record keeps what the reservation saved.
func (d *Deployment) StopAfterReserve() {
	d.h.t.Helper()
	id, err := resources.ParseResource(d.h.path())
	require.NoError(d.h.t, err)
	d.h.db = &stopAfterReserve{Client: d.h.db, id: id.String(), armed: &atomic.Bool{}}
	d.h.db.(*stopAfterReserve).armed.Store(true)
}

// stopAfterReserve saves the record id again, with a new modified time, right after the first save that reserves it
// for an update, so the request that saved it holds a stale ETag, as when UCP stopped.
type stopAfterReserve struct {
	database.Client
	id    string
	armed *atomic.Bool
}

func (s *stopAfterReserve) Save(ctx context.Context, obj *database.Object, options ...database.SaveOptions) error {
	if err := s.Client.Save(ctx, obj, options...); err != nil {
		return err
	}
	properties, _ := obj.Data.(map[string]any)["properties"].(map[string]any)
	if !strings.EqualFold(obj.ID, s.id) || properties["pendingOperation"] != records.OperationUpdate || !s.armed.CompareAndSwap(true, false) {
		return nil
	}
	id, err := resources.ParseResource(obj.ID)
	if err != nil {
		return err
	}
	store := records.NewStore(s.Client)
	rec, etag, err := store.Get(ctx, id)
	if err != nil {
		return err
	}
	_, err = store.Save(ctx, rec, etag)
	return err
}

// DeleteStale deletes the alias once the operation UCP stopped in has gone stale, as a request after UCP restarts
// does, and fails the test unless UCP removes the record.
func (d *Deployment) DeleteStale() {
	d.h.t.Helper()
	records.Now = func() time.Time { return time.Now().Add(records.StaleAfter + time.Minute) }
	defer func() { records.Now = time.Now }()
	d.Remove()
}
