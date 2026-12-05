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

package backend

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
)

func TestAWSExecutionBinderMode(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			service := NewService(&ucp.Options{Config: &ucp.Config{Authorization: authz.Options{Mode: mode, Namespace: "radius-test"}}})
			binder := service.awsExecutionBinder()
			require.NotNil(t, binder, "off must be distinguishable from an unavailable binder")
			ctx, err := binder.BindAWSPlaneWork(t.Context(), execution.AWSPlaneWork{
				RecordID:   "0b5e6f1c-7f63-4c0e-9a0e-2f4a5d6b7c8d",
				ResourceID: "/planes/aws/aws/accounts/123456789012/regions/us-east-1/providers/aws.s3/bucket/b1",
				Action:     "aws.s3/bucket/write",
			})
			if mode == authz.ModeOff {
				require.NoError(t, err)
				require.Equal(t, t.Context(), ctx)
			} else {
				require.ErrorIs(t, err, execution.ErrAdapterUnavailable)
			}
		})
	}
}
