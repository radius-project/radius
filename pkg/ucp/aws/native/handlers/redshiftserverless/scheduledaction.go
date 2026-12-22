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
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/redshiftserverless"
	"github.com/aws/aws-sdk-go-v2/service/redshiftserverless/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

const scheduledActionType = "AWS::RedshiftServerless::ScheduledAction"

// ScheduledActionAPI is the part of the Redshift Serverless client ScheduledAction uses.
type ScheduledActionAPI interface {
	CreateScheduledAction(ctx context.Context, params *redshiftserverless.CreateScheduledActionInput, optFns ...func(*redshiftserverless.Options)) (*redshiftserverless.CreateScheduledActionOutput, error)
	GetScheduledAction(ctx context.Context, params *redshiftserverless.GetScheduledActionInput, optFns ...func(*redshiftserverless.Options)) (*redshiftserverless.GetScheduledActionOutput, error)
	UpdateScheduledAction(ctx context.Context, params *redshiftserverless.UpdateScheduledActionInput, optFns ...func(*redshiftserverless.Options)) (*redshiftserverless.UpdateScheduledActionOutput, error)
	DeleteScheduledAction(ctx context.Context, params *redshiftserverless.DeleteScheduledActionInput, optFns ...func(*redshiftserverless.Options)) (*redshiftserverless.DeleteScheduledActionOutput, error)
	ListScheduledActions(ctx context.Context, params *redshiftserverless.ListScheduledActionsInput, optFns ...func(*redshiftserverless.Options)) (*redshiftserverless.ListScheduledActionsOutput, error)
}

var (
	_ native.Handler           = (*ScheduledAction)(nil)
	_ native.IdentifierEncoder = (*ScheduledAction)(nil)
	_ native.Validator         = (*ScheduledAction)(nil)

	// scheduleName and scheduleNamespace are the forms of a scheduled action's name and a namespace's name, from the
	// API reference, and scheduleRole the form of an IAM role ARN.
	scheduleName      = regexp.MustCompile(`^[a-z0-9-]{3,60}$`)
	scheduleNamespace = regexp.MustCompile(`^[a-z0-9-]{3,64}$`)
	scheduleRole      = regexp.MustCompile(`^arn:aws[a-z-]*:iam::[0-9]{12}:role/.+$`)

	// scheduleTimeForms are the forms of a time the handler takes: RFC 3339, and the API reference's form, in UTC.
	scheduleTimeForms = []string{time.RFC3339, "2006-01-02T15:04:05"}
)

const (
	// schedulePrefixMax is the longest snapshot name prefix AWS takes, and scheduleTagsMax the most tags.
	schedulePrefixMax = 235
	scheduleTagsMax   = 200

	// scheduleCreateVisibility is how long after CreateScheduledAction GetScheduledAction may still not show the new
	// action (native.Options.CreateVisibility). AWS doesn't document how soon Redshift Serverless shows it, so this is
	// a margin, not a measurement.
	scheduleCreateVisibility = 30 * time.Second
)

// ScheduledAction serves AWS::RedshiftServerless::ScheduledAction: an action Redshift Serverless runs on a schedule,
// such as a snapshot of a namespace every night, made with CreateScheduledAction. Its identifier is
// ScheduledActionName, which AWS keeps unique in the account and region, and UCP generates when the template leaves it
// out.
type ScheduledAction struct {
	api ScheduledActionAPI
}

// NewScheduledAction returns the handler for Redshift Serverless scheduled actions.
func NewScheduledAction(api ScheduledActionAPI) *ScheduledAction {
	return &ScheduledAction{api: api}
}

// TypeName returns AWS::RedshiftServerless::ScheduledAction.
func (h *ScheduledAction) TypeName() string {
	return scheduledActionType
}

// Options returns how UCP uses the handler.
func (h *ScheduledAction) Options() native.Options {
	return native.Options{
		List:             native.ListRegion,
		Recovery:         native.RecoverByIdentifier,
		NameProperty:     "ScheduledActionName",
		Equivalent:       scheduleEquivalent,
		CreateVisibility: scheduleCreateVisibility,
	}
}

// scheduleInvalid is the failure of a template value the handler can't send.
func scheduleInvalid(name string, want string) error {
	return awsapi.Invalid(scheduledActionType, name, want)
}

// Identifier checks ScheduledActionName and returns it, or "" when the template leaves it out.
func (h *ScheduledAction) Identifier(properties map[string]any) (string, error) {
	value, ok := properties["ScheduledActionName"]
	if !ok || value == nil {
		return "", nil
	}
	name, ok := value.(string)
	switch {
	case ok && name == "":
		return "", awsapi.Empty("ScheduledActionName", "3 to 60 lowercase letters, digits, and hyphens")
	case !ok || !scheduleName.MatchString(name):
		return "", scheduleInvalid("ScheduledActionName", "3 to 60 lowercase letters, digits, and hyphens")
	}
	return name, nil
}

// scheduleInput is a template's values in the form the AWS SDK takes. A value the template leaves out is nil.
type scheduleInput struct {
	namespace   *string
	role        *string
	schedule    types.Schedule
	target      types.TargetAction
	enabled     *bool
	start       *time.Time
	end         *time.Time
	description *string
}

// scheduleString returns the string property name of properties, an object at path, such as "Schedule/", or nil when
// it is absent. A value that isn't a string, "" when empty is false, or one valid rejects, is a client failure that
// names the property by its path.
func scheduleString(properties map[string]any, path string, name string, want string, empty bool, valid func(string) bool) (*string, error) {
	value, ok := properties[name]
	if !ok || value == nil {
		return nil, nil
	}
	s, ok := value.(string)
	switch {
	case ok && s == "" && !empty:
		return nil, awsapi.Empty(path+name, want)
	case !ok || (s != "" || !empty) && valid != nil && !valid(s):
		return nil, scheduleInvalid(path+name, want)
	}
	return &s, nil
}

// parseScheduleTime returns s as a time, in UTC.
func parseScheduleTime(s string) (time.Time, bool) {
	for _, form := range scheduleTimeForms {
		if t, err := time.Parse(form, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// scheduleTime returns the time property name of properties, an object at path, or nil when it is absent. AWS keeps a
// start or end time to the fraction of a second, but a one-time schedule's time only to the second, as a run against
// real AWS showed, so wholeSeconds rejects a fraction AWS would drop, which would read as a change on every deploy.
func scheduleTime(properties map[string]any, path string, name string, wholeSeconds bool) (*time.Time, error) {
	want := "a time in UTC, such as 2027-03-04T17:27:00Z"
	if wholeSeconds {
		want = "a time in UTC to the second, such as 2027-03-04T17:27:00Z"
	}
	s, err := scheduleString(properties, path, name, want, false, func(s string) bool {
		t, ok := parseScheduleTime(s)
		return ok && (!wholeSeconds || t.Nanosecond() == 0)
	})
	if err != nil || s == nil {
		return nil, err
	}
	t, _ := parseScheduleTime(*s)
	return &t, nil
}

// scheduleObject returns the object property name of properties, or nil when it is absent.
func scheduleObject(properties map[string]any, name string) (map[string]any, error) {
	value, ok := properties[name]
	if !ok || value == nil {
		return nil, nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, scheduleInvalid(name, "an object")
	}
	return object, nil
}

// parseSchedule returns the template's Schedule, or nil when it leaves it out.
func parseSchedule(properties map[string]any) (types.Schedule, error) {
	object, err := scheduleObject(properties, "Schedule")
	if err != nil || object == nil {
		return nil, err
	}
	at, err := scheduleTime(object, "Schedule/", "At", true)
	if err != nil {
		return nil, err
	}
	cron, err := scheduleString(object, "Schedule/", "Cron", "a cron expression of six fields, such as 0 10 ? * MON *", false, func(s string) bool {
		return len(strings.Fields(scheduleCron(s))) == 6
	})
	if err != nil {
		return nil, err
	}
	switch {
	case at != nil && cron == nil:
		return &types.ScheduleMemberAt{Value: *at}, nil
	case cron != nil && at == nil:
		// AWS takes a cron expression only in parentheses, and rejects the cron() form other AWS schedules use.
		return &types.ScheduleMemberCron{Value: "(" + scheduleCron(*cron) + ")"}, nil
	}
	return nil, scheduleInvalid("Schedule", "an object that sets one of At and Cron")
}

// parseTarget returns the template's TargetAction, or nil when it leaves it out.
func parseTarget(properties map[string]any) (types.TargetAction, error) {
	object, err := scheduleObject(properties, "TargetAction")
	if err != nil || object == nil {
		return nil, err
	}
	snapshot, err := scheduleObject(object, "CreateSnapshot")
	if err != nil || snapshot == nil {
		return nil, scheduleInvalid("TargetAction", "an object that sets CreateSnapshot")
	}
	const path = "TargetAction/CreateSnapshot/"
	namespace, err := scheduleString(snapshot, path, "NamespaceName", "3 to 64 lowercase letters, digits, and hyphens", false, scheduleNamespace.MatchString)
	if err != nil {
		return nil, err
	}
	prefix, err := scheduleString(snapshot, path, "SnapshotNamePrefix", "1 to 235 characters", false, func(s string) bool { return len(s) <= schedulePrefixMax })
	if err != nil {
		return nil, err
	}
	if namespace == nil || prefix == nil {
		return nil, scheduleInvalid("TargetAction/CreateSnapshot", "an object that sets NamespaceName and SnapshotNamePrefix")
	}
	params := types.CreateSnapshotScheduleActionParameters{NamespaceName: namespace, SnapshotNamePrefix: prefix}
	if value, ok := snapshot["RetentionPeriod"]; ok && value != nil {
		n, ok := value.(float64)
		if i, isInt := value.(int); isInt {
			n, ok = float64(i), true
		}
		if !ok || n != math.Trunc(n) || n < math.MinInt32 || n > math.MaxInt32 {
			return nil, scheduleInvalid("TargetAction/CreateSnapshot/RetentionPeriod", "a whole number of days")
		}
		params.RetentionPeriod = aws.Int32(int32(n))
	}
	if value, ok := snapshot["Tags"]; ok && value != nil {
		list, ok := value.([]any)
		if !ok || len(list) > scheduleTagsMax {
			return nil, scheduleInvalid("TargetAction/CreateSnapshot/Tags", "a list of at most 200 tags")
		}
		for _, item := range list {
			tag, ok := item.(map[string]any)
			key, keyOK := tag["Key"].(string)
			v, valueOK := tag["Value"].(string)
			if !ok || !keyOK || !valueOK || key == "" {
				return nil, scheduleInvalid("TargetAction/CreateSnapshot/Tags", "a list of tags, each with a Key and a Value")
			}
			params.Tags = append(params.Tags, types.Tag{Key: aws.String(key), Value: aws.String(v)})
		}
	}
	return &types.TargetActionMemberCreateSnapshot{Value: params}, nil
}

// parseScheduledAction returns the template's values, checking each against the limits AWS documents.
func parseScheduledAction(properties map[string]any) (scheduleInput, error) {
	in := scheduleInput{}
	var err error
	if in.namespace, err = scheduleString(properties, "", "NamespaceName", "3 to 64 lowercase letters, digits, and hyphens", false, scheduleNamespace.MatchString); err != nil {
		return in, err
	}
	if in.role, err = scheduleString(properties, "", "RoleArn", "the ARN of an IAM role", false, scheduleRole.MatchString); err != nil {
		return in, err
	}
	if in.description, err = scheduleString(properties, "", "ScheduledActionDescription", "a string", true, nil); err != nil {
		return in, err
	}
	if in.schedule, err = parseSchedule(properties); err != nil {
		return in, err
	}
	if in.target, err = parseTarget(properties); err != nil {
		return in, err
	}
	if in.start, err = scheduleTime(properties, "", "StartTime", false); err != nil {
		return in, err
	}
	if in.end, err = scheduleTime(properties, "", "EndTime", false); err != nil {
		return in, err
	}
	if value, ok := properties["Enabled"]; ok && value != nil {
		enabled, ok := value.(bool)
		if !ok {
			return in, scheduleInvalid("Enabled", "true or false")
		}
		in.enabled = &enabled
	}
	return in, nil
}

// Validate checks every value of a template before UCP saves anything for it.
func (h *ScheduledAction) Validate(properties map[string]any) error {
	if _, err := h.Identifier(properties); err != nil {
		return err
	}
	_, err := parseScheduledAction(properties)
	return err
}

// scheduleCron returns the fields of a cron expression with single spaces, without the parentheses AWS takes around
// them, or the cron() other AWS schedules use.
func scheduleCron(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "cron(") && strings.HasSuffix(s, ")") {
		s = strings.TrimSuffix(strings.TrimPrefix(s, "cron("), ")")
	}
	s = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(s), "("), ")")
	return strings.Join(strings.Fields(s), " ")
}

// scheduleEquivalent reports whether AWS's value means the same as the template's: a time AWS returns in RFC 3339, in
// UTC, and a cron expression AWS returns in parentheses, which the template may write with cron() around it.
func scheduleEquivalent(path string, template any, stored any) bool {
	t, ok := template.(string)
	if !ok {
		return false
	}
	s, ok := stored.(string)
	if !ok {
		return false
	}
	switch path {
	case "StartTime", "EndTime", "Schedule/At":
		want, ok := parseScheduleTime(t)
		got, gotOK := parseScheduleTime(s)
		return ok && gotOK && want.Equal(got)
	case "Schedule/Cron":
		return scheduleCron(t) == scheduleCron(s)
	}
	return false
}

// scheduleProperties returns the properties of a scheduled action as AWS returns it.
func scheduleProperties(a *types.ScheduledActionResponse) map[string]any {
	properties := map[string]any{"ScheduledActionName": aws.ToString(a.ScheduledActionName)}
	for name, value := range map[string]*string{
		"NamespaceName":              a.NamespaceName,
		"RoleArn":                    a.RoleArn,
		"ScheduledActionDescription": a.ScheduledActionDescription,
		"ScheduledActionUuid":        a.ScheduledActionUuid,
	} {
		if aws.ToString(value) != "" {
			properties[name] = *value
		}
	}
	for name, value := range map[string]*time.Time{"StartTime": a.StartTime, "EndTime": a.EndTime} {
		if value != nil {
			properties[name] = value.UTC().Format(time.RFC3339Nano)
		}
	}
	if a.State != "" {
		properties["State"] = string(a.State)
		properties["Enabled"] = a.State == types.StateActive
	}
	switch s := a.Schedule.(type) {
	case *types.ScheduleMemberAt:
		properties["Schedule"] = map[string]any{"At": s.Value.UTC().Format(time.RFC3339)}
	case *types.ScheduleMemberCron:
		properties["Schedule"] = map[string]any{"Cron": s.Value}
	}
	if target, ok := a.TargetAction.(*types.TargetActionMemberCreateSnapshot); ok {
		// AWS doesn't return SnapshotNamePrefix, so the schema marks it write-only.
		snapshot := map[string]any{"NamespaceName": aws.ToString(target.Value.NamespaceName)}
		if target.Value.RetentionPeriod != nil {
			snapshot["RetentionPeriod"] = int(*target.Value.RetentionPeriod)
		}
		if len(target.Value.Tags) > 0 {
			tags := []any{}
			for _, tag := range target.Value.Tags {
				tags = append(tags, map[string]any{"Key": aws.ToString(tag.Key), "Value": aws.ToString(tag.Value)})
			}
			snapshot["Tags"] = tags
		}
		properties["TargetAction"] = map[string]any{"CreateSnapshot": snapshot}
	}
	if len(a.NextInvocations) > 0 {
		next := []any{}
		for _, t := range a.NextInvocations {
			next = append(next, t.UTC().Format(time.RFC3339))
		}
		properties["NextInvocations"] = next
	}
	return properties
}

// get returns the scheduled action with the name, or ErrNotFound.
func (h *ScheduledAction) get(ctx context.Context, region string, name string) (map[string]any, error) {
	if _, err := h.Identifier(map[string]any{"ScheduledActionName": name}); err != nil || name == "" {
		return nil, &native.Failure{
			Message:     fmt.Sprintf("the identifier %q of an %s must be its ScheduledActionName", name, scheduledActionType),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	out, err := h.api.GetScheduledAction(ctx, &redshiftserverless.GetScheduledActionInput{ScheduledActionName: aws.String(name)}, inRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, notFound)
	}
	if out.ScheduledAction == nil || aws.ToString(out.ScheduledAction.ScheduledActionName) != name {
		return nil, native.ErrNotFound
	}
	return scheduleProperties(out.ScheduledAction), nil
}

// Read returns the scheduled action's properties.
func (h *ScheduledAction) Read(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error) {
	region := native.Region(scope)
	return h.get(ctx, region, identifier)
}

// Create creates the scheduled action.
func (h *ScheduledAction) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	if err := h.Validate(request.Properties); err != nil {
		return "", err
	}
	name, _ := h.Identifier(request.Properties)
	in, _ := parseScheduledAction(request.Properties)
	if name == "" || in.namespace == nil || in.role == nil || in.schedule == nil || in.target == nil {
		return "", scheduleInvalid("ScheduledActionName, NamespaceName, RoleArn, Schedule, and TargetAction", "set")
	}
	_, err := h.api.CreateScheduledAction(ctx, &redshiftserverless.CreateScheduledActionInput{
		ScheduledActionName:        aws.String(name),
		NamespaceName:              in.namespace,
		RoleArn:                    in.role,
		Schedule:                   in.schedule,
		TargetAction:               in.target,
		Enabled:                    in.enabled,
		StartTime:                  in.start,
		EndTime:                    in.end,
		ScheduledActionDescription: in.description,
	}, inRegion(request.Region()), noRetry)
	if awsapi.HasCode(err, conflict) && !awsapi.Retried(err) {
		// UCP reads AWS by the name before it creates a scheduled action, so one AWS has now may be the one an earlier
		// attempt of this create made, such as one whose response was lost. The outcome is then unknown, so UCP keeps
		// the record and the next deploy finds it.
		_, getErr := h.get(ctx, request.Region(), name)
		switch {
		case getErr == nil:
			return name, &native.Failure{
				Message:     fmt.Sprintf("AWS already has the scheduled action %s, which an earlier attempt of this deploy may have made. Deploy again to manage it: %s", name, err.Error()),
				ClientError: true,
				Outcome:     native.OutcomeUnknown,
			}
		case !errors.Is(getErr, native.ErrNotFound):
			return name, unconfirmed(err, getErr)
		}
	}
	if err != nil {
		return created(name, scheduleRejected("create", err))
	}
	return name, nil
}

// scheduleRejected returns the error of a create or an update AWS answered with err. ConflictException, which the API
// reference names without saying when, means AWS changed nothing, so UCP answers 409 and the caller deploys again. A
// ConflictException after the SDK retried the call isn't: an earlier attempt whose answer was lost may have made the
// change, so its outcome is unknown.
func scheduleRejected(what string, err error) error {
	if awsapi.HasCode(err, conflict) && !awsapi.Retried(err) {
		return &native.Failure{
			Message:     fmt.Sprintf("AWS answered the %s of the scheduled action with a conflict, so it changed nothing. Deploy again: %s", what, err.Error()),
			ClientError: true,
			Conflict:    true,
			Outcome:     native.OutcomeRejected,
		}
	}
	return awsapi.Rejected(err)
}

// Update sends the properties the template changed. AWS has no call that removes StartTime or EndTime, so a template
// that removes one is a client failure, and nothing is sent. A removed Enabled sends AWS's default, false, and a
// removed description sends "".
func (h *ScheduledAction) Update(ctx context.Context, request native.UpdateRequest) error {
	if err := h.Validate(request.Desired); err != nil {
		return err
	}
	changed := awsapi.Changed(request)
	if len(changed) == 0 {
		return nil
	}
	in, _ := parseScheduledAction(request.Desired)
	if in.role == nil || in.schedule == nil || in.target == nil {
		return scheduleInvalid("RoleArn, Schedule, and TargetAction", "set")
	}
	update := &redshiftserverless.UpdateScheduledActionInput{ScheduledActionName: aws.String(request.Identifier)}
	for _, name := range changed {
		switch name {
		case "StartTime", "EndTime":
			t := in.start
			if name == "EndTime" {
				t = in.end
			}
			if t == nil {
				return scheduleInvalid(name, "set once a deploy set it, because AWS has no call that removes it. Delete the scheduled action and deploy it again to remove it")
			}
			if name == "StartTime" {
				update.StartTime = t
			} else {
				update.EndTime = t
			}
		case "Enabled":
			update.Enabled = cmp.Or(in.enabled, aws.Bool(false))
		case "ScheduledActionDescription":
			update.ScheduledActionDescription = cmp.Or(in.description, aws.String(""))
		case "RoleArn":
			update.RoleArn = in.role
		case "Schedule":
			update.Schedule = in.schedule
		case "TargetAction":
			update.TargetAction = in.target
		}
	}
	_, err := h.api.UpdateScheduledAction(ctx, update, inRegion(request.Region()), noRetry)
	return scheduleRejected("update", awsapi.NotFound(err, notFound))
}

// Delete deletes the scheduled action.
func (h *ScheduledAction) Delete(ctx context.Context, scope cloudresource.Scope, identifier string) error {
	region := native.Region(scope)
	if _, err := h.Identifier(map[string]any{"ScheduledActionName": identifier}); err != nil || identifier == "" {
		return &native.Failure{
			Message:     fmt.Sprintf("the identifier %q of an %s must be its ScheduledActionName", identifier, scheduledActionType),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	_, err := h.api.DeleteScheduledAction(ctx, &redshiftserverless.DeleteScheduledActionInput{ScheduledActionName: aws.String(identifier)}, inRegion(region))
	return awsapi.Rejected(awsapi.NotFound(err, notFound))
}

// List returns every scheduled action in the region. AWS lists only their names, so List reads each one, and leaves
// out one deleted in between.
func (h *ScheduledAction) List(ctx context.Context, scope cloudresource.Scope) ([]native.Resource, error) {
	region := native.Region(scope)
	out := []native.Resource{}
	pages := redshiftserverless.NewListScheduledActionsPaginator(h.api, &redshiftserverless.ListScheduledActionsInput{})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, err
		}
		for _, a := range page.ScheduledActions {
			name := aws.ToString(a.ScheduledActionName)
			properties, err := h.get(ctx, region, name)
			if errors.Is(err, native.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			out = append(out, native.Resource{Identifier: name, Properties: properties})
		}
	}
	return out, nil
}

// Progress reads the scheduled action. A create or an update is done once AWS has it, and a delete once AWS no longer
// does.
func (h *ScheduledAction) Progress(ctx context.Context, scope cloudresource.Scope, identifier string, op native.Operation) (native.Progress, error) {
	region := native.Region(scope)
	properties, err := h.get(ctx, region, identifier)
	if err != nil {
		return native.Progress{}, err
	}
	state := awsapi.String(properties, "State")
	if op == native.OperationDelete {
		return native.Progress{State: state, Waiting: "deleted"}, nil
	}
	return native.Progress{Done: true, State: state}, nil
}
