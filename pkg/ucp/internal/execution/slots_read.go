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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// readOutputsType holds the evidence UCP pinned from the first 200 response
// to a planned read of an existing resource that runtime slots read.
const readOutputsType = "UCP.Internal/executionReadOutputs"

var readOutputsNamespace = uuid.MustParse("2a5bc247-6da1-4d9d-8992-d66995e06bf3")

// readOutputs is the evidence of the outputs of Source that RecordID's slots
// read, pinned from the first 200 response to a read of Source UCP proxied
// while the record was active. A read creates no operation, so its evidence
// is a document of its own; it is never replaced.
type readOutputs struct {
	RecordID string               `json:"recordId"`
	Source   string               `json:"source"`
	Outputs  []model.OutputDigest `json:"outputs"`
}

// key returns the storage key of o's record and source. Sources compare
// case-insensitively.
func (o readOutputs) key() (string, error) {
	name, err := json.Marshal([]string{o.RecordID, strings.ToLower(o.Source)})
	if err != nil {
		return "", err
	}
	return model.RootScope + "/providers/" + readOutputsType + "/" + uuid.NewSHA1(readOutputsNamespace, name).String(), nil
}

// readSlotOutputs returns the outputs, sorted and distinct, that slots of
// bodies read from the response to a read of the existing resource target.
func readSlotOutputs(bodies []model.ApprovedBody, target string) []slotOutput {
	return bodyOutputs(bodies, func(ref model.SlotRef) bool { return ref.Read() && model.SameID(ref.Source, target) })
}

// readSourceOutputs returns the finalizer of a read of target, an existing
// resource that recordID's slots read outputs of. Its first 200 response pins
// their evidence; a failed read pins nothing, and a later read never replaces
// what an earlier one pinned.
func (r *Runtime) readSourceOutputs(recordID, target string, outputs []slotOutput) callbackFinalizer {
	return func(ctx context.Context, resp *http.Response, err error) {
		if err != nil || resp == nil || resp.StatusCode != http.StatusOK {
			return
		}
		if err := r.options.Store.recordReadOutputs(ctx, recordID, target, responseOutputs(ctx, resp, outputs)); err != nil {
			ucplog.FromContextOrDiscard(ctx).Error(err, "Failed to record a read's outputs", "recordId", recordID, "source", target)
		}
	}
}

// recordReadOutputs pins digests as the evidence of source's outputs for
// recordID, which must be active. The first pin is kept: a source that
// already has evidence keeps it.
func (s *Store) recordReadOutputs(ctx context.Context, recordID, source string, digests []model.OutputDigest) error {
	outputs := slices.Clone(digests)
	slices.SortFunc(outputs, func(a, b model.OutputDigest) int { return strings.Compare(a.Output, b.Output) })
	if len(outputs) == 0 {
		return nil
	}
	if len(outputs) > model.MaxBodySlots {
		return fmt.Errorf("execution read of %s has more than %d outputs", source, model.MaxBodySlots)
	}
	if _, err := s.checkRecord(ctx, recordID, ""); err != nil {
		return err
	}
	doc := readOutputs{RecordID: recordID, Source: source, Outputs: outputs}
	key, err := doc.key()
	if err != nil {
		return err
	}
	_, err = s.save(ctx, key, &doc, database.WithCreateOnly())
	if errors.Is(err, &database.ErrConcurrency{}) {
		return nil
	}
	return err
}

// readEvidence returns the evidence recordID pinned for source's outputs, or
// nil when no read pinned any.
func (s *Store) readEvidence(ctx context.Context, recordID, source string) ([]model.OutputDigest, error) {
	key, err := readOutputs{RecordID: recordID, Source: source}.key()
	if err != nil {
		return nil, err
	}
	obj, err := s.db.Get(ctx, key)
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var doc readOutputs
	if err := obj.As(&doc); err != nil {
		return nil, fmt.Errorf("decode execution read outputs: %w", err)
	}
	if doc.RecordID != recordID || !strings.EqualFold(doc.Source, source) {
		return nil, invalid("execution read outputs do not match their key")
	}
	return doc.Outputs, nil
}
