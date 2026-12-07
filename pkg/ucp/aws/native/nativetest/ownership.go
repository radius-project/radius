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
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativefake"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// Ownership checks, through UCP's controllers and worker, which members of a parent the alias owns after an update
// fails at each of its AWS calls, or UCP stops in it, for a handler whose resource is some members of a parent
// (native.MemberClaimer). Members are named as strings, such as a user's name, so the checks compare sets of names.
//
// The alias deploys Last, then the update to Next, which also lists Outside, a member the parent has from before the
// update, added outside Radius. After the update fails, a rollback to Last, or a delete, must remove every member the
// update may have added, and leave Outside, and every member whose removal AWS confirmed that someone adds again
// outside Radius.
type Ownership struct {
	// Suite gives the type and the handler. Its FailCall isn't used.
	Suite Suite

	Last    map[string]any
	Next    map[string]any
	Outside string

	// Calls are the members each AWS call of the update from Last to Next removes and adds, in order.
	Calls []MemberChange

	// Members returns the members the properties a Read of the parent returns list.
	Members func(properties map[string]any) []string

	// Add adds member to the parent in store, as someone outside Radius does.
	Add func(store *awsfake.CloudControl, member string)

	// Fail makes the call-th AWS call of the next update of handler, the handler Suite.NewHandler returned, fail with
	// err, counting from 0. When after is true, the call takes effect first, as when its response is lost.
	Fail func(handler native.Handler, call int, err error, after bool)

	// KeepOnDelete is true when the type's metadata makes a delete leave the resource in AWS, so only a rollback
	// removes members.
	KeepOnDelete bool
}

// MemberChange is the members one AWS call removes and adds.
type MemberChange struct {
	Removes []string
	Adds    []string
}

// FailAt returns an Ownership.Fail for a real handler whose fake AWS client has the Failer failer returns.
func FailAt(failer func(handler native.Handler) *Failer) func(handler native.Handler, call int, err error, after bool) {
	return func(handler native.Handler, call int, err error, after bool) {
		failer(handler).FailOn(call, err, after)
	}
}

// failures are the ways an AWS call of the update fails.
var failures = []struct {
	name     string
	err      error
	after    bool
	rejected bool
}{
	{"AWS rejects it", nativefake.ClientError("ValidationException", "the value is invalid"), false, true},
	{"its response is lost before it reached AWS", errLost, false, false},
	{"its response is lost after it took effect", errLost, true, false},
}

// RunOwnership runs every case of o.
func RunOwnership(t *testing.T, o Ownership) {
	for call := range o.Calls {
		for _, f := range failures {
			name := fmt.Sprintf("call %d of %d fails, %s", call+1, len(o.Calls), f.name)
			t.Run(name+", then a rollback", func(t *testing.T) {
				h, owned, last := o.failedUpdate(t, call, f.err, f.after, f.rejected)
				o.rollback(h, owned, last)
			})
			if !o.KeepOnDelete {
				t.Run(name+", then a delete", func(t *testing.T) {
					h, owned, _ := o.failedUpdate(t, call, f.err, f.after, f.rejected)
					o.remove(h, owned)
				})
			}
		}
	}
	t.Run("UCP stops after the update's calls, then a rollback", func(t *testing.T) {
		h, owned, last := o.stoppedUpdate(t)
		o.rollback(h, owned, last)
	})
}

// deployLast adds Outside to the parent and deploys Last. It returns the harness, and the members the alias owns.
func (o Ownership) deployLast(t *testing.T) (*harness, []string) {
	h := o.Suite.newHarness(t)
	o.Add(h.cc, o.Outside)
	h.deploy(o.Last)
	members := o.members(h, h.identifier())
	require.Contains(t, members, o.Outside)
	owned := withoutMembers(members, []string{o.Outside})
	require.NotEmpty(t, owned, "Last adds members")
	return h, owned
}

// failedUpdate deploys Last and fails the update to Next at its call-th AWS call with err. It returns the harness,
// the members the alias may own after the failure, and those it owned after Last.
func (o Ownership) failedUpdate(t *testing.T, call int, err error, after bool, rejected bool) (*harness, []string, []string) {
	h, last := o.deployLast(t)
	before := h.record().Properties
	o.Fail(h.handler.Handler, call, err, after)
	resp := h.put(o.Next)
	require.GreaterOrEqual(t, resp.status, http.StatusBadRequest, resp.raw)

	owned, confirmed := slices.Clone(last), []string{}
	for _, c := range o.Calls[:call] {
		owned, confirmed = unionMembers(withoutMembers(owned, c.Removes), c.Adds), append(confirmed, c.Removes...)
	}
	if !rejected {
		owned = unionMembers(owned, o.Calls[call].Adds)
	}
	if call == 0 && rejected {
		require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
		after := h.record().Properties
		require.Equal(t, before.LastApplied, after.LastApplied, "AWS rejected the update, so the record is as it was")
		require.Equal(t, before.OwnedMembers, after.OwnedMembers)
		require.Nil(t, after.PendingLastApplied)
		require.Equal(t, before.UnresolvedPaths, after.UnresolvedPaths)
	}

	// Someone adds again, outside Radius, each member whose removal AWS confirmed. It is no longer the alias's.
	for _, member := range confirmed {
		o.Add(h.cc, member)
	}
	return h, owned, last
}

// stoppedUpdate deploys Last and updates to Next, but UCP stops after the update's calls, before it saves their
// result, and a later request finds the update stale. It returns the harness, the members the alias may own, those
// the update saved before its first call, and those it owned after Last.
func (o Ownership) stoppedUpdate(t *testing.T) (*harness, []string, []string) {
	h, last := o.deployLast(t)
	id, err := resources.ParseResource(h.path())
	require.NoError(t, err)
	store := records.NewStore(h.db)
	h.handler.mu.Lock()
	h.handler.afterUpdate = func() {
		// Another save of the record makes UCP's save of the update's result fail, as when UCP stops before it.
		rec, etag, err := store.Get(t.Context(), id)
		require.NoError(t, err)
		_, err = store.Save(t.Context(), rec, etag)
		require.NoError(t, err)
	}
	h.handler.mu.Unlock()
	resp := h.put(o.Next)
	require.GreaterOrEqual(t, resp.status, http.StatusInternalServerError, resp.raw)
	require.Equal(t, records.OperationUpdate, h.record().Properties.PendingOperation, "the update is still reserved")

	owned := slices.Clone(last)
	for _, c := range o.Calls {
		owned = unionMembers(owned, c.Adds)
	}
	t.Cleanup(func() { records.Now = time.Now })
	records.Now = func() time.Time { return time.Now().Add(records.StaleAfter + time.Minute) }
	return h, owned, last
}

// rollback deploys Last again, and requires the parent to have the members it had, without those the alias may own
// that Last doesn't list, and with those Last lists.
func (o Ownership) rollback(h *harness, owned []string, last []string) {
	t := h.t
	before := o.members(h, h.identifier())
	h.deployEventually(o.Last)
	records.Now = time.Now
	want := unionMembers(withoutMembers(before, withoutMembers(owned, last)), last)
	require.ElementsMatch(t, want, o.members(h, h.identifier()), "the rollback removes the members the update may have added, and only those")
	require.Contains(t, o.members(h, h.identifier()), o.Outside)
}

// remove deletes the alias, and requires the parent to have the members it had, without those the alias may own.
func (o Ownership) remove(h *harness, owned []string) {
	t := h.t
	identifier := h.identifier()
	before := o.members(h, identifier)
	h.removeEventually()
	require.Nil(t, h.record())
	require.ElementsMatch(t, withoutMembers(before, owned), o.members(h, identifier), "the delete removes the members the alias may own, and only those")
}

// members returns the members the parent the identifier names has, through the handler's Read.
func (o Ownership) members(h *harness, identifier string) []string {
	props, err := h.handler.Handler.Read(h.t.Context(), region, identifier)
	if errors.Is(err, native.ErrNotFound) {
		return []string{}
	}
	require.NoError(h.t, err)
	return o.Members(props)
}

// unionMembers returns the members of a, and those of b it doesn't have.
func unionMembers(a []string, b []string) []string {
	out := slices.Clone(a)
	for _, m := range b {
		if !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	return out
}

// withoutMembers returns the members of a that b doesn't have.
func withoutMembers(a []string, b []string) []string {
	return slices.DeleteFunc(slices.Clone(a), func(m string) bool { return slices.Contains(b, m) })
}
