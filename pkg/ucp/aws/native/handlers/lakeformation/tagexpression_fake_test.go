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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lakeformation"
	"github.com/aws/aws-sdk-go-v2/service/lakeformation/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativefake"
)

const (
	// lfTagType keeps the fake's LF-tags in the store, by key, with their values in "TagValues".
	lfTagType = "AWS::LakeFormation::Tag"

	// tagValidationCode is the error AWS answered a name or description longer than it takes with, in a run against
	// real AWS.
	tagValidationCode = "ValidationException"

	// accessDeniedCode is the error AWS answers a call on another account's catalog with.
	accessDeniedCode = "AccessDeniedException"

	// The fake's LF-tags.
	testTagKey   = "team"
	testTagKey2  = "tier"
	testTagOther = "region"
)

var (
	// lfNamePattern and lfDescriptionPattern are the documented patterns of a name and a description.
	lfNamePattern        = regexp.MustCompile(`^[\t\x{20}-\x{D7FF}\x{E000}-\x{FFFD}\x{10000}-\x{10FFFF}]*$`)
	lfDescriptionPattern = regexp.MustCompile(`^[\t\n\r\x{20}-\x{D7FF}\x{E000}-\x{FFFD}\x{10000}-\x{10FFFF}]*$`)
)

// addLFTags adds the fake's LF-tags to store.
func addLFTags(store *awsfake.CloudControl) {
	store.Put(lfTagType, testTagKey, map[string]any{"TagValues": list("analytics", "sales", "ops")})
	store.Put(lfTagType, testTagKey2, map[string]any{"TagValues": list("gold", "silver")})
	store.Put(lfTagType, testTagOther, map[string]any{"TagValues": list("east", "west")})
}

// tagExpressionFake is an in-memory Lake Formation API for LF-tag expressions, and STS for the current account. It
// keeps expressions in an awsfake store, in the type's property format, by the handler's identifier, so the suite's Cloud Control sees the same
// resources, and LF-tags under lfTagType. It follows the rules in tagExpressionAPI, and where AWS's docs are silent it
// does what AWS did in a run against real AWS, or what is harder for the handler: it stores names, keys, and values
// in lowercase, sorts values, returns keys in reverse order of their names, and lists one expression per page.
type tagExpressionFake struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	errs  map[string]error
	calls map[string]int
}

var (
	_ TagExpressionAPI = (*tagExpressionFake)(nil)
	_ AccountAPI       = (*tagExpressionFake)(nil)
)

func newTagExpressionFake(store *awsfake.CloudControl) *tagExpressionFake {
	return &tagExpressionFake{store: store, errs: map[string]error{}, calls: map[string]int{}}
}

func (f *tagExpressionFake) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

// GetCallerIdentity returns the fake's account, as STS does.
func (f *tagExpressionFake) GetCallerIdentity(ctx context.Context, in *sts.GetCallerIdentityInput, _ ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetCallerIdentity"); err != nil {
		return nil, err
	}
	return &sts.GetCallerIdentityOutput{Account: aws.String(account)}, nil
}

// catalog checks a call's CatalogId. AWS takes only an account ID, and the caller can reach only its own catalog.
func (f *tagExpressionFake) catalog(id *string) error {
	switch {
	case id == nil:
		return nil
	case !tagCatalogID.MatchString(*id):
		return clientError(invalidInputCode)
	case *id != account:
		return clientError(accessDeniedCode)
	}
	return nil
}

// name checks a call's Name, and returns it as AWS stores it: in lowercase, without spaces or tabs at either end.
func (f *tagExpressionFake) name(name *string) (string, error) {
	if name == nil {
		return "", clientError(invalidInputCode)
	}
	if n := utf8.RuneCountInString(*name); n < 1 || n > tagExpressionMaxName || !lfNamePattern.MatchString(*name) {
		return "", clientError(tagValidationCode)
	}
	return strings.ToLower(strings.Trim(*name, " \t")), nil
}

// expression checks the description and expression of a create or an update, and returns the expression as AWS
// stores it.
func (f *tagExpressionFake) expression(description *string, expression []types.LFTag) ([]any, error) {
	if description != nil && (utf8.RuneCountInString(*description) > tagExpressionMaxDescription || !lfDescriptionPattern.MatchString(*description)) {
		return nil, clientError(tagValidationCode)
	}
	if len(expression) == 0 {
		return nil, clientError(invalidInputCode)
	}
	keys := []string{}
	values := map[string][]string{}
	for _, tag := range expression {
		if tag.TagKey == nil || len(tag.TagValues) == 0 || len(tag.TagValues) > tagMaxValues {
			return nil, clientError(tagValidationCode)
		}
		key := strings.ToLower(*tag.TagKey)
		stored := f.store.Resource(lfTagType, key)
		if stored == nil {
			return nil, clientError(notFoundCode)
		}
		have := awsapi.Strings(stored, "TagValues")
		vs := []string{}
		for _, v := range tag.TagValues {
			v = strings.ToLower(v)
			if v != "*" && !slices.Contains(have, v) {
				return nil, clientError(notFoundCode)
			}
			if !slices.Contains(vs, v) {
				vs = append(vs, v)
			}
		}
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
		// AWS keeps only the last entry of a key it is given twice.
		values[key] = vs
	}
	out := []any{}
	for _, key := range keys {
		out = append(out, map[string]any{"TagKey": key, "TagValues": anyList(values[key])})
	}
	return out, nil
}

func (f *tagExpressionFake) CreateLFTagExpression(ctx context.Context, in *lakeformation.CreateLFTagExpressionInput, _ ...func(*lakeformation.Options)) (*lakeformation.CreateLFTagExpressionOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateLFTagExpression"); err != nil {
		return nil, err
	}
	if err := f.catalog(in.CatalogId); err != nil {
		return nil, err
	}
	name, err := f.name(in.Name)
	if err != nil {
		return nil, err
	}
	expression, err := f.expression(in.Description, in.Expression)
	if err != nil {
		return nil, err
	}
	if f.store.Resource(tagExpressionType, nameEscaper.Replace(name)) != nil {
		return nil, nativefake.ClientError(invalidInputCode, "Tag expression name already exists.")
	}
	stored := map[string]any{"Name": name, "CatalogId": account, "Expression": expression}
	if aws.ToString(in.Description) != "" {
		stored["Description"] = *in.Description
	}
	f.store.Put(tagExpressionType, nameEscaper.Replace(name), stored)
	return &lakeformation.CreateLFTagExpressionOutput{}, nil
}

// stored returns the expression a call names, or EntityNotFoundException.
func (f *tagExpressionFake) stored(catalog *string, name *string) (string, map[string]any, error) {
	if err := f.catalog(catalog); err != nil {
		return "", nil, err
	}
	n, err := f.name(name)
	if err != nil {
		return "", nil, err
	}
	// AWS trims a name only when it creates the expression.
	stored := f.store.Resource(tagExpressionType, nameEscaper.Replace(n))
	if stored == nil || strings.ToLower(*name) != n {
		return "", nil, nativefake.ClientError(notFoundCode, "Tag expression not found.")
	}
	return n, stored, nil
}

// sdkExpression returns a stored expression as the API returns it: keys in reverse order of their names, and each
// key's values sorted, as AWS returned them in a run against real AWS. The store keeps them as they were sent, as the
// type's properties, whose lists AWS orders itself.
func sdkExpression(stored map[string]any) types.LFTagExpression {
	var out types.LFTagExpression
	_ = awsapi.DecodeUnchecked(stored, &out)
	if out.Description == nil {
		out.Description = aws.String("")
	}
	for _, tag := range out.Expression {
		slices.Sort(tag.TagValues)
	}
	slices.SortFunc(out.Expression, func(a, b types.LFTag) int { return strings.Compare(aws.ToString(b.TagKey), aws.ToString(a.TagKey)) })
	return out
}

func (f *tagExpressionFake) GetLFTagExpression(ctx context.Context, in *lakeformation.GetLFTagExpressionInput, _ ...func(*lakeformation.Options)) (*lakeformation.GetLFTagExpressionOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetLFTagExpression"); err != nil {
		return nil, err
	}
	_, stored, err := f.stored(in.CatalogId, in.Name)
	if err != nil {
		return nil, err
	}
	e := sdkExpression(stored)
	return &lakeformation.GetLFTagExpressionOutput{CatalogId: e.CatalogId, Name: e.Name, Description: e.Description, Expression: e.Expression}, nil
}

func (f *tagExpressionFake) UpdateLFTagExpression(ctx context.Context, in *lakeformation.UpdateLFTagExpressionInput, _ ...func(*lakeformation.Options)) (*lakeformation.UpdateLFTagExpressionOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("UpdateLFTagExpression"); err != nil {
		return nil, err
	}
	name, stored, err := f.stored(in.CatalogId, in.Name)
	if err != nil {
		return nil, err
	}
	if len(in.Expression) == 0 {
		// AWS answered an update with an empty expression with an internal error in a run against real AWS.
		return nil, nativefake.ServerError("InternalServiceException", "Unknown exception occurred.")
	}
	expression, err := f.expression(in.Description, in.Expression)
	if err != nil {
		return nil, err
	}
	stored["Expression"] = expression
	// AWS keeps the description an update leaves out, and an empty one is none.
	switch {
	case aws.ToString(in.Description) != "":
		stored["Description"] = *in.Description
	case in.Description != nil:
		delete(stored, "Description")
	}
	f.store.Put(tagExpressionType, nameEscaper.Replace(name), stored)
	return &lakeformation.UpdateLFTagExpressionOutput{}, nil
}

func (f *tagExpressionFake) DeleteLFTagExpression(ctx context.Context, in *lakeformation.DeleteLFTagExpressionInput, _ ...func(*lakeformation.Options)) (*lakeformation.DeleteLFTagExpressionOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteLFTagExpression"); err != nil {
		return nil, err
	}
	name, _, err := f.stored(in.CatalogId, in.Name)
	if err != nil {
		return nil, err
	}
	f.store.Remove(tagExpressionType, nameEscaper.Replace(name))
	return &lakeformation.DeleteLFTagExpressionOutput{}, nil
}

func (f *tagExpressionFake) ListLFTagExpressions(ctx context.Context, in *lakeformation.ListLFTagExpressionsInput, _ ...func(*lakeformation.Options)) (*lakeformation.ListLFTagExpressionsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ListLFTagExpressions"); err != nil {
		return nil, err
	}
	if err := f.catalog(in.CatalogId); err != nil {
		return nil, err
	}
	if in.MaxResults != nil && (*in.MaxResults < 1 || *in.MaxResults > 1000) {
		return nil, clientError(tagValidationCode)
	}
	names := f.store.List(tagExpressionType)
	slices.Sort(names)
	out := &lakeformation.ListLFTagExpressionsOutput{}
	if len(names) == 0 {
		return out, nil
	}
	if in.NextToken != nil {
		if i, err := strconv.Atoi(*in.NextToken); err != nil || i < 0 || i >= len(names) {
			return nil, clientError(invalidInputCode)
		}
	}
	i, next := page(in.NextToken, len(names))
	out.LFTagExpressions = []types.LFTagExpression{sdkExpression(f.store.Resource(tagExpressionType, names[i]))}
	out.NextToken = next
	return out, nil
}
