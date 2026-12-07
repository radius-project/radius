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
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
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

// Delete sends a DELETE of the alias and finishes the operation it starts. It fails the test unless UCP removes the
// record.
func (d *Deployment) Delete() {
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
