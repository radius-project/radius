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

package statusmanager

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"uuid"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"golang.org/x/time/rate"
)

// CleanupExpired deletes terminal status records after the seven-day polling window.
// It returns the number deleted, including partial progress on error.
func CleanupExpired(ctx context.Context, db database.Client, now time.Time) (int, error) {
	scanner, ok := db.(database.Enumerator)
	if !ok {
		return 0, fmt.Errorf("database %T cannot enumerate operation statuses", db)
	}
	cutoff := now.Add(-7 * 24 * time.Hour)
	// Drain all pages before throttling deletes so we don't hold Kubernetes
	// continuation tokens open during a large backlog.
	type candidate struct{ id, etag string }
	var candidates []candidate
	err := scanner.Enumerate(ctx, func(obj *database.Object) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !strings.Contains(strings.ToLower(obj.ID), "/operationstatuses/") {
			return nil
		}
		var s Status
		if err := obj.As(&s); err != nil {
			ucplog.FromContextOrDiscard(ctx).Error(err, "cannot decode potential operation status", "id", obj.ID)
			return nil
		}
		switch s.Status {
		case v1.ProvisioningStateSucceeded, v1.ProvisioningStateFailed, v1.ProvisioningStateCanceled:
		default:
			return nil
		}
		if s.EndTime == nil || s.EndTime.IsZero() || s.EndTime.After(cutoff) {
			return nil
		}
		// Check the writer's exact key shape, not just a resource type or fields
		// that an unrelated resource in a dynamic provider might also have.
		target, err := resources.ParseResource(s.LinkedResourceID)
		op, parseErr := uuid.Parse(s.Name)
		if err != nil || parseErr != nil || !strings.EqualFold(obj.ID, s.ID) ||
			!strings.EqualFold(obj.ID, operationStatusID(target, s.Location, op)) {
			return nil
		}
		if obj.ETag == "" {
			return fmt.Errorf("cannot expire operation status %s without an ETag", obj.ID)
		}
		candidates = append(candidates, candidate{obj.ID, obj.ETag})
		return nil
	})
	if err != nil {
		return 0, err
	}

	// UCP and the two RP workers share a store by default. Three attempts/s
	// per worker keeps their combined steady-state budget at nine, with a burst of three.
	deletes := rate.NewLimiter(3, 1)
	deleted := 0
	for _, row := range candidates {
		if err := deletes.Wait(ctx); err != nil {
			return deleted, err
		}
		// Delete checks the canonical entry's ETag, even when enumeration
		// returned a legacy physical copy or another replica won the race.
		err := db.Delete(ctx, row.id, database.WithETag(row.etag))
		if errors.Is(err, &database.ErrConcurrency{}) || errors.Is(err, &database.ErrNotFound{}) {
			continue
		}
		if err != nil {
			return deleted, err
		}
		deleted++
	}
	return deleted, nil
}
