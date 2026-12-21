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

package v20231001preview

import (
	"encoding/json"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/to"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/test/testutil"

	"github.com/stretchr/testify/require"
)

func Test_GCPPlane_ConvertVersionedToDataModel(t *testing.T) {
	conversionTests := []struct {
		filename string
		expected *datamodel.GCPPlane
		err      error
	}{
		{
			filename: "gcpplane-resource-empty.json",
			expected: &datamodel.GCPPlane{
				ID:       "/planes/gcp/gcp",
				Name:     "gcp",
				Type:     datamodel.GCPPlaneResourceType,
				Location: "global",
				Tags: map[string]string{
					"env": "dev",
				},
				UpdatedAPIVersion: Version,
				Properties:        datamodel.GCPPlaneProperties{},
			},
		},
	}

	for _, tt := range conversionTests {
		t.Run(tt.filename, func(t *testing.T) {
			rawPayload := testutil.ReadFixture(tt.filename)
			r := &GcpPlaneResource{}
			err := json.Unmarshal(rawPayload, r)
			require.NoError(t, err)

			dm, err := r.ConvertTo()

			if tt.err != nil {
				require.ErrorIs(t, err, tt.err)
			} else {
				require.NoError(t, err)
				ct := dm.(*datamodel.GCPPlane)
				require.Equal(t, tt.expected, ct)
			}
		})
	}
}

func Test_GCPPlane_ConvertDataModelToVersioned(t *testing.T) {
	conversionTests := []struct {
		filename string
		expected *GcpPlaneResource
		err      error
	}{
		{
			filename: "gcpplane-datamodel-empty.json",
			expected: &GcpPlaneResource{
				ID:       new("/planes/gcp/gcp"),
				Name:     new("gcp"),
				Type:     to.Ptr(datamodel.GCPPlaneResourceType),
				Location: new("global"),
				Tags: map[string]*string{
					"env": new("dev"),
				},
				Properties: &GcpPlaneResourceProperties{
					ProvisioningState: fromProvisioningStateDataModel(v1.ProvisioningStateSucceeded),
				},
			},
		},
	}

	for _, tt := range conversionTests {
		t.Run(tt.filename, func(t *testing.T) {
			rawPayload := testutil.ReadFixture(tt.filename)
			dm := &datamodel.GCPPlane{}
			err := json.Unmarshal(rawPayload, dm)
			require.NoError(t, err)

			resource := &GcpPlaneResource{}
			err = resource.ConvertFrom(dm)

			// Avoid hardcoding the SystemData field in tests.
			tt.expected.SystemData = fromSystemDataModel(dm.SystemData)

			if tt.err != nil {
				require.ErrorIs(t, err, tt.err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.expected, resource)
			}
		})
	}
}
