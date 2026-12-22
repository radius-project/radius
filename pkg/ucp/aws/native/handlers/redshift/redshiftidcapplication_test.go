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
	"maps"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/redshift"
	"github.com/aws/aws-sdk-go-v2/service/redshift/types"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// idcProps returns the properties of the application analytics, with changes, where a nil value removes the
// property.
func idcProps(changes map[string]any) map[string]any {
	properties := map[string]any{
		"IdcInstanceArn":             idcTestInstance,
		"RedshiftIdcApplicationName": "analytics",
		"IdcDisplayName":             "Analytics",
		"IamRoleArn":                 idcTestRole,
		"IdentityNamespace":          "awsidc",
		"ApplicationType":            "None",
		"AuthorizedTokenIssuerList": []any{map[string]any{
			"TrustedTokenIssuerArn":   idcTestIssuer,
			"AuthorizedAudiencesList": []any{"redshift"},
		}},
		"ServiceIntegrations": []any{
			map[string]any{"LakeFormation": []any{map[string]any{"LakeFormationQuery": map[string]any{"Authorization": "Enabled"}}}},
		},
		"SsoTagKeys": []any{"team"},
		"Tags":       []any{map[string]any{"Key": "team", "Value": "data"}},
	}
	for k, v := range changes {
		if v == nil {
			delete(properties, k)
		} else {
			properties[k] = v
		}
	}
	return properties
}

func Test_Suite_RedshiftIdcApplication(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    idcType,
		Schema:      readSchema(t, "aws-redshift-redshiftidcapplication.json"),
		Metadata:    readSchema(t, "aws-redshift-redshiftidcapplication.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			return NewRedshiftIdcApplication(newIdcFake(store))
		},
		IdentifierProperty: "RedshiftIdcApplicationArn",
		WriteOnly:          []string{"SsoTagKeys", "ServiceIntegrations"},
		CloudControlCreate: func(properties map[string]any) (string, map[string]any) {
			arn := idcNewArn()
			return arn, map[string]any{"RedshiftIdcApplicationArn": arn}
		},
		Properties: idcProps(nil),
		Changed:    idcProps(map[string]any{"IdcDisplayName": "Analytics-team", "Tags": []any{map[string]any{"Key": "team", "Value": "sales"}}}),
		ChangedWriteOnly: idcProps(map[string]any{"ServiceIntegrations": []any{
			map[string]any{"S3AccessGrants": []any{map[string]any{"ReadWriteAccess": map[string]any{"Authorization": "Enabled"}}}},
		}}),
		Removable:        "AuthorizedTokenIssuerList",
		CreateOnlyChange: idcProps(map[string]any{"ApplicationType": "Lakehouse"}),
		Invalid: []map[string]any{
			idcProps(map[string]any{"RedshiftIdcApplicationName": "Analytics"}),
			idcProps(map[string]any{"RedshiftIdcApplicationName": strings.Repeat("a", 64)}),
			idcProps(map[string]any{"IdcDisplayName": "Analytics team"}),
			idcProps(map[string]any{"IdentityNamespace": "aws idc"}),
			idcProps(map[string]any{"IamRoleArn": "redshift-idc"}),
			idcProps(map[string]any{"IdcInstanceArn": "ssoins-1111"}),
			idcProps(map[string]any{"ApplicationType": "Warehouse"}),
			idcProps(map[string]any{"AuthorizedTokenIssuerList": []any{map[string]any{"TrustedTokenIssuerArn": "issuer"}}}),
			idcProps(map[string]any{"ServiceIntegrations": []any{map[string]any{"Glue": []any{}}}}),
			idcProps(map[string]any{"ServiceIntegrations": []any{map[string]any{"Redshift": []any{map[string]any{"Connect": map[string]any{"Authorization": "On"}}}}}}),
			idcProps(map[string]any{"Tags": []any{map[string]any{"Key": "", "Value": "v"}}}),
			idcProps(map[string]any{"SsoTagKeys": "team"}),
		},
		InvalidUpdate: []map[string]any{idcProps(map[string]any{"IdentityNamespace": nil})},
		EmptyRejected: []string{"IdcInstanceArn", "RedshiftIdcApplicationName", "IdcDisplayName", "IamRoleArn", "IdentityNamespace", "ApplicationType"},
		API:           idcAPI,
	})
}

// idcCreated creates the application properties give, and returns its ARN.
func idcCreated(t *testing.T, h *RedshiftIdcApplication, properties map[string]any) string {
	t.Helper()
	arn, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: properties})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(arn, idcArnPrefix), arn)
	return arn
}

func Test_RedshiftIdcApplication_CreateAndRead(t *testing.T) {
	api := newIdcFake(awsfake.NewCloudControl())
	h := NewRedshiftIdcApplication(api)
	arn := idcCreated(t, h, idcProps(nil))
	properties, err := h.Read(t.Context(), native.RegionScope(domainTestRegion), arn)
	require.NoError(t, err)
	want := idcProps(map[string]any{"SsoTagKeys": nil, "ServiceIntegrations": nil, "RedshiftIdcApplicationArn": arn})
	require.Equal(t, want, without(properties, "IdcManagedApplicationArn"), "AWS doesn't return SsoTagKeys, and ServiceIntegrations is write-only")
	require.NotEmpty(t, properties["IdcManagedApplicationArn"])

	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: idcProps(map[string]any{"IdcDisplayName": "Other"})})
	require.ErrorContains(t, err, "RedshiftIdcApplicationAlreadyExists", "AWS keeps names unique")

	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: idcProps(map[string]any{"RedshiftIdcApplicationName": "other", "IamRoleArn": nil})})
	require.Contains(t, requireDomainFailure(t, err, native.OutcomeRejected, true), "must be set")
	require.Equal(t, 2, api.calls["CreateRedshiftIdcApplication"], "a template without every required value is never sent")

	plain := idcCreated(t, h, map[string]any{"IdcInstanceArn": idcTestInstance, "RedshiftIdcApplicationName": "plain", "IdcDisplayName": "Plain", "IamRoleArn": idcTestRole})
	properties, err = h.Read(t.Context(), native.RegionScope(domainTestRegion), plain)
	require.NoError(t, err)
	require.Equal(t, "None", properties["ApplicationType"])
	require.NotContains(t, properties, "Tags")
	require.NotContains(t, properties, "AuthorizedTokenIssuerList")

	for _, bad := range []string{"", "analytics"} {
		_, err := h.Read(t.Context(), native.RegionScope(domainTestRegion), bad)
		_ = requireDomainFailure(t, err, native.OutcomeRejected, true)
		_ = requireDomainFailure(t, h.Delete(t.Context(), native.RegionScope(domainTestRegion), bad), native.OutcomeRejected, true)
	}
	_, err = h.Read(t.Context(), native.RegionScope(domainTestRegion), idcArnPrefix+"missing")
	require.ErrorIs(t, err, native.ErrNotFound)
}

// without returns a copy of properties without names.
func without(properties map[string]any, names ...string) map[string]any {
	out := maps.Clone(properties)
	for _, name := range names {
		delete(out, name)
	}
	return out
}

// Test_RedshiftIdcApplication_Integrations checks that each kind of service integration reaches AWS in the SDK's form.
func Test_RedshiftIdcApplication_Integrations(t *testing.T) {
	integrations, err := parseIntegrations([]any{
		map[string]any{"LakeFormation": []any{map[string]any{"LakeFormationQuery": map[string]any{"Authorization": "Enabled"}}}},
		map[string]any{"S3AccessGrants": []any{map[string]any{"ReadWriteAccess": map[string]any{"Authorization": "Disabled"}}}},
		map[string]any{"Redshift": []any{map[string]any{"Connect": map[string]any{"Authorization": "Enabled"}}}},
	})
	require.NoError(t, err)
	require.Equal(t, []types.ServiceIntegrationsUnion{
		&types.ServiceIntegrationsUnionMemberLakeFormation{Value: []types.LakeFormationScopeUnion{&types.LakeFormationScopeUnionMemberLakeFormationQuery{Value: types.LakeFormationQuery{Authorization: "Enabled"}}}},
		&types.ServiceIntegrationsUnionMemberS3AccessGrants{Value: []types.S3AccessGrantsScopeUnion{&types.S3AccessGrantsScopeUnionMemberReadWriteAccess{Value: types.ReadWriteAccess{Authorization: "Disabled"}}}},
		&types.ServiceIntegrationsUnionMemberRedshift{Value: []types.RedshiftScopeUnion{&types.RedshiftScopeUnionMemberConnect{Value: types.Connect{Authorization: "Enabled"}}}},
	}, integrations)

	for name, value := range map[string]any{
		"not a list":          "LakeFormation",
		"two services":        []any{map[string]any{"LakeFormation": []any{}, "Redshift": []any{}}},
		"scopes not a list":   []any{map[string]any{"Redshift": "Connect"}},
		"unknown scope":       []any{map[string]any{"LakeFormation": []any{map[string]any{"Query": map[string]any{"Authorization": "Enabled"}}}}},
		"S3 scope not object": []any{map[string]any{"S3AccessGrants": []any{"ReadWriteAccess"}}},
		"item not an object":  []any{"Redshift"},
	} {
		_, err := parseIntegrations(value)
		require.Error(t, err, name)
	}
}

// idcUpdate returns the update of the application at arn from current to desired.
func idcUpdate(t *testing.T, arn string, current map[string]any, desired map[string]any) native.UpdateRequest {
	t.Helper()
	patch, err := jsondiff.Compare(current, desired)
	require.NoError(t, err)
	return native.UpdateRequest{Scope: native.RegionScope(domainTestRegion), Identifier: arn, Current: current, Desired: desired, Patch: patch}
}

func Test_RedshiftIdcApplication_Update(t *testing.T) {
	api := newIdcFake(awsfake.NewCloudControl())
	h := NewRedshiftIdcApplication(api)
	arn := idcCreated(t, h, idcProps(nil))
	current := idcProps(nil)

	require.NoError(t, h.Update(t.Context(), idcUpdate(t, arn, current, current)))
	require.Zero(t, api.calls["ModifyRedshiftIdcApplication"]+api.calls["CreateTags"]+api.calls["DeleteTags"], "an unchanged template sends nothing")

	desired := idcProps(map[string]any{"IdcDisplayName": "Other", "IamRoleArn": idcTestRole + "-2", "IdentityNamespace": "other", "AuthorizedTokenIssuerList": nil, "ServiceIntegrations": nil})
	require.NoError(t, h.Update(t.Context(), idcUpdate(t, arn, current, desired)))
	require.Equal(t, &redshift.ModifyRedshiftIdcApplicationInput{
		RedshiftIdcApplicationArn: aws.String(arn), IdcDisplayName: aws.String("Other"), IamRoleArn: aws.String(idcTestRole + "-2"), IdentityNamespace: aws.String("other"),
		AuthorizedTokenIssuerList: []types.AuthorizedTokenIssuer{}, ServiceIntegrations: []types.ServiceIntegrationsUnion{},
	}, api.modified, "a removed list is sent empty")
	require.Zero(t, api.calls["CreateTags"]+api.calls["DeleteTags"])

	tagged := idcProps(map[string]any{"Tags": []any{map[string]any{"Key": "team", "Value": "sales"}, map[string]any{"Key": "env", "Value": "prod"}}})
	require.NoError(t, h.Update(t.Context(), idcUpdate(t, arn, current, tagged)))
	require.Equal(t, 1, api.calls["CreateTags"])
	require.Zero(t, api.calls["DeleteTags"])
	require.Equal(t, 1, api.calls["ModifyRedshiftIdcApplication"], "a change of tags only doesn't modify the application")
	require.NoError(t, h.Update(t.Context(), idcUpdate(t, arn, tagged, idcProps(map[string]any{"Tags": nil}))))
	require.Equal(t, 1, api.calls["DeleteTags"])
	properties, err := h.Read(t.Context(), native.RegionScope(domainTestRegion), arn)
	require.NoError(t, err)
	require.NotContains(t, properties, "Tags")

	err = h.Update(t.Context(), idcUpdate(t, arn, current, idcProps(map[string]any{"IdentityNamespace": nil})))
	require.Contains(t, requireDomainFailure(t, err, native.OutcomeRejected, true), "AWS has no call that removes it")
	err = h.Update(t.Context(), idcUpdate(t, arn, current, idcProps(map[string]any{"IamRoleArn": nil})))
	require.Contains(t, requireDomainFailure(t, err, native.OutcomeRejected, true), "must be set")
	err = h.Update(t.Context(), idcUpdate(t, arn, current, idcProps(map[string]any{"IdcDisplayName": "a b"})))
	_ = requireDomainFailure(t, err, native.OutcomeRejected, true)
	require.Equal(t, 1, api.calls["ModifyRedshiftIdcApplication"], "nothing is sent for an update AWS can't make")

	err = h.Update(t.Context(), idcUpdate(t, idcArnPrefix+"missing", current, idcProps(map[string]any{"IdcDisplayName": "Other"})))
	require.ErrorIs(t, err, native.ErrNotFound)
}

// Test_RedshiftIdcApplication_UpdateTagsFail checks, through the real SDK, how a tag call AWS rejects after another
// change reports what AWS applied: partly, so UCP keeps the update's values as possibly applied.
func Test_RedshiftIdcApplication_UpdateTagsFail(t *testing.T) {
	arn := idcArnPrefix + "x"
	current := idcProps(nil)
	retagged := idcProps(map[string]any{"Tags": []any{map[string]any{"Key": "env", "Value": "prod"}}})
	ok := func(action string) string {
		result := ""
		if action == "ModifyRedshiftIdcApplication" {
			result = "<" + action + "Result><RedshiftIdcApplication><RedshiftIdcApplicationArn>" + arn + "</RedshiftIdcApplicationArn></RedshiftIdcApplication></" + action + "Result>"
		}
		return "<" + action + `Response xmlns="http://redshift.amazonaws.com/doc/2012-12-01/">` + result + "<ResponseMetadata><RequestId>1</RequestId></ResponseMetadata></" + action + "Response>"
	}
	update := func(current map[string]any, desired map[string]any, tagCode string) (map[string]int, error) {
		cfg, calls := domainTransport(func(action string, n int) (int, string) {
			if action == "CreateTags" && tagCode != "" {
				return http.StatusBadRequest, domainErrorXML(tagCode)
			}
			return http.StatusOK, ok(action)
		})
		return calls, NewRedshiftIdcApplication(redshift.NewFromConfig(cfg)).Update(t.Context(), idcUpdate(t, arn, current, desired))
	}

	added := []any{map[string]any{"Key": "team", "Value": "data"}, map[string]any{"Key": "env", "Value": "prod"}}
	calls, err := update(current, idcProps(map[string]any{"IdcDisplayName": "Other", "Tags": added}), "InvalidTagFault")
	require.Contains(t, requireDomainFailure(t, err, native.OutcomePartial, true), "AWS changed the application but not its tags")
	require.Zero(t, calls["DeleteTags"])
	calls, err = update(current, retagged, "InvalidTagFault")
	require.Contains(t, requireDomainFailure(t, err, native.OutcomePartial, true), "AWS removed tags of the application but didn't set the others")
	require.Equal(t, 1, calls["DeleteTags"])
	_, err = update(idcProps(map[string]any{"Tags": nil}), retagged, "InvalidTagFault")
	_ = requireDomainFailure(t, err, native.OutcomeRejected, true)
	calls, err = update(current, idcProps(map[string]any{"IdcDisplayName": "Other", "Tags": retagged["Tags"]}), "")
	require.NoError(t, err)
	require.Equal(t, map[string]int{"ModifyRedshiftIdcApplication": 1, "DeleteTags": 1, "CreateTags": 1}, calls)

	api := newIdcFake(awsfake.NewCloudControl())
	api.errs["CreateTags"] = errors.New("connection reset")
	h := NewRedshiftIdcApplication(api)
	created := idcCreated(t, h, current)
	err = h.Update(t.Context(), idcUpdate(t, created, current, idcProps(map[string]any{"IdcDisplayName": "Again", "Tags": retagged["Tags"]})))
	require.ErrorContains(t, err, "connection reset", "AWS may have set the tags")
	require.False(t, errors.As(err, new(*native.Failure)))
	api.errs["DeleteTags"] = idcAPIFault("ResourceNotFoundFault", "gone")
	require.ErrorIs(t, h.Update(t.Context(), idcUpdate(t, created, current, idcProps(map[string]any{"Tags": nil}))), native.ErrNotFound)
}

func Test_RedshiftIdcApplication_FindDeleteList(t *testing.T) {
	api := newIdcFake(awsfake.NewCloudControl())
	h := NewRedshiftIdcApplication(api)
	found, err := h.Find(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: idcProps(nil)})
	require.NoError(t, err)
	require.Empty(t, found)
	arn := idcCreated(t, h, idcProps(nil))
	for i := range 120 {
		idcCreated(t, h, idcProps(map[string]any{"RedshiftIdcApplicationName": "app" + strconv.Itoa(i)}))
	}
	found, err = h.Find(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: idcProps(nil)})
	require.NoError(t, err)
	require.Equal(t, arn, found, "AWS keeps names unique, across pages")
	found, err = h.Find(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: idcProps(map[string]any{"IdcInstanceArn": idcTestInstance + "2"})})
	require.NoError(t, err)
	require.Empty(t, found, "an application of another instance isn't the lost create's")

	resources, err := h.List(t.Context(), native.RegionScope(domainTestRegion))
	require.NoError(t, err)
	require.Len(t, resources, 121)

	require.NoError(t, h.Delete(t.Context(), native.RegionScope(domainTestRegion), arn))
	progress, err := h.Progress(t.Context(), native.RegionScope(domainTestRegion), arn, native.OperationDelete)
	require.NoError(t, err)
	require.False(t, progress.Done, "AWS may still list a deleted application")
	_, err = h.Progress(t.Context(), native.RegionScope(domainTestRegion), arn, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	require.ErrorIs(t, h.Delete(t.Context(), native.RegionScope(domainTestRegion), arn), native.ErrNotFound)

	api.errs["DescribeRedshiftIdcApplications"] = idcAPIFault("Throttling", "Rate exceeded")
	_, err = h.Find(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: idcProps(nil)})
	require.ErrorContains(t, err, "Throttling")
	_, err = h.List(t.Context(), native.RegionScope(domainTestRegion))
	require.ErrorContains(t, err, "Throttling")
}

// Test_RedshiftIdcApplication_Unavailable checks DependentServiceUnavailableFault, which asks to try again in a
// minute: it isn't the request's fault, and AWS changed nothing unless an earlier attempt may have reached AWS.
func Test_RedshiftIdcApplication_Unavailable(t *testing.T) {
	api := newIdcFake(awsfake.NewCloudControl())
	h := NewRedshiftIdcApplication(api)
	api.errs["CreateRedshiftIdcApplication"] = idcAPIFault(idcUnavailable, "try again")
	_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: idcProps(nil)})
	require.Contains(t, requireDomainFailure(t, err, native.OutcomeRejected, false), "Deploy again in a minute")

	cfg, calls := domainTransport(func(action string, n int) (int, string) {
		if n == 0 {
			return http.StatusInternalServerError, domainErrorXML("InternalFailure")
		}
		return http.StatusBadRequest, domainErrorXML(idcUnavailable)
	})
	err = NewRedshiftIdcApplication(redshift.NewFromConfig(cfg)).Delete(t.Context(), native.RegionScope(domainTestRegion), idcArnPrefix+"x")
	require.Equal(t, 2, calls["DeleteRedshiftIdcApplication"], "a delete keeps the SDK's retries")
	_ = requireDomainFailure(t, err, native.OutcomeUnknown, false)
}

// Test_RedshiftIdcApplication_CreateSentOnce checks that a create whose first answer was lost, which AWS may have
// applied, is never sent again, so AWS's answer to a retry, RedshiftIdcApplicationAlreadyExists, never reads as AWS
// rejecting it, and that a create without an ARN in AWS's answer fails.
func Test_RedshiftIdcApplication_CreateSentOnce(t *testing.T) {
	cfg, calls := domainTransport(func(action string, n int) (int, string) {
		if n == 0 {
			return http.StatusInternalServerError, domainErrorXML("InternalFailure")
		}
		return http.StatusBadRequest, domainErrorXML("RedshiftIdcApplicationAlreadyExists")
	})
	id, err := NewRedshiftIdcApplication(redshift.NewFromConfig(cfg)).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: idcProps(nil)})
	require.Error(t, err)
	require.Empty(t, id, "AWS assigns the ARN, so UCP finds a lost create by its name")
	require.False(t, errors.As(err, new(*native.Failure)), "AWS may have made the application, so the outcome is unknown: %v", err)
	require.Equal(t, 1, calls["CreateRedshiftIdcApplication"])

	_, err = NewRedshiftIdcApplication(&noArn{idcFake: newIdcFake(awsfake.NewCloudControl())}).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: idcProps(nil)})
	require.ErrorContains(t, err, "returned no ARN")
}

// noArn answers a create without the application.
type noArn struct {
	*idcFake
}

func (n *noArn) CreateRedshiftIdcApplication(ctx context.Context, in *redshift.CreateRedshiftIdcApplicationInput, opts ...func(*redshift.Options)) (*redshift.CreateRedshiftIdcApplicationOutput, error) {
	_, err := n.idcFake.CreateRedshiftIdcApplication(ctx, in, opts...)
	return &redshift.CreateRedshiftIdcApplicationOutput{}, err
}

// Test_RedshiftIdcApplication_Edges checks a template with more tags than AWS allows, which is never sent, and a read
// AWS answers with another application.
func Test_RedshiftIdcApplication_Edges(t *testing.T) {
	api := newIdcFake(awsfake.NewCloudControl())
	h := NewRedshiftIdcApplication(api)
	tags := []any{}
	for i := range idcMaxTags + 1 {
		tags = append(tags, map[string]any{"Key": strconv.Itoa(i), "Value": "v"})
	}
	_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: idcProps(map[string]any{"Tags": tags})})
	require.Contains(t, requireDomainFailure(t, err, native.OutcomeRejected, true), "at most 50 tags")
	require.Zero(t, api.calls["CreateRedshiftIdcApplication"])

	arn := idcCreated(t, h, idcProps(nil))
	_, err = NewRedshiftIdcApplication(&otherApplication{idcFake: api}).Read(t.Context(), native.RegionScope(domainTestRegion), arn)
	require.ErrorIs(t, err, native.ErrNotFound)
}

// otherApplication answers a read of an application with another one.
type otherApplication struct {
	*idcFake
}

func (o *otherApplication) DescribeRedshiftIdcApplications(ctx context.Context, in *redshift.DescribeRedshiftIdcApplicationsInput, opts ...func(*redshift.Options)) (*redshift.DescribeRedshiftIdcApplicationsOutput, error) {
	out, err := o.idcFake.DescribeRedshiftIdcApplications(ctx, in, opts...)
	if err == nil {
		out.RedshiftIdcApplications[0].RedshiftIdcApplicationArn = aws.String(idcArnPrefix + "other")
	}
	return out, err
}
