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

package opensearch

import (
	"context"
	"errors"
	"maps"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/opensearch"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

func readFile(t *testing.T, file string) string {
	b, err := os.ReadFile("../../../../../aws/schemas/handwritten/" + file)
	require.NoError(t, err)
	return string(b)
}

func with(properties map[string]any, changes map[string]any) map[string]any {
	out := maps.Clone(properties)
	maps.Copy(out, changes)
	return out
}

func list(values ...string) []any {
	return anyList(values)
}

// endpointTemplate returns a template for an endpoint to the domain logs in the subnets, with the security groups
// when there are any.
func endpointTemplate(subnets []any, groups []any) map[string]any {
	options := map[string]any{"SubnetIds": subnets}
	if groups != nil {
		options["SecurityGroupIds"] = groups
	}
	return map[string]any{"DomainArn": domainArn("logs"), "VpcOptions": options}
}

func Test_Suite_VpcEndpoint(t *testing.T) {
	properties := endpointTemplate(list("subnet-a", "subnet-b"), list("sg-web", "sg-db"))
	nativetest.Run(t, nativetest.Suite{
		TypeName:    vpcEndpointType,
		Schema:      readFile(t, "aws-opensearchservice-vpcendpoint.json"),
		Metadata:    readFile(t, "aws-opensearchservice-vpcendpoint.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			api := newFakeAPI(store)
			return endpointHandler(api, api)
		},
		IdentifierProperty: "VpcEndpointId",
		Properties:         properties,
		Changed:            endpointTemplate(list("subnet-b"), list("sg-web")),
		CreateOnlyChange:   with(properties, map[string]any{"DomainArn": domainArn("metrics")}),
		OtherForm: map[string]any{
			"VpcOptions": map[string]any{"SubnetIds": list("subnet-b", "subnet-a"), "SecurityGroupIds": list("sg-db", "sg-web")},
		},
		API: endpointAPI,
	})
}

func Test_Suite_VpcEndpointAccess(t *testing.T) {
	properties := map[string]any{"DomainName": "logs", "Account": otherAccount}
	nativetest.Run(t, nativetest.Suite{
		TypeName:    vpcEndpointAccessType,
		Schema:      readFile(t, "aws-opensearchservice-vpcendpointaccess.json"),
		Metadata:    readFile(t, "aws-opensearchservice-vpcendpointaccess.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			return accessHandler(newFakeAPI(store))
		},
		Properties: properties,
		Identifier: "logs|" + otherAccount,
		// Every property is create-only, so a deploy of the same template is the only update.
		Changed:          properties,
		CreateOnlyChange: with(properties, map[string]any{"Account": "333333333333"}),
		Invalid: []map[string]any{
			with(properties, map[string]any{"Service": "application.opensearchservice.amazonaws.com"}),
			with(properties, map[string]any{"DomainName": "Logs"}),
			with(properties, map[string]any{"Account": "acct-1"}),
			with(properties, map[string]any{"ServiceOptions": map[string]any{"SupportedRegions": list("us-east-1")}}),
			{"DomainName": "logs", "Service": "es.amazonaws.com"},
		},
		IdentifierProperties: func(identifier string) map[string]any {
			id, err := parseAccessID(identifier)
			require.NoError(t, err)
			return map[string]any{"DomainName": id.domain, "Account": id.principal}
		},
		API: accessAPI,
	})
}

// Test_Suite_VpcEndpointAccessService runs the suite for a service principal whose template sets ServiceOptions with
// no Regions, which must redeploy with no change, and takes the resource for `existing` by the schema's primary
// identifier, DomainName and Principal.
func Test_Suite_VpcEndpointAccessService(t *testing.T) {
	properties := map[string]any{"DomainName": "logs", "Service": service, "ServiceOptions": map[string]any{"SupportedRegions": []any{}}}
	nativetest.Run(t, nativetest.Suite{
		TypeName:    vpcEndpointAccessType,
		Schema:      readFile(t, "aws-opensearchservice-vpcendpointaccess.json"),
		Metadata:    readFile(t, "aws-opensearchservice-vpcendpointaccess.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			return accessHandler(newFakeAPI(store))
		},
		Properties:       properties,
		Identifier:       "logs|" + service,
		Changed:          properties,
		CreateOnlyChange: with(properties, map[string]any{"ServiceOptions": map[string]any{"SupportedRegions": list("us-east-1")}}),
		IdentifierProperties: func(identifier string) map[string]any {
			id, err := parseAccessID(identifier)
			require.NoError(t, err)
			return map[string]any{"DomainName": id.domain, "Principal": id.principal}
		},
		API: accessAPI,
	})
}

func Test_InRegion(t *testing.T) {
	opts := opensearch.Options{}
	inRegion("eu-west-2")(&opts)
	require.Equal(t, "eu-west-2", opts.Region)
}

// Test_Suite_Lag runs the suites with a fake that doesn't show a new endpoint or authorization to its first reads,
// so a create, and a DELETE or deploy after a lost create, must wait for AWS to show it.
func Test_Suite_Lag(t *testing.T) {
	endpoint := endpointTemplate(list("subnet-a", "subnet-b"), list("sg-web", "sg-db"))
	t.Run("VpcEndpoint", func(t *testing.T) {
		nativetest.Run(t, nativetest.Suite{
			TypeName:    vpcEndpointType,
			Schema:      readFile(t, "aws-opensearchservice-vpcendpoint.json"),
			Metadata:    readFile(t, "aws-opensearchservice-vpcendpoint.metadata.json"),
			HandWritten: true,
			NewHandler: func(store *awsfake.CloudControl) native.Handler {
				api := newFakeAPI(store)
				api.lag = 3
				return endpointHandler(api, api)
			},
			IdentifierProperty: "VpcEndpointId",
			Properties:         endpoint,
			Changed:            endpointTemplate(list("subnet-b"), list("sg-web")),
			CreateOnlyChange:   with(endpoint, map[string]any{"DomainArn": domainArn("metrics")}),
			API:                endpointAPI,
		})
	})
	access := map[string]any{"DomainName": "logs", "Account": otherAccount}
	t.Run("VpcEndpointAccess", func(t *testing.T) {
		nativetest.Run(t, nativetest.Suite{
			TypeName:    vpcEndpointAccessType,
			Schema:      readFile(t, "aws-opensearchservice-vpcendpointaccess.json"),
			Metadata:    readFile(t, "aws-opensearchservice-vpcendpointaccess.metadata.json"),
			HandWritten: true,
			NewHandler: func(store *awsfake.CloudControl) native.Handler {
				api := newFakeAPI(store)
				api.lag = 3
				return accessHandler(api)
			},
			Properties:       access,
			Identifier:       "logs|" + otherAccount,
			Changed:          access,
			CreateOnlyChange: with(access, map[string]any{"Account": "333333333333"}),
			IdentifierProperties: func(identifier string) map[string]any {
				id, err := parseAccessID(identifier)
				require.NoError(t, err)
				return map[string]any{"DomainName": id.domain, "Account": id.principal}
			},
			API: accessAPI,
		})
	})
}

// noWait is a pause that doesn't wait.
func noWait(context.Context, time.Duration) {}

// endpointHandler and accessHandler return the handlers with a pause that doesn't wait.
func endpointHandler(api API, ec2 EC2API) *VpcEndpoint {
	h := NewVpcEndpoint(api, ec2)
	h.wait = noWait
	return h
}

func accessHandler(api API) *VpcEndpointAccess {
	h := NewVpcEndpointAccess(api)
	h.wait = noWait
	return h
}

// Test_CreateProgress checks that a create's Progress reads up to createReads times while AWS doesn't show the
// resource, then reports it not found, that another error ends it at once, and that a canceled context stops it
// before the next read.
func Test_CreateProgress(t *testing.T) {
	reads := 0
	notFound := func(context.Context) (native.Progress, error) {
		reads++
		return native.Progress{}, native.ErrNotFound
	}
	_, err := createProgress(t.Context(), noWait, notFound)
	require.ErrorIs(t, err, native.ErrNotFound)
	require.Equal(t, createReads, reads)

	reads = 0
	shows := func(context.Context) (native.Progress, error) {
		if reads++; reads < 4 {
			return native.Progress{}, native.ErrNotFound
		}
		return native.Progress{Done: true}, nil
	}
	p, err := createProgress(t.Context(), noWait, shows)
	require.NoError(t, err)
	require.True(t, p.Done)
	require.Equal(t, 4, reads)

	reads = 0
	failing := errors.New("throttled")
	_, err = createProgress(t.Context(), noWait, func(context.Context) (native.Progress, error) {
		reads++
		return native.Progress{}, failing
	})
	require.ErrorIs(t, err, failing)
	require.Equal(t, 1, reads)

	ctx, cancel := context.WithCancel(t.Context())
	reads = 0
	_, err = createProgress(ctx, func(context.Context, time.Duration) { cancel() }, notFound)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, reads, "no read follows the cancel")

	canceled, stop := context.WithCancel(t.Context())
	stop()
	reads = 0
	_, err = createProgress(canceled, noWait, notFound)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, reads)
}
