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

package quicksight

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/quicksight"
	"github.com/aws/aws-sdk-go-v2/service/quicksight/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	templateAliasType = "AWS::QuickSight::TemplateAlias"

	// maxTemplateIDLength and maxAliasLength are the documented maximum lengths of TemplateId and AliasName.
	maxTemplateIDLength = 512
	maxAliasLength      = 2048
)

var (
	_ native.Handler           = (*TemplateAlias)(nil)
	_ native.IdentifierEncoder = (*TemplateAlias)(nil)
	_ native.RecordReader      = (*TemplateAlias)(nil)
	_ native.UpdatePreparer    = (*TemplateAlias)(nil)
)

// TemplateAlias serves AWS::QuickSight::TemplateAlias: a name that points to a version of a template. Its identifier
// is AwsAccountId, TemplateId, and AliasName, joined with "|". An update points the alias to another version, and a
// delete leaves the alias in AWS (see Delete). The identifier is known before the create, so a lost create is found by
// it. Names that start with $, such as $LATEST, are AWS's own and can't be managed.
type TemplateAlias struct {
	api  API
	wait pause
}

// NewTemplateAlias returns the handler for Quick Sight template aliases.
func NewTemplateAlias(api API) *TemplateAlias {
	return &TemplateAlias{api: api, wait: sleep}
}

// TypeName returns AWS::QuickSight::TemplateAlias.
func (h *TemplateAlias) TypeName() string {
	return templateAliasType
}

// Options returns how UCP uses the handler. AWS lists aliases only by template, so the type can't be listed.
func (h *TemplateAlias) Options() native.Options {
	return native.Options{List: native.ListNone, Recovery: native.RecoverByIdentifier, CreateTimeout: timeout, UpdateTimeout: timeout}
}

// aliasID names an alias: a name on a template of an account.
type aliasID struct {
	account, template, alias string
}

func (id aliasID) String() string {
	return strings.Join([]string{id.account, id.template, id.alias}, "|")
}

// parseAlias returns the alias the properties name. ok is false when they don't name all of it.
func parseAlias(properties map[string]any) (id aliasID, ok bool, err error) {
	if id.account, err = accountID(templateAliasType, properties); err != nil {
		return aliasID{}, false, err
	}
	if id.template, err = resourceID(templateAliasType, properties, "TemplateId", maxTemplateIDLength); err != nil {
		return aliasID{}, false, err
	}
	if id.alias, err = resourceID(templateAliasType, properties, "AliasName", maxAliasLength); err != nil {
		return aliasID{}, false, err
	}
	return id, id.account != "" && id.template != "" && id.alias != "", nil
}

// parseAliasID returns the alias an identifier names.
func parseAliasID(identifier string) (aliasID, error) {
	parts := strings.Split(identifier, "|")
	if len(parts) == 3 {
		id := aliasID{account: parts[0], template: parts[1], alias: parts[2]}
		if accountPattern.MatchString(id.account) && validID(id.template, maxTemplateIDLength) && validID(id.alias, maxAliasLength) {
			return id, nil
		}
	}
	return aliasID{}, invalid(templateAliasType, "%q is not the identifier of a Quick Sight template alias: it must be AwsAccountId|TemplateId|AliasName, with an AliasName that doesn't start with $", identifier)
}

// templateVersion returns the template's TemplateVersionNumber, which must be a whole number of at least 1. A
// template's numbers arrive as float64 from JSON, which holds every whole number below 2^53 exactly.
func templateVersion(properties map[string]any) (int64, error) {
	var v int64
	switch n := properties["TemplateVersionNumber"].(type) {
	case float64:
		if n != math.Trunc(n) || n < 1 || n >= math.MaxInt64 {
			return 0, invalid(templateAliasType, "TemplateVersionNumber must be a whole number of at least 1")
		}
		v = int64(n)
	case int:
		v = int64(n)
	case int64:
		v = n
	default:
		return 0, invalid(templateAliasType, "set TemplateVersionNumber to the number of a version of the template")
	}
	if v < 1 {
		return 0, invalid(templateAliasType, "TemplateVersionNumber must be a whole number of at least 1")
	}
	return v, nil
}

// Identifier returns AwsAccountId|TemplateId|AliasName, or "" when the properties don't give all of them. UCP calls it
// before any AWS call, so a template with a value AWS would reject is rejected here.
func (h *TemplateAlias) Identifier(properties map[string]any) (string, error) {
	id, ok, err := parseAlias(properties)
	if err != nil || !ok {
		return "", err
	}
	if _, present := properties["TemplateVersionNumber"]; present {
		if _, err := templateVersion(properties); err != nil {
			return "", err
		}
	}
	return id.String(), nil
}

func (h *TemplateAlias) describe(ctx context.Context, region string, id aliasID) (*types.TemplateAlias, error) {
	out, err := h.api.DescribeTemplateAlias(ctx, &quicksight.DescribeTemplateAliasInput{
		AwsAccountId: aws.String(id.account),
		TemplateId:   aws.String(id.template),
		AliasName:    aws.String(id.alias),
	}, inRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, "ResourceNotFoundException")
	}
	if out.TemplateAlias == nil {
		// AWS's API reference marks the field optional. An answer without it doesn't show the alias is gone, so the
		// read fails rather than make UCP send a create again or drop the record.
		return nil, fmt.Errorf("%s: AWS answered DescribeTemplateAlias for %q without the alias", templateAliasType, id)
	}
	return out.TemplateAlias, nil
}

// Read returns the alias's properties, as ReadRecorded does without a record.
func (h *TemplateAlias) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	properties, _, err := h.ReadRecorded(ctx, region, identifier, nil)
	return properties, err
}

// ReadRecorded returns the alias's properties. AWS's TemplateAlias marks every field optional, so when AWS leaves out
// TemplateVersionNumber, it is recorded's, the version the last deploy applied, and with no record it is left out and
// returned as unknown, so an unchanged deploy doesn't send an update each time. Arn is left out when AWS doesn't
// return it.
func (h *TemplateAlias) ReadRecorded(ctx context.Context, region string, identifier string, recorded map[string]any) (map[string]any, []string, error) {
	id, err := parseAliasID(identifier)
	if err != nil {
		return nil, nil, err
	}
	alias, err := h.describe(ctx, region, id)
	if err != nil {
		return nil, nil, err
	}
	properties := map[string]any{
		"AwsAccountId": id.account,
		"TemplateId":   id.template,
		"AliasName":    id.alias,
	}
	if alias.Arn != nil {
		properties["Arn"] = *alias.Arn
	}
	switch version, ok := recorded["TemplateVersionNumber"]; {
	case alias.TemplateVersionNumber != nil:
		properties["TemplateVersionNumber"] = float64(*alias.TemplateVersionNumber)
	case ok && version != nil:
		properties["TemplateVersionNumber"] = version
	default:
		return properties, []string{"TemplateVersionNumber"}, nil
	}
	return properties, nil, nil
}

// point points the alias to version, for an alias that exists, and waits until a read shows it. checked says the
// worker checks the version again once point returns (see UpdateProgress): only then can AWS's answer to the update
// confirm it for reads without a version.
func (h *TemplateAlias) point(ctx context.Context, region string, id aliasID, version int64, checked bool) error {
	out, err := h.api.UpdateTemplateAlias(ctx, &quicksight.UpdateTemplateAliasInput{
		AwsAccountId:          aws.String(id.account),
		TemplateId:            aws.String(id.template),
		AliasName:             aws.String(id.alias),
		TemplateVersionNumber: aws.Int64(version),
	}, inRegion(region))
	if err != nil {
		return startError(templateAliasType, "template", err)
	}
	return h.confirm(ctx, region, id, version, checked && answers(out.TemplateAlias, region, id, version))
}

// answers reports whether alias, from AWS's answer to an update in region, shows the alias with the identifier
// pointing to version. The answer must name the alias, by its name or its ARN, and an answer that names another
// alias, or the alias in another region or account, shows nothing.
func answers(alias *types.TemplateAlias, region string, id aliasID, version int64) bool {
	if alias == nil || aws.ToInt64(alias.TemplateVersionNumber) != version || alias.AliasName == nil && alias.Arn == nil {
		return false
	}
	if alias.AliasName != nil && *alias.AliasName != id.alias {
		return false
	}
	return alias.Arn == nil || strings.HasSuffix(*alias.Arn, fmt.Sprintf(":quicksight:%s:%s:template/%s/alias/%s", region, id.account, id.template, id.alias))
}

// confirm reads the alias until it shows version, for up to confirmReads reads. AWS accepted the change, but until a
// read shows it, the next deploy could read the previous version and keep it. So when no read shows it, confirm
// returns a failure whose outcome is unknown, and the next deploy sends the template's version again. A read without
// a version, which AWS's TemplateAlias allows, shows neither the old version nor the new one. It confirms the change
// when answered, which says AWS's answer to the update showed version, unless an earlier read showed another version:
// then only a read that shows version does. The worker checks the version again (see UpdateProgress).
func (h *TemplateAlias) confirm(ctx context.Context, region string, id aliasID, version int64, answered bool) error {
	var err error
	versionless, other := false, false
	for i := range confirmReads {
		if i > 0 {
			h.wait(ctx, confirmPause)
		}
		if ctx.Err() != nil {
			err = ctx.Err()
			break
		}
		var alias *types.TemplateAlias
		if alias, err = h.describe(ctx, region, id); err == nil && alias.TemplateVersionNumber != nil && *alias.TemplateVersionNumber == version {
			return nil
		}
		other = other || err == nil && alias.TemplateVersionNumber != nil
		versionless = err == nil && alias.TemplateVersionNumber == nil
		if versionless && answered && !other {
			return nil
		}
	}
	message := fmt.Sprintf("%s: AWS accepted pointing the alias %q to version %d, but no read showed it within %s, so UCP can't tell what AWS has. Deploy again.",
		templateAliasType, id, version, confirmReads*confirmPause)
	switch {
	case err != nil:
		message += " The last read failed: " + err.Error()
	case other:
		message += " A read showed another version."
	case versionless:
		message += " AWS returned the alias without its TemplateVersionNumber."
	}
	return &native.Failure{Message: message, Outcome: native.OutcomeUnknown}
}

// Create creates the alias. When AWS already has it, such as after a create whose response was lost, Create points it
// to the template's version instead, so it ends as the template sets it either way. When that fails after the SDK
// retried the create (awsapi.Retried), the outcome is unknown, because the create's first attempt may have made it.
func (h *TemplateAlias) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	id, ok, err := parseAlias(request.Properties)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", invalid(templateAliasType, "set AwsAccountId, TemplateId, and AliasName")
	}
	version, err := templateVersion(request.Properties)
	if err != nil {
		return "", err
	}
	_, err = h.api.CreateTemplateAlias(ctx, &quicksight.CreateTemplateAliasInput{
		AwsAccountId:          aws.String(id.account),
		TemplateId:            aws.String(id.template),
		AliasName:             aws.String(id.alias),
		TemplateVersionNumber: aws.Int64(version),
	}, inRegion(request.Region))
	if awsapi.HasCode(err, "ResourceExistsException") {
		// Create's progress doesn't check the version, so only a read that shows it confirms it.
		pointErr := h.point(ctx, request.Region, id, version, false)
		if pointErr != nil && awsapi.Retried(err) {
			// An earlier attempt of this create may have made the alias, so a failed update doesn't show the create
			// made nothing, and UCP keeps the record.
			var failure *native.Failure
			return id.String(), &native.Failure{
				Message: fmt.Sprintf("%s: AWS answered a retry of the create with ResourceExistsException, so an earlier attempt may have made the alias %q, and pointing it to version %d failed. Deploy again: %v",
					templateAliasType, id, version, pointErr),
				Throttled: errors.As(pointErr, &failure) && failure.Throttled,
				Outcome:   native.OutcomeUnknown,
			}
		}
		return id.String(), pointErr
	}
	if err == nil {
		return id.String(), nil
	}
	// A create AWS didn't reject, such as one whose answer was lost, may have made the alias, so the identifier is kept
	// with the error.
	if err = startError(templateAliasType, "template", err); rejected(err) {
		return "", err
	}
	return id.String(), err
}

// Update points the alias to the template's version. AWS answers ResourceNotFoundException for a version the template
// doesn't have as well as for a missing alias, so it is returned as AWS's rejection, not as a missing alias.
func (h *TemplateAlias) Update(ctx context.Context, request native.UpdateRequest) error {
	id, err := parseAliasID(request.Identifier)
	if err != nil {
		return err
	}
	version, err := templateVersion(request.Desired)
	if err != nil {
		return err
	}
	// An update UCP reserved before it kept the version as the update's state has none, and then its progress doesn't
	// check the version, so only a read that shows it confirms it.
	return h.point(ctx, request.Region, id, version, request.State != "")
}

// Delete changes nothing. AWS's docs say DeleteTemplateAlias also deletes the template version the alias points to,
// which the template owns, so the type's metadata makes a delete leave the alias in AWS, and UCP never calls it.
func (h *TemplateAlias) Delete(ctx context.Context, region string, identifier string) error {
	return nil
}

// List returns nothing, because AWS lists aliases only by template.
func (h *TemplateAlias) List(ctx context.Context, region string) ([]native.Resource, error) {
	return nil, nil
}

// UpdateState returns the version the update points the alias to, so UpdateProgress can tell a read that shows another
// version from one that shows none.
func (h *TemplateAlias) UpdateState(ctx context.Context, region string, identifier string, desired map[string]any) (string, error) {
	version, err := templateVersion(desired)
	if err != nil {
		return "", nil
	}
	return strconv.FormatInt(version, 10), nil
}

// UpdateProgress reads the alias, as Progress does for an update. A read that shows another version than state, the
// version the update points to, fails the update with an unknown outcome, so the next deploy reads the alias and
// sends its version again. A read without a version, which Update already checked, finishes it.
func (h *TemplateAlias) UpdateProgress(ctx context.Context, region string, identifier string, state string) (native.Progress, error) {
	want, err := strconv.ParseInt(state, 10, 64)
	if err != nil {
		return h.Progress(ctx, region, identifier, native.OperationUpdate)
	}
	id, err := parseAliasID(identifier)
	if err != nil {
		return native.Progress{}, err
	}
	alias, err := h.describe(ctx, region, id)
	if err != nil {
		return native.Progress{}, err
	}
	if v := alias.TemplateVersionNumber; v != nil && *v != want {
		return native.Progress{Done: true, State: "found", Failure: &native.Failure{
			Message: fmt.Sprintf("%s: AWS shows the alias %q pointing to version %d, not %d, so UCP can't tell what AWS has. Deploy again.", templateAliasType, id, *v, want),
			Outcome: native.OutcomeUnknown,
		}}, nil
	}
	return native.Progress{Done: true, State: "found"}, nil
}

// Progress reads the alias. A create is done once AWS returns it (see createProgress). An update already waited until
// a read showed the new version, so it is done once the alias reads. It returns ErrNotFound when AWS has no such alias.
func (h *TemplateAlias) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	id, err := parseAliasID(identifier)
	if err != nil {
		return native.Progress{}, err
	}
	if op == native.OperationCreate {
		return createProgress(ctx, h.wait, func(ctx context.Context) error {
			_, err := h.describe(ctx, region, id)
			return err
		})
	}
	if _, err := h.describe(ctx, region, id); err != nil {
		return native.Progress{}, err
	}
	return native.Progress{Done: true, State: "found"}, nil
}
