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
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_BusyStates(t *testing.T) {
	states := BusyStates{Available: []string{"available", "storage-optimization"}, Settled: []string{"stopped", "inaccessible-"}}
	for status, busy := range map[string]bool{
		"":                                    false,
		"available":                           false,
		"Available":                           false,
		"storage-optimization":                false,
		"stopped":                             false,
		"STOPPED":                             false,
		"inaccessible-encryption-credentials": false,
		"inaccessible":                        true,
		"stopped-later":                       true,
		"backing-up":                          true,
		"a-status-added-later":                true,
	} {
		require.Equal(t, busy, states.Busy(status), status)
	}
	require.True(t, BusyStates{}.Busy("available"), "only the listed statuses aren't busy")
}
