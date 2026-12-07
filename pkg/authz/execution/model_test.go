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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSameID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		a, b string
		same bool
	}{
		{"ASCII case", "/ResourceGroups/DEV", "/resourcegroups/dev", true},
		{"long s", "/resource\u017f/dev", "/resources/dev", false},
		{"final sigma", "/\u03c2", "/\u03c3", false},
		{"Kelvin canonical equivalent", "/\u212a", "/k", true},
		{"different resource", "/resources/a", "/resources/b", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.same, SameID(tc.a, tc.b))
			require.Equal(t, tc.same, SameID(tc.b, tc.a))
		})
	}
}

func TestRecordActive(t *testing.T) {
	now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		status RecordStatus
		expiry time.Time
		active bool
	}{
		{RecordActive, now.Add(time.Second), true},
		{RecordActive, now, false},
		{RecordActive, now.Add(-time.Second), false},
		{RecordClosed, now.Add(time.Hour), false},
		{RecordRevoked, now.Add(time.Hour), false},
		{RecordExpired, now.Add(time.Hour), false},
		{"unknown", now.Add(time.Hour), false},
		{RecordActive, time.Time{}, false},
	} {
		t.Run(string(tt.status)+tt.expiry.String(), func(t *testing.T) {
			r := Record{Status: tt.status, ExpiresAt: tt.expiry}
			require.Equal(t, tt.active, r.Active(now))
		})
	}
}

func TestOperationFinal(t *testing.T) {
	for _, status := range []OperationStatus{OperationQueued, OperationRunning, OperationSucceeded, OperationFailed, OperationCancelled, "unknown"} {
		t.Run(string(status), func(t *testing.T) {
			op := Operation{Status: status}
			require.Equal(t, status == OperationSucceeded || status == OperationFailed || status == OperationCancelled, op.Final())
		})
	}
}
