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
package datazone

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/datazone"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// Test_Replay_AssetType creates an asset type with a required form, then removes its description and forms, which makes
// a second revision without them, and deletes it, against AWS's responses. AWS adds the form AssetCommonDetailsForm to
// both revisions, which the handler leaves out.
func Test_Replay_AssetType(t *testing.T) {
	s := awsreplay.New(t, "testdata/assettype.json")
	api := datazone.NewFromConfig(s.Config(t.Context()))
	properties := map[string]any{
		"DomainIdentifier":        s.Input("RADIUS_REC_DOMAIN"),
		"Name":                    "RadiusRec13670cReport",
		"OwningProjectIdentifier": s.Input("RADIUS_REC_PROJECT"),
		"Description":             "Radius recording",
		"FormsInput": map[string]any{
			"Suggestions": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4", "Required": true},
		},
	}
	update := with(properties, map[string]any{"FormsInput": map[string]any{}})
	update["Description"] = nil
	nativetest.Lifecycle{
		Handler:     NewAssetType(api),
		Session:     s,
		Properties:  properties,
		Want:        with(properties, map[string]any{"Revision": "1"}),
		Update:      update,
		WantUpdated: with(update, map[string]any{"Description": nil, "Revision": "2"}),
		Poll:        5 * time.Second,
	}.Run(t)
}

// Test_Replay_AssetTypeRejected creates an asset type with a form type revision AWS doesn't have. AWS answers
// ValidationException, so UCP answers 400 and drops the record. A delete of an asset type AWS doesn't have gets
// ResourceNotFoundException, which is not found, so a delete removes only the record.
func Test_Replay_AssetTypeRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/assettyperejected.json")
	h := NewAssetType(datazone.NewFromConfig(s.Config(t.Context())))
	domain := s.Input("RADIUS_REC_DOMAIN")
	end := s.Scope(assetTypeType, "create")
	_, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: map[string]any{
		"DomainIdentifier":        domain,
		"Name":                    "RadiusRec13670cRejected",
		"OwningProjectIdentifier": s.Input("RADIUS_REC_PROJECT"),
		"FormsInput":              map[string]any{"Suggestions": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "999"}},
	}})
	end()
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "not found")

	end = s.Scope(assetTypeType, "delete")
	require.ErrorIs(t, h.Delete(t.Context(), awsreplay.Region, domain+"|RadiusRec13670cMissing"), native.ErrNotFound)
	end()
}
