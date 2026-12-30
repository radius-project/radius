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

// Package datazone has the native handlers for Amazon DataZone resources that have no CloudFormation type: business
// glossaries, their terms, and custom asset types. Each lives in a DataZone domain, so its identifier starts with the
// domain's ID.
package datazone

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/service/datazone"
	"github.com/aws/smithy-go/middleware"
	"github.com/wI2L/jsondiff"

	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	// notFoundCode is the code of a resource AWS doesn't have, and conflictCode of a change AWS can't make because of
	// another resource, such as a name another glossary has, or a glossary that still has terms.
	notFoundCode = "ResourceNotFoundException"
	conflictCode = "ConflictException"

	// statusEnabled and statusDisabled are the states of a glossary and of a term. AWS deletes only a disabled one.
	statusEnabled  = "ENABLED"
	statusDisabled = "DISABLED"

	// getVisibility is how long after a create a Get may still not show the new resource, for a type UCP finds by Get
	// (native.Options.CreateVisibility). AWS doesn't document it, and Get showed every create at once in runs against
	// AWS, so this is a margin, not a measurement.
	getVisibility = 30 * time.Second

	// searchVisibility is how long after a create Search may still not show the new resource, for a type whose Find
	// searches. AWS doesn't document it. Search showed a new glossary after 2 to 8 seconds in runs against AWS, so
	// this is a margin over that.
	searchVisibility = time.Minute
)

// deniedCode is DataZone's answer both to a caller without a permission and to a call about a domain that doesn't
// exist, such as one deleted outside Radius, so UCP can't take it as not found.
const deniedCode = "AccessDeniedException"

// inRegion returns the options of a call in region. A call DataZone denies gets deniedDomain's message, so a user
// whose domain was deleted learns why a delete keeps failing.
func inRegion(region string) func(*datazone.Options) {
	return func(o *datazone.Options) {
		o.Region = region
		o.APIOptions = append(slices.Clone(o.APIOptions), func(stack *middleware.Stack) error {
			return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("radiusDeniedDomain", func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
				out, metadata, err := next.HandleInitialize(ctx, in)
				if awsapi.HasCode(err, deniedCode) {
					err = &deniedDomain{err: err}
				}
				return out, metadata, err
			}), middleware.Before)
		})
	}
}

// deniedDomain is a call DataZone denied. Its message adds that the domain may be gone, because DataZone answers a
// call about a domain that doesn't exist the same way as one the caller has no permission for. It unwraps to the
// call's error, so it sorts as that error does.
type deniedDomain struct {
	err error
}

func (e *deniedDomain) Error() string {
	return e.err.Error() + ". DataZone answers this both for a missing permission and for a domain that doesn't exist, " +
		"so the domain may have been deleted outside Radius"
}

func (e *deniedDomain) Unwrap() error {
	return e.err
}

var (

	// domainID is the form of a domain ID, and resourceID of a project, glossary, or term ID, from the AWS API
	// reference.
	domainID   = regexp.MustCompile(`^dzd[-_][a-zA-Z0-9_-]{1,36}$`)
	resourceID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,36}$`)
)

// lengthBetween returns whether a string has from min to max characters.
func lengthBetween(min int, max int) func(string) bool {
	return func(s string) bool {
		n := utf8.RuneCountInString(s)
		return n >= min && n <= max
	}
}

// oneOf returns whether a string is one of values.
func oneOf(values ...string) func(string) bool {
	return func(s string) bool { return slices.Contains(values, s) }
}

// stringOf returns the string property name of properties, or nil when the template leaves it out.
func stringOf(properties map[string]any, name string) *string {
	s, ok := properties[name].(string)
	if !ok {
		return nil
	}
	return &s
}

// statusOr returns the template's Status, or ENABLED, AWS's default, when the template leaves it out.
func statusOr(properties map[string]any) string {
	if status := awsapi.String(properties, "Status"); status != "" {
		return status
	}
	return statusEnabled
}

// splitID returns the domain and the ID of an identifier, the domain's ID and the resource's joined with "|". second
// names what follows the domain, such as Id. An identifier of another form is a client failure, so it is never sent.
func splitID(typeName string, identifier string, second string, valid func(string) bool) (string, string, error) {
	domain, id, ok := strings.Cut(identifier, "|")
	if !ok || !domainID.MatchString(domain) || !valid(id) {
		return "", "", &native.Failure{
			Message:     fmt.Sprintf("the identifier %q of an %s must be DomainIdentifier|%s", identifier, typeName, second),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	return domain, id, nil
}

// createError returns the error of a create AWS answered with err. A ConflictException means AWS made nothing: the
// name is taken, or an earlier attempt of this create, which sent the same client token and which AWS's search doesn't
// show yet, made the resource with other values. The failure says so, because AWS's message alone doesn't. After an SDK
// retry, an earlier attempt may have made the resource, so awsapi.Rejected reports the outcome as unknown.
func createError(what string, err error) error {
	if awsapi.HasCode(err, conflictCode) && !awsapi.Retried(err) {
		return &native.Failure{
			Message: fmt.Sprintf("AWS made no %s: the name is taken, or an earlier attempt of this deploy, which AWS doesn't show yet, made the %s "+
				"with other values. Use another name, or deploy again later: %s", what, what, err.Error()),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	return awsapi.Rejected(err)
}

// deleteError returns the error of a delete AWS answered with err: ErrNotFound when AWS has no such resource, and a
// conflict when AWS keeps it because other resources need it, such as a glossary's terms. UCP answers a conflict with
// 409 and changes nothing, so the caller deletes again once those resources are gone.
func deleteError(err error, blocked string) error {
	if awsapi.HasCode(err, conflictCode) && !awsapi.Retried(err) {
		return &native.Failure{
			Message:     fmt.Sprintf("AWS can't delete it while it has %s. Delete them first, then delete again: %s", blocked, err.Error()),
			ClientError: true,
			Conflict:    true,
			Outcome:     native.OutcomeRejected,
		}
	}
	return awsapi.Rejected(awsapi.NotFound(err, notFoundCode))
}

// statusDelete is the delete of a resource that AWS deletes only while it is disabled, such as a glossary.
type statusDelete struct {
	// read returns the resource's status, or ErrNotFound.
	read func(context.Context) (string, error)

	// setStatus enables or disables the resource, and deleteCall deletes it, returning its error as deleteError does.
	setStatus  func(context.Context, string) error
	deleteCall func(context.Context) error
}

// token returns the resource's status before the delete's first call, which UCP saves on the record and passes to
// every attempt of the delete (native.DeletePreparer), or "" when AWS has no such resource.
func (d statusDelete) token(ctx context.Context) (string, error) {
	status, err := d.read(ctx)
	if errors.Is(err, native.ErrNotFound) {
		return "", nil
	}
	return status, err
}

// run disables the resource when it is enabled, and deletes it. When AWS rejects the delete, it enables the resource
// again if it was enabled before the delete's first call, as token says, or before this attempt, so a delete AWS
// rejects leaves the resource as it was, even after an attempt that disabled it and then stopped, such as when UCP
// restarted. A delete that may have reached AWS leaves the resource disabled, and the next attempt sends it again. An
// empty token, for a delete UCP saved no token for, counts as the resource's status now.
func (d statusDelete) run(ctx context.Context, token string) error {
	status, err := d.read(ctx)
	if err != nil {
		return awsapi.RejectedRead(err)
	}
	enabled := status != statusDisabled
	wasEnabled := enabled || token == statusEnabled
	if enabled {
		if err := d.setStatus(ctx, statusDisabled); err != nil {
			return awsapi.Rejected(awsapi.NotFound(err, notFoundCode))
		}
	}
	err = d.deleteCall(ctx)
	if err == nil || !wasEnabled || errors.Is(err, native.ErrNotFound) {
		return err
	}
	// AWS kept the resource when it rejected the delete: a failure that says so, or a client fault after one attempt.
	var failure *native.Failure
	isFailure := errors.As(err, &failure)
	if isFailure && failure.Outcome != native.OutcomeRejected || !isFailure && (!ucp_aws.IsClientFault(err) || awsapi.Retried(err)) {
		return err
	}
	if restoreErr := d.setStatus(ctx, statusEnabled); restoreErr != nil {
		return &native.Failure{
			Message:   fmt.Sprintf("%s. Enabling it again, after AWS kept it, failed, so it stays disabled: %s", err.Error(), restoreErr.Error()),
			Conflict:  isFailure && failure.Conflict,
			Throttled: awsapi.Throttled(restoreErr),
			Outcome:   native.OutcomePartial,
		}
	}
	return err
}

// removes reports whether the update's patch removes the top-level property name, which the template managed and no
// longer sets. A property the template never set isn't in the patch, whatever AWS has.
func removes(request native.UpdateRequest, name string) bool {
	return slices.ContainsFunc(request.Patch, func(op jsondiff.Operation) bool {
		return op.Path == "/"+name && (op.Type == jsondiff.OperationRemove || op.Value == nil)
	})
}

// cantRemove is the failure of an update that removes a property AWS has no call to remove.
func cantRemove(typeName string, name string) error {
	return awsapi.Invalid(typeName, name, "kept, because AWS has no call that removes it")
}

// held reports whether another alias holds the resource with the identifier, for a Find (native.CreateRequest.Held).
func held(ctx context.Context, request native.CreateRequest, identifier string) (bool, error) {
	if request.Held == nil {
		return false, nil
	}
	return request.Held(ctx, identifier)
}

// claim returns the resource a lost create made, once Find read live resources with the create's name, matches,
// which AWS keeps unique, or "" when there are none. A resource with the create's name, and even with all its values,
// may be one made outside Radius, which a DELETE must never adopt and delete, and Search can't tell which create made
// a resource. So claim sends the create again with the lost create's values and client token (resend), and goes by
// AWS's answer, as runs against real AWS showed it:
//
//   - An ID: AWS returns the resource of the create that sent the token with these values, before it checks the name,
//     so the lost create made it, even if it was changed since. When it isn't a match and AWS doesn't have it, AWS
//     deleted the create's resource, and the match is another one: "".
//   - ConflictException: AWS has no resource this token made with these values, and the name is taken, so the match
//     isn't the lost create's, and claim returns a conflict that says so (native.Failure.NotMadeByCreate): a PUT gets
//     409, and a DELETE removes only the record, and neither changes AWS. AWS doesn't say how
//     long it keeps a token, so once it no longer keeps the lost create's, the create's own resource gets the same
//     conflict.
//
// The resend makes a resource only when the name is free by then, such as when the match was deleted after Find read
// it, and that resource is the create's (native.Options.FindMayCreate).
func claim(ctx context.Context, what string, name string, matches []string, resend func(context.Context) (string, error), read func(context.Context, string) error) (string, error) {
	if len(matches) == 0 {
		return "", nil
	}
	identifier, err := resend(ctx)
	switch {
	case awsapi.HasCode(err, conflictCode):
		return "", &native.Failure{
			Message: fmt.Sprintf("AWS has a %s named %q (%s) that an interrupted create of this resource didn't make: AWS answered that create, "+
				"sent again with its client token, with %s. Another writer may have made it, or AWS no longer keeps the create's token. UCP "+
				"took nothing and changed nothing. Remove or rename that %s in AWS, then retry: %s", what, name, strings.Join(matches, ", "),
				conflictCode, what, err.Error()),
			ClientError:     true,
			Conflict:        true,
			NotMadeByCreate: true,
			Outcome:         native.OutcomeRejected,
		}
	case err != nil:
		return "", err
	case slices.Contains(matches, identifier):
		return identifier, nil
	}
	if err := read(ctx, identifier); errors.Is(err, native.ErrNotFound) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	return identifier, nil
}

// maxSearchResults is the most results AWS returns from one Search call.
const maxSearchResults = 50
