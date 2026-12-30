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
package datazone

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/datazone"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need a DataZone domain, RADIUS_REC_DOMAIN, a project of it, RADIUS_REC_PROJECT, and a role,
// RADIUS_REC_ROLE_ARN, that is an owner of the project. DataZone takes a caller as a member of a project by its IAM
// identity, which a federation token doesn't keep, so the recordings run as the role. The term recordings also need
// two glossaries of the domain, RADIUS_REC_GLOSSARY and RADIUS_REC_OTHER_GLOSSARY, and a term of the first,
// RADIUS_REC_TERM. RADIUS_REC_GLOSSARY is named recGlossaryName.

// recGlossaryName is the name of RADIUS_REC_GLOSSARY.
const recGlossaryName = "radius-rec-13670c-glossary"

// keptToken is a handler that keeps the client token of its last create, so a test finds that create as UCP does
// after it lost it, with the record's token.
type keptToken struct {
	native.Handler
	native.DeletePreparer
	token string
}

func (k *keptToken) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	k.token = request.ClientToken
	return k.Handler.Create(ctx, request)
}

// findCreate returns a Lifecycle's Between that finds the resource the create made with properties, with only the
// permissions the schema lists for a create, as a PUT after a lost create does. AWS's search shows a new resource after
// a few seconds, so it looks again until it does. Find sends the create again with its client token, and AWS answers
// with the resource the create made. Then a lost create of the same values with another token, which never reached
// AWS, finds that resource with only the permissions the schema lists for a delete, as a DELETE does, and AWS answers
// its create sent again with ConflictException, because the name is taken, so UCP takes nothing.
func findCreate(t *testing.T, s *awsreplay.Session, h *keptToken, typeName string, properties map[string]any) func() {
	return func() {
		finder := h.Handler.(native.Finder)
		find := func() string {
			end := s.Scope(typeName, "create")
			defer end()
			for range 24 {
				found, err := finder.Find(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: properties, ClientToken: h.token, FromRecord: true})
				require.NoError(t, err)
				if found != "" {
					require.True(t, strings.HasPrefix(found, properties["DomainIdentifier"].(string)+"|"), found)
					return found
				}
				s.Wait(5 * time.Second)
			}
			require.Fail(t, "AWS's search never showed the create")
			return ""
		}
		found := find()

		end := s.Scope(typeName, "delete")
		defer end()
		_, err := finder.Find(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: properties, ClientToken: "radius-rec-13670c-outside", FromRecord: true})
		require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), found)
		require.ErrorContains(t, err, conflictCode)
	}
}

// Test_Replay_Glossary creates a disabled glossary, finds it by its name as after a lost create, and leaves it to a
// lost create that never reached AWS, then renames it and removes Status, which enables it, and deletes it, which
// disables it first, against AWS's responses.
func Test_Replay_Glossary(t *testing.T) {
	s := awsreplay.New(t, "testdata/glossary.json")
	api := datazone.NewFromConfig(s.Config(t.Context()))
	properties := map[string]any{
		"DomainIdentifier":        s.Input("RADIUS_REC_DOMAIN"),
		"OwningProjectIdentifier": s.Input("RADIUS_REC_PROJECT"),
		"Name":                    "radius-rec-13670c-sales",
		"Description":             "Radius recording",
		"Status":                  statusDisabled,
	}
	update := with(properties, map[string]any{"Name": "radius-rec-13670c-sales-2026", "Description": "Radius recording, renamed"})
	update["Status"] = nil
	h := &keptToken{Handler: NewGlossary(api), DeletePreparer: NewGlossary(api)}
	nativetest.Lifecycle{
		Handler:     h,
		Between:     findCreate(t, s, h, glossaryType, properties),
		Session:     s,
		Properties:  properties,
		Update:      update,
		WantUpdated: with(update, map[string]any{"Status": statusEnabled}),
		Poll:        5 * time.Second,
	}.Run(t)
}

// Test_Replay_GlossaryRejected creates a glossary with the name of one the domain has. AWS answers ConflictException, so
// UCP answers 400 and drops the record. A delete of a glossary AWS doesn't have reads ResourceNotFoundException, which
// is not found, so a delete removes only the record.
func Test_Replay_GlossaryRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/glossaryrejected.json")
	h := NewGlossary(datazone.NewFromConfig(s.Config(t.Context())))
	domain := s.Input("RADIUS_REC_DOMAIN")
	end := s.Scope(glossaryType, "create")
	id, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, ClientToken: "radius-rec-13670c-rejected", Properties: map[string]any{
		"DomainIdentifier":        domain,
		"OwningProjectIdentifier": s.Input("RADIUS_REC_PROJECT"),
		"Name":                    recGlossaryName,
	}})
	end()
	require.Empty(t, id, "AWS made nothing")
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "the name is taken")

	end = s.Scope(glossaryType, "delete")
	require.ErrorIs(t, h.Delete(t.Context(), awsreplay.Region, domain+"|gmissing0000"), native.ErrNotFound)
	end()
}
