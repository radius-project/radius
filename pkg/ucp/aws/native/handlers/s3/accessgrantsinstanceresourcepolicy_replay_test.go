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

package s3

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3control"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	// grantsAccountInput is the recording account, which has an S3 Access Grants instance with no policy in the
	// recording Region, and grantsOtherAccountInput the account the policies share the instance with.
	grantsAccountInput      = "RADIUS_REC_ACCOUNT_ID"
	grantsOtherAccountInput = "RADIUS_REC_OTHER_ACCOUNT"
)

// replayGrants returns the session for the cassette file, a handler that uses its AWS config, the recording account,
// and the account the policies share with, which the cassette holds as awsreplay.OtherAccount.
func replayGrants(t *testing.T, file string) (*awsreplay.Session, *AccessGrantsInstanceResourcePolicy, string, string) {
	s := awsreplay.New(t, file)
	other := s.Input(grantsOtherAccountInput)
	s.ScrubAccount(other)
	h := NewAccessGrantsInstanceResourcePolicy(s3control.NewFromConfig(s.Config(t.Context())))
	h.wait = func(_ context.Context, d time.Duration) { s.Wait(d) }
	return s, h, s.Input(grantsAccountInput), other
}

// Test_Replay_AccessGrantsInstanceResourcePolicy shares the account's S3 Access Grants instance with another account,
// written as a template would write it, changes the actions it shares and removes the statement's resource, and
// deletes the policy, against AWS's responses. S3 returns the policy in its own form, which the handler counts as the
// template's.
func Test_Replay_AccessGrantsInstanceResourcePolicy(t *testing.T) {
	s, h, accountID, other := replayGrants(t, "testdata/accessgrantsinstanceresourcepolicy.json")
	instanceARN := grantsInstanceARN(awsreplay.Region, accountID)
	template := `{
  "Version": "2012-10-17",
  "Statement": [{"Effect": "Allow", "Principal": {"AWS": ["` + other + `"]}, "Action": ["s3:ListAccessGrants", "s3:GetDataAccess"], "Resource": "` + instanceARN + `"}]
}`
	stored := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::` + other + `:root"},` +
		`"Action":["s3:ListAccessGrants","s3:GetDataAccess"],"Resource":"` + instanceARN + `"}]}`
	updated := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::` + other + `:root"},` +
		`"Action":["s3:ListAccessGrants","s3:GetDataAccess","s3:ListCallerAccessGrants"]}]}`
	nativetest.Lifecycle{
		Handler:    h,
		Session:    s,
		Properties: grantsProps(accountID, template),
		Want:       grantsProps(accountID, stored),
		Update:     grantsProps(accountID, updated),
		Poll:       time.Second,
	}.Run(t)
	require.True(t, h.Options().Equivalent("Policy", template, stored), "S3's form of the policy is the template's")
}

// Test_Replay_AccessGrantsInstanceResourcePolicyErrors checks how the handler reports S3's answers, recorded from real
// calls: a read and a delete of an instance with no policy, a read of another account's instance, policies S3 doesn't
// take, and a put while another change to the policy is in flight. A put S3 rejects is a
// request AWS applied none of, and gives S3's ValidationFailure; a put that finds a change in flight waits for it.
//
// While recording, the in-flight change is a stream of puts from the recording identity's own client, which the
// cassette doesn't hold. The handler's put must land while one is in flight, so a recording that doesn't see one
// fails, and can be run again.
func Test_Replay_AccessGrantsInstanceResourcePolicyErrors(t *testing.T) {
	s, h, accountID, other := replayGrants(t, "testdata/accessgrantsinstanceresourcepolicyerrors.json")
	instanceARN := grantsInstanceARN(awsreplay.Region, accountID)
	ctx := t.Context()
	region := awsreplay.Region
	sharing := func(action string) string {
		return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"` + other + `"},"Action":"` + action + `","Resource":"` + instanceARN + `"}]}`
	}

	// in runs call with only the permissions the schema lists for op, when recording.
	in := func(op string, call func()) {
		defer s.Scope(grantsPolicyType, op)()
		call()
	}

	in("read", func() {
		_, err := h.Read(ctx, region, accountID)
		require.ErrorIs(t, err, native.ErrNotFound, "an instance with no policy")
	})
	// A recording fails on any call AWS denies in a scope, so this read runs with the recording identity's own
	// permissions, which AWS denies just the same.
	_, err := h.Read(ctx, region, other)
	requireRejected(t, err, accessDeniedCode)
	in("delete", func() {
		require.ErrorIs(t, h.Delete(ctx, region, accountID), native.ErrNotFound, "an instance with no policy")
	})
	in("create", func() {
		_, err := h.Create(ctx, native.CreateRequest{Region: region, Properties: grantsProps(accountID, "not json")})
		requireRejected(t, err, "The specified Resource Policy is invalid: Parse Exception")
		_, err = h.Create(ctx, native.CreateRequest{Region: region, Properties: grantsProps(accountID, sharing("s3:GetObject"))})
		requireRejected(t, err, "Input policy containing action that is not allowed for resource type s3:AccessGrants")
	})

	stop := changeInFlight(t, s, accountID, other)
	in("create", func() {
		_, err := h.Create(ctx, native.CreateRequest{Region: region, Properties: grantsProps(accountID, sharing("s3:GetDataAccess"))})
		var notReady *native.NotReady
		require.ErrorAs(t, err, &notReady, "the put must land while another change is in flight")
	})
	stop()

	// The puts in flight left a policy, which the handler deletes.
	in("delete", func() {
		require.NoError(t, h.Delete(ctx, region, accountID))
		_, err := h.Progress(ctx, region, accountID, native.OperationDelete)
		require.ErrorIs(t, err, native.ErrNotFound)
	})
}

// grantsCleanupTimeout bounds the cleanup delete of the policy the changes in flight leave.
const grantsCleanupTimeout = time.Minute

// changeInFlight, when recording, keeps changing the policy of the recording account's instance from the recording
// identity's own client, which the cassette doesn't hold, until stop is called, and waits a moment so a change is in
// flight. stop waits until the last change is done. A cleanup stops the changes and deletes the policy with the same
// client, so a recording that fails, such as one whose put didn't land while a change was in flight, leaves no policy.
// When replaying, it does nothing.
func changeInFlight(t *testing.T, s *awsreplay.Session, accountID string, other string) (stop func()) {
	if !s.Recording() {
		return func() {}
	}
	cfg, err := config.LoadDefaultConfig(t.Context(), config.WithRegion(awsreplay.Region))
	require.NoError(t, err)
	client := s3control.NewFromConfig(cfg)
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ctx.Err() == nil; i++ {
				policy := fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Sid":"w%dn%d","Effect":"Allow","Principal":{"AWS":"%s"},"Action":"s3:ListAccessGrants","Resource":"%s"}]}`,
					worker, i, other, grantsInstanceARN(awsreplay.Region, accountID))
				_, _ = client.PutAccessGrantsInstanceResourcePolicy(ctx, &s3control.PutAccessGrantsInstanceResourcePolicyInput{
					AccountId: aws.String(accountID), Policy: aws.String(policy),
				})
			}
		}()
	}
	stopWriters := sync.OnceFunc(func() {
		cancel()
		wg.Wait()
	})
	t.Cleanup(func() {
		stopWriters()
		// t.Context() is canceled before cleanups run, so the delete gets a context of its own.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), grantsCleanupTimeout)
		defer cancel()
		_, err := client.DeleteAccessGrantsInstanceResourcePolicy(ctx, &s3control.DeleteAccessGrantsInstanceResourcePolicyInput{AccountId: aws.String(accountID)})
		if err != nil && !awsapi.HasCode(err, noGrantsPolicyCode) {
			t.Errorf("failed to delete the policy the changes in flight left, so delete it in AWS: %v", err)
		}
	})
	time.Sleep(time.Second)
	return func() {
		stopWriters()
		time.Sleep(30 * time.Second)
	}
}

// Test_Replay_AccessGrantsInstanceResourcePolicyNoInstance checks how the handler reports an account with no S3 Access
// Grants instance in the Region, recorded from real calls: a read and a delete find nothing, and a create is a request
// AWS rejected. Record it while the recording account has no instance in the recording Region.
func Test_Replay_AccessGrantsInstanceResourcePolicyNoInstance(t *testing.T) {
	s, h, accountID, other := replayGrants(t, "testdata/accessgrantsinstanceresourcepolicynoinstance.json")
	ctx := t.Context()
	region := awsreplay.Region
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"` + other + `"},"Action":"s3:ListAccessGrants","Resource":"` +
		grantsInstanceARN(region, accountID) + `"}]}`

	func() {
		defer s.Scope(grantsPolicyType, "read")()
		_, err := h.Read(ctx, region, accountID)
		require.ErrorIs(t, err, native.ErrNotFound)
	}()
	func() {
		defer s.Scope(grantsPolicyType, "delete")()
		require.ErrorIs(t, h.Delete(ctx, region, accountID), native.ErrNotFound)
	}()
	func() {
		defer s.Scope(grantsPolicyType, "create")()
		_, err := h.Create(ctx, native.CreateRequest{Region: region, Properties: grantsProps(accountID, policy)})
		requireRejected(t, err, noGrantsInstanceCode)
	}()
}
