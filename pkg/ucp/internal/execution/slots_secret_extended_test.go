// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"bytes"
	"errors"
	"net/http"
	"strings"
	"testing"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/stretchr/testify/require"
)

// The MAC of a secret output binds the record, operation, output and kind,
// each length-prefixed, so evidence never matches in another context.
func TestSlotMACDomainSeparation(t *testing.T) {
	t.Parallel()
	base := slotMAC(testSlotKey, "rec", "op", "/password", slotValueKind, []byte(`"v"`))
	require.True(t, strings.HasPrefix(base, "hmac-sha256:"))
	require.Equal(t, base, slotMAC(testSlotKey, "rec", "op", "/password", slotValueKind, []byte(`"v"`)))
	others := map[string]string{
		"key":        slotMAC(bytes.Repeat([]byte{8}, MinSlotKeyBytes), "rec", "op", "/password", slotValueKind, []byte(`"v"`)),
		"record":     slotMAC(testSlotKey, "rec2", "op", "/password", slotValueKind, []byte(`"v"`)),
		"operation":  slotMAC(testSlotKey, "rec", "op2", "/password", slotValueKind, []byte(`"v"`)),
		"output":     slotMAC(testSlotKey, "rec", "op", "/user", slotValueKind, []byte(`"v"`)),
		"kind":       slotMAC(testSlotKey, "rec", "op", "/password", renderedKind(model.RenderFormat), []byte(`"v"`)),
		"value":      slotMAC(testSlotKey, "rec", "op", "/password", slotValueKind, []byte(`"w"`)),
		"boundaries": slotMAC(testSlotKey, "re", "cop", "/password", slotValueKind, []byte(`"v"`)),
		"public":     publicDigest(nil, []byte(`"v"`)),
	}
	for name, mac := range others {
		require.NotEqual(t, base, mac, name)
	}
	require.NotEqual(t, slotMAC(testSlotKey, "r", "o", "/p", renderedKind(model.RenderFormat), []byte("x")),
		slotMAC(testSlotKey, "r", "o", "/p", renderedKind(model.RenderConcat), []byte("x")), "render modes are distinct kinds")
	require.Nil(t, usableSlotKey(testSlotKey[:MinSlotKeyBytes-1]))
}

// slotCase evidence: "db" is a write whose outputs are public; "list" is a
// list action whose outputs are secret.
var (
	dbRef   = func(output string) model.SlotPart { return model.SlotPart{Source: "db", Output: output} }
	listRef = func(output string) model.SlotPart {
		return model.SlotPart{Source: "list", Action: "listSecrets", Output: output}
	}
	textPart = func(s string) model.SlotPart { return model.SlotPart{Text: s} }
)

// pinnedEvidence pins the evidence slots read from responses, keyed by
// source, as the callback finalizers do; see vectorEvidence.
func pinnedEvidence(slots []model.BodySlot, responses map[string]string) outputEvidence {
	raw := map[string][]byte{}
	for source, response := range responses {
		raw[source] = []byte(response)
	}
	sources := map[model.SlotRef]string{{Source: "db"}: "db", {Source: "list", Action: "listSecrets"}: "list"}
	return vectorEvidence(renderedVectorReport{slots: slots, sources: sources}, raw)
}

// A combined slot's value matches only the approved text with each output's
// pinned rendering in its place. Array concat joins arrays one level.
func TestCheckCombinedSlots(t *testing.T) {
	t.Parallel()
	responses := map[string]string{
		"db": `{"host":"redis","port":6379,"tls":true,"ratio":1.5,"name":"name",` +
			`"o":{"z":"O'Brien","a":false},"a":[[2,1],null,{}],"s":"str"}`,
		"list": `{"password":"p@ss","b":[[4],3],"e":[]}`,
	}
	conn := model.BodySlot{Render: model.RenderFormat, Parts: []model.SlotPart{
		textPart("Server="), dbRef("/host"), textPart(";Password="), listRef("/password"),
	}}
	hostPort := model.BodySlot{Render: model.RenderConcat, Parts: []model.SlotPart{dbRef("/host"), textPart(":"), dbRef("/port")}}
	arrays := model.BodySlot{Render: model.RenderConcat, Parts: []model.SlotPart{dbRef("/a"), listRef("/b")}}
	cases := []struct {
		name  string
		slot  model.BodySlot
		value string
		ok    bool
	}{
		{"mixed host and secret", conn, `"Server=redis;Password=p@ss"`, true},
		{"literal mismatch", conn, `"server=redis;Password=p@ss"`, false},
		{"secret part mismatch", conn, `"Server=redis;Password=p@sx"`, false},
		{"trailing text", conn, `"Server=redis;Password=p@ss!"`, false},
		{"short", conn, `"Server=redis;Password="`, false},
		{"not a string", conn, `["Server=redis;Password=p@ss"]`, false},
		{"string and integer", hostPort, `"redis:6379"`, true},
		{"format boolean", model.BodySlot{Render: model.RenderFormat, Parts: []model.SlotPart{textPart("tls="), dbRef("/tls")}}, `"tls=True"`, true},
		{"concat float", model.BodySlot{Render: model.RenderConcat, Parts: []model.SlotPart{textPart("r="), dbRef("/ratio")}}, `"r=1.5"`, false},
		{"format object", model.BodySlot{Render: model.RenderFormat, Parts: []model.SlotPart{textPart("o="), dbRef("/o")}}, `"o={'z':'O'Brien','a':false}"`, true},
		{"empty text concat", model.BodySlot{Render: model.RenderConcat, Parts: []model.SlotPart{textPart(""), dbRef("/host"), dbRef("/name")}}, `"redisname"`, true},
		{"missing output", model.BodySlot{Render: model.RenderConcat, Parts: []model.SlotPart{textPart("x"), dbRef("/missing")}}, `"x"`, false},
		{"arrays", arrays, `[[2,1],null,{},[4],3]`, true},
		{"arrays reordered", arrays, `[[2,1],null,{},3,[4]]`, false},
		{"arrays short", arrays, `[[2,1],null,{},[4]]`, false},
		{"arrays long", arrays, `[[2,1],null,{},[4],3,3]`, false},
		{"arrays as a string", arrays, `"[[2,1],null,{},[4],3]"`, false},
		{"empty arrays", model.BodySlot{Render: model.RenderConcat, Parts: []model.SlotPart{listRef("/e"), listRef("/e")}}, `[]`, true},
		{"array then string", model.BodySlot{Render: model.RenderConcat, Parts: []model.SlotPart{dbRef("/a"), dbRef("/s")}}, `[[2,1],null,{},"str"]`, false},
		{"text forces string mode", model.BodySlot{Render: model.RenderConcat, Parts: []model.SlotPart{textPart(""), dbRef("/a"), listRef("/b")}}, `[[2,1],null,{},[4],3]`, false},
		{"whole secret", model.BodySlot{Source: "list", Action: "listSecrets", Output: "/password"}, `"p@ss"`, true},
		{"whole secret mismatch", model.BodySlot{Source: "list", Action: "listSecrets", Output: "/password"}, `"p@sx"`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			slot := tc.slot
			slot.Path = "/v"
			err := checkSlots(t.Context(), model.ApprovedBody{Slots: []model.BodySlot{slot}}, []byte(`{"v":`+tc.value+`}`),
				pinnedEvidence([]model.BodySlot{slot}, responses))
			if tc.ok {
				require.NoError(t, err)
				return
			}
			slotErr, ok := errors.AsType[*slotEvidenceError](err)
			require.True(t, ok, "%v", err)
			require.Equal(t, "/v", slotErr.Path)
			require.NotContains(t, err.Error(), "p@ss")
		})
	}
}

func TestValidBodySlotsCombined(t *testing.T) {
	t.Parallel()
	const src = "/planes/radius/local/resourceGroups/dev/providers/Applications.Core/containers/db"
	bodies := []model.ApprovedBody{{Method: http.MethodPut, Target: src}}
	ref := model.SlotPart{Source: src, Output: "/properties/host"}
	text := func(s string) model.SlotPart { return model.SlotPart{Text: s} }
	many := make([]model.SlotPart, model.MaxSlotParts+1)
	for i := range many {
		many[i] = ref
	}
	tests := map[string]struct {
		slot model.BodySlot
		ok   bool
	}{
		"format":                      {model.BodySlot{Parts: []model.SlotPart{ref, text(":"), ref}, Render: model.RenderFormat}, true},
		"concat empty text":           {model.BodySlot{Parts: []model.SlotPart{text(""), ref}, Render: model.RenderConcat}, true},
		"format empty text":           {model.BodySlot{Parts: []model.SlotPart{text(""), ref}, Render: model.RenderFormat}, false},
		"secret list ref":             {model.BodySlot{Parts: []model.SlotPart{{Source: src, Action: "listSecrets", Output: "/password"}}, Render: model.RenderConcat}, true},
		"no render":                   {model.BodySlot{Parts: []model.SlotPart{ref}}, false},
		"whole value with render":     {model.BodySlot{Source: src, Output: "/properties/host", Render: model.RenderFormat}, false},
		"no ref":                      {model.BodySlot{Parts: []model.SlotPart{text("a")}, Render: model.RenderFormat}, false},
		"too many parts":              {model.BodySlot{Parts: many, Render: model.RenderFormat}, false},
		"text and ref":                {model.BodySlot{Parts: []model.SlotPart{{Text: "a", Source: src, Output: "/x"}}, Render: model.RenderFormat}, false},
		"unwritten source":            {model.BodySlot{Parts: []model.SlotPart{{Source: src + "x", Output: "/x"}}, Render: model.RenderFormat}, false},
		"read source":                 {model.BodySlot{Source: src + "x", SourceKind: model.SlotSourceRead, Output: "/x"}, true},
		"read of a written source":    {model.BodySlot{Source: src, SourceKind: model.SlotSourceRead, Output: "/x"}, false},
		"read with an action":         {model.BodySlot{Source: src + "x", SourceKind: model.SlotSourceRead, Action: "listSecrets", Output: "/x"}, false},
		"read off the Radius plane":   {model.BodySlot{Source: "/planes/aws/aws/accounts/1/regions/r/providers/AWS.S3/Bucket/b", SourceKind: model.SlotSourceRead, Output: "/x"}, false},
		"unknown source kind":         {model.BodySlot{Source: src, SourceKind: "other", Output: "/x"}, false},
		"text with a source kind":     {model.BodySlot{Parts: []model.SlotPart{{Text: "a", SourceKind: model.SlotSourceRead}, ref}, Render: model.RenderFormat}, false},
		"combined with a source kind": {model.BodySlot{SourceKind: model.SlotSourceRead, Parts: []model.SlotPart{ref}, Render: model.RenderFormat}, false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tt.slot.Path = "/properties/url"
			err := validBodySlots(model.ApprovedBody{Slots: []model.BodySlot{tt.slot}}, bodies)
			require.Equal(t, tt.ok, err == nil, "%v", err)
		})
	}
}
