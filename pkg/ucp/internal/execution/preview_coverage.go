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
	"slices"
	"strings"
	"sync"
	"time"

	model "github.com/radius-project/radius/pkg/authz/execution"
)

const (
	// previewCoverageLifetime bounds how long a successful dryRun preview
	// covers the work it approved, whatever the plan's own expiry.
	previewCoverageLifetime = time.Hour
	// previewCoverageEntries bounds the previews kept; the oldest is dropped.
	previewCoverageEntries = 512
)

// PreviewCoverage remembers, in memory and for a bounded time, the work that
// successful controller dryRun previews approved. In dryRun no record is
// issued, so the controller requests that enforce would make under a record
// (its deployment PUT, the source's resource-group PUT and, once the source is
// terminating, its output DELETEs) arrive without one. A request covered by a
// preview is the work enforce would have admitted, so dryRun logs it as
// previewed instead of a would-deny.
//
// Coverage is written only by UCP's own previews, never from request input,
// and is consulted only in dryRun: it grants nothing and never changes an
// enforce decision. It is per process, so a restart or another replica only
// loses coverage, which reports a would-deny as before.
type PreviewCoverage struct {
	now     func() time.Time
	mu      sync.Mutex
	entries []previewEntry
}

// previewEntry is one successful preview. A source preview sets approval,
// deployment, group and source; a source deletion preview sets only deleting.
type previewEntry struct {
	approval model.Approval
	expires  time.Time
	// deployment is the deployment PUT the source preview approved and group
	// the source's mapped resource group, which issuance would create.
	deployment string
	group      string
	// source is the UID of the previewed source.
	source string
	// deleting is the UID of a source whose deletion preview succeeded.
	deleting string
}

// NewPreviewCoverage returns an empty PreviewCoverage. A nil now uses time.Now.
func NewPreviewCoverage(now func() time.Time) *PreviewCoverage {
	if now == nil {
		now = time.Now
	}
	return &PreviewCoverage{now: now}
}

// add records a successful preview, covered until the earlier of its plan's
// expiry and previewCoverageLifetime.
func (c *PreviewCoverage) add(entry previewEntry) {
	if c == nil {
		return
	}
	if limit := c.now().Add(previewCoverageLifetime); entry.expires.IsZero() || entry.expires.After(limit) {
		entry.expires = limit
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = append(c.live(), entry)
	if len(c.entries) > previewCoverageEntries {
		c.entries = c.entries[1:]
	}
}

// live drops expired entries and returns the rest. The caller holds mu.
func (c *PreviewCoverage) live() []previewEntry {
	now := c.now()
	c.entries = slices.DeleteFunc(c.entries, func(e previewEntry) bool { return !e.expires.After(now) })
	return c.entries
}

// covers reports whether any unexpired entry satisfies match.
func (c *PreviewCoverage) covers(match func(previewEntry) bool) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.ContainsFunc(c.live(), match)
}

// coversPut reports whether a PUT of path is the previewed deployment PUT
// with the input it approved, or a PUT of a previewed source's resource
// group. inputHash is computed, outside the lock, only for a previewed
// deployment path; enforce binds the same hash to the record's RootInputHash.
func (c *PreviewCoverage) coversPut(path string, inputHash func() (string, bool)) bool {
	var hashes []string
	if c.covers(func(e previewEntry) bool {
		if e.deployment != "" && model.SameID(e.deployment, path) && e.approval.RootInputHash != "" {
			hashes = append(hashes, e.approval.RootInputHash)
		}
		return e.group != "" && model.SameID(e.group, path)
	}) {
		return true
	}
	if len(hashes) == 0 {
		return false
	}
	hash, ok := inputHash()
	return ok && slices.Contains(hashes, hash)
}

// deleteSubjects returns the subjects of the source previews that approved
// writing path, for each source whose deletion preview also succeeded.
// Enforce deletes a source's outputs only while it terminates; a live source's
// stale outputs are retained (ControllerSourceDeletions.PruneSource). The
// caller still checks each subject's current delete permission, as enforce's
// delete-only records do.
func (c *PreviewCoverage) deleteSubjects(path string) []string {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entries := c.live()
	var subjects []string
	for _, e := range entries {
		if e.source != "" && !slices.Contains(subjects, e.approval.Subject) &&
			slices.ContainsFunc(entries, func(d previewEntry) bool { return d.deleting == e.source }) &&
			slices.ContainsFunc(e.approval.Routes, func(r model.ActionTarget) bool {
				return model.SameID(r.Target, path) && strings.HasSuffix(strings.ToLower(r.Action), "/write")
			}) {
			subjects = append(subjects, e.approval.Subject)
		}
	}
	return subjects
}
