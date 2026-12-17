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

package neptune

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

// readyTimeout is how long UCP's worker waits for a busy endpoint or cluster before it sends a create, update, or
// delete (see native.NotReady). Backups, maintenance, and engine upgrades of a cluster can take tens of minutes.
const readyTimeout = 30 * time.Minute

// invalidState are the codes Neptune rejects an endpoint call with when the endpoint's or its cluster's state doesn't
// allow it. The API reference lists both for CreateDBClusterEndpoint, ModifyDBClusterEndpoint, and
// DeleteDBClusterEndpoint without naming the states.
var invalidState = []string{"InvalidDBClusterEndpointStateFault", "InvalidDBClusterStateFault"}

// clusterBusyStates are the statuses of a cluster that aren't waited for. The RDS family documents a cluster that is
// storage-optimization as fully operational, and that state can last more than a day, so AWS decides. The settled ones
// won't become available without someone acting, such as a stopped cluster, or end with it gone, so waiting for them
// can't help. Any other status is busy, so a status Neptune adds later is waited for rather than failed.
var clusterBusyStates = awsapi.BusyStates{
	Available: []string{"available", "storage-optimization"},
	Settled:   []string{"cloning-failed", "deleting", "failed", "migration-failed", "stopped", "stopping", "storage-full", "upgrade-failed", "inaccessible-", "incompatible-"},
}

// instanceBusyStates are the statuses of a DB instance that aren't waited for, by the same rules as clusterBusyStates.
// Neptune doesn't list its instance statuses, so these are the RDS family's, from "Viewing Amazon RDS DB instance
// status" in the RDS User Guide. Neptune rejects an endpoint whose member isn't available with InvalidDBInstanceState.
var instanceBusyStates = awsapi.BusyStates{
	Available: []string{"available", "storage-optimization"},
	Settled:   []string{"delete-precheck", "deleting", "failed", "restore-error", "stopped", "stopping", "storage-full", "inaccessible-", "incompatible-", "insufficient-"},
}

// endpointBusy reports whether an endpoint with status is changing and will be available again on its own: creating,
// modifying, or a status Neptune adds later. An inactive endpoint is a finished state (see endpointStates), and a
// deleting one is gone soon, so neither is busy.
func endpointBusy(status string) bool {
	status = strings.ToLower(status)
	return status != "" && !slices.Contains([]string{"available", "inactive", "deleting"}, status)
}

// endpointNotReady returns that Neptune can't change or delete the endpoint with the identifier yet, because it is
// status.
func endpointNotReady(identifier string, status string) error {
	return &native.NotReady{Reason: fmt.Sprintf("the Neptune custom endpoint %q is %s, and Neptune changes or deletes it only once that finishes", identifier, status)}
}

// clusterNotReady returns that Neptune can't create, change, or delete an endpoint of the cluster with the identifier
// yet, because the cluster is status.
func clusterNotReady(identifier string, status string) error {
	return &native.NotReady{Reason: fmt.Sprintf("the Neptune cluster %q is %s, and Neptune changes its custom endpoints only while it is available", identifier, status)}
}

// memberNotReady returns that Neptune can't create or change an endpoint with the DB instance with the identifier as a
// member yet, because the instance is status.
func memberNotReady(identifier string, status string) error {
	return &native.NotReady{Reason: fmt.Sprintf("the Neptune DB instance %q is %s, and Neptune creates or changes a custom endpoint only while its members are available", identifier, status)}
}
