// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"fmt"
	"slices"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	api "github.com/radius-project/radius/pkg/ucp/api/authorization/v20250801preview"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// UserOutcome is the loggable result of the optional user-policy overlay.
type UserOutcome string

const (
	// UserSkipped means user policy is not configured or is Disabled. No subject
	// was resolved and no user check was evaluated.
	UserSkipped UserOutcome = "skipped"
	// UserAllowed means user policy allowed every check.
	UserAllowed UserOutcome = "allow"
	// UserWouldDeny means DryRun user policy denied a check; work proceeds.
	UserWouldDeny UserOutcome = "wouldDeny"
	// UserDenied means Enforce user policy denied a check, or the resolver
	// rejected the subject.
	UserDenied UserOutcome = "deny"
	// UserUnavailable means configured user policy could not decide.
	UserUnavailable UserOutcome = "unavailable"
)

// UserCheck reports one overlay decision. Code and Reason are set for
// UserWouldDeny, UserDenied and UserUnavailable; Denied lists denied checks.
type UserCheck struct {
	Mode       api.UserAuthorizationMode
	Generation int64
	Outcome    UserOutcome
	Code       string
	Reason     string
	Denied     []authorization.Check
}

// CheckUser applies user policy as an optional overlay on component-authorized
// execution work. Component mode alone decides whether execution records are
// used; this helper never enables or disables them.
//
// The user mode is read from the same fresh snapshot that evaluates the checks:
//   - policy nil, or Disabled: UserSkipped, resolve is not called, nil error.
//   - DryRun: denials return UserWouldDeny, are logged, and return a nil error.
//   - Enforce: denials return UserDenied with an AuthorizationFailed (403) error.
//   - Configured but stale or unavailable policy, a resolver error, an
//     incomplete decision or an unknown mode return UserUnavailable with an
//     AuthorizationUnavailable (503) error, in DryRun as well as Enforce.
//
// A resolver *authz.DeniedError (for example a subject mismatch) is returned
// unchanged with UserDenied. The returned error is non-nil exactly when the
// caller must not proceed.
func CheckUser(ctx context.Context, policy PolicyEvaluator, resolve func() (authorization.Identity, error), checks []authorization.Check, method, target string) (UserCheck, error) {
	if policy == nil {
		return UserCheck{Generation: -1, Outcome: UserSkipped}, nil
	}
	evaluation, err := policy.EvaluateChecks(resolve, slices.Clone(checks))
	result := UserCheck{Mode: evaluation.Mode, Generation: evaluation.Generation}
	logger := ucplog.FromContextOrDiscard(ctx)
	fail := func(outcome UserOutcome, code string, cause error) (UserCheck, error) {
		result.Outcome, result.Code, result.Reason = outcome, code, cause.Error()
		logger.Error(cause, "User authorization execution check", "mode", string(result.Mode),
			"generation", result.Generation, "method", method, "result", string(outcome), "code", code)
		denied := &authz.DeniedError{Code: code, Action: method, Target: target}
		return result, fmt.Errorf("%w: %w", denied, cause)
	}
	if err != nil {
		var denied *authz.DeniedError
		if errors.As(err, &denied) {
			result.Outcome, result.Code, result.Reason = UserDenied, denied.Code, err.Error()
			return result, err
		}
		return fail(UserUnavailable, v1.CodeAuthorizationUnavailable, err)
	}
	switch evaluation.Mode {
	case "", api.UserAuthorizationModeDisabled:
		// An empty mode with a nil error is an unconfigured runtime.
		result.Outcome = UserSkipped
		return result, nil
	case api.UserAuthorizationModeDryRun, api.UserAuthorizationModeEnforce:
	default:
		return fail(UserUnavailable, v1.CodeAuthorizationUnavailable, fmt.Errorf("unknown user authorization mode %q", evaluation.Mode))
	}
	if len(evaluation.Decisions) != len(checks) {
		return fail(UserUnavailable, v1.CodeAuthorizationUnavailable, fmt.Errorf("incomplete policy decision"))
	}
	for i, decision := range evaluation.Decisions {
		if decision.Check != checks[i] {
			return fail(UserUnavailable, v1.CodeAuthorizationUnavailable, fmt.Errorf("policy decision does not match check"))
		}
		if !decision.Allowed {
			result.Denied = append(result.Denied, decision.Check)
		}
	}
	if len(result.Denied) == 0 {
		result.Outcome = UserAllowed
		return result, nil
	}
	reason := fmt.Sprintf("user policy denies %d of %d checks", len(result.Denied), len(checks))
	if evaluation.Mode == api.UserAuthorizationModeEnforce {
		return fail(UserDenied, v1.CodeAuthorizationFailed, errors.New(reason))
	}
	result.Outcome, result.Code, result.Reason = UserWouldDeny, v1.CodeAuthorizationFailed, reason
	for _, check := range result.Denied {
		logger.Info("User authorization execution check", "mode", string(result.Mode), "generation", result.Generation,
			"method", method, "result", string(UserWouldDeny), "permission", check.Permission, "target", authorization.RedactTarget(check.Target))
	}
	return result, nil
}
