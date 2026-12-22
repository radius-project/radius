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

package native_test

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/aws/schemas"
	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativefake"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

func Test_NewRegistry(t *testing.T) {
	store := awsfake.NewCloudControl()
	catalog := schemas.Catalog{
		Native:      map[string]string{"AWS::DocDB::DBCluster": `{"writeOnlyProperties": ["/properties/MasterUserPassword"]}`},
		HandWritten: map[string]string{"AWS::S3::Object": `{}`},
	}

	registry, err := native.NewRegistry(catalog, nativefake.New("AWS::DocDB::DBCluster", store), nativefake.New("aws::s3::object", store))
	require.NoError(t, err)

	docdb := registry.Lookup("aws::docdb::dbcluster")
	require.NotNil(t, docdb)
	require.Equal(t, catalog.Native["AWS::DocDB::DBCluster"], docdb.Schema)
	require.False(t, docdb.HandWritten)
	require.Equal(t, []string{"MasterUserPassword"}, docdb.WriteOnly)
	require.Nil(t, docdb.NameRules)

	object := registry.Lookup("AWS::S3::Object")
	require.NotNil(t, object)
	require.Equal(t, `{}`, object.Schema)
	require.True(t, object.HandWritten)
	require.Empty(t, object.WriteOnly)

	require.Nil(t, registry.Lookup("AWS::EC2::VPC"))
	require.Nil(t, (*native.Registry)(nil).Lookup("AWS::S3::Object"))

	_, err = native.NewRegistry(catalog, nativefake.New("AWS::EC2::VPC", store))
	require.EqualError(t, err, "the native handler for the AWS type AWS::EC2::VPC has no schema in pkg/aws/schemas")

	_, err = native.NewRegistry(catalog, nativefake.New("AWS::S3::Object", store), nativefake.New("AWS::S3::OBJECT", store))
	require.EqualError(t, err, "two native handlers serve the AWS type AWS::S3::OBJECT")

	_, err = native.NewRegistry(schemas.Catalog{Native: map[string]string{"AWS::DocDB::DBCluster": "not json"}}, nativefake.New("AWS::DocDB::DBCluster", store))
	require.ErrorContains(t, err, "the schema of the AWS type AWS::DocDB::DBCluster can't be read")
}

// Test_NewRegistry_Routing checks that a handler of a type that has a CloudFormation type must say whether it keeps
// serving the type where Cloud Control can create it, and must keep a type that resets on delete.
func Test_NewRegistry_Routing(t *testing.T) {
	store := awsfake.NewCloudControl()
	handler := func(typeName string, routing native.Routing) *nativefake.Handler {
		h := nativefake.New(typeName, store)
		h.Opts.Routing = routing
		return h
	}
	reset := map[string]schemas.Metadata{"AWS::DocDB::DBCluster": {TypeName: "AWS::DocDB::DBCluster", OnDelete: schemas.OnDeleteReset}}

	for name, tc := range map[string]struct {
		catalog schemas.Catalog
		handler native.Handler
		err     string
	}{
		"undeclared": {
			catalog: schemas.Catalog{Native: map[string]string{"AWS::DocDB::DBCluster": `{}`}},
			handler: handler("AWS::DocDB::DBCluster", native.RoutingUndeclared),
			err:     "the native handler for the AWS type AWS::DocDB::DBCluster must set Options().Routing to KeepNative or SwitchToCloudControl, to say whether it keeps serving the type where Cloud Control can create it",
		},
		"keep":   {catalog: schemas.Catalog{Native: map[string]string{"AWS::DocDB::DBCluster": `{}`}}, handler: handler("AWS::DocDB::DBCluster", native.KeepNative)},
		"switch": {catalog: schemas.Catalog{Native: map[string]string{"AWS::DocDB::DBCluster": `{}`}}, handler: handler("AWS::DocDB::DBCluster", native.SwitchToCloudControl)},
		"a reset type that switches": {
			catalog: schemas.Catalog{Native: map[string]string{"AWS::DocDB::DBCluster": `{}`}, Metadata: reset},
			handler: handler("AWS::DocDB::DBCluster", native.SwitchToCloudControl),
			err:     "the native handler for the AWS type AWS::DocDB::DBCluster must set Options().Routing to KeepNative, because its type resets on delete, which Cloud Control can't do",
		},
		"a reset type that keeps": {
			catalog: schemas.Catalog{Native: map[string]string{"AWS::DocDB::DBCluster": `{}`}, Metadata: reset},
			handler: handler("AWS::DocDB::DBCluster", native.KeepNative),
		},
		"a hand-written type, which always uses its handler": {
			catalog: schemas.Catalog{HandWritten: map[string]string{"AWS::S3::Object": `{}`}},
			handler: handler("AWS::S3::Object", native.RoutingUndeclared),
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := native.NewRegistry(tc.catalog, tc.handler)
			if tc.err == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.err)
			}
		})
	}
}

func Test_NewRegistry_Metadata(t *testing.T) {
	store := awsfake.NewCloudControl()
	catalog := schemas.Catalog{
		HandWritten: map[string]string{"AWS::IAM::AccountPasswordPolicy": `{}`, "AWS::S3::Object": `{}`},
		Metadata: map[string]schemas.Metadata{
			"AWS::IAM::AccountPasswordPolicy": {TypeName: "AWS::IAM::AccountPasswordPolicy", IdentityScope: schemas.IdentityScopeAccount, OnDelete: schemas.OnDeleteReset},
		},
	}
	registry, err := native.NewRegistry(catalog, nativefake.New("AWS::IAM::AccountPasswordPolicy", store), nativefake.New("AWS::S3::Object", store))
	require.NoError(t, err)
	require.Equal(t, catalog.Metadata["AWS::IAM::AccountPasswordPolicy"], registry.Lookup("AWS::IAM::AccountPasswordPolicy").Metadata)
	require.Equal(t, schemas.Metadata{TypeName: "AWS::S3::Object", IdentityScope: schemas.IdentityScopeRegion, OnDelete: schemas.OnDeleteDelete}, registry.Lookup("AWS::S3::Object").Metadata, "a type with no metadata gets the defaults")

	_, err = native.NewRegistry(catalog, noReset{nativefake.New("AWS::IAM::AccountPasswordPolicy", store)})
	require.EqualError(t, err, "the AWS type AWS::IAM::AccountPasswordPolicy resets on delete, but its native handler has no Reset method")
}

func Test_NewRegistry_ListHandler(t *testing.T) {
	store := awsfake.NewCloudControl()
	register := func(schema string, list native.ListSupport, handWritten bool) error {
		h := nativefake.New("AWS::S3::Object", store)
		h.Opts.List = list
		catalog := schemas.Catalog{Native: map[string]string{"AWS::S3::Object": schema}}
		if handWritten {
			catalog = schemas.Catalog{HandWritten: map[string]string{"AWS::S3::Object": schema}}
		}
		_, err := native.NewRegistry(catalog, h)
		return err
	}
	withList := `{"handlers": {"list": {"permissions": ["s3:ListBucket"]}}}`

	tests := []struct {
		name        string
		schema      string
		list        native.ListSupport
		handWritten bool
		wantErr     string
	}{
		{name: "lists by region with a list handler", schema: withList, list: native.ListRegion, handWritten: true},
		{name: "lists under a parent with a list handler", schema: withList, list: native.ListParent, handWritten: true},
		{name: "can't list with no list handler", schema: `{"handlers": {}}`, list: native.ListNone, handWritten: true},
		{
			name: "can list with no list handler", schema: `{}`, list: native.ListRegion, handWritten: true,
			wantErr: "the native handler for the AWS type AWS::S3::Object: it can list, but its schema has no list handler. Add one with the AWS permissions a list needs",
		},
		{
			name: "can't list with a list handler", schema: withList, list: native.ListNone, handWritten: true,
			wantErr: "the native handler for the AWS type AWS::S3::Object: it can't list, but its schema has a list handler. Remove it from the schema",
		},
		{name: "handlers that aren't an object", schema: `{"handlers": []}`, handWritten: true, wantErr: "its schema can't be read"},
		{name: "a native schema is AWS's, so it isn't checked", schema: withList, list: native.ListNone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := register(tt.schema, tt.list, tt.handWritten)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

// noReset is a handler without a Reset method.
type noReset struct {
	native.Handler
}

// noFind is a handler without a Find method.
type noFind struct {
	native.Handler
}

func Test_NewRegistry_Recovery(t *testing.T) {
	store := awsfake.NewCloudControl()
	catalog := schemas.Catalog{Native: map[string]string{"AWS::EMR::Cluster": `{}`}}
	h := nativefake.New("AWS::EMR::Cluster", store)
	h.Opts.Recovery = native.RecoverBySearch

	_, err := native.NewRegistry(catalog, h)
	require.NoError(t, err)

	_, err = native.NewRegistry(catalog, noFind{h})
	require.EqualError(t, err, "the native handler for the AWS type AWS::EMR::Cluster finds a lost create by search, but has no Find method")
}

func Test_NewRegistry_NameRules(t *testing.T) {
	store := awsfake.NewCloudControl()
	register := func(schema string) (*native.Type, error) {
		h := nativefake.New("AWS::CodeBuild::Project", store)
		h.Opts.NameProperty = "Name"
		registry, err := native.NewRegistry(schemas.Catalog{Native: map[string]string{"AWS::CodeBuild::Project": schema}}, h)
		if err != nil {
			return nil, err
		}
		return registry.Lookup("AWS::CodeBuild::Project"), nil
	}

	t.Run("rules from the schema", func(t *testing.T) {
		project, err := register(`{"properties": {"Name": {"type": "string", "minLength": 2, "maxLength": 255, "pattern": "^[A-Za-z0-9][A-Za-z0-9\\-_]{1,254}$"}}}`)
		require.NoError(t, err)
		require.Equal(t, "Name", project.NameRules.Property)
		require.Equal(t, 2, project.NameRules.MinLength)
		require.Equal(t, 255, project.NameRules.MaxLength)
		require.NotNil(t, project.NameRules.Pattern)
	})

	tests := []struct {
		name   string
		schema string
		err    string
	}{
		{name: "invalid schema", schema: "not json", err: "the schema of the AWS type AWS::CodeBuild::Project can't be read"},
		{name: "rule of the wrong type", schema: `{"properties": {"Name": {"type": "string", "maxLength": "64"}}}`, err: "failed to read the schema"},
		{name: "not in the schema", schema: `{"properties": {}}`, err: "the name property Name is not a string property in the schema"},
		{name: "not a string", schema: `{"properties": {"Name": {"type": "integer"}}}`, err: "the name property Name is not a string property in the schema"},
		{name: "pattern Go can't read", schema: `{"properties": {"Name": {"type": "string", "pattern": "^(?!aws)"}}}`, err: "the pattern of the name property Name can't be read"},
		{name: "pattern no name fits", schema: `{"properties": {"Name": {"type": "string", "pattern": "^[A-Z]+$"}}}`, err: "which doesn't fit the rules of Name"},
		{name: "too short to stay unique", schema: `{"properties": {"Name": {"type": "string", "maxLength": 14}}}`, err: "which doesn't fit the rules of Name"},
		{name: "longer than a generated name", schema: `{"properties": {"Name": {"type": "string", "minLength": 20}}}`, err: "which doesn't fit the rules of Name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := register(tt.schema)
			require.ErrorContains(t, err, tt.err)
		})
	}
}

func Test_NameRules_Generate(t *testing.T) {
	generate := func(rules *native.NameRules, seed string) string {
		name, err := rules.Generate(seed)
		require.NoError(t, err)
		return name
	}
	rules := &native.NameRules{Property: "Name"}
	name := generate(rules, "2f1c6a9e-5b7d-4c3e-9a8f-0d1e2f3a4b5c")
	require.Regexp(t, "^radius-[0-9a-f]{12}$", name)
	require.Equal(t, name, generate(rules, "2f1c6a9e-5b7d-4c3e-9a8f-0d1e2f3a4b5c"), "the same operation always gets the same name")
	require.NotEqual(t, name, generate(rules, "7b0e3d1a-8c2f-4e6d-b5a4-3c2d1e0f9a8b"))

	rules.MaxLength = 16
	require.Equal(t, name[:16], generate(rules, "2f1c6a9e-5b7d-4c3e-9a8f-0d1e2f3a4b5c"), "a name is cut to the maximum length")

	t.Run("a name the pattern rejects", func(t *testing.T) {
		// The registry's sample names end in b and 7, so this pattern passes registration.
		rules := &native.NameRules{Property: "Name", Pattern: regexp.MustCompile("^radius-[0-9a-f]{11}[b7]$")}
		_, err := rules.Generate("2f1c6a9e-5b7d-4c3e-9a8f-0d1e2f3a4b5c")
		require.EqualError(t, err, "UCP generated the name "+name+", which doesn't fit the rules of Name. Set Name in the template.")
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.IsClientError(), "the template can set the name instead")
	})
}

func Test_Options_Timeout(t *testing.T) {
	opts := native.Options{CreateTimeout: time.Minute, DeleteTimeout: time.Second}
	require.Equal(t, time.Minute, opts.Timeout(native.OperationCreate))
	require.Equal(t, native.DefaultTimeout, opts.Timeout(native.OperationUpdate))
	require.Equal(t, time.Second, opts.Timeout(native.OperationDelete))
	require.Equal(t, native.DefaultTimeout, opts.Timeout("UNKNOWN"))
}

func Test_Failure(t *testing.T) {
	failure := &native.Failure{Message: "bad value", ClientError: true}
	require.Equal(t, "bad value", failure.Error())
	require.True(t, failure.IsClientError())
	require.Equal(t, native.OutcomeUnknown, failure.Outcome, "a failure that doesn't say keeps the pending values")
}

func Test_OtherProductError(t *testing.T) {
	err := &native.OtherProductError{Identifier: "app-docdb", Product: "aurora-postgresql"}
	require.Equal(t, `the AWS identifier "app-docdb" belongs to another product (aurora-postgresql)`, err.Error())
}

// readsOnlyScoped has ReadScoped but no DeleteScoped.
type readsOnlyScoped struct {
	native.Handler
}

func (readsOnlyScoped) ReadScoped(ctx context.Context, scope cloudresource.Scope, identifier string, managed []map[string]any) (map[string]any, error) {
	return nil, nil
}

func Test_NewRegistry_Scoped(t *testing.T) {
	store := awsfake.NewCloudControl()
	catalog := schemas.Catalog{Native: map[string]string{"AWS::IAM::UserToGroupAddition": `{}`}}
	h := nativefake.New("AWS::IAM::UserToGroupAddition", store)

	_, err := native.NewRegistry(catalog, h.Scoped("Users"))
	require.NoError(t, err)

	_, err = native.NewRegistry(catalog, readsOnlyScoped{h})
	require.EqualError(t, err, "the native handler for the AWS type AWS::IAM::UserToGroupAddition must have both ReadScoped and DeleteScoped, or neither")

	h.Opts.ReadyTimeout = time.Minute
	_, err = native.NewRegistry(catalog, h.Scoped("Users"))
	require.EqualError(t, err, "the native handler for the AWS type AWS::IAM::UserToGroupAddition reads only the members it manages, so it can't set ReadyTimeout")
	_, err = native.NewRegistry(catalog, h)
	require.NoError(t, err)
}

func Test_NewRegistry_CreateVisibility(t *testing.T) {
	catalog := schemas.Catalog{Native: map[string]string{"AWS::Test::Late": `{}`}}
	h := nativefake.New("AWS::Test::Late", awsfake.NewCloudControl())
	for _, window := range []time.Duration{0, time.Second, native.MaxCreateVisibility} {
		h.Opts.CreateVisibility = window
		_, err := native.NewRegistry(catalog, h)
		require.NoError(t, err)
	}
	for _, window := range []time.Duration{-time.Second, native.MaxCreateVisibility + time.Second} {
		h.Opts.CreateVisibility = window
		_, err := native.NewRegistry(catalog, h)
		require.EqualError(t, err, fmt.Sprintf("the native handler for the AWS type AWS::Test::Late sets CreateVisibility to %s, but it must be from 0 to 2m0s", window))
	}
}

func Test_NewRegistry_Members(t *testing.T) {
	catalog := schemas.Catalog{Native: map[string]string{"AWS::IAM::UserToGroupAddition": `{}`}}
	h := nativefake.New("AWS::IAM::UserToGroupAddition", awsfake.NewCloudControl())
	h.Opts.Members = &native.Members{Parent: "GroupName", List: "Users"}

	_, err := native.NewRegistry(catalog, h.Scoped("Users"))
	require.NoError(t, err)

	_, err = native.NewRegistry(catalog, h)
	require.EqualError(t, err, "the native handler for the AWS type AWS::IAM::UserToGroupAddition names members, so it must have ReadScoped, a parent, and a list")
}

func Test_Members(t *testing.T) {
	users := &native.Members{Parent: "GroupName", List: "Users", IgnoreCase: true}
	parent, members := users.Of("", map[string]any{"GroupName": "Admins", "Users": []any{"Ana", "bo", "ANA"}})
	require.Equal(t, "admins", parent)
	require.Equal(t, []string{"ana", "bo"}, members, "each member once, in lowercase")

	parent, _ = users.Of("Ops|radius-0123456789ab", map[string]any{"Users": []any{"ana"}})
	require.Equal(t, "ops", parent, "the identifier names the parent")

	properties := map[string]any{"GroupName": "admins", "Users": []any{"Ana", "bo"}}
	require.Equal(t, map[string]any{"GroupName": "admins", "Users": []any{"bo"}}, users.Without(properties, map[string]bool{"ana": true}))
	require.Equal(t, []any{"Ana", "bo"}, properties["Users"], "Without doesn't change its argument")

	certificates := &native.Members{Parent: "ListenerArn", List: "Certificates", Key: "CertificateArn"}
	listed := map[string]any{"ListenerArn": "arn:l", "Certificates": []any{map[string]any{"CertificateArn": "arn:A"}, map[string]any{"CertificateArn": "arn:b"}}}
	parent, members = certificates.Of("", listed)
	require.Equal(t, "arn:l", parent)
	require.Equal(t, []string{"arn:A", "arn:b"}, members, "ARNs keep their case")
	require.Equal(t, []any{map[string]any{"CertificateArn": "arn:b"}}, certificates.Without(listed, map[string]bool{"arn:A": true})["Certificates"])
	require.Equal(t, listed, certificates.Without(listed, map[string]bool{"arn:a": true}))
}

// Test_Members_Owned checks the members a failed update owns: those owned before, without the ones removed, and with
// the ones added that no set lists yet, once each.
func Test_Members_Owned(t *testing.T) {
	users := &native.Members{Parent: "GroupName", List: "Users", IgnoreCase: true}
	owned := []map[string]any{{"GroupName": "admins", "Users": []any{"ana", "bo"}}}
	require.Equal(t, []map[string]any{{"GroupName": "admins", "Users": []any{"bo"}}, {"GroupName": "admins", "Users": []any{"cy"}}},
		users.Owned(owned, "admins", []any{"ANA"}, []any{"BO", "cy", "CY", ""}),
		"a removed member is dropped from every set, and an added one already owned, listed twice, or empty is left out, ignoring case")
	require.Equal(t, []any{"ana", "bo"}, owned[0]["Users"], "Owned doesn't change its argument")

	credentials := &native.Members{Parent: "VoiceConnectorId", List: "Credentials", Key: "Username"}
	require.Equal(t, []map[string]any{{"VoiceConnectorId": "vc", "Credentials": []any{map[string]any{"Username": "bo"}}}},
		credentials.Owned(nil, "vc", nil, []any{map[string]any{"Username": "bo", "Password": "secret-b"}}),
		"an item keeps only the field that names the member, never a password")
}

func Test_GenerateName(t *testing.T) {
	name := native.GenerateName("token")
	require.Regexp(t, `^radius-[0-9a-f]{12}$`, name)
	require.Equal(t, name, native.GenerateName("token"))
	require.NotEqual(t, name, native.GenerateName("other"))
}

func Test_Type_WithName(t *testing.T) {
	catalog := schemas.Catalog{Native: map[string]string{"AWS::Test::Named": `{"properties": {"Name": {"type": "string", "maxLength": 64}}}`}}
	h := nativefake.New("AWS::Test::Named", awsfake.NewCloudControl())
	h.Opts.NameProperty = "Name"
	registry, err := native.NewRegistry(catalog, h)
	require.NoError(t, err)
	named := registry.Lookup("AWS::Test::Named")

	properties := map[string]any{"Size": 1}
	out, err := named.WithName(properties, "token")
	require.NoError(t, err)
	require.Equal(t, native.GenerateName("token"), out["Name"], "the name comes from the client token")
	require.NotContains(t, properties, "Name", "the template's properties are not changed")

	out, err = named.WithName(nil, "token")
	require.NoError(t, err)
	require.Equal(t, map[string]any{"Name": native.GenerateName("token")}, out)

	out, err = named.WithName(map[string]any{"Name": "mine"}, "token")
	require.NoError(t, err)
	require.Equal(t, "mine", out["Name"])

	named.NameRules.MinLength = 100
	_, err = named.WithName(properties, "token")
	require.ErrorContains(t, err, "doesn't fit the rules of Name")

	plain := &native.Type{Handler: h}
	out, err = plain.WithName(properties, "token")
	require.NoError(t, err)
	require.Equal(t, properties, out)
}

func Test_Type_StartDelete(t *testing.T) {
	store := awsfake.NewCloudControl()
	store.Identifiers["AWS::Test::Thing"] = "Name"
	deploy := func(h *nativefake.Handler) {
		store.Put("AWS::Test::Thing", "thing-1", map[string]any{"Name": "thing-1", "Users": []any{"ana"}})
		h.Calls()
	}
	h := nativefake.New("AWS::Test::Thing", store)
	h.ResetTo = map[string]any{"Name": "thing-1"}

	cases := map[string]struct {
		t      *native.Type
		token  string
		method string
		copies int
	}{
		"delete":        {t: &native.Type{Handler: h}, method: "Delete"},
		"reset":         {t: &native.Type{Handler: h, Metadata: schemas.Metadata{OnDelete: schemas.OnDeleteReset}}, method: "Reset"},
		"delete token":  {t: &native.Type{Handler: h.DeleteTokens()}, token: "final-1", method: "Delete", copies: 1},
		"no token yet":  {t: &native.Type{Handler: h.DeleteTokens()}, method: "Delete"},
		"scoped delete": {t: &native.Type{Handler: h.Scoped("Users")}, token: "final-1", method: "Delete"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			deploy(h)
			before := h.Copies()
			require.NoError(t, tc.t.StartDelete(t.Context(), native.RegionScope("us-west-2"), "thing-1", []map[string]any{{"Users": []any{"ana"}}}, tc.token))
			calls := h.Calls()
			require.Len(t, calls, 1)
			require.Equal(t, tc.method, calls[0].Method)
			require.Equal(t, tc.copies, h.Copies()-before)
		})
	}
}

func Test_NotReady(t *testing.T) {
	var err error = &native.NotReady{Reason: `the DB instance "cdb1" is backing-up`}
	require.EqualError(t, err, `the DB instance "cdb1" is backing-up`)
}

// Test_MarkWriteOnly checks that a NotReady wrapped in another error is marked as a call that sends a write-only value,
// and that any other error, or none, comes back as it was.
func Test_MarkWriteOnly(t *testing.T) {
	notReady := &native.NotReady{Reason: "busy"}
	err := cloudresource.MarkWriteOnly(fmt.Errorf("update: %w", notReady))
	require.ErrorIs(t, err, notReady)
	require.True(t, notReady.WriteOnly)

	other := errors.New("throttled")
	require.Equal(t, other, cloudresource.MarkWriteOnly(other))
	require.NoError(t, cloudresource.MarkWriteOnly(nil))
}

func Test_ErrNotFound(t *testing.T) {
	err := fmt.Errorf("%w: gone", native.ErrNotFound)
	require.ErrorIs(t, err, native.ErrNotFound)
	require.ErrorIs(t, err, cloudresource.ErrNotFound)
	require.Equal(t, "the AWS resource does not exist: gone", err.Error())
}

func Test_ScopeOf(t *testing.T) {
	id := resources.MustParse("/planes/aws/aws/accounts/123456789012/regions/us-west-2/providers/AWS.S3/Bucket/b1")
	scope := native.ScopeOf(id)
	require.Equal(t, "/planes/aws/aws/accounts/123456789012/regions/us-west-2", scope.String())
	require.Equal(t, id.FindScope("regions"), native.Region(scope))
	require.Equal(t, "us-east-1", native.CreateRequest{Scope: native.RegionScope("us-east-1")}.Region())
	require.Empty(t, native.Region(native.ScopeOf(resources.MustParse("/planes/aws/aws/accounts/123456789012"))))
}
