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

package lakeformation

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lakeformation"
	"github.com/aws/aws-sdk-go-v2/service/lakeformation/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const tagExpressionType = "AWS::LakeFormation::TagExpression"

// TagExpressionAPI is the part of the Lake Formation client TagExpression uses.
type TagExpressionAPI interface {
	CreateLFTagExpression(ctx context.Context, params *lakeformation.CreateLFTagExpressionInput, optFns ...func(*lakeformation.Options)) (*lakeformation.CreateLFTagExpressionOutput, error)
	GetLFTagExpression(ctx context.Context, params *lakeformation.GetLFTagExpressionInput, optFns ...func(*lakeformation.Options)) (*lakeformation.GetLFTagExpressionOutput, error)
	UpdateLFTagExpression(ctx context.Context, params *lakeformation.UpdateLFTagExpressionInput, optFns ...func(*lakeformation.Options)) (*lakeformation.UpdateLFTagExpressionOutput, error)
	DeleteLFTagExpression(ctx context.Context, params *lakeformation.DeleteLFTagExpressionInput, optFns ...func(*lakeformation.Options)) (*lakeformation.DeleteLFTagExpressionOutput, error)
	ListLFTagExpressions(ctx context.Context, params *lakeformation.ListLFTagExpressionsInput, optFns ...func(*lakeformation.Options)) (*lakeformation.ListLFTagExpressionsOutput, error)
}

var (
	_ native.Handler            = (*TagExpression)(nil)
	_ native.IdentifierEncoder  = (*TagExpression)(nil)
	_ native.IdentifierResolver = (*TagExpression)(nil)
	_ native.Validator          = (*TagExpression)(nil)
	_ native.CreateChecker      = (*TagExpression)(nil)
)

const (
	// tagExpressionMaxName is the longest Name AWS takes, tagExpressionMaxDescription the longest Description,
	// tagMaxKey the longest TagKey, tagMaxValue the longest tag value, and tagMaxValues the most values of one key.
	tagExpressionMaxName        = 255
	tagExpressionMaxDescription = 2048
	tagMaxKey                   = 128
	tagMaxValue                 = 256
	tagMaxValues                = 50
)

var (
	// tagExpressionName is the form of a Name the handler takes: the characters AWS takes, without capital letters,
	// because AWS stores a name in lowercase (see lowercase). AWS also drops spaces and tabs at either end of a name it
	// creates, so a name can't start or end with one.
	tagExpressionName = regexp.MustCompile(`^[^\x00-\x20\p{Lu}\p{Lt}\x{FFFE}\x{FFFF}]([^\x00-\x08\x0A-\x1F\p{Lu}\p{Lt}\x{FFFE}\x{FFFF}]*[^\x00-\x20\p{Lu}\p{Lt}\x{FFFE}\x{FFFF}])?$`)

	// nameEscaper escapes the characters of a Name that mean something in the identifier: "|", which joins CatalogId
	// and Name, and "%", which starts an escape. unescapeName reverses it.
	nameEscaper = strings.NewReplacer("%", "%25", "|", "%7C")

	// tagExpressionDescription is the form of a Description AWS takes.
	tagExpressionDescription = regexp.MustCompile(`^[\t\n\r\x{20}-\x{D7FF}\x{E000}-\x{FFFD}\x{10000}-\x{10FFFF}]*$`)

	// tagCatalogID is the form of a CatalogId AWS takes for an LF-tag expression: an AWS account ID. AWS answers any
	// other catalog with "Catalog id must be a valid AWS account id".
	tagCatalogID = regexp.MustCompile(`^[0-9]{12}$`)

	// tagKey and tagValue are the forms of an LF-tag's key and value AWS takes, in lowercase, because AWS stores LF-tags
	// in lowercase. A value can also be "*", which matches every value of the key.
	tagKey   = regexp.MustCompile(`^[\p{Ll}\p{Lm}\p{Lo}\p{Z}\p{N}_.:/=+\-@%]+$`)
	tagValue = regexp.MustCompile(`^[\p{Ll}\p{Lm}\p{Lo}\p{Z}\p{N}_.:*/=+\-@%]+$`)
)

// TagExpression serves AWS::LakeFormation::TagExpression: a named LF-tag expression, a list of LF-tag keys, each with
// the values that match it, which Lake Formation permissions can name instead of listing the LF-tags. Its identifier
// is Name, which the template gives, or CatalogId|Name for a catalog other than the current account's, with "%" and
// "|" in Name escaped as "%25" and "%7C", so every identifier names one expression. AWS stores the name, keys, and
// values in lowercase, so the handler takes them only in lowercase, and a template always reads back as it is.
//
// Every Lake Formation call takes effect at once. UpdateLFTagExpression replaces the expression, and keeps the
// description when the call leaves it out, so an update sends the description only when the template changes it.
type TagExpression struct {
	api      TagExpressionAPI
	accounts AccountAPI
}

// NewTagExpression returns the handler for LF-tag expressions. It learns the current account with accounts.
func NewTagExpression(api TagExpressionAPI, accounts AccountAPI) *TagExpression {
	return &TagExpression{api: api, accounts: accounts}
}

// TypeName returns AWS::LakeFormation::TagExpression.
func (h *TagExpression) TypeName() string {
	return tagExpressionType
}

// Options returns how UCP uses the handler.
func (h *TagExpression) Options() native.Options {
	return native.Options{
		List:     native.ListRegion,
		Recovery: native.RecoverByIdentifier,
	}
}

// checkString checks the string property name of properties, when it is set: "" gets awsapi.Empty, and a value valid
// doesn't take gets awsapi.Invalid.
func checkString(properties map[string]any, path string, name string, want string, valid func(string) bool) error {
	value, ok := properties[name]
	if !ok || value == nil {
		return nil
	}
	s, ok := value.(string)
	switch {
	case ok && s == "" && !valid(s):
		return awsapi.Empty(path, want)
	case !ok || !valid(s):
		return awsapi.Invalid(tagExpressionType, path, want)
	}
	return nil
}

const (
	nameWant        = "1 to 255 characters, in lowercase, without control characters or spaces at either end"
	catalogWant     = "an AWS account ID of 12 digits"
	descriptionWant = "at most 2048 characters, without control characters other than tabs and line breaks"
	tagKeyWant      = "1 to 128 lowercase letters, digits, spaces, or _.:/=+-@%"
	tagValueWant    = "1 to 256 lowercase letters, digits, spaces, or _.:*/=+-@%"
)

func validTagExpressionName(s string) bool {
	return utf8.RuneCountInString(s) <= tagExpressionMaxName && tagExpressionName.MatchString(s) && lowercase(s)
}

// lowercase reports whether s is already in lowercase. A character the patterns take, such as the Roman numeral Ⅳ,
// can still have a lowercase form that AWS stores instead, so the template wouldn't read back as it is, and two
// values could be one in AWS.
func lowercase(s string) bool {
	return strings.ToLower(s) == s
}

// checkIdentity checks Name and CatalogId of properties, when they are set.
func checkIdentity(properties map[string]any) error {
	if err := checkString(properties, "Name", "Name", nameWant, validTagExpressionName); err != nil {
		return err
	}
	return checkString(properties, "CatalogId", "CatalogId", catalogWant, tagCatalogID.MatchString)
}

// Validate checks a template before UCP saves anything for it: every value must be one AWS takes and reads back as
// it is.
func (h *TagExpression) Validate(properties map[string]any) error {
	if err := checkIdentity(properties); err != nil {
		return err
	}
	if awsapi.String(properties, "Name") == "" {
		return awsapi.Invalid(tagExpressionType, "Name", "set")
	}
	if err := checkString(properties, "Description", "Description", descriptionWant, func(s string) bool {
		return utf8.RuneCountInString(s) <= tagExpressionMaxDescription && tagExpressionDescription.MatchString(s)
	}); err != nil {
		return err
	}
	return checkExpression(properties["Expression"])
}

// checkExpression checks the Expression of a template. AWS answers an empty expression on update with an internal
// error, keeps only the last entry of a key it is given twice, and keeps a value once however often it is given, so
// the handler takes none of them.
func checkExpression(value any) error {
	const want = "a list of 1 or more LF-tags, each with a TagKey and 1 to 50 TagValues"
	list, ok := value.([]any)
	if !ok || len(list) == 0 {
		return awsapi.Invalid(tagExpressionType, "Expression", want)
	}
	keys := []string{}
	for _, item := range list {
		tag, ok := item.(map[string]any)
		if !ok {
			return awsapi.Invalid(tagExpressionType, "Expression", want)
		}
		if err := checkString(tag, "Expression/*/TagKey", "TagKey", tagKeyWant, func(s string) bool {
			return utf8.RuneCountInString(s) <= tagMaxKey && tagKey.MatchString(s) && lowercase(s)
		}); err != nil {
			return err
		}
		key := awsapi.String(tag, "TagKey")
		if key == "" {
			return awsapi.Invalid(tagExpressionType, "Expression/*/TagKey", "set")
		}
		if slices.Contains(keys, key) {
			return awsapi.Invalid(tagExpressionType, "Expression", "a list where each TagKey appears once")
		}
		keys = append(keys, key)
		values, ok := tag["TagValues"].([]any)
		if !ok || len(values) == 0 || len(values) > tagMaxValues {
			return awsapi.Invalid(tagExpressionType, "Expression/*/TagValues", "a list of 1 to 50 values")
		}
		seen := []string{}
		for _, v := range values {
			if v == nil {
				return awsapi.Invalid(tagExpressionType, "Expression/*/TagValues/*", tagValueWant)
			}
			if err := checkString(map[string]any{"TagValues": v}, "Expression/*/TagValues/*", "TagValues", tagValueWant, func(s string) bool {
				return utf8.RuneCountInString(s) <= tagMaxValue && tagValue.MatchString(s) && lowercase(s)
			}); err != nil {
				return err
			}
			s := v.(string)
			if slices.Contains(seen, s) {
				return awsapi.Invalid(tagExpressionType, "Expression/*/TagValues", "a list where each value appears once")
			}
			seen = append(seen, s)
		}
	}
	return nil
}

// Identifier returns Name, or CatalogId|Name when the template sets CatalogId, with Name escaped (see nameEscaper), or
// "" when the template leaves out Name. ResolveIdentifier drops a CatalogId that names the current account. An empty value reads as one left out, as for an
// `existing` lookup, and Validate rejects it in a template.
func (h *TagExpression) Identifier(properties map[string]any) (string, error) {
	present := maps.Clone(properties)
	for _, name := range []string{"Name", "CatalogId"} {
		if awsapi.SetsEmpty(present, name) {
			delete(present, name)
		}
	}
	if err := checkIdentity(present); err != nil {
		return "", err
	}
	name, catalog := awsapi.String(present, "Name"), awsapi.String(present, "CatalogId")
	switch {
	case name == "":
		return "", nil
	case catalog == "":
		return nameEscaper.Replace(name), nil
	}
	return catalog + "|" + nameEscaper.Replace(name), nil
}

// unescapeName returns the name an escaped name in an identifier gives, and false when it isn't one nameEscaper
// makes, such as one with a "|" or another escape.
func unescapeName(escaped string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(escaped); i++ {
		switch {
		case escaped[i] == '|':
			return "", false
		case strings.HasPrefix(escaped[i:], "%25"):
			b.WriteByte('%')
			i += 2
		case strings.HasPrefix(escaped[i:], "%7C"):
			b.WriteByte('|')
			i += 2
		case escaped[i] == '%':
			return "", false
		default:
			b.WriteByte(escaped[i])
		}
	}
	return b.String(), true
}

// split returns the catalog and the name of an identifier. The catalog is "" for the current account's.
func (h *TagExpression) split(identifier string) (string, string, error) {
	catalog, escaped, found := strings.Cut(identifier, "|")
	if !found {
		catalog, escaped = "", identifier
	}
	name, ok := unescapeName(escaped)
	properties := map[string]any{"Name": name}
	if found {
		properties["CatalogId"] = catalog
	}
	if checked, err := h.Identifier(properties); !ok || err != nil || checked != identifier || name == "" || found && catalog == "" {
		return "", "", &native.Failure{
			Message:     fmt.Sprintf("the identifier %q of an %s must be Name or CatalogId|Name", identifier, tagExpressionType),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	return catalog, name, nil
}

// ResolveIdentifier returns identifier without a CatalogId that names the current account, the account AWS uses when
// a call leaves CatalogId out. It asks STS for the current account only when the identifier has a CatalogId.
func (h *TagExpression) ResolveIdentifier(ctx context.Context, region string, identifier string) (string, error) {
	catalog, name, err := h.split(identifier)
	if err != nil || catalog == "" {
		return identifier, err
	}
	out, err := h.accounts.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{}, func(o *sts.Options) { o.Region = region })
	if err != nil {
		return "", err
	}
	account := aws.ToString(out.Account)
	if account == "" {
		return "", errors.New("STS returned no account ID for the AWS credentials")
	}
	if catalog == account {
		return nameEscaper.Replace(name), nil
	}
	return identifier, nil
}

// tagCatalog returns the CatalogId to send for a catalog of an identifier: nil for the current account's.
func tagCatalog(catalog string) *string {
	if catalog == "" {
		return nil
	}
	return aws.String(catalog)
}

// Read returns the expression's properties, with the catalog AWS reports.
func (h *TagExpression) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	catalog, name, err := h.split(identifier)
	if err != nil {
		return nil, err
	}
	out, err := h.api.GetLFTagExpression(ctx, &lakeformation.GetLFTagExpressionInput{CatalogId: tagCatalog(catalog), Name: aws.String(name)}, inRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, notFoundCode)
	}
	return tagExpressionProperties(types.LFTagExpression{
		CatalogId:   out.CatalogId,
		Name:        out.Name,
		Description: out.Description,
		Expression:  out.Expression,
	})
}

// tagExpressionProperties returns the properties of an expression AWS returned. An empty description is no
// description.
func tagExpressionProperties(e types.LFTagExpression) (map[string]any, error) {
	return awsapi.EncodeObject(e)
}

// expressionOf returns the template's Expression as the API takes it.
func expressionOf(properties map[string]any) ([]types.LFTag, error) {
	var out struct{ Expression []types.LFTag }
	err := awsapi.DecodeUnchecked(map[string]any{"Expression": properties["Expression"]}, &out)
	return out.Expression, err
}

// Create creates the expression. UCP reads AWS by the identifier before it creates, so AWS answering that the name
// already exists means another deploy, or someone outside Radius, made it in the meantime, unless the SDK retried a
// create whose first response was lost (see awsapi.Rejected).
func (h *TagExpression) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	if !request.FromRecord {
		if err := h.Validate(request.Properties); err != nil {
			return "", err
		}
	}
	identifier, err := h.Identifier(request.Properties)
	if err != nil {
		return "", err
	}
	if identifier == "" {
		return "", awsapi.Invalid(tagExpressionType, "Name", "set")
	}
	identifier, err = h.ResolveIdentifier(ctx, request.Region, identifier)
	if err != nil {
		return "", awsapi.Unapplied("UCP couldn't learn the current AWS account, so it created nothing: "+err.Error(), err)
	}
	catalog, name, _ := h.split(identifier)
	expression, err := expressionOf(request.Properties)
	if err != nil {
		return "", err
	}
	_, err = h.api.CreateLFTagExpression(ctx, &lakeformation.CreateLFTagExpressionInput{
		CatalogId:   tagCatalog(catalog),
		Name:        aws.String(name),
		Description: optionalString(request.Properties, "Description"),
		Expression:  expression,
	}, inRegion(request.Region))
	if err != nil {
		err = awsapi.Rejected(err)
		var failure *native.Failure
		if errors.As(err, &failure) && failure.Outcome == native.OutcomeRejected {
			return "", err
		}
		// AWS may have created the expression, such as when the response was lost.
		return identifier, err
	}
	return identifier, nil
}

// MadeByCreate reports whether the expression AWS has is what a create of properties made: one with the create's
// Expression, each key with the same values in any order, and Description (native.CreateChecker). Another writer can
// make an expression with the name, or replace its expression or description, before or after a create whose answer
// UCP lost.
func (h *TagExpression) MadeByCreate(ctx context.Context, region string, identifier string, properties map[string]any) (bool, error) {
	got, err := h.Read(ctx, region, identifier)
	if err != nil {
		return false, err
	}
	want, err := expressionOf(properties)
	if err != nil {
		return false, err
	}
	// Read encoded AWS's expression, so it always decodes.
	have, _ := expressionOf(got)
	return sameExpression(want, have) && awsapi.String(properties, "Description") == awsapi.String(got, "Description"), nil
}

// sameExpression reports whether a and b have the same keys, each with the same values, in any order.
func sameExpression(a []types.LFTag, b []types.LFTag) bool {
	values := func(tags []types.LFTag) map[string][]string {
		out := map[string][]string{}
		for _, tag := range tags {
			out[aws.ToString(tag.TagKey)] = slices.Sorted(slices.Values(tag.TagValues))
		}
		return out
	}
	return len(a) == len(b) && maps.EqualFunc(values(a), values(b), slices.Equal)
}

// optionalString returns the string property name of properties, or nil when the template leaves it out.
func optionalString(properties map[string]any, name string) *string {
	if s, ok := properties[name].(string); ok {
		return aws.String(s)
	}
	return nil
}

// Update replaces the expression, and the description when the patch changes or removes it. AWS keeps the description
// an update leaves out, so a removal sends "", and a template that leaves out a description Radius never set, such as
// on a take-over, keeps AWS's.
func (h *TagExpression) Update(ctx context.Context, request native.UpdateRequest) error {
	if err := h.Validate(request.Desired); err != nil {
		return err
	}
	catalog, name, err := h.split(request.Identifier)
	if err != nil {
		return err
	}
	expression, err := expressionOf(request.Desired)
	if err != nil {
		return err
	}
	_, err = h.api.UpdateLFTagExpression(ctx, &lakeformation.UpdateLFTagExpressionInput{
		CatalogId:   tagCatalog(catalog),
		Name:        aws.String(name),
		Description: patchedDescription(request),
		Expression:  expression,
	}, inRegion(request.Region))
	return awsapi.Rejected(awsapi.NotFound(err, notFoundCode))
}

// patchedDescription returns the Description an update sends: the template's when the patch sets it, "" when the patch
// removes it, and nil when the patch leaves it as it is.
func patchedDescription(request native.UpdateRequest) *string {
	for _, op := range request.Patch {
		if op.Path != "/Description" {
			continue
		}
		if op.Type == jsondiff.OperationRemove {
			return aws.String("")
		}
		return aws.String(awsapi.String(request.Desired, "Description"))
	}
	return nil
}

// Delete deletes the expression. AWS also deletes the Lake Formation permissions granted on it.
func (h *TagExpression) Delete(ctx context.Context, region string, identifier string) error {
	catalog, name, err := h.split(identifier)
	if err != nil {
		return err
	}
	_, err = h.api.DeleteLFTagExpression(ctx, &lakeformation.DeleteLFTagExpressionInput{CatalogId: tagCatalog(catalog), Name: aws.String(name)}, inRegion(region))
	return awsapi.Rejected(awsapi.NotFound(err, notFoundCode))
}

// List returns the expressions of the current account's catalog in the region.
func (h *TagExpression) List(ctx context.Context, region string) ([]native.Resource, error) {
	out := []native.Resource{}
	pages := lakeformation.NewListLFTagExpressionsPaginator(h.api, &lakeformation.ListLFTagExpressionsInput{})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, err
		}
		for _, e := range page.LFTagExpressions {
			properties, err := tagExpressionProperties(e)
			if err != nil {
				return nil, err
			}
			out = append(out, native.Resource{Identifier: nameEscaper.Replace(aws.ToString(e.Name)), Properties: properties})
		}
	}
	return out, nil
}

// Progress reads the expression. Every call takes effect at once, so a create or update is done once AWS has the
// expression, and a delete once it no longer does.
func (h *TagExpression) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	if _, err := h.Read(ctx, region, identifier); err != nil {
		return native.Progress{}, err
	}
	if op == native.OperationDelete {
		return native.Progress{State: "exists", Waiting: "deleted"}, nil
	}
	return native.Progress{Done: true, State: "exists"}, nil
}
