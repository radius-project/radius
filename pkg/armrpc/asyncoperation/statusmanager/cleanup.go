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
func CleanupExpired(ctx context.Context, db database.Client, now time.Time) error {
	scanner, ok := db.(database.Enumerator)
	if !ok {
		return fmt.Errorf("database %T cannot enumerate operation statuses", db)
	}
	cutoff := now.Add(-7 * 24 * time.Hour)
	// Leave room for foreground writes when upgrading a store with a large backlog.
	deletes := rate.NewLimiter(10, 10)
	return scanner.Enumerate(ctx, func(obj *database.Object) error {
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
		if err := deletes.Wait(ctx); err != nil {
			return err
		}
		// Delete checks the canonical entry's ETag, even when enumeration
		// returned a legacy physical copy or another replica won the race.
		err = db.Delete(ctx, obj.ID, database.WithETag(obj.ETag))
		if errors.Is(err, &database.ErrConcurrency{}) || errors.Is(err, &database.ErrNotFound{}) {
			return nil
		}
		return err
	})
}
