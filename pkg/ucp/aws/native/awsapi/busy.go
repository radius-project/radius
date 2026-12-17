/*
Copyright 2023 The Radius Authors.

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

package awsapi

import (
	"slices"
	"strings"
)

// BusyStates are the statuses of a DB cluster or DB instance of the RDS family (RDS, Aurora, DocumentDB, and Neptune)
// that a handler doesn't wait for, so it can tell a busy one from the rest (see Busy). Each service documents its own
// statuses, so each handler lists them.
type BusyStates struct {
	// Available are the statuses in which AWS takes a change, such as available, in lowercase.
	Available []string

	// Settled are the statuses that won't become available without someone acting, such as stopped, or that end with
	// the resource gone, such as deleting, so waiting for them can't help. They are in lowercase, and one that ends
	// with "-" matches every status that starts with it, such as inaccessible- for
	// inaccessible-encryption-credentials.
	Settled []string
}

// Busy reports whether a resource with status is changing and will be available again on its own, such as one that is
// backing-up, modifying, or upgrading, so a handler waits for it (see native.NotReady). Any status but the available
// and settled ones counts, compared ignoring case, so a status AWS adds later is waited for rather than failed. An
// empty status isn't busy, so AWS decides.
func (s BusyStates) Busy(status string) bool {
	status = strings.ToLower(status)
	if status == "" || slices.Contains(s.Available, status) {
		return false
	}
	return !slices.ContainsFunc(s.Settled, func(settled string) bool {
		return status == settled || strings.HasSuffix(settled, "-") && strings.HasPrefix(status, settled)
	})
}
