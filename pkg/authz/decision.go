/*
Copyright 2026 The Radius Authors.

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

package authz

import (
	"context"
	"fmt"
	"slices"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

const (
	// LogFieldMode is the log key for the authorization mode.
	LogFieldMode = "authzMode"

	// LogFieldWouldDeny marks a denial that was logged in dry-run mode instead of rejected.
	LogFieldWouldDeny = "authzWouldDeny"

	// LogFieldDenied marks a denial that was rejected in enforce mode.
	LogFieldDenied = "authzDenied"

	// LogFieldCode is the log key for the authorization error code.
	LogFieldCode = "authzCode"

	// LogFieldAction is the log key for the caller's requested action.
	LogFieldAction = "authzAction"

	// LogFieldTarget is the log key for the caller's requested target.
	LogFieldTarget = "authzTarget"

	// LogFieldRule is the log key for the public admission rule identifier.
	LogFieldRule = "authzRule"

	// LogFieldCaller, LogFieldReason and LogFieldFields are the log keys for a
	// denial's verified caller, rule identifier and mismatched input field names.
	LogFieldCaller = "authzCaller"
	LogFieldReason = "authzReason"
	LogFieldFields = "authzFields"
)

// Decision is the result of an authorization check.
type Decision struct {
	// Allowed is true when the check passed.
	Allowed bool

	// Code is the error code for a denial, such as "AuthorizationFailed".
	Code string

	// Action is the caller's requested action, such as "Applications.Core/containers/write".
	Action string

	// Target is the caller's requested resource ID or scope, not a resource discovered
	// while evaluating permissions.
	Target string

	// Rule is the public identifier of the admission rule that rejected the request,
	// such as "control-plane-secret". It is required for AdmissionPolicyDenied.
	Rule string

	// Caller, Reason and Fields are copied to the DeniedError; see there.
	Caller string
	Reason string
	Fields []string
}

// DeniedError is returned by Apply when a denial is enforced.
type DeniedError struct {
	// Code is the error code for the denial.
	Code string

	// Action is the caller's requested action. It is required for ARM responses.
	Action string

	// Target is the caller's requested resource ID or scope, not a resource discovered
	// while evaluating permissions. It is required for ARM responses.
	Target string

	// Rule is the public admission rule identifier. It is required for, and only
	// included in, AdmissionPolicyDenied responses.
	Rule string

	// Detail is public text appended to TargetClusterNotReady responses only. It names the
	// Kubernetes objects and permissions the target cluster lacks, never credentials.
	Detail string

	// Caller identifies the verified caller. It is only logged, never included
	// in Error or a response.
	Caller string

	// Reason is the closed-set identifier of the check that denied the request,
	// such as "body-not-approved".
	Reason string

	// Fields names, never values, the bound input fields that differ from the
	// approved input. Error and publicDetail decide where Reason and Fields go.
	Fields []string
}

// Error implements the error interface.
func (e *DeniedError) Error() string {
	code := e.Code
	if code == "" {
		code = CodeAuthorizationFailed
	}

	message := fmt.Sprintf("authorization denied (%s)", code)
	if e.Action != "" {
		message += fmt.Sprintf(" for action %q", e.Action)
	}
	if e.Target != "" {
		message += fmt.Sprintf(" on target %q", e.Target)
	}
	if e.Reason != "" {
		message += fmt.Sprintf(" (reason %q)", e.Reason)
	}
	if len(e.Fields) > 0 {
		message += fmt.Sprintf(" (mismatched input fields: %s)", strings.Join(e.Fields, ", "))
	}

	return message
}

// CodeAuthorizationFailed is used when a denial does not carry a specific code.
const CodeAuthorizationFailed = v1.CodeAuthorizationFailed

// Apply acts on an authorization decision according to mode. It returns nil when the
// decision is allowed or mode is off, logs and returns nil for a denial in dry-run mode,
// and logs and returns a *DeniedError for a denial in enforce mode. An unknown mode
// fails closed, even for allowed decisions.
func Apply(ctx context.Context, mode Mode, decision Decision) error {
	switch mode {
	case "", ModeOff, ModeDryRun, ModeEnforce:
	default:
		return fmt.Errorf("invalid authorization mode %q", mode)
	}

	if decision.Allowed || mode == "" || mode == ModeOff {
		return nil
	}

	code := decision.Code
	if code == "" {
		code = CodeAuthorizationFailed
	}

	if mode == ModeDryRun {
		ucplog.FromContextOrDiscard(ctx).Info("authorization check would deny request",
			append([]any{LogFieldWouldDeny, true}, decisionLogFields(code, decision)...)...)
		return nil
	}

	ucplog.FromContextOrDiscard(ctx).Info("authorization check denied request",
		append([]any{LogFieldDenied, true}, decisionLogFields(code, decision)...)...)

	return &DeniedError{Code: code, Action: decision.Action, Target: decision.Target, Rule: decision.Rule,
		Caller: decision.Caller, Reason: decision.Reason, Fields: slices.Clone(decision.Fields)}
}

// decisionLogFields returns the log fields of a denial.
func decisionLogFields(code string, decision Decision) []any {
	fields := []any{
		LogFieldCode, code,
		LogFieldAction, decision.Action,
		LogFieldTarget, decision.Target,
		LogFieldRule, decision.Rule,
	}
	return append(fields, DenialDetailLogFields(decision.Caller, decision.Reason, decision.Fields)...)
}

// DenialDetailLogFields returns the caller, reason and fields log fields that
// are set, so log consumers see no empty keys.
func DenialDetailLogFields(caller, reason string, inputFields []string) []any {
	var fields []any
	if caller != "" {
		fields = append(fields, LogFieldCaller, caller)
	}
	if reason != "" {
		fields = append(fields, LogFieldReason, reason)
	}
	if len(inputFields) > 0 {
		fields = append(fields, LogFieldFields, strings.Join(inputFields, ","))
	}
	return fields
}
