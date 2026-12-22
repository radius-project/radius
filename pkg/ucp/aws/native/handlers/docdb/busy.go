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

package docdb

import (
	"fmt"
	"time"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

// readyTimeout is how long UCP's worker waits for a busy cluster or instance to be available before it sends an update
// or delete (see native.NotReady). DocumentDB backs a new cluster up right after it is available, which takes minutes,
// and maintenance and engine upgrades can take longer.
const readyTimeout = 30 * time.Minute

// busyStates are the statuses of a cluster or instance that aren't waited for. DocumentDB modifies or deletes one only
// while it is available, so any other status is busy unless it won't become available without someone acting, such as
// a stopped cluster, or ends with it gone, so waiting for it can't help. See "Monitoring an Amazon DocumentDB cluster's
// status" and "Monitoring an Amazon DocumentDB instance's status" in the DocumentDB Developer Guide.
var busyStates = awsapi.BusyStates{
	Available: []string{"available"},
	Settled:   []string{"deleting", "failed", "migration-failed", "restore-error", "stopped", "stopping", "storage-full", "inaccessible-", "incompatible-"},
}

// notReady returns that DocumentDB can't change or delete the cluster or instance, kind, with the identifier yet,
// because it is status.
func notReady(kind string, identifier string, status string) error {
	return &native.NotReady{Reason: fmt.Sprintf("the DocumentDB %s %q is %s, and DocumentDB changes or deletes it only while it is available", kind, identifier, status)}
}
