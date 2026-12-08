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
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/quicksight"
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

// membershipTemplate returns a template that adds the dashboard dash-1 to the folder sales.
func membershipTemplate() map[string]any {
	return map[string]any{"AwsAccountId": account, "FolderId": "sales", "MemberType": "DASHBOARD", "MemberId": "dash-1"}
}

// aliasTemplate returns a template for the alias live of the template report, pointing to version 2.
func aliasTemplate() map[string]any {
	return map[string]any{"AwsAccountId": account, "TemplateId": "report", "AliasName": "live", "TemplateVersionNumber": float64(2)}
}

func Test_Suite_FolderMembership(t *testing.T) {
	runMembershipSuite(t, func(*fakeAPI) {})
}

// Test_Suite_FolderMembershipWithoutIDs runs the suite against AWS answers that leave out each member's optional
// MemberId, which the API reference allows, so the handler finds members by their ARN.
func Test_Suite_FolderMembershipWithoutIDs(t *testing.T) {
	runMembershipSuite(t, func(f *fakeAPI) { f.noMemberID = true })
}

func runMembershipSuite(t *testing.T, configure func(*fakeAPI)) {
	properties := membershipTemplate()
	nativetest.Run(t, nativetest.Suite{
		TypeName:    folderMembershipType,
		Schema:      readFile(t, "aws-quicksight-foldermembership.json"),
		Metadata:    readFile(t, "aws-quicksight-foldermembership.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			f := newFakeAPI(store)
			configure(f)
			h := NewFolderMembership(f)
			h.wait = noWait
			return h
		},
		Properties: properties,
		Identifier: strings.Join([]string{account, "sales", "DASHBOARD", "dash-1"}, "|"),
		// Every property is create-only, so a deploy of the same template is the only update.
		Changed:          properties,
		CreateOnlyChange: with(properties, map[string]any{"MemberId": "dash-2"}),
		Invalid: []map[string]any{
			with(properties, map[string]any{"MemberType": "REPORT"}),
			with(properties, map[string]any{"MemberType": "DATASOURCE", "MemberId": "source-1"}),
			with(properties, map[string]any{"MemberType": "TOPIC", "MemberId": "topic-1"}),
			with(properties, map[string]any{"FolderId": "sales folder"}),
			with(properties, map[string]any{"AwsAccountId": "1234"}),
			with(properties, map[string]any{"MemberId": 7}),
			with(properties, map[string]any{"MemberId": strings.Repeat("a", maxIDLength+1)}),
		},
		IdentifierProperties: func(identifier string) map[string]any {
			id, err := parseMembershipID(identifier)
			require.NoError(t, err)
			return map[string]any{"AwsAccountId": id.account, "FolderId": id.folder, "MemberType": string(id.kind), "MemberId": id.member}
		},
		API: membershipAPI,
	})
}

func Test_Suite_TemplateAlias(t *testing.T) {
	runAliasSuite(t, nil)
}

// Test_Suite_TemplateAliasSparse runs the suite against AWS answers that leave out the alias's optional Arn, which the
// API reference allows. An answer without the optional TemplateVersionNumber can't confirm a change, so that is checked
// in Test_TemplateAlias_VersionNotConfirmed and Test_TemplateAlias_SparseAnswer instead.
func Test_Suite_TemplateAliasSparse(t *testing.T) {
	runAliasSuite(t, func(f *fakeAPI) { f.noAliasArn = true })
}

// runAliasSuite runs the suite with a fake configure changes, when it is set.
func runAliasSuite(t *testing.T, configure func(*fakeAPI)) {
	nativetest.Run(t, aliasSuite(t, configure))
}

// aliasSuite returns the template alias suite with a fake configure changes, when it is set.
func aliasSuite(t *testing.T, configure func(*fakeAPI)) nativetest.Suite {
	properties := aliasTemplate()
	return nativetest.Suite{
		TypeName:    templateAliasType,
		Schema:      readFile(t, "aws-quicksight-templatealias.json"),
		Metadata:    readFile(t, "aws-quicksight-templatealias.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			f := newFakeAPI(store)
			if configure != nil {
				configure(f)
			}
			h := NewTemplateAlias(f)
			h.wait = noWait
			return h
		},
		Properties:       properties,
		Identifier:       strings.Join([]string{account, "report", "live"}, "|"),
		Changed:          with(properties, map[string]any{"TemplateVersionNumber": float64(3)}),
		CreateOnlyChange: with(properties, map[string]any{"AliasName": "staging"}),
		Invalid: []map[string]any{
			with(properties, map[string]any{"AliasName": "$LATEST"}),
			with(properties, map[string]any{"AliasName": "live alias"}),
			with(properties, map[string]any{"TemplateId": strings.Repeat("a", maxTemplateIDLength+1)}),
			with(properties, map[string]any{"TemplateVersionNumber": float64(0)}),
			with(properties, map[string]any{"TemplateVersionNumber": 1.5}),
			with(properties, map[string]any{"TemplateVersionNumber": "2"}),
		},
		IdentifierProperties: func(identifier string) map[string]any {
			id, err := parseAliasID(identifier)
			require.NoError(t, err)
			return map[string]any{"AwsAccountId": id.account, "TemplateId": id.template, "AliasName": id.alias}
		},
		API: aliasAPI,
	}
}

func Test_InRegion(t *testing.T) {
	opts := quicksight.Options{}
	inRegion("eu-west-2")(&opts)
	require.Equal(t, "eu-west-2", opts.Region)
}

func Test_Sleep(t *testing.T) {
	sleep(t.Context(), time.Millisecond)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	start := time.Now()
	sleep(ctx, time.Hour)
	require.Less(t, time.Since(start), time.Minute, "a context that ends stops the wait")
}

// Test_CreateProgress_Canceled checks that a create's progress reads nothing once its context is canceled, before the
// first read or during a wait between reads, and returns the cancellation.
func Test_CreateProgress_Canceled(t *testing.T) {
	for _, cancelAfter := range []int{0, 1, 3} {
		ctx, cancel := context.WithCancel(t.Context())
		if cancelAfter == 0 {
			cancel()
		}
		reads := 0
		wait := func(context.Context, time.Duration) {
			if reads == cancelAfter {
				cancel()
			}
		}
		_, err := createProgress(ctx, wait, func(context.Context) error {
			reads++
			return native.ErrNotFound
		})
		cancel()
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, cancelAfter, reads, "no read after the context is canceled")
	}
}
