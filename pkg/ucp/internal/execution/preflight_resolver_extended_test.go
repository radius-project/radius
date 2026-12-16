// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/corerp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	"github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"

	pt "github.com/radius-project/radius/pkg/ucp/internal/execution/preflight/preflighttest"
	"github.com/stretchr/testify/require"
)

// converterRetainsCloud reports whether the resource provider's own decoder
// and converter for typ keep an Azure or AWS declaration from body, which is
// what the provider would save. A body the converter refuses saves nothing.
func converterRetainsCloud(t *testing.T, typ, body string) bool {
	t.Helper()
	switch typ {
	case "Applications.Core/environments":
		var env v20231001preview.EnvironmentResource
		require.NoError(t, json.Unmarshal([]byte(body), &env), body)
		if env.Properties == nil {
			return false
		}
		converted, err := env.ConvertTo()
		if err != nil {
			return false
		}
		p := converted.(*datamodel.Environment).Properties.Providers
		return p.Azure.Scope != "" || p.AWS.Scope != ""
	case "Radius.Core/environments":
		var env v20250801preview.EnvironmentResource
		require.NoError(t, json.Unmarshal([]byte(body), &env), body)
		if env.Properties == nil {
			return false
		}
		converted, err := env.ConvertTo()
		if err != nil {
			return false
		}
		p := converted.(*datamodel.Environment_v20250801preview).Properties.Providers
		return p != nil && (p.Azure != nil || p.AWS != nil)
	}
	t.Fatalf("no converter for %s", typ)
	return false
}

// The resource providers decode an environment's controls by exact member
// name, so where a body spells properties, providers or a cloud with case
// variants, the one they keep may be any of them. A callback requires
// credential use whenever a provider's converter would keep a cloud
// declaration, whatever the member order, and the decision never depends on
// map iteration: every spelling of each control is inspected and any cloud
// declaration requires the check. Case variants alone, and in unrelated
// dictionaries, do not.
func TestCallbackCloudProvidersAgreeWithConverters(t *testing.T) {
	t.Parallel()
	r := pfResolver(t, pfEngine(t, pfOperations, nil), time.Now())
	object := func(members ...string) string { return "{" + strings.Join(members, ",") + "}" }
	member := func(name, value string) string { return `"` + name + `":` + value }
	for typ, tc := range map[string]struct {
		base       []string
		clean      string
		azure, aws string
	}{
		"Applications.Core/environments": {
			base:  []string{member("compute", `{"kind":"kubernetes","namespace":"default"}`)},
			clean: `{}`,
			azure: `{"scope":"/subscriptions/sub/resourceGroups/rg"}`,
			aws:   `{"scope":"/planes/aws/aws/accounts/123456789012/regions/us-west-2"}`,
		},
		"Radius.Core/environments": {
			clean: `{"kubernetes":{"namespace":"default"}}`,
			azure: `{"subscriptionId":"sub","resourceGroupName":"rg"}`,
			aws:   `{"accountId":"123456789012","region":"us-west-2"}`,
		},
	} {
		target := authorityScope + "/providers/" + typ + "/env"
		props := func(providers ...string) string { return object(append(slices.Clone(tc.base), providers...)...) }
		cloud := object(member("azure", tc.azure))
		// Each place puts the members of a case where its spellings compete:
		// the document, properties, providers or an unrelated dictionary.
		document := func(members ...string) string { return object(members...) }
		properties := func(members ...string) string { return object(member("properties", props(members...))) }
		providers := func(members ...string) string {
			return object(member("properties", props(member("providers", object(members...)))))
		}
		tags := func(members ...string) string {
			return object(member("tags", object(members...)), member("properties", props(member("providers", tc.clean))))
		}
		// retained is what the provider's converter keeps, verified on its
		// own before checked, which is UCP's decision.
		cases := map[string]struct {
			place             func(...string) string
			members           []string
			retained, checked bool
			// ambiguous bodies spell one reference member twice; UCP
			// rejects them rather than guess which one the provider keeps.
			ambiguous bool
		}{
			"no cloud":                {place: properties, members: []string{member("providers", tc.clean)}},
			"unrelated variants":      {place: tags, members: []string{member("team", `"a"`), member("Team", `"b"`)}},
			"clean properties alias":  {place: document, members: []string{member("Properties", props(member("providers", tc.clean))), member("properties", props(member("providers", tc.clean)))}},
			"clean providers alias":   {place: properties, members: []string{member("Providers", tc.clean), member("providers", tc.clean)}, ambiguous: true},
			"azure":                   {place: properties, members: []string{member("providers", cloud)}, retained: true, checked: true},
			"aws":                     {place: properties, members: []string{member("providers", object(member("aws", tc.aws)))}, retained: true, checked: true},
			"other casing":            {place: document, members: []string{member("PROPERTIES", props(member("Providers", object(member("AWS", tc.aws)))))}, checked: true},
			"properties alias":        {place: document, members: []string{member("Properties", props(member("providers", tc.clean))), member("properties", props(member("providers", cloud)))}, retained: true, checked: true},
			"properties variant only": {place: document, members: []string{member("Properties", props(member("providers", cloud))), member("properties", props(member("providers", tc.clean)))}, checked: true},
			"providers alias":         {place: properties, members: []string{member("Providers", tc.clean), member("providers", cloud)}, retained: true, checked: true, ambiguous: true},
			"providers variant only":  {place: properties, members: []string{member("Providers", cloud), member("providers", tc.clean)}, checked: true, ambiguous: true},
			"cloud alias":             {place: providers, members: []string{member("AZURE", `{}`), member("azure", tc.azure)}, retained: true, checked: true, ambiguous: true},
		}
		for name, c := range cases {
			bodies := []string{c.place(c.members...)}
			if len(c.members) > 1 {
				reversed := slices.Clone(c.members)
				slices.Reverse(reversed)
				bodies = append(bodies, c.place(reversed...))
				require.NotEqual(t, bodies[0], bodies[1], "%s %s: both member orders", typ, name)
			}
			for _, body := range bodies {
				label := fmt.Sprintf("%s %s: %s", typ, name, body)
				require.Equal(t, c.retained, converterRetainsCloud(t, typ, body), "the converter's cloud declaration: %s", label)
				// Go randomizes map iteration, so a decision that depended
				// on it would differ across these attempts.
				for range 64 {
					req := httptest.NewRequest(http.MethodPut, "http://applications-rp"+target+"?api-version="+testAPIVersion, strings.NewReader(body))
					_, extra, err := r.Callback(t.Context(), CallbackWork{Record: pinnedRecord(http.MethodPut, target, body), Anchor: &model.Operation{RecordID: "record"}, Request: req})
					if c.ambiguous {
						require.ErrorContains(t, err, "ambiguous field", label)
						continue
					}
					require.NoError(t, err, label)
					require.Equal(t, c.checked, hasCredentialCheck(extra), label)
				}
			}
		}
	}
}

// TestPreflightResolverDeploymentEngineCloudResponses serves the request and
// response pairs deployment engine #746 (b5e2f33a) returned for cloud
// deployments. Shared request defaults are factored losslessly; captured
// responses are unchanged. The engine's fixtures deploy no application, so
// each response gains the environment and application writes a Radius
// deployment carries; the environment write declares the clouds the records'
// routes may use.
func TestPreflightResolverDeploymentEngineCloudResponses(t *testing.T) {
	t.Parallel()
	var vectors struct {
		RequestDefaults json.RawMessage `json:"requestDefaults"`
		Cases           []struct {
			Name     string          `json:"name"`
			Request  json.RawMessage `json:"request"`
			Response json.RawMessage `json:"response"`
		} `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(must(os.ReadFile("preflight/testdata/de_cloud_vectors.json")), &vectors))
	const (
		scope       = "/planes/radius/local/resourceGroups/rg"
		deployment  = scope + "/providers/Microsoft.Resources/deployments/d"
		application = scope + "/providers/Applications.Core/applications/app"
		environment = scope + "/providers/Applications.Core/environments/dev"
		aws         = "/planes/aws/aws/accounts/111111111111/regions/us-west-2"
		azure       = "/subscriptions/11111111-1111-1111-1111-111111111111/resourceGroups/golden"
		storage     = "/planes/azure/azure" + azure + "/providers/Microsoft.Storage/storageAccounts/"
	)
	envBody := `{"properties":{"providers":{"aws":{"scope":"` + aws + `"},"azure":{"scope":"` + azure + `"}}}}`
	withApplication := func(t *testing.T, response json.RawMessage) string {
		decoder := json.NewDecoder(strings.NewReader(string(response)))
		decoder.UseNumber()
		var doc map[string]any
		require.NoError(t, decoder.Decode(&doc))
		env := pt.Op(preflight.KindWrite, environment).WithBody(envBody)
		app := pt.Op(preflight.KindWrite, application)
		app.References = []pt.Reference{pt.Prop("properties.environment", environment)}
		app = app.WithBody(`{"properties":{"environment":"` + environment + `"}}`)
		var added []any
		require.NoError(t, json.Unmarshal(must(json.Marshal([]pt.Operation{env, app})), &added))
		deployment := doc["deployment"].(map[string]any)
		deployment["operations"] = append(deployment["operations"].([]any), added...)
		doc["expansionDigest"] = must(preflight.Digest(must(json.Marshal(deployment))))
		return string(must(json.Marshal(doc)))
	}
	expand := func(t *testing.T, request json.RawMessage, response string) (DeploymentPlan, error) {
		server := pt.NewServer(t, func(w http.ResponseWriter, _ pt.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write([]byte(response))
		})
		req := httptest.NewRequest(http.MethodPut, deployment+"?api-version=2020-10-01", strings.NewReader(string(request)))
		input, err := preflight.ParseInput(request)
		require.NoError(t, err)
		plan, err := pfResolver(t, server, time.Now()).WithAzureMetadata(azureLookup{}).Expand(allowAzureLookup(t.Context()), req)
		if input.Azure != nil && len(server.Requests()) == 1 {
			// The engine's ARM cases are scoped to a resource group; UCP sends
			// its metadata with the preflight.
			require.Len(t, server.Requests()[0].AzureMetadata, 1)
		}
		return plan, err
	}
	lookup := func(collection string) Route {
		return Route{Method: http.MethodPost, Path: aws + "/providers/" + collection + "/:get"}
	}
	seen := map[string]bool{}
	for _, c := range vectors.Cases {
		seen[c.Name] = true
		t.Run(c.Name, func(t *testing.T) {
			t.Parallel()
			request := vectorRequest(t, vectors.RequestDefaults, c.Request)
			if c.Name == "arm-read-write-action" {
				_, err := expand(t, request, string(c.Response))
				var incomplete *PreflightIncompleteError
				require.ErrorAs(t, err, &incomplete, "the engine could not complete the write bodies")
				return
			}
			if c.Name == "nested-child-write" {
				plan, err := expand(t, request, string(c.Response))
				require.NoError(t, err)
				require.Equal(t, scope+"/providers/Applications.Core/applications/nestedapp", plan.Bounds.Application)
				require.Equal(t, scope+"/providers/Applications.Core/environments/green", plan.Bounds.Environment)
				require.Nil(t, plan.EnvironmentScope, "the existing environment declares the clouds cloud routes may use")
				require.Contains(t, plan.Requests, Route{Method: http.MethodPut, Path: scope + "/providers/Applications.Core/applications/nestedapp"})
				return
			}
			noApplication, err := expand(t, request, string(c.Response))
			require.NoError(t, err, "an expansion with no application is an environment-only deployment")
			require.Empty(t, noApplication.Bounds.Applications)

			plan, err := expand(t, request, withApplication(t, c.Response))
			require.NoError(t, err)
			require.Equal(t, application, plan.Bounds.Application)
			require.Equal(t, environment, plan.Bounds.Environment)
			require.Equal(t, &CloudScope{AWS: strings.ToLower(aws), Azure: strings.ToLower("/planes/azure/azure" + azure)}, plan.EnvironmentScope)
			bodies := map[Route]bool{}
			for _, b := range plan.Bodies {
				bodies[Route{Method: b.Method, Path: b.Target}] = true
			}
			switch c.Name {
			case "aws-identifier", "aws-properties":
				route := lookup(map[string]string{"aws-identifier": "AWS.EC2/VPC", "aws-properties": "AWS.Kinesis/Stream"}[c.Name])
				require.Contains(t, plan.Reads, route, "a read by identifier is a planned read")
				require.NotContains(t, plan.Requests, route, "a read creates no operation")
				require.True(t, bodies[route], "the read pins its lookup body")
			case "aws-alias-get":
				route := Route{Method: http.MethodGet, Path: aws + "/providers/AWS.EC2/VPC/shared-vpc"}
				require.Contains(t, plan.Reads, route)
				require.False(t, bodies[route])
			case "arm-public-write":
				for _, name := range []string{"semantic0", "semantic1"} {
					route := Route{Method: http.MethodPut, Path: storage + name}
					require.Contains(t, plan.Requests, route, "an ARM ID routes through the Azure plane")
					require.True(t, bodies[route])
				}
			case "nested":
				require.Contains(t, plan.Requests, Route{Method: http.MethodPut, Path: scope + "/providers/Microsoft.Resources/deployments/nested-output-child"})
			default:
				t.Fatalf("unexpected vector %q", c.Name)
			}
		})
	}
	require.Len(t, seen, 7)
}

// A Radius resource may reference a cloud resource the environment's
// credential reaches: the reference is a dependency read on a cloud the
// environment declares, never a write. A cloud resource cannot carry
// a Radius reference, and a reference to a resource found by identifier needs
// the lookup that finds it.
func TestPreflightResolverCloudReferences(t *testing.T) {
	t.Parallel()
	const (
		bucket  = cloudAWSScope + "/providers/AWS.S3/Bucket/b1"
		buckets = cloudAWSScope + "/providers/AWS.S3/Bucket"
	)
	expand := func(t *testing.T, ops func() []pt.Operation) (DeploymentPlan, error) {
		return pfResolver(t, pfEngine(t, ops, nil), time.Now()).Expand(t.Context(), pfRequest(pfBody("s1")))
	}

	t.Run("radius to cloud", func(t *testing.T) {
		t.Parallel()
		plan, err := expand(t, func() []pt.Operation {
			ops := pfLegacyOperations()
			ops[0].References = append(ops[0].References, pt.Prop("properties.bucket", bucket))
			return ops
		})
		require.NoError(t, err)
		require.Contains(t, plan.Reads, Route{Method: http.MethodGet, Path: bucket})
		require.NotContains(t, plan.Requests, Route{Method: http.MethodGet, Path: bucket})
		require.Contains(t, plan.Bounds.PropertyReferences, model.PropertyReference{Source: pfContainer, Path: "properties.bucket", Target: bucket})
	})

	t.Run("cloud to radius", func(t *testing.T) {
		t.Parallel()
		_, err := expand(t, func() []pt.Operation {
			write := pt.Op(preflight.KindWrite, bucket)
			write.References = []pt.Reference{pt.Prop("properties.tag", pfEnvironment)}
			return append(pfLegacyOperations(), write)
		})
		require.ErrorIs(t, err, ErrUnboundPropertyWrite)
	})

	t.Run("collection read without its lookup", func(t *testing.T) {
		t.Parallel()
		_, err := expand(t, func() []pt.Operation {
			ops := pfLegacyOperations()
			ops[0].References = append(ops[0].References, pt.Ref(preflight.ReferenceRead, buckets))
			return ops
		})
		require.Error(t, err)
	})

	t.Run("collection read with its lookup", func(t *testing.T) {
		t.Parallel()
		plan, err := expand(t, func() []pt.Operation {
			ops := pfLegacyOperations()
			ops[0].References = append(ops[0].References, pt.Ref(preflight.ReferenceRead, buckets))
			read := pt.Op(preflight.KindRead, buckets).WithBody(`{"BucketName":"b1"}`)
			read.Method = str(http.MethodPost)
			return append(ops, read)
		})
		require.NoError(t, err)
		require.Contains(t, plan.Reads, Route{Method: http.MethodPost, Path: buckets + "/:get"})
		for _, route := range plan.Reads {
			require.NotEqual(t, buckets, route.Path, "a collection reference grants no collection read")
		}
	})
}

// The resolver plans a reference to a cloud resource as a dependency read; the
// authority requires the environment to declare that cloud, wherever the
// resource is.
func TestPreflightAuthorityCloudReferenceScope(t *testing.T) {
	ops := func() []pt.Operation {
		ops := pfLegacyOperations()
		ops[0].References = append(ops[0].References, pt.Prop("properties.bucket", cloudAWSScope+"/providers/AWS.S3/Bucket/b1"))
		return ops
	}
	for name, tc := range map[string]struct {
		scope CloudScope
		code  string
	}{
		"inside":       {scope: CloudScope{AWS: strings.ToLower(cloudAWSScope)}},
		"other region": {scope: CloudScope{AWS: "/planes/aws/aws/accounts/123456789012/regions/us-west-2"}},
		"no aws":       {scope: CloudScope{Azure: strings.ToLower(cloudAzureScope)}, code: v1.CodeGrantScopeExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			a.options.Work = pfResolver(t, pfEngine(t, ops, nil), *f.now)
			a.options.Environments = &fakeEnvironments{scope: tc.scope, applicationEnvironment: pfEnvironment}
			record, err := a.Issue(t.Context(), pfRequest(pfBody("s1")))
			if tc.code != "" {
				requireAuthorityCode(t, err, tc.code)
				return
			}
			require.NoError(t, err)
			require.Contains(t, record.Approval.Bounds, model.ActionTarget{
				Action: "aws.s3/bucket/read", Target: strings.ToLower(cloudAWSScope + "/providers/AWS.S3/Bucket/b1"),
			})
		})
	}
}

// A body value may also combine literal text with outputs, and read the
// response of a list action: a list* action of a Radius resource, or
// listOutputsWithSecureValues of a nested deployment at the same level. The
// action must be in the plan and a dependency of the consumer.
func TestPreflightResolverExpandCombinedAndSecretSlots(t *testing.T) {
	t.Parallel()
	listOp := func(id, name string) pt.Operation {
		op := pt.Op(preflight.KindAction, id)
		op.ActionName = str(name)
		return op
	}
	type fixture struct {
		web                   pt.Operation
		db, list, inner, outs pt.Operation
	}
	build := func() fixture {
		f := fixture{db: pt.Op(preflight.KindWrite, pfDatabase), list: listOp(pfDatabase, "listSecrets"),
			inner: pt.Op(preflight.KindNestedDeployment, pfNested).WithBody(nestedBody), outs: listOp(pfNested, "listOutputsWithSecureValues")}
		f.web = pt.Op(preflight.KindWrite, pfContainer).WithBody(`{"properties":{"image":"x","conn":{"$runtime":true},"cred":{"$runtime":true}}}`)
		f.web.Body.RuntimeSlots = []pt.RuntimeSlot{
			{Path: "/properties/conn", Render: model.RenderFormat, Parts: []pt.SlotPart{
				{Text: "Server="}, {Source: f.db.OperationID, Output: "/properties/host"},
				{Text: ";Password="}, {Source: f.list.OperationID, Output: "/password"},
			}},
			{Path: "/properties/cred", Source: f.outs.OperationID, Output: "/credential"},
		}
		f.web.DependsOn = []string{f.db.OperationID, f.list.OperationID, f.outs.OperationID}
		return f
	}
	expand := func(t *testing.T, change func(*fixture) []pt.Operation) (DeploymentPlan, error) {
		ops := func() []pt.Operation {
			f := build()
			app := pt.Op(preflight.KindWrite, pfApplication)
			app.References = []pt.Reference{pt.Ref(preflight.ReferenceRead, pfEnvironment)}
			f.web.References = []pt.Reference{pt.Ref(preflight.ReferenceDependency, pfApplication)}
			if change != nil {
				return append(change(&f), app)
			}
			return []pt.Operation{f.db, f.list, f.inner, f.outs, f.web, app}
		}
		return pfResolver(t, pfEngine(t, ops, nil), time.Now()).Expand(t.Context(), pfRequest(pfBody("s1")))
	}

	plan, err := expand(t, nil)
	require.NoError(t, err)
	i := slices.IndexFunc(plan.Bodies, func(b model.ApprovedBody) bool { return b.Target == pfContainer })
	require.GreaterOrEqual(t, i, 0)
	require.Equal(t, []model.BodySlot{
		{Path: "/properties/conn", Render: model.RenderFormat, Parts: []model.SlotPart{
			{Text: "Server="}, {Source: pfDatabase, Output: "/properties/host"},
			{Text: ";Password="}, {Source: pfDatabase, Action: "listSecrets", Output: "/password"},
		}},
		{Path: "/properties/cred", Source: pfNested, Action: "listOutputsWithSecureValues", Output: "/credential"},
	}, plan.Bodies[i].Slots)
	require.Contains(t, plan.Requests, Route{Method: http.MethodPost, Path: pfDatabase + "/listSecrets"})

	without := func(remove ...string) func(*fixture) []pt.Operation {
		return func(f *fixture) []pt.Operation {
			f.web.DependsOn = slices.DeleteFunc(f.web.DependsOn, func(id string) bool { return slices.Contains(remove, id) })
			return []pt.Operation{f.db, f.list, f.inner, f.outs, f.web}
		}
	}
	for name, change := range map[string]func(*fixture) []pt.Operation{
		"list action not a dependency": func(f *fixture) []pt.Operation { return without(f.list.OperationID)(f) },
		"secure outputs not a dependency": func(f *fixture) []pt.Operation {
			return without(f.outs.OperationID)(f)
		},
		"secure outputs without the nested deployment": func(f *fixture) []pt.Operation {
			return []pt.Operation{f.db, f.list, f.outs, f.web}
		},
		"other action": func(f *fixture) []pt.Operation {
			f.list.ActionName = str("rotateKeys")
			return []pt.Operation{f.db, f.list, f.inner, f.outs, f.web}
		},
		"listOutputsWithSecureValues of a Radius resource": func(f *fixture) []pt.Operation {
			f.list.ActionName = str("listOutputsWithSecureValues")
			return []pt.Operation{f.db, f.list, f.inner, f.outs, f.web}
		},
	} {
		_, err := expand(t, change)
		require.ErrorIs(t, err, ErrRuntimeSlot, name)
	}
}
