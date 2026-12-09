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
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/opensearch"
	"github.com/aws/aws-sdk-go-v2/service/opensearch/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	connAPIReference = "https://docs.aws.amazon.com/opensearch-service/latest/APIReference/"
	connGuide        = "https://docs.aws.amazon.com/opensearch-service/latest/developerguide/cross-cluster-search.html"
)

// connSchemaFile returns a file of the type's hand-written schema.
func connSchemaFile(t *testing.T, file string) string {
	b, err := os.ReadFile("../../../../../aws/schemas/handwritten/" + file)
	require.NoError(t, err)
	return string(b)
}

// connDomainProperty returns a LocalDomainInfo or RemoteDomainInfo value for the domain, with owner and region when
// they aren't "".
func connDomainProperty(name, owner, region string) map[string]any {
	info := map[string]any{"DomainName": name}
	if owner != "" {
		info["OwnerId"] = owner
	}
	if region != "" {
		info["Region"] = region
	}
	return map[string]any{"AWSDomainInformation": info}
}

// connTemplate returns a template for a connection named archive from logs to archive, with changes.
func connTemplate(changes map[string]any) map[string]any {
	out := map[string]any{
		"ConnectionAlias":  "archive",
		"LocalDomainInfo":  connDomainProperty("logs", "", ""),
		"RemoteDomainInfo": connDomainProperty("archive", connAccount, ""),
	}
	maps.Copy(out, changes)
	return out
}

// connCreateInput returns the input of a create of a connection named archive from logs to archive, with edits.
func connCreateInput(edits ...func(*opensearch.CreateOutboundConnectionInput)) *opensearch.CreateOutboundConnectionInput {
	in := &opensearch.CreateOutboundConnectionInput{
		ConnectionAlias:  aws.String("archive"),
		LocalDomainInfo:  &types.DomainInformationContainer{AWSDomainInformation: &types.AWSDomainInformation{DomainName: aws.String("logs")}},
		RemoteDomainInfo: &types.DomainInformationContainer{AWSDomainInformation: &types.AWSDomainInformation{DomainName: aws.String("archive"), OwnerId: aws.String(connAccount)}},
	}
	for _, edit := range edits {
		edit(in)
	}
	return in
}

// connCall is a call against a fake API, after any calls it needs to set up.
type connCall func(ctx context.Context, f *connFake) error

// connAgainst returns calls as a rule's Break or Check, made in order against one fake API backed by store.
func connAgainst(calls ...connCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		f := newConnFake(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

func connCreate(edits ...func(*opensearch.CreateOutboundConnectionInput)) connCall {
	return func(ctx context.Context, f *connFake) error {
		_, err := f.CreateOutboundConnection(ctx, connCreateInput(edits...))
		return err
	}
}

// connStatuses reads the connection until it reaches the last status of path, and fails when the statuses it reads,
// "" while AWS doesn't list it, aren't path in order.
func connStatuses(id string, path ...types.OutboundConnectionStatusCode) connCall {
	return func(ctx context.Context, f *connFake) error {
		seen := []types.OutboundConnectionStatusCode{}
		for range 20 {
			c, err := connDescribe(ctx, f, id)
			if err != nil {
				return err
			}
			status := types.OutboundConnectionStatusCode("")
			if c != nil {
				status = c.ConnectionStatus.StatusCode
			}
			if len(seen) == 0 || seen[len(seen)-1] != status {
				seen = append(seen, status)
			}
			if status == path[len(path)-1] {
				break
			}
		}
		if !slices.Equal(seen, path) {
			return fmt.Errorf("the connection went through %v, not %v", seen, path)
		}
		return nil
	}
}

// connDescribe returns the connection from every page of DescribeOutboundConnections, or nil when it isn't listed.
func connDescribe(ctx context.Context, f *connFake, id string) (*types.OutboundConnection, error) {
	in := &opensearch.DescribeOutboundConnectionsInput{}
	var found *types.OutboundConnection
	for {
		page, err := f.DescribeOutboundConnections(ctx, in)
		if err != nil {
			return nil, err
		}
		for i := range page.Connections {
			if aws.ToString(page.Connections[i].ConnectionId) == id {
				found = &page.Connections[i]
			}
		}
		if in.NextToken = page.NextToken; in.NextToken == nil {
			return found, nil
		}
	}
}

// connList lists the connections once, as a read that moves AWS on.
func connList(ctx context.Context, f *connFake) error {
	_, err := connDescribe(ctx, f, "")
	return err
}

func connDelete(id string) connCall {
	return func(ctx context.Context, f *connFake) error {
		_, err := f.DeleteOutboundConnection(ctx, &opensearch.DeleteOutboundConnectionInput{ConnectionId: aws.String(id)})
		return err
	}
}

func connAccept(id string) connCall {
	return func(ctx context.Context, f *connFake) error {
		f.accept(id)
		return nil
	}
}

const connFirstID = "cc-000000000001"

var connConstraintNote = " The page names no error for a value outside its length, pattern, or valid values, or for a required value left out; " +
	"the fake returns ValidationError, from the Common Errors page."

// connAPI is the record of the AWS calls the outbound connection handler makes.
var connAPI = map[string]nativetest.Call{
	"CreateOutboundConnection": {
		Doc: connAPIReference + "API_CreateOutboundConnection.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "ConnectionAlias is 2 to 100 characters, a letter followed by letters, digits, hyphens, and underscores",
				Break: connAgainst(connCreate(func(in *opensearch.CreateOutboundConnectionInput) { in.ConnectionAlias = aws.String("1archive") })),
				Code:  connValidationCode,
			},
			{
				Rule:  "ConnectionAlias, LocalDomainInfo, and RemoteDomainInfo are required",
				Break: connAgainst(connCreate(func(in *opensearch.CreateOutboundConnectionInput) { in.RemoteDomainInfo = nil })),
				Code:  connValidationCode,
			},
			{
				Rule: "DomainName is 3 to 28 characters matching [a-z][a-z0-9\\-]+, OwnerId is 12 digits, and Region is 5 to 30 characters",
				Doc:  connAPIReference + "API_AWSDomainInformation.html",
				Break: connAgainst(connCreate(func(in *opensearch.CreateOutboundConnectionInput) {
					in.RemoteDomainInfo.AWSDomainInformation.OwnerId = aws.String("12345")
				})),
				Code: connValidationCode,
			},
			{
				Rule: "AWS requires the destination domain's OwnerId, though the API reference marks it optional, as a live run showed",
				Break: connAgainst(connCreate(func(in *opensearch.CreateOutboundConnectionInput) {
					in.RemoteDomainInfo.AWSDomainInformation.OwnerId = nil
				})),
				Code: "ValidationException",
			},
			{
				Rule: "AWS fills in what a create leaves out: the DIRECT mode, an ENABLED SkipUnavailable, and both domains' owners and Regions, " +
					"and returns every value, as a live run showed",
				Check: connAgainst(connCreate(), func(ctx context.Context, f *connFake) error {
					out, err := f.CreateOutboundConnection(ctx, connCreateInput(func(in *opensearch.CreateOutboundConnectionInput) {
						in.ConnectionAlias = aws.String("archive2")
						in.RemoteDomainInfo.AWSDomainInformation.DomainName = aws.String("metrics")
					}))
					if err != nil {
						return err
					}
					local, remote := out.LocalDomainInfo.AWSDomainInformation, out.RemoteDomainInfo.AWSDomainInformation
					if out.ConnectionMode != types.ConnectionModeDirect || out.ConnectionProperties == nil || out.ConnectionProperties.CrossClusterSearch == nil ||
						out.ConnectionProperties.CrossClusterSearch.SkipUnavailable != types.SkipUnavailableStatusEnabled ||
						aws.ToString(local.OwnerId) != connAccount || aws.ToString(local.Region) != connRegion ||
						aws.ToString(remote.OwnerId) != connAccount || aws.ToString(remote.Region) != connRegion {
						return fmt.Errorf("got %+v, %+v, %+v", out.ConnectionMode, local, remote)
					}
					return nil
				}),
			},
			{
				Rule:  "ConnectionMode is DIRECT or VPC_ENDPOINT",
				Break: connAgainst(connCreate(func(in *opensearch.CreateOutboundConnectionInput) { in.ConnectionMode = "PEERING" })),
				Code:  connValidationCode,
			},
			{
				Rule: "SkipUnavailable is ENABLED or DISABLED",
				Doc:  connAPIReference + "API_CrossClusterSearchConnectionProperties.html",
				Break: connAgainst(connCreate(func(in *opensearch.CreateOutboundConnectionInput) {
					in.ConnectionProperties = &types.ConnectionProperties{CrossClusterSearch: &types.CrossClusterSearchConnectionProperties{SkipUnavailable: "YES"}}
				})),
				Code: connValidationCode,
			},
			{
				Rule: "Endpoint matches ^[A-Za-z0-9\\-\\.]+$",
				Doc:  connAPIReference + "API_ConnectionProperties.html",
				Break: connAgainst(connCreate(func(in *opensearch.CreateOutboundConnectionInput) {
					in.ConnectionProperties = &types.ConnectionProperties{Endpoint: aws.String("https://archive/")}
				})),
				Code: connValidationCode,
			},
			{
				Rule: "A domain has at most 20 outgoing connections",
				Doc:  connGuide,
				Break: func(ctx context.Context, store *awsfake.CloudControl) error {
					f := newConnFake(store)
					for i := range connMaxOutgoing + 1 {
						if _, err := f.CreateOutboundConnection(ctx, connCreateInput(func(in *opensearch.CreateOutboundConnectionInput) {
							in.RemoteDomainInfo.AWSDomainInformation.DomainName = aws.String(fmt.Sprintf("remote%d", i))
						})); err != nil {
							return err
						}
					}
					return nil
				},
				Code: "LimitExceededException",
			},
			{
				Rule: "AWS rejects a connection with another alias between the same domains with the same mode, as a live run showed",
				Break: connAgainst(connCreate(), connList, connList, connCreate(func(in *opensearch.CreateOutboundConnectionInput) {
					in.ConnectionAlias = aws.String("archive2")
				})),
				Code: "ResourceAlreadyExistsException",
			},
			{
				Rule: "AWS answers a create it already made, with the same alias, with that connection, in any status but DELETED, as most live runs showed",
				Check: connAgainst(connCreate(), connList, connList, func(ctx context.Context, f *connFake) error {
					for _, status := range []types.OutboundConnectionStatusCode{types.OutboundConnectionStatusCodePendingAcceptance, types.OutboundConnectionStatusCodeRejected} {
						f.status[connFirstID] = status
						out, err := f.CreateOutboundConnection(ctx, connCreateInput(func(in *opensearch.CreateOutboundConnectionInput) {
							in.ConnectionMode = types.ConnectionModeDirect
						}))
						if err != nil || aws.ToString(out.ConnectionId) != connFirstID {
							return fmt.Errorf("%s: got %v, %v", status, out, err)
						}
					}
					return nil
				}),
			},
			{
				Rule: "AWS makes a second connection for the same create while it is still making the first, as a live run showed",
				Check: connAgainst(func(ctx context.Context, f *connFake) error {
					first, err := f.CreateOutboundConnection(ctx, connCreateInput())
					if err != nil {
						return err
					}
					second, err := f.CreateOutboundConnection(ctx, connCreateInput())
					if err != nil || aws.ToString(second.ConnectionId) == aws.ToString(first.ConnectionId) {
						return fmt.Errorf("got %v, %v", second, err)
					}
					return nil
				}),
			},
			{
				Rule: "After a connection is DELETED, the same create makes a new one, as a live run showed",
				Check: connAgainst(connCreate(), connList, connList, func(ctx context.Context, f *connFake) error {
					f.status[connFirstID] = types.OutboundConnectionStatusCodePendingAcceptance
					return nil
				}, connDelete(connFirstID), connList, connList, connList, func(ctx context.Context, f *connFake) error {
					out, err := f.CreateOutboundConnection(ctx, connCreateInput())
					if err != nil || aws.ToString(out.ConnectionId) == connFirstID {
						return fmt.Errorf("got %v, %v", out, err)
					}
					return nil
				}),
			},
			{
				Rule: "A new connection is VALIDATING, then PENDING_ACCEPTANCE until the destination domain's owner accepts it, then ACTIVE",
				Doc:  connAPIReference + "API_OutboundConnectionStatus.html",
				Check: connAgainst(
					connCreate(),
					connStatuses(connFirstID, "", types.OutboundConnectionStatusCodeValidating, types.OutboundConnectionStatusCodePendingAcceptance),
					connAccept(connFirstID),
					connStatuses(connFirstID, types.OutboundConnectionStatusCodeApproved, types.OutboundConnectionStatusCodeProvisioning, types.OutboundConnectionStatusCodeActive),
				),
			},
			{
				Rule: "Validation fails for a domain without fine-grained access control",
				Doc:  connGuide,
				Check: connAgainst(
					connCreate(func(in *opensearch.CreateOutboundConnectionInput) {
						in.RemoteDomainInfo.AWSDomainInformation.DomainName = aws.String("plain")
					}),
					connStatuses(connFirstID, "", types.OutboundConnectionStatusCodeValidating, types.OutboundConnectionStatusCodeValidationFailed),
				),
			},
			{
				Rule: "The source domain must be on the same or a higher version than the destination domain",
				Doc:  connGuide,
				Check: connAgainst(
					connCreate(func(in *opensearch.CreateOutboundConnectionInput) {
						in.LocalDomainInfo.AWSDomainInformation.DomainName = aws.String("old")
					}),
					connStatuses(connFirstID, "", types.OutboundConnectionStatusCodeValidating, types.OutboundConnectionStatusCodeValidationFailed),
				),
			},
			{
				Rule: "To connect domains across Regions, both must be on Elasticsearch 7.10 or later or OpenSearch",
				Doc:  connGuide,
				Check: connAgainst(
					connCreate(func(in *opensearch.CreateOutboundConnectionInput) {
						in.LocalDomainInfo.AWSDomainInformation.DomainName = aws.String("legacy")
						in.RemoteDomainInfo.AWSDomainInformation = &types.AWSDomainInformation{DomainName: aws.String("far-legacy"), OwnerId: aws.String(connAccount), Region: aws.String("us-east-1")}
					}),
					connStatuses(connFirstID, "", types.OutboundConnectionStatusCodeValidating, types.OutboundConnectionStatusCodeValidationFailed),
				),
			},
			{
				Rule: "To connect domains across Regions, the destination must also be on Elasticsearch 7.10 or later or OpenSearch",
				Doc:  connGuide,
				Check: connAgainst(
					connCreate(func(in *opensearch.CreateOutboundConnectionInput) {
						in.LocalDomainInfo.AWSDomainInformation.DomainName = aws.String("es710")
						in.RemoteDomainInfo.AWSDomainInformation = &types.AWSDomainInformation{DomainName: aws.String("far-legacy"), OwnerId: aws.String(connAccount), Region: aws.String("us-east-1")}
					}),
					connStatuses(connFirstID, "", types.OutboundConnectionStatusCodeValidating, types.OutboundConnectionStatusCodeValidationFailed),
				),
			},
			{
				Rule: "An Elasticsearch domain can't connect to an OpenSearch domain",
				Doc:  connGuide,
				Check: connAgainst(
					connCreate(func(in *opensearch.CreateOutboundConnectionInput) {
						in.LocalDomainInfo.AWSDomainInformation.DomainName = aws.String("legacy")
					}),
					connStatuses(connFirstID, "", types.OutboundConnectionStatusCodeValidating, types.OutboundConnectionStatusCodeValidationFailed),
				),
			},
		},
		Unclear: "The page lists ResourceAlreadyExistsException but not which values make a duplicate. A live run in one account " +
			"showed the key is the source domain, the destination domain, and the mode, and the fake follows it: a create with " +
			"another alias got the exception every time, also while the other connection was DELETING. The same create sent " +
			"again mostly got the connection AWS had, as the fake answers, but twice made a second one, once 10 seconds after " +
			"the first; the handler never sends a create while AWS lists one between the domains. The runs didn't " +
			"cover a connection to another account, a VPC_ENDPOINT connection, a VALIDATION_FAILED one, or how long AWS " +
			"takes to see a connection it is making; the fake sees one once it lists it. The docs don't say whether AWS takes the " +
			"call while the source domain is processing a change; the fake rejects it then with ConflictException." + connConstraintNote,
	},
	"DescribeOutboundConnections": {
		Doc: connAPIReference + "API_DescribeOutboundConnections.html",
		Rules: []nativetest.Rule{
			{
				Rule: "MaxResults is at most 100",
				Break: connAgainst(func(ctx context.Context, f *connFake) error {
					_, err := f.DescribeOutboundConnections(ctx, &opensearch.DescribeOutboundConnectionsInput{MaxResults: 101})
					return err
				}),
				Code: connValidationCode,
			},
			{
				Rule: "A NextToken AWS didn't return is rejected",
				Break: connAgainst(func(ctx context.Context, f *connFake) error {
					_, err := f.DescribeOutboundConnections(ctx, &opensearch.DescribeOutboundConnectionsInput{NextToken: aws.String("bogus")})
					return err
				}),
				Code: "InvalidPaginationTokenException",
			},
			{
				Rule: "A deleted connection is listed as DELETED for 15 days",
				Doc:  connGuide,
				Check: connAgainst(
					connCreate(),
					connStatuses(connFirstID, "", types.OutboundConnectionStatusCodeValidating, types.OutboundConnectionStatusCodePendingAcceptance),
					connDelete(connFirstID),
					connStatuses(connFirstID, types.OutboundConnectionStatusCodeDeleting, types.OutboundConnectionStatusCodeDeleted),
					connStatuses(connFirstID, types.OutboundConnectionStatusCodeDeleted),
				),
			},
		},
		Unclear: "The page doesn't name the filters it takes, so the handler sends none and reads every page; the fake rejects " +
			"filters. It doesn't give the page size." + connConstraintNote,
	},
	"GetCallerIdentity": {
		Doc: "https://docs.aws.amazon.com/STS/latest/APIReference/API_GetCallerIdentity.html",
		Rules: []nativetest.Rule{
			{
				Rule: "Returns the account of the caller's credentials",
				Check: connAgainst(func(ctx context.Context, f *connFake) error {
					out, err := f.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
					if err != nil || aws.ToString(out.Account) != connAccount {
						return fmt.Errorf("got %v, %v", out, err)
					}
					return nil
				}),
			},
		},
	},
	"DeleteOutboundConnection": {
		Doc: connAPIReference + "API_DeleteOutboundConnection.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "ConnectionId is 10 to 256 characters matching [a-z][a-z0-9\\-]+",
				Break: connAgainst(connDelete("cc-1")),
				Code:  connValidationCode,
			},
			{
				Rule:  "AWS answers ValidationException to a delete of a connection it is still validating, as a live run showed",
				Doc:   connGuide,
				Break: connAgainst(connCreate(), connDelete(connFirstID)),
				Code:  "ValidationException",
			},
			{
				Rule:  "AWS rejects a delete of a connection that doesn't exist with ResourceNotFoundException",
				Break: connAgainst(connDelete("cc-000000000099")),
				Code:  "ResourceNotFoundException",
			},
		},
		Unclear: "The docs don't say what AWS answers to a delete of a connection it is still validating or provisioning. " +
			"A live run got ValidationException for a VALIDATING one, naming VALIDATING and PROVISIONING, and another AWS client " +
			"says UnknownError; the fake answers the first, also for approved, rejecting, and deleting ones. They don't say " +
			"whether AWS deletes one whose source domain is processing a change; the fake rejects the call then with ConflictException. " +
			"They don't say what a delete of a DELETED connection does; the fake answers ResourceNotFoundException." + connConstraintNote,
	},
}

// Test_Suite_OutboundConnection_AllProperties runs the suite with templates that set every property, to values AWS may
// leave out or report in another form, so an unchanged redeploy must still send nothing.
func Test_Suite_OutboundConnection_AllProperties(t *testing.T) {
	for name, tc := range map[string]struct {
		properties map[string]any
		// empty are the values the handler would fill in a default for, which it rejects as "".
		empty []string
	}{
		"defaults set": {
			properties: connTemplate(map[string]any{
				"LocalDomainInfo":      connDomainProperty("logs", connAccount, connRegion),
				"RemoteDomainInfo":     connDomainProperty("archive", connAccount, connRegion),
				"ConnectionMode":       "DIRECT",
				"ConnectionProperties": map[string]any{"CrossClusterSearch": map[string]any{"SkipUnavailable": "DISABLED"}},
			}),
			empty: []string{
				"LocalDomainInfo/AWSDomainInformation/OwnerId", "LocalDomainInfo/AWSDomainInformation/Region",
				"RemoteDomainInfo/AWSDomainInformation/Region", "ConnectionMode",
				"ConnectionProperties/CrossClusterSearch/SkipUnavailable",
			},
		},
		"VPC endpoint": {
			properties: connTemplate(map[string]any{
				"RemoteDomainInfo":     connDomainProperty("shared", connOtherAccount, ""),
				"ConnectionMode":       "VPC_ENDPOINT",
				"ConnectionProperties": map[string]any{"Endpoint": "vpc-shared.us-west-2.es.amazonaws.com", "CrossClusterSearch": map[string]any{"SkipUnavailable": "ENABLED"}},
			}),
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := connSuite(t)
			s.Properties, s.Changed = tc.properties, tc.properties
			s.CreateOnlyChange = maps.Clone(tc.properties)
			s.CreateOnlyChange["ConnectionAlias"] = "archive2"
			s.Invalid = nil
			s.EmptyRejected = tc.empty
			nativetest.Run(t, s)
		})
	}
}

// connSuite returns the suite for the type, with a template for a connection named archive from logs to archive.
func connSuite(t *testing.T) nativetest.Suite {
	properties := connTemplate(nil)
	next := 0
	return nativetest.Suite{
		TypeName:    outboundConnectionType,
		Schema:      connSchemaFile(t, "aws-opensearchservice-outboundconnection.json"),
		Metadata:    connSchemaFile(t, "aws-opensearchservice-outboundconnection.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			f := newConnFake(store)
			return newConnTestHandler(f, f)
		},
		IdentifierProperty: "ConnectionId",
		WriteOnly:          []string{"ConnectionProperties/Endpoint"},
		Properties:         properties,
		// Every property is create-only, so a deploy of the same template is the only update.
		Changed:          properties,
		CreateOnlyChange: connTemplate(map[string]any{"ConnectionAlias": "archive2"}),
		CloudControlCreate: func(p map[string]any) (string, map[string]any) {
			next++
			id := fmt.Sprintf("cc-cloudcontrol-%d", next)
			out := maps.Clone(p)
			out["ConnectionId"] = id
			return id, out
		},
		Invalid: []map[string]any{
			connTemplate(map[string]any{"ConnectionAlias": "1archive"}),
			connTemplate(map[string]any{"LocalDomainInfo": connDomainProperty("Logs", "", "")}),
			connTemplate(map[string]any{"RemoteDomainInfo": connDomainProperty("archive", "12345", "")}),
			// AWS requires the destination's owner, though its API reference marks it optional.
			connTemplate(map[string]any{"RemoteDomainInfo": connDomainProperty("archive", "", "")}),
			connTemplate(map[string]any{"RemoteDomainInfo": map[string]any{"DomainName": "archive"}}),
			connTemplate(map[string]any{"ConnectionMode": "PEERING"}),
			connTemplate(map[string]any{"ConnectionProperties": map[string]any{"Endpoint": "https://archive/"}}),
			connTemplate(map[string]any{"ConnectionProperties": map[string]any{"CrossClusterSearch": map[string]any{"SkipUnavailable": "YES"}}}),
		},
		API: connAPI,
	}
}

func Test_Suite_OutboundConnection(t *testing.T) {
	nativetest.Run(t, connSuite(t))
}

// newConnHandler returns a handler and its fake, backed by a new store.
func newConnHandler() (*OutboundConnection, *connFake) {
	f := newConnFake(awsfake.NewCloudControl())
	return newConnTestHandler(f, f), f
}

func connRequest(properties map[string]any) native.CreateRequest {
	return native.CreateRequest{Region: connRegion, Properties: properties, ClientToken: "token-1"}
}

// connPut stores a connection the way AWS would have it, as if made outside Radius, in status.
func connPut(f *connFake, id string, properties map[string]any, status types.OutboundConnectionStatusCode) {
	stored := storedConnection(id, connCreateInput())
	maps.Copy(stored, properties)
	f.store.Put(outboundConnectionType, id, stored)
	f.status[id] = status
}

// requireConnRejected checks that err is a client failure AWS applied none of, and not a conflict.
func requireConnRejected(t *testing.T, err error, contains string) {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError, failure.Message)
	require.False(t, failure.Conflict, failure.Message)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, contains)
}

// requireConnConflict checks that err is a conflict AWS applied none of.
func requireConnConflict(t *testing.T, err error, contains string) {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Conflict, failure.Message)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, contains)
}

// connWaitCreate reads the create's progress until it is done, and returns the progress and how many reads it took.
func connWaitCreate(t *testing.T, h *OutboundConnection, id string) (native.Progress, int) {
	t.Helper()
	for i := 1; i <= 20; i++ {
		p, err := h.Progress(t.Context(), connRegion, id, native.OperationCreate)
		require.NoError(t, err)
		if p.Done {
			return p, i
		}
	}
	t.Fatal("the create never finished")
	return native.Progress{}, 0
}

// Test_OutboundConnection_CreateWaitsForValidation checks that a create waits while AWS doesn't list the connection
// yet and while it is VALIDATING, and is done at PENDING_ACCEPTANCE, without waiting for the destination domain's owner.
func Test_OutboundConnection_CreateWaitsForValidation(t *testing.T) {
	h, f := newConnHandler()
	properties := connTemplate(map[string]any{
		"ConnectionMode":       "DIRECT",
		"ConnectionProperties": map[string]any{"CrossClusterSearch": map[string]any{"SkipUnavailable": "ENABLED"}},
		"RemoteDomainInfo":     connDomainProperty("shared", connOtherAccount, ""),
	})
	id, err := h.Create(t.Context(), connRequest(properties))
	require.NoError(t, err)

	first, err := h.Progress(t.Context(), connRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.False(t, first.Done, "AWS doesn't list the connection yet")
	require.Equal(t, "not listed", first.State)

	p, reads := connWaitCreate(t, h, id)
	require.Nil(t, p.Failure)
	require.Equal(t, "PENDING_ACCEPTANCE", p.State)
	require.Greater(t, reads, 1, "the connection is VALIDATING first")

	got, err := h.Read(t.Context(), connRegion, id)
	require.NoError(t, err)
	nativetest.RequireSubset(t, properties, got)
	require.Equal(t, map[string]any{"StatusCode": "PENDING_ACCEPTANCE"}, got["ConnectionStatus"])
	require.Equal(t, id, got["ConnectionId"])

	// The destination domain's owner accepts it later, outside Radius.
	f.accept(id)
	for range 10 {
		got, err = h.Read(t.Context(), connRegion, id)
		require.NoError(t, err)
	}
	require.Equal(t, map[string]any{"StatusCode": "ACTIVE"}, got["ConnectionStatus"])
}

// Test_OutboundConnection_CreateFails checks that a create fails at VALIDATION_FAILED and when the destination
// domain's owner rejects it, naming AWS's message, and that a delete then removes the connection.
func Test_OutboundConnection_CreateFails(t *testing.T) {
	t.Run("validation failed", func(t *testing.T) {
		h, _ := newConnHandler()
		id, err := h.Create(t.Context(), connRequest(connTemplate(map[string]any{"RemoteDomainInfo": connDomainProperty("plain", connAccount, "")})))
		require.NoError(t, err)
		p, _ := connWaitCreate(t, h, id)
		require.NotNil(t, p.Failure)
		require.Equal(t, "VALIDATION_FAILED", p.State)
		require.Contains(t, p.Failure.Message, "Domains don't meet the requirements")
		require.Contains(t, p.Failure.Message, "requirements of cross-cluster search")

		require.NoError(t, h.Delete(t.Context(), connRegion, id))
		requireConnDeleted(t, h, id)
	})
	t.Run("rejected", func(t *testing.T) {
		h, f := newConnHandler()
		id, err := h.Create(t.Context(), connRequest(connTemplate(nil)))
		require.NoError(t, err)
		f.reject(id)
		p, _ := connWaitCreate(t, h, id)
		require.NotNil(t, p.Failure)
		require.Equal(t, "REJECTING", p.State)
		require.Contains(t, p.Failure.Message, "owner rejected it")
	})
	t.Run("deleted outside Radius", func(t *testing.T) {
		h, f := newConnHandler()
		f.hold = true
		connPut(f, "cc-outside00001", nil, types.OutboundConnectionStatusCodeDeleting)
		p, _ := connWaitCreate(t, h, "cc-outside00001")
		require.NotNil(t, p.Failure)
		require.Contains(t, p.Failure.Message, "Someone deleted it")
	})
}

// requireConnDeleted waits for a delete, which reports DELETING first and is done once AWS reports DELETED.
func requireConnDeleted(t *testing.T, h *OutboundConnection, id string) {
	t.Helper()
	p, err := h.Progress(t.Context(), connRegion, id, native.OperationDelete)
	require.NoError(t, err)
	require.False(t, p.Done)
	require.Equal(t, "DELETING", p.State)
	for range 10 {
		if _, err = h.Progress(t.Context(), connRegion, id, native.OperationDelete); err != nil {
			break
		}
	}
	require.ErrorIs(t, err, native.ErrNotFound)
	_, err = h.Read(t.Context(), connRegion, id)
	require.ErrorIs(t, err, native.ErrNotFound, "AWS lists the connection as DELETED")
	require.ErrorIs(t, h.Delete(t.Context(), connRegion, id), native.ErrNotFound)
	_, err = h.Progress(t.Context(), connRegion, id, native.OperationCreate)
	require.ErrorIs(t, err, native.ErrNotFound, "a deleted connection is gone, not lagging")
}

// Test_OutboundConnection_FindWaitsForLostCreate loses a create's response while AWS doesn't list the connection yet.
// Find sends nothing, and lists the connections again until AWS lists it. Create then sends nothing either, and fails
// with a conflict naming it, because UCP doesn't check who manages an identifier Create returns.
func Test_OutboundConnection_FindWaitsForLostCreate(t *testing.T) {
	for name, properties := range map[string]map[string]any{
		"same template": connTemplate(nil),
		"defaults set": connTemplate(map[string]any{
			"LocalDomainInfo":      connDomainProperty("logs", connAccount, connRegion),
			"RemoteDomainInfo":     connDomainProperty("archive", connAccount, connRegion),
			"ConnectionMode":       "DIRECT",
			"ConnectionProperties": map[string]any{"CrossClusterSearch": map[string]any{"SkipUnavailable": "ENABLED"}},
		}),
	} {
		t.Run(name, func(t *testing.T) {
			h, f := newConnHandler()
			pauses := connCountPauses(h)
			f.lagReads = 4
			_, err := f.CreateOutboundConnection(t.Context(), connCreateInput())
			require.NoError(t, err)
			request := connRequest(properties)

			found, err := h.Find(t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, connFirstID, found)
			require.Equal(t, 1, f.calls["CreateOutboundConnection"], "Find sends no create")
			require.Equal(t, 5, f.calls["DescribeOutboundConnections"])
			require.Equal(t, []time.Duration{findInterval, findInterval, findInterval, findInterval}, *pauses)

			id, err := h.Create(t.Context(), request)
			requireConnConflict(t, err, "deploy again to take it")
			require.Contains(t, err.Error(), connFirstID)
			require.Empty(t, id)
			require.Equal(t, 1, f.calls["CreateOutboundConnection"], "Create sends nothing once AWS lists the connection")
		})
	}
}

// Test_OutboundConnection_FindSendsNothing checks that Find, when AWS lists no connection, never sends a create, and
// lists the connections findReads times, findInterval apart, before it reports none. It stops when the context ends.
func Test_OutboundConnection_FindSendsNothing(t *testing.T) {
	h, f := newConnHandler()
	pauses := connCountPauses(h)
	found, err := h.Find(t.Context(), connRequest(connTemplate(nil)))
	require.NoError(t, err)
	require.Empty(t, found)
	require.Zero(t, f.calls["CreateOutboundConnection"])
	require.Equal(t, findReads, f.calls["DescribeOutboundConnections"])
	require.Len(t, *pauses, findReads-1)

	t.Run("context ends while waiting", func(t *testing.T) {
		h, f := newConnHandler()
		ctx, cancel := context.WithCancel(t.Context())
		waits := 0
		h.pause = func(ctx context.Context, d time.Duration) {
			if waits++; waits == 3 {
				cancel()
			}
		}
		_, err := h.Find(ctx, connRequest(connTemplate(nil)))
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 3, f.calls["DescribeOutboundConnections"], "Find checks the context before each read")
	})
	t.Run("context already ended", func(t *testing.T) {
		h, f := newConnHandler()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := h.Find(ctx, connRequest(connTemplate(nil)))
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, f.calls["DescribeOutboundConnections"])
	})
	t.Run("list fails on a later read", func(t *testing.T) {
		_, f := newConnHandler()
		describe := 0
		stub := &connFailingList{connFake: f, failAt: 2, count: &describe}
		_, err := newConnTestHandler(stub, stub).Find(t.Context(), connRequest(connTemplate(nil)))
		require.ErrorContains(t, err, "connection reset")
		var failure *native.Failure
		require.False(t, errors.As(err, &failure), "a failed read is an error, never a rejected failure")
	})
}

// connFailingList is a fake whose failAt-th DescribeOutboundConnections fails.
type connFailingList struct {
	*connFake
	failAt int
	count  *int
}

func (c *connFailingList) DescribeOutboundConnections(ctx context.Context, in *opensearch.DescribeOutboundConnectionsInput, optFns ...func(*opensearch.Options)) (*opensearch.DescribeOutboundConnectionsOutput, error) {
	if *c.count++; *c.count == c.failAt {
		return nil, errors.New("connection reset")
	}
	return c.connFake.DescribeOutboundConnections(ctx, in, optFns...)
}

// Test_OutboundConnection_CreateHeld checks that Create sends nothing, and fails with a conflict naming the
// connection, when AWS lists one between the template's domains with its mode, whatever its alias or status but
// DELETED, or one that may be. AWS would answer the create with it, or reject the create.
func Test_OutboundConnection_CreateHeld(t *testing.T) {
	tests := []struct {
		name   string
		stored map[string]any
		status types.OutboundConnectionStatusCode
	}{
		{name: "another alias", stored: map[string]any{"ConnectionAlias": "other"}, status: types.OutboundConnectionStatusCodeActive},
		{name: "same alias", status: types.OutboundConnectionStatusCodePendingAcceptance},
		{name: "validating", status: types.OutboundConnectionStatusCodeValidating},
		{name: "deleting", status: types.OutboundConnectionStatusCodeDeleting},
		{name: "rejected", status: types.OutboundConnectionStatusCodeRejected},
		{name: "validation failed", stored: map[string]any{"ConnectionAlias": "other"}, status: types.OutboundConnectionStatusCodeValidationFailed},
		{name: "destination owner and Region set", stored: map[string]any{"RemoteDomainInfo": connDomainProperty("archive", connAccount, connRegion)}, status: types.OutboundConnectionStatusCodeActive},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, f := newConnHandler()
			f.hold = true
			connPut(f, "cc-outside00001", tt.stored, tt.status)
			_, err := h.Create(t.Context(), connRequest(connTemplate(nil)))
			requireConnConflict(t, err, `"cc-outside00001"`)
			require.Zero(t, f.calls["CreateOutboundConnection"])
		})
	}

	for name, stored := range map[string]map[string]any{
		"another destination":               {"RemoteDomainInfo": connDomainProperty("metrics", connAccount, connRegion)},
		"another owner of the destination":  {"RemoteDomainInfo": connDomainProperty("archive", connOtherAccount, connRegion)},
		"another Region of the destination": {"RemoteDomainInfo": connDomainProperty("archive", connAccount, "us-east-1")},
		"another mode":                      {"ConnectionMode": "VPC_ENDPOINT"},
	} {
		t.Run("not held: "+name, func(t *testing.T) {
			h, f := newConnHandler()
			f.hold = true
			connPut(f, "cc-outside00001", stored, types.OutboundConnectionStatusCodeActive)
			id, err := h.Create(t.Context(), connRequest(connTemplate(nil)))
			require.NoError(t, err)
			require.NotEqual(t, "cc-outside00001", id)
			require.Equal(t, 1, f.calls["CreateOutboundConnection"])
		})
	}
	t.Run("not held: deleted", func(t *testing.T) {
		h, f := newConnHandler()
		f.deleted["cc-outside00001"] = storedConnection("cc-outside00001", connCreateInput())
		id, err := h.Create(t.Context(), connRequest(connTemplate(nil)))
		require.NoError(t, err)
		require.NotEqual(t, "cc-outside00001", id)
	})

	t.Run("AWS rejects it as a duplicate", func(t *testing.T) {
		h, f := newConnHandler()
		f.hold = true
		f.errs["CreateOutboundConnection"] = connFault("ResourceAlreadyExistsException", "already exists")
		_, err := h.Create(t.Context(), connRequest(connTemplate(nil)))
		requireConnConflict(t, err, "a connection it doesn't list yet")
		require.ErrorContains(t, err, "already exists")
		require.Equal(t, 1, f.calls["CreateOutboundConnection"])

		f.errs["DescribeOutboundConnections"] = connFault("ThrottlingException", "slow down")
		f.calls["DescribeOutboundConnections"] = 0
		_, err = h.Create(t.Context(), connRequest(connTemplate(nil)))
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.Throttled, failure.Message)
		require.False(t, failure.Conflict)
		require.Equal(t, native.OutcomeRejected, failure.Outcome)
		require.Equal(t, 1, f.calls["CreateOutboundConnection"], "nothing more was sent")
	})

	t.Run("AWS answers with a connection it listed", func(t *testing.T) {
		stub := &connStub{
			create: &opensearch.CreateOutboundConnectionOutput{ConnectionId: aws.String("cc-outside00001")},
			connections: []types.OutboundConnection{connListed(func(c *types.OutboundConnection) {
				c.RemoteDomainInfo.AWSDomainInformation.DomainName = aws.String("metrics")
			})},
		}
		id, err := newConnTestHandler(stub, connAccountStub{}).Create(t.Context(), connRequest(connTemplate(nil)))
		requireConnConflict(t, err, `"cc-outside00001"`)
		require.Empty(t, id, "UCP doesn't check who manages an identifier Create returns")
	})
}

// Test_OutboundConnection_Find checks which connections Find takes as the template's.
func Test_OutboundConnection_Find(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		h, f := newConnHandler()
		connPut(f, "cc-outside00001", nil, types.OutboundConnectionStatusCodePendingAcceptance)
		for _, properties := range []map[string]any{
			connTemplate(nil),
			connTemplate(map[string]any{
				"LocalDomainInfo":  connDomainProperty("logs", connAccount, connRegion),
				"RemoteDomainInfo": connDomainProperty("archive", connAccount, connRegion),
			}),
		} {
			found, err := h.Find(t.Context(), connRequest(properties))
			require.NoError(t, err)
			require.Equal(t, "cc-outside00001", found)
		}
		// A destination in another Region or account is another connection, so Find reports none, and sends nothing.
		for _, remote := range []map[string]any{connDomainProperty("archive", connAccount, "us-east-1"), connDomainProperty("archive", connOtherAccount, "")} {
			found, err := h.Find(t.Context(), connRequest(connTemplate(map[string]any{"RemoteDomainInfo": remote})))
			require.NoError(t, err)
			require.Empty(t, found)
		}
		require.Zero(t, f.calls["CreateOutboundConnection"])
	})
	t.Run("more than one", func(t *testing.T) {
		h, f := newConnHandler()
		connPut(f, "cc-outside00001", nil, types.OutboundConnectionStatusCodeActive)
		connPut(f, "cc-outside00002", nil, types.OutboundConnectionStatusCodeValidating)
		_, err := h.Find(t.Context(), connRequest(connTemplate(nil)))
		require.ErrorContains(t, err, "cc-outside00001")
		require.ErrorContains(t, err, "cc-outside00002")
	})
	t.Run("other settings", func(t *testing.T) {
		for name, properties := range map[string]map[string]any{
			"ConnectionMode": connTemplate(map[string]any{"ConnectionMode": "VPC_ENDPOINT"}),
			"SkipUnavailable": connTemplate(map[string]any{
				"ConnectionProperties": map[string]any{"CrossClusterSearch": map[string]any{"SkipUnavailable": "DISABLED"}},
			}),
		} {
			t.Run(name, func(t *testing.T) {
				h, f := newConnHandler()
				connPut(f, "cc-outside00001", nil, types.OutboundConnectionStatusCodeActive)
				found, err := h.Find(t.Context(), connRequest(properties))
				requireConnRejected(t, err, name)
				require.Empty(t, found, "UCP keeps an identifier Find returns with an error")

				// AWS keeps one connection between two domains in each mode, so only another mode may be created.
				f.errs["CreateOutboundConnection"] = connFault("ResourceAlreadyExistsException", "already exists")
				_, err = h.Create(t.Context(), connRequest(properties))
				requireConnConflict(t, err, "created nothing")
			})
		}
	})
	t.Run("matching settings", func(t *testing.T) {
		h, f := newConnHandler()
		connPut(f, "cc-outside00001", nil, types.OutboundConnectionStatusCodeActive)
		found, err := h.Find(t.Context(), connRequest(connTemplate(map[string]any{
			"ConnectionMode":       "DIRECT",
			"ConnectionProperties": map[string]any{"CrossClusterSearch": map[string]any{"SkipUnavailable": "ENABLED"}},
		})))
		require.NoError(t, err)
		require.Equal(t, "cc-outside00001", found)
	})
	t.Run("on page two", func(t *testing.T) {
		h, f := newConnHandler()
		for i := range 4 {
			connPut(f, fmt.Sprintf("cc-outside0000%d", i), map[string]any{"ConnectionAlias": fmt.Sprintf("other%d", i)}, types.OutboundConnectionStatusCodeActive)
		}
		connPut(f, "cc-outside00009", nil, types.OutboundConnectionStatusCodeActive)
		found, err := h.Find(t.Context(), connRequest(connTemplate(nil)))
		require.NoError(t, err)
		require.Equal(t, "cc-outside00009", found)
		require.Greater(t, f.calls["DescribeOutboundConnections"], 2)
	})
	t.Run("failed", func(t *testing.T) {
		for _, status := range []types.OutboundConnectionStatusCode{
			types.OutboundConnectionStatusCodeValidationFailed, types.OutboundConnectionStatusCodeRejecting, types.OutboundConnectionStatusCodeRejected,
		} {
			t.Run(string(status), func(t *testing.T) {
				h, f := newConnHandler()
				f.hold = true
				connPut(f, "cc-outside00001", nil, status)
				found, err := h.Find(t.Context(), connRequest(connTemplate(nil)))
				require.NoError(t, err)
				require.Equal(t, "cc-outside00001", found, "a lost create that failed is still in AWS, so a delete must find it")

				// Either could be the lost create's, so Find can't tell which one to take.
				connPut(f, "cc-outside00002", nil, types.OutboundConnectionStatusCodeActive)
				found, err = h.Find(t.Context(), connRequest(connTemplate(nil)))
				require.ErrorContains(t, err, "cc-outside00001")
				require.ErrorContains(t, err, "cc-outside00002")
				require.Empty(t, found)

				_, err = h.Create(t.Context(), connRequest(connTemplate(nil)))
				requireConnConflict(t, err, `"cc-outside00001", "cc-outside00002"`)
				require.Zero(t, f.calls["CreateOutboundConnection"])
			})
		}
		h, f := newConnHandler()
		f.hold = true
		connPut(f, "cc-outside00001", nil, types.OutboundConnectionStatusCodeRejected)
		connPut(f, "cc-outside00002", nil, types.OutboundConnectionStatusCodeValidationFailed)
		_, err := h.Find(t.Context(), connRequest(connTemplate(nil)))
		require.ErrorContains(t, err, "cc-outside00002")
	})
	t.Run("deleting", func(t *testing.T) {
		// A delete of the lost create's connection already reached AWS, so a DELETE waits for AWS to finish it.
		h, f := newConnHandler()
		f.hold = true
		connPut(f, "cc-outside00001", nil, types.OutboundConnectionStatusCodeDeleting)
		found, err := h.Find(t.Context(), connRequest(connTemplate(nil)))
		require.NoError(t, err)
		require.Equal(t, "cc-outside00001", found)
		require.NoError(t, h.Delete(t.Context(), connRegion, found))
		p, err := h.Progress(t.Context(), connRegion, found, native.OperationDelete)
		require.NoError(t, err)
		require.False(t, p.Done)
	})
	t.Run("deleted", func(t *testing.T) {
		h, f := newConnHandler()
		f.deleted["cc-outside00001"] = storedConnection("cc-outside00001", connCreateInput())
		s, err := h.search(t.Context(), connRegion, connectionTemplate{alias: "archive", local: connectionDomain{name: "logs"}, remote: connectionDomain{name: "archive"}})
		require.NoError(t, err)
		require.Empty(t, s.found, "a DELETED connection holds nothing")
		require.Empty(t, s.unknown)
		require.Empty(t, s.held)
	})
	t.Run("list fails", func(t *testing.T) {
		h, f := newConnHandler()
		f.errs["DescribeOutboundConnections"] = errors.New("connection reset")
		_, err := h.Find(t.Context(), connRequest(connTemplate(nil)))
		require.ErrorContains(t, err, "connection reset")
	})
}

// Test_OutboundConnection_Invalid checks the templates and identifiers the handler rejects before any AWS call.
func Test_OutboundConnection_Invalid(t *testing.T) {
	h, f := newConnHandler()
	for name, properties := range map[string]map[string]any{
		"short alias":              connTemplate(map[string]any{"ConnectionAlias": "a"}),
		"alias not a string":       connTemplate(map[string]any{"ConnectionAlias": 5}),
		"unknown domain field":     connTemplate(map[string]any{"LocalDomainInfo": map[string]any{"AWSDomainInformation": map[string]any{"DomainName": "logs", "Arn": "x"}}}),
		"bad region":               connTemplate(map[string]any{"RemoteDomainInfo": connDomainProperty("archive", "", "US")}),
		"unknown property":         connTemplate(map[string]any{"ConnectionProperties": map[string]any{"Skip": "ENABLED"}}),
		"bad identifier":           {"ConnectionId": "CC-1"},
		"properties not an object": connTemplate(map[string]any{"ConnectionProperties": "x"}),
		"domain name not a string": connTemplate(map[string]any{"LocalDomainInfo": map[string]any{"AWSDomainInformation": map[string]any{"DomainName": 5}}}),
		"mode not a string":        connTemplate(map[string]any{"ConnectionMode": true}),
		"endpoint not a string":    connTemplate(map[string]any{"ConnectionProperties": map[string]any{"Endpoint": 5}}),
		"search not an object":     connTemplate(map[string]any{"ConnectionProperties": map[string]any{"CrossClusterSearch": "ENABLED"}}),
		"skip not a string":        connTemplate(map[string]any{"ConnectionProperties": map[string]any{"CrossClusterSearch": map[string]any{"SkipUnavailable": 1}}}),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := h.Identifier(properties)
			requireConnRejected(t, err, "")
		})
	}
	id, err := h.Identifier(map[string]any{"ConnectionId": connFirstID})
	require.NoError(t, err)
	require.Equal(t, connFirstID, id)

	for name, properties := range map[string]map[string]any{
		"invalid alias":          connTemplate(map[string]any{"ConnectionAlias": "a"}),
		"missing alias":          {"LocalDomainInfo": connDomainProperty("logs", "", ""), "RemoteDomainInfo": connDomainProperty("archive", connAccount, "")},
		"source in other Region": connTemplate(map[string]any{"LocalDomainInfo": connDomainProperty("logs", "", "us-east-1")}),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := h.Create(t.Context(), connRequest(properties))
			requireConnRejected(t, err, "")
			_, err = h.Find(t.Context(), connRequest(properties))
			requireConnRejected(t, err, "")
		})
	}
	for _, op := range []func() error{
		func() error { _, err := h.Read(t.Context(), connRegion, "../cc-000000000001"); return err },
		func() error { return h.Delete(t.Context(), connRegion, "../cc-000000000001") },
	} {
		requireConnRejected(t, op(), "not the ID")
	}
	require.Empty(t, f.calls)
}

// Test_OutboundConnection_Busy checks that a create or delete AWS can't make now, because the source domain is
// processing a change or the connection is still moving on its own, is a conflict.
func Test_OutboundConnection_Busy(t *testing.T) {
	t.Run("create while the domain is processing", func(t *testing.T) {
		h, f := newConnHandler()
		f.processing[connDomainKey(connAccount, connRegion, "logs")] = 5
		_, err := h.Create(t.Context(), connRequest(connTemplate(nil)))
		requireConnConflict(t, err, "dependsOn")
		require.Empty(t, f.store.List(outboundConnectionType))
	})
	t.Run("delete while the domain is processing", func(t *testing.T) {
		h, f := newConnHandler()
		connPut(f, "cc-outside00001", nil, types.OutboundConnectionStatusCodeActive)
		f.processing[connDomainKey(connAccount, connRegion, "logs")] = 5
		requireConnConflict(t, h.Delete(t.Context(), connRegion, "cc-outside00001"), "cc-outside00001")
		require.Equal(t, types.OutboundConnectionStatusCodeActive, f.statusOf("cc-outside00001"))
	})
	for _, status := range []types.OutboundConnectionStatusCode{
		types.OutboundConnectionStatusCodeValidating, types.OutboundConnectionStatusCodeApproved,
		types.OutboundConnectionStatusCodeProvisioning, types.OutboundConnectionStatusCodeRejecting,
	} {
		t.Run("delete while "+string(status), func(t *testing.T) {
			h, f := newConnHandler()
			f.hold = true
			connPut(f, "cc-outside00001", nil, status)
			requireConnConflict(t, h.Delete(t.Context(), connRegion, "cc-outside00001"), string(status))
			require.Zero(t, f.calls["DeleteOutboundConnection"])
		})
	}
}

// Test_OutboundConnection_Delete checks the statuses a delete starts from.
func Test_OutboundConnection_Delete(t *testing.T) {
	for _, status := range []types.OutboundConnectionStatusCode{
		types.OutboundConnectionStatusCodePendingAcceptance, types.OutboundConnectionStatusCodeActive,
		types.OutboundConnectionStatusCodeRejected, types.OutboundConnectionStatusCodeValidationFailed,
	} {
		t.Run(string(status), func(t *testing.T) {
			h, f := newConnHandler()
			connPut(f, "cc-outside00001", nil, status)
			require.NoError(t, h.Delete(t.Context(), connRegion, "cc-outside00001"))
			requireConnDeleted(t, h, "cc-outside00001")
		})
	}
	t.Run("already deleting", func(t *testing.T) {
		h, f := newConnHandler()
		f.hold = true
		connPut(f, "cc-outside00001", nil, types.OutboundConnectionStatusCodeDeleting)
		require.NoError(t, h.Delete(t.Context(), connRegion, "cc-outside00001"))
		require.Zero(t, f.calls["DeleteOutboundConnection"])
	})
	t.Run("gone", func(t *testing.T) {
		h, f := newConnHandler()
		require.ErrorIs(t, h.Delete(t.Context(), connRegion, connFirstID), native.ErrNotFound)
		require.Zero(t, f.calls["DeleteOutboundConnection"])
	})
	t.Run("gone between the read and the delete", func(t *testing.T) {
		h, f := newConnHandler()
		connPut(f, "cc-outside00001", nil, types.OutboundConnectionStatusCodeActive)
		f.errs["DeleteOutboundConnection"] = connFault("ResourceNotFoundException", "not found")
		require.ErrorIs(t, h.Delete(t.Context(), connRegion, "cc-outside00001"), native.ErrNotFound)
	})
	t.Run("read fails", func(t *testing.T) {
		h, f := newConnHandler()
		f.errs["DescribeOutboundConnections"] = connFault("AccessDeniedException", "denied")
		requireConnRejected(t, h.Delete(t.Context(), connRegion, connFirstID), "denied")
		require.Zero(t, f.calls["DeleteOutboundConnection"])
	})
	t.Run("moved on since the read", func(t *testing.T) {
		// UnknownError is what another AWS client says AWS answers. The second is what AWS answered a live run.
		for _, fault := range []error{
			connFault("UnknownError", "the connection is PROVISIONING"),
			connFault("ValidationException", connStateRefused),
		} {
			h, f := newConnHandler()
			connPut(f, "cc-outside00001", nil, types.OutboundConnectionStatusCodeActive)
			f.errs["DeleteOutboundConnection"] = fault
			requireConnConflict(t, h.Delete(t.Context(), connRegion, "cc-outside00001"), "PROVISIONING")
		}
		h, f := newConnHandler()
		connPut(f, "cc-outside00001", nil, types.OutboundConnectionStatusCodeActive)
		f.errs["DeleteOutboundConnection"] = connFault("ValidationException", "1 validation error detected")
		err := h.Delete(t.Context(), connRegion, "cc-outside00001")
		require.ErrorContains(t, err, "1 validation error")
		var failure *native.Failure
		require.False(t, errors.As(err, &failure) && failure.Conflict, "another ValidationException isn't a conflict")
	})
	t.Run("other error", func(t *testing.T) {
		h, f := newConnHandler()
		connPut(f, "cc-outside00001", nil, types.OutboundConnectionStatusCodeActive)
		f.errs["DeleteOutboundConnection"] = errors.New("connection reset")
		require.ErrorContains(t, h.Delete(t.Context(), connRegion, "cc-outside00001"), "connection reset")
	})
}

// Test_OutboundConnection_CreateErrors checks how Create reports AWS's other errors.
func Test_OutboundConnection_CreateErrors(t *testing.T) {
	h, f := newConnHandler()
	f.errs["CreateOutboundConnection"] = errors.New("connection reset")
	_, err := h.Create(t.Context(), connRequest(connTemplate(nil)))
	require.ErrorContains(t, err, "connection reset")
	var failure *native.Failure
	require.False(t, errors.As(err, &failure), "AWS may have made the connection")

	f.errs["CreateOutboundConnection"] = connFault("ResourceAlreadyExistsException", "already exists")
	f.errs["DescribeOutboundConnections"] = errors.New("connection reset")
	_, err = h.Create(t.Context(), connRequest(connTemplate(nil)))
	require.ErrorAs(t, err, &failure, "AWS made nothing")
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
}

// Test_OutboundConnection_List checks that List leaves out deleting and deleted connections, and fails when a page
// fails rather than leave connections out.
func Test_OutboundConnection_List(t *testing.T) {
	h, f := newConnHandler()
	f.hold = true
	connPut(f, "cc-outside00001", nil, types.OutboundConnectionStatusCodeActive)
	connPut(f, "cc-outside00002", map[string]any{"ConnectionAlias": "b"}, types.OutboundConnectionStatusCodeDeleting)
	connPut(f, "cc-outside00003", map[string]any{"ConnectionAlias": "c"}, types.OutboundConnectionStatusCodePendingAcceptance)
	f.deleted["cc-outside00004"] = storedConnection("cc-outside00004", connCreateInput())
	list, err := h.List(t.Context(), connRegion)
	require.NoError(t, err)
	ids := []string{}
	for _, r := range list {
		ids = append(ids, r.Identifier)
		require.Equal(t, r.Identifier, r.Properties["ConnectionId"])
	}
	require.ElementsMatch(t, []string{"cc-outside00001", "cc-outside00003"}, ids)

	f.errs["DescribeOutboundConnections"] = errors.New("connection reset")
	_, err = h.List(t.Context(), connRegion)
	require.ErrorContains(t, err, "connection reset")
}

// Test_OutboundConnection_Update checks that an update changes nothing in AWS.
func Test_OutboundConnection_Update(t *testing.T) {
	h, f := newConnHandler()
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Region: connRegion, Identifier: connFirstID}))
	p, err := h.Progress(t.Context(), connRegion, connFirstID, native.OperationUpdate)
	require.NoError(t, err)
	require.True(t, p.Done)
	require.Empty(t, f.calls)
}

// connStub is an OpenSearch Service API that answers every call with what it holds, for answers the fake never gives.
type connStub struct {
	create      *opensearch.CreateOutboundConnectionOutput
	connections []types.OutboundConnection
	err         error
}

func (s *connStub) CreateOutboundConnection(ctx context.Context, in *opensearch.CreateOutboundConnectionInput, _ ...func(*opensearch.Options)) (*opensearch.CreateOutboundConnectionOutput, error) {
	return s.create, nil
}

func (s *connStub) DescribeOutboundConnections(ctx context.Context, in *opensearch.DescribeOutboundConnectionsInput, _ ...func(*opensearch.Options)) (*opensearch.DescribeOutboundConnectionsOutput, error) {
	return &opensearch.DescribeOutboundConnectionsOutput{Connections: s.connections}, s.err
}

func (s *connStub) DeleteOutboundConnection(ctx context.Context, in *opensearch.DeleteOutboundConnectionInput, _ ...func(*opensearch.Options)) (*opensearch.DeleteOutboundConnectionOutput, error) {
	return &opensearch.DeleteOutboundConnectionOutput{}, nil
}

// Test_OutboundConnection_OddAnswers checks answers AWS's docs allow but the fake never gives: a create with no ID,
// and a connection without a status or domains, which never matches a template and is never done.
func Test_OutboundConnection_OddAnswers(t *testing.T) {
	h := newConnTestHandler(&connStub{create: &opensearch.CreateOutboundConnectionOutput{}}, connAccountStub{})
	_, err := h.Create(t.Context(), connRequest(connTemplate(nil)))
	require.ErrorContains(t, err, "returned no ID")

	h = newConnTestHandler(&connStub{
		create:      &opensearch.CreateOutboundConnectionOutput{ConnectionId: aws.String("cc-000000000002")},
		connections: []types.OutboundConnection{{ConnectionId: aws.String(connFirstID), ConnectionAlias: aws.String("archive")}},
	}, connAccountStub{})
	found, err := h.Find(t.Context(), connRequest(connTemplate(nil)))
	require.ErrorContains(t, err, "can't tell", "a connection without domains may be the template's")
	require.Empty(t, found)
	p, err := h.Progress(t.Context(), connRegion, connFirstID, native.OperationCreate)
	require.NoError(t, err)
	require.False(t, p.Done)

	h = newConnTestHandler(&connStub{err: connFault("AccessDeniedException", "denied")}, connAccountStub{})
	_, err = h.Progress(t.Context(), connRegion, connFirstID, native.OperationCreate)
	require.ErrorContains(t, err, "denied")
	require.False(t, errors.Is(err, native.ErrNotFound))
}

// connOptionsStub records the options of each create.
type connOptionsStub struct {
	connStub
	options opensearch.Options
}

func (s *connOptionsStub) CreateOutboundConnection(ctx context.Context, in *opensearch.CreateOutboundConnectionInput, optFns ...func(*opensearch.Options)) (*opensearch.CreateOutboundConnectionOutput, error) {
	s.options = opensearch.Options{RetryMaxAttempts: 3}
	for _, fn := range optFns {
		fn(&s.options)
	}
	return &opensearch.CreateOutboundConnectionOutput{ConnectionId: aws.String(connFirstID)}, nil
}

// Test_OutboundConnection_CreateNoRetry checks that the SDK never sends the create again on its own. The call takes
// no token, so a retry after AWS made the connection could make a second one, as AWS did in live runs, or get the
// first one's ID, which Create can't tell from a new connection.
func Test_OutboundConnection_CreateNoRetry(t *testing.T) {
	stub := &connOptionsStub{}
	_, err := newConnTestHandler(stub, connAccountStub{}).Create(t.Context(), connRequest(connTemplate(nil)))
	require.NoError(t, err)
	require.Equal(t, 1, stub.options.RetryMaxAttempts)
	require.Equal(t, connRegion, stub.options.Region)
}

// connAccountStub is STS for the stubs, answering with the fake's caller.
type connAccountStub struct{}

func (connAccountStub) GetCallerIdentity(ctx context.Context, in *sts.GetCallerIdentityInput, _ ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	return &sts.GetCallerIdentityOutput{Account: aws.String(connAccount)}, nil
}

// Test_OutboundConnection_Endpoint checks that Find doesn't compare the endpoint, which AWS may leave out or return in
// its own form, so the schema makes it write-only.
func Test_OutboundConnection_Endpoint(t *testing.T) {
	request := connRequest(connTemplate(map[string]any{
		"ConnectionMode":       "VPC_ENDPOINT",
		"ConnectionProperties": map[string]any{"Endpoint": "archive.example.com"},
	}))
	for _, endpoint := range []*string{nil, aws.String("vpc-archive.us-west-2.es.amazonaws.com")} {
		listed := connListed(func(c *types.OutboundConnection) {
			c.ConnectionMode = types.ConnectionModeVpcEndpoint
			c.ConnectionProperties.Endpoint = endpoint
		})
		found, err := newConnTestHandler(&connStub{connections: []types.OutboundConnection{listed}}, connAccountStub{}).Find(t.Context(), request)
		require.NoError(t, err)
		require.Equal(t, "cc-outside00001", found)
	}
}

// Test_OutboundConnection_ReadAsListed checks that Read returns what AWS lists, filling in nothing AWS leaves out, and
// that only a search for a template that leaves out the source domain's owner asks STS for the account.
func Test_OutboundConnection_ReadAsListed(t *testing.T) {
	listed := connListed(func(c *types.OutboundConnection) {
		c.RemoteDomainInfo.AWSDomainInformation.OwnerId = nil
		c.ConnectionMode = ""
		c.ConnectionProperties = nil
	})
	accounts := &connCountingAccounts{}
	h := newConnTestHandler(&connStub{connections: []types.OutboundConnection{listed}}, accounts)
	got, err := h.Read(t.Context(), connRegion, "cc-outside00001")
	require.NoError(t, err)
	require.Equal(t, map[string]any{"AWSDomainInformation": map[string]any{"DomainName": "archive", "Region": connRegion}}, got["RemoteDomainInfo"])
	require.NotContains(t, got, "ConnectionMode")
	require.NotContains(t, got, "ConnectionProperties")
	require.Zero(t, accounts.calls)

	_, err = h.Find(t.Context(), connRequest(connTemplate(map[string]any{"LocalDomainInfo": connDomainProperty("logs", connAccount, "")})))
	require.ErrorContains(t, err, "can't tell")
	require.Zero(t, accounts.calls, "the template names the source domain's owner")

	_, err = h.Find(t.Context(), connRequest(connTemplate(nil)))
	require.ErrorContains(t, err, "can't tell")
	require.Equal(t, 1, accounts.calls)

	// Find asks STS once, though it lists the connections findReads times.
	accounts = &connCountingAccounts{}
	other := connListed(func(c *types.OutboundConnection) {
		c.RemoteDomainInfo.AWSDomainInformation.DomainName = aws.String("metrics")
	})
	found, err := newConnTestHandler(&connStub{connections: []types.OutboundConnection{other}}, accounts).Find(t.Context(), connRequest(connTemplate(nil)))
	require.NoError(t, err)
	require.Empty(t, found)
	require.Equal(t, 1, accounts.calls)

	for name, accounts := range map[string]*connCountingAccounts{
		"STS fails":      {err: errors.New("expired token")},
		"STS no account": {empty: true},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := newConnTestHandler(&connStub{connections: []types.OutboundConnection{connListed(nil)}}, accounts).Find(t.Context(), connRequest(connTemplate(nil)))
			require.Error(t, err)
			var failure *native.Failure
			require.False(t, errors.As(err, &failure), "a failed read is an error, never a rejected failure")
		})
	}
}

// connCountingAccounts is STS that counts its calls, and fails with err, or answers with no account when empty.
type connCountingAccounts struct {
	calls int
	err   error
	empty bool
}

func (c *connCountingAccounts) GetCallerIdentity(ctx context.Context, in *sts.GetCallerIdentityInput, _ ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	c.calls++
	if c.err != nil || c.empty {
		return &sts.GetCallerIdentityOutput{}, c.err
	}
	return &sts.GetCallerIdentityOutput{Account: aws.String(connAccount)}, nil
}

// connCountingStub is an API that lists connections and counts the creates sent, each of which AWS accepts.
type connCountingStub struct {
	connections []types.OutboundConnection
	creates     int
}

func (s *connCountingStub) CreateOutboundConnection(ctx context.Context, in *opensearch.CreateOutboundConnectionInput, _ ...func(*opensearch.Options)) (*opensearch.CreateOutboundConnectionOutput, error) {
	s.creates++
	return &opensearch.CreateOutboundConnectionOutput{ConnectionId: aws.String("cc-new0000001")}, nil
}

func (s *connCountingStub) DescribeOutboundConnections(ctx context.Context, in *opensearch.DescribeOutboundConnectionsInput, _ ...func(*opensearch.Options)) (*opensearch.DescribeOutboundConnectionsOutput, error) {
	return &opensearch.DescribeOutboundConnectionsOutput{Connections: s.connections}, nil
}

func (s *connCountingStub) DeleteOutboundConnection(ctx context.Context, in *opensearch.DeleteOutboundConnectionInput, _ ...func(*opensearch.Options)) (*opensearch.DeleteOutboundConnectionOutput, error) {
	return &opensearch.DeleteOutboundConnectionOutput{}, nil
}

// connListed returns a connection named archive from logs to archive, both in the caller's account and Region, as
// AWS would list it with every value set, after edit.
func connListed(edit func(c *types.OutboundConnection)) types.OutboundConnection {
	domain := func(name string) *types.DomainInformationContainer {
		return &types.DomainInformationContainer{AWSDomainInformation: &types.AWSDomainInformation{
			DomainName: aws.String(name), OwnerId: aws.String(connAccount), Region: aws.String(connRegion),
		}}
	}
	c := types.OutboundConnection{
		ConnectionId:         aws.String("cc-outside00001"),
		ConnectionAlias:      aws.String("archive"),
		ConnectionMode:       types.ConnectionModeDirect,
		ConnectionProperties: &types.ConnectionProperties{CrossClusterSearch: &types.CrossClusterSearchConnectionProperties{SkipUnavailable: types.SkipUnavailableStatusEnabled}},
		ConnectionStatus:     &types.OutboundConnectionStatus{StatusCode: types.OutboundConnectionStatusCodeActive},
		LocalDomainInfo:      domain("logs"),
		RemoteDomainInfo:     domain("archive"),
	}
	if edit != nil {
		edit(&c)
	}
	return c
}

// Test_OutboundConnection_OmittedIdentity checks that a value AWS leaves out of a listed connection is never filled
// in to match the template, and never taken as a different value either. The docs mark every field optional without
// saying what an omitted one means, so Find and a create AWS rejects as a duplicate fail with the connection named,
// send nothing, and keep the record, rather than adopt a connection that may not be the template's, or send a create
// for one that may already exist.
func Test_OutboundConnection_OmittedIdentity(t *testing.T) {
	// The template names the destination in the caller's account, as a template that leaves the owner out does.
	template := connTemplate(map[string]any{"RemoteDomainInfo": connDomainProperty("archive", connAccount, "")})
	tests := map[string]func(c *types.OutboundConnection){
		// Nicole's probe on #13837: the destination may be in another account, which AWS leaves out.
		"destination owner":  func(c *types.OutboundConnection) { c.RemoteDomainInfo.AWSDomainInformation.OwnerId = nil },
		"destination Region": func(c *types.OutboundConnection) { c.RemoteDomainInfo.AWSDomainInformation.Region = nil },
		"source owner":       func(c *types.OutboundConnection) { c.LocalDomainInfo.AWSDomainInformation.OwnerId = nil },
		"source Region":      func(c *types.OutboundConnection) { c.LocalDomainInfo.AWSDomainInformation.Region = aws.String("") },
		"destination name":   func(c *types.OutboundConnection) { c.RemoteDomainInfo.AWSDomainInformation.DomainName = nil },
		"destination":        func(c *types.OutboundConnection) { c.RemoteDomainInfo = nil },
		"alias":              func(c *types.OutboundConnection) { c.ConnectionAlias = nil },
		"status":             func(c *types.OutboundConnection) { c.ConnectionStatus = nil },
	}
	for name, edit := range tests {
		t.Run(name, func(t *testing.T) {
			stub := &connCountingStub{connections: []types.OutboundConnection{connListed(edit)}}
			h := newConnTestHandler(stub, connAccountStub{})
			found, err := h.Find(t.Context(), connRequest(template))
			require.ErrorContains(t, err, "cc-outside00001")
			require.ErrorContains(t, err, "can't tell")
			require.Empty(t, found)
			require.Zero(t, stub.creates, "nothing is sent while a listed connection may be the template's")
		})
	}

	t.Run("create while one may hold the domains", func(t *testing.T) {
		for name, edit := range map[string]func(c *types.OutboundConnection){
			"destination owner": func(c *types.OutboundConnection) { c.RemoteDomainInfo.AWSDomainInformation.OwnerId = nil },
			"mode":              func(c *types.OutboundConnection) { c.ConnectionMode = "" },
			"source Region":     func(c *types.OutboundConnection) { c.LocalDomainInfo.AWSDomainInformation.Region = nil },
		} {
			stub := &connCountingStub{connections: []types.OutboundConnection{connListed(edit)}}
			_, err := newConnTestHandler(stub, connAccountStub{}).Create(t.Context(), connRequest(template))
			requireConnConflict(t, err, `"cc-outside00001"`)
			require.Zero(t, stub.creates, name)
		}
	})

	t.Run("a value AWS returns that differs is another connection", func(t *testing.T) {
		stub := &connCountingStub{connections: []types.OutboundConnection{connListed(func(c *types.OutboundConnection) {
			c.RemoteDomainInfo.AWSDomainInformation.OwnerId = aws.String(connOtherAccount)
		})}}
		found, err := newConnTestHandler(stub, connAccountStub{}).Find(t.Context(), connRequest(template))
		require.NoError(t, err)
		require.Empty(t, found)
		require.Zero(t, stub.creates)
	})

	t.Run("a create AWS rejects for another connection with the alias", func(t *testing.T) {
		stub := &connFailingCreate{connCountingStub: connCountingStub{connections: []types.OutboundConnection{connListed(func(c *types.OutboundConnection) {
			c.LocalDomainInfo.AWSDomainInformation.OwnerId = aws.String(connOtherAccount)
			c.RemoteDomainInfo = nil
		})}}}
		_, err := newConnTestHandler(stub, connAccountStub{}).Create(t.Context(), connRequest(template))
		requireConnConflict(t, err, "a connection it doesn't list yet")
		require.Equal(t, 1, stub.creates)
	})

	t.Run("every value set matches", func(t *testing.T) {
		stub := &connCountingStub{connections: []types.OutboundConnection{connListed(nil)}}
		found, err := newConnTestHandler(stub, connAccountStub{}).Find(t.Context(), connRequest(connTemplate(nil)))
		require.NoError(t, err)
		require.Equal(t, "cc-outside00001", found)
		require.Zero(t, stub.creates)
	})

	for name, edit := range map[string]func(c *types.OutboundConnection){
		"mode":             func(c *types.OutboundConnection) { c.ConnectionMode = "" },
		"skip unavailable": func(c *types.OutboundConnection) { c.ConnectionProperties = nil },
	} {
		t.Run("settings: "+name, func(t *testing.T) {
			stub := &connCountingStub{connections: []types.OutboundConnection{connListed(edit)}}
			found, err := newConnTestHandler(stub, connAccountStub{}).Find(t.Context(), connRequest(connTemplate(map[string]any{
				"ConnectionMode":       "DIRECT",
				"ConnectionProperties": map[string]any{"CrossClusterSearch": map[string]any{"SkipUnavailable": "ENABLED"}},
			})))
			require.ErrorContains(t, err, "can't tell")
			require.Empty(t, found)
		})
	}
}

// connFailingCreate is a connCountingStub whose create AWS rejects as a duplicate.
type connFailingCreate struct {
	connCountingStub
}

func (s *connFailingCreate) CreateOutboundConnection(ctx context.Context, in *opensearch.CreateOutboundConnectionInput, _ ...func(*opensearch.Options)) (*opensearch.CreateOutboundConnectionOutput, error) {
	s.creates++
	return nil, connFault("ResourceAlreadyExistsException", "already exists")
}

// Test_OutboundConnection_UnnamedConnection checks that a connection AWS lists without its ID keeps Read, Delete, and
// Progress from reporting the connection gone: the docs mark ConnectionId optional, and it may be this one.
func Test_OutboundConnection_UnnamedConnection(t *testing.T) {
	stub := &connCountingStub{connections: []types.OutboundConnection{connListed(func(c *types.OutboundConnection) { c.ConnectionId = nil })}}
	h := newConnTestHandler(stub, connAccountStub{})
	_, err := h.Read(t.Context(), connRegion, connFirstID)
	require.ErrorContains(t, err, "without an ID")
	require.False(t, errors.Is(err, native.ErrNotFound))
	_, err = h.Progress(t.Context(), connRegion, connFirstID, native.OperationDelete)
	require.False(t, errors.Is(err, native.ErrNotFound), "a delete isn't done while the connection may be listed")
	require.Error(t, err)
	require.False(t, errors.Is(h.Delete(t.Context(), connRegion, connFirstID), native.ErrNotFound))

	// A connection that matches the template but has no ID may be the lost create's, so Find keeps the record.
	found, err := h.Find(t.Context(), connRequest(connTemplate(nil)))
	require.ErrorContains(t, err, "can't tell")
	require.Empty(t, found)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome)
	require.Zero(t, stub.creates)
}

// connCountPauses makes h record Find's pauses instead of waiting, and returns them.
func connCountPauses(h *OutboundConnection) *[]time.Duration {
	pauses := &[]time.Duration{}
	h.pause = func(ctx context.Context, d time.Duration) { *pauses = append(*pauses, d) }
	return pauses
}

// newConnTestHandler returns the handler with api and accounts, whose Find doesn't wait between reads.
func newConnTestHandler(api ConnectionAPI, accounts ConnectionAccountAPI) *OutboundConnection {
	h := NewOutboundConnection(api, accounts)
	h.pause = func(ctx context.Context, d time.Duration) {}
	return h
}

// Test_OutboundConnection_DeleteRefusedAfterRetry checks, through the real SDK client, that AWS refusing a delete for
// the connection's state is a conflict that changed nothing only when AWS answered the first attempt with it. After a
// 5xx, the first attempt may have started the delete, which moves the connection to DELETING, so the outcome is
// unknown.
func Test_OutboundConnection_DeleteRefusedAfterRetry(t *testing.T) {
	listed := pkgAnswer{status: http.StatusOK, body: `{"Connections":[{"ConnectionId":"` + connFirstID + `","ConnectionStatus":{"StatusCode":"ACTIVE"}}]}`}
	failed := pkgAnswer{status: http.StatusInternalServerError, errorType: "InternalException", body: `{"message":"internal error"}`}
	refusals := map[string]pkgAnswer{
		"ConflictException":   {status: http.StatusConflict, errorType: "ConflictException", body: `{"message":"the connection is being deleted"}`},
		"ValidationException": {status: http.StatusBadRequest, errorType: "ValidationException", body: `{"message":"Operation not allowed when the connection state is DELETING"}`},
	}
	for name, refused := range refusals {
		t.Run(name, func(t *testing.T) {
			client, c := sdkRetryingPackageAPI(listed, failed, refused)
			err := NewOutboundConnection(client, nil).Delete(t.Context(), connRegion, connFirstID)
			require.Equal(t, 3, c.calls, "the read, the first attempt, and the retry")
			var failure *native.Failure
			require.ErrorAs(t, err, &failure)
			require.False(t, failure.Conflict, "%v", err)
			require.False(t, failure.ClientError, "%v", err)
			require.Equal(t, native.OutcomeUnknown, failure.Outcome, "%v", err)
			require.Contains(t, failure.Message, "an earlier attempt may have reached AWS")

			client, c = sdkRetryingPackageAPI(listed, refused)
			err = NewOutboundConnection(client, nil).Delete(t.Context(), connRegion, connFirstID)
			require.Equal(t, 2, c.calls)
			requireConnConflict(t, err, connFirstID)
		})
	}
}
