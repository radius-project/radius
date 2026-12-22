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
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/redshift"
	"github.com/aws/aws-sdk-go-v2/service/redshift/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

const idcType = "AWS::Redshift::RedshiftIdcApplication"

// IdcAPI is the part of the Redshift client RedshiftIdcApplication uses.
type IdcAPI interface {
	CreateRedshiftIdcApplication(ctx context.Context, params *redshift.CreateRedshiftIdcApplicationInput, optFns ...func(*redshift.Options)) (*redshift.CreateRedshiftIdcApplicationOutput, error)
	ModifyRedshiftIdcApplication(ctx context.Context, params *redshift.ModifyRedshiftIdcApplicationInput, optFns ...func(*redshift.Options)) (*redshift.ModifyRedshiftIdcApplicationOutput, error)
	DeleteRedshiftIdcApplication(ctx context.Context, params *redshift.DeleteRedshiftIdcApplicationInput, optFns ...func(*redshift.Options)) (*redshift.DeleteRedshiftIdcApplicationOutput, error)
	DescribeRedshiftIdcApplications(ctx context.Context, params *redshift.DescribeRedshiftIdcApplicationsInput, optFns ...func(*redshift.Options)) (*redshift.DescribeRedshiftIdcApplicationsOutput, error)
	CreateTags(ctx context.Context, params *redshift.CreateTagsInput, optFns ...func(*redshift.Options)) (*redshift.CreateTagsOutput, error)
	DeleteTags(ctx context.Context, params *redshift.DeleteTagsInput, optFns ...func(*redshift.Options)) (*redshift.DeleteTagsOutput, error)
}

var (
	_ native.Handler   = (*RedshiftIdcApplication)(nil)
	_ native.Finder    = (*RedshiftIdcApplication)(nil)
	_ native.Validator = (*RedshiftIdcApplication)(nil)

	idcRegion = awsapi.InRegion[redshift.Options]

	// The forms of the template's values, from the API reference and CloudFormation's schema of the type.
	idcArn       = regexp.MustCompile(`^arn:aws[a-zA-Z-]*:[a-zA-Z0-9-]+:[a-z0-9-]*:[0-9]*:.+$`)
	idcName      = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)
	idcDisplay   = regexp.MustCompile(`^[\w+=,.@-]+$`)
	idcNamespace = regexp.MustCompile(`^[a-zA-Z0-9_+.#@$-]+$`)
)

const (
	// idcMaxName is the longest application name AWS takes, and idcMaxText the longest display name and identity
	// namespace.
	idcMaxName = 63
	idcMaxText = 127

	// idcMaxTags is how many tags a Redshift resource can have, from Redshift's tagging guide.
	idcMaxTags = 50

	// idcNotFound is the code of an application AWS doesn't have, and idcUnavailable the code of a call AWS couldn't
	// make because a service it depends on, IAM Identity Center, is unavailable for a while.
	idcNotFound    = "RedshiftIdcApplicationNotExists"
	idcUnavailable = "DependentServiceUnavailableFault"

	// idcCreateVisibility is how long after CreateRedshiftIdcApplication DescribeRedshiftIdcApplications may still not
	// show the new application (native.Options.CreateVisibility). AWS doesn't document how soon Redshift shows it, so
	// this is a margin, not a measurement.
	idcCreateVisibility = 30 * time.Second
)

// idcOnce makes the SDK send a call that changes AWS once. One whose response is lost may have taken effect, so a
// retry would get an answer such as RedshiftIdcApplicationAlreadyExists, which reads as AWS rejecting it. A delete
// keeps the SDK's retries: UCP keeps the record of a delete AWS rejected, and the next delete finds it gone.
func idcOnce(o *redshift.Options) {
	o.RetryMaxAttempts = 1
}

// RedshiftIdcApplication serves AWS::Redshift::RedshiftIdcApplication: a Redshift application for IAM Identity Center,
// made with CreateRedshiftIdcApplication. Its schema follows CloudFormation's, which exists only in us-east-1. Its
// identifier is RedshiftIdcApplicationArn, which AWS assigns. AWS keeps RedshiftIdcApplicationName unique and the
// create takes no token, so UCP finds a lost create by its name and IAM Identity Center instance. AWS doesn't return
// SsoTagKeys, and CloudFormation's schema marks it and ServiceIntegrations write-only.
type RedshiftIdcApplication struct {
	api IdcAPI
}

// NewRedshiftIdcApplication returns the handler for Redshift IAM Identity Center applications.
func NewRedshiftIdcApplication(api IdcAPI) *RedshiftIdcApplication {
	return &RedshiftIdcApplication{api: api}
}

// TypeName returns AWS::Redshift::RedshiftIdcApplication.
func (h *RedshiftIdcApplication) TypeName() string {
	return idcType
}

// Options returns how UCP uses the handler.
func (h *RedshiftIdcApplication) Options() native.Options {
	return native.Options{List: native.ListRegion, Recovery: native.RecoverBySearch, CreateVisibility: idcCreateVisibility}
}

// invalidIdc is the failure of a template value the handler can't send. It names the property and what it must be,
// never the value.
func invalidIdc(name string, want string) error {
	return &native.Failure{
		Message:     fmt.Sprintf("%s of an %s must be %s", name, idcType, want),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// idcStringChecks are the rules of the template's top-level strings, so UCP rejects one AWS wouldn't take, such as "",
// before any AWS call.
var idcStringChecks = []struct {
	name  string
	want  string
	valid func(string) bool
}{
	{"IdcInstanceArn", "the ARN of an IAM Identity Center instance", idcArn.MatchString},
	{"RedshiftIdcApplicationName", "1 to 63 lowercase letters and digits, in words joined by hyphens, starting with a letter", func(s string) bool {
		return len(s) <= idcMaxName && idcName.MatchString(s)
	}},
	{"IdcDisplayName", "1 to 127 letters, digits, and _+=,.@-", func(s string) bool {
		return utf8.RuneCountInString(s) <= idcMaxText && idcDisplay.MatchString(s)
	}},
	{"IamRoleArn", "the ARN of an IAM role", idcArn.MatchString},
	{"IdentityNamespace", "1 to 127 letters, digits, and _+.#@$-", func(s string) bool {
		return utf8.RuneCountInString(s) <= idcMaxText && idcNamespace.MatchString(s)
	}},
}

// idcInput is a template's values in the form the AWS SDK takes.
type idcInput struct {
	create       redshift.CreateRedshiftIdcApplicationInput
	integrations []types.ServiceIntegrationsUnion
}

// parseIdc returns the template's values, checking each against the limits AWS documents. decode is awsapi.Decode for
// a template, and awsapi.DecodeUnchecked for the values of a lost create UCP saved.
func parseIdc(properties map[string]any, decode func(map[string]any, any) error) (idcInput, error) {
	in := idcInput{}
	for _, check := range idcStringChecks {
		value, ok := properties[check.name]
		if !ok || value == nil {
			continue
		}
		s, ok := value.(string)
		switch {
		case ok && s == "":
			return in, awsapi.Empty(check.name, check.want)
		case !ok || !check.valid(s):
			return in, invalidIdc(check.name, check.want)
		}
	}
	if err := decode(awsapi.Without(properties, "ServiceIntegrations"), &in.create); err != nil {
		var failure *native.Failure
		if errors.As(err, &failure) {
			return in, err
		}
		return in, invalidIdc("A property", "of the type the schema gives: "+err.Error())
	}
	if t := in.create.ApplicationType; t != "" && !slices.Contains(t.Values(), t) {
		return in, invalidIdc("ApplicationType", "None or Lakehouse")
	}
	for _, issuer := range in.create.AuthorizedTokenIssuerList {
		if !idcArn.MatchString(aws.ToString(issuer.TrustedTokenIssuerArn)) {
			return in, invalidIdc("AuthorizedTokenIssuerList/*/TrustedTokenIssuerArn", "the ARN of a trusted token issuer")
		}
	}
	if len(in.create.Tags) > idcMaxTags {
		return in, invalidIdc("Tags", "a list of at most 50 tags")
	}
	for _, tag := range in.create.Tags {
		if aws.ToString(tag.Key) == "" {
			return in, invalidIdc("Tags", "a list of tags whose keys aren't empty")
		}
	}
	integrations, err := parseIntegrations(properties["ServiceIntegrations"])
	if err != nil {
		return in, err
	}
	in.integrations = integrations
	return in, nil
}

// idcAuthorization returns the Authorization of a scope, Enabled or Disabled.
func idcAuthorization(scope any, name string) (types.ServiceAuthorization, bool) {
	object, ok := scope.(map[string]any)
	if !ok {
		return "", false
	}
	inner, ok := object[name].(map[string]any)
	if !ok || len(object) != 1 {
		return "", false
	}
	value, ok := inner["Authorization"].(string)
	authorization := types.ServiceAuthorization(value)
	return authorization, ok && slices.Contains(authorization.Values(), authorization)
}

// parseIntegrations returns ServiceIntegrations in the form the AWS SDK takes: a list of items that each set one of
// LakeFormation, S3AccessGrants, and Redshift, a list of scopes whose Authorization is Enabled or Disabled.
func parseIntegrations(value any) ([]types.ServiceIntegrationsUnion, error) {
	if value == nil {
		return nil, nil
	}
	const want = "a list of items that each set one of LakeFormation, S3AccessGrants, and Redshift, a list of scopes whose Authorization is Enabled or Disabled"
	list, ok := value.([]any)
	if !ok {
		return nil, invalidIdc("ServiceIntegrations", want)
	}
	out := []types.ServiceIntegrationsUnion{}
	for _, item := range list {
		object, ok := item.(map[string]any)
		if !ok || len(object) != 1 {
			return nil, invalidIdc("ServiceIntegrations", want)
		}
		for service, scopes := range object {
			scopeList, ok := scopes.([]any)
			if !ok {
				return nil, invalidIdc("ServiceIntegrations", want)
			}
			switch service {
			case "LakeFormation":
				member := &types.ServiceIntegrationsUnionMemberLakeFormation{Value: []types.LakeFormationScopeUnion{}}
				for _, scope := range scopeList {
					authorization, ok := idcAuthorization(scope, "LakeFormationQuery")
					if !ok {
						return nil, invalidIdc("ServiceIntegrations", want)
					}
					member.Value = append(member.Value, &types.LakeFormationScopeUnionMemberLakeFormationQuery{Value: types.LakeFormationQuery{Authorization: authorization}})
				}
				out = append(out, member)
			case "S3AccessGrants":
				member := &types.ServiceIntegrationsUnionMemberS3AccessGrants{Value: []types.S3AccessGrantsScopeUnion{}}
				for _, scope := range scopeList {
					authorization, ok := idcAuthorization(scope, "ReadWriteAccess")
					if !ok {
						return nil, invalidIdc("ServiceIntegrations", want)
					}
					member.Value = append(member.Value, &types.S3AccessGrantsScopeUnionMemberReadWriteAccess{Value: types.ReadWriteAccess{Authorization: authorization}})
				}
				out = append(out, member)
			case "Redshift":
				member := &types.ServiceIntegrationsUnionMemberRedshift{Value: []types.RedshiftScopeUnion{}}
				for _, scope := range scopeList {
					authorization, ok := idcAuthorization(scope, "Connect")
					if !ok {
						return nil, invalidIdc("ServiceIntegrations", want)
					}
					member.Value = append(member.Value, &types.RedshiftScopeUnionMemberConnect{Value: types.Connect{Authorization: authorization}})
				}
				out = append(out, member)
			default:
				return nil, invalidIdc("ServiceIntegrations", want)
			}
		}
	}
	return out, nil
}

// Validate checks every value of a template before UCP saves anything for it.
func (h *RedshiftIdcApplication) Validate(properties map[string]any) error {
	_, err := parseIdc(properties, awsapi.Decode)
	return err
}

// idcProperties returns the properties of an application as AWS returns it. AWS doesn't return SsoTagKeys, and the
// schema marks ServiceIntegrations write-only, so neither is returned.
func idcProperties(app *types.RedshiftIdcApplication) map[string]any {
	properties := map[string]any{}
	for name, value := range map[string]*string{
		"RedshiftIdcApplicationArn":  app.RedshiftIdcApplicationArn,
		"RedshiftIdcApplicationName": app.RedshiftIdcApplicationName,
		"IdcInstanceArn":             app.IdcInstanceArn,
		"IdcDisplayName":             app.IdcDisplayName,
		"IamRoleArn":                 app.IamRoleArn,
		"IdentityNamespace":          app.IdentityNamespace,
		"IdcManagedApplicationArn":   app.IdcManagedApplicationArn,
		"IdcOnboardStatus":           app.IdcOnboardStatus,
	} {
		if aws.ToString(value) != "" {
			properties[name] = *value
		}
	}
	if app.ApplicationType != "" {
		properties["ApplicationType"] = string(app.ApplicationType)
	}
	if len(app.AuthorizedTokenIssuerList) > 0 {
		issuers := []any{}
		for _, issuer := range app.AuthorizedTokenIssuerList {
			item := map[string]any{"TrustedTokenIssuerArn": aws.ToString(issuer.TrustedTokenIssuerArn)}
			if len(issuer.AuthorizedAudiencesList) > 0 {
				item["AuthorizedAudiencesList"] = anyStrings(issuer.AuthorizedAudiencesList)
			}
			issuers = append(issuers, item)
		}
		properties["AuthorizedTokenIssuerList"] = issuers
	}
	if tags := awsapi.TagListOf(app.Tags); len(tags) > 0 {
		properties["Tags"] = tags
	}
	return properties
}

// anyStrings returns list as a JSON list.
func anyStrings(list []string) []any {
	out := []any{}
	for _, s := range list {
		out = append(out, s)
	}
	return out
}

// checkIdcArn returns a client failure when arn isn't the form of an application's ARN.
func checkIdcArn(arn string) error {
	if !idcArn.MatchString(arn) {
		return &native.Failure{
			Message:     fmt.Sprintf("the identifier %q of an %s must be its RedshiftIdcApplicationArn", arn, idcType),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	return nil
}

// get returns the application with the ARN, or ErrNotFound.
func (h *RedshiftIdcApplication) get(ctx context.Context, region string, arn string) (*types.RedshiftIdcApplication, error) {
	if err := checkIdcArn(arn); err != nil {
		return nil, err
	}
	out, err := h.api.DescribeRedshiftIdcApplications(ctx, &redshift.DescribeRedshiftIdcApplicationsInput{RedshiftIdcApplicationArn: aws.String(arn)}, idcRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, idcNotFound)
	}
	i := slices.IndexFunc(out.RedshiftIdcApplications, func(a types.RedshiftIdcApplication) bool { return aws.ToString(a.RedshiftIdcApplicationArn) == arn })
	if i < 0 {
		return nil, native.ErrNotFound
	}
	return &out.RedshiftIdcApplications[i], nil
}

// Read returns the application's properties.
func (h *RedshiftIdcApplication) Read(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error) {
	region := native.Region(scope)
	app, err := h.get(ctx, region, identifier)
	if err != nil {
		return nil, err
	}
	return idcProperties(app), nil
}

// idcRejected returns the error of a call that changes AWS, err, as UCP reports it. AWS answers
// DependentServiceUnavailableFault when IAM Identity Center is unavailable for a while, and asks to try again in 30 to 60
// seconds, so it isn't the request's fault: UCP answers 500, and AWS changed nothing unless an earlier attempt of the
// call may have reached AWS.
func idcRejected(err error) error {
	if !awsapi.HasCode(err, idcUnavailable) {
		return awsapi.Rejected(err)
	}
	outcome := native.OutcomeRejected
	if awsapi.Retried(err) {
		outcome = native.OutcomeUnknown
	}
	return &native.Failure{
		Message: "IAM Identity Center, which Redshift calls for the application, is unavailable for a while. Deploy again in a minute: " + err.Error(),
		Outcome: outcome,
	}
}

// Create creates the application. AWS assigns its ARN.
func (h *RedshiftIdcApplication) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	in, err := parseIdc(request.Properties, awsapi.DecodeFor(request))
	if err != nil {
		return "", err
	}
	in.create.ServiceIntegrations = in.integrations
	if in.create.IdcInstanceArn == nil || in.create.RedshiftIdcApplicationName == nil || in.create.IdcDisplayName == nil || in.create.IamRoleArn == nil {
		return "", invalidIdc("IdcInstanceArn, RedshiftIdcApplicationName, IdcDisplayName, and IamRoleArn", "set")
	}
	out, err := h.api.CreateRedshiftIdcApplication(ctx, &in.create, idcRegion(request.Region()), idcOnce)
	if err != nil {
		// AWS assigns the ARN, so a create AWS may have made, such as one whose response was lost, has none here. UCP
		// keeps the record, and the next deploy finds the application by its name.
		return "", idcRejected(err)
	}
	if out.RedshiftIdcApplication == nil || aws.ToString(out.RedshiftIdcApplication.RedshiftIdcApplicationArn) == "" {
		return "", errors.New("AWS created the Redshift IAM Identity Center application but returned no ARN")
	}
	return *out.RedshiftIdcApplication.RedshiftIdcApplicationArn, nil
}

// Find returns the ARN of the application with the create's name and IAM Identity Center instance, or "" when AWS has
// none. AWS keeps names unique, so one with the name and another instance is an application a create can't make, and
// the create AWS answers for it is rejected.
func (h *RedshiftIdcApplication) Find(ctx context.Context, request native.CreateRequest) (string, error) {
	name, instance := awsapi.String(request.Properties, "RedshiftIdcApplicationName"), awsapi.String(request.Properties, "IdcInstanceArn")
	apps, err := h.list(ctx, request.Region())
	if err != nil {
		return "", err
	}
	for _, app := range apps {
		if aws.ToString(app.RedshiftIdcApplicationName) == name && aws.ToString(app.IdcInstanceArn) == instance {
			return aws.ToString(app.RedshiftIdcApplicationArn), nil
		}
	}
	return "", nil
}

// Update sends the properties the template changed with ModifyRedshiftIdcApplication, and the tags with CreateTags and
// DeleteTags. AWS has no call that removes IdentityNamespace, so a template that removes it is a client failure, and
// nothing is sent. A removed AuthorizedTokenIssuerList or ServiceIntegrations sends an empty list.
func (h *RedshiftIdcApplication) Update(ctx context.Context, request native.UpdateRequest) error {
	in, err := parseIdc(request.Desired, awsapi.Decode)
	if err != nil {
		return err
	}
	changed := awsapi.Changed(request)
	modify := &redshift.ModifyRedshiftIdcApplicationInput{RedshiftIdcApplicationArn: aws.String(request.Identifier)}
	send := false
	if in.create.IdcDisplayName == nil || in.create.IamRoleArn == nil {
		return invalidIdc("IdcDisplayName and IamRoleArn", "set")
	}
	for _, name := range changed {
		switch name {
		case "IdentityNamespace":
			if in.create.IdentityNamespace == nil {
				return invalidIdc("IdentityNamespace", "set once a deploy set it, because AWS has no call that removes it. Delete the application and deploy it again to remove it")
			}
			modify.IdentityNamespace = in.create.IdentityNamespace
		case "IdcDisplayName":
			modify.IdcDisplayName = in.create.IdcDisplayName
		case "IamRoleArn":
			modify.IamRoleArn = in.create.IamRoleArn
		case "AuthorizedTokenIssuerList":
			modify.AuthorizedTokenIssuerList = append([]types.AuthorizedTokenIssuer{}, in.create.AuthorizedTokenIssuerList...)
		case "ServiceIntegrations":
			modify.ServiceIntegrations = append([]types.ServiceIntegrationsUnion{}, in.integrations...)
		default:
			continue
		}
		send = true
	}
	applied := false
	if send {
		_, err := h.api.ModifyRedshiftIdcApplication(ctx, modify, idcRegion(request.Region()), idcOnce)
		if err != nil {
			return idcRejected(awsapi.NotFound(err, idcNotFound))
		}
		applied = true
	}
	if !slices.Contains(changed, "Tags") {
		return nil
	}
	err = h.updateTags(ctx, request.Region(), request.Identifier, awsapi.Tags(request.Current), awsapi.Tags(request.Desired))
	if err == nil || !applied {
		return err
	}
	var failure *native.Failure
	if errors.As(err, &failure) && failure.Outcome == native.OutcomeRejected {
		return &native.Failure{Message: "AWS changed the application but not its tags: " + failure.Message, ClientError: failure.ClientError, Throttled: failure.Throttled, Outcome: native.OutcomePartial}
	}
	return err
}

// updateTags removes the tags current has that desired doesn't, and sets the ones desired adds or changes.
func (h *RedshiftIdcApplication) updateTags(ctx context.Context, region string, arn string, current []awsapi.Tag, desired []awsapi.Tag) error {
	want := map[string]string{}
	for _, tag := range desired {
		want[tag.Key] = tag.Value
	}
	removed := []string{}
	for _, tag := range current {
		if _, ok := want[tag.Key]; !ok {
			removed = append(removed, tag.Key)
		}
	}
	have := map[string]string{}
	for _, tag := range current {
		have[tag.Key] = tag.Value
	}
	set := []awsapi.Tag{}
	for _, tag := range desired {
		if value, ok := have[tag.Key]; !ok || value != tag.Value {
			set = append(set, tag)
		}
	}
	if len(removed) > 0 {
		if _, err := h.api.DeleteTags(ctx, &redshift.DeleteTagsInput{ResourceName: aws.String(arn), TagKeys: removed}, idcRegion(region), idcOnce); err != nil {
			return awsapi.Rejected(awsapi.NotFound(err, "ResourceNotFoundFault"))
		}
	}
	if len(set) > 0 {
		_, err := h.api.CreateTags(ctx, &redshift.CreateTagsInput{ResourceName: aws.String(arn), Tags: awsapi.SDKTags[types.Tag](set)}, idcRegion(region), idcOnce)
		if err != nil {
			err = awsapi.Rejected(awsapi.NotFound(err, "ResourceNotFoundFault"))
			var failure *native.Failure
			if len(removed) > 0 && errors.As(err, &failure) && failure.Outcome == native.OutcomeRejected {
				return &native.Failure{Message: "AWS removed tags of the application but didn't set the others: " + failure.Message, ClientError: failure.ClientError, Throttled: failure.Throttled, Outcome: native.OutcomePartial}
			}
			return err
		}
	}
	return nil
}

// Delete deletes the application.
func (h *RedshiftIdcApplication) Delete(ctx context.Context, scope cloudresource.Scope, identifier string) error {
	region := native.Region(scope)
	if err := checkIdcArn(identifier); err != nil {
		return err
	}
	_, err := h.api.DeleteRedshiftIdcApplication(ctx, &redshift.DeleteRedshiftIdcApplicationInput{RedshiftIdcApplicationArn: aws.String(identifier)}, idcRegion(region))
	return idcRejected(awsapi.NotFound(err, idcNotFound))
}

// list returns every application in the region.
func (h *RedshiftIdcApplication) list(ctx context.Context, region string) ([]types.RedshiftIdcApplication, error) {
	out := []types.RedshiftIdcApplication{}
	pages := redshift.NewDescribeRedshiftIdcApplicationsPaginator(h.api, &redshift.DescribeRedshiftIdcApplicationsInput{})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, idcRegion(region))
		if err != nil {
			return nil, err
		}
		out = append(out, page.RedshiftIdcApplications...)
	}
	return out, nil
}

// List returns every application in the region.
func (h *RedshiftIdcApplication) List(ctx context.Context, scope cloudresource.Scope) ([]native.Resource, error) {
	region := native.Region(scope)
	apps, err := h.list(ctx, region)
	if err != nil {
		return nil, err
	}
	out := []native.Resource{}
	for i := range apps {
		out = append(out, native.Resource{Identifier: aws.ToString(apps[i].RedshiftIdcApplicationArn), Properties: idcProperties(&apps[i])})
	}
	return out, nil
}

// Progress reads the application. A create or an update is done once AWS shows it, and a delete once AWS no longer
// does. AWS doesn't document the values of IdcOnboardStatus, so the handler doesn't wait on it.
func (h *RedshiftIdcApplication) Progress(ctx context.Context, scope cloudresource.Scope, identifier string, op native.Operation) (native.Progress, error) {
	region := native.Region(scope)
	app, err := h.get(ctx, region, identifier)
	if err != nil {
		return native.Progress{}, err
	}
	state := aws.ToString(app.IdcOnboardStatus)
	if op == native.OperationDelete {
		return native.Progress{State: state, Waiting: "deleted"}, nil
	}
	return native.Progress{Done: true, State: state}, nil
}
