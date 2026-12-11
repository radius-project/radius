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
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/redshiftserverless"
	"github.com/aws/aws-sdk-go-v2/service/redshiftserverless/types"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	scheduleReference = "https://docs.aws.amazon.com/redshift-serverless/latest/APIReference/"

	// scheduleUnclear is what the pages of the calls that change a scheduled action leave unclear.
	scheduleUnclear = "The page doesn't say whether a one-time action may be in the past, whether the start must be " +
		"before the end, or whether the snapshot's namespace must be the action's. The fake rejects the first two with " +
		"ValidationException and takes any namespace AWS has. It doesn't say whether AWS returns a cron expression in " +
		"the form it was sent or with cron() around it; the handler counts both as the same. It doesn't say what a " +
		"snapshot's RetentionPeriod defaults to; the fake leaves it out, as the template does."
)

// scheduleCall is a call against a fake Redshift Serverless API for scheduled actions, after any calls it needs to set
// up.
type scheduleCall func(ctx context.Context, f *scheduleFake) error

// scheduleAgainst returns calls as a rule's Break or Check, made in order against one fake backed by store, which has
// the fake's namespaces. It stops at the first call that fails, and returns its error.
func scheduleAgainst(calls ...scheduleCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		addScheduleNamespaces(store)
		f := newScheduleFake(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

// nightly is a target that takes a snapshot of the namespace analytics.
func nightly(namespace string) types.TargetAction {
	return &types.TargetActionMemberCreateSnapshot{Value: types.CreateSnapshotScheduleActionParameters{NamespaceName: aws.String(namespace), SnapshotNamePrefix: aws.String("nightly")}}
}

// createScheduleInput is a nightly snapshot of the namespace analytics, named nightly, with the changes edits make.
func createScheduleInput(edits ...func(*redshiftserverless.CreateScheduledActionInput)) *redshiftserverless.CreateScheduledActionInput {
	in := &redshiftserverless.CreateScheduledActionInput{
		ScheduledActionName: aws.String("nightly"),
		NamespaceName:       aws.String("analytics"),
		RoleArn:             aws.String(scheduleTestRole),
		Schedule:            &types.ScheduleMemberCron{Value: "cron(0 2 * * ? *)"},
		TargetAction:        nightly("analytics"),
	}
	for _, edit := range edits {
		edit(in)
	}
	return in
}

func createSchedule(edits ...func(*redshiftserverless.CreateScheduledActionInput)) scheduleCall {
	return func(ctx context.Context, f *scheduleFake) error {
		_, err := f.CreateScheduledAction(ctx, createScheduleInput(edits...))
		return err
	}
}

func updateSchedule(edit func(*redshiftserverless.UpdateScheduledActionInput)) scheduleCall {
	return func(ctx context.Context, f *scheduleFake) error {
		in := &redshiftserverless.UpdateScheduledActionInput{ScheduledActionName: aws.String("nightly")}
		edit(in)
		_, err := f.UpdateScheduledAction(ctx, in)
		return err
	}
}

// getSchedule returns a call that reads the scheduled action nightly, and fails unless check accepts it.
func getSchedule(check func(*types.ScheduledActionResponse) error) scheduleCall {
	return func(ctx context.Context, f *scheduleFake) error {
		out, err := f.GetScheduledAction(ctx, &redshiftserverless.GetScheduledActionInput{ScheduledActionName: aws.String("nightly")})
		if err != nil {
			return err
		}
		return check(out.ScheduledAction)
	}
}

// scheduleValueRules are the rules of the values of a create or an update that sets them, given a call with set.
func scheduleValueRules(call func(set func(schedule *types.Schedule, target *types.TargetAction, start **time.Time, end **time.Time)) scheduleCall, setup ...scheduleCall) []nativetest.Rule {
	then := func(c scheduleCall) func(ctx context.Context, store *awsfake.CloudControl) error {
		return scheduleAgainst(append(append([]scheduleCall{}, setup...), c)...)
	}
	return []nativetest.Rule{
		{
			Rule: "a recurring action runs at most once an hour",
			Break: then(call(func(s *types.Schedule, _ *types.TargetAction, _ **time.Time, _ **time.Time) {
				*s = &types.ScheduleMemberCron{Value: "cron(*/15 * * * ? *)"}
			})),
			Code: validation,
			Doc:  scheduleReference + "API_Schedule.html",
		},
		{
			Rule: "the snapshot name prefix is 1 to 235 characters",
			Break: then(call(func(_ *types.Schedule, t *types.TargetAction, _ **time.Time, _ **time.Time) {
				*t = &types.TargetActionMemberCreateSnapshot{Value: types.CreateSnapshotScheduleActionParameters{NamespaceName: aws.String("analytics"), SnapshotNamePrefix: aws.String(strings.Repeat("n", 236))}}
			})),
			Code: validation,
			Doc:  scheduleReference + "API_CreateSnapshotScheduleActionParameters.html",
		},
		{
			Rule: "a snapshot has at most 200 tags",
			Break: then(call(func(_ *types.Schedule, t *types.TargetAction, _ **time.Time, _ **time.Time) {
				tags := []types.Tag{}
				for i := range 201 {
					tags = append(tags, types.Tag{Key: aws.String(fmt.Sprint(i)), Value: aws.String("v")})
				}
				*t = &types.TargetActionMemberCreateSnapshot{Value: types.CreateSnapshotScheduleActionParameters{NamespaceName: aws.String("analytics"), SnapshotNamePrefix: aws.String("n"), Tags: tags}}
			})),
			Code: validation,
			Doc:  scheduleReference + "API_CreateSnapshotScheduleActionParameters.html",
		},
		{
			Rule: "the snapshot's namespace exists",
			Break: then(call(func(_ *types.Schedule, t *types.TargetAction, _ **time.Time, _ **time.Time) {
				*t = nightly("missing")
			})),
			Code: notFound,
		},
		{
			Rule: "a one-time action is in the future",
			Break: then(call(func(s *types.Schedule, _ *types.TargetAction, _ **time.Time, _ **time.Time) {
				*s = &types.ScheduleMemberAt{Value: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}
			})),
			Code: validation,
		},
		{
			Rule: "the start is before the end",
			Break: then(call(func(_ *types.Schedule, _ *types.TargetAction, start **time.Time, end **time.Time) {
				*start, *end = aws.Time(time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC)), aws.Time(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
			})),
			Code: validation,
		},
	}
}

// scheduleAPI records the Redshift Serverless calls ScheduledAction makes.
var scheduleAPI = map[string]nativetest.Call{
	"CreateScheduledAction": {
		Doc: scheduleReference + "API_CreateScheduledAction.html",
		Rules: append(scheduleValueRules(func(set func(*types.Schedule, *types.TargetAction, **time.Time, **time.Time)) scheduleCall {
			return createSchedule(func(in *redshiftserverless.CreateScheduledActionInput) {
				set(&in.Schedule, &in.TargetAction, &in.StartTime, &in.EndTime)
			})
		}), []nativetest.Rule{
			{
				Rule: "the name is 3 to 60 lowercase letters, digits, and hyphens",
				Break: scheduleAgainst(createSchedule(func(in *redshiftserverless.CreateScheduledActionInput) {
					in.ScheduledActionName = aws.String("Nightly")
				})),
				Code: validation,
			},
			{
				Rule:  "the namespace exists",
				Break: scheduleAgainst(createSchedule(func(in *redshiftserverless.CreateScheduledActionInput) { in.NamespaceName = aws.String("missing") })),
				Code:  notFound,
			},
			{
				Rule:  "the role is required",
				Break: scheduleAgainst(createSchedule(func(in *redshiftserverless.CreateScheduledActionInput) { in.RoleArn = nil })),
				Code:  validation,
			},
			{
				Rule:  "a schedule sets one of at and cron",
				Break: scheduleAgainst(createSchedule(func(in *redshiftserverless.CreateScheduledActionInput) { in.Schedule = nil })),
				Code:  validation,
				Doc:   scheduleReference + "API_Schedule.html",
			},
			{
				Rule:  "the name is unique in the account and region",
				Break: scheduleAgainst(createSchedule(), createSchedule(func(in *redshiftserverless.CreateScheduledActionInput) { in.NamespaceName = aws.String("reports") })),
				Code:  conflict,
			},
			{
				Rule: "an action is enabled when enabled is left out, and its state is ACTIVE",
				Check: scheduleAgainst(createSchedule(), getSchedule(func(a *types.ScheduledActionResponse) error {
					if a.State != types.StateActive {
						return fmt.Errorf("the state is %s", a.State)
					}
					return nil
				})),
				Doc: scheduleReference + "API_ScheduledActionResponse.html",
			},
		}...),
		Unclear: scheduleUnclear + " The page names ConflictException without saying when; the fake answers it for a " +
			"name AWS already has.",
	},
	"UpdateScheduledAction": {
		Doc: scheduleReference + "API_UpdateScheduledAction.html",
		Rules: append(scheduleValueRules(func(set func(*types.Schedule, *types.TargetAction, **time.Time, **time.Time)) scheduleCall {
			return updateSchedule(func(in *redshiftserverless.UpdateScheduledActionInput) {
				set(&in.Schedule, &in.TargetAction, &in.StartTime, &in.EndTime)
			})
		}, createSchedule()), []nativetest.Rule{
			{
				Rule:  "the scheduled action exists",
				Break: scheduleAgainst(updateSchedule(func(in *redshiftserverless.UpdateScheduledActionInput) { in.Enabled = aws.Bool(false) })),
				Code:  notFound,
			},
			{
				Rule: "a value left out stays as it is, and enabled false makes the state DISABLED",
				Check: scheduleAgainst(createSchedule(func(in *redshiftserverless.CreateScheduledActionInput) {
					in.ScheduledActionDescription = aws.String("keep")
				}), updateSchedule(func(in *redshiftserverless.UpdateScheduledActionInput) { in.Enabled = aws.Bool(false) }),
					getSchedule(func(a *types.ScheduledActionResponse) error {
						if a.State != types.StateDisabled || aws.ToString(a.ScheduledActionDescription) != "keep" || a.Schedule == nil {
							return fmt.Errorf("the action is %s with the description %q", a.State, aws.ToString(a.ScheduledActionDescription))
						}
						return nil
					})),
			},
		}...),
		Unclear: scheduleUnclear + " The page has no parameter that removes startTime or endTime, so the handler rejects " +
			"a template that removes one. It doesn't say whether an empty description removes it; the fake takes it.",
	},
	"DeleteScheduledAction": {
		Doc: scheduleReference + "API_DeleteScheduledAction.html",
		Rules: []nativetest.Rule{
			{
				Rule: "the scheduled action exists",
				Break: scheduleAgainst(func(ctx context.Context, f *scheduleFake) error {
					_, err := f.DeleteScheduledAction(ctx, &redshiftserverless.DeleteScheduledActionInput{ScheduledActionName: aws.String("nightly")})
					return err
				}),
				Code: notFound,
			},
		},
		Unclear: "The page doesn't say how soon a deleted action is gone; the fake removes it at once.",
	},
	"GetScheduledAction": {
		Doc: scheduleReference + "API_GetScheduledAction.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the scheduled action exists",
				Break: scheduleAgainst(getSchedule(func(*types.ScheduledActionResponse) error { return nil })),
				Code:  notFound,
			},
		},
		Unclear: "The page doesn't say how soon a new action can be read; the fake reads it at once. The response has no " +
			"enabled field, so the handler reads Enabled from state.",
	},
	"ListScheduledActions": {
		Doc: scheduleReference + "API_ListScheduledActions.html",
		Rules: []nativetest.Rule{
			{
				Rule: "maxResults is 1 to 100",
				Break: scheduleAgainst(func(ctx context.Context, f *scheduleFake) error {
					_, err := f.ListScheduledActions(ctx, &redshiftserverless.ListScheduledActionsInput{MaxResults: aws.Int32(101)})
					return err
				}),
				Code: validation,
			},
			{
				Rule: "a nextToken lists the next page, and AWS lists names only",
				Check: scheduleAgainst(createSchedule(), createSchedule(func(in *redshiftserverless.CreateScheduledActionInput) { in.ScheduledActionName = aws.String("weekly") }),
					createSchedule(func(in *redshiftserverless.CreateScheduledActionInput) {
						in.ScheduledActionName = aws.String("monthly")
					}),
					func(ctx context.Context, f *scheduleFake) error {
						first, err := f.ListScheduledActions(ctx, &redshiftserverless.ListScheduledActionsInput{MaxResults: aws.Int32(2)})
						if err != nil {
							return err
						}
						next, err := f.ListScheduledActions(ctx, &redshiftserverless.ListScheduledActionsInput{MaxResults: aws.Int32(2), NextToken: first.NextToken})
						if err != nil {
							return err
						}
						if got := len(first.ScheduledActions) + len(next.ScheduledActions); got != 3 || next.NextToken != nil {
							return fmt.Errorf("AWS lists %d actions across the pages, not 3", got)
						}
						return nil
					}),
			},
		},
		Unclear: "The page doesn't give its default page size; the fake lists two actions a page.",
	},
}
