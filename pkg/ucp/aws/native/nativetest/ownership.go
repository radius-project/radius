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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativefake"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/frontend/controller/awsproxy"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// Ownership checks, through UCP's controllers and worker, which members of a parent the alias owns after an update or
// a create fails at each of its AWS calls, or UCP stops in it, for a handler whose resource is some members of a parent
// (native.ScopedReader). Members are named as strings, such as a user's name, so the checks compare sets of names.
//
// The alias deploys Last, then the update to Next, which also lists Outside, a member the parent has from before the
// update, added outside Radius. After the update fails, a rollback to Last, or a delete, must remove every member the
// update may have added, and leave Outside, and every member whose removal AWS confirmed that someone adds again
// outside Radius. A create of Next, for a type whose first deploy creates the resource, is checked the same way (see
// Ownership.CreateCalls).
type Ownership struct {
	// Suite gives the type and the handler. Its FailCall isn't used.
	Suite Suite

	Last    map[string]any
	Next    map[string]any
	Outside string

	// Calls are the members each AWS call of the update from Last to Next removes and adds, in order.
	Calls []MemberChange

	// CreateCalls are the members each AWS call of a create of Next adds, in order, while the parent has Outside, which
	// the create doesn't add. They add every member Next lists but Outside. They are required when the first deploy of
	// Next creates the resource rather than taking it over.
	CreateCalls []MemberChange

	// Members returns the members the properties a Read of the parent returns list.
	Members func(properties map[string]any) []string

	// Add adds member to the parent in store, as someone outside Radius does.
	Add func(store *awsfake.CloudControl, member string)

	// Fail makes the call-th AWS call of the next update of handler, the handler Suite.NewHandler returned, fail with
	// err, counting from 0. When after is true, the call takes effect first, as when its response is lost.
	Fail func(handler native.Handler, call int, err error, after bool)

	// After runs fn once the call-th AWS call of the next update of handler took effect, counting from 0.
	After func(handler native.Handler, call int, fn func())

	// Holds returns a template another alias deploys that lists only member, on the parent Last names, for a type whose
	// members two aliases never share (native.Options.Members). Nil skips the checks of the members a stopped update
	// holds against another alias.
	Holds func(member string) map[string]any

	// Replaces is true when Last and Next replace every member of the parent, such as Lake Formation data lake settings
	// without APPEND, so a deploy removes members someone added outside Radius. Only the invariant cases run, and they
	// check that a deploy leaves exactly the template's members instead of the outside ones.
	Replaces bool

	// Resend is a template without Outside, other than Last, that a deploy sends after a create of Last whose response
	// was lost, for a type whose first deploy creates the resource. UCP sends the create again with it, and updates the
	// members of the lost create to it in the same request. It is required when the handler recovers a lost create by
	// sending it again (native.RecoverByResend).
	Resend map[string]any

	// Emptied are templates for the parent Last names that list no members, such as one whose list is empty and one that
	// leaves it out, for a type whose update takes them. An update to one removes every member Radius added and leaves
	// Outside. A create of one, and a lost create of Last that UCP sends again with one, never leave a member Radius
	// added once the alias is deleted, even when UCP stops right after the resend reserves the record.
	Emptied []map[string]any

	// KeepOnDelete is true when the type's metadata makes a delete leave the resource in AWS, so only a rollback
	// removes members.
	KeepOnDelete bool
}

// MemberChange is the members one AWS call removes and adds. MayApplyWhenRejected is true for a call AWS can apply
// part of even when it answers with an error that rejects the request, such as a Chime Voice Put of credentials, so
// the alias owns its members after any failure.
type MemberChange struct {
	Removes              []string
	Adds                 []string
	MayApplyWhenRejected bool
}

// FailAt returns an Ownership.Fail for a real handler whose fake AWS client has the Failer failer returns.
func FailAt(failer func(handler native.Handler) *Failer) func(handler native.Handler, call int, err error, after bool) {
	return func(handler native.Handler, call int, err error, after bool) {
		failer(handler).FailOn(call, err, after)
	}
}

// AfterAt returns an Ownership.After for a real handler whose fake AWS client has the Failer failer returns.
func AfterAt(failer func(handler native.Handler) *Failer) func(handler native.Handler, call int, fn func()) {
	return func(handler native.Handler, call int, fn func()) {
		failer(handler).AfterCall(call, fn)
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

// RunOwnership runs every case of o: the cases that check which members the alias owns after an update from Last
// fails at each AWS call or UCP stops in it, and the invariant cases (see invariantRun), which start from each state
// an update can begin from, including those a create of Next leaves.
func RunOwnership(t *testing.T, o Ownership) {
	if o.Resend == nil && o.Suite.NewHandler(awsfake.NewCloudControl()).Options().Recovery == native.RecoverByResend {
		require.Fail(t, "set Ownership.Resend, because the handler sends a lost create again")
	}
	takesOver := o.takesOver(t)
	if !takesOver {
		require.NotEmpty(t, o.CreateCalls, "set Ownership.CreateCalls, because the first deploy of Next creates the resource")
		added := []string{}
		for _, c := range o.CreateCalls {
			added = unionMembers(added, c.Adds)
		}
		require.ElementsMatch(t, withoutMembers(o.Members(o.Next), []string{o.Outside}), added, "CreateCalls add every member of Next but Outside")
	}
	t.Run("invariants", func(t *testing.T) { o.runInvariants(t, takesOver) })
	if !takesOver {
		o.runCreates(t)
	}
	for i, emptied := range o.Emptied {
		o.runEmptied(t, fmt.Sprintf("template %d with no members", i+1), emptied)
	}
	if o.Replaces {
		return
	}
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
	for call := range o.Calls {
		name := fmt.Sprintf("UCP stops after call %d of %d", call+1, len(o.Calls))
		t.Run(name+", then a rollback", func(t *testing.T) {
			h, owned, last := o.stoppedBetween(t, call)
			o.rollback(h, owned, last)
		})
		if !o.KeepOnDelete {
			t.Run(name+", then a delete", func(t *testing.T) {
				h, owned, _ := o.stoppedBetween(t, call)
				o.remove(h, owned)
			})
		}
	}
	t.Run("UCP stops after the update's calls, then a rollback", func(t *testing.T) {
		h, owned, last := o.stoppedUpdate(t)
		o.rollback(h, owned, last)
	})
	if call, sent, unsent, ok := o.sentAndUnsent(); o.Holds != nil && ok {
		name := fmt.Sprintf("UCP stops after call %d of %d", call+1, len(o.Calls))
		t.Run(name+", then another alias lists a member the stale update never sent", func(t *testing.T) {
			o.heldAfterStop(t, call, unsent, true, false)
		})
		t.Run(name+", then another alias lists a member the stale update added", func(t *testing.T) {
			o.heldAfterStop(t, call, sent, true, true)
		})
		t.Run(name+", then another alias lists a member the running update will send", func(t *testing.T) {
			o.heldAfterStop(t, call, unsent, false, true)
		})
	}
}

// sentAndUnsent returns the first call that adds a member, sent, after which a later call adds another, unsent.
func (o Ownership) sentAndUnsent() (int, string, string, bool) {
	for i, c := range o.Calls {
		if len(c.Adds) == 0 {
			continue
		}
		for _, later := range o.Calls[i+1:] {
			if len(later.Adds) > 0 {
				return i, c.Adds[0], later.Adds[0], true
			}
		}
	}
	return 0, "", "", false
}

// heldAfterStop deploys Last and updates to Next, but UCP stops once the update's call-th AWS call took effect. When
// stale is true, a later request finds the update stale. Another alias then deploys a template that lists member. It
// gets 409 naming the alias when held is true. Otherwise its deploy succeeds, and a rollback of the stopped alias
// leaves member, which the other alias now holds.
func (o Ownership) heldAfterStop(t *testing.T, call int, member string, stale bool, held bool) {
	h, _ := o.deployLast(t)
	stop(t, h, func(fn func()) { o.After(h.handler.Handler, call, fn) })
	resp := h.put(o.Next)
	require.GreaterOrEqual(t, resp.status, http.StatusBadRequest, resp.raw)
	require.Equal(t, records.OperationUpdate, h.record().Properties.PendingOperation, "the update is still reserved")
	if stale {
		t.Cleanup(func() { records.Now = time.Now })
		records.Now = func() time.Time { return time.Now().Add(records.StaleAfter + time.Minute) }
	}

	resp = h.putAt(otherPath(h), o.Holds(member))
	if held {
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.raw, `Remove it from this template, or wait for that operation to finish, or redeploy or delete the alias \"`+alias+`\", then retry.`)
		require.Nil(t, h.recordAt(otherPath(h)))
		return
	}
	require.Contains(t, []int{http.StatusOK, http.StatusCreated}, resp.status, resp.raw)
	h.deployEventually(o.Last)
	records.Now = time.Now
	require.Contains(t, o.members(h, h.identifier()), member, "the rollback leaves the member the other alias holds")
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
	if !rejected || o.Calls[call].MayApplyWhenRejected {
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

	if !(call == 0 && rejected) {
		require.ElementsMatch(t, owned, o.saved(h), "the record owns the members the update may have added, and not those AWS confirmed it removed")
	}

	// Someone adds again, outside Radius, each member whose removal AWS confirmed. It is no longer the alias's.
	for _, member := range confirmed {
		o.Add(h.cc, member)
	}
	return h, owned, last
}

// runCreates runs the cases of a create of Next whose read of the parent fails, and, for a type whose create makes more
// than one call, of one that UCP stopped in after its first AWS call. The first deploy of Next creates the resource.
func (o Ownership) runCreates(t *testing.T) {
	t.Run("a create of Next whose read of the parent fails sends nothing and saves no record", func(t *testing.T) {
		h := o.Suite.newHarness(t)
		o.Add(h.cc, o.Outside)
		h.handler.lose("Read", false)
		resp := h.put(o.Next)
		require.GreaterOrEqual(t, resp.status, http.StatusInternalServerError, resp.raw)
		require.Nil(t, h.record())
		require.NotContains(t, h.handler.reset(), "Create")
		require.ElementsMatch(t, []string{o.Outside}, o.present(h))
	})
	if o.Resend != nil && o.Holds != nil {
		t.Run("a lost create of Last, then a deploy of Resend whose read before the resend fails, then another alias lists a member only Resend lists", func(t *testing.T) {
			unsent := withoutMembers(o.Members(o.Resend), o.Members(o.Last))
			require.NotEmpty(t, unsent, "Resend lists a member Last doesn't")
			h := o.Suite.newHarness(t)
			h.handler.lose("Create", true)
			resp := h.put(o.Last)
			require.GreaterOrEqual(t, resp.status, http.StatusInternalServerError, resp.raw)
			h.handler.lose("Read", false)
			h.handler.reset()
			resp = h.put(o.Resend)
			require.GreaterOrEqual(t, resp.status, http.StatusInternalServerError, resp.raw)
			require.NotContains(t, h.handler.reset(), "Create", "the read failed, so UCP didn't send the create again")
			require.ElementsMatch(t, o.Members(o.Last), o.Members(h.record().Properties.PendingLastApplied), "the record keeps the lost create's members")
			resp = h.putAt(otherPath(h), o.Holds(unsent[0]))
			require.Contains(t, []int{http.StatusOK, http.StatusCreated}, resp.status, resp.raw)
		})
	}
	if o.Resend != nil && !o.KeepOnDelete {
		t.Run("a lost create of Next, then a delete whose read before it sends the create again fails, then a delete", func(t *testing.T) {
			h := o.Suite.newHarness(t)
			o.Add(h.cc, o.Outside)
			h.handler.lose("Create", true)
			resp := h.put(o.Next)
			require.GreaterOrEqual(t, resp.status, http.StatusInternalServerError, resp.raw)
			owned := o.saved(h)
			h.handler.lose("Read", false)
			h.handler.reset()
			resp = h.do(awsproxy.NewDeleteAWSResource, http.MethodDelete, h.path(), owner, nil)
			require.GreaterOrEqual(t, resp.status, http.StatusInternalServerError, resp.raw)
			require.NotContains(t, h.handler.reset(), "Create", "the read failed, so UCP didn't send the create again")
			require.True(t, records.IsFirstCreate(h.record()), "the record keeps the create")
			require.ElementsMatch(t, owned, o.saved(h))
			h.removeEventually()
			require.Nil(t, h.record())
			require.ElementsMatch(t, []string{o.Outside}, o.present(h), "the delete removes the members the create added")
		})
	}
	if o.Resend != nil && !o.KeepOnDelete {
		t.Run("a lost create of Last an older UCP saved without the members it owns, then a resend of Resend whose first call is lost, then a delete, removes every member", func(t *testing.T) {
			h := o.Suite.newHarness(t)
			h.handler.lose("Create", true)
			resp := h.put(o.Last)
			require.GreaterOrEqual(t, resp.status, http.StatusInternalServerError, resp.raw)
			// An older UCP saved no ownedMembers for a create, so the alias owns every member its template lists, and the
			// resend starts from them.
			require.NoError(t, clearOwned(t.Context(), h.db, h.path()))
			require.Nil(t, h.record().Properties.OwnedMembers)
			require.ElementsMatch(t, o.Members(o.Last), o.present(h))
			o.Fail(h.handler.Handler, 0, errLost, true)
			resp = h.put(o.Resend)
			require.GreaterOrEqual(t, resp.status, http.StatusInternalServerError, resp.raw)
			o.Fail(h.handler.Handler, 0, nil, false)
			require.Subset(t, o.saved(h), o.Members(o.Last), "the alias still owns the lost create's members")
			h.removeEventually()
			require.Nil(t, h.record())
			require.Empty(t, o.present(h), "the delete removes every member the template lists")
		})
	}
	if o.After == nil || o.Fail == nil || len(o.CreateCalls) < 2 || len(o.CreateCalls[1].Adds) == 0 {
		return
	}
	unsent := o.CreateCalls[1].Adds
	for _, deploy := range []bool{false, true} {
		name := "a delete"
		if deploy {
			name = "a rollback to Last"
		}
		t.Run("UCP stops in a create of Next after call 1, then "+name+" sends the create again and AWS rejects its first call", func(t *testing.T) {
			h := o.stoppedCreate(t)
			// The resend adds the members the create never sent, starting with those of its second call.
			o.Fail(h.handler.Handler, 0, failures[0].err, false)
			if deploy {
				resp := h.put(o.Last)
				require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
			} else {
				resp := h.do(awsproxy.NewDeleteAWSResource, http.MethodDelete, h.path(), owner, nil)
				require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
			}
			require.ElementsMatch(t, o.CreateCalls[0].Adds, o.saved(h), "AWS rejected the resend's add, so the alias doesn't own its members")
			// Someone adds them outside Radius. They are not the alias's, so a delete leaves them.
			for _, member := range unsent {
				o.Add(h.cc, member)
			}
			records.Now = time.Now
			before := o.present(h)
			h.removeEventually()
			require.Nil(t, h.record())
			require.ElementsMatch(t, withoutMembers(before, o.CreateCalls[0].Adds), o.present(h), "the delete removes the members the create added, and leaves those someone added outside Radius")
		})
	}
	if o.Holds != nil {
		t.Run("UCP stops in a create of Next after call 1, then another alias lists a member the create never sent", func(t *testing.T) {
			h := o.stoppedCreate(t)
			// A DELETE of the alias sends the create again with its template, which may add the member, so the create
			// still holds it.
			resp := h.putAt(otherPath(h), o.Holds(unsent[0]))
			require.Equal(t, http.StatusConflict, resp.status, resp.raw)
			require.Nil(t, h.recordAt(otherPath(h)))
		})
	}
}

// clearOwned removes ownedMembers from the record id, as a record an older UCP saved has none.
func clearOwned(ctx context.Context, db database.Client, id string) error {
	obj, err := db.Get(ctx, id)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(obj.Data)
	if err != nil {
		return err
	}
	data := map[string]any{}
	if err := json.Unmarshal(raw, &data); err != nil {
		return err
	}
	delete(data["properties"].(map[string]any), "ownedMembers")
	return db.Save(ctx, &database.Object{Metadata: database.Metadata{ID: obj.ID}, Data: data}, database.WithETag(obj.ETag))
}

// stoppedCreate adds Outside to the parent, and creates Next, but UCP stops once the create's first AWS call took
// effect, and a later request finds the create stale. The record owns the members of that call.
func (o Ownership) stoppedCreate(t *testing.T) *harness {
	h := o.Suite.newHarness(t)
	o.Add(h.cc, o.Outside)
	stop(t, h, func(fn func()) { o.After(h.handler.Handler, 0, fn) })
	resp := h.put(o.Next)
	require.GreaterOrEqual(t, resp.status, http.StatusBadRequest, resp.raw)
	require.Equal(t, records.OperationCreate, h.record().Properties.PendingOperation, "the create is still reserved")
	require.ElementsMatch(t, o.CreateCalls[0].Adds, o.saved(h))
	t.Cleanup(func() { records.Now = time.Now })
	records.Now = func() time.Time { return time.Now().Add(records.StaleAfter + time.Minute) }
	return h
}

// createOwned returns the members a create of Next owns once its call-th AWS call failed or UCP stopped after it: those
// of the calls before it, and its own when applied is true, because it may have taken effect.
func (o Ownership) createOwned(call int, applied bool) []string {
	out := []string{}
	for _, c := range o.CreateCalls[:call] {
		out = unionMembers(out, c.Adds)
	}
	if applied {
		out = unionMembers(out, o.CreateCalls[call].Adds)
	}
	return out
}

// saved returns the members the record shows the alias owns (ownedMembers).
func (o Ownership) saved(h *harness) []string {
	out := []string{}
	for _, set := range h.record().Properties.OwnedMembers {
		out = unionMembers(out, o.Members(set))
	}
	return out
}

// stoppedBetween deploys Last and updates to Next, but UCP stops once the update's call-th AWS call took effect, before
// it saves anything more, and a later request finds the update stale. The record owns the members of the calls that
// started: AWS confirmed the removals before the call, and each add up to it was saved before it was sent. A removal
// by the call itself is still owned, because UCP stopped before it saved that AWS confirmed it. Someone then adds,
// outside Radius, the members the removals before the call removed, and those the calls after it would have added. The
// alias owns none of them. It returns the harness, the members the alias owns, and those it owned after Last.
func (o Ownership) stoppedBetween(t *testing.T, call int) (*harness, []string, []string) {
	h, last := o.deployLast(t)
	stop(t, h, func(fn func()) { o.After(h.handler.Handler, call, fn) })
	resp := h.put(o.Next)
	require.GreaterOrEqual(t, resp.status, http.StatusBadRequest, resp.raw)
	require.Equal(t, records.OperationUpdate, h.record().Properties.PendingOperation, "the update is still reserved")

	owned := slices.Clone(last)
	outside := []string{}
	for i, c := range o.Calls {
		switch {
		case i < call:
			owned = unionMembers(withoutMembers(owned, c.Removes), c.Adds)
			outside = append(outside, c.Removes...)
		case i == call:
			owned = unionMembers(owned, c.Adds)
		default:
			outside = append(outside, c.Adds...)
		}
	}
	require.ElementsMatch(t, owned, o.saved(h), "the record owns the members of the calls that started")
	for _, member := range outside {
		o.Add(h.cc, member)
	}
	t.Cleanup(func() { records.Now = time.Now })
	records.Now = func() time.Time { return time.Now().Add(records.StaleAfter + time.Minute) }
	return h, owned, last
}

// stop makes UCP stop at the point hook runs fn: fn changes the record's ETag (see takeOver), so every later save of
// the request fails as when UCP stopped, and the record keeps what it had.
func stop(t *testing.T, h *harness, hook func(fn func())) {
	id, err := resources.ParseResource(h.path())
	require.NoError(t, err)
	db := h.db
	hook(func() {
		require.NoError(t, takeOver(t.Context(), db, id.String()))
	})
}

// stoppedUpdate deploys Last and updates to Next, but UCP stops after the update's calls, before it saves their
// result, and a later request finds the update stale. It returns the harness, the members the alias owns, which the
// update's checkpoints saved, and those it owned after Last.
func (o Ownership) stoppedUpdate(t *testing.T) (*harness, []string, []string) {
	h, last := o.deployLast(t)
	stop(t, h, func(fn func()) {
		h.handler.mu.Lock()
		defer h.handler.mu.Unlock()
		h.handler.afterUpdate = fn
	})
	resp := h.put(o.Next)
	require.GreaterOrEqual(t, resp.status, http.StatusInternalServerError, resp.raw)
	require.Equal(t, records.OperationUpdate, h.record().Properties.PendingOperation, "the update is still reserved")

	owned := slices.Clone(last)
	for _, c := range o.Calls {
		owned = unionMembers(withoutMembers(owned, c.Removes), c.Adds)
	}
	require.ElementsMatch(t, owned, o.saved(h), "the record owns the members of every call")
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

// runEmptied runs the cases of a template that lists no members (see Ownership.Emptied).
func (o Ownership) runEmptied(t *testing.T, name string, emptied map[string]any) {
	t.Run("an update to "+name+" removes every member Radius added", func(t *testing.T) {
		h, _ := o.deployLast(t)
		h.deployEventually(emptied)
		require.ElementsMatch(t, []string{o.Outside}, o.present(h), "the update leaves only the member added outside Radius")
	})
	t.Run("a create of "+name+" adds nothing", func(t *testing.T) {
		h := o.Suite.newHarness(t)
		o.Add(h.cc, o.Outside)
		resp := h.put(emptied)
		if resp.status < http.StatusBadRequest {
			h.finish()
		}
		require.ElementsMatch(t, []string{o.Outside}, o.present(h))
	})
	if o.Resend == nil {
		return
	}
	for _, stopped := range []bool{false, true} {
		title := "a lost create sent again with " + name + ", then a delete, removes the lost create's members"
		if stopped {
			title = "a lost create sent again with " + name + ", which UCP stops in right after it reserves the record, then a delete, removes the lost create's members"
		}
		t.Run(title, func(t *testing.T) {
			h := o.Suite.newHarness(t)
			o.Add(h.cc, o.Outside)
			h.handler.lose("Create", true)
			resp := h.put(o.Last)
			require.GreaterOrEqual(t, resp.status, http.StatusInternalServerError, resp.raw)
			if stopped {
				h.stopAfterReserve()
			}
			resp = h.put(emptied)
			if resp.status < http.StatusBadRequest {
				h.finish()
			}
			if stopped {
				t.Cleanup(func() { records.Now = time.Now })
				records.Now = func() time.Time { return time.Now().Add(records.StaleAfter + time.Minute) }
			}
			if !o.KeepOnDelete {
				h.removeEventually()
				require.Nil(t, h.record())
				require.ElementsMatch(t, []string{o.Outside}, o.present(h), "the delete removes the lost create's members, and leaves the member added outside Radius")
			}
		})
	}
}

// present returns the members of Last and Next the parent has, read by the parent the templates name, so it works
// without the identifier of a resource UCP never recorded.
func (o Ownership) present(h *harness) []string {
	h.t.Helper()
	id := h.identifier()
	if rec := h.record(); rec != nil && rec.Properties.AWSIdentifier != "" {
		id = rec.Properties.AWSIdentifier
	}
	props, err := h.handler.Handler.(native.ScopedReader).ReadScoped(h.t.Context(), region, id, []map[string]any{o.Last, o.Next})
	if errors.Is(err, native.ErrNotFound) {
		return []string{}
	}
	require.NoError(h.t, err)
	return o.Members(props)
}
