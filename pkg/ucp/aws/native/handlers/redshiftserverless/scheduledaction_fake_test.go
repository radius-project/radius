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
	"cmp"
	"context"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/redshiftserverless"
	"github.com/aws/aws-sdk-go-v2/service/redshiftserverless/types"
	"github.com/google/uuid"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	// scheduleNamespaceType keeps the fake's namespaces in the store, apart from the scheduled actions the handler
	// serves.
	scheduleNamespaceType = "AWS::RedshiftServerless::Namespace"

	// scheduleTestRole is a role the scheduler can assume.
	scheduleTestRole = "arn:aws:iam::" + account + ":role/redshift-scheduler"
)

// scheduleCronMinutes is the minutes field of a cron expression that runs at most once an hour: one minute.
var scheduleCronMinutes = regexp.MustCompile(`^[0-9]{1,2}$`)

// addScheduleNamespaces adds the fake's namespaces to store.
func addScheduleNamespaces(store *awsfake.CloudControl) {
	for _, name := range []string{"analytics", "reports"} {
		store.Put(scheduleNamespaceType, name, map[string]any{"NamespaceName": name})
	}
}

// scheduleFake is an in-memory Redshift Serverless API for scheduled actions. It keeps them in an awsfake store, in
// the type's property format, so the suite's Cloud Control sees the same resources, and the namespaces under
// scheduleNamespaceType. It follows the rules in scheduleAPI, and where AWS's docs are silent it takes the side that is
// harder for the handler: it lists actions in pages of two. As AWS did in a run against real AWS, it rejects a one-time
// action in the past, a start after the end, and a name AWS already has, makes an action disabled unless enabled is
// set, keeps a start or end time to the fraction of a second and a one-time schedule's time only to the second, and
// returns a cron expression without its parentheses and no snapshot name prefix.
type scheduleFake struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	errs  map[string]error
	calls map[string]int

	// lastUpdate is the input of the last update.
	lastUpdate *redshiftserverless.UpdateScheduledActionInput
}

var _ ScheduledActionAPI = (*scheduleFake)(nil)

func newScheduleFake(store *awsfake.CloudControl) *scheduleFake {
	return &scheduleFake{store: store, errs: map[string]error{}, calls: map[string]int{}}
}

func (f *scheduleFake) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

// checkCron checks that a cron expression is six fields in parentheses and runs at most once an hour. AWS rejects the
// cron() form other AWS schedules take.
func checkCron(r *rules, cron string) {
	r.check(strings.HasPrefix(cron, "(") && strings.HasSuffix(cron, ")"), validation, "Invalid cron schedule expression")
	fields := strings.Fields(strings.TrimSuffix(strings.TrimPrefix(cron, "("), ")"))
	r.check(len(fields) == 6, validation, "Invalid cron expression")
	r.check(len(fields) == 6 && scheduleCronMinutes.MatchString(fields[0]), validation, "Schedule invocations must be separated by at least one hour")
}

// checkSchedule checks a schedule: exactly one member, and a one-time action in the future.
func checkSchedule(r *rules, schedule types.Schedule) {
	switch s := schedule.(type) {
	case *types.ScheduleMemberAt:
		r.check(s.Value.After(time.Now()), validation, "The at time must be in the future")
	case *types.ScheduleMemberCron:
		checkCron(r, s.Value)
	default:
		r.check(false, validation, "schedule must set one member")
	}
}

// checkTarget checks a target action: a snapshot of a namespace AWS has, with a prefix of 1 to 235 characters.
func (f *scheduleFake) checkTarget(r *rules, target types.TargetAction) {
	snapshot, ok := target.(*types.TargetActionMemberCreateSnapshot)
	r.check(ok, validation, "targetAction must set CreateSnapshot")
	if !ok {
		return
	}
	namespace, prefix := aws.ToString(snapshot.Value.NamespaceName), aws.ToString(snapshot.Value.SnapshotNamePrefix)
	r.check(scheduleNamespace.MatchString(namespace), validation, "Invalid namespaceName")
	r.check(len(prefix) >= 1 && len(prefix) <= schedulePrefixMax, validation, "snapshotNamePrefix must be 1 to 235 characters")
	r.check(len(snapshot.Value.Tags) <= scheduleTagsMax, validation, "tags must have at most 200 items")
	r.check(f.store.Resource(scheduleNamespaceType, namespace) != nil, notFound, "Namespace "+namespace+" not found")
}

// checkTimes checks that the start is before the end.
func checkTimes(r *rules, start *time.Time, end *time.Time) {
	r.check(start == nil || end == nil || start.Before(*end), validation, "startTime must be before endTime")
}

// storedSchedule returns a scheduled action's properties as the fake keeps them.
func storedSchedule(name string, namespace string, role string, schedule types.Schedule, target types.TargetAction, enabled bool, start *time.Time, end *time.Time, description *string) map[string]any {
	state := types.StateActive
	if !enabled {
		state = types.StateDisabled
	}
	// AWS keeps a cron expression without its parentheses, and a one-time schedule's time only to the second.
	switch v := schedule.(type) {
	case *types.ScheduleMemberCron:
		schedule = &types.ScheduleMemberCron{Value: scheduleCron(v.Value)}
	case *types.ScheduleMemberAt:
		schedule = &types.ScheduleMemberAt{Value: v.Value.Truncate(time.Second)}
	}
	props := scheduleProperties(&types.ScheduledActionResponse{
		ScheduledActionName:        aws.String(name),
		NamespaceName:              aws.String(namespace),
		RoleArn:                    aws.String(role),
		Schedule:                   schedule,
		TargetAction:               target,
		State:                      state,
		StartTime:                  start,
		EndTime:                    end,
		ScheduledActionDescription: description,
		ScheduledActionUuid:        aws.String(uuid.NewSHA1(uuid.NameSpaceOID, []byte(name)).String()),
	})
	// The fake keeps the snapshot name prefix, which AWS keeps but doesn't return.
	if snapshot, ok := target.(*types.TargetActionMemberCreateSnapshot); ok {
		props["TargetAction"].(map[string]any)["CreateSnapshot"].(map[string]any)["SnapshotNamePrefix"] = aws.ToString(snapshot.Value.SnapshotNamePrefix)
	}
	return props
}

// response returns the scheduled action with the name as AWS returns it.
func (f *scheduleFake) response(name string) *types.ScheduledActionResponse {
	props := f.store.Resource(scheduledActionType, name)
	in, _ := parseScheduledAction(props)
	state := types.StateActive
	if enabled, ok := props["Enabled"].(bool); ok && !enabled {
		state = types.StateDisabled
	}
	out := &types.ScheduledActionResponse{
		ScheduledActionName:        aws.String(name),
		NamespaceName:              in.namespace,
		RoleArn:                    in.role,
		Schedule:                   in.schedule,
		TargetAction:               in.target,
		State:                      state,
		StartTime:                  in.start,
		EndTime:                    in.end,
		ScheduledActionDescription: in.description,
		ScheduledActionUuid:        aws.String(awsapi.String(props, "ScheduledActionUuid")),
	}
	if at, ok := in.schedule.(*types.ScheduleMemberAt); ok && state == types.StateActive {
		out.NextInvocations = []time.Time{at.Value}
	}
	// AWS returns a cron expression without its parentheses, and no snapshot name prefix.
	if cron, ok := in.schedule.(*types.ScheduleMemberCron); ok {
		out.Schedule = &types.ScheduleMemberCron{Value: scheduleCron(cron.Value)}
	}
	if snapshot, ok := in.target.(*types.TargetActionMemberCreateSnapshot); ok {
		value := snapshot.Value
		value.SnapshotNamePrefix = nil
		out.TargetAction = &types.TargetActionMemberCreateSnapshot{Value: value}
	}
	return out
}

func (f *scheduleFake) CreateScheduledAction(ctx context.Context, in *redshiftserverless.CreateScheduledActionInput, _ ...func(*redshiftserverless.Options)) (*redshiftserverless.CreateScheduledActionOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateScheduledAction"); err != nil {
		return nil, err
	}
	r := &rules{}
	name, namespace := aws.ToString(in.ScheduledActionName), aws.ToString(in.NamespaceName)
	r.check(in.ScheduledActionName != nil && in.NamespaceName != nil && in.RoleArn != nil && in.Schedule != nil && in.TargetAction != nil, validation,
		"scheduledActionName, namespaceName, roleArn, schedule, and targetAction are required")
	r.check(scheduleName.MatchString(name), validation, "Invalid scheduledActionName")
	r.check(scheduleNamespace.MatchString(namespace), validation, "Invalid namespaceName")
	checkSchedule(r, in.Schedule)
	checkTimes(r, in.StartTime, in.EndTime)
	r.check(f.store.Resource(scheduleNamespaceType, namespace) != nil, notFound, "Namespace "+namespace+" not found")
	f.checkTarget(r, in.TargetAction)
	r.check(f.store.Resource(scheduledActionType, name) == nil, conflict, "Scheduled action "+name+" already exists")
	if r.err != nil {
		return nil, r.err
	}
	f.store.Put(scheduledActionType, name, storedSchedule(name, namespace, aws.ToString(in.RoleArn), in.Schedule, in.TargetAction, aws.ToBool(cmp.Or(in.Enabled, aws.Bool(false))), in.StartTime, in.EndTime, in.ScheduledActionDescription))
	return &redshiftserverless.CreateScheduledActionOutput{ScheduledAction: f.response(name)}, nil
}

func (f *scheduleFake) GetScheduledAction(ctx context.Context, in *redshiftserverless.GetScheduledActionInput, _ ...func(*redshiftserverless.Options)) (*redshiftserverless.GetScheduledActionOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetScheduledAction"); err != nil {
		return nil, err
	}
	r := &rules{}
	name := aws.ToString(in.ScheduledActionName)
	r.check(scheduleName.MatchString(name), validation, "Invalid scheduledActionName")
	r.check(f.store.Resource(scheduledActionType, name) != nil, notFound, "Scheduled action "+name+" not found")
	if r.err != nil {
		return nil, r.err
	}
	return &redshiftserverless.GetScheduledActionOutput{ScheduledAction: f.response(name)}, nil
}

func (f *scheduleFake) UpdateScheduledAction(ctx context.Context, in *redshiftserverless.UpdateScheduledActionInput, _ ...func(*redshiftserverless.Options)) (*redshiftserverless.UpdateScheduledActionOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("UpdateScheduledAction"); err != nil {
		return nil, err
	}
	f.lastUpdate = in
	r := &rules{}
	name := aws.ToString(in.ScheduledActionName)
	r.check(scheduleName.MatchString(name), validation, "Invalid scheduledActionName")
	props := f.store.Resource(scheduledActionType, name)
	r.check(props != nil, notFound, "Scheduled action "+name+" not found")
	if r.err != nil {
		return nil, r.err
	}
	current, _ := parseScheduledAction(props)
	enabled := awsapi.String(props, "State") != string(types.StateDisabled)
	if in.Schedule != nil {
		checkSchedule(r, in.Schedule)
		current.schedule = in.Schedule
	}
	if in.TargetAction != nil {
		f.checkTarget(r, in.TargetAction)
		current.target = in.TargetAction
	}
	current.role = cmp.Or(in.RoleArn, current.role)
	current.description = cmp.Or(in.ScheduledActionDescription, current.description)
	if in.StartTime != nil {
		current.start = in.StartTime
	}
	if in.EndTime != nil {
		current.end = in.EndTime
	}
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	checkTimes(r, current.start, current.end)
	if r.err != nil {
		return nil, r.err
	}
	updated := storedSchedule(name, aws.ToString(current.namespace), aws.ToString(current.role), current.schedule, current.target, enabled, current.start, current.end, current.description)
	f.store.Put(scheduledActionType, name, updated)
	return &redshiftserverless.UpdateScheduledActionOutput{ScheduledAction: f.response(name)}, nil
}

func (f *scheduleFake) DeleteScheduledAction(ctx context.Context, in *redshiftserverless.DeleteScheduledActionInput, _ ...func(*redshiftserverless.Options)) (*redshiftserverless.DeleteScheduledActionOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteScheduledAction"); err != nil {
		return nil, err
	}
	r := &rules{}
	name := aws.ToString(in.ScheduledActionName)
	r.check(scheduleName.MatchString(name), validation, "Invalid scheduledActionName")
	r.check(f.store.Resource(scheduledActionType, name) != nil, notFound, "Scheduled action "+name+" not found")
	if r.err != nil {
		return nil, r.err
	}
	out := f.response(name)
	f.store.Remove(scheduledActionType, name)
	return &redshiftserverless.DeleteScheduledActionOutput{ScheduledAction: out}, nil
}

func (f *scheduleFake) ListScheduledActions(ctx context.Context, in *redshiftserverless.ListScheduledActionsInput, _ ...func(*redshiftserverless.Options)) (*redshiftserverless.ListScheduledActionsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ListScheduledActions"); err != nil {
		return nil, err
	}
	r := &rules{}
	if in.NamespaceName != nil {
		r.check(f.store.Resource(scheduleNamespaceType, *in.NamespaceName) != nil, notFound, "Namespace "+*in.NamespaceName+" not found")
	}
	names := f.store.List(scheduledActionType)
	slices.Sort(names)
	all := []types.ScheduledActionAssociation{}
	for _, name := range names {
		namespace := awsapi.String(f.store.Resource(scheduledActionType, name), "NamespaceName")
		if in.NamespaceName == nil || *in.NamespaceName == namespace {
			all = append(all, types.ScheduledActionAssociation{ScheduledActionName: aws.String(name), NamespaceName: aws.String(namespace)})
		}
	}
	listed, next := page(r, all, in.NextToken, cmp.Or(in.MaxResults, aws.Int32(2)))
	if r.err != nil {
		return nil, r.err
	}
	return &redshiftserverless.ListScheduledActionsOutput{ScheduledActions: listed, NextToken: next}, nil
}
