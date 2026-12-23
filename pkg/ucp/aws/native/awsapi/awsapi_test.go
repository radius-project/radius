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

package awsapi

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
)

func Test_Ambiguous(t *testing.T) {
	err := Ambiguous("network interface permissions", []string{"eni-perm-1", "eni-perm-2"})
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome, "UCP doesn't know which one its create made")
	require.False(t, failure.ClientError)
	require.Contains(t, failure.Message, "2 network interface permissions")
	require.Contains(t, failure.Message, "(eni-perm-1, eni-perm-2)")
}

func Test_NotFound(t *testing.T) {
	missing := &smithy.GenericAPIError{Code: "DBClusterNotFoundFault", Message: "no such cluster"}
	require.True(t, HasCode(missing, "DBClusterNotFoundFault"))
	require.False(t, HasCode(errors.New("other"), "DBClusterNotFoundFault"))

	err := NotFound(missing, "DBClusterNotFoundFault")
	require.ErrorIs(t, err, native.ErrNotFound)
	require.ErrorContains(t, err, "no such cluster")

	other := &smithy.GenericAPIError{Code: "AccessDenied"}
	require.Same(t, other, NotFound(other, "DBClusterNotFoundFault"))
	require.NoError(t, NotFound(nil, "DBClusterNotFoundFault"))
}

type sdkShape struct {
	Name     *string
	Port     *int32
	Enabled  *bool
	Empty    *string
	Tags     []sdkTag
	Settings *sdkSettings
	Created  *time.Time
	Unset    []string
}

type sdkTag struct {
	Key   *string
	Value *string
}

type sdkSettings struct {
	Mode *string
}

func Test_DecodeEncode(t *testing.T) {
	properties := map[string]any{
		"name":     "app",
		"Port":     27017,
		"Enabled":  false,
		"Tags":     []any{map[string]any{"Key": "team", "Value": "a"}},
		"Settings": map[string]any{"Mode": "fast"},
		"Ignored":  "not a field",
	}
	var out sdkShape
	require.NoError(t, Decode(properties, &out))
	require.Equal(t, "app", aws.ToString(out.Name), "names match ignoring case")
	require.EqualValues(t, 27017, aws.ToInt32(out.Port))
	require.Equal(t, "fast", aws.ToString(out.Settings.Mode))

	out.Empty = aws.String("")
	encoded, err := EncodeObject(out)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"Name":     "app",
		"Port":     float64(27017),
		"Enabled":  false,
		"Tags":     []any{map[string]any{"Key": "team", "Value": "a"}},
		"Settings": map[string]any{"Mode": "fast"},
	}, encoded, "unset and empty values are left out")

	empty, err := EncodeObject(sdkShape{})
	require.NoError(t, err)
	require.Empty(t, empty)

	list, err := Encode([]sdkSettings{{}, {Mode: aws.String("slow")}})
	require.NoError(t, err)
	require.Equal(t, []any{map[string]any{"Mode": "slow"}}, list)

	require.ErrorContains(t, Decode(map[string]any{"Port": "not a number"}, &out), "failed to read the properties")
	require.Error(t, Decode(map[string]any{"bad": func() {}}, &out))
	_, err = Encode(func() {})
	require.Error(t, err)
	notObject, err := EncodeObject("text")
	require.NoError(t, err)
	require.Empty(t, notObject)
}

// Test_EncodeKeepsEmptyTagValues checks that a tag with an empty value stays, in the map form and the list form, while
// an empty Tags property is still left out.
func Test_EncodeKeepsEmptyTagValues(t *testing.T) {
	encoded, err := EncodeObject(map[string]any{
		"Tags":   map[string]any{"owner": "", "team": "a"},
		"Nested": map[string]any{"Tags": []any{map[string]any{"Key": "owner", "Value": "", "ResourceArn": nil}}},
		"Empty":  map[string]any{"Tags": []any{}},
		"Name":   "",
	})
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"Tags":   map[string]any{"owner": "", "team": "a"},
		"Nested": map[string]any{"Tags": []any{map[string]any{"Key": "owner", "Value": ""}}},
	}, encoded)
}

func Test_PropertyHelpers(t *testing.T) {
	properties := map[string]any{"Name": "app", "Ids": []any{"a", 1, "b"}, "Size": 2}
	require.Equal(t, "app", String(properties, "Name"))
	require.Empty(t, String(properties, "Size"))
	require.Equal(t, []string{"a", "b"}, Strings(properties, "Ids"))
	require.Empty(t, Strings(properties, "Missing"))
	require.Equal(t, map[string]any{"Size": 2}, Without(properties, "Name", "Ids"))
	require.Contains(t, properties, "Name", "Without doesn't change properties")

	request := native.UpdateRequest{Patch: jsondiff.Patch{
		{Type: jsondiff.OperationReplace, Path: "/EngineVersion"},
		{Type: jsondiff.OperationAdd, Path: "/Config/Version"},
		{Type: jsondiff.OperationRemove, Path: "/Config/Other"},
	}}
	require.Equal(t, []string{"EngineVersion", "Config"}, Changed(request))
}

func Test_CheckStrings(t *testing.T) {
	rules := []StringRule{
		{Name: "Arn", Want: "an ARN", Valid: func(s string) bool { return strings.HasPrefix(s, "arn:") }},
		{Name: "Id", Want: "an ID", Valid: func(s string) bool { return s != "bad" }},
	}
	require.NoError(t, CheckStrings("AWS::X::Y", map[string]any{"Arn": "arn:x", "Id": nil, "Other": 7}, rules...), "a value left out or null passes")
	for name, tc := range map[string]struct {
		properties map[string]any
		message    string
	}{
		"empty":       {map[string]any{"Arn": ""}, "Arn can't be empty: an ARN"},
		"not valid":   {map[string]any{"Arn": "x"}, "Arn of an AWS::X::Y must be an ARN"},
		"not string":  {map[string]any{"Arn": 7}, "Arn of an AWS::X::Y must be an ARN"},
		"second rule": {map[string]any{"Arn": "arn:x", "Id": "bad"}, "Id of an AWS::X::Y must be an ID"},
	} {
		t.Run(name, func(t *testing.T) {
			var failure *native.Failure
			require.ErrorAs(t, CheckStrings("AWS::X::Y", tc.properties, rules...), &failure)
			require.Equal(t, native.Failure{Message: tc.message, ClientError: true, Outcome: native.OutcomeRejected}, *failure)
		})
	}
}

func Test_RunningState(t *testing.T) {
	for _, state := range []string{StateRunning, StateStopped} {
		got, err := RunningState(map[string]any{"State": state}, "AWS::EC2::InstanceState")
		require.NoError(t, err)
		require.Equal(t, state, got)
	}
	for _, properties := range []map[string]any{{}, {"State": nil}, {"State": "Running"}, {"State": "stopping"}, {"State": 1}} {
		_, err := RunningState(properties, "AWS::EC2::InstanceState")
		var failure *native.Failure
		require.ErrorAs(t, err, &failure, "%v", properties)
		require.True(t, failure.ClientError)
		require.Equal(t, native.OutcomeRejected, failure.Outcome)
		require.Equal(t, `State of an AWS::EC2::InstanceState must be "running" or "stopped"`, failure.Message)
	}
}

func Test_Tags(t *testing.T) {
	properties := map[string]any{"Tags": []any{
		map[string]any{"Key": "team", "Value": "a"},
		map[string]any{"Key": "", "Value": "dropped"},
		"not a tag",
	}}
	require.Equal(t, []Tag{{Key: "team", Value: "a"}}, Tags(properties))

	require.Nil(t, TagList(map[string]string{"aws:cloudformation:stack-name": "s", OperationTag: "token"}))
	require.Equal(t, []any{
		map[string]any{"Key": "a", "Value": "1"},
		map[string]any{"Key": "b", "Value": "2"},
	}, TagList(map[string]string{"b": "2", "a": "1", OperationTag: "token"}))

	set, remove := TagChanges([]Tag{{"keep", "1"}, {"change", "1"}, {"drop", "1"}}, []Tag{{"keep", "1"}, {"change", "2"}, {"add", "1"}})
	require.Equal(t, []Tag{{"add", "1"}, {"change", "2"}}, set)
	require.Equal(t, []string{"drop"}, remove)
}

func Test_States(t *testing.T) {
	states := States{Done: []string{"available"}, Failed: []string{"failed", "incompatible-parameters"}}
	require.Equal(t, native.Progress{Done: true, State: "Available"}, states.Progress("Available"))
	failed := states.Progress("incompatible-parameters")
	require.True(t, failed.Done)
	require.Contains(t, failed.Failure.Message, "incompatible-parameters")
	require.Equal(t, native.Progress{State: "creating", Waiting: "available"}, states.Progress("creating"))
	require.Equal(t, native.Progress{State: "creating"}, States{}.Progress("creating"))
}

func Test_Calls(t *testing.T) {
	rejected := &smithy.GenericAPIError{Code: "InvalidParameterValue", Fault: smithy.FaultClient}
	made := []int{}
	call := func(i int, err error) func() error {
		return func() error {
			made = append(made, i)
			return err
		}
	}

	require.NoError(t, Calls(call(0, nil), call(1, nil)))
	require.Equal(t, []int{0, 1}, made)

	made = nil
	require.Same(t, rejected, Calls(call(0, rejected), call(1, nil)), "the first call's error is returned as it is")
	require.Equal(t, []int{0}, made)

	made = nil
	err := Calls(call(0, nil), call(1, rejected), call(2, nil))
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, native.OutcomePartial, failure.Outcome)
	require.True(t, failure.ClientError)
	require.Equal(t, []int{0, 1}, made)

	for _, tt := range []struct {
		err       error
		throttled bool
	}{
		{&smithy.GenericAPIError{Code: "InternalFailure", Fault: smithy.FaultServer}, false},
		{&smithy.GenericAPIError{Code: "ThrottlingException", Fault: smithy.FaultClient}, true},
		{attempts(response(http.StatusServiceUnavailable, nil), response(http.StatusBadRequest, rejected)), false},
		{attempts(response(http.StatusServiceUnavailable, nil), response(http.StatusBadRequest, &smithy.GenericAPIError{Code: "Throttling"})), true},
	} {
		require.ErrorAs(t, Calls(call(0, nil), call(1, tt.err)), &failure)
		require.False(t, failure.ClientError, "%v", tt.err)
		require.Equal(t, tt.throttled, failure.Throttled, "%v", tt.err)
		require.Equal(t, native.OutcomePartial, failure.Outcome)
	}

	own := &native.Failure{Message: "rejected", Outcome: native.OutcomeRejected}
	require.Same(t, own, Calls(call(0, nil), call(1, own)), "a handler's own failure is kept")
}

// Test_ChangeMembers checks which members of a parent the alias owns when one call of an update that removes ana and
// adds cy and di fails. ed is in the parent and in the template from before the update, so no call adds it, and the
// alias never owns it.
func Test_ChangeMembers(t *testing.T) {
	m := &native.Members{Parent: "GroupName", List: "Users", IgnoreCase: true}
	owned := []map[string]any{{"GroupName": "admins", "Users": []any{"ana", "BO"}}}
	invalid := response(http.StatusBadRequest, &smithy.GenericAPIError{Code: "InvalidParameterValue", Fault: smithy.FaultClient})
	lost := response(http.StatusInternalServerError, &smithy.GenericAPIError{Code: "InternalFailure", Fault: smithy.FaultServer})
	retried := attempts(response(http.StatusServiceUnavailable, nil), invalid)
	throttled := response(http.StatusBadRequest, &smithy.GenericAPIError{Code: "Throttling"})
	ownUnknown := &native.Failure{Message: "redacted", Outcome: native.OutcomeUnknown}
	ownRejected := &native.Failure{Message: "no such parent", ClientError: true, Outcome: native.OutcomeRejected}

	for _, tt := range []struct {
		name      string
		call      int
		err       error
		outcome   native.Outcome
		client    bool
		throttled bool
		owned     []string
	}{
		{"AWS rejects the removal", 0, invalid, native.OutcomeRejected, true, false, []string{"ana", "bo"}},
		{"AWS throttles the removal", 0, throttled, native.OutcomeRejected, false, true, []string{"ana", "bo"}},
		{"the removal's response is lost, so the removal isn't confirmed", 0, lost, native.OutcomeUnknown, false, false, []string{"ana", "bo"}},
		{"AWS rejects a retry of the removal", 0, retried, native.OutcomeUnknown, false, false, []string{"ana", "bo"}},
		{"AWS rejects the first add", 1, invalid, native.OutcomePartial, true, false, []string{"bo"}},
		{"the first add's response is lost", 1, lost, native.OutcomePartial, false, false, []string{"bo", "cy"}},
		{"AWS rejects a retry of the first add", 1, retried, native.OutcomePartial, false, false, []string{"bo", "cy"}},
		{"the handler can't tell whether the first add applied", 1, ownUnknown, native.OutcomePartial, false, false, []string{"bo", "cy"}},
		{"the handler reports the first add applied none of it", 1, ownRejected, native.OutcomePartial, true, false, []string{"bo"}},
		{"the last add's response is lost", 2, lost, native.OutcomePartial, false, false, []string{"bo", "cy", "di"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			made := []int{}
			call := func(i int) func() error {
				return func() error {
					made = append(made, i)
					if i == tt.call {
						return tt.err
					}
					return nil
				}
			}
			err := ChangeMembers(m, owned, nil, "admins",
				MemberCall{Removes: []any{"ANA"}, Call: call(0)},
				MemberCall{Adds: []any{"cy"}, Call: call(1)},
				MemberCall{Adds: []any{"di"}, Call: call(2)},
			)
			var failure *native.Failure
			require.ErrorAs(t, err, &failure)
			require.Equal(t, tt.outcome, failure.Outcome)
			require.Equal(t, tt.client, failure.ClientError)
			require.Equal(t, tt.throttled, failure.Throttled)
			require.Contains(t, failure.Message, tt.err.Error())
			require.Len(t, made, tt.call+1, "the calls after the failed one are never made")

			members := []string{}
			for _, set := range failure.Owned {
				_, list := m.Of("admins|alias", set)
				members = append(members, list...)
			}
			slices.Sort(members)
			require.Equal(t, tt.owned, slices.Compact(members))
		})
	}

	require.NoError(t, ChangeMembers(m, owned, nil, "admins", MemberCall{Adds: []any{"cy"}, Call: func() error { return nil }}))
	require.Equal(t, []map[string]any{{"GroupName": "admins", "Users": []any{"ana", "BO"}}}, owned, "the members owned before stay as they are")
}

// Test_ChangeMembers_Checkpoint checks what an update that removes ana and adds cy and di saves as owned: each add
// before its call, and each removal once AWS confirmed it. A checkpoint that fails stops the update before its call.
func Test_ChangeMembers_Checkpoint(t *testing.T) {
	m := &native.Members{Parent: "GroupName", List: "Users"}
	owned := []map[string]any{{"GroupName": "admins", "Users": []any{"ana", "bo"}}}
	members := func(sets []map[string]any) []string {
		out := []string{}
		for _, set := range sets {
			_, list := m.Of("admins|alias", set)
			out = append(out, list...)
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	run := func(failAt int) ([][]string, []int, error) {
		saved, made := [][]string{}, []int{}
		save := func(sets []map[string]any) error {
			if len(saved) == failAt {
				return errors.New("the record changed")
			}
			saved = append(saved, members(sets))
			return nil
		}
		call := func(i int) func() error { return func() error { made = append(made, i); return nil } }
		err := ChangeMembers(m, owned, save, "admins",
			MemberCall{Removes: []any{"ana"}, Call: call(0)},
			MemberCall{Adds: []any{"cy"}, Call: call(1)},
			MemberCall{Adds: []any{"di"}, Call: call(2)},
		)
		return saved, made, err
	}

	saved, made, err := run(-1)
	require.NoError(t, err)
	require.Equal(t, []int{0, 1, 2}, made)
	require.Equal(t, [][]string{{"bo"}, {"bo", "cy"}, {"bo", "cy", "di"}}, saved, "the removal once confirmed, then each add before its call")

	saved, made, err = run(1)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, []int{0}, made, "the add whose checkpoint failed is never sent")
	require.Equal(t, [][]string{{"bo"}}, saved)
	require.Equal(t, native.OutcomePartial, failure.Outcome)
	require.Equal(t, []string{"bo"}, members(failure.Owned))

	saved, made, err = run(0)
	require.ErrorAs(t, err, &failure)
	require.Equal(t, []int{0}, made, "the removal AWS confirmed is never saved, so the update stops")
	require.Empty(t, saved)
	require.Equal(t, native.OutcomePartial, failure.Outcome)
	require.Equal(t, []string{"bo"}, members(failure.Owned))

	made = nil
	err = ChangeMembers(m, owned, func([]map[string]any) error { return errors.New("the record changed") }, "admins",
		MemberCall{Adds: []any{"cy"}, Call: func() error { made = append(made, 9); return nil }})
	require.ErrorAs(t, err, &failure)
	require.Equal(t, native.OutcomeRejected, failure.Outcome, "nothing was sent")
	require.NotContains(t, made, 9)
}

func Test_FieldNames(t *testing.T) {
	require.Equal(t, []string{"Mode"}, FieldNames(&sdkSettings{}))
	require.Equal(t, []string{"Key", "Value"}, FieldNames(sdkTag{}))
}

func Test_ReservedTags(t *testing.T) {
	require.NoError(t, ReservedTags(map[string]any{"Tags": []any{map[string]any{"Key": "team", "Value": "a"}}}, OperationTag))
	require.NoError(t, ReservedTags(map[string]any{}, OperationTag))
	err := ReservedTags(map[string]any{"Tags": []any{
		map[string]any{"Key": "b", "Value": "1"}, map[string]any{"Key": "a", "Value": "2"}, map[string]any{"Key": "b", "Value": "3"},
	}}, "a", "b")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, "can't set them: a, b.")
}

// sdkOptions has the shape of an AWS SDK client's options.
type sdkOptions struct {
	Region string
}

func Test_SharedHelpers(t *testing.T) {
	options := &sdkOptions{}
	InRegion[sdkOptions]("eu-west-2")(options)
	require.Equal(t, "eu-west-2", options.Region)

	tags := SDKTags[sdkTag]([]Tag{{Key: "team", Value: "a"}, {Key: "owner", Value: ""}})
	require.Equal(t, []sdkTag{{Key: aws.String("team"), Value: aws.String("a")}, {Key: aws.String("owner"), Value: aws.String("")}}, tags)
	require.Empty(t, SDKTags[sdkTag](nil))

	tags = append(tags, sdkTag{Key: aws.String(OperationTag), Value: aws.String("token")}, sdkTag{Key: aws.String("private"), Value: aws.String("x")}, sdkTag{Key: aws.String("bare")})
	require.Equal(t, []any{
		map[string]any{"Key": "bare", "Value": ""},
		map[string]any{"Key": "owner", "Value": ""},
		map[string]any{"Key": "team", "Value": "a"},
	}, TagListOf(tags, "private"))
	require.Nil(t, TagListOf([]sdkTag{}))
	require.Panics(t, func() { SDKTags[int]([]Tag{{Key: "a"}}) })
	require.Panics(t, func() { TagListOf([]int{1}) })

	equivalent := CaseInsensitive("Name")
	require.True(t, equivalent("Name", "App", "app"))
	require.False(t, equivalent("Name", "App", "other"))
	require.False(t, equivalent("Other", "App", "app"))
	require.False(t, equivalent("Name", 1, "1"))
}

// response returns err as AWS's answer with status, as the SDK reports it.
func response(status int, err error) error {
	return &smithyhttp.ResponseError{Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}}, Err: err}
}

// attempts returns the error of a call the SDK made once for each of errs, the last of which it returned, with the
// attempts RecordAttempts keeps.
func attempts(errs ...error) error {
	return &smithy.OperationError{ServiceID: "RDS", OperationName: "CreateTenantDatabase", Err: &attemptsError{err: errs[len(errs)-1], attempts: errs}}
}

func Test_Rejected(t *testing.T) {
	invalid := response(http.StatusBadRequest, &smithy.GenericAPIError{Code: "InvalidParameterValue", Message: "bad"})
	exists := response(http.StatusBadRequest, &smithy.GenericAPIError{Code: "TenantDatabaseAlreadyExists", Fault: smithy.FaultClient})
	throttling := response(http.StatusBadRequest, &smithy.GenericAPIError{Code: "Throttling", Message: "Rate exceeded"})
	unavailable := response(http.StatusServiceUnavailable, &smithy.GenericAPIError{Code: "ServiceUnavailable"})
	lost := errors.New("read tcp: connection reset by peer")

	rejected := []error{
		invalid,
		attempts(invalid),
		attempts(throttling, invalid),
		attempts(response(http.StatusTooManyRequests, &smithy.GenericAPIError{Code: "TooManyRequestsException"}), exists),
		response(http.StatusBadRequest, &smithy.GenericAPIError{Code: "LimitExceededException", Message: "quota"}),
	}
	for _, err := range rejected {
		var failure *native.Failure
		require.ErrorAs(t, Rejected(err), &failure, "%v", err)
		require.True(t, failure.ClientError, "%v", err)
		require.False(t, failure.Throttled, "%v", err)
		require.Equal(t, native.OutcomeRejected, failure.Outcome, "%v", err)
		require.Equal(t, err.Error(), failure.Message)
	}

	throttles := map[string]error{
		"throttled":                  throttling,
		"throttled on every attempt": attempts(throttling, throttling, &retry.MaxAttemptsError{Attempt: 3, Err: throttling}),
		"429":                        response(http.StatusTooManyRequests, &smithy.GenericAPIError{Code: "SlowDown"}),
		"modeled as a client fault":  response(http.StatusBadRequest, &smithy.GenericAPIError{Code: "ThrottlingException", Fault: smithy.FaultClient}),
	}
	for name, err := range throttles {
		var failure *native.Failure
		require.ErrorAs(t, Rejected(err), &failure, name)
		require.False(t, failure.ClientError, "%s: throttling isn't the request's fault", name)
		require.True(t, failure.Throttled, name)
		require.Equal(t, native.OutcomeRejected, failure.Outcome, "%s: AWS answered every attempt, so none applied", name)
		require.Contains(t, failure.Message, "AWS limited the rate of calls, so it changed nothing. Deploy again later", name)
		require.Contains(t, failure.Message, err.Error(), name)
	}

	var failure *native.Failure
	require.ErrorAs(t, Rejected(attempts(unavailable, throttling)), &failure)
	require.True(t, failure.Throttled)
	require.False(t, failure.ClientError)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome, "the 5xx may have reached AWS")
	require.Contains(t, failure.Message, "AWS limited the rate of calls, and an earlier attempt may have reached AWS")

	unknown := map[string]error{
		"after a 5xx":                attempts(unavailable, exists),
		"after a lost response":      attempts(lost, exists),
		"after a throttle and a 5xx": attempts(throttling, unavailable, exists),
		"used up the SDK's attempts": &retry.MaxAttemptsError{Attempt: 2, Err: invalid},
	}
	for name, err := range unknown {
		var failure *native.Failure
		require.ErrorAs(t, Rejected(err), &failure, name)
		require.False(t, failure.ClientError, name)
		require.False(t, failure.Conflict, name)
		require.False(t, failure.Throttled, "%s: an earlier attempt may have changed AWS", name)
		require.Equal(t, native.OutcomeUnknown, failure.Outcome, name)
		require.Contains(t, failure.Message, err.Error(), name)
	}

	for _, kept := range []error{
		nil,
		unavailable,
		attempts(invalid, unavailable),
		response(http.StatusFound, invalid),
		&smithy.GenericAPIError{Code: "InvalidParameterValue"},
		NotFound(attempts(unavailable, response(http.StatusNotFound, &smithy.GenericAPIError{Code: "DBInstanceNotFound"})), "DBInstanceNotFound"),
		&native.Failure{Message: "partly applied", Outcome: native.OutcomePartial},
	} {
		require.Equal(t, kept, Rejected(kept), "%v", kept)
	}
}

func Test_Retried(t *testing.T) {
	invalid := response(http.StatusBadRequest, &smithy.GenericAPIError{Code: "InvalidDBInstanceState"})
	unavailable := response(http.StatusServiceUnavailable, &smithy.GenericAPIError{Code: "ServiceUnavailable"})

	require.True(t, Retried(attempts(unavailable, invalid)))
	require.True(t, Retried(attempts(nil, invalid)), "an attempt without an error says nothing about what AWS did")
	require.True(t, Retried(&retry.MaxAttemptsError{Attempt: 3, Err: invalid}), "without the attempts, using them up shows a retry")
	require.False(t, Retried(attempts(invalid)))
	require.False(t, Retried(attempts(invalid, invalid)), "AWS answered every attempt with a 4xx, so none applied")
	require.False(t, Retried(&smithy.OperationError{Err: &attemptsError{err: invalid}}))
	require.False(t, Retried(invalid))
	require.False(t, Retried(nil))
}

func Test_RecordAttempts(t *testing.T) {
	stack := middleware.NewStack("call", smithyhttp.NewStackRequest)
	require.NoError(t, RecordAttempts(stack))
	require.Empty(t, stack.Finalize.List(), "a client that never retries has no attempts to keep")
}

func Test_Unapplied(t *testing.T) {
	for _, tt := range []struct {
		name      string
		err       error
		client    bool
		throttled bool
	}{
		{"a client fault", response(http.StatusBadRequest, &smithy.GenericAPIError{Code: "InvalidParameterValue", Message: "bad", Fault: smithy.FaultClient}), true, false},
		{"a throttle modeled as a client fault", response(http.StatusBadRequest, &smithy.GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded", Fault: smithy.FaultClient}), false, true},
		{"a throttle the SDK doesn't model", response(http.StatusBadRequest, &smithy.GenericAPIError{Code: "Throttling", Message: "Rate exceeded"}), false, true},
		{"a server error", response(http.StatusInternalServerError, &smithy.GenericAPIError{Code: "InternalFailure", Message: "failed", Fault: smithy.FaultServer}), false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var failure *native.Failure
			require.ErrorAs(t, Unapplied("failed to remove a member: "+tt.err.Error(), tt.err), &failure)
			require.Equal(t, native.OutcomeRejected, failure.Outcome)
			require.Equal(t, tt.client, failure.ClientError)
			require.Equal(t, tt.throttled, failure.Throttled)
			require.Contains(t, failure.Message, "failed to remove a member")
			if tt.throttled {
				require.True(t, strings.HasPrefix(failure.Message, "AWS limited the rate of calls, so it changed nothing. Deploy again later: "))
			}
		})
	}
}

// Test_ThrottleWith5xx checks a throttle AWS answers with a 5xx, such as EC2's RequestLimitExceeded or S3's SlowDown
// with 503: it applied nothing, as a throttle with a 4xx does.
func Test_ThrottleWith5xx(t *testing.T) {
	limit := response(http.StatusServiceUnavailable, &smithy.GenericAPIError{Code: "RequestLimitExceeded", Message: "Request limit exceeded."})
	slowDown := response(http.StatusServiceUnavailable, &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate."})
	invalid := response(http.StatusBadRequest, &smithy.GenericAPIError{Code: "InvalidParameterValue", Message: "bad"})
	unavailable := response(http.StatusServiceUnavailable, &smithy.GenericAPIError{Code: "ServiceUnavailable"})

	require.False(t, Retried(attempts(limit, limit, limit)), "a throttled attempt applied nothing")
	for _, err := range []error{limit, slowDown, attempts(limit, limit, limit), attempts(slowDown, slowDown)} {
		var failure *native.Failure
		require.ErrorAs(t, Rejected(err), &failure, "%v", err)
		require.True(t, failure.Throttled, "%v", err)
		require.False(t, failure.ClientError, "%v", err)
		require.Equal(t, native.OutcomeRejected, failure.Outcome, "%v", err)
	}

	var failure *native.Failure
	require.ErrorAs(t, Rejected(attempts(limit, invalid)), &failure)
	require.True(t, failure.ClientError, "AWS throttled the first attempt, so the 400 shows what it does with the call")
	require.Equal(t, native.OutcomeRejected, failure.Outcome)

	require.ErrorAs(t, Rejected(attempts(unavailable, limit)), &failure)
	require.True(t, failure.Throttled)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome, "the first 503 may have reached AWS")
}

// Test_RejectedRead checks that the error of a call that only reads is sorted by AWS's last answer, however the SDK
// retried it, because a read changes nothing.
func Test_RejectedRead(t *testing.T) {
	unavailable := response(http.StatusServiceUnavailable, &smithy.GenericAPIError{Code: "ServiceUnavailable"})
	denied := response(http.StatusForbidden, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"})
	throttling := response(http.StatusBadRequest, &smithy.GenericAPIError{Code: "Throttling", Message: "Rate exceeded"})

	var failure *native.Failure
	require.ErrorAs(t, Rejected(attempts(unavailable, denied)), &failure)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome, "a change may have reached AWS")

	require.ErrorAs(t, RejectedRead(attempts(unavailable, denied)), &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Equal(t, attempts(unavailable, denied).Error(), failure.Message)

	require.ErrorAs(t, RejectedRead(attempts(unavailable, throttling)), &failure)
	require.True(t, failure.Throttled)
	require.False(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.NotContains(t, failure.Message, "earlier attempt")

	for _, kept := range []error{nil, unavailable, attempts(denied, unavailable), NotFound(attempts(unavailable, denied), "AccessDenied")} {
		require.Equal(t, kept, RejectedRead(kept), "%v", kept)
	}
}

// Test_Unconfirmed checks that a retried change whose confirming read failed has an unknown outcome, even when the read
// failed with a 4xx, which alone reads as a client fault, and that it is throttled only when AWS throttled the read.
func Test_Unconfirmed(t *testing.T) {
	change := attempts(response(http.StatusServiceUnavailable, &smithy.GenericAPIError{Code: "ServiceUnavailable"}), response(http.StatusBadRequest, &smithy.GenericAPIError{Code: "InvalidDBClusterStateFault"}))
	denied := response(http.StatusForbidden, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"})
	throttling := response(http.StatusBadRequest, &smithy.GenericAPIError{Code: "Throttling", Message: "Rate exceeded"})

	for read, throttled := range map[error]bool{denied: false, throttling: true} {
		var failure *native.Failure
		require.ErrorAs(t, Unconfirmed("delete", change, read), &failure)
		require.Equal(t, native.OutcomeUnknown, failure.Outcome)
		require.False(t, failure.ClientError)
		require.Equal(t, throttled, failure.Throttled)
		require.Contains(t, failure.Message, "AWS answered a retry of the delete with")
		require.Contains(t, failure.Message, "whether an earlier attempt started the delete failed")
	}
}

// Test_Throttled checks that a throttle is told from AWS's error or from a failure that says so, such as one Rejected
// made, so a handler that builds its own failure from either keeps the 429.
func Test_Throttled(t *testing.T) {
	throttling := response(http.StatusBadRequest, &smithy.GenericAPIError{Code: "Throttling", Message: "Rate exceeded"})
	denied := response(http.StatusForbidden, &smithy.GenericAPIError{Code: "AccessDenied"})
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"AWS's throttle", throttling, true},
		{"a wrapped throttle", fmt.Errorf("read: %w", throttling), true},
		{"a throttled failure", Rejected(throttling), true},
		{"a failure that isn't throttled", Rejected(denied), false},
		{"another AWS error", denied, false},
		{"no error", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, Throttled(tt.err))
		})
	}
}

func Test_StartError(t *testing.T) {
	unavailable := response(http.StatusServiceUnavailable, &smithy.GenericAPIError{Code: "ServiceUnavailable"})
	exists := response(http.StatusBadRequest, &smithy.GenericAPIError{Code: "TenantDatabaseAlreadyExists", Fault: smithy.FaultClient})
	throttle := response(http.StatusServiceUnavailable, &smithy.GenericAPIError{Code: "RequestLimitExceeded"})
	invalid := response(http.StatusBadRequest, &smithy.GenericAPIError{Code: "ValidationException"})
	read := func(operation string, errs ...error) error {
		return &smithy.OperationError{ServiceID: "Fake", OperationName: operation, Err: &attemptsError{err: errs[len(errs)-1], attempts: errs}}
	}

	var failure *native.Failure
	require.ErrorAs(t, StartError(attempts(unavailable, exists)), &failure)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome, "the first attempt of the create may have reached AWS")

	require.ErrorAs(t, StartError(attempts(throttle)), &failure)
	require.True(t, failure.Throttled)
	require.Equal(t, native.OutcomeRejected, failure.Outcome, "AWS throttled the change, so it changed nothing")

	require.ErrorAs(t, StartError(attempts(unavailable, throttle)), &failure)
	require.True(t, failure.Throttled)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome, "the first attempt may have reached AWS")

	kept := map[string]error{
		"a read before any change applied nothing, however the SDK retried it": read("GetDataLakeSettings", unavailable, invalid),
		"a batch read": read("BatchGetProjects", unavailable, invalid),
		"a read may check a change the start call made, so it can't show AWS changed nothing": read("DescribeInstances", throttle),
		"not found": fmt.Errorf("%w: %w", native.ErrNotFound, attempts(unavailable, exists)),
		"without a retry, AWS's answer shows it changed nothing": invalid,
		"a handler's own failure":                                &native.Failure{Message: "busy", Conflict: true},
	}
	for name, err := range kept {
		require.Same(t, err, StartError(err), name)
	}
	require.NoError(t, StartError(nil))
}

func Test_CreateOutcome(t *testing.T) {
	id, err := CreateOutcome("id-1", response(http.StatusBadRequest, &smithy.GenericAPIError{Code: "InvalidParameterValue"}))
	require.Empty(t, id, "AWS rejected the call, so it made nothing")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)

	id, err = CreateOutcome("id-1", &smithy.GenericAPIError{Code: "Invalid", Fault: smithy.FaultClient})
	require.Empty(t, id, "a client fault without a status made nothing")
	require.Error(t, err)

	id, err = CreateOutcome("id-1", errors.New("connection reset"))
	require.Equal(t, "id-1", id, "AWS may have applied the call")
	require.False(t, errors.As(err, &failure))

	id, err = CreateOutcome("id-1", response(http.StatusInternalServerError, &smithy.GenericAPIError{Code: "InternalError"}))
	require.Equal(t, "id-1", id)
	require.Error(t, err)
}
