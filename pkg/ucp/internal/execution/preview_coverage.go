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
	"net/http"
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
// successful component dryRun previews approved. In dryRun no record is
// issued, so the controller requests that enforce would make under a record
// (its deployment PUT, the source's resource-group PUT and output DELETEs)
// arrive without one. A request covered by a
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

type previewEntry struct {
	approval model.Approval
	expires  time.Time
	// deployment and group are set for a controller source preview: the
	// deployment PUT it previewed and the source's mapped resource group.
	deployment string
	group      string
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

// coversController reports whether a controller request without a record is
// work a controller source preview approved: the previewed deployment PUT, a
// PUT of the source's mapped resource group, which issuance would create, or
// a DELETE of a resource the previewed deployment writes, which the source
// deletion lifecycle would delete.
func (c *PreviewCoverage) coversController(method, path string) bool {
	return c.covers(func(e previewEntry) bool {
		switch {
		case e.deployment == "":
			return false
		case method == http.MethodPut:
			return model.SameID(e.deployment, path) || model.SameID(e.group, path)
		case method == http.MethodDelete:
			return slices.ContainsFunc(e.approval.Routes, func(r model.ActionTarget) bool {
				return model.SameID(r.Target, path) && !strings.HasSuffix(strings.ToLower(r.Action), "/read")
			})
		}
		return false
	})
}
