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

package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// Runtime slots. A body the deployment engine reports may carry values it
// takes, while it runs, from the output of an earlier write at the same
// level of the deployment: each is a slot of the approved body, naming the
// write's target and the output it reads. UCP observes that write's
// responses: when the write's callback operation succeeds, it pins on the
// operation the digest of the value at each output a slot of the record
// reads, from the response the engine consumed: the write's own response when
// it succeeds synchronously, or the first 200 read of its resource after an
// asynchronous write succeeds. Later reads change nothing. A body with slots
// matches its approval only when each slot carries the value whose digest UCP
// pinned. UCP keeps digests only, never values.

// outputEvidence returns the digest UCP recorded for output on the latest
// callback operation of the record for a PUT of source. ok is false when that
// operation has not succeeded or has no digest for output.
type outputEvidence func(ctx context.Context, source, output string) (digest string, ok bool, err error)

// sourceBinding returns the route binding of a PUT of source, whose ResourceID
// and Action name its callback operations; see callbackOperationID.
func sourceBinding(catalog *authorization.Catalog, source string) (model.OperationApproval, error) {
	checks, err := mapRoute(catalog, Route{Method: http.MethodPut, Path: (&url.URL{Path: source}).EscapedPath()})
	if err != nil {
		return model.OperationApproval{}, err
	}
	if len(checks) != 1 {
		return model.OperationApproval{}, fmt.Errorf("slot source %q maps to %d checks", source, len(checks))
	}
	return model.OperationApproval{ResourceID: strings.ToLower(checks[0].Target), Action: checks[0].Permission}, nil
}

// latestCallbackOperation returns recordID's latest callback operation for
// binding's route, or nil when it has none.
func latestCallbackOperation(ctx context.Context, store interface {
	GetOperation(context.Context, string, string) (*model.OperationRead, error)
}, recordID string, binding model.OperationApproval) (*model.OperationRead, error) {
	var latest *model.OperationRead
	for n := range maxCallbackOperations {
		read, err := store.GetOperation(ctx, recordID, callbackOperationID(recordID, binding, n))
		if errors.Is(err, &database.ErrNotFound{}) {
			return latest, nil
		}
		if err != nil {
			return nil, err
		}
		latest = read
	}
	return latest, nil
}

// evidenceFor returns the outputEvidence of recordID's callback operations.
func evidenceFor(store recordStore, catalog *authorization.Catalog, recordID string) outputEvidence {
	return func(ctx context.Context, source, output string) (string, bool, error) {
		binding, err := sourceBinding(catalog, source)
		if err != nil {
			return "", false, err
		}
		read, err := latestCallbackOperation(ctx, store, recordID, binding)
		if err != nil || read == nil || read.Operation.Status != model.OperationSucceeded {
			return "", false, err
		}
		for _, o := range read.Operation.Outputs {
			if o.Output == output {
				return o.Digest, o.Digest != "", nil
			}
		}
		return "", false, nil
	}
}

// slotEvidenceError denies a body whose value at a runtime slot is missing, or
// whose source output UCP has no evidence for here, or whose digest differs
// from that evidence. It names only the slot's path, which the deployment
// engine reported, never a value or digest, so ErrorResponse shows it.
type slotEvidenceError struct {
	Path string
}

func (e *slotEvidenceError) Error() string {
	return fmt.Sprintf("runtime slot %q evidence missing or mismatched", e.Path)
}

// checkSlots reports whether each slot of approved carries, in body, a value
// whose digest is the evidence recorded for its source and output. A missing
// value, which differs from JSON null, or missing evidence is a mismatch.
func checkSlots(ctx context.Context, approved model.ApprovedBody, body []byte, evidence outputEvidence) error {
	if len(approved.Slots) == 0 {
		return nil
	}
	if evidence == nil {
		return &slotEvidenceError{Path: approved.Slots[0].Path}
	}
	for _, slot := range approved.Slots {
		got, ok, err := preflight.ValueDigest(body, slot.Path)
		if err != nil || !ok {
			return &slotEvidenceError{Path: slot.Path}
		}
		want, ok, err := evidence(ctx, slot.Source, slot.Output)
		if err != nil {
			return fmt.Errorf("read runtime slot evidence: %w", err)
		}
		if !ok || got != want {
			return &slotEvidenceError{Path: slot.Path}
		}
	}
	return nil
}

// slotOutputs returns the sorted distinct outputs that slots of bodies read
// from target.
func slotOutputs(bodies []model.ApprovedBody, target string) []string {
	var outputs []string
	for _, body := range bodies {
		for _, slot := range body.Slots {
			if model.SameID(slot.Source, target) {
				outputs = append(outputs, slot.Output)
			}
		}
	}
	slices.Sort(outputs)
	return slices.Compact(outputs)
}

// responseOutputs returns, for each of outputs, the digest of the value at it
// in resp's JSON body, or an empty digest when the body has no value there.
// resp's body still reads in full, as bodyStatus leaves it. Every digest is
// empty when the body cannot be read whole within model.MaxRoutedBodyBytes or
// is not JSON, so the response still pins the outputs, as missing.
func responseOutputs(ctx context.Context, resp *http.Response, outputs []string) []model.OutputDigest {
	digests := make([]model.OutputDigest, len(outputs))
	for i, output := range outputs {
		digests[i] = model.OutputDigest{Output: output}
	}
	if resp == nil || resp.Body == nil || resp.Body == http.NoBody {
		return digests
	}
	raw := resp.Body
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	body, err := io.ReadAll(io.LimitReader(raw, model.MaxRoutedBodyBytes+1))
	expired := !stop()
	resp.Body = readCloser{Reader: io.MultiReader(bytes.NewReader(body), raw), Closer: raw}
	if err != nil || expired || int64(len(body)) > model.MaxRoutedBodyBytes {
		return digests
	}
	for i, output := range outputs {
		if digest, ok, err := preflight.ValueDigest(body, output); err == nil && ok {
			digests[i].Digest = digest
		}
	}
	return digests
}

// writeFinalizer returns the finalizer of recordID's callback operation opID
// for a write, whose response outcome derives. When slots read outputs of
// the write, a response that ends the operation as succeeded also pins their
// digests, before the operation succeeds, so no read can pin them first. An
// asynchronous write's outputs come from the first read of its resource after
// it succeeds; see readOutputs.
func (r *Runtime) writeFinalizer(recordID, opID string, outputs []string, outcome func(context.Context, *http.Response, error) (model.OperationStatus, []string)) callbackFinalizer {
	finish := r.finalizer(recordID, opID, outcome)
	if len(outputs) == 0 {
		return finish
	}
	return func(ctx context.Context, resp *http.Response, err error) {
		if status, paths := outcome(ctx, resp, err); status == model.OperationSucceeded && len(paths) == 0 {
			r.recordOutputs(ctx, recordID, opID, responseOutputs(ctx, resp, outputs))
		}
		finish(ctx, resp, err)
	}
}

// readOutputs returns the finalizer of a read of recordID's write target that
// slots read outputs from. The first 200 read after the target's latest
// callback operation succeeded pins the digests of the outputs on that
// operation, unless its own response already pinned them. A value the engine
// reads before its write completes is never evidence, and a later read never
// replaces the evidence.
func (r *Runtime) readOutputs(recordID string, binding model.OperationApproval, outputs []string) callbackFinalizer {
	return func(ctx context.Context, resp *http.Response, err error) {
		if err != nil || resp == nil || resp.StatusCode != http.StatusOK {
			return
		}
		read, lerr := latestCallbackOperation(ctx, r.options.Store, recordID, binding)
		if lerr != nil || read == nil || read.Operation.Status != model.OperationSucceeded || len(read.Operation.Outputs) > 0 {
			return
		}
		r.recordOutputs(ctx, recordID, read.Operation.ID, responseOutputs(ctx, resp, outputs))
	}
}

// recordOutputs saves digests on recordID's callback operation opID, logging
// a failure: without its evidence a dependent body fails closed.
func (r *Runtime) recordOutputs(ctx context.Context, recordID, opID string, digests []model.OutputDigest) {
	if len(digests) == 0 {
		return
	}
	if err := r.options.Store.recordCallbackOutputs(ctx, recordID, opID, digests); err != nil {
		ucplog.FromContextOrDiscard(ctx).Error(err, "Failed to record a callback operation's outputs",
			"recordId", recordID, "operationId", opID)
	}
}

// recordCallbackOutputs pins digests as the outputs of recordID's callback
// operation opID. An operation pins its outputs once: one that already has
// outputs, or that failed or was cancelled, keeps what it has.
func (s *Store) recordCallbackOutputs(ctx context.Context, recordID, opID string, digests []model.OutputDigest) error {
	outputs := slices.Clone(digests)
	slices.SortFunc(outputs, func(a, b model.OutputDigest) int { return strings.Compare(a.Output, b.Output) })
	if len(outputs) > model.MaxBodySlots {
		return fmt.Errorf("execution operation %s has more than %d outputs", opID, model.MaxBodySlots)
	}
	for range cancelAttempts {
		read, err := s.GetOperation(ctx, recordID, opID)
		if err != nil {
			return err
		}
		op := read.Operation
		if len(op.Outputs) > 0 || op.Status == model.OperationFailed || op.Status == model.OperationCancelled {
			return nil
		}
		op.Outputs = outputs
		_, err = s.saveOperation(ctx, read)
		if !errors.Is(err, &database.ErrConcurrency{}) {
			return err
		}
	}
	return fmt.Errorf("record execution operation %s outputs: %w", opID, &database.ErrConcurrency{})
}
