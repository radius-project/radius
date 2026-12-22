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
	"fmt"
	"slices"
	"strings"

	"github.com/radius-project/radius/pkg/components/database"
)

// ErrOutsideBounds means work is not approved by its record: the action and
// target are not an exact stored pair, or a delete-only record's target is
// not a current owned output of its source.
var ErrOutsideBounds = errors.New("execution record does not approve this action and target")

// WithinBounds reports whether action on target is an exact stored pair of a,
// also listed in its actions and targets. Comparison is case-insensitive, as
// Radius resource IDs and permissions are. A record without pairs approves
// nothing.
func WithinBounds(a Approval, action, target string) bool {
	if !slices.ContainsFunc(a.Actions, func(s string) bool { return SameID(s, action) }) ||
		!slices.ContainsFunc(a.Targets, func(s string) bool { return SameID(s, target) }) {
		return false
	}
	return slices.ContainsFunc(a.Bounds, func(b ActionTarget) bool {
		return SameID(b.Action, action) && SameID(b.Target, target)
	})
}

// CheckWorkScope is the shared admission check for one unit of work under a
// record. Every UCP writer and holder reader (operation creation, claims,
// callbacks, child operations, the assigned-caller verifier and data access)
// calls it, so a delete-only record is re-derived from the current inventory
// at every step.
//
// A record admits only an exact stored pair; a record without pairs approves
// nothing. A delete-only record additionally admits only a delete of a
// deletable inventory entry whose origin is the record's source; a missing,
// pending, malformed, foreign or fenced entry is ErrOutsideBounds. inv is read
// only for delete-only records; a nil inv, a read failure or an unreadable
// mode fence is returned as an error that is not ErrOutsideBounds, so callers
// report unavailability.
func CheckWorkScope(ctx context.Context, inv OwnedOutputGetter, a Approval, action, target string) error {
	if err := CheckReplayScope(a, action, target); err != nil || !a.DeleteOnly {
		return err
	}
	if inv == nil {
		return errors.New("execution inventory is not available to check a delete-only record")
	}
	out, _, err := inv.GetOwnedOutput(ctx, strings.ToLower(target))
	switch {
	case errors.Is(err, ErrFenceUnavailable):
		return err
	case errors.Is(err, &database.ErrNotFound{}), errors.Is(err, &database.ErrInvalid{}), errors.Is(err, ErrOutputPending),
		errors.Is(err, ErrInventoryFenced):
		return fmt.Errorf("%w: %w", ErrOutsideBounds, err)
	case err != nil:
		return fmt.Errorf("read owned output: %w", err)
	// Cleanup authority follows the full source identity across same-ID
	// replacements; the recorded subject, application and environment only
	// partition derivation and are not live ownership predicates.
	case out.Origin != a.Provenance.Ref():
		return fmt.Errorf("%w: the owned output belongs to another source", ErrOutsideBounds)
	}
	return nil
}

// CheckReplayScope checks only stored bounds and delete-only shape. Receivers
// and claims use it for succeeded or failed operations solely to return their
// recorded result. It never authorizes executable work or a holder call.
func CheckReplayScope(a Approval, action, target string) error {
	if !a.DeleteOnly {
		if WithinBounds(a, action, target) {
			return nil
		}
		return ErrOutsideBounds
	}
	if err := ValidateDeleteOnly(a); err != nil {
		return fmt.Errorf("%w: %w", ErrOutsideBounds, err)
	}
	if !IsDeleteAction(action) || !WithinBounds(a, action, target) {
		return ErrOutsideBounds
	}
	return nil
}
