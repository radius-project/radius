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

package globalaccelerator

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
)

const (
	// recordPoll is how long a recording waits between reads of an operation, and between attempts of a delete AWS
	// can't take yet.
	recordPoll = 20 * time.Second

	// recordPolls is how many times a recording reads an operation, or sends a delete AWS can't take yet, before it
	// fails.
	recordPolls = 90
)

// recording is a create, read, update, and delete of one resource through a real handler, against AWS's recorded
// responses, as nativetest.Lifecycle does, for the Global Accelerator handlers: a delete that returns native.NotReady
// is sent again, as UCP's worker does, and Check sees every property a read returns, so it can require one is gone.
// Each step runs with only the permissions the schema lists for it. The requests use testRegion, which isn't
// apiRegion, so the cassette shows the handler calls apiRegion whatever the request's region.
type recording struct {
	handler    native.Handler
	session    *awsreplay.Session
	properties map[string]any
	update     map[string]any

	// created and updated check what a read returns after the create and after the update.
	created func(t *testing.T, properties map[string]any)
	updated func(t *testing.T, properties map[string]any)

	// token is the create's client token, or "" for a new one. A cassette whose replay sends the token to AWS, such
	// as one whose Find matches it, sets it from an input, so the replay sends what the recording sent.
	token string

	// afterCreate, when set, runs once the create is done, with the identifier and client token.
	afterCreate func(t *testing.T, identifier string, token string)

	// waiting, when set, runs once, the first time AWS can't take the delete yet (native.NotReady).
	waiting func(t *testing.T, identifier string)
}

func (r recording) run(t *testing.T) {
	ctx := t.Context()
	h, s := r.handler, r.session
	token := r.token
	if token == "" {
		token = uuid.NewString()
	}
	end := s.Scope(h.TypeName(), "create")
	identifier, err := h.Create(ctx, native.CreateRequest{Region: testRegion, Properties: r.properties, ClientToken: token})
	end()
	deleted := false
	if s.Recording() && identifier != "" {
		t.Cleanup(func() {
			if !deleted {
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Minute)
				defer cancel()
				if err := r.delete(cleanupCtx, identifier, func() {}); err != nil {
					t.Errorf("failed to delete %s after the recording failed, so delete it in AWS: %v", identifier, err)
				}
			}
		})
	}
	require.NoError(t, err)
	r.wait(t, identifier, native.OperationCreate)
	if r.afterCreate != nil {
		r.afterCreate(t, identifier, token)
	}
	r.created(t, r.read(t, identifier))

	// The patch is UCP's for a deploy of the update after a deploy of the properties: it sets what the update changes,
	// and removes what the properties set and the update leaves out.
	current := r.read(t, identifier)
	state := r.updateState(t, identifier, r.update)
	end = s.Scope(h.TypeName(), "update")
	err = h.Update(ctx, native.UpdateRequest{Region: testRegion, Identifier: identifier, Current: current, Desired: r.update, Patch: patchOf(t, r.properties, r.update), State: state})
	end()
	require.NoError(t, err)
	r.waitUpdate(t, identifier, state)
	r.updated(t, r.read(t, identifier))

	require.NoError(t, r.delete(ctx, identifier, func() {
		if r.waiting != nil {
			r.waiting(t, identifier)
		}
	}))
	deleted = true
}

// delete sends the delete until AWS takes it, then waits until AWS no longer has the resource. It calls waiting the
// first time AWS can't take the delete yet, outside the delete's scope.
func (r recording) delete(ctx context.Context, identifier string, waiting func()) error {
	end := r.session.Scope(r.handler.TypeName(), "delete")
	defer func() { end() }()
	for range recordPolls {
		err := r.handler.Delete(ctx, testRegion, identifier)
		var notReady *native.NotReady
		if errors.As(err, &notReady) {
			if waiting != nil {
				end()
				waiting()
				waiting = nil
				end = r.session.Scope(r.handler.TypeName(), "delete")
			}
			r.session.Wait(recordPoll)
			continue
		}
		if errors.Is(err, native.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		for range recordPolls {
			if _, err := r.handler.Progress(ctx, testRegion, identifier, native.OperationDelete); errors.Is(err, native.ErrNotFound) {
				return nil
			} else if err != nil {
				return err
			}
			r.session.Wait(recordPoll)
		}
		return errors.New("AWS still has the resource")
	}
	return errors.New("AWS never took the delete")
}

// updateState returns the state UCP saves before the first call of an update to desired, with only the update
// permissions, for a handler that keeps one (native.UpdatePreparer), and "" otherwise.
func (r recording) updateState(t *testing.T, identifier string, desired map[string]any) string {
	t.Helper()
	preparer, ok := r.handler.(native.UpdatePreparer)
	if !ok {
		return ""
	}
	defer r.session.Scope(r.handler.TypeName(), "update")()
	state, err := preparer.UpdateState(t.Context(), testRegion, identifier, desired)
	require.NoError(t, err)
	return state
}

// waitUpdate waits for an update with the state, as UCP does: with UpdateProgress for a handler that keeps update
// state, and Progress otherwise.
func (r recording) waitUpdate(t *testing.T, identifier string, state string) {
	t.Helper()
	preparer, ok := r.handler.(native.UpdatePreparer)
	if !ok {
		r.wait(t, identifier, native.OperationUpdate)
		return
	}
	r.poll(t, identifier, native.OperationUpdate, func() (native.Progress, error) {
		return preparer.UpdateProgress(t.Context(), testRegion, identifier, state)
	})
}

// wait reads the operation's progress until it finishes.
func (r recording) wait(t *testing.T, identifier string, op native.Operation) {
	t.Helper()
	r.poll(t, identifier, op, func() (native.Progress, error) { return r.handler.Progress(t.Context(), testRegion, identifier, op) })
}

// poll calls progress, with only the permissions of op, until the operation finishes.
func (r recording) poll(t *testing.T, identifier string, op native.Operation, progress func() (native.Progress, error)) {
	t.Helper()
	defer r.session.Scope(r.handler.TypeName(), map[native.Operation]string{native.OperationCreate: "create", native.OperationUpdate: "update"}[op])()
	for range recordPolls {
		progress, err := progress()
		require.NoError(t, err)
		if progress.Done {
			require.Nil(t, progress.Failure)
			return
		}
		r.session.Wait(recordPoll)
	}
	t.Fatalf("the %s of %s did not finish", op, identifier)
}

// read reads the resource with only the read permissions.
func (r recording) read(t *testing.T, identifier string) map[string]any {
	t.Helper()
	end := r.session.Scope(r.handler.TypeName(), "read")
	defer end()
	properties, err := r.handler.Read(t.Context(), testRegion, identifier)
	require.NoError(t, err)
	return properties
}

// requireRejected requires err to be AWS rejecting a call, as a client failure whose message has code.
func requireRejected(t *testing.T, err error, code string) {
	t.Helper()
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), code)
}
