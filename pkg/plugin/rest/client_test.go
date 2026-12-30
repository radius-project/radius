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

package rest

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_RefusesCredential(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"401", 401, `{"error": {"code": 401, "status": "UNAUTHENTICATED", "message": "token expired"}}`, true},
		{"403 permission", 403, `{"error": {"code": 403, "status": "PERMISSION_DENIED", "message": "denied"}}`, true},
		{"403 rate limit", 403, `{"error": {"code": 403, "message": "slow down", "errors": [{"reason": "rateLimitExceeded"}]}}`, false},
		{"404", 404, `{"error": {"code": 404, "status": "NOT_FOUND", "message": "gone"}}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, refusesCredential(apiError(tt.status, []byte(tt.body))))
		})
	}
}
