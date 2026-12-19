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

package loadedtrust

import (
	"cmp"
	"errors"
	"slices"
	"sync"
	"time"
)

const (
	// ReportTTL is how long UCP keeps a report it has not received again.
	ReportTTL = 5 * time.Minute
	// MaxStoredReports bounds the reports one UCP replica keeps.
	MaxStoredReports = 256
)

var (
	errStaleReport = errors.New("loaded-trust report does not advance its sequence")
	errStoreFull   = errors.New("loaded-trust report store is full")
)

// Received is a report as one UCP replica accepted it.
type Received struct {
	Report Report `json:"report"`
	// ReceivedAt is on the receiving UCP replica's clock.
	ReceivedAt time.Time `json:"receivedAt"`
	// ServingLeafSHA256 is the certificate UCP presented on the report's connection.
	// It is empty with the external provider.
	ServingLeafSHA256 string `json:"servingLeafSha256,omitempty"`
}

type storeKey struct{ component, podUID string }

// Store holds the latest report of each process, in memory on one UCP replica.
// A UCP restart empties it, so observers see reports as missing, never as passing.
type Store struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[storeKey]Received
}

// NewStore returns an empty store. A nil now uses time.Now.
func NewStore(now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	return &Store{now: now, entries: map[storeKey]Received{}}
}

// Put records report. A different boot of the same pod and component replaces the
// stored one; within a boot the sequence must increase.
func (s *Store) Put(report Report, servingLeaf string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	s.pruneLocked(now)
	key := storeKey{report.Component, report.PodUID}
	existing, ok := s.entries[key]
	if ok && existing.Report.BootID == report.BootID && report.Sequence <= existing.Report.Sequence {
		return errStaleReport
	}
	if !ok && len(s.entries) >= MaxStoredReports {
		return errStoreFull
	}
	s.entries[key] = Received{Report: report, ReceivedAt: now, ServingLeafSHA256: servingLeaf}
	return nil
}

// Since returns live reports received at or after since, ordered by component and pod.
func (s *Store) Since(since time.Time) []Received {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(s.now().UTC())
	result := make([]Received, 0, len(s.entries))
	for _, entry := range s.entries {
		if !entry.ReceivedAt.Before(since) {
			result = append(result, entry)
		}
	}
	slices.SortFunc(result, func(a, b Received) int {
		return cmp.Or(cmp.Compare(a.Report.Component, b.Report.Component), cmp.Compare(a.Report.PodUID, b.Report.PodUID))
	})
	return result
}

func (s *Store) pruneLocked(now time.Time) {
	for key, entry := range s.entries {
		if now.Sub(entry.ReceivedAt) > ReportTTL {
			delete(s.entries, key)
		}
	}
}
