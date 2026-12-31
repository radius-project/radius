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

package lakeformation

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lakeformation"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The tag expression recordings need two LF-tags: RADIUS_REC_LF_TAG_KEY with the values "a" and "c", and
// RADIUS_REC_LF_TAG_KEY2, whose name sorts after it, with the values "one" and "two". Lake Formation checks its own
// permissions on the caller too, so they run as a role (awsreplay.RoleEnv) that is a data lake administrator. A failed
// recording's cleanup runs as the recording identity, which Lake Formation may deny, so delete the expression
// radius-rec-$RADIUS_REC_RUN as the role then.

// Test_Replay_TagExpression creates an LF-tag expression, lists it, reads it by a CatalogId that names the current
// account, removes its description and replaces its expression, and deletes it, against AWS's recorded responses.
// Its lists are in the order AWS returns them.
func Test_Replay_TagExpression(t *testing.T) {
	s := awsreplay.New(t, "testdata/tagexpression.json")
	cfg := s.Config(t.Context())
	h := NewTagExpression(lakeformation.NewFromConfig(cfg), sts.NewFromConfig(cfg))
	key, key2 := s.Input("RADIUS_REC_LF_TAG_KEY"), s.Input("RADIUS_REC_LF_TAG_KEY2")
	name := "radius-rec-" + s.Input("RADIUS_REC_RUN")
	properties := map[string]any{
		"Name":        name,
		"Description": "LF-tag expression of a Radius recording",
		"Expression":  []any{lfTag(key2, "one", "two"), lfTag(key, "a", "c")},
	}
	update := map[string]any{"Name": name, "Expression": []any{lfTag(key, "*")}}
	nativetest.Lifecycle{
		Handler:    h,
		Session:    s,
		Properties: properties,
		Update:     update,
		Between: func() {
			out, err := sts.NewFromConfig(cfg).GetCallerIdentity(t.Context(), &sts.GetCallerIdentityInput{})
			require.NoError(t, err)
			account := aws.ToString(out.Account)

			end := s.Scope(tagExpressionType, "list")
			resources, err := h.List(t.Context(), awsreplay.Region)
			end()
			require.NoError(t, err)
			require.Contains(t, resources, native.Resource{Identifier: name, Properties: with(properties, map[string]any{"CatalogId": account})})

			end = s.Scope(tagExpressionType, "read")
			resolved, err := h.ResolveIdentifier(t.Context(), awsreplay.Region, account+"|"+name)
			end()
			require.NoError(t, err)
			require.Equal(t, name, resolved, "a CatalogId that names the current account is left out")
		},
	}.Run(t)
}

// Test_Replay_TagExpressionRejected creates an LF-tag expression with a value its LF-tag doesn't have, and deletes an
// expression AWS doesn't have. AWS answers the create with EntityNotFoundException, so UCP answers 400 and drops the
// record, and the delete the same way, which is not found, so a delete removes only the record.
func Test_Replay_TagExpressionRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/tagexpressionrejected.json")
	cfg := s.Config(t.Context())
	h := NewTagExpression(lakeformation.NewFromConfig(cfg), sts.NewFromConfig(cfg))
	name := "radius-rec-" + s.Input("RADIUS_REC_RUN") + "-rejected"

	end := s.Scope(tagExpressionType, "create")
	id, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: map[string]any{
		"Name":       name,
		"Expression": []any{lfTag(s.Input("RADIUS_REC_LF_TAG_KEY"), "missing")},
	}})
	end()
	require.Empty(t, id, "AWS created nothing")
	_ = requireTagFailure(t, err, native.OutcomeRejected, true)
	require.ErrorContains(t, err, notFoundCode)

	end = s.Scope(tagExpressionType, "delete")
	err = h.Delete(t.Context(), awsreplay.Region, name)
	end()
	require.ErrorIs(t, err, native.ErrNotFound)
}
