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

package redshiftserverless

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/redshiftserverless"
	"github.com/aws/aws-sdk-go-v2/service/redshiftserverless/types"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// schedule is a nightly snapshot of the namespace analytics, from 2030.
var schedule = map[string]any{
	"ScheduledActionName": "nightly",
	"NamespaceName":       "analytics",
	"RoleArn":             scheduleTestRole,
	"Schedule":            map[string]any{"Cron": "0 2 * * ? *"},
	"TargetAction": map[string]any{"CreateSnapshot": map[string]any{
		"NamespaceName":      "analytics",
		"SnapshotNamePrefix": "rs-prefix",
		"RetentionPeriod":    7,
		"Tags":               []any{map[string]any{"Key": "team", "Value": "data"}},
	}},
	"StartTime":                  "2030-01-01T00:00:00.75Z",
	"ScheduledActionDescription": "nightly snapshot",
}

func newScheduleAPI() *scheduleFake {
	store := awsfake.NewCloudControl()
	addScheduleNamespaces(store)
	return newScheduleFake(store)
}

func Test_Suite_ScheduledAction(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    scheduledActionType,
		Schema:      readFile(t, "aws-redshiftserverless-scheduledaction.json"),
		Metadata:    readFile(t, "aws-redshiftserverless-scheduledaction.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addScheduleNamespaces(store)
			return NewScheduledAction(newScheduleFake(store))
		},
		Properties:       schedule,
		Identifier:       "nightly",
		WriteOnly:        []string{"TargetAction/CreateSnapshot/SnapshotNamePrefix"},
		Changed:          with(schedule, map[string]any{"Schedule": map[string]any{"Cron": "0 3 * * ? *"}, "Enabled": false}),
		Removable:        "ScheduledActionDescription",
		CreateOnlyChange: with(schedule, map[string]any{"NamespaceName": "reports"}),
		InvalidUpdate:    []map[string]any{with(schedule, map[string]any{"StartTime": nil})},
		Invalid: []map[string]any{
			with(schedule, map[string]any{"ScheduledActionName": "Nightly"}),
			with(schedule, map[string]any{"NamespaceName": "an"}),
			with(schedule, map[string]any{"RoleArn": "redshift-scheduler"}),
			with(schedule, map[string]any{"Schedule": map[string]any{"Cron": "cron(0 2 * * ? *)", "At": "2030-01-01T00:00:00Z"}}),
			with(schedule, map[string]any{"Schedule": map[string]any{}}),
			with(schedule, map[string]any{"Schedule": map[string]any{"At": "tomorrow"}}),
			with(schedule, map[string]any{"TargetAction": map[string]any{"CreateSnapshot": map[string]any{"NamespaceName": "analytics", "SnapshotNamePrefix": "n", "RetentionPeriod": 1.5}}}),
			with(schedule, map[string]any{"TargetAction": map[string]any{"CreateSnapshot": map[string]any{"NamespaceName": "analytics", "SnapshotNamePrefix": strings.Repeat("n", 236)}}}),
			with(schedule, map[string]any{"TargetAction": map[string]any{"CreateSnapshot": map[string]any{"NamespaceName": "analytics", "SnapshotNamePrefix": "n", "Tags": []any{"team"}}}}),
			with(schedule, map[string]any{"TargetAction": map[string]any{}}),
			with(schedule, map[string]any{"StartTime": "2030-13-01T00:00:00Z"}),
			// AWS keeps a one-time schedule's time only to the second.
			with(schedule, map[string]any{"Schedule": map[string]any{"At": "2031-01-01T00:00:00.5Z"}}),
			with(schedule, map[string]any{"Enabled": "yes"}),
		},
		EmptyRejected: []string{
			"NamespaceName", "RoleArn", "Schedule/Cron", "StartTime",
			"TargetAction/CreateSnapshot/NamespaceName", "TargetAction/CreateSnapshot/SnapshotNamePrefix",
		},
		API: scheduleAPI,
	})
}

// patchFor returns the patch of an update from current to desired.
func patchFor(t *testing.T, current map[string]any, desired map[string]any) jsondiff.Patch {
	t.Helper()
	patch, err := jsondiff.Compare(current, desired)
	require.NoError(t, err)
	return patch
}

// createdSchedule creates the scheduled action properties give, and returns what AWS has.
func createdSchedule(t *testing.T, h *ScheduledAction, properties map[string]any) map[string]any {
	t.Helper()
	id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: properties})
	require.NoError(t, err)
	current, err := h.Read(t.Context(), native.RegionScope(region), id)
	require.NoError(t, err)
	return current
}

// asTemplate returns what AWS read, with the snapshot name prefix the template sets and AWS doesn't return, as the
// template of an update that changes nothing else.
func asTemplate(current map[string]any) map[string]any {
	out := with(current, nil)
	target := out["TargetAction"].(map[string]any)["CreateSnapshot"].(map[string]any)
	snapshot := with(target, map[string]any{"SnapshotNamePrefix": "rs-prefix"})
	out["TargetAction"] = map[string]any{"CreateSnapshot": snapshot}
	return out
}

func Test_ScheduledAction_Read(t *testing.T) {
	h := NewScheduledAction(newScheduleAPI())
	current := createdSchedule(t, h, with(schedule, map[string]any{"Schedule": map[string]any{"At": "2031-02-03T04:05:06Z"}, "Enabled": false}))
	require.Equal(t, map[string]any{"At": "2031-02-03T04:05:06Z"}, current["Schedule"])
	require.Equal(t, false, current["Enabled"])
	require.Equal(t, "DISABLED", current["State"])
	require.Equal(t, "2030-01-01T00:00:00.75Z", current["StartTime"], "AWS keeps a start time to the fraction of a second")
	require.NotEmpty(t, current["ScheduledActionUuid"])
	require.Equal(t, map[string]any{"CreateSnapshot": map[string]any{
		"NamespaceName": "analytics", "RetentionPeriod": 7, "Tags": []any{map[string]any{"Key": "team", "Value": "data"}},
	}}, current["TargetAction"], "AWS doesn't return the snapshot name prefix")

	enabled := createdSchedule(t, h, with(schedule, map[string]any{"ScheduledActionName": "once", "Schedule": map[string]any{"At": "2031-02-03T04:05:06"}, "Enabled": true}))
	require.Equal(t, []any{"2031-02-03T04:05:06Z"}, enabled["NextInvocations"])
	require.Equal(t, true, enabled["Enabled"])
	disabled := createdSchedule(t, h, with(schedule, map[string]any{"ScheduledActionName": "default"}))
	require.Equal(t, false, disabled["Enabled"], "AWS disables an action whose template leaves Enabled out")
	require.Equal(t, map[string]any{"Cron": "0 2 * * ? *"}, disabled["Schedule"], "AWS returns a cron expression without its parentheses")

	for _, bad := range []string{"", "Nightly", "a|b"} {
		_, err := h.Read(t.Context(), native.RegionScope(region), bad)
		_ = requireFailure(t, err, native.OutcomeRejected, false)
		_ = requireFailure(t, h.Delete(t.Context(), native.RegionScope(region), bad), native.OutcomeRejected, false)
	}
	_, err := h.Read(t.Context(), native.RegionScope(region), "missing")
	require.ErrorIs(t, err, native.ErrNotFound)
}

func Test_ScheduledAction_Equivalent(t *testing.T) {
	for _, tc := range []struct {
		path, template, stored string
		want                   bool
	}{
		{"StartTime", "2030-01-01T00:00:00", "2030-01-01T00:00:00Z", true},
		{"EndTime", "2030-01-01T02:00:00+02:00", "2030-01-01T00:00:00Z", true},
		{"Schedule/At", "2030-01-01T00:00:00Z", "2030-01-01T00:00:01Z", false},
		{"StartTime", "2030-01-01T00:00:00.750Z", "2030-01-01T00:00:00.75Z", true},
		{"StartTime", "2030-01-01T00:00:00.5Z", "2030-01-01T00:00:00Z", false},
		{"Schedule/Cron", "(0 2 * * ? *)", "0 2 * * ? *", true},
		{"Schedule/Cron", "cron(0  2 * * ? *)", "0 2 * * ? *", true},
		{"Schedule/Cron", "(0 2 * * ? *)", "0 3 * * ? *", false},
		{"ScheduledActionDescription", "a", "a", false},
		{"StartTime", "soon", "2030-01-01T00:00:00Z", false},
	} {
		require.Equal(t, tc.want, scheduleEquivalent(tc.path, tc.template, tc.stored), "%s %q %q", tc.path, tc.template, tc.stored)
	}
	require.False(t, scheduleEquivalent("StartTime", 5, "2030-01-01T00:00:00Z"))
	require.False(t, scheduleEquivalent("StartTime", "2030-01-01T00:00:00Z", 5))
}

func Test_ScheduledAction_Create(t *testing.T) {
	api := newScheduleAPI()
	h := NewScheduledAction(api)
	createdSchedule(t, h, schedule)

	_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: schedule})
	require.Contains(t, requireFailure(t, err, native.OutcomeUnknown, false), "an earlier attempt of this deploy may have made", "the action may be the one an earlier attempt made")

	id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: with(schedule, map[string]any{"ScheduledActionName": "other", "NamespaceName": "missing"})})
	require.Empty(t, id)
	require.ErrorContains(t, err, notFound, "AWS has no such namespace")

	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: with(schedule, map[string]any{"ScheduledActionName": nil})})
	_ = requireFailure(t, err, native.OutcomeRejected, false)
	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: with(schedule, map[string]any{"ScheduledActionName": "other", "TargetAction": nil})})
	_ = requireFailure(t, err, native.OutcomeRejected, false)
	require.Equal(t, 3, api.calls["CreateScheduledAction"], "a template without every required value is never sent")
}

// Test_ScheduledAction_CreateConflict checks a create AWS answers with ConflictException for an action it doesn't
// have: AWS changed nothing, so UCP answers 409, and when the read that would tell fails, the outcome is unknown.
func Test_ScheduledAction_CreateConflict(t *testing.T) {
	api := newScheduleAPI()
	api.errs["CreateScheduledAction"] = fault(conflict, "busy")
	id, err := NewScheduledAction(api).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: schedule})
	require.Empty(t, id)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Conflict)
	require.Contains(t, failure.Message, "AWS answered the create of the scheduled action with a conflict, so it changed nothing")

	api.errs["GetScheduledAction"] = fault("ThrottlingException", "slow down")
	id, err = NewScheduledAction(api).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: schedule})
	require.Equal(t, "nightly", id)
	require.ErrorAs(t, err, &failure)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome)
	require.True(t, failure.Throttled)
}

func Test_ScheduledAction_Update(t *testing.T) {
	api := newScheduleAPI()
	h := NewScheduledAction(api)
	current := asTemplate(createdSchedule(t, h, schedule))
	update := func(desired map[string]any) error {
		return h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "nightly", Current: current, Desired: desired, Patch: patchFor(t, current, desired)})
	}

	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "nightly", Current: current, Desired: schedule}))
	require.Zero(t, api.calls["UpdateScheduledAction"], "a template the update doesn't change sends nothing")

	require.NoError(t, update(with(current, map[string]any{"Enabled": true, "ScheduledActionDescription": "changed"})))
	require.Equal(t, &redshiftserverless.UpdateScheduledActionInput{ScheduledActionName: aws.String("nightly"), Enabled: aws.Bool(true), ScheduledActionDescription: aws.String("changed")}, api.lastUpdate,
		"the update sends only what changed")

	current, _ = h.Read(t.Context(), native.RegionScope(region), "nightly")
	current = asTemplate(current)
	require.NoError(t, update(with(current, map[string]any{"Enabled": nil, "ScheduledActionDescription": nil})))
	require.Equal(t, aws.Bool(false), api.lastUpdate.Enabled, "a removed Enabled is AWS's default")
	require.Equal(t, aws.String(""), api.lastUpdate.ScheduledActionDescription, "a removed description is cleared")
	current, _ = h.Read(t.Context(), native.RegionScope(region), "nightly")
	require.NotContains(t, current, "ScheduledActionDescription")
	current = asTemplate(current)

	calls := api.calls["UpdateScheduledAction"]
	err := update(with(current, map[string]any{"StartTime": nil}))
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, false), "AWS has no call that removes it")
	err = update(with(current, map[string]any{"RoleArn": nil}))
	_ = requireFailure(t, err, native.OutcomeRejected, false)
	require.Equal(t, calls, api.calls["UpdateScheduledAction"], "nothing is sent for an update AWS can't make")

	require.NoError(t, update(with(current, map[string]any{"EndTime": "2040-01-01T00:00:00Z", "RoleArn": "arn:aws:iam::" + account + ":role/other", "TargetAction": map[string]any{"CreateSnapshot": map[string]any{"NamespaceName": "reports", "SnapshotNamePrefix": "r"}}})))
	require.Equal(t, time.Date(2040, 1, 1, 0, 0, 0, 0, time.UTC), *api.lastUpdate.EndTime)
	require.NotNil(t, api.lastUpdate.TargetAction)
	require.Nil(t, api.lastUpdate.Schedule)

	api.errs["UpdateScheduledAction"] = fault(notFound, "gone")
	require.ErrorIs(t, update(with(current, map[string]any{"Enabled": true})), native.ErrNotFound)
	api.errs["UpdateScheduledAction"] = fault(conflict, "busy")
	var failure *native.Failure
	require.ErrorAs(t, update(with(current, map[string]any{"Enabled": true})), &failure)
	require.True(t, failure.Conflict)
}

func Test_ScheduledAction_DeleteAndProgress(t *testing.T) {
	api := newScheduleAPI()
	h := NewScheduledAction(api)
	require.ErrorIs(t, h.Delete(t.Context(), native.RegionScope(region), "nightly"), native.ErrNotFound)
	createdSchedule(t, h, schedule)
	progress, err := h.Progress(t.Context(), native.RegionScope(region), "nightly", native.OperationCreate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{Done: true, State: "DISABLED"}, progress)
	progress, err = h.Progress(t.Context(), native.RegionScope(region), "nightly", native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "DISABLED", Waiting: "deleted"}, progress)
	require.NoError(t, h.Delete(t.Context(), native.RegionScope(region), "nightly"))
	_, err = h.Progress(t.Context(), native.RegionScope(region), "nightly", native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
}

func Test_ScheduledAction_List(t *testing.T) {
	api := newScheduleAPI()
	h := NewScheduledAction(api)
	for i := range 5 {
		createdSchedule(t, h, with(schedule, map[string]any{"ScheduledActionName": "sa-" + strconv.Itoa(i)}))
	}
	resources, err := h.List(t.Context(), native.RegionScope(region))
	require.NoError(t, err)
	require.Len(t, resources, 5, "every action, across pages")
	require.Equal(t, "sa-0", resources[0].Identifier)
	require.Equal(t, "analytics", resources[0].Properties["NamespaceName"])

	resources, err = NewScheduledAction(&deletedWhileListed{scheduleFake: api}).List(t.Context(), native.RegionScope(region))
	require.NoError(t, err)
	require.Len(t, resources, 4, "an action deleted between the list and its read is left out")

	api.errs["GetScheduledAction"] = fault("ThrottlingException", "slow down")
	_, err = h.List(t.Context(), native.RegionScope(region))
	require.ErrorContains(t, err, "ThrottlingException")
	api.errs["ListScheduledActions"] = fault("ThrottlingException", "slow down")
	_, err = h.List(t.Context(), native.RegionScope(region))
	require.ErrorContains(t, err, "ThrottlingException")
}

// deletedWhileListed answers a read of the action sa-0 as AWS does once it is deleted after AWS listed it.
type deletedWhileListed struct {
	*scheduleFake
}

func (d *deletedWhileListed) GetScheduledAction(ctx context.Context, in *redshiftserverless.GetScheduledActionInput, opts ...func(*redshiftserverless.Options)) (*redshiftserverless.GetScheduledActionOutput, error) {
	if aws.ToString(in.ScheduledActionName) == "sa-0" {
		return nil, fault(notFound, "Scheduled action sa-0 not found")
	}
	return d.scheduleFake.GetScheduledAction(ctx, in, opts...)
}

// Test_ScheduledAction_Parse checks the template values the handler rejects, and the forms it takes.
func Test_ScheduledAction_Parse(t *testing.T) {
	in, err := parseScheduledAction(with(schedule, map[string]any{"TargetAction": map[string]any{"CreateSnapshot": map[string]any{"NamespaceName": "analytics", "SnapshotNamePrefix": "n", "RetentionPeriod": float64(3)}}}))
	require.NoError(t, err)
	require.Equal(t, aws.Int32(3), in.target.(*types.TargetActionMemberCreateSnapshot).Value.RetentionPeriod)
	for name, properties := range map[string]map[string]any{
		"Schedule/At":         with(schedule, map[string]any{"Schedule": map[string]any{"At": ""}}),
		"Schedule":            with(schedule, map[string]any{"Schedule": "cron(0 2 * * ? *)"}),
		"TargetAction":        with(schedule, map[string]any{"TargetAction": map[string]any{"CreateSnapshot": map[string]any{"NamespaceName": "analytics"}}}),
		"CreateSnapshot/Tags": with(schedule, map[string]any{"TargetAction": map[string]any{"CreateSnapshot": map[string]any{"NamespaceName": "analytics", "SnapshotNamePrefix": "n", "Tags": "team"}}}),
		"RetentionPeriod":     with(schedule, map[string]any{"TargetAction": map[string]any{"CreateSnapshot": map[string]any{"NamespaceName": "analytics", "SnapshotNamePrefix": "n", "RetentionPeriod": "7"}}}),
		"Description":         with(schedule, map[string]any{"ScheduledActionDescription": 5}),
	} {
		_, err := parseScheduledAction(properties)
		require.Error(t, err, name)
	}
	_, err = parseScheduledAction(with(schedule, map[string]any{"ScheduledActionDescription": ""}))
	require.NoError(t, err, "AWS takes an empty description")
	require.Equal(t, "0 2 * * ? *", scheduleCron(" cron(0  2 * * ? *) "))
}

// Test_ScheduledAction_CreateSentOnce checks that a create whose first answer was lost, which AWS may have applied, is
// never sent again, so AWS's answer to a retry, ConflictException for the action the first attempt made, never reads
// as AWS rejecting it.
func Test_ScheduledAction_CreateSentOnce(t *testing.T) {
	calls := map[string]int{}
	transport := scheduleTransport(func(req *http.Request) (*http.Response, error) {
		action := strings.TrimPrefix(req.Header.Get("X-Amz-Target"), "RedshiftServerless.")
		calls[action]++
		status, code := http.StatusBadRequest, conflict
		if calls[action] == 1 {
			status, code = http.StatusInternalServerError, "InternalServerException"
		}
		body := `{"__type":"` + code + `","message":"m"}`
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/x-amz-json-1.1"}, "X-Amzn-Errortype": {code}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	api := redshiftserverless.NewFromConfig(aws.Config{
		Region:      region,
		Credentials: credentials.NewStaticCredentialsProvider("AKIATEST", "test", ""),
		HTTPClient:  &http.Client{Transport: transport},
	})
	id, err := NewScheduledAction(api).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: schedule})
	require.Error(t, err)
	require.False(t, errors.As(err, new(*native.Failure)), "AWS may have made the action, so the outcome is unknown: %v", err)
	require.Equal(t, "nightly", id)
	require.Equal(t, 1, calls["CreateScheduledAction"])
}

// scheduleTransport answers each HTTP request with a function.
type scheduleTransport func(*http.Request) (*http.Response, error)

func (f scheduleTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// Test_ScheduledAction_Edges checks a read AWS answers with another action, templates a create or an update checks
// before any call, and an update of the start time.
func Test_ScheduledAction_Edges(t *testing.T) {
	api := newScheduleAPI()
	h := NewScheduledAction(api)
	current := asTemplate(createdSchedule(t, h, schedule))
	_, err := NewScheduledAction(&otherAction{scheduleFake: api}).Read(t.Context(), native.RegionScope(region), "nightly")
	require.ErrorIs(t, err, native.ErrNotFound, "AWS answers with another action")

	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: with(schedule, map[string]any{"ScheduledActionName": "other", "RoleArn": 5})})
	_ = requireFailure(t, err, native.OutcomeRejected, false)
	require.Equal(t, 1, api.calls["CreateScheduledAction"])

	desired := with(current, map[string]any{"Schedule": map[string]any{"Cron": ""}})
	err = h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "nightly", Current: current, Desired: desired, Patch: patchFor(t, current, desired)})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, false), "Schedule/Cron can't be empty")
	require.Zero(t, api.calls["UpdateScheduledAction"])

	desired = with(current, map[string]any{"StartTime": "2031-01-01T00:00:00Z"})
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "nightly", Current: current, Desired: desired, Patch: patchFor(t, current, desired)}))
	require.Equal(t, time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC), *api.lastUpdate.StartTime)
	require.Nil(t, api.lastUpdate.EndTime)
}

// otherAction answers every read with the action monthly.
type otherAction struct {
	*scheduleFake
}

func (o *otherAction) GetScheduledAction(ctx context.Context, in *redshiftserverless.GetScheduledActionInput, opts ...func(*redshiftserverless.Options)) (*redshiftserverless.GetScheduledActionOutput, error) {
	out, err := o.scheduleFake.GetScheduledAction(ctx, in, opts...)
	if err == nil {
		out.ScheduledAction.ScheduledActionName = aws.String("monthly")
	}
	return out, err
}
