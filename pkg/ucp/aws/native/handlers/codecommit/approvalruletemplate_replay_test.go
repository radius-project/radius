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

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/codecommit"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need RADIUS_REC_RUN, a few characters that keep the names of one recording apart from another's,
// and RADIUS_REC_REPOSITORY, a CodeCommit repository.

// Test_Replay_ApprovalRuleTemplate creates a template, tries to delete it while it is associated with a repository,
// replaces its content, removes its description, and deletes it, against AWS's responses. AWS returns the content
// without whitespace, and answers the delete of a template in use with ApprovalRuleTemplateInUseException, which the
// handler reports as not ready.
func Test_Replay_ApprovalRuleTemplate(t *testing.T) {
	s := awsreplay.New(t, "testdata/approvalruletemplate.json")
	api := codecommit.NewFromConfig(s.Config(t.Context()))
	h := NewApprovalRuleTemplate(api)
	name := "radius-rec-13670c-" + s.Input("RADIUS_REC_RUN")
	repository := s.Input("RADIUS_REC_REPOSITORY")
	nativetest.Lifecycle{
		Handler: h,
		Session: s,
		Properties: map[string]any{
			"ApprovalRuleTemplateName":        name,
			"ApprovalRuleTemplateContent":     `{"Version": "2018-11-08", "DestinationReferences": ["refs/heads/main"], "Statements": [{"Type": "Approvers", "NumberOfApprovalsNeeded": 1}]}`,
			"ApprovalRuleTemplateDescription": "One approver for main",
		},
		Want: map[string]any{
			"ApprovalRuleTemplateName":        name,
			"ApprovalRuleTemplateContent":     `{"Version":"2018-11-08","DestinationReferences":["refs/heads/main"],"Statements":[{"Type":"Approvers","NumberOfApprovalsNeeded":1}]}`,
			"ApprovalRuleTemplateDescription": "One approver for main",
		},
		Between: func() {
			_, err := api.AssociateApprovalRuleTemplateWithRepository(t.Context(), &codecommit.AssociateApprovalRuleTemplateWithRepositoryInput{
				ApprovalRuleTemplateName: aws.String(name), RepositoryName: aws.String(repository),
			})
			require.NoError(t, err)
			disassociate := &codecommit.DisassociateApprovalRuleTemplateFromRepositoryInput{
				ApprovalRuleTemplateName: aws.String(name), RepositoryName: aws.String(repository),
			}
			associated := true
			if s.Recording() {
				// A recording that fails before the disassociation below still leaves no association, so the
				// Lifecycle's cleanup, which runs after this one, can delete the template. A recording that disassociated
				// calls nothing here, so the cassette holds only the test's calls.
				t.Cleanup(func() {
					if !associated {
						return
					}
					ctx, cancel := awsreplay.CleanupContext(t)
					defer cancel()
					if _, err := api.DisassociateApprovalRuleTemplateFromRepository(ctx, disassociate); err != nil {
						t.Errorf("failed to disassociate %s from %s, so disassociate it in AWS: %v", name, repository, err)
					}
				})
			}
			end := s.Scope(templateType, "delete")
			err = h.Delete(t.Context(), awsreplay.Region, name)
			end()
			require.Contains(t, requireNotReady(t, err), "is associated with one or more repositories")
			_, err = api.DisassociateApprovalRuleTemplateFromRepository(t.Context(), disassociate)
			require.NoError(t, err)
			associated = false
		},
		Update: map[string]any{
			"ApprovalRuleTemplateName":        name,
			"ApprovalRuleTemplateContent":     `{"Version": "2018-11-08", "Statements": [{"Type": "Approvers", "NumberOfApprovalsNeeded": 2}]}`,
			"ApprovalRuleTemplateDescription": "",
		},
		WantUpdated: map[string]any{
			"ApprovalRuleTemplateName":    name,
			"ApprovalRuleTemplateContent": `{"Version":"2018-11-08","Statements":[{"Type":"Approvers","NumberOfApprovalsNeeded":2}]}`,
		},
		Poll: time.Second,
	}.Run(t)
}

// Test_Replay_ApprovalRuleTemplateRejected creates a template whose content has a field AWS doesn't know, and deletes
// a template AWS doesn't have. AWS answers the create with InvalidApprovalRuleTemplateContentException, which the
// handler reports as a rejected client failure, so UCP answers 400 and drops the record, and the delete with 200 OK
// and no ID, which is not found.
func Test_Replay_ApprovalRuleTemplateRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/approvalruletemplaterejected.json")
	h := NewApprovalRuleTemplate(codecommit.NewFromConfig(s.Config(t.Context())))
	name := "radius-rec-13670c-" + s.Input("RADIUS_REC_RUN")
	end := s.Scope(templateType, "create")
	id, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: map[string]any{
		"ApprovalRuleTemplateName":    name,
		"ApprovalRuleTemplateContent": `{"Version": "2018-11-08", "Statements": [{"Type": "Approvers", "NumberOfApprovalsNeeded": 1}], "Extra": "x"}`,
	}})
	end()
	require.Empty(t, id, "AWS made nothing")
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), invalidContent)

	end = s.Scope(templateType, "delete")
	err = h.Delete(t.Context(), awsreplay.Region, name)
	end()
	require.ErrorIs(t, err, native.ErrNotFound)
}
