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

// Package awsapi has code the native AWS handlers share: AWS error codes, converting between a type's properties and
// AWS SDK structs, tags, and reading an operation's progress from a resource's state.
package awsapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
)

// Ambiguous is the error of a Find that matched more than one resource, which ids are, so UCP can't tell which one
// its lost create made. UCP then changes nothing: it keeps the record, and deletes and adopts none of them.
func Ambiguous(what string, ids []string) error {
	return &native.Failure{
		Message: fmt.Sprintf("AWS has %d %s that match the interrupted create (%s), so UCP can't tell which one it made and changed nothing. Remove the extra ones in AWS, then retry.", len(ids), what, strings.Join(ids, ", ")),
	}
}

// HasCode reports whether err is an AWS API error with one of codes, such as DBClusterNotFoundFault.
func HasCode(err error, codes ...string) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && slices.Contains(codes, apiErr.ErrorCode())
}

// NotFound returns err wrapped with native.ErrNotFound when it is an AWS API error with one of codes, and err
// otherwise. A read returns its error through NotFound alone, not Rejected: the worker takes a *native.Failure from
// Progress, which reads too, as the operation's end, so a throttled read must leave the operation waiting, not fail it
// as rejected. A call that changes AWS uses Rejected(NotFound(err, codes...)).
func NotFound(err error, codes ...string) error {
	if err != nil && HasCode(err, codes...) {
		return fmt.Errorf("%w: %w", native.ErrNotFound, err)
	}
	return err
}

// Rejected returns err as a client failure AWS applied none of when AWS answered the call with a 4xx status, as a
// throttle when AWS throttled it, with any status, and err otherwise. The SDK leaves the fault of an error a service's model doesn't list unknown, such as RDS's
// InvalidParameterValue, so without this UCP would answer 500 and count a call AWS rejected as possibly applied. A not
// found error stays ErrNotFound, and a native.Failure stays as it is.
//
// A 4xx after an earlier attempt that may have reached AWS (see Retried), such as an AlreadyExists answer to a retry of a
// create whose first response was lost, is a failure whose outcome is unknown instead, which UCP answers with 500 and
// whose values it keeps as possibly applied. Throttling is AWS's limit, not the request's fault, so it is never a client
// failure: UCP answers it with 429 and the code Throttled (native.Failure.Throttled), and it applied nothing unless such
// an earlier attempt may have.
func Rejected(err error) error {
	return rejected(err, Retried(err))
}

// Unconfirmed returns the failure of a change, what, that AWS answered with changeErr after the SDK retried it, when
// the read that would show whether an earlier attempt started the change failed with readErr. The change may have
// started, so its outcome is unknown, rather than rejected as readErr alone would make it. It is throttled when AWS
// throttled the read.
func Unconfirmed(what string, changeErr error, readErr error) error {
	var read *native.Failure
	throttled := errors.As(RejectedRead(readErr), &read) && read.Throttled
	return &native.Failure{
		Message: fmt.Sprintf("AWS answered a retry of the %s with %s, and reading the resource to see whether an earlier attempt "+
			"started the %s failed: %s. Deploy again later.", what, changeErr.Error(), what, readErr.Error()),
		Throttled: throttled,
		Outcome:   native.OutcomeUnknown,
	}
}

// RejectedRead is Rejected for the error of a call that only reads, such as a read of the resource before a change. A
// read changes nothing, so AWS's last answer decides, however the SDK retried it.
func RejectedRead(err error) error {
	return rejected(err, false)
}

// rejected is Rejected, given whether an earlier attempt of the call may have changed AWS.
func rejected(err error, retried bool) error {
	var failure *native.Failure
	if err == nil || errors.Is(err, native.ErrNotFound) || errors.As(err, &failure) || !isClientStatus(err) && !throttled(err) {
		return err
	}
	switch {
	case retried && throttled(err):
		return &native.Failure{Message: "AWS limited the rate of calls, and an earlier attempt may have reached AWS, so UCP can't tell whether AWS applied it. Deploy again later; UCP reads AWS first and makes only the calls still needed: " + err.Error(), Throttled: true, Outcome: native.OutcomeUnknown}
	case retried:
		return &native.Failure{Message: "AWS rejected a retry of the call, but an earlier attempt may have reached AWS, so UCP can't tell whether AWS applied it. Try again; UCP reads AWS first and makes only the calls still needed: " + err.Error(), Outcome: native.OutcomeUnknown}
	case throttled(err):
		return &native.Failure{Message: "AWS limited the rate of calls, so it changed nothing. Deploy again later: " + err.Error(), Throttled: true, Outcome: native.OutcomeRejected}
	}
	return &native.Failure{Message: err.Error(), ClientError: true, Outcome: native.OutcomeRejected}
}

// Unapplied returns err, from a call AWS applied none of, such as one the SDK sent once, as a failure with message whose
// outcome is rejected. It is a client error when AWS rejected the call as a client fault or answered it with a 4xx, as
// Rejected decides, because the SDK leaves the fault of an error it doesn't model unknown, such as EC2's
// UnauthorizedOperation. It is throttled, and not a client error, when AWS throttled it, so UCP answers 429 as for any
// AWS throttle.
func Unapplied(message string, err error) error {
	if throttled(err) {
		return &native.Failure{Message: "AWS limited the rate of calls, so it changed nothing. Deploy again later: " + message, Throttled: true, Outcome: native.OutcomeRejected}
	}
	return &native.Failure{Message: message, ClientError: ucp_aws.IsClientFault(err) || isClientStatus(err), Outcome: native.OutcomeRejected}
}

// StartError returns err, from a native handler's start call (a create, update, or delete) or a resend of a create, as
// UCP reports it. When the SDK retried a call that changes AWS and an earlier attempt may have reached AWS, it is
// Rejected's failure, so a 4xx on the last attempt, such as an AlreadyExists for a create whose first response was lost,
// isn't taken as AWS rejecting the operation. A throttled call that changes AWS goes through Rejected too, so it is a
// throttled failure that applied nothing unless an earlier attempt may have reached AWS. An error of a read stays as it
// is, because a read can check a change the start call made before it, and so can't show that AWS changed nothing. A
// not found error, a handler's own failure, and any other error stay as they are too.
func StartError(err error) error {
	if err == nil || errors.Is(err, native.ErrNotFound) || ucp_aws.IsAWSResourceNotFoundError(err) || isRead(err) ||
		!Retried(err) && !throttled(err) {
		return err
	}
	return Rejected(err)
}

// isRead reports whether err is the error of an AWS call that only reads, by the operation's name, such as
// DescribeDBClusters or CodeBuild's BatchGetProjects. AWS names its read operations this way across services.
func isRead(err error) bool {
	var op *smithy.OperationError
	if !errors.As(err, &op) {
		return false
	}
	return slices.ContainsFunc([]string{"Get", "BatchGet", "Describe", "List", "Head"}, func(prefix string) bool {
		return strings.HasPrefix(op.Operation(), prefix)
	})
}

// Retried reports whether the SDK sent the call that failed with err more than once, and AWS didn't answer every
// attempt before the last with a 4xx status or a throttle, which AWS answers before it acts on a call, with a 4xx or,
// such as EC2's RequestLimitExceeded and S3's SlowDown, a 5xx. An earlier attempt may then have applied the call, such as one whose
// response was lost, so AWS's answer to the last attempt doesn't show that AWS changed nothing. A handler that reports a
// call as rejected because of AWS's error code, such as InvalidDBInstanceState, checks this first.
//
// It reads the attempts RecordAttempts keeps, which every handler's client has (see handlers.All). Without them, only
// an error that used up the SDK's attempts shows a retry.
func Retried(err error) bool {
	var recorded *attemptsError
	if errors.As(err, &recorded) && len(recorded.attempts) > 0 {
		earlier := recorded.attempts[:len(recorded.attempts)-1]
		return slices.ContainsFunc(earlier, func(attempt error) bool { return !isClientStatus(attempt) && !throttled(attempt) })
	}
	var exhausted *retry.MaxAttemptsError
	return errors.As(err, &exhausted) && exhausted.Attempt > 1
}

// RecordAttempts is an AWS SDK client API option (aws.Config.APIOptions) that keeps the error of each attempt the SDK
// made of a failed call on the call's error, for Retried. The SDK returns them only in the call's metadata, which a
// client drops when the call fails.
func RecordAttempts(stack *middleware.Stack) error {
	if _, ok := stack.Finalize.Get(retryMiddleware); !ok {
		return nil
	}
	return stack.Finalize.Insert(middleware.FinalizeMiddlewareFunc("RecordAttempts", func(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (middleware.FinalizeOutput, middleware.Metadata, error) {
		out, metadata, err := next.HandleFinalize(ctx, in)
		if results, ok := retry.GetAttemptResults(metadata); ok && err != nil {
			attempts := make([]error, 0, len(results.Results))
			for _, result := range results.Results {
				attempts = append(attempts, result.Err)
			}
			err = &attemptsError{err: err, attempts: attempts}
		}
		return out, metadata, err
	}), retryMiddleware, middleware.Before)
}

// retryMiddleware is the ID of the SDK's middleware that retries a call.
const retryMiddleware = "Retry"

// attemptsError is the error of a call with the error of each attempt the SDK made of it, in order.
type attemptsError struct {
	err      error
	attempts []error
}

func (e *attemptsError) Error() string { return e.err.Error() }

func (e *attemptsError) Unwrap() error { return e.err }

// isClientStatus reports whether AWS answered the call that failed with err with a 4xx status.
func isClientStatus(err error) bool {
	status := statusOf(err)
	return status >= http.StatusBadRequest && status < http.StatusInternalServerError
}

// statusOf returns the HTTP status AWS answered the call that failed with err with, or 0 when AWS didn't answer.
func statusOf(err error) int {
	var response *smithyhttp.ResponseError
	if !errors.As(err, &response) || response.Response == nil || response.Response.Response == nil {
		return 0
	}
	return response.HTTPStatusCode()
}

// throttled reports whether err is AWS limiting the rate of calls (see ucp_aws.IsThrottled).
func throttled(err error) bool {
	return ucp_aws.IsThrottled(err)
}

// Throttled reports whether err is AWS limiting the rate of calls: an AWS throttle, or a failure that says so, such as
// one Rejected returned. A handler that builds its own failure from err, such as a confirm loop whose last read failed,
// sets native.Failure.Throttled with it, so UCP answers 429.
func Throttled(err error) bool {
	var failure *native.Failure
	if errors.As(err, &failure) {
		return failure.Throttled
	}
	return throttled(err)
}

// Decode sets out, a pointer to an AWS SDK struct, from properties. Property names match the SDK's field names,
// ignoring case, as CloudFormation's names match the API's parameter names. Properties the struct has no field for
// are ignored. A property that sets an enum field to "" is a rejected client failure (see emptyEnum).
func Decode(properties map[string]any, out any) error {
	if err := CheckEnums(properties, out); err != nil {
		return err
	}
	return DecodeUnchecked(properties, out)
}

// DecodeFor returns Decode for a create of a template, and DecodeUnchecked for one UCP sends again with the values of a
// lost create (native.CreateRequest.FromRecord), which it reads as it did when it first sent them.
func DecodeFor(request native.CreateRequest) func(map[string]any, any) error {
	if request.FromRecord {
		return DecodeUnchecked
	}
	return Decode
}

// DecodeUnchecked is Decode without the check for an enum set to "". A handler uses it for properties that aren't a
// template to create or update with: an identifier, the properties of an `existing` lookup, and the values of a lost
// create UCP saved (native.CreateRequest.FromRecord), which may set an enum to "" from before Decode rejected it.
func DecodeUnchecked(properties map[string]any, out any) error {
	b, err := json.Marshal(properties)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("failed to read the properties as %T: %w", out, err)
	}
	return nil
}

// Empty returns the rejected client failure for a template that sets the property at path, such as LogLevel or
// Instances/CoreInstanceGroup/Market, to "", which AWS can't take there. want says what to set instead.
func Empty(path string, want string) error {
	return &native.Failure{
		Message:     fmt.Sprintf("%s can't be empty: %s", path, want),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// Invalid returns the rejected client failure for a template whose property name of typeName, such as
// AWS::Redshift::SnapshotAuthorization, has a value AWS wouldn't take. It names the property and what it must be,
// want, never the value.
func Invalid(typeName string, name string, want string) error {
	return &native.Failure{
		Message:     fmt.Sprintf("%s of an %s must be %s", name, typeName, want),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// InvalidID returns the rejected client failure for a template whose property name of typeName holds an ARN or an ID,
// value, that AWS wouldn't take. Unlike Invalid, it names the value, so the user sees which ARN or ID is wrong. Use it
// only for a property that holds an ARN or an ID, never for one that could hold a secret.
func InvalidID(typeName string, name string, value string, want string) error {
	return &native.Failure{
		Message:     fmt.Sprintf("%s %q of an %s must be %s", name, value, typeName, want),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// StringRule is what a string property of a template must be: Valid reports whether AWS takes a value, and Want says
// what that is, for the failure of one it doesn't.
type StringRule struct {
	Name  string
	Want  string
	Valid func(string) bool
}

// CheckStrings returns the failure of the first property of rules whose template value AWS wouldn't take: "" (see
// Empty), a value that isn't a string, or one Valid rejects (see Invalid). A property the template leaves out, or
// sets to null, passes.
func CheckStrings(typeName string, properties map[string]any, rules ...StringRule) error {
	for _, rule := range rules {
		value, ok := properties[rule.Name]
		if !ok || value == nil {
			continue
		}
		s, ok := value.(string)
		switch {
		case ok && s == "":
			return Empty(rule.Name, rule.Want)
		case !ok || !rule.Valid(s):
			return Invalid(typeName, rule.Name, rule.Want)
		}
	}
	return nil
}

// Encode returns the properties of v, an AWS SDK struct or a slice of them, by field name. Unset fields are left out,
// and so are empty strings, lists, and objects, because AWS returns them for values the template never set. An empty
// tag value is kept, because a tag's value can be empty.
func Encode(v any) (any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return prune(out), nil
}

// EncodeObject is Encode for a struct. It returns an empty map when v has no set fields.
func EncodeObject(v any) (map[string]any, error) {
	out, err := Encode(v)
	if err != nil {
		return nil, err
	}
	if m, ok := out.(map[string]any); ok {
		return m, nil
	}
	return map[string]any{}, nil
}

// prune removes nil values, empty strings, and empty lists and objects, and the SDK's ResultMetadata. Inside a Tags
// property it keeps empty strings, because a tag's value can be empty, and removes the property only when it is
// empty.
func prune(v any) any {
	return pruneValue(v, false)
}

func pruneValue(v any, inTags bool) any {
	switch t := v.(type) {
	case map[string]any:
		delete(t, "ResultMetadata")
		for k, value := range t {
			pruned := pruneValue(value, inTags || k == "Tags")
			if isEmpty(pruned, inTags) {
				delete(t, k)
			} else {
				t[k] = pruned
			}
		}
		return t
	case []any:
		out := make([]any, 0, len(t))
		for _, value := range t {
			if pruned := pruneValue(value, inTags); !isEmpty(pruned, inTags) {
				out = append(out, pruned)
			}
		}
		return out
	}
	return v
}

// isEmpty reports whether v is nil, or an empty list or object, or an empty string outside a Tags property.
func isEmpty(v any, inTags bool) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return t == "" && !inTags
	case []any:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	}
	return false
}

// String returns the string property name of properties, or "" when it isn't a string.
func String(properties map[string]any, name string) string {
	s, _ := properties[name].(string)
	return s
}

// SetsEmpty reports whether properties sets the property name to "", which a handler that treats a missing property
// as unset must tell apart.
func SetsEmpty(properties map[string]any, name string) bool {
	s, ok := properties[name].(string)
	return ok && s == ""
}

// Strings returns the list of strings property name of properties. Values that aren't strings are left out.
func Strings(properties map[string]any, name string) []string {
	list, _ := properties[name].([]any)
	out := make([]string, 0, len(list))
	for _, v := range list {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// The running states a template can keep an instance in, with a type such as AWS::EC2::InstanceState.
const (
	StateRunning = "running"
	StateStopped = "stopped"
)

// RunningState returns the State property of properties: the running state a template of typeName keeps an instance
// in, StateRunning or StateStopped. Any other value, or none, is a rejected client failure, so nothing reaches AWS.
func RunningState(properties map[string]any, typeName string) (string, error) {
	if s, _ := properties["State"].(string); s == StateRunning || s == StateStopped {
		return s, nil
	}
	return "", &native.Failure{
		Message:     fmt.Sprintf("State of an %s must be %q or %q", typeName, StateRunning, StateStopped),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// Without returns a copy of properties without the named top-level properties.
func Without(properties map[string]any, names ...string) map[string]any {
	out := maps.Clone(properties)
	for _, name := range names {
		delete(out, name)
	}
	return out
}

// Changed returns the top-level properties the patch of request changes, such as EngineVersion for a patch that
// replaces /EngineVersion or /EngineVersion/Major.
func Changed(request native.UpdateRequest) []string {
	out := []string{}
	for _, op := range request.Patch {
		name, _, _ := strings.Cut(strings.TrimPrefix(op.Path, "/"), "/")
		if name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// OperationTag is the tag key a handler whose type finds a lost create by a tag (native.RecoverBySearch) puts on the
// resource, with the record's client token as the value. Read leaves it out, so it never counts as a change.
const OperationTag = "radius-operation-id"

// InRegion returns the option that sets the Region of an AWS SDK client's Options type O, such as docdb.Options, for
// one call. Every SDK client's Options has a Region field.
func InRegion[O any](region string) func(*O) {
	return func(o *O) {
		reflect.ValueOf(o).Elem().FieldByName("Region").SetString(region)
	}
}

// SDKTags returns tags as an AWS SDK service's tag type T, such as docdb types.Tag, which has Key and Value fields.
func SDKTags[T any](tags []Tag) []T {
	out := []T{}
	if err := convert(tags, &out); err != nil {
		panic(fmt.Sprintf("can't convert tags to %T: %v", out, err))
	}
	return out
}

// TagListOf returns tags of an AWS SDK service's tag type T as a resource's Tags property, like TagList, leaving out
// the keys in exclude as well, such as tags a handler keeps its own state in.
func TagListOf[T any](tags []T, exclude ...string) []any {
	var converted []Tag
	if err := convert(tags, &converted); err != nil {
		panic(fmt.Sprintf("can't read tags of type %T: %v", tags, err))
	}
	m := map[string]string{}
	for _, t := range converted {
		if !slices.Contains(exclude, t.Key) {
			m[t.Key] = t.Value
		}
	}
	return TagList(m)
}

// convert copies in to out through JSON, so fields with the same names match.
func convert(in any, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// CaseInsensitive returns a native.Options.Equivalent that treats a string at one of paths as the template's value
// when the two differ only in case, such as a name AWS stores in lowercase.
func CaseInsensitive(paths ...string) func(path string, template any, aws any) bool {
	return func(path string, template any, aws any) bool {
		t, okT := template.(string)
		a, okA := aws.(string)
		return okT && okA && slices.Contains(paths, path) && strings.EqualFold(t, a)
	}
}

// TagLimit returns a rejected failure when the template's Tags and the radius tags a handler adds to the resource are
// more than limit, the most tags AWS allows on it, and nil otherwise. A handler calls it before any AWS call, so the
// message says how many tags the template can set instead of AWS's error after a partial change. resource names the
// resource in the message, such as "an FSx file system".
func TagLimit(properties map[string]any, limit int, radius int, resource string) error {
	n := len(Tags(properties))
	if n+radius <= limit {
		return nil
	}
	return &native.Failure{
		Message:     fmt.Sprintf("AWS allows %d tags on %s, and Radius needs %d of them, so Tags can have at most %d. The template sets %d.", limit, resource, radius, limit-radius, n),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// ReservedTags returns a rejected failure when the template's Tags set a key the handler keeps its own state in, such
// as OperationTag, and nil otherwise. A handler calls it before any AWS call of a create or an update, so a template
// can't change that state.
func ReservedTags(properties map[string]any, keys ...string) error {
	reserved := []string{}
	for _, tag := range Tags(properties) {
		if slices.Contains(keys, tag.Key) && !slices.Contains(reserved, tag.Key) {
			reserved = append(reserved, tag.Key)
		}
	}
	if len(reserved) == 0 {
		return nil
	}
	slices.Sort(reserved)
	return &native.Failure{
		Message:     fmt.Sprintf("Radius keeps its own state in these tags, so a template can't set them: %s. Remove them from Tags.", strings.Join(reserved, ", ")),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// Tag is a tag in CloudFormation's format.
type Tag struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}

// Tags returns the Tags property of properties, in CloudFormation's list format.
func Tags(properties map[string]any) []Tag {
	list, _ := properties["Tags"].([]any)
	out := []Tag{}
	for _, item := range list {
		m, _ := item.(map[string]any)
		key, _ := m["Key"].(string)
		value, _ := m["Value"].(string)
		if key != "" {
			out = append(out, Tag{Key: key, Value: value})
		}
	}
	return out
}

// TagList returns tags for a resource's properties, without tags AWS or UCP add, sorted by key, or nil when none are
// left, so a read matches a template that sets no tags.
func TagList(tags map[string]string) []any {
	keys := slices.Sorted(maps.Keys(tags))
	out := []any{}
	for _, key := range keys {
		if strings.HasPrefix(key, "aws:") || key == OperationTag {
			continue
		}
		out = append(out, map[string]any{"Key": key, "Value": tags[key]})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// TagChanges returns the tags to set and the keys to remove to go from current to desired.
func TagChanges(current []Tag, desired []Tag) (set []Tag, remove []string) {
	want := map[string]string{}
	for _, tag := range desired {
		want[tag.Key] = tag.Value
	}
	have := map[string]string{}
	for _, tag := range current {
		have[tag.Key] = tag.Value
	}
	for _, key := range slices.Sorted(maps.Keys(want)) {
		if value, ok := have[key]; !ok || value != want[key] {
			set = append(set, Tag{Key: key, Value: want[key]})
		}
	}
	for _, key := range slices.Sorted(maps.Keys(have)) {
		if _, ok := want[key]; !ok {
			remove = append(remove, key)
		}
	}
	return set, remove
}

// States says what a resource's state means for an operation that waits for it.
type States struct {
	// Done are the states that finish the operation, such as "available". The first is the state UCP waits for.
	Done []string

	// Failed are the states that finish the operation with a failure, such as "failed".
	Failed []string
}

// Progress returns the progress of an operation whose resource reports state, compared ignoring case. Any other state
// means the operation is still running.
func (s States) Progress(state string) native.Progress {
	switch {
	case containsFold(s.Done, state):
		return native.Progress{Done: true, State: state}
	case containsFold(s.Failed, state):
		return native.Progress{Done: true, State: state, Failure: &native.Failure{Message: fmt.Sprintf("AWS reports the resource as %q", state)}}
	}
	waiting := ""
	if len(s.Done) > 0 {
		waiting = s.Done[0]
	}
	return native.Progress{State: state, Waiting: waiting}
}

func containsFold(list []string, state string) bool {
	return slices.ContainsFunc(list, func(v string) bool { return strings.EqualFold(v, state) })
}

// MemberCall is one call of a create or an update that changes the members of a parent, for ChangeMembers. Removes and
// Adds are the members the call removes and adds, as items of the handler's member list (see native.Members).
type MemberCall struct {
	Removes []any
	Adds    []any
	Call    func() error
}

// ChangeMembers makes calls in order, the AWS calls of a create or an update of a handler whose members m names, and
// stops at the first that fails. The alias owns the members of owned (native.UpdateRequest.Owned or
// native.CreateRequest.Owned), without those the calls removed, which AWS confirmed, and with those they added or were
// adding: save, the request's Checkpoint, saves that before each call that adds members, with them, and after each call
// that removes members. When a call fails, ChangeMembers returns its error as a native.Failure that says which members
// of the parent, whose Parent property is parent, the alias owns (native.Failure.Owned): the members the failed call
// adds stay owned unless AWS rejected it. A removal that failed isn't confirmed, so the alias still owns the member,
// whether or not AWS removed it.
//
// A failure of the first call is rejected when AWS rejected it (see Rejected), and unknown otherwise. A failure of a
// later call is partly applied, as for Calls. A native.Failure the call returns keeps its message and outcome. When a
// checkpoint fails, ChangeMembers makes no more calls, and returns a failure that the calls before it applied.
func ChangeMembers(m *native.Members, owned []map[string]any, save func([]map[string]any) error, parent any, calls ...MemberCall) error {
	return ChangeOwned(save, func(removed []any, added []any) []map[string]any {
		return m.Owned(owned, parent, removed, added)
	}, calls...)
}

// ChangeOwned is ChangeMembers for a handler whose members native.Members can't name, such as Lake Formation
// permissions. own returns what the alias owns, from the request's Owned, given the members AWS confirmed removed, and
// those it may have added.
func ChangeOwned(save func([]map[string]any) error, own func(removed []any, added []any) []map[string]any, calls ...MemberCall) error {
	removed, added := []any{}, []any{}
	// checkpoint saves what the alias owns with the members of the next call, next, which hasn't started. When the save
	// fails, the alias owns what it did without them.
	checkpoint := func(i int, next []any) error {
		if save == nil {
			return nil
		}
		if err := save(own(removed, append(slices.Clone(added), next...))); err != nil {
			failure := &native.Failure{Message: "UCP couldn't save the members the alias owns, so it made no more calls. Deploy again: " + err.Error(), Outcome: native.OutcomePartial, Owned: own(removed, added)}
			if i == 0 {
				failure.Outcome = native.OutcomeRejected
			}
			return failure
		}
		return nil
	}
	for i, c := range calls {
		if len(c.Adds) > 0 {
			if err := checkpoint(i, c.Adds); err != nil {
				return err
			}
		}
		err := c.Call()
		if err == nil {
			removed, added = append(removed, c.Removes...), append(added, c.Adds...)
			if len(c.Removes) > 0 {
				if err := checkpoint(i+1, nil); err != nil {
					return err
				}
			}
			continue
		}
		failure := failureOf(err)
		if failure.Outcome != native.OutcomeRejected {
			added = append(added, c.Adds...)
		}
		if i > 0 {
			failure.Outcome = native.OutcomePartial
		}
		failure.Owned = own(removed, added)
		return failure
	}
	return nil
}

// CreatedMembers returns the result of a create that ChangeMembers or ChangeOwned failed with err: the identifier when a
// call before the failed one changed AWS (native.OutcomePartial), so UCP keeps it, and "" otherwise, so UCP finds the
// create again by its client token.
func CreatedMembers(identifier string, err error) (string, error) {
	var failure *native.Failure
	if errors.As(err, &failure) && failure.Outcome == native.OutcomePartial {
		return identifier, err
	}
	return "", err
}

// failureOf returns err, from a call that changes AWS, as a new native.Failure with how much of the call AWS applied: a
// native.Failure's outcome, rejected when AWS rejected the call (see Rejected) or the request caused it and no earlier
// attempt may have reached AWS, and unknown otherwise.
func failureOf(err error) *native.Failure {
	var answered *native.Failure
	if errors.As(Rejected(err), &answered) {
		return &native.Failure{Message: answered.Message, ClientError: answered.ClientError, Conflict: answered.Conflict, Throttled: answered.Throttled, Outcome: answered.Outcome}
	}
	if isClientFault(err) {
		return &native.Failure{Message: err.Error(), ClientError: true, Outcome: native.OutcomeRejected}
	}
	return &native.Failure{Message: err.Error(), Throttled: throttled(err), Outcome: native.OutcomeUnknown}
}

// Calls makes calls in order, such as the AWS calls of an update, and stops at the first that fails. It returns the
// error of the first call as it is, for the handler to pass to Rejected. It returns the error of a later call as a
// native.Failure whose outcome is partly applied, because the calls before it changed AWS, and that is a client error
// only when the request caused it, not throttling or a retry an earlier attempt of which may have reached AWS. It is
// throttled when AWS throttled the call.
func Calls(calls ...func() error) error {
	for i, call := range calls {
		err := call()
		if err == nil {
			continue
		}
		if i == 0 {
			return err
		}
		var failure *native.Failure
		if errors.As(err, &failure) {
			return err
		}
		return &native.Failure{Message: err.Error(), ClientError: isClientFault(err), Throttled: throttled(err), Outcome: native.OutcomePartial}
	}
	return nil
}

// isClientFault reports whether the request caused err: AWS answered it as a client fault, other than throttling, and
// no earlier attempt of the call may have reached AWS.
func isClientFault(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && (apiErr.ErrorFault() == smithy.FaultClient || apiErr.ErrorCode() == "ValidationException") &&
		!throttled(err) && !Retried(err)
}

// FieldNames returns the names of the exported fields of v, a struct or a pointer to one, such as an AWS SDK input.
func FieldNames(v any) []string {
	t := reflect.TypeOf(v)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	out := []string{}
	for i := range t.NumField() {
		if f := t.Field(i); f.IsExported() {
			out = append(out, f.Name)
		}
	}
	return out
}
