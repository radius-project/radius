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
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/datazone"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// Test_Replay_GlossaryTerm creates a term that is a kind of another term, finds it by its glossary and name as after a
// lost create, and leaves it to a lost create that never reached AWS, then moves it to another glossary, renames it, and removes its relations and Status, which enables it,
// and deletes it, which disables it first, against AWS's responses.
func Test_Replay_GlossaryTerm(t *testing.T) {
	s := awsreplay.New(t, "testdata/glossaryterm.json")
	api := datazone.NewFromConfig(s.Config(t.Context()))
	properties := map[string]any{
		"DomainIdentifier":   s.Input("RADIUS_REC_DOMAIN"),
		"GlossaryIdentifier": s.Input("RADIUS_REC_GLOSSARY"),
		"Name":               "radius-rec-13670c-revenue",
		"ShortDescription":   "Money earned",
		"LongDescription":    "Money the business earns from sales",
		"Status":             statusDisabled,
		"TermRelations":      map[string]any{"IsA": []any{s.Input("RADIUS_REC_TERM")}},
	}
	update := with(properties, map[string]any{
		"GlossaryIdentifier": s.Input("RADIUS_REC_OTHER_GLOSSARY"),
		"Name":               "radius-rec-13670c-income",
		"ShortDescription":   "Money in",
		"LongDescription":    "Money the business takes in",
	})
	update["Status"], update["TermRelations"] = nil, nil
	h := &keptToken{Handler: NewGlossaryTerm(api), DeletePreparer: NewGlossaryTerm(api)}
	nativetest.Lifecycle{
		Handler:     h,
		Between:     findCreate(t, s, h, termType, properties),
		Session:     s,
		Properties:  properties,
		Update:      update,
		WantUpdated: with(update, map[string]any{"Status": statusEnabled, "TermRelations": nil}),
		Poll:        5 * time.Second,
	}.Run(t)
}

// Test_Replay_GlossaryTermRejected creates a term in a glossary AWS doesn't have. AWS answers
// ResourceNotFoundException, so UCP answers 400 and drops the record. A delete of a term AWS doesn't have reads
// ResourceNotFoundException, which is not found, so a delete removes only the record.
func Test_Replay_GlossaryTermRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/glossarytermrejected.json")
	h := NewGlossaryTerm(datazone.NewFromConfig(s.Config(t.Context())))
	domain := s.Input("RADIUS_REC_DOMAIN")
	end := s.Scope(termType, "create")
	id, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, ClientToken: "radius-rec-13670c-rejected", Properties: map[string]any{
		"DomainIdentifier":   domain,
		"GlossaryIdentifier": "gmissing0000",
		"Name":               "radius-rec-13670c-revenue",
	}})
	end()
	require.Empty(t, id, "AWS made nothing")
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), notFoundCode)

	end = s.Scope(termType, "delete")
	require.ErrorIs(t, h.Delete(t.Context(), awsreplay.Region, domain+"|tmissing0000"), native.ErrNotFound)
	end()
}
