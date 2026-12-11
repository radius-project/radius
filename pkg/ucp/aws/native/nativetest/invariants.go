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
	"fmt"
	"net/http"
	"slices"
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

// The invariant cases of RunOwnership start an alias in each state an update can begin from, including those a create
// of Next leaves when it fails at each AWS call, UCP stops after each call, or its response is lost, fail the update at
// each AWS call, or don't, and end with a rollback to Last, a delete, or a retry of Next. Rather than an expected set of
// members for each case, they check after every step what must always hold:
//
//   - a record whose update is reserved or failed, or whose first create hasn't finished, holds the members the alias
//     owns (ownedMembers), never nil;
//   - the alias never owns a member someone added outside Radius, which the read before an update showed;
//   - no step removes a member someone added outside Radius, unless the template replaces every member (Replaces);
//   - a rollback or a delete leaves no member Radius added that the rollback's template doesn't list;
//   - an update AWS rejected at its first call leaves the record exactly as it was.
//
// The suite records who added each member: the members Add put on the parent are someone else's, until a deploy of a
// template that lists one succeeds, which makes it the alias's, as the success of any deploy does.

// invariantRun is one invariant case: an alias, and the members someone added outside Radius.
type invariantRun struct {
	t       *testing.T
	o       Ownership
	h       *harness
	outside map[string]bool
	id      string
	// later moves records.Now past StaleAfter, so a reserved record goes stale, as after UCP restarts.
	later time.Duration
}

// invariantStart puts the alias in a state an update can begin from. It returns false when the state doesn't apply to
// the type.
type invariantStart struct {
	name  string
	start func(r *invariantRun) bool
	// steps are the updates to run from the state. When nil, the update to Next fails at each AWS call, or doesn't run.
	steps []invariantStep
}

// invariantStep is the update a case runs from its start, failing as fail says.
type invariantStep struct {
	name string
	// template returns the template the step deploys.
	template func(o Ownership) map[string]any
	run      func(r *invariantRun) response
	// failed is how the step's update failed, or nil when it didn't, or didn't run.
	failed *failure
	// first is true when the failure is at the update's first AWS call.
	first bool
}

type failure = struct {
	name     string
	err      error
	after    bool
	rejected bool
}

// runInvariants runs the invariant cases of o. takesOver is true when the first deploy of Next takes the resource over
// rather than creating it.
func (o Ownership) runInvariants(t *testing.T, takesOver bool) {
	starts := []invariantStart{
		{name: "after a deploy", start: func(r *invariantRun) bool {
			if r.o.Replaces {
				r.deployed(r.o.Last)
				r.add(r.o.Outside)
				return true
			}
			r.add(r.o.Outside)
			r.deployed(r.o.Last)
			return true
		}},
		{name: "after a take-over UCP stopped in right after it reserved the record", start: func(r *invariantRun) bool {
			if !takesOver {
				return false
			}
			r.add(r.o.Outside)
			r.h.stopAfterReserve()
			r.step("the stopped take-over", r.o.Next, nil, false, func() response { return r.h.put(r.o.Next) })
			r.stale()
			return true
		}},
		{name: "after an update UCP stopped in after its first call", start: func(r *invariantRun) bool {
			if r.o.After == nil {
				return false
			}
			if r.o.Replaces {
				r.deployed(r.o.Last)
				r.add(r.o.Outside)
			} else {
				r.add(r.o.Outside)
				r.deployed(r.o.Last)
			}
			stop(r.t, r.h, func(fn func()) { r.o.After(r.h.handler.Handler, 0, fn) })
			r.step("the stopped update", r.o.Next, nil, false, func() response { return r.h.put(r.o.Next) })
			for _, c := range r.o.Calls[1:] {
				for _, member := range c.Adds {
					r.add(member)
				}
			}
			r.stale()
			return true
		}},
	}
	if o.Resend != nil {
		starts = append(starts, invariantStart{
			name: "after a create whose response was lost",
			start: func(r *invariantRun) bool {
				r.add(r.o.Outside)
				r.h.handler.lose("Create", true)
				r.step("the lost create", r.o.Last, nil, false, func() response { return r.h.put(r.o.Last) })
				return true
			},
			steps: append(o.resendSteps(), o.nextSteps()...),
		})
	}

	if !takesOver {
		starts = append(starts, o.createStarts()...)
	}

	for _, st := range starts {
		steps := st.steps
		if steps == nil {
			steps = o.nextSteps()
		}
		for _, step := range steps {
			for _, end := range o.endings() {
				t.Run(st.name+", "+step.name+", then "+end.name, func(t *testing.T) {
					r := &invariantRun{t: t, o: o, h: o.Suite.newHarness(t), outside: map[string]bool{}}
					t.Cleanup(func() { records.Now = time.Now })
					if !st.start(r) {
						t.Skip("the state doesn't apply to the type")
					}
					if step.run != nil {
						r.stale()
						r.step(step.name, step.template(o), step.failed, step.first, func() response { return step.run(r) })
					}
					r.stale()
					end.run(r)
				})
			}
		}
	}
}

// createStarts are the states a create of Next, which lists Outside, leaves the alias in: failed at each AWS call,
// stopped by UCP after each call, and lost. Each requires the record to own exactly the members the create may have
// added, never Outside, which the parent had before the create.
func (o Ownership) createStarts() []invariantStart {
	out := []invariantStart{}
	for call := range o.CreateCalls {
		for _, f := range failures {
			applied := !f.rejected || o.CreateCalls[call].MayApplyWhenRejected
			out = append(out, invariantStart{
				name: fmt.Sprintf("after a create of Next that failed at call %d of %d, %s", call+1, len(o.CreateCalls), f.name),
				start: func(r *invariantRun) bool {
					r.add(r.o.Outside)
					r.step("the failed create", r.o.Next, &f, call == 0, func() response {
						r.o.Fail(r.h.handler.Handler, call, f.err, f.after)
						resp := r.h.put(r.o.Next)
						r.o.Fail(r.h.handler.Handler, 0, nil, false)
						return resp
					})
					r.ownsCreated(r.o.createOwned(call, applied))
					return true
				},
			})
		}
	}
	if o.After != nil {
		for call := range o.CreateCalls {
			out = append(out, invariantStart{
				name: fmt.Sprintf("after a create of Next UCP stopped in after call %d of %d", call+1, len(o.CreateCalls)),
				start: func(r *invariantRun) bool {
					r.add(r.o.Outside)
					stop(r.t, r.h, func(fn func()) { r.o.After(r.h.handler.Handler, call, fn) })
					r.step("the stopped create", r.o.Next, nil, false, func() response { return r.h.put(r.o.Next) })
					require.Equal(r.t, records.OperationCreate, r.h.record().Properties.PendingOperation, "the create is still reserved")
					r.ownsCreated(r.o.createOwned(call, true))
					// Someone adds, outside Radius, the members the calls after it would have added.
					for _, c := range r.o.CreateCalls[call+1:] {
						for _, member := range c.Adds {
							r.add(member)
						}
					}
					r.stale()
					return true
				},
			})
		}
	}
	lost := invariantStart{
		name: "after a create of Next whose response was lost",
		start: func(r *invariantRun) bool {
			r.add(r.o.Outside)
			r.h.handler.lose("Create", true)
			r.step("the lost create", r.o.Next, nil, false, func() response { return r.h.put(r.o.Next) })
			r.ownsCreated(r.o.createOwned(len(r.o.CreateCalls)-1, true))
			return true
		},
	}
	if o.Resend != nil {
		lost.steps = append(o.nextSteps(), o.resendSteps()...)
	}
	return append(out, lost)
}

// ownsCreated requires the record of a create that failed or that UCP stopped in to own exactly want. A create AWS
// rejected at its first call owns nothing, and UCP removed its record.
func (r *invariantRun) ownsCreated(want []string) {
	r.t.Helper()
	rec := r.h.record()
	if len(want) == 0 {
		require.Nil(r.t, rec, "AWS rejected the create's first call, so UCP removed the record")
		return
	}
	require.NotNil(r.t, rec)
	require.ElementsMatch(r.t, want, r.o.saved(r.h), "the record owns the members the create may have added, never one the parent had before")
}

// nextSteps are the default steps from a start: nothing, or a deploy of Next that fails at each AWS call of the update
// from Last to Next. From a create that hasn't finished, the deploy sends the create again with Next, which lists
// Outside, before the update, and the calls are counted from the resend's.
func (o Ownership) nextSteps() []invariantStep {
	steps := []invariantStep{{name: "nothing more is sent"}}
	for call := range o.Calls {
		for _, f := range failures {
			f := f
			steps = append(steps, invariantStep{
				template: func(o Ownership) map[string]any { return o.Next },
				name:     fmt.Sprintf("the update to Next fails at call %d of %d, %s", call+1, len(o.Calls), f.name),
				run: func(r *invariantRun) response {
					r.o.Fail(r.h.handler.Handler, call, f.err, f.after)
					resp := r.h.put(r.o.Next)
					// An update that made fewer calls never reached the failure, which must not fail a later request.
					r.o.Fail(r.h.handler.Handler, 0, nil, false)
					return resp
				},
				failed: &f,
				first:  call == 0,
			})
		}
	}
	return steps
}

// resendSteps are the steps from a lost create: UCP sends the create again with Resend, and the update after it
// succeeds, or is lost before or after it reaches AWS.
func (o Ownership) resendSteps() []invariantStep {
	resend := func(name string, reached *bool) invariantStep {
		return invariantStep{name: name, template: func(o Ownership) map[string]any { return o.Resend }, run: func(r *invariantRun) response {
			if reached != nil {
				r.h.handler.lose("Update", *reached)
			}
			return r.h.put(r.o.Resend)
		}, failed: lostFailure(reached), first: true}
	}
	before, after := false, true
	return []invariantStep{
		resend("UCP sends the create again with another template, and the update after it succeeds", nil),
		resend("UCP sends the create again with another template, and the update after it is lost before it reaches AWS", &before),
		resend("UCP sends the create again with another template, and the update after it is lost after it took effect", &after),
	}
}

// lostFailure returns the failure of an update lost before it reached AWS, or after it took effect, when reached is
// false or true, or nil when reached is nil.
func lostFailure(reached *bool) *failure {
	if reached == nil {
		return nil
	}
	return &failure{name: "lost", err: errLost, after: *reached}
}

type invariantEnding struct {
	name string
	run  func(r *invariantRun)
}

// endings are the requests a case ends with: a rollback to Last, a delete unless the type keeps its resource, and a
// retry of Next.
func (o Ownership) endings() []invariantEnding {
	out := []invariantEnding{{"a rollback to Last", func(r *invariantRun) {
		before := r.present()
		r.h.deployEventually(r.o.Last)
		r.settled(r.o.Last, before)
	}}}
	if !o.KeepOnDelete {
		out = append(out, invariantEnding{"a delete", func(r *invariantRun) {
			before := r.present()
			r.removed(before)
		}})
		if o.Fail != nil {
			out = append(out, invariantEnding{"a delete whose first AWS call is lost after it took effect, then a delete", func(r *invariantRun) {
				before := r.present()
				// The first call is a removal, or, for a create that hasn't finished, an add of the create UCP sends again
				// to find it, which the record must then own.
				r.o.Fail(r.h.handler.Handler, 0, errLost, true)
				r.h.do(awsproxy.NewDeleteAWSResource, http.MethodDelete, r.h.path(), owner, nil)
				r.h.finish()
				r.o.Fail(r.h.handler.Handler, 0, nil, false)
				r.check("the failed delete")
				r.removed(before)
			}})
		}
	}
	for i, emptied := range o.Emptied {
		out = append(out, invariantEnding{fmt.Sprintf("an update to template %d with no members", i+1), func(r *invariantRun) {
			before := r.present()
			if rec := r.h.record(); rec == nil || records.IsFirstCreate(rec) && rec.Properties.AWSIdentifier == "" {
				// This deploy creates, or sends a lost create again with the template, and a create of no members is
				// rejected or adds nothing (see Ownership.Emptied), so the members stay as they are.
				all, _ := r.members()
				if resp := r.h.put(emptied); resp.status < http.StatusBadRequest {
					r.h.finish()
				}
				r.check("the create of no members")
				after, _ := r.members()
				require.ElementsMatch(r.t, all, after, "a create of no members changes nothing")
				return
			}
			r.h.deployEventually(emptied)
			r.settled(emptied, before)
		}})
	}
	return append(out, invariantEnding{"a retry of Next", func(r *invariantRun) {
		before := r.present()
		r.h.deployEventually(r.o.Next)
		r.settled(r.o.Next, before)
	}})
}

// removed deletes the alias, which had the outside members before, and requires the delete to leave them and remove
// every member Radius added.
func (r *invariantRun) removed(before []string) {
	r.t.Helper()
	r.h.removeEventually()
	require.Nil(r.t, r.h.record())
	members, ok := r.members()
	if !ok {
		return
	}
	r.keptOutside(before, members)
	for _, m := range members {
		require.True(r.t, r.outside[m], "the delete leaves %q, which Radius added", m)
	}
}

// takesOver reports whether the first deploy of Next, with Outside on the parent, takes the resource over, rather
// than creating one.
func (o Ownership) takesOver(t *testing.T) bool {
	var out bool
	t.Run("the first deploy takes the resource over", func(t *testing.T) {
		h := o.Suite.newHarness(t)
		o.Add(h.cc, o.Outside)
		h.stopAfterReserve()
		h.put(o.Next)
		rec := h.record()
		out = rec != nil && rec.Properties.PendingOperation == records.OperationUpdate
		if !out {
			t.Skip("the first deploy creates the resource")
		}
	})
	return out
}

// add adds member to the parent as someone outside Radius does.
func (r *invariantRun) add(member string) {
	r.o.Add(r.h.cc, member)
	r.outside[member] = true
}

// deployed deploys properties, which must succeed.
func (r *invariantRun) deployed(properties map[string]any) {
	before := r.present()
	r.h.deployEventually(properties)
	r.settled(properties, before)
}

// stale makes a reserved record stale for the next request.
func (r *invariantRun) stale() {
	r.later += records.StaleAfter + time.Minute
	later := r.later
	records.Now = func() time.Time { return time.Now().Add(later) }
}

// step runs a request that may fail, and checks the invariants after it. failed is how its update failed, and first
// is true when the failure is at the update's first AWS call.
func (r *invariantRun) step(name string, template map[string]any, failed *failure, first bool, run func() response) {
	r.t.Helper()
	before := r.present()
	rec := r.h.record()
	settled := rec != nil && rec.Properties.PendingOperation == "" && rec.Properties.ClientToken == ""
	previous := snapshot(rec)
	resp := run()
	if resp.status < http.StatusBadRequest {
		r.h.finish()
	}
	r.check(name)
	if members, ok := r.members(); ok && !r.o.Replaces {
		r.keptOutside(before, members)
	}
	after := r.h.record()
	if failed != nil && failed.rejected && first && settled && resp.status == http.StatusBadRequest {
		require.Equal(r.t, previous, snapshot(after), "%s: AWS rejected the update's first call, so the record is as it was", name)
	}
	applied := resp.status < http.StatusBadRequest || r.applied(after, template)
	if failed != nil && !failed.rejected && !applied && resp.status >= http.StatusInternalServerError && after != nil && after.Properties.AWSIdentifier != "" {
		require.NotNil(r.t, after.Properties.OwnedMembers, "%s: the update may have changed AWS, so the record holds the members the alias owns", name)
	}
	if applied {
		r.succeeded()
	}
}

// settled checks the members after a deploy of properties that succeeded, which had the outside members before.
func (r *invariantRun) settled(properties map[string]any, before []string) {
	r.t.Helper()
	r.check("the deploy")
	members, ok := r.members()
	require.True(r.t, ok, "the deploy saved the AWS identifier")
	listed := r.o.Members(properties)
	if r.o.Replaces {
		require.ElementsMatch(r.t, listed, members, "the template replaces every member")
	} else {
		r.keptOutside(before, members)
		for _, m := range listed {
			require.Contains(r.t, members, m, "the deploy adds every member its template lists")
		}
		for _, m := range members {
			require.True(r.t, r.outside[m] || slices.Contains(listed, m), "the deploy leaves %q, which Radius added and the template doesn't list", m)
		}
	}
	for _, m := range listed {
		delete(r.outside, m)
	}
}

// applied reports whether rec shows a deploy of template that settled as fully applied, as UCP records an update that
// failed after AWS applied every change, the same as one that succeeded.
func (r *invariantRun) applied(rec *datamodel.AWSResource, template map[string]any) bool {
	if rec == nil || template == nil || rec.Properties.PendingOperation != "" || rec.Properties.OwnedMembers != nil || rec.Properties.PendingLastApplied != nil {
		return false
	}
	got, want := r.o.Members(rec.Properties.LastApplied), r.o.Members(template)
	slices.Sort(got)
	slices.Sort(want)
	return slices.Equal(slices.Compact(got), slices.Compact(want))
}

// succeeded makes the members of a deploy that succeeded the alias's: a deploy owns every member its template lists.
func (r *invariantRun) succeeded() {
	rec := r.h.record()
	if rec == nil {
		return
	}
	for _, m := range r.o.Members(rec.Properties.LastApplied) {
		delete(r.outside, m)
	}
}

// check checks what must hold of the record after any step.
func (r *invariantRun) check(name string) {
	r.t.Helper()
	rec := r.h.record()
	if rec == nil {
		return
	}
	if rec.Properties.PendingOperation == records.OperationUpdate {
		require.NotNil(r.t, rec.Properties.OwnedMembers, "%s: a reserved update holds the members the alias owns", name)
	}
	if records.IsFirstCreate(rec) {
		require.NotNil(r.t, rec.Properties.OwnedMembers, "%s: a create that hasn't finished holds the members the alias owns", name)
	}
	for _, set := range rec.Properties.OwnedMembers {
		for _, m := range r.o.Members(set) {
			require.False(r.t, r.outside[m], "%s: the alias owns %q, which someone added outside Radius", name, m)
		}
	}
}

// keptOutside requires members to have every outside member of before.
func (r *invariantRun) keptOutside(before []string, members []string) {
	r.t.Helper()
	for _, m := range before {
		require.Contains(r.t, members, m, "Radius removed %q, which someone added outside Radius", m)
	}
}

// present returns the outside members the parent has.
func (r *invariantRun) present() []string {
	members, ok := r.members()
	if !ok {
		return nil
	}
	return slices.DeleteFunc(members, func(m string) bool { return !r.outside[m] })
}

// members returns the members the parent has, and false when UCP has never had the resource's identifier.
func (r *invariantRun) members() ([]string, bool) {
	if rec := r.h.record(); rec != nil && rec.Properties.AWSIdentifier != "" {
		r.id = rec.Properties.AWSIdentifier
	}
	if r.id == "" {
		r.id = r.h.identifier()
	}
	if r.id == "" {
		return nil, false
	}
	return r.o.members(r.h, r.id), true
}

// recordState is what a rejected update must leave as it was.
type recordState struct {
	LastApplied, PendingLastApplied map[string]any
	OwnedMembers                    []map[string]any
	UnresolvedPaths                 []string
}

// snapshot returns what a rejected update must leave as it was of rec, which may be nil.
func snapshot(rec *datamodel.AWSResource) recordState {
	if rec == nil {
		return recordState{}
	}
	return recordState{
		LastApplied: rec.Properties.LastApplied, PendingLastApplied: rec.Properties.PendingLastApplied,
		OwnedMembers: rec.Properties.OwnedMembers, UnresolvedPaths: rec.Properties.UnresolvedPaths,
	}
}

// stopAfterReserve makes UCP stop right after the next request reserves the alias's record: every later save of that
// request fails, and the record keeps what the reservation saved.
func (h *harness) stopAfterReserve() {
	id, err := resources.ParseResource(h.path())
	require.NoError(h.t, err)
	armed := &atomic.Bool{}
	armed.Store(true)
	h.db = &stopAfterReserve{Client: h.db, id: id.String(), armed: armed}
}

// stopAfterReserve changes the ETag of the record id (see takeOver) right after the first save that reserves it, so
// the request that saved it holds a stale ETag, as when UCP stopped.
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
	if !strings.EqualFold(obj.ID, s.id) || properties["pendingOperation"] == nil || properties["pendingOperation"] == "" || !s.armed.CompareAndSwap(true, false) {
		return nil
	}
	return takeOver(ctx, s.Client, obj.ID)
}

// takeOvers counts the saves of takeOver, so each writes a value no earlier one did.
var takeOvers atomic.Int64

// takeOver saves the record id again, as another request that took it over does, so a request holding its ETag gets a
// concurrency failure on its next save. The ETag is a hash of the saved data, so it saves a value that no earlier save
// had, rather than rely on the clock moving between two saves, which it may not on a coarse clock.
func takeOver(ctx context.Context, db database.Client, id string) error {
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
	data["nativetestTakeOver"] = takeOvers.Add(1)
	return db.Save(ctx, &database.Object{Metadata: database.Metadata{ID: obj.ID}, Data: data}, database.WithETag(obj.ETag))
}
