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

package rest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// step is a saved step of an operation, which UCP keeps as the operation's token: an operation to poll, a write to
// send, or an operation to poll and then a write. A token that isn't a step is an operation's name or link.
type step struct {
	// Operation is the cloud's operation to poll.
	Operation string `json:"operation,omitempty"`

	// Then are the writes to send, one at a time, once Operation finishes.
	Then []savedCall `json:"then,omitempty"`

	// Send is the write to send now.
	Send *savedCall `json:"send,omitempty"`

	// Writes is how many writes the operation sent before this step, which tells the request keys of writes apart.
	Writes int `json:"writes,omitempty"`

	// Failure is why an earlier write failed, while the writes that are sent anyway are still to go. The operation
	// reports it once they are done.
	Failure *cloudresource.Failure `json:"failure,omitempty"`
}

// savedCall is a call a step keeps. It never holds write-only values, because UCP saves steps on its records.
type savedCall struct {
	Method string     `json:"method"`
	Path   string     `json:"path"`
	Query  url.Values `json:"query,omitempty"`
	Body   any        `json:"body,omitempty"`

	// SendBack are fields of the body the call repeats from the resource as it is when the call is sent, by the
	// resource's field, a dotted path.
	SendBack map[string]string `json:"sendBack,omitempty"`

	// Always is true when the call is sent even after an earlier one failed.
	Always bool `json:"always,omitempty"`

	// NoKey is true when the call takes no idempotency key.
	NoKey bool `json:"noKey,omitempty"`
}

func (s *savedCall) call(host string) call {
	query := url.Values{}
	for k, v := range s.Query {
		query[k] = append([]string{}, v...)
	}
	return call{method: s.Method, host: host, path: s.Path, query: query, body: s.Body}
}

// next returns the step to take now: poll the operation, or send the next write when there is none.
func (s step) next() step {
	if s.Operation == "" {
		return s.sendNext()
	}
	return s
}

// sendNext returns the step that sends the first of the writes that are left.
func (s step) sendNext() step {
	return step{Send: &s.Then[0], Then: s.Then[1:], Writes: s.Writes, Failure: s.Failure}
}

// failed returns the progress of an operation whose write failed: the writes that are always sent come next, and the
// failure is reported after them. The first failure is the one that counts.
func (s step) failed(failure *cloudresource.Failure) cloudresource.Progress {
	if s.Failure != nil {
		failure = s.Failure
	}
	always := []savedCall{}
	for _, c := range s.Then {
		if c.Always {
			always = append(always, c)
		}
	}
	if len(always) == 0 {
		return cloudresource.Progress{Done: true, Failure: failure}
	}
	next := step{Then: always, Writes: s.Writes + 1, Failure: failure}.sendNext()
	return cloudresource.Progress{Next: next.encode(), State: "a write failed", Waiting: "the writes that follow it"}
}

func (s step) encode() string {
	data, _ := json.Marshal(s)
	return string(data)
}

// parseStep reads a token. A token that isn't a step's JSON is an operation to poll.
func parseStep(token string) (step, error) {
	if !strings.HasPrefix(token, "{") {
		return step{Operation: token}, nil
	}
	s := step{}
	if err := json.Unmarshal([]byte(token), &s); err != nil {
		return step{}, fmt.Errorf("the operation's saved step isn't one this plugin wrote: %w", err)
	}
	return s, nil
}

// requestKey returns the idempotency key of an operation's write: the operation's key for its first write, and a
// key derived from it for each later one, the same on every attempt.
func requestKey(base string, writes int) string {
	if base == "" || writes == 0 {
		return base
	}
	parent, err := uuid.Parse(base)
	if err != nil {
		parent = uuid.NewSHA1(uuid.Nil, []byte(base))
	}
	return uuid.NewSHA1(parent, []byte(fmt.Sprintf("write-%d", writes))).String()
}

// withKey sets the call's idempotency key, when the API takes one.
func (h *Handler) withKey(c call, key string) call {
	if param := h.api().RequestIDParam; param != "" && key != "" {
		if c.query == nil {
			c.query = url.Values{}
		}
		c.query.Set(param, key)
	}
	return c
}

// errBusy is a write the cloud kept refusing because another operation on the resource was in progress.
type errBusy struct{ err error }

func (e *errBusy) Error() string { return e.err.Error() }
func (e *errBusy) Unwrap() error { return e.err }

// busyWait is how long the handler first waits before it sends a busy call again. It doubles up to busyWaitMax.
var (
	busyWait    = time.Second
	busyWaitMax = 10 * time.Second
)

// send sends a write, and while the cloud answers that another operation is in progress, sends it again with the
// same key until little of the call's deadline is left. Then it returns *errBusy.
func (h *Handler) send(ctx context.Context, c call, out any) error {
	wait := busyWait
	for {
		err := h.client.do(ctx, c, out)
		if !h.isBusy(err) {
			return err
		}
		deadline, ok := ctx.Deadline()
		if !ok {
			deadline = time.Now().Add(30 * time.Second)
		}
		if time.Until(deadline) < wait+5*time.Second {
			return &errBusy{err: err}
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return &errBusy{err: err}
		case <-timer.C:
		}
		wait = min(wait*2, busyWaitMax)
	}
}

// isBusy reports whether err is one of the api block's busy errors.
func (h *Handler) isBusy(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	for _, b := range h.api().Busy {
		if b.Status != apiErr.StatusCode {
			continue
		}
		if b.Reason == "" || strings.EqualFold(b.Reason, apiErr.Reason) || strings.EqualFold(b.Reason, apiErr.Status) || strings.Contains(strings.ToLower(apiErr.Message), strings.ToLower(b.Reason)) {
			return true
		}
	}
	return false
}

// busyNotReady is what a start call returns when the cloud stayed busy.
func (h *Handler) busyNotReady() error {
	return &cloudresource.NotReady{Reason: fmt.Sprintf("%s is busy with another operation on the resource. Deploy again when it finishes", h.client.cloud())}
}

// progressStep takes a saved step: it polls the step's operation, or sends its write, and returns the progress with
// the next step. done is true when the operation's calls are all made, and the resource's state decides the rest.
func (h *Handler) progressStep(ctx context.Context, request cloudresource.ProgressRequest, s step) (progress cloudresource.Progress, identifier string, done bool, err error) {
	if s.Send != nil {
		c := s.Send.call(h.host(h.valuesOf(request.Scope, request.Identifier, nil)))
		if !s.Send.NoKey {
			c = h.withKey(c, requestKey(request.RequestKey, s.Writes))
		}
		if len(s.Send.SendBack) > 0 {
			current, err := h.Read(ctx, request.Scope, request.Identifier)
			if err != nil {
				return cloudresource.Progress{}, "", false, err
			}
			if err := h.sendBack(&c, s.Send.SendBack, current); err != nil {
				return cloudresource.Progress{}, "", false, err
			}
		}
		response := map[string]any{}
		err := h.send(ctx, c, &response)
		var busy *errBusy
		switch {
		case errors.As(err, &busy):
			return cloudresource.Progress{State: "busy with another operation", Waiting: "the cloud to take the next write"}, "", false, nil
		case err != nil:
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound && c.method == http.MethodDelete && request.Operation == cloudresource.OperationDelete {
				// It was sent before, and a read still showed the resource then.
				return cloudresource.Progress{}, "", true, nil
			}
			if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 {
				// An earlier write of the operation applied, so the operation applied part of the change.
				return s.failed(&cloudresource.Failure{Message: h.client.cloud() + " returned " + apiErr.Error(), ClientError: apiErr.StatusCode != http.StatusConflict, Conflict: apiErr.StatusCode == http.StatusConflict, Outcome: cloudresource.OutcomePartial}), "", false, nil
			}
			return cloudresource.Progress{}, "", false, err
		}
		if h.api().Operation == OperationLongRunning {
			_, token, failure := h.longRunningStarted(response)
			if failure != nil {
				failure.Outcome = cloudresource.OutcomePartial
				return s.failed(failure), "", false, nil
			}
			if token != "" {
				return cloudresource.Progress{Next: step{Operation: token, Then: s.Then, Writes: s.Writes + 1, Failure: s.Failure}.encode(), State: "sent", Waiting: "done"}, "", false, nil
			}
		}
		if len(s.Then) > 0 {
			next := step{Then: s.Then, Writes: s.Writes + 1, Failure: s.Failure}.sendNext()
			return cloudresource.Progress{Next: next.encode(), State: "sent", Waiting: "the next write"}, "", false, nil
		}
		if s.Failure != nil {
			return s.failed(s.Failure), "", false, nil
		}
		return cloudresource.Progress{}, "", true, nil
	}

	request.Token = s.Operation
	progress, err = h.pollLongRunning(ctx, request)
	switch {
	case errors.Is(err, errOperationGone):
		// The cloud no longer says how the operation went, so the resource does.
	case err == nil && progress.Failure != nil:
		if s.Writes > 0 && progress.Failure.Outcome == cloudresource.OutcomeRejected {
			// The cloud rejected this write, but an earlier one applied.
			progress.Failure.Outcome = cloudresource.OutcomePartial
		}
		return s.failed(progress.Failure), "", false, nil
	case err != nil || !progress.Done:
		return progress, "", false, err
	}
	if len(s.Then) > 0 {
		return cloudresource.Progress{Next: s.sendNext().encode(), State: "the last write finished", Waiting: "the next write"}, "", false, nil
	}
	if s.Failure != nil {
		return s.failed(s.Failure), "", false, nil
	}
	return progress, progress.Identifier, true, nil
}
