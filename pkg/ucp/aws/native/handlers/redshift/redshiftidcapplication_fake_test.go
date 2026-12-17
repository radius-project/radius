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

package redshift

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/redshift"
	"github.com/aws/aws-sdk-go-v2/service/redshift/types"
	"github.com/aws/smithy-go"
	"github.com/google/uuid"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	// idcTestInstance is the fake's IAM Identity Center instance, idcTestRole a role Redshift can assume, and
	// idcTestIssuer a trusted token issuer.
	idcTestInstance = "arn:aws:sso:::instance/ssoins-1111111111111111"
	idcTestRole     = "arn:aws:iam::123456789012:role/redshift-idc"
	idcTestIssuer   = "arn:aws:sso::123456789012:trustedTokenIssuer/ssoins-1111111111111111/tti-2222"

	// idcArnPrefix starts the ARN of each application the fake makes.
	idcArnPrefix = "arn:aws:redshift:us-west-2:123456789012:redshiftidcapplication:"

	// idcValidation is the code of a value AWS doesn't take.
	idcValidation = "InvalidParameterValue"
)

// idcAPIFault returns the client fault AWS returns with the code.
func idcAPIFault(code string, message string) error {
	return &smithy.GenericAPIError{Code: code, Message: message, Fault: smithy.FaultClient}
}

// idcNewArn returns the ARN AWS gives a new application.
func idcNewArn() string {
	return idcArnPrefix + uuid.NewString()
}

// idcFake is an in-memory Redshift API for IAM Identity Center applications. It keeps them in an awsfake store, by
// ARN, in the type's property format, so the suite's Cloud Control sees the same resources. It follows the rules in
// idcAPI, and where AWS's docs are silent it takes the side that is harder for the handler: it returns None for an
// ApplicationType the create leaves out, never returns SsoTagKeys, and still lists a deleted application for one read.
type idcFake struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// deleted holds deleted applications still listed for one read, by ARN.
	deleted map[string]map[string]any

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	// modified is the input of the last Modify.
	errs     map[string]error
	calls    map[string]int
	modified *redshift.ModifyRedshiftIdcApplicationInput
}

var _ IdcAPI = (*idcFake)(nil)

func newIdcFake(store *awsfake.CloudControl) *idcFake {
	return &idcFake{store: store, deleted: map[string]map[string]any{}, errs: map[string]error{}, calls: map[string]int{}}
}

func (f *idcFake) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

// checkIdcValues checks the values a create or a modify sets against the API reference's limits.
func checkIdcValues(name *string, display *string, namespace *string, role *string, issuers []types.AuthorizedTokenIssuer) error {
	for _, check := range idcStringChecks {
		value := map[string]*string{"RedshiftIdcApplicationName": name, "IdcDisplayName": display, "IdentityNamespace": namespace, "IamRoleArn": role}[check.name]
		if value != nil && !check.valid(*value) {
			return idcAPIFault(idcValidation, "Invalid "+check.name)
		}
	}
	for _, issuer := range issuers {
		if !idcArn.MatchString(aws.ToString(issuer.TrustedTokenIssuerArn)) {
			return idcAPIFault(idcValidation, "Invalid TrustedTokenIssuerArn")
		}
	}
	return nil
}

// checkIdcTags checks tags against Redshift's tagging limits: at most 50 on a resource, and no empty key.
func checkIdcTags(count int, tags []types.Tag) error {
	if count > idcMaxTags {
		return idcAPIFault("TagLimitExceededFault", "You have exceeded the number of tags allowed.")
	}
	for _, tag := range tags {
		if aws.ToString(tag.Key) == "" {
			return idcAPIFault("InvalidTagFault", "The tag is invalid.")
		}
	}
	return nil
}

// idcIntegrations returns service integrations as the type's property.
func idcIntegrations(integrations []types.ServiceIntegrationsUnion) []any {
	out := []any{}
	scope := func(name string, authorization types.ServiceAuthorization) any {
		return map[string]any{name: map[string]any{"Authorization": string(authorization)}}
	}
	for _, integration := range integrations {
		scopes := []any{}
		var service string
		switch v := integration.(type) {
		case *types.ServiceIntegrationsUnionMemberLakeFormation:
			service = "LakeFormation"
			for _, s := range v.Value {
				scopes = append(scopes, scope("LakeFormationQuery", s.(*types.LakeFormationScopeUnionMemberLakeFormationQuery).Value.Authorization))
			}
		case *types.ServiceIntegrationsUnionMemberS3AccessGrants:
			service = "S3AccessGrants"
			for _, s := range v.Value {
				scopes = append(scopes, scope("ReadWriteAccess", s.(*types.S3AccessGrantsScopeUnionMemberReadWriteAccess).Value.Authorization))
			}
		case *types.ServiceIntegrationsUnionMemberRedshift:
			service = "Redshift"
			for _, s := range v.Value {
				scopes = append(scopes, scope("Connect", s.(*types.RedshiftScopeUnionMemberConnect).Value.Authorization))
			}
		}
		out = append(out, map[string]any{service: scopes})
	}
	return out
}

// idcIssuers returns token issuers as the type's property.
func idcIssuers(issuers []types.AuthorizedTokenIssuer) []any {
	out := []any{}
	for _, issuer := range issuers {
		item := map[string]any{"TrustedTokenIssuerArn": aws.ToString(issuer.TrustedTokenIssuerArn)}
		if issuer.AuthorizedAudiencesList != nil {
			item["AuthorizedAudiencesList"] = anyStrings(issuer.AuthorizedAudiencesList)
		}
		out = append(out, item)
	}
	return out
}

func (f *idcFake) CreateRedshiftIdcApplication(ctx context.Context, in *redshift.CreateRedshiftIdcApplicationInput, _ ...func(*redshift.Options)) (*redshift.CreateRedshiftIdcApplicationOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateRedshiftIdcApplication"); err != nil {
		return nil, err
	}
	if in.IdcInstanceArn == nil || in.RedshiftIdcApplicationName == nil || in.IdcDisplayName == nil || in.IamRoleArn == nil {
		return nil, idcAPIFault(idcValidation, "IdcInstanceArn, RedshiftIdcApplicationName, IdcDisplayName, and IamRoleArn are required")
	}
	if err := checkIdcValues(in.RedshiftIdcApplicationName, in.IdcDisplayName, in.IdentityNamespace, in.IamRoleArn, in.AuthorizedTokenIssuerList); err != nil {
		return nil, err
	}
	if in.ApplicationType != "" && !slices.Contains(in.ApplicationType.Values(), in.ApplicationType) {
		return nil, idcAPIFault(idcValidation, "Invalid ApplicationType")
	}
	if err := checkIdcTags(len(in.Tags), in.Tags); err != nil {
		return nil, err
	}
	for _, arn := range f.store.List(idcType) {
		if awsapi.String(f.store.Resource(idcType, arn), "RedshiftIdcApplicationName") == *in.RedshiftIdcApplicationName {
			return nil, idcAPIFault("RedshiftIdcApplicationAlreadyExists", "The application you attempted to add already exists.")
		}
	}
	arn := idcNewArn()
	properties := map[string]any{
		"RedshiftIdcApplicationArn":  arn,
		"RedshiftIdcApplicationName": *in.RedshiftIdcApplicationName,
		"IdcInstanceArn":             *in.IdcInstanceArn,
		"IdcDisplayName":             *in.IdcDisplayName,
		"IamRoleArn":                 *in.IamRoleArn,
		"IdcManagedApplicationArn":   "arn:aws:sso::123456789012:application/ssoins-1111111111111111/apl-" + arn[len(arn)-12:],
		"ApplicationType":            string(types.ApplicationTypeNone),
	}
	if in.ApplicationType != "" {
		properties["ApplicationType"] = string(in.ApplicationType)
	}
	if in.IdentityNamespace != nil {
		properties["IdentityNamespace"] = *in.IdentityNamespace
	}
	if len(in.AuthorizedTokenIssuerList) > 0 {
		properties["AuthorizedTokenIssuerList"] = idcIssuers(in.AuthorizedTokenIssuerList)
	}
	if tags := awsapi.TagListOf(in.Tags); len(tags) > 0 {
		properties["Tags"] = tags
	}
	if in.SsoTagKeys != nil {
		properties["SsoTagKeys"] = anyStrings(in.SsoTagKeys)
	}
	if in.ServiceIntegrations != nil {
		properties["ServiceIntegrations"] = idcIntegrations(in.ServiceIntegrations)
	}
	f.store.Put(idcType, arn, properties)
	return &redshift.CreateRedshiftIdcApplicationOutput{RedshiftIdcApplication: f.application(properties)}, nil
}

// application returns the application with properties as AWS returns it, without SsoTagKeys.
func (f *idcFake) application(properties map[string]any) *types.RedshiftIdcApplication {
	app := &types.RedshiftIdcApplication{}
	// The fake's properties are always the SDK's form.
	_ = awsapi.DecodeUnchecked(awsapi.Without(properties, "SsoTagKeys", "ServiceIntegrations"), app)
	return app
}

func (f *idcFake) ModifyRedshiftIdcApplication(ctx context.Context, in *redshift.ModifyRedshiftIdcApplicationInput, _ ...func(*redshift.Options)) (*redshift.ModifyRedshiftIdcApplicationOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ModifyRedshiftIdcApplication"); err != nil {
		return nil, err
	}
	f.modified = in
	properties := f.store.Resource(idcType, aws.ToString(in.RedshiftIdcApplicationArn))
	if properties == nil {
		return nil, idcAPIFault(idcNotFound, "The application you attempted to find doesn't exist.")
	}
	if err := checkIdcValues(nil, in.IdcDisplayName, in.IdentityNamespace, in.IamRoleArn, in.AuthorizedTokenIssuerList); err != nil {
		return nil, err
	}
	properties = maps.Clone(properties)
	for name, value := range map[string]*string{"IdcDisplayName": in.IdcDisplayName, "IdentityNamespace": in.IdentityNamespace, "IamRoleArn": in.IamRoleArn} {
		if value != nil {
			properties[name] = *value
		}
	}
	if in.AuthorizedTokenIssuerList != nil {
		delete(properties, "AuthorizedTokenIssuerList")
		if len(in.AuthorizedTokenIssuerList) > 0 {
			properties["AuthorizedTokenIssuerList"] = idcIssuers(in.AuthorizedTokenIssuerList)
		}
	}
	if in.ServiceIntegrations != nil {
		properties["ServiceIntegrations"] = idcIntegrations(in.ServiceIntegrations)
	}
	f.store.Put(idcType, aws.ToString(in.RedshiftIdcApplicationArn), properties)
	return &redshift.ModifyRedshiftIdcApplicationOutput{RedshiftIdcApplication: f.application(properties)}, nil
}

func (f *idcFake) DeleteRedshiftIdcApplication(ctx context.Context, in *redshift.DeleteRedshiftIdcApplicationInput, _ ...func(*redshift.Options)) (*redshift.DeleteRedshiftIdcApplicationOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteRedshiftIdcApplication"); err != nil {
		return nil, err
	}
	arn := aws.ToString(in.RedshiftIdcApplicationArn)
	properties := f.store.Resource(idcType, arn)
	if properties == nil {
		return nil, idcAPIFault(idcNotFound, "The application you attempted to find doesn't exist.")
	}
	f.store.Remove(idcType, arn)
	f.deleted[arn] = properties
	return &redshift.DeleteRedshiftIdcApplicationOutput{}, nil
}

func (f *idcFake) DescribeRedshiftIdcApplications(ctx context.Context, in *redshift.DescribeRedshiftIdcApplicationsInput, _ ...func(*redshift.Options)) (*redshift.DescribeRedshiftIdcApplicationsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeRedshiftIdcApplications"); err != nil {
		return nil, err
	}
	listed := map[string]map[string]any{}
	for _, arn := range f.store.List(idcType) {
		listed[arn] = f.store.Resource(idcType, arn)
	}
	for arn, properties := range f.deleted {
		listed[arn] = properties
		delete(f.deleted, arn)
	}
	if in.RedshiftIdcApplicationArn != nil {
		properties, ok := listed[*in.RedshiftIdcApplicationArn]
		if !ok {
			return nil, idcAPIFault(idcNotFound, "The application you attempted to find doesn't exist.")
		}
		return &redshift.DescribeRedshiftIdcApplicationsOutput{RedshiftIdcApplications: []types.RedshiftIdcApplication{*f.application(properties)}}, nil
	}
	limit := 100
	if in.MaxRecords != nil {
		if *in.MaxRecords < 20 || *in.MaxRecords > 100 {
			return nil, idcAPIFault(idcValidation, "MaxRecords must be between 20 and 100")
		}
		limit = int(*in.MaxRecords)
	}
	start := 0
	if in.Marker != nil {
		var err error
		if start, err = strconv.Atoi(*in.Marker); err != nil {
			return nil, idcAPIFault(idcValidation, "invalid marker")
		}
	}
	arns := slices.Sorted(maps.Keys(listed))
	out := &redshift.DescribeRedshiftIdcApplicationsOutput{RedshiftIdcApplications: []types.RedshiftIdcApplication{}}
	for i := start; i < len(arns) && i < start+limit; i++ {
		out.RedshiftIdcApplications = append(out.RedshiftIdcApplications, *f.application(listed[arns[i]]))
	}
	if start+limit < len(arns) {
		out.Marker = aws.String(strconv.Itoa(start + limit))
	}
	return out, nil
}

// tagged returns the properties of the application a tag call names, or a ResourceNotFoundFault.
func (f *idcFake) tagged(name *string) (map[string]any, error) {
	properties := f.store.Resource(idcType, aws.ToString(name))
	if properties == nil {
		return nil, idcAPIFault("ResourceNotFoundFault", "The resource could not be found.")
	}
	return maps.Clone(properties), nil
}

func (f *idcFake) CreateTags(ctx context.Context, in *redshift.CreateTagsInput, _ ...func(*redshift.Options)) (*redshift.CreateTagsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateTags"); err != nil {
		return nil, err
	}
	properties, err := f.tagged(in.ResourceName)
	if err != nil {
		return nil, err
	}
	tags := map[string]string{}
	for _, tag := range awsapi.Tags(properties) {
		tags[tag.Key] = tag.Value
	}
	for _, tag := range in.Tags {
		tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
	}
	if err := checkIdcTags(len(tags), in.Tags); err != nil {
		return nil, err
	}
	properties["Tags"] = awsapi.TagList(tags)
	f.store.Put(idcType, aws.ToString(in.ResourceName), properties)
	return &redshift.CreateTagsOutput{}, nil
}

func (f *idcFake) DeleteTags(ctx context.Context, in *redshift.DeleteTagsInput, _ ...func(*redshift.Options)) (*redshift.DeleteTagsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteTags"); err != nil {
		return nil, err
	}
	properties, err := f.tagged(in.ResourceName)
	if err != nil {
		return nil, err
	}
	tags := map[string]string{}
	for _, tag := range awsapi.Tags(properties) {
		if !slices.Contains(in.TagKeys, tag.Key) {
			tags[tag.Key] = tag.Value
		}
	}
	delete(properties, "Tags")
	if list := awsapi.TagList(tags); list != nil {
		properties["Tags"] = list
	}
	f.store.Put(idcType, aws.ToString(in.ResourceName), properties)
	return &redshift.DeleteTagsOutput{}, nil
}
