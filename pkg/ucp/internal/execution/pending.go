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
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/go-logr/logr"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// pendingRetryInterval spaces the background saves of outcomes UCP could not
// record when the response arrived.
const pendingRetryInterval = 5 * time.Second

// pendingOutcome is a callback operation's outcome that is not saved yet.
type pendingOutcome struct {
	recordID string
	status   model.OperationStatus
	paths    []string
	// version changes with each merge, so a save of an older copy does not
	// drop a newer outcome.
	version uint64
}

// pendingOutcomes holds the outcomes a Runtime keeps until it saves them. It
// lives in memory: after a restart an unsaved operation stays open until its
// record ends.
type pendingOutcomes struct {
	mu       sync.Mutex
	entries  map[string]pendingOutcome
	next     uint64
	retrying bool
	// interval spaces the background saves.
	interval time.Duration
}

// keep holds an outcome of recordID's operation opID that could not be saved,
// merged with any outcome already held for it, and starts the background
// retries.
func (r *Runtime) keep(ctx context.Context, recordID, opID string, status model.OperationStatus, paths []string) {
	p := r.pending
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.entries == nil {
		p.entries = map[string]pendingOutcome{}
	}
	entry := p.entries[opID]
	entry.recordID = recordID
	if status != "" {
		entry.status = status
	}
	for _, path := range paths {
		if !slices.Contains(entry.paths, path) {
			entry.paths = append(entry.paths, path)
		}
	}
	p.next++
	entry.version = p.next
	p.entries[opID] = entry
	if !p.retrying {
		p.retrying = true
		go r.retryPending(logr.NewContext(context.Background(), ucplog.FromContextOrDiscard(ctx)))
	}
}

// flushPending saves the held outcomes of recordID, or of every record when
// recordID is "". An outcome is dropped once saved or when its operation or
// record no longer exists.
func (r *Runtime) flushPending(ctx context.Context, recordID string) error {
	p := r.pending
	p.mu.Lock()
	held := map[string]pendingOutcome{}
	for opID, entry := range p.entries {
		if recordID == "" || entry.recordID == recordID {
			held[opID] = entry
		}
	}
	p.mu.Unlock()
	var errs []error
	for opID, entry := range held {
		err := r.options.Store.finishCallbackOperation(ctx, entry.recordID, opID, entry.status, entry.paths)
		if err != nil && !errors.Is(err, &database.ErrNotFound{}) && !errors.Is(err, &database.ErrInvalid{}) {
			errs = append(errs, err)
			continue
		}
		p.mu.Lock()
		if current, ok := p.entries[opID]; ok && current.version == entry.version {
			delete(p.entries, opID)
		}
		p.mu.Unlock()
	}
	return errors.Join(errs...)
}

// retryPending saves held outcomes until none is left. base carries the
// logger.
func (r *Runtime) retryPending(base context.Context) {
	p := r.pending
	for {
		time.Sleep(p.interval)
		ctx, cancel := context.WithTimeout(base, compensationTimeout)
		if err := r.flushPending(ctx, ""); err != nil {
			ucplog.FromContextOrDiscard(ctx).Error(err, "Failed to record held callback operation outcomes")
		}
		cancel()
		p.mu.Lock()
		if len(p.entries) == 0 {
			p.retrying = false
			p.mu.Unlock()
			return
		}
		p.mu.Unlock()
	}
}
