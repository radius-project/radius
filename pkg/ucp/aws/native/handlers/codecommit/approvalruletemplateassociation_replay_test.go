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

package codecommit

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/codecommit"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need RADIUS_REC_TEMPLATE, an approval rule template, and RADIUS_REC_REPOSITORY, a CodeCommit
// repository.

// Test_Replay_ApprovalRuleTemplateAssociation associates a template with a repository and disassociates it, against
// AWS's responses.
func Test_Replay_ApprovalRuleTemplateAssociation(t *testing.T) {
	s := awsreplay.New(t, "testdata/approvalruletemplateassociation.json")
	nativetest.Lifecycle{
		Handler: NewApprovalRuleTemplateAssociation(codecommit.NewFromConfig(s.Config(t.Context()))),
		Session: s,
		Properties: map[string]any{
			"ApprovalRuleTemplateName": s.Input("RADIUS_REC_TEMPLATE"),
			"RepositoryName":           s.Input("RADIUS_REC_REPOSITORY"),
		},
		Poll: time.Second,
	}.Run(t)
}

// Test_Replay_ApprovalRuleTemplateAssociationRejected associates a template with a repository AWS doesn't have, and
// disassociates a template AWS doesn't have. AWS answers the first with RepositoryDoesNotExistException, which the
// handler reports as a rejected client failure, so UCP answers 400 and drops the record, and the second with
// ApprovalRuleTemplateDoesNotExistException, which is not found, so a delete removes only the record.
func Test_Replay_ApprovalRuleTemplateAssociationRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/approvalruletemplateassociationrejected.json")
	h := NewApprovalRuleTemplateAssociation(codecommit.NewFromConfig(s.Config(t.Context())))
	template, repository := s.Input("RADIUS_REC_TEMPLATE"), s.Input("RADIUS_REC_REPOSITORY")
	end := s.Scope(associationType, "create")
	id, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: map[string]any{
		"ApprovalRuleTemplateName": template,
		"RepositoryName":           repository + "-missing",
	}})
	end()
	require.Empty(t, id, "AWS associated nothing")
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), repositoryNotFound)

	end = s.Scope(associationType, "delete")
	err = h.Delete(t.Context(), awsreplay.Region, template+"-missing|"+repository)
	end()
	require.ErrorIs(t, err, native.ErrNotFound)
}
