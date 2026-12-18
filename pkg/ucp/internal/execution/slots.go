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
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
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
// takes, while it runs, from the output of an earlier operation the body's
// work depends on. A whole-value slot carries one output's value; a combined
// slot carries the string the engine renders from approved literal text and
// outputs. An output is public, from a write's resource representation or an
// existing resource's read, or secret, from the response of a list action.
//
// UCP pins evidence of each output a slot reads, once, on a callback
// operation, from the response the engine consumed:
//
//   - a write's outputs from its own successful synchronous response, or the
//     first 200 read of its resource after an asynchronous write succeeds;
//   - an existing resource's outputs from the first 200 response to a planned
//     read of it while the record is active, on a document of the record's
//     own, since a read creates no operation (see readOutputs);
//   - a Radius list action's outputs from its first 200 response;
//   - a nested deployment's listOutputsWithSecureValues outputs from the first
//     200 response after the deployment succeeded, on its latest operation.
//
// Later responses change nothing. Evidence is the digest of the output's
// canonical JSON value and, for each render mode a combined slot reads it
// with (see model.RenderFormat), the digest and UTF-8 length of its rendering
// in the response's key order. UCP keeps no value. Secret digests are HMACs
// under the per-installation slot key, held outside the execution store (see
// slotMAC), so the store holds no unkeyed digest of a secret. Without the key
// UCP pins no secret evidence and every slot that reads a secret fails
// closed; a new key invalidates evidence pinned under the old one.
//
// A body matches its approval only when each whole-value slot carries the
// value its evidence names, and each combined slot's string, split at the
// approved literals and recorded rendering lengths, has each output's
// rendering where its part is.

// MinSlotKeyBytes is the shortest slot key UCP uses; a shorter key is
// treated as missing.
const MinSlotKeyBytes = 32

// slotMACDomain separates slot evidence HMACs from any other use of the key.
const slotMACDomain = "radius-ucp-runtime-slot/v1"

// slotValueKind is the kind of a digest of an output's canonical JSON value;
// renderedKind returns the kind of a digest of its rendering in a mode.
const slotValueKind = "value"

func renderedKind(render string) string { return "rendered:" + render }

// slotMAC returns the keyed digest of value, the canonical JSON (kind
// slotValueKind) or rendering (see renderedKind) of the output at output
// pinned on recordID's callback operation opID. Each input is length
// prefixed, so a digest from one record, operation, output or kind never
// matches another.
func slotMAC(key []byte, recordID, opID, output, kind string, value []byte) string {
	mac := hmac.New(sha256.New, key)
	for _, field := range [][]byte{[]byte(slotMACDomain), []byte(recordID), []byte(opID), []byte(output), []byte(kind), value} {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(field)))
		mac.Write(size[:])
		mac.Write(field)
	}
	return "hmac-sha256:" + hex.EncodeToString(mac.Sum(nil))
}

// publicDigest returns the digest of an output's canonical JSON value or
// rendering: "sha256:<hex>", as preflight.Digest computes for a value.
func publicDigest(_, value []byte) string {
	sum := sha256.Sum256(value)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// usableSlotKey returns key, or nil when it is too short to use.
func usableSlotKey(key []byte) []byte {
	if len(key) < MinSlotKeyBytes {
		return nil
	}
	return key
}

// slotEvidence is the evidence UCP pinned for one output, and seal, which
// digests a candidate value or rendering of it the same way.
type slotEvidence struct {
	digest model.OutputDigest
	seal   func(kind, value []byte) string
}

// matchValue reports whether canonical is the output's pinned value.
func (e slotEvidence) matchValue(canonical []byte) bool {
	return e.digest.Digest != "" && hmac.Equal([]byte(e.seal([]byte(slotValueKind), canonical)), []byte(e.digest.Digest))
}

// rendering returns the output's pinned rendering in render mode.
func (e slotEvidence) rendering(render string) (model.RenderedDigest, bool) {
	r, ok := e.digest.Rendering(render)
	return r, ok && r.Digest != "" && r.Length >= 0
}

// matchRendered reports whether text is r, the output's pinned rendering in
// render mode.
func (e slotEvidence) matchRendered(render string, r model.RenderedDigest, text string) bool {
	return len(text) == r.Length && hmac.Equal([]byte(e.seal([]byte(renderedKind(render)), []byte(text))), []byte(r.Digest))
}

// outputEvidence returns the evidence UCP pinned for ref. ok is false when
// the operation that pins it has not succeeded or has no evidence for ref.
type outputEvidence func(ctx context.Context, ref model.SlotRef) (evidence slotEvidence, ok bool, err error)

// sourceBinding returns the route binding of a PUT of source, whose ResourceID
// and Action name its callback operations; see callbackOperationID.
func sourceBinding(catalog *authorization.Catalog, source string) (model.OperationApproval, error) {
	return routeBinding(catalog, http.MethodPut, source)
}

// refBinding returns the route binding of the callback operations that pin
// ref's evidence: a POST of a Radius list action, or else a PUT of ref's
// source, including the nested deployment of listOutputsWithSecureValues.
func refBinding(catalog *authorization.Catalog, ref model.SlotRef) (model.OperationApproval, error) {
	if ref.Secret() && !strings.EqualFold(ref.Action, model.ListOutputsWithSecureValues) {
		return routeBinding(catalog, http.MethodPost, ref.Source+"/"+ref.Action)
	}
	return sourceBinding(catalog, ref.Source)
}

func routeBinding(catalog *authorization.Catalog, method, path string) (model.OperationApproval, error) {
	checks, err := mapRoute(catalog, Route{Method: method, Path: (&url.URL{Path: path}).EscapedPath()})
	if err != nil {
		return model.OperationApproval{}, err
	}
	if len(checks) != 1 {
		return model.OperationApproval{}, fmt.Errorf("slot source %q maps to %d checks", path, len(checks))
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

// evidenceFor returns the outputEvidence of recordID's callback operations,
// and of its reads of existing resources (see readOutputs). key is the slot
// key; without it no secret output has evidence.
func evidenceFor(store recordStore, catalog *authorization.Catalog, key []byte, recordID string) outputEvidence {
	key = usableSlotKey(key)
	return func(ctx context.Context, ref model.SlotRef) (slotEvidence, bool, error) {
		if ref.Secret() && key == nil {
			return slotEvidence{}, false, nil
		}
		if ref.Read() {
			pinned, err := store.readEvidence(ctx, recordID, ref.Source)
			if err != nil {
				return slotEvidence{}, false, err
			}
			return lookupEvidence(pinned, ref.Output, publicDigest)
		}
		binding, err := refBinding(catalog, ref)
		if err != nil {
			return slotEvidence{}, false, err
		}
		read, err := latestCallbackOperation(ctx, store, recordID, binding)
		if err != nil || read == nil || read.Operation.Status != model.OperationSucceeded {
			return slotEvidence{}, false, err
		}
		if ref.Secret() {
			return lookupEvidence(read.Operation.SecretOutputs, ref.Output, secretSeal(key, recordID, read.Operation.ID, ref.Output))
		}
		return lookupEvidence(read.Operation.Outputs, ref.Output, publicDigest)
	}
}

// lookupEvidence returns the evidence of output among pinned, sealed with
// seal. ok is false when pinned has no digest of it.
func lookupEvidence(pinned []model.OutputDigest, output string, seal func(kind, value []byte) string) (slotEvidence, bool, error) {
	for _, o := range pinned {
		if o.Output == output {
			return slotEvidence{digest: o, seal: seal}, o.Digest != "", nil
		}
	}
	return slotEvidence{}, false, nil
}

// secretSeal returns the seal of a secret output at output pinned on
// recordID's callback operation opID.
func secretSeal(key []byte, recordID, opID, output string) func(kind, value []byte) string {
	return func(kind, value []byte) string {
		return slotMAC(key, recordID, opID, output, string(kind), value)
	}
}

// slotEvidenceError denies a body whose value at a runtime slot is missing, or
// whose source output UCP has no evidence for here, or that differs from that
// evidence. It names only the slot's path, which the deployment engine
// reported, never a value, digest or length, so ErrorResponse shows it.
type slotEvidenceError struct {
	Path string
}

func (e *slotEvidenceError) Error() string {
	return fmt.Sprintf("runtime slot %q evidence missing or mismatched", e.Path)
}

// checkSlots reports whether each slot of approved carries, in body, a value
// that matches the evidence of the outputs it reads. A missing value, which
// differs from JSON null, or missing evidence is a mismatch.
func checkSlots(ctx context.Context, approved model.ApprovedBody, body []byte, evidence outputEvidence) error {
	if len(approved.Slots) == 0 {
		return nil
	}
	if evidence == nil {
		return &slotEvidenceError{Path: approved.Slots[0].Path}
	}
	values, err := preflight.SlotValues(body, slotPaths(approved.Slots))
	if err != nil {
		return &slotEvidenceError{Path: approved.Slots[0].Path}
	}
	for i, slot := range approved.Slots {
		ok, err := checkSlot(ctx, slot, values[i], evidence)
		if err != nil {
			return fmt.Errorf("read runtime slot evidence: %w", err)
		}
		if !ok {
			return &slotEvidenceError{Path: slot.Path}
		}
	}
	return nil
}

// checkSlot reports whether value, the value at slot's path, matches the
// evidence of the outputs slot reads. A combined slot's value must be a JSON
// string. It is split deterministically: each text part must appear where
// it is, and each output part takes the recorded length of its rendering,
// which must then match. The parts must cover the whole string.
func checkSlot(ctx context.Context, slot model.BodySlot, value *preflight.SlotValue, evidence outputEvidence) (bool, error) {
	if value == nil {
		return false, nil
	}
	if slot.Parts == nil {
		e, ok, err := evidence(ctx, slot.Refs()[0])
		return ok && e.matchValue(value.Canonical), err
	}
	if arrays, err := arrayMode(ctx, slot, evidence); err != nil || arrays {
		if err != nil || value.Items == nil {
			return false, err
		}
		return checkArrays(ctx, slot, value.Items, evidence)
	}
	if !value.String {
		return false, nil
	}
	text, cursor := value.Text, 0
	for _, part := range slot.Parts {
		if !part.Ref() {
			if !strings.HasPrefix(text[cursor:], part.Text) {
				return false, nil
			}
			cursor += len(part.Text)
			continue
		}
		e, ok, err := evidence(ctx, part.SlotRef())
		if err != nil || !ok {
			return false, err
		}
		r, ok := e.rendering(slot.Render)
		if !ok {
			return false, nil
		}
		end := cursor + r.Length
		if end > len(text) || !e.matchRendered(slot.Render, r, text[cursor:end]) {
			return false, nil
		}
		cursor = end
	}
	return cursor == len(text), nil
}

// arrayMode reports whether slot joins arrays: its render mode is concat, it
// has no text part, and the evidence of its first output is an array.
func arrayMode(ctx context.Context, slot model.BodySlot, evidence outputEvidence) (bool, error) {
	if slot.Render != model.RenderConcat || slices.ContainsFunc(slot.Parts, func(p model.SlotPart) bool { return !p.Ref() }) {
		return false, nil
	}
	e, ok, err := evidence(ctx, slot.Parts[0].SlotRef())
	return ok && e.digest.ArrayLength != nil, err
}

// checkArrays reports whether items, the items of the array at slot's path,
// are the arrays of slot's outputs joined in order: each output's evidence
// must be an array, and the next items, as many as its recorded length, must
// be its value.
func checkArrays(ctx context.Context, slot model.BodySlot, items [][]byte, evidence outputEvidence) (bool, error) {
	cursor := 0
	for _, part := range slot.Parts {
		e, ok, err := evidence(ctx, part.SlotRef())
		if err != nil || !ok || e.digest.ArrayLength == nil {
			return false, err
		}
		end := cursor + *e.digest.ArrayLength
		if *e.digest.ArrayLength < 0 || end > len(items) || !e.matchValue(preflight.CanonicalArray(items[cursor:end])) {
			return false, nil
		}
		cursor = end
	}
	return cursor == len(items), nil
}

// slotOutput is an output slots read and the render modes combined slots
// read it with, sorted.
type slotOutput struct {
	Output  string
	Renders []string
}

// slotOutputs returns the outputs, sorted and distinct, that slots of bodies
// read from the resource target that the approval writes.
func slotOutputs(bodies []model.ApprovedBody, target string) []slotOutput {
	return bodyOutputs(bodies, func(ref model.SlotRef) bool {
		return !ref.Secret() && !ref.Read() && model.SameID(ref.Source, target)
	})
}

// secretSlotOutputs returns the secret outputs, sorted and distinct, that
// slots of bodies read from the response of a POST of target.
func secretSlotOutputs(bodies []model.ApprovedBody, target string) []slotOutput {
	return bodyOutputs(bodies, func(ref model.SlotRef) bool { return ref.Secret() && model.SameID(ref.Source+"/"+ref.Action, target) })
}

func bodyOutputs(bodies []model.ApprovedBody, match func(model.SlotRef) bool) []slotOutput {
	renders := map[string][]string{}
	for _, body := range bodies {
		for _, slot := range body.Slots {
			for _, ref := range slot.Refs() {
				if !match(ref) {
					continue
				}
				modes := renders[ref.Output]
				if slot.Parts != nil {
					modes = append(modes, slot.Render)
				}
				renders[ref.Output] = modes
			}
		}
	}
	outputs := make([]slotOutput, 0, len(renders))
	for output, modes := range renders {
		slices.Sort(modes)
		outputs = append(outputs, slotOutput{Output: output, Renders: slices.Compact(modes)})
	}
	slices.SortFunc(outputs, func(a, b slotOutput) int { return strings.Compare(a.Output, b.Output) })
	return outputs
}

// responseBody returns resp's JSON body, leaving resp's body to read in full
// as bodyStatus leaves it. ok is false when the body cannot be read whole
// within model.MaxRoutedBodyBytes.
func responseBody(ctx context.Context, resp *http.Response) ([]byte, bool) {
	if resp == nil || resp.Body == nil || resp.Body == http.NoBody {
		return nil, false
	}
	raw := resp.Body
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	body, err := io.ReadAll(io.LimitReader(raw, model.MaxRoutedBodyBytes+1))
	expired := !stop()
	resp.Body = readCloser{Reader: io.MultiReader(bytes.NewReader(body), raw), Closer: raw}
	if err != nil || expired || int64(len(body)) > model.MaxRoutedBodyBytes {
		return nil, false
	}
	return body, true
}

// outputDigests returns, for each of outputs, the evidence of the value at it
// in body, sealed with seal: its value and its rendering in each mode it
// needs that the value renders in. The evidence is empty when body is not
// JSON or has no value there, so it pins the output as missing.
func outputDigests(body []byte, outputs []slotOutput, seal func(output string) func(kind, value []byte) string) []model.OutputDigest {
	digests := make([]model.OutputDigest, len(outputs))
	paths := make([]string, len(outputs))
	for i, o := range outputs {
		paths[i] = o.Output
	}
	values, err := preflight.SlotValues(body, paths)
	for i, o := range outputs {
		digests[i] = model.OutputDigest{Output: o.Output}
		if err != nil || values[i] == nil {
			continue
		}
		sealOutput := seal(o.Output)
		digests[i].Digest = sealOutput([]byte(slotValueKind), values[i].Canonical)
		if values[i].Items != nil && slices.Contains(o.Renders, model.RenderConcat) {
			digests[i].ArrayLength = new(len(values[i].Items))
		}
		for _, render := range o.Renders {
			if text, ok := values[i].Renderings[render]; ok {
				digests[i].Renderings = append(digests[i].Renderings, model.RenderedDigest{
					Render: render, Digest: sealOutput([]byte(renderedKind(render)), []byte(text)), Length: len(text),
				})
			}
		}
	}
	return digests
}

// responseOutputs returns the public evidence of outputs in resp's body; see
// outputDigests and responseBody.
func responseOutputs(ctx context.Context, resp *http.Response, outputs []slotOutput) []model.OutputDigest {
	body, _ := responseBody(ctx, resp)
	return outputDigests(body, outputs, func(string) func(kind, value []byte) string { return publicDigest })
}

// writeFinalizer returns the finalizer of recordID's callback operation opID
// for a write or Radius list action, whose response outcome derives. When
// slots read public outputs of the write, a response that ends the operation
// as succeeded also pins their evidence, before the operation succeeds, so
// no read can pin it first. An asynchronous write's outputs come from the
// first read of its resource after it succeeds; see readOutputs. When slots
// read secret outputs of the action, a 200 response that ends the operation
// as succeeded pins their keyed evidence the same way.
func (r *Runtime) writeFinalizer(recordID, opID string, outputs, secrets []slotOutput, outcome func(context.Context, *http.Response, error) (model.OperationStatus, []string)) callbackFinalizer {
	finish := r.finalizer(recordID, opID, outcome)
	if len(outputs) == 0 && len(secrets) == 0 {
		return finish
	}
	return func(ctx context.Context, resp *http.Response, err error) {
		if status, paths := outcome(ctx, resp, err); status == model.OperationSucceeded && len(paths) == 0 {
			if len(outputs) > 0 {
				r.recordOutputs(ctx, recordID, opID, false, responseOutputs(ctx, resp, outputs))
			}
			if len(secrets) > 0 && resp != nil && resp.StatusCode == http.StatusOK {
				r.recordSecretOutputs(ctx, resp, recordID, opID, secrets)
			}
		}
		finish(ctx, resp, err)
	}
}

// readOutputs returns the finalizer of a read of recordID's write target that
// slots read outputs from. The first 200 read after the target's latest
// callback operation succeeded pins the evidence of the outputs on that
// operation, unless its own response already pinned them. A value the engine
// reads before its write completes is never evidence, and a later read never
// replaces the evidence. With secret, the read is the nested deployment's
// listOutputsWithSecureValues and pins keyed evidence of secret outputs.
func (r *Runtime) readOutputs(recordID string, binding model.OperationApproval, outputs []slotOutput, secret bool) callbackFinalizer {
	return func(ctx context.Context, resp *http.Response, err error) {
		if err != nil || resp == nil || resp.StatusCode != http.StatusOK {
			return
		}
		read, lerr := latestCallbackOperation(ctx, r.options.Store, recordID, binding)
		if lerr != nil || read == nil || read.Operation.Status != model.OperationSucceeded {
			return
		}
		if secret {
			if len(read.Operation.SecretOutputs) == 0 {
				r.recordSecretOutputs(ctx, resp, recordID, read.Operation.ID, outputs)
			}
			return
		}
		if len(read.Operation.Outputs) == 0 {
			r.recordOutputs(ctx, recordID, read.Operation.ID, false, responseOutputs(ctx, resp, outputs))
		}
	}
}

// recordSecretOutputs pins the keyed evidence of outputs in resp on
// recordID's callback operation opID. Without a slot key it pins nothing, so
// every slot that reads them fails closed.
func (r *Runtime) recordSecretOutputs(ctx context.Context, resp *http.Response, recordID, opID string, outputs []slotOutput) {
	key := usableSlotKey(r.options.SlotKey)
	if key == nil {
		ucplog.FromContextOrDiscard(ctx).Error(ErrSlotKeyUnavailable, "Runtime slots that read secret outputs will be denied",
			"recordId", recordID, "operationId", opID)
		return
	}
	body, _ := responseBody(ctx, resp)
	r.recordOutputs(ctx, recordID, opID, true, outputDigests(body, outputs, func(output string) func(kind, value []byte) string {
		return secretSeal(key, recordID, opID, output)
	}))
}

// ErrSlotKeyUnavailable means UCP has no usable slot key, so it can neither
// pin nor check evidence of secret outputs.
var ErrSlotKeyUnavailable = errors.New("the execution slot key is unavailable")

// recordOutputs saves digests on recordID's callback operation opID, as its
// secret outputs when secret, logging a failure: without its evidence a
// dependent body fails closed.
func (r *Runtime) recordOutputs(ctx context.Context, recordID, opID string, secret bool, digests []model.OutputDigest) {
	if len(digests) == 0 {
		return
	}
	if err := r.options.Store.recordCallbackOutputs(ctx, recordID, opID, secret, digests); err != nil {
		ucplog.FromContextOrDiscard(ctx).Error(err, "Failed to record a callback operation's outputs",
			"recordId", recordID, "operationId", opID)
	}
}

// recordCallbackOutputs pins digests as the outputs, or with secret the
// secret outputs, of recordID's callback operation opID. An operation pins
// each once: one that already has them, or that failed or was cancelled,
// keeps what it has.
func (s *Store) recordCallbackOutputs(ctx context.Context, recordID, opID string, secret bool, digests []model.OutputDigest) error {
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
		pinned := &op.Outputs
		if secret {
			pinned = &op.SecretOutputs
		}
		if len(*pinned) > 0 || op.Status == model.OperationFailed || op.Status == model.OperationCancelled {
			return nil
		}
		*pinned = outputs
		_, err = s.saveOperation(ctx, read)
		if !errors.Is(err, &database.ErrConcurrency{}) {
			return err
		}
	}
	return fmt.Errorf("record execution operation %s outputs: %w", opID, &database.ErrConcurrency{})
}
