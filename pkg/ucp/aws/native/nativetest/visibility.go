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
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/aws/schemas"
	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/frontend/controller/awsproxy"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// clock is the time UCP reads in the suite (records.Now): the real time, moved ahead by every wait UCP makes
// (records.Sleep) and by advance. UCP's waits for AWS to show a create then take no real time, and a test moves past a
// window or StaleAfter without sleeping.
type clock struct {
	mu     sync.Mutex
	offset time.Duration
}

// useClock makes UCP read c until the test ends.
func (c *clock) use(t *testing.T) {
	now, sleep := records.Now, records.Sleep
	t.Cleanup(func() { records.Now, records.Sleep = now, sleep })
	records.Now = c.now
	records.Sleep = c.sleep
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.offset)
}

// advance moves the clock ahead by d.
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.offset += d
}

// elapsed returns how far the clock has moved ahead.
func (c *clock) elapsed() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.offset
}

// sleep moves the clock ahead by d. It still sleeps for up to a millisecond, so a loop that waits yields.
func (c *clock) sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(min(d, time.Millisecond))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	}
	c.advance(d)
	return nil
}

// later moves UCP's clock past StaleAfter, so a reserved record goes stale, as after UCP restarts.
func (h *harness) later() {
	h.clock.advance(records.StaleAfter + time.Minute)
}

// lagged reports whether AWS doesn't show a create yet: the recorder lags (see setLag), and the last create that
// reached AWS was less than the lag ago.
func (r *recorder) lagged() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lag > 0 && !r.createdAt.IsZero() && records.Now().Before(r.createdAt.Add(r.lag))
}

// lookupLagged reports whether Find and a create's Progress don't show a create yet: AWS doesn't show it (see lagged),
// and the lag isn't only for reads (see setReadLag).
func (r *recorder) lookupLagged() bool {
	r.mu.Lock()
	readsOnly := r.readsOnly
	r.mu.Unlock()
	return !readsOnly && r.lagged()
}

// setReadLag makes AWS show each create that reaches it to reads only lag after, while Find and Progress show it at
// once, as a describe that lags behind a list.
func (r *recorder) setReadLag(lag time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lag, r.readsOnly = lag, true
}

// hideFor makes AWS not show the resource of the last create for d from now, to every lookup and delete, as a delete
// that a handler sends after a list that lags behind the create.
func (r *recorder) hideFor(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lag, r.readsOnly, r.createdAt = d, false, records.Now()
}

// hideReadsFor makes AWS's reads not show the resource of the last create for d from now, while Find and Progress
// show it, as a describe that lags behind a list.
func (r *recorder) hideReadsFor(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lag, r.readsOnly, r.createdAt = d, true, records.Now()
}

// setLag makes AWS show each create that reaches it only lag after: until then, Find finds nothing, and Progress of a
// create and every read return ErrNotFound, as an AWS list or describe that lags behind a create.
func (r *recorder) setLag(lag time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lag, r.readsOnly = lag, false
}

// created notes that a create reached AWS now.
func (r *recorder) created() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.createdAt = records.Now()
	r.reached++
}

// hide notes a lookup the lag hid.
func (r *recorder) hide() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hidden++
}

// hiddenLookups returns how many lookups the lag hid.
func (r *recorder) hiddenLookups() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hidden
}

// createsReached returns how many creates reached AWS.
func (r *recorder) createsReached() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reached
}

// waitPattern matches the seconds a 409 for a create AWS doesn't show yet asks the caller to wait.
var waitPattern = regexp.MustCompile(`again in (\d+) seconds?\.`)

// beyondMargin is how much of the window a lag longer than the request waits leaves, so a fake's own lag, such as a
// read that stays stale after the lag, still ends within the window.
const beyondMargin = 5 * time.Second

// visibility returns the handler's CreateVisibility, or zero when the suite doesn't run the cases for it.
func (s Suite) visibility() time.Duration {
	if s.AlwaysPresent {
		return 0
	}
	return s.NewHandler(awsfake.NewCloudControl()).Options().CreateVisibility
}

// runVisibility runs the cases for a handler whose AWS lists or describes may not show a create for a while
// (native.Options.CreateVisibility). Every handler that sets it runs them.
func (s Suite) runVisibility(t *testing.T) {
	window := s.visibility()
	if window == 0 {
		return
	}
	t.Run("AWS shows a create late: the worker reads it again", s.lateCreate)
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		t.Run(method+" right after a lost create AWS shows late, within the request", func(t *testing.T) { s.lateLostCreate(t, method, false) })
		if window+records.ClockSkew > awsproxy.CreateLookBudget+beyondMargin {
			t.Run(method+" right after a lost create AWS shows later than the request waits", func(t *testing.T) { s.lateLostCreate(t, method, true) })
		}
	}
	t.Run("PUT right after a lost create that reads show later than Progress", func(t *testing.T) { s.lateLostCreateRead(t, false) })
	if window+records.ClockSkew > awsproxy.CreateLookBudget+beyondMargin {
		t.Run("PUT right after a lost create that reads show later than the request waits", func(t *testing.T) { s.lateLostCreateRead(t, true) })
	}
	t.Run("DELETE right after a create, answered not found", s.lateDelete)
	for _, requeued := range []bool{false, true} {
		name := "the worker finishes a create an older UCP queued, then a read misses"
		if requeued {
			name = "the worker requeues a create an older UCP queued, then finishes it, then a read misses"
		}
		t.Run(name, func(t *testing.T) { s.workerFinishesOlderCreate(t, requeued) })
	}
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		t.Run(method+" right after a lost create on a record an older UCP saved", func(t *testing.T) { s.lostCreateOlderRecord(t, method) })
		t.Run(method+" after a lost create on a record an older UCP saved before the window", func(t *testing.T) { s.lostCreateOlderRecordOld(t, method) })
	}
	if window+records.ClockSkew > awsproxy.CreateLookBudget+beyondMargin {
		t.Run("DELETE after a lost create on a record an older UCP saved, shown later than the request waits", s.lostCreateOlderRecordLate)
	}
}

// lateCreate deploys while AWS shows the create only after half the window. The worker reads it again until it shows,
// so the first deploy succeeds and sends one create.
func (s Suite) lateCreate(t *testing.T) {
	h := s.newHarness(t)
	h.handler.setLag(s.visibility() / 2)
	h.deploy(s.Properties)
	require.Positive(t, h.handler.hiddenLookups(), "AWS hid the create from a lookup")
	require.Equal(t, 1, h.handler.createsReached(), "UCP sent one create")
	require.Equal(t, 1, h.cc.Count(s.TypeName))
}

// lateLostCreate loses a create that reached AWS, while AWS shows it only after a lag, and sends method right after.
// UCP never takes the create as one AWS never got while AWS may not show it: it doesn't send it again, except to find
// it for a handler that recovers by resend, and doesn't remove the record.
//
// With a lag the request can wait out, the request finds the resource. With one longer than the request waits, but
// well within the window (beyond), the request gets 409, saying how long to wait, keeps the record, and waits no longer than
// awsproxy.CreateLookBudget; a later request finds the resource. Either way, a PUT ends with the one resource deployed,
// and a DELETE with none.
func (s Suite) lateLostCreate(t *testing.T, method string, beyond bool) {
	h := s.newHarness(t)
	if method == http.MethodDelete && h.onDelete() != schemas.OnDeleteDelete {
		t.Skipf("a delete of the type doesn't delete the resource (onDelete %s)", h.onDelete())
	}
	window := s.visibility()
	lag := min(window, awsproxy.CreateLookBudget) / 2
	if beyond {
		lag = awsproxy.CreateLookBudget + time.Second
	}
	h.handler.setLag(lag)
	h.handler.lose("Create", true)
	resp := h.put(s.Properties)
	require.GreaterOrEqual(t, resp.status, http.StatusInternalServerError, resp.raw)
	require.True(t, records.IsFirstCreate(h.record()))
	require.NotNil(t, h.record().Properties.CreateSentAt, "UCP saves when it sent the create")
	resends := s.NewHandler(awsfake.NewCloudControl()).Options().Recovery == native.RecoverByResend

	start := h.clock.elapsed()
	resp = h.send(method)
	waited := h.clock.elapsed() - start
	require.LessOrEqual(t, waited, awsproxy.CreateLookBudget, "the request waits no longer than its budget")
	if beyond {
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		match := waitPattern.FindStringSubmatch(resp.raw)
		require.NotNil(t, match, "the 409 says how long to wait: %s", resp.raw)
		seconds, err := strconv.Atoi(match[1])
		require.NoError(t, err)
		require.Positive(t, seconds)
		require.LessOrEqual(t, time.Duration(seconds)*time.Second, window+records.ClockSkew)
		rec := h.record()
		require.NotNil(t, rec, "UCP keeps the record")
		require.True(t, records.IsFirstCreate(rec), "the record keeps the create")
	} else {
		require.NotRegexp(t, waitPattern, resp.raw, "the request finds the create")
	}
	if !resends {
		require.Equal(t, 1, h.handler.createsReached(), "UCP doesn't send the create again")
	}
	h.finish()

	if method == http.MethodPut {
		// A 409 here only says the create AWS showed still runs, which a fake handler that waits reports.
		h.deployEventually(s.Properties)
		require.Equal(t, 1, h.cc.Count(s.TypeName), "AWS has one resource")
		if !resends {
			require.Equal(t, 1, h.handler.createsReached(), "UCP never sent the create again")
		}
		return
	}
	if resp.status == http.StatusConflict {
		h.removeEventually()
	}
	require.Nil(t, h.record())
	require.Zero(t, h.cc.Count(s.TypeName), "the delete removed the resource AWS showed late")
}

// lateLostCreateRead loses a create that reached AWS, while AWS's reads show it only after a lag that Find and
// Progress don't have, and deploys right after. UCP finds the create, then reads it again until a read shows it, and
// updates it: it never takes the create as deleted outside Radius and sends it again. With a read lag longer than the
// request waits (beyond), the deploy gets 409, and a later one finds the resource.
func (s Suite) lateLostCreateRead(t *testing.T, beyond bool) {
	h := s.newHarness(t)
	lag := min(s.visibility(), awsproxy.CreateLookBudget) / 2
	if beyond {
		lag = awsproxy.CreateLookBudget + time.Second
	}
	h.handler.setReadLag(lag)
	h.handler.lose("Create", true)
	resp := h.put(s.Properties)
	require.GreaterOrEqual(t, resp.status, http.StatusInternalServerError, resp.raw)
	reached := h.handler.createsReached()

	resp = h.put(s.Properties)
	if !beyond {
		require.NotRegexp(t, waitPattern, resp.raw, "the request finds the create")
	}
	if s.NewHandler(awsfake.NewCloudControl()).Options().Recovery != native.RecoverByResend {
		require.Equal(t, reached, h.handler.createsReached(), "UCP doesn't send the create again")
	}
	h.finish()
	h.deployEventually(s.Properties)
	require.Positive(t, h.handler.hiddenLookups(), "AWS hid the create from a read")
	require.Equal(t, 1, h.cc.Count(s.TypeName), "AWS has one resource")
}

// lateDelete deploys, and then AWS answers a DELETE right after as if it had no such resource, as a delete a handler
// sends after a lookup that doesn't show the create yet. UCP doesn't take that as a resource deleted outside Radius:
// within the window it keeps the record, gets 409, and later deletes the resource.
func (s Suite) lateDelete(t *testing.T) {
	h := s.newHarness(t)
	if h.onDelete() != schemas.OnDeleteDelete {
		t.Skipf("a delete of the type doesn't delete the resource (onDelete %s)", h.onDelete())
	}
	h.deploy(s.Properties)
	h.handler.hideFor(time.Hour)

	resp := h.send(http.MethodDelete)
	require.Equal(t, http.StatusConflict, resp.status, resp.raw)
	require.Regexp(t, waitPattern, resp.raw)
	require.NotNil(t, h.record(), "UCP keeps the record")
	require.Equal(t, 1, h.cc.Count(s.TypeName))

	h.handler.setLag(0)
	h.removeEventually()
	require.Nil(t, h.record())
	require.Zero(t, h.cc.Count(s.TypeName))
}

// lostCreateOlderRecord loses a create that reached AWS while AWS shows it late, and clears when UCP sent it from the
// record, as an older UCP saves the record. UCP takes the time the record was last saved as the send time, so method
// right after still finds the create: a DELETE removes the resource from AWS, and a PUT deploys it without making a
// second one.
func (s Suite) lostCreateOlderRecord(t *testing.T, method string) {
	h := s.newHarness(t)
	if method == http.MethodDelete && h.onDelete() != schemas.OnDeleteDelete {
		t.Skipf("a delete of the type doesn't delete the resource (onDelete %s)", h.onDelete())
	}
	h.handler.setLag(min(s.visibility(), awsproxy.CreateLookBudget) / 2)
	h.handler.lose("Create", true)
	resp := h.put(s.Properties)
	require.GreaterOrEqual(t, resp.status, http.StatusInternalServerError, resp.raw)
	h.updateRecord(func(rec *datamodel.AWSResource) { rec.Properties.CreateSentAt = nil })
	reached := h.handler.createsReached()

	resp = h.send(method)
	require.NotRegexp(t, waitPattern, resp.raw, "the request finds the create")
	if s.NewHandler(awsfake.NewCloudControl()).Options().Recovery != native.RecoverByResend {
		require.Equal(t, reached, h.handler.createsReached(), "UCP doesn't send the create again")
	}
	h.finish()
	if method == http.MethodPut {
		h.deployEventually(s.Properties)
		require.Equal(t, 1, h.cc.Count(s.TypeName), "AWS has one resource")
		// The deploy saved the send time, so a read right after that doesn't show the resource isn't taken as a
		// delete outside Radius.
		h.handler.hideReadsFor(min(s.visibility(), awsproxy.CreateLookBudget) / 2)
		h.handler.reset()
		resp = h.put(s.Properties)
		require.NotRegexp(t, waitPattern, resp.raw)
		require.NotContains(t, h.handler.reset(), "Create", "UCP doesn't create the resource again")
		h.finish()
		require.Equal(t, 1, h.cc.Count(s.TypeName), "AWS has one resource")
		return
	}
	if resp.status == http.StatusConflict {
		h.removeEventually()
	}
	require.Nil(t, h.record())
	require.Zero(t, h.cc.Count(s.TypeName), "the delete removed the resource from AWS")
}

// workerFinishesOlderCreate deploys, and clears when UCP sent the create from the record before the worker runs, as
// when an older UCP queued it. The worker saves the time the record was last saved as the send time before it writes
// anything else, and keeps it through a requeue (requeued) and once the create finishes. So a deploy right after, whose
// read doesn't show the resource yet, reads again instead of taking it as deleted outside Radius and creating a second
// one.
func (s Suite) workerFinishesOlderCreate(t *testing.T, requeued bool) {
	h := s.newHarness(t)
	resp := h.put(s.Properties)
	require.Contains(t, []int{http.StatusOK, http.StatusCreated}, resp.status, resp.raw)
	h.updateRecord(func(rec *datamodel.AWSResource) { rec.Properties.CreateSentAt = nil })
	saved := records.LastModified(h.record()).UTC()

	if requeued {
		h.handler.mu.Lock()
		h.handler.progressErr = errLost
		h.handler.mu.Unlock()
		msg, req := h.dequeue()
		result, err := h.run(h.t.Context(), req)
		require.NoError(t, err)
		require.True(t, result.Requeue, "the worker retries a failed read later")
		sent := h.record().Properties.CreateSentAt
		require.NotNil(t, sent, "the worker saves the send time before it requeues")
		require.True(t, saved.Equal(*sent), "the send time is when the older UCP saved the record")
		require.NoError(t, h.queue.FinishMessage(h.t.Context(), msg))
		result, err = h.run(h.t.Context(), req)
		require.NoError(t, err)
		require.Nil(t, result.Error)
	} else {
		h.finish()
	}
	h.requireDeployed()
	sent := h.record().Properties.CreateSentAt
	require.NotNil(t, sent, "the finished create keeps the send time")
	require.True(t, saved.Equal(*sent))

	h.handler.hideReadsFor(min(s.visibility(), awsproxy.CreateLookBudget) / 2)
	h.handler.reset()
	resp = h.put(s.Properties)
	require.NotRegexp(t, waitPattern, resp.raw, "the request reads again until AWS shows the resource")
	require.NotContains(t, h.handler.reset(), "Create", "UCP doesn't create the resource again")
	h.finish()
	require.NotNil(t, h.record(), "UCP keeps the record")
	require.Equal(t, 1, h.cc.Count(s.TypeName), "AWS has one resource")
}

// lostCreateOlderRecordLate is lostCreateOlderRecord with a lag longer than a request waits. The DELETE gets 409 and
// saves the time the record was last saved as the send time, so the window doesn't move: once it passes, a DELETE
// removes the resource, instead of getting 409 again.
func (s Suite) lostCreateOlderRecordLate(t *testing.T) {
	h := s.newHarness(t)
	if h.onDelete() != schemas.OnDeleteDelete {
		t.Skipf("a delete of the type doesn't delete the resource (onDelete %s)", h.onDelete())
	}
	if h.handler.Options().Recovery == native.RecoverByResend {
		t.Skip("the delete sends the create again, which starts a new window")
	}
	h.handler.setLag(awsproxy.CreateLookBudget + time.Second)
	h.handler.lose("Create", true)
	resp := h.put(s.Properties)
	require.GreaterOrEqual(t, resp.status, http.StatusInternalServerError, resp.raw)
	h.updateRecord(func(rec *datamodel.AWSResource) { rec.Properties.CreateSentAt = nil })
	saved := records.LastModified(h.record())

	resp = h.send(http.MethodDelete)
	require.Equal(t, http.StatusConflict, resp.status, resp.raw)
	require.Regexp(t, waitPattern, resp.raw)
	rec := h.record()
	require.NotNil(t, rec, "UCP keeps the record")
	require.NotNil(t, rec.Properties.CreateSentAt)
	require.True(t, saved.Equal(*rec.Properties.CreateSentAt), "the send time is when the older UCP saved the record, so later saves don't move it")

	h.removeEventually()
	require.Nil(t, h.record())
	require.Zero(t, h.cc.Count(s.TypeName), "the delete removed the resource from AWS")
}

// lostCreateOlderRecordOld loses a create that never reached AWS, on a record an older UCP saved longer ago than the
// window. That record is past the window, so a request right after doesn't wait for the lost create, as before: a
// DELETE removes only the record, and a PUT creates one resource.
func (s Suite) lostCreateOlderRecordOld(t *testing.T, method string) {
	h := s.newHarness(t)
	if method == http.MethodDelete && h.onDelete() != schemas.OnDeleteDelete {
		t.Skipf("a delete of the type doesn't delete the resource (onDelete %s)", h.onDelete())
	}
	h.handler.lose("Create", false)
	resp := h.put(s.Properties)
	require.GreaterOrEqual(t, resp.status, http.StatusInternalServerError, resp.raw)
	h.updateRecord(func(rec *datamodel.AWSResource) { rec.Properties.CreateSentAt = nil })
	h.clock.advance(s.visibility() + records.ClockSkew + time.Second)

	start := h.clock.elapsed()
	resp = h.send(method)
	require.NotRegexp(t, waitPattern, resp.raw)
	if h.handler.Options().Recovery != native.RecoverByResend {
		// A create sent again to find the lost one starts a new window, which UCP may wait for.
		require.Zero(t, h.clock.elapsed()-start, "UCP doesn't wait for a record older than the window")
	}
	h.finish()
	if method == http.MethodPut {
		h.deployEventually(s.Properties)
		require.Equal(t, 1, h.cc.Count(s.TypeName), "AWS has one resource")
		return
	}
	if resp.status == http.StatusConflict {
		// A create sent again to find the lost one is still running.
		h.removeEventually()
	}
	require.Nil(t, h.record())
	require.Zero(t, h.cc.Count(s.TypeName))
}

// send sends a PUT of the suite's properties or a DELETE.
func (h *harness) send(method string) response {
	h.t.Helper()
	switch method {
	case http.MethodPut:
		return h.put(h.s.Properties)
	case http.MethodDelete:
		return h.do(awsproxy.NewDeleteAWSResource, http.MethodDelete, h.path(), owner, nil)
	}
	panic(fmt.Sprintf("unknown method %s", method))
}

// updateRecord changes the alias's record in the data store with change.
func (h *harness) updateRecord(change func(rec *datamodel.AWSResource)) {
	h.t.Helper()
	id, err := resources.ParseResource(h.path())
	require.NoError(h.t, err)
	store := records.NewStore(h.db)
	rec, etag, err := store.Get(h.t.Context(), id)
	require.NoError(h.t, err)
	change(rec)
	_, err = store.Save(h.t.Context(), rec, etag)
	require.NoError(h.t, err)
}
