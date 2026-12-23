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

package networkmanager

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	networkmanagersdk "github.com/aws/aws-sdk-go-v2/service/networkmanager"
	"github.com/aws/aws-sdk-go-v2/service/networkmanager/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const attachmentReference = "https://docs.aws.amazon.com/networkmanager/latest/APIReference/"

// attachmentCall is a call against a fake Network Manager API for Cloud WAN attachments.
type attachmentCall func(ctx context.Context, f *attachmentFake) error

// attachmentAgainst returns calls as a rule's Break or Check, made in order against one fake backed by store, which
// has the fake's attachments. It stops at the first call that fails, and returns its error.
func attachmentAgainst(calls ...attachmentCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		addAttachmentRequests(store)
		f := newAttachmentFake(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

func acceptAttachment(id string) attachmentCall {
	return func(ctx context.Context, f *attachmentFake) error {
		_, err := f.AcceptAttachment(ctx, &networkmanagersdk.AcceptAttachmentInput{AttachmentId: aws.String(id)})
		return err
	}
}

func deleteAttachment(id string) attachmentCall {
	return func(ctx context.Context, f *attachmentFake) error {
		_, err := f.DeleteAttachment(ctx, &networkmanagersdk.DeleteAttachmentInput{AttachmentId: aws.String(id)})
		return err
	}
}

// holdCoreNetwork makes the core network busy, as while a change to its policy runs.
func holdCoreNetwork(coreNetwork string) attachmentCall {
	return func(ctx context.Context, f *attachmentFake) error {
		f.hold(coreNetwork)
		return nil
	}
}

// listAttachment returns a call that fails unless AWS lists the attachment with the ID in one of states, or doesn't
// list it when states is empty.
func listAttachment(id string, states ...types.AttachmentState) attachmentCall {
	return func(ctx context.Context, f *attachmentFake) error {
		out, err := f.ListAttachments(ctx, &networkmanagersdk.ListAttachmentsInput{})
		if err != nil {
			return err
		}
		for _, a := range out.Attachments {
			if aws.ToString(a.AttachmentId) != id {
				continue
			}
			for _, s := range states {
				if a.State == s {
					return nil
				}
			}
			return fmt.Errorf("the attachment is %s, not one of %v", a.State, states)
		}
		if len(states) > 0 {
			return fmt.Errorf("AWS doesn't list the attachment, not in one of %v", states)
		}
		return nil
	}
}

// readAttachments lists the attachments n times.
func readAttachments(n int) attachmentCall {
	return func(ctx context.Context, f *attachmentFake) error {
		for range n {
			if _, err := f.ListAttachments(ctx, &networkmanagersdk.ListAttachmentsInput{}); err != nil {
				return err
			}
		}
		return nil
	}
}

// acceptedAttachmentAPI records the Network Manager and STS calls AcceptedAttachment makes.
var acceptedAttachmentAPI = map[string]nativetest.Call{
	"AcceptAttachment": {
		Doc: attachmentReference + "API_AcceptAttachment.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the attachment ID matches ^attachment-([0-9a-f]{8,17})$",
				Break: attachmentAgainst(acceptAttachment("attachment-0123456")),
				Code:  attachmentInvalid,
			},
			{
				Rule:  "the attachment exists",
				Break: attachmentAgainst(acceptAttachment(attachmentTestMissing)),
				Code:  acceptedAttachmentNotFound,
			},
			{
				Rule:  "the attachment is pending attachment acceptance",
				Doc:   "https://docs.aws.amazon.com/network-manager/latest/cloudwan/cloudwan-attachments-acceptance.html",
				Break: attachmentAgainst(acceptAttachment(attachmentTestRejected)),
				Code:  attachmentInvalid,
			},
			{
				Rule:  "the core network owner accepts",
				Doc:   "https://docs.aws.amazon.com/network-manager/latest/cloudwan/cloudwan-attachments-acceptance.html",
				Break: attachmentAgainst(acceptAttachment(attachmentTestOutbound)),
				Code:  attachmentAccessDenied,
			},
			{
				Rule:  "AWS takes no accept while the core network is UPDATING",
				Break: attachmentAgainst(holdCoreNetwork(attachmentTestCoreNetwork), acceptAttachment(attachmentTestID)),
				Code:  attachmentInvalid,
			},
			{
				Rule: "an accepted attachment is creating, then pending a network update, then available",
				Doc:  "https://docs.aws.amazon.com/network-manager/latest/cloudwan/cloudwan-attachments-acceptance.html",
				Check: attachmentAgainst(acceptAttachment(attachmentTestID), listAttachment(attachmentTestID, types.AttachmentStateCreating),
					readAttachments(attachmentCreatingReads), listAttachment(attachmentTestID, types.AttachmentStatePendingNetworkUpdate),
					readAttachments(attachmentCreatingReads), listAttachment(attachmentTestID, types.AttachmentStateAvailable)),
			},
			{
				Rule:  "a deleted attachment can't be accepted again",
				Doc:   "https://docs.aws.amazon.com/network-manager/latest/cloudwan/cloudwan-attachments-deleting.html",
				Break: attachmentAgainst(acceptAttachment(attachmentTestID), deleteAttachment(attachmentTestID), readAttachments(attachmentDeletingReads+1), acceptAttachment(attachmentTestID)),
				Code:  acceptedAttachmentNotFound,
			},
		},
		Unclear: "The page doesn't say what AWS answers for an attachment that isn't pending acceptance, or while the core " +
			"network is busy. In runs against real AWS, it answered an available or rejected attachment with " +
			"ValidationException (\"Attachment state is invalid\"), a deleted one with ResourceNotFoundException, and any " +
			"accept while a change to the core network's policy ran with ValidationException (\"Core network state is " +
			"invalid\"), and so does the fake. The ConflictException the page lists never came. It doesn't say what a caller " +
			"that doesn't own the core network gets; the fake answers AccessDeniedException. It doesn't say that it also " +
			"approves the move of an attachment in PENDING_TAG_ACCEPTANCE to its proposed segment; a reviewer's run against " +
			"real AWS showed it does, and so does the fake. The handler never sends it for such an attachment.",
	},
	"DeleteAttachment": {
		Doc: attachmentReference + "API_DeleteAttachment.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the attachment exists",
				Break: attachmentAgainst(deleteAttachment(attachmentTestMissing)),
				Code:  acceptedAttachmentNotFound,
			},
			{
				Rule: "the core network owner deletes an attachment, which is deleting, then gone",
				Doc:  "https://docs.aws.amazon.com/network-manager/latest/cloudwan/cloudwan-attachments-deleting.html",
				Check: attachmentAgainst(acceptAttachment(attachmentTestID), deleteAttachment(attachmentTestID), listAttachment(attachmentTestID, types.AttachmentStateDeleting),
					readAttachments(attachmentDeletingReads), listAttachment(attachmentTestID)),
			},
			{
				Rule:  "a deleting attachment can't be deleted again",
				Break: attachmentAgainst(acceptAttachment(attachmentTestID), deleteAttachment(attachmentTestID), deleteAttachment(attachmentTestID)),
				Code:  attachmentInvalid,
			},
		},
		Unclear: "The page doesn't say whether AWS deletes an attachment while the core network is busy; it did, while a " +
			"change to the core network's policy ran, in a run against real AWS, and so does the fake. It doesn't say what " +
			"AWS answers for an attachment that is already deleting; the fake answers ValidationException, as AWS does for " +
			"an accept in a state it can't take, and the handler reads the attachment again when it gets it. A deleted " +
			"attachment got ResourceNotFoundException in a run against real AWS, and so it does from the fake.",
	},
	"ListAttachments": {
		Doc: attachmentReference + "API_ListAttachments.html",
		Rules: []nativetest.Rule{
			{
				Rule: "MaxResults is from 1 to 500",
				Break: attachmentAgainst(func(ctx context.Context, f *attachmentFake) error {
					_, err := f.ListAttachments(ctx, &networkmanagersdk.ListAttachmentsInput{MaxResults: aws.Int32(501)})
					return err
				}),
				Code: attachmentInvalid,
			},
			{
				Rule: "filters list only the attachments that match, across pages",
				Check: attachmentAgainst(func(ctx context.Context, f *attachmentFake) error {
					for i := range 7 {
						addAttachmentRequest(f.store, fmt.Sprintf("attachment-0aaaaaaaaaaaaaa%02d", i), attachmentTestCoreNetwork, attachmentTestAccount, attachmentTestRequester, string(types.AttachmentStatePendingAttachmentAcceptance))
					}
					count := 0
					pages := networkmanagersdk.NewListAttachmentsPaginator(f, &networkmanagersdk.ListAttachmentsInput{
						MaxResults:    aws.Int32(2),
						CoreNetworkId: aws.String(attachmentTestCoreNetwork),
						State:         types.AttachmentStatePendingAttachmentAcceptance,
					})
					for pages.HasMorePages() {
						page, err := pages.NextPage(ctx)
						if err != nil {
							return err
						}
						count += len(page.Attachments)
					}
					if count != 9 {
						return fmt.Errorf("AWS lists %d attachments to the core network pending acceptance, not 9", count)
					}
					return nil
				}),
			},
		},
		Unclear: "The page doesn't say which attachments a call lists without a core network. In a run against real AWS it " +
			"listed every attachment to the account's core networks; the fake lists those and the attachments the account " +
			"made, and the handler keeps only those to a core network of the account. It doesn't say how long AWS lists a " +
			"deleted or rejected attachment; the fake stops listing a deleted one once it is gone, and keeps a rejected one.",
	},
	"GetCoreNetwork": {
		Doc: attachmentReference + "API_GetCoreNetwork.html",
		Rules: []nativetest.Rule{
			{
				Rule: "the core network exists",
				Break: attachmentAgainst(func(ctx context.Context, f *attachmentFake) error {
					_, err := f.GetCoreNetwork(ctx, &networkmanagersdk.GetCoreNetworkInput{CoreNetworkId: aws.String(attachmentTestOtherCoreNetwork)})
					return err
				}),
				Code: acceptedAttachmentNotFound,
			},
			{
				Rule: "a core network is UPDATING while a change to its policy runs",
				Doc:  "https://docs.aws.amazon.com/network-manager/latest/cloudwan/cloudwan-policy-change-sets.html",
				Check: attachmentAgainst(holdCoreNetwork(attachmentTestCoreNetwork), func(ctx context.Context, f *attachmentFake) error {
					out, err := f.GetCoreNetwork(ctx, &networkmanagersdk.GetCoreNetworkInput{CoreNetworkId: aws.String(attachmentTestCoreNetwork)})
					if err != nil {
						return err
					}
					if out.CoreNetwork.State != types.CoreNetworkStateUpdating {
						return fmt.Errorf("the core network is %s, not UPDATING", out.CoreNetwork.State)
					}
					return nil
				}),
			},
		},
		Unclear: "The page doesn't say what a caller that doesn't own the core network gets; the handler reads only the " +
			"core network of an attachment AWS lists to the account, after an accept AWS rejected.",
	},
	"GetCallerIdentity": {
		Doc: "https://docs.aws.amazon.com/STS/latest/APIReference/API_GetCallerIdentity.html",
		Rules: []nativetest.Rule{{
			Rule: "STS returns the account of the caller, and no permission is needed",
			Check: attachmentAgainst(func(ctx context.Context, f *attachmentFake) error {
				out, err := f.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
				if err != nil || aws.ToString(out.Account) != attachmentTestAccount {
					return fmt.Errorf("STS returned %v, %v", out, err)
				}
				return nil
			}),
		}},
	},
}
