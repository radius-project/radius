// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package preflight_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight/preflighttest"
)

const (
	deploymentPath = "/planes/radius/local/resourcegroups/rg/providers/Microsoft.Resources/deployments/d"
	container      = "/planes/radius/local/resourceGroups/rg/providers/Applications.Core/containers/web"
)

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func body(secret, plain string) []byte {
	return []byte(`{"properties":{"mode":"Incremental","template":{"parameters":{"p":{"type":"securestring"},"q":{"type":"string"}}},` +
		`"parameters":{"p":{"value":"` + secret + `"},"q":{"value":"` + plain + `"}},` +
		`"providerConfig":{"radius":{"type":"Radius","value":{"scope":"/planes/radius/local/resourceGroups/rg"}}}}}`)
}

func TestCanonical(t *testing.T) {
	t.Parallel()
	got, err := preflight.Canonical([]byte(" {\"b\": [1.50, true, null], \"a\": \"x\\u00e9\\n\\u0001\", \"\uFFFD\": 1, \"\U0001F600\": 2, \"Z\": {\"y\": 1, \"x\": 2}} "))
	require.NoError(t, err)
	// UTF-16 ordinal order puts U+1F600 (D83D DE00) before U+FFFD; UTF-8 byte order would not.
	require.Equal(t, "{\"Z\":{\"x\":2,\"y\":1},\"a\":\"xé\\n\\u0001\",\"b\":[1.50,true,null],\"\U0001F600\":2,\"\uFFFD\":1}", string(got))

	for name, input := range map[string]string{
		"duplicate key": `{"a":1,"a":2}`, "trailing data": `{} {}`, "invalid UTF-8": "\"\xff\"", "truncated": `{"a":`,
	} {
		_, err := preflight.Canonical([]byte(input))
		require.Error(t, err, name)
	}
}

func TestParseInput(t *testing.T) {
	t.Parallel()
	input, err := preflight.ParseInput(body("s1", "v"))
	require.NoError(t, err)
	require.Equal(t, sha(`{"mode":"Incremental","parameters":{"p":{"value":{"$secure":true}},"q":{"value":"v"}},`+
		`"providerConfig":{"radius":{"type":"Radius","value":{"scope":"/planes/radius/local/resourceGroups/rg"}}},`+
		`"template":{"parameters":{"p":{"type":"securestring"},"q":{"type":"string"}}}}`), input.Digest)
	require.Equal(t, []string{"p"}, input.SecureParameterNames)

	secret, err := preflight.ParseInput(body("s2", "v"))
	require.NoError(t, err)
	require.Equal(t, input.Digest, secret.Digest, "a secure value alone does not change the input digest")
	plain, err := preflight.ParseInput(body("s1", "w"))
	require.NoError(t, err)
	require.NotEqual(t, input.Digest, plain.Digest)

	// Provider configuration is matched ignoring ASCII case and hashed under
	// its canonical key; location and tags are not digested.
	for _, key := range []string{"providerconfig", "ProviderConfig", "PROVIDERCONFIG"} {
		radBody := strings.Replace(strings.Replace(string(body("s1", "v")), "providerConfig", key, 1),
			`{"properties"`, `{"location":"global","tags":null,"properties"`, 1)
		rad, err := preflight.ParseInput([]byte(radBody))
		require.NoError(t, err, key)
		require.Equal(t, input.Digest, rad.Digest, key)
		changed, err := preflight.ParseInput([]byte(strings.Replace(radBody, "/resourceGroups/rg", "/resourceGroups/other", 1)))
		require.NoError(t, err, key)
		require.NotEqual(t, rad.Digest, changed.Digest, "provider scope is bound for %s", key)
	}

	// The engine resolves these keys case-insensitively and digests them
	// under canonical names; nested keys keep their spelling.
	mixed, err := preflight.ParseInput([]byte(`{"Location":"global","Properties":{"Mode":"Incremental","ProviderConfig":{"a":1},` +
		`"Template":{"Parameters":{"p":{"Type":"securestring","DefaultValue":"d"}}},"Parameters":{"P":{"Value":"s"}}}}`))
	require.NoError(t, err)
	require.Equal(t, sha(`{"mode":"Incremental","parameters":{"P":{"Value":{"$secure":true}}},"providerConfig":{"a":1},`+
		`"template":{"Parameters":{"p":{"DefaultValue":{"$secure":true},"Type":"securestring"}}}}`), mixed.Digest)
	require.Equal(t, []string{"p"}, mixed.SecureParameterNames)

	// The engine digests the raw body text, so date-shaped strings and
	// decimals in any plain form are digested as written.
	literal, err := preflight.ParseInput([]byte(`{"properties":{"mode":"Incremental","template":{"a":"2020-01-01T00:00:00Z","b":"/Date(0)/",` +
		`"c":1.50,"d":0.10000000000000001,"e":0.1234567890123456789012345678,"f":100.000}}}`))
	require.NoError(t, err)
	require.Equal(t, sha(`{"mode":"Incremental","parameters":null,"providerConfig":null,"template":{"a":"2020-01-01T00:00:00Z","b":"/Date(0)/",`+
		`"c":1.50,"d":0.10000000000000001,"e":0.1234567890123456789012345678,"f":100.000}}`), literal.Digest)

	// A secure defaultValue is masked and the rest of the declaration is not;
	// supplied names match declarations case-insensitively.
	masked, err := preflight.ParseInput([]byte(`{"properties":{"mode":"Incremental","template":{"parameters":{"Pw":{"type":"SecureString","defaultValue":"d","metadata":{"x":1}},` +
		`"o":{"type":"object","defaultValue":{"k":2.5}}}},"parameters":{"pW":{"value":"s"},"o":{"value":{"a":"2020-01-01"}}}}}`))
	require.NoError(t, err)
	require.Equal(t, sha(`{"mode":"Incremental","parameters":{"o":{"value":{"a":"2020-01-01"}},"pW":{"value":{"$secure":true}}},"providerConfig":null,`+
		`"template":{"parameters":{"Pw":{"defaultValue":{"$secure":true},"metadata":{"x":1},"type":"SecureString"},"o":{"defaultValue":{"k":2.5},"type":"object"}}}}`), masked.Digest)
	require.Equal(t, []string{"Pw"}, masked.SecureParameterNames)

	// The engine reads the body with DateParseHandling.None, so timestamp-style
	// tags and strings Newtonsoft.Json would otherwise read as dates are all
	// digested as written.
	for _, tag := range []string{
		"2026-11-30T14-30-00Z", "2026-11-30T143000Z-build42", "2026-11-30T14:30:00Z-build42", "2026-11-30T14:30:00.12345678Z",
		"2026-02-30T14:30:00Z", "/Date()/", "2026-11-30T14:30:00Z", "2026-11-30T14:30:00+05:30", "2026-11-30T24:00:00Z",
		"/Date(0)/", "/Date(1700000000000+0530)/",
	} {
		tagged, err := preflight.ParseInput(body("s1", tag))
		require.NoError(t, err, tag)
		require.Equal(t, sha(`{"mode":"Incremental","parameters":{"p":{"value":{"$secure":true}},"q":{"value":"`+tag+`"}},`+
			`"providerConfig":{"radius":{"type":"Radius","value":{"scope":"/planes/radius/local/resourceGroups/rg"}}},`+
			`"template":{"parameters":{"p":{"type":"securestring"},"q":{"type":"string"}}}}`), tagged.Digest, tag)
	}

	minimal, err := preflight.ParseInput([]byte(`{"properties":{"mode":"Incremental","template":{}}}`))
	require.NoError(t, err)
	require.Equal(t, sha(`{"mode":"Incremental","parameters":null,"providerConfig":null,"template":{}}`), minimal.Digest)
	require.Empty(t, minimal.SecureParameterNames)
}

func TestParseInputRejects(t *testing.T) {
	t.Parallel()
	for name, input := range map[string]string{
		"not an object":         `[]`,
		"no properties":         `{}`,
		"extra top-level key":   `{"properties":{"mode":"Incremental","template":{}},"id":"x"}`,
		"complete mode":         `{"properties":{"mode":"Complete","template":{}}}`,
		"no mode":               `{"properties":{"template":{}}}`,
		"template link":         `{"properties":{"mode":"Incremental","templateLink":{"uri":"https://x"}}}`,
		"parameters link":       `{"properties":{"mode":"Incremental","template":{},"parametersLink":{"uri":"https://x"}}}`,
		"debug setting":         `{"properties":{"mode":"Incremental","template":{},"debugSetting":{"detailLevel":"none"}}}`,
		"string template":       `{"properties":{"mode":"Incremental","template":"{}"}}`,
		"duplicate property":    `{"properties":{"mode":"Incremental","template":{},"Template":{}}}`,
		"untyped parameter":     `{"properties":{"mode":"Incremental","template":{"parameters":{"p":{"$ref":"#/definitions/s"}}}}}`,
		"key vault reference":   `{"properties":{"mode":"Incremental","template":{"parameters":{"p":{"type":"securestring"}}},"parameters":{"p":{"reference":{"keyVault":{"id":"x"},"secretName":"s"}}}}}`,
		"duplicate parameter":   `{"properties":{"mode":"Incremental","template":{},"parameters":{"p":{"value":1},"P":{"value":2}}}}`,
		"duplicate key":         `{"properties":{"mode":"Incremental","template":{"a":1,"a":2}}}`,
		"both providerConfig":   `{"properties":{"mode":"Incremental","template":{},"providerConfig":{},"providerconfig":{}}}`,
		"non-ASCII type":        `{"properties":{"mode":"Incremental","template":{"parameters":{"p":{"type":"\u017fecurestring"}}}}}`,
		"non-ASCII name":        `{"properties":{"mode":"Incremental","template":{"parameters":{"\u212a":{"type":"string"}}}}}`,
		"exponent":              `{"properties":{"mode":"Incremental","template":{"a":1e2}}}`,
		"negative zero":         `{"properties":{"mode":"Incremental","template":{"a":-0}}}`,
		"negative zero float":   `{"properties":{"mode":"Incremental","template":{"a":-0.0}}}`,
		"int64 overflow":        `{"properties":{"mode":"Incremental","template":{"a":9223372036854775808}}}`,
		"29 digits":             `{"properties":{"mode":"Incremental","template":{"a":0.10000000000000000000000000001}}}`,
		"lone high surrogate":   `{"properties":{"mode":"Incremental","template":{"a":"\ud83d"}}}`,
		"lone low surrogate":    `{"properties":{"mode":"Incremental","template":{"a":"\ude00x"}}}`,
		"properties variants":   `{"properties":{"mode":"Incremental","template":{}},"Properties":{}}`,
		"location variants":     `{"properties":{"mode":"Incremental","template":{}},"location":"a","Location":"b"}`,
		"mode variants":         `{"properties":{"mode":"Incremental","Mode":"Incremental","template":{}}}`,
		"parameters variants":   `{"properties":{"mode":"Incremental","template":{},"parameters":{},"Parameters":{}}}`,
		"declaration variants":  `{"properties":{"mode":"Incremental","template":{"parameters":{},"PARAMETERS":{}}}}`,
		"type variants":         `{"properties":{"mode":"Incremental","template":{"parameters":{"p":{"type":"string","Type":"securestring"}}}}}`,
		"defaultValue variants": `{"properties":{"mode":"Incremental","template":{"parameters":{"p":{"type":"securestring","defaultValue":"a","DefaultValue":"b"}}}}}`,
		"value variants":        `{"properties":{"mode":"Incremental","template":{},"parameters":{"p":{"value":1,"Value":2}}}}`,
		"non-ASCII properties":  `{"propertie\u017f":{"mode":"Incremental","template":{}}}`,
		"non-ASCII declaration": `{"properties":{"mode":"Incremental","template":{"parameter\u017f":{"p":{"type":"securestring","defaultValue":"d"}}}}}`,
		"non-ASCII value":       `{"properties":{"mode":"Incremental","template":{},"parameters":{"p":{"valu\u00e9":1}}}}`,
		"config case pair":      `{"properties":{"mode":"Incremental","template":{},"PROVIDERCONFIG":{},"ProviderConfig":{}}}`,
	} {
		_, err := preflight.ParseInput([]byte(input))
		require.Error(t, err, name)
	}

}

// result returns the engine's response to body as a generic JSON object.
func result(t *testing.T, operations ...preflighttest.Operation) map[string]any {
	t.Helper()
	data, err := json.Marshal(preflighttest.Respond(deploymentPath, body("s1", "v"), operations))
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(data, &out))
	return out
}

func marshal(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	return data
}

// reseal recomputes expansionDigest after r.deployment changes.
func reseal(t *testing.T, r map[string]any) map[string]any {
	t.Helper()
	digest, err := preflight.Digest(marshal(t, r["deployment"]))
	require.NoError(t, err)
	r["expansionDigest"] = digest
	return r
}

func operation(r map[string]any) map[string]any {
	return r["deployment"].(map[string]any)["operations"].([]any)[0].(map[string]any)
}

func TestDecodeResult(t *testing.T) {
	t.Parallel()
	write := preflighttest.Op(preflight.KindWrite, container)
	write.References = []preflighttest.Reference{preflighttest.Ref(preflight.ReferenceAction, container)}
	write.References[0].ActionName = new(string)
	*write.References[0].ActionName = "connect"
	r, err := preflight.DecodeResult(marshal(t, result(t, write)))
	require.NoError(t, err)
	require.True(t, r.Complete)
	require.Equal(t, deploymentPath, r.Deployment.ID)
	require.Len(t, r.Deployment.Operations, 1)
	require.Equal(t, container, *r.Deployment.Operations[0].ID)
	require.Equal(t, "connect", *r.Deployment.Operations[0].References[0].ActionName)

	unknown := preflighttest.Op(preflight.KindWrite, container)
	unknown.ID = nil
	unknown.Unknown = &preflighttest.Unknown{Reason: "deferredName"}
	r, err = preflight.DecodeResult(marshal(t, result(t, unknown)))
	require.NoError(t, err, "an incomplete result decodes; the resolver denies it")
	require.False(t, r.Complete)

	paths := []string{
		"properties.environment", "properties.connections.db.source", "properties.list[0]['a.b']",
		`properties['it\'s']['a\\b']`, "properties['']", "properties['0'][10]",
	}
	props := preflighttest.Op(preflight.KindWrite, container)
	for _, path := range paths {
		props.References = append(props.References, preflighttest.Prop(path, container))
	}
	r, err = preflight.DecodeResult(marshal(t, result(t, props)))
	require.NoError(t, err)
	require.True(t, r.Complete)
	for i, ref := range r.Deployment.Operations[0].References {
		require.Equal(t, paths[i], *ref.Path)
		require.Nil(t, ref.Unknown)
	}

	for _, reason := range []string{"deferredValue", "secureValue", "secretReference"} {
		op := preflighttest.Op(preflight.KindWrite, container)
		op.References = []preflighttest.Reference{preflighttest.UnknownProp("properties.environment", reason)}
		r, err = preflight.DecodeResult(marshal(t, result(t, op)))
		require.NoError(t, err, reason)
		require.False(t, r.Complete, "an unknown property reference makes the result incomplete")
		require.Equal(t, reason, r.Deployment.Operations[0].References[0].Unknown.Reason)
	}
}

// An operation reports the exact request body it will send, which UCP pins
// by its canonical digest, or no body. Values the engine resolves only while
// it runs are named by runtime slots.
func TestDecodeResultBody(t *testing.T) {
	t.Parallel()
	write := preflighttest.Op(preflight.KindWrite, container).WithBody(`{ "properties": {"image": "x", "env": {"B": "2", "A": "1"}}}`)
	r, err := preflight.DecodeResult(marshal(t, result(t, write)))
	require.NoError(t, err)
	body := r.Deployment.Operations[0].Body
	require.NotNil(t, body)
	require.Equal(t, `{"properties":{"env":{"A":"1","B":"2"},"image":"x"}}`, string(body.Content))
	digest, err := preflight.Digest([]byte(`{"properties":{"image":"x","env":{"A":"1","B":"2"}}}`))
	require.NoError(t, err)
	require.Equal(t, digest, body.Digest, "the digest ignores member order and whitespace")
	require.Empty(t, body.RuntimeSlots)
	require.Nil(t, body.SecurePaths)

	secured := preflighttest.Op(preflight.KindWrite, container).WithBody(`{"properties":{"password":{"$secure":true}}}`)
	r, err = preflight.DecodeResult(marshal(t, result(t, secured)))
	require.NoError(t, err)
	require.Equal(t, []string{"/properties/password"}, r.Deployment.Operations[0].Body.SecurePaths, "secure paths come from the sentinels")

	slotted := preflighttest.Op(preflight.KindWrite, container).WithBody(`{"properties":{"url":{"$runtime":true},"host":{"$runtime":true}}}`)
	slotted.Body.RuntimeSlots = []preflighttest.RuntimeSlot{
		{Path: "/properties/url", Source: "db", Output: "/properties/url"},
		{Path: "/properties/host", Source: "db", Output: "/properties/host"},
	}
	r, err = preflight.DecodeResult(marshal(t, result(t, slotted)))
	require.NoError(t, err)
	require.Equal(t, []preflight.RuntimeSlot{
		{Path: "/properties/host", Source: "db", Output: "/properties/host"},
		{Path: "/properties/url", Source: "db", Output: "/properties/url"},
	}, r.Deployment.Operations[0].Body.RuntimeSlots, "slots are sorted by path")
	require.Nil(t, r.Deployment.Operations[0].Body.SecurePaths, "a runtime value is not secure")

	for name, change := range map[string]func(map[string]any){
		"absent": func(op map[string]any) { delete(op, "body") },
		"null":   func(op map[string]any) { op["body"] = nil },
	} {
		r := result(t, preflighttest.Op(preflight.KindWrite, container))
		change(operation(r))
		decoded, err := preflight.DecodeResult(marshal(t, reseal(t, r)))
		require.NoError(t, err, name)
		require.Nil(t, decoded.Deployment.Operations[0].Body, name)
	}

	for name, change := range map[string]func(map[string]any){
		"array content":   func(b map[string]any) { b["content"] = []any{} },
		"string content":  func(b map[string]any) { b["content"] = "{}" },
		"null content":    func(b map[string]any) { b["content"] = nil },
		"missing content": func(b map[string]any) { delete(b, "content") },
		"malformed secure": func(b map[string]any) {
			b["content"] = map[string]any{"p": map[string]any{"$secure": true, "value": "s3cret"}}
		},
		"missing slots": func(b map[string]any) { delete(b, "runtimeSlots") },
		"null slots":    func(b map[string]any) { b["runtimeSlots"] = nil },
		"extra field":   func(b map[string]any) { b["value"] = "x" },
		"slot path": func(b map[string]any) {
			withSlots(b, map[string]any{"path": "properties.url", "source": "db", "output": "/url"})
		},
		"slot source": func(b map[string]any) {
			withSlots(b, map[string]any{"path": "/properties/url", "source": "", "output": "/url"})
		},
		"slot output": func(b map[string]any) {
			withSlots(b, map[string]any{"path": "/properties/url", "source": "db", "output": "url"})
		},
		"slot extra field": func(b map[string]any) {
			withSlots(b, map[string]any{"path": "/properties/url", "source": "db", "output": "/url", "x": 1})
		},
		"runtime value without slot": func(b map[string]any) {
			b["content"] = map[string]any{"properties": map[string]any{"url": map[string]any{"$runtime": true}}}
		},
		"duplicate slot": func(b map[string]any) {
			slot := map[string]any{"path": "/properties/url", "source": "db", "output": "/url"}
			withSlots(b, slot, slot)
		},
		"malformed runtime value": func(b map[string]any) {
			b["content"] = map[string]any{"properties": map[string]any{"url": map[string]any{"$runtime": true, "value": "x"}}}
			b["runtimeSlots"] = []any{map[string]any{"path": "/properties/url", "source": "db", "output": "/url"}}
		},
		"not an object":     func(b map[string]any) { b["content"] = 1 },
		"slot not object":   func(b map[string]any) { b["runtimeSlots"] = []any{"properties.url"} },
		"slots not an list": func(b map[string]any) { b["runtimeSlots"] = map[string]any{} },
	} {
		r := result(t, preflighttest.Op(preflight.KindWrite, container))
		change(operation(r)["body"].(map[string]any))
		_, err := preflight.DecodeResult(marshal(t, reseal(t, r)))
		require.Error(t, err, name)
	}
}

// A combined runtime slot has exactly parts and a render mode. Each part is
// exactly literal text or an operation's output. The decoder rejects any
// other shape, so each combined value has one form.
func TestDecodeResultCombinedSlots(t *testing.T) {
	t.Parallel()
	ref := func(source, output string) map[string]any { return map[string]any{"source": source, "output": output} }
	text := func(s string) map[string]any { return map[string]any{"text": s} }
	combined := func(render string, parts ...map[string]any) map[string]any {
		items := make([]any, len(parts))
		for i, p := range parts {
			items[i] = p
		}
		slot := map[string]any{"path": "/properties/url", "parts": items}
		if render != "" {
			slot["render"] = render
		}
		return slot
	}
	decode := func(slots ...map[string]any) ([]preflight.RuntimeSlot, error) {
		r := result(t, preflighttest.Op(preflight.KindWrite, container))
		withSlots(operation(r)["body"].(map[string]any), slots...)
		decoded, err := preflight.DecodeResult(marshal(t, reseal(t, r)))
		if err != nil {
			return nil, err
		}
		return decoded.Deployment.Operations[0].Body.RuntimeSlots, nil
	}

	slots, err := decode(combined("format", text("Server="), ref("db", "/properties/host"), text(";Password="), ref("list", "/password")))
	require.NoError(t, err)
	require.Equal(t, []preflight.RuntimeSlot{{Path: "/properties/url", Render: "format", Parts: []preflight.SlotPart{
		{Text: "Server="}, {Source: "db", Output: "/properties/host"}, {Text: ";Password="}, {Source: "list", Output: "/password"},
	}}}, slots)
	slots, err = decode(combined("concat", text(""), ref("db", "/a"), ref("db", "/b")))
	require.NoError(t, err, "empty text is valid in concat mode")
	require.Equal(t, []preflight.SlotPart{{}, {Source: "db", Output: "/a"}, {Source: "db", Output: "/b"}}, slots[0].Parts)
	maxParts := make([]map[string]any, model.MaxSlotParts)
	for i := range maxParts {
		maxParts[i] = ref("db", "/a")
	}
	_, err = decode(combined("concat", maxParts...))
	require.NoError(t, err)

	tooMany := append(maxParts, ref("db", "/a"))
	tooManyRefs := make([]map[string]any, 0, model.MaxBodySlots/model.MaxSlotParts+1)
	for range model.MaxBodySlots/model.MaxSlotParts + 1 {
		tooManyRefs = append(tooManyRefs, combined("concat", maxParts...))
	}
	for name, slot := range map[string]map[string]any{
		"no render":           combined("", ref("db", "/a")),
		"unknown render":      combined("join", ref("db", "/a")),
		"render not a string": {"path": "/properties/url", "parts": []any{ref("db", "/a")}, "render": 1},
		"whole value render":  {"path": "/properties/url", "source": "db", "output": "/a", "render": "format"},
		"parts and source":    {"path": "/properties/url", "source": "db", "parts": []any{ref("db", "/a")}, "render": "format"},
		"unknown slot field":  {"path": "/properties/url", "parts": []any{ref("db", "/a")}, "render": "format", "x": 1},
		"null parts":          {"path": "/properties/url", "parts": nil, "render": "format"},
		"no ref":              combined("format", text("a")),
		"adjacent text":       combined("format", text("a"), text("b"), ref("db", "/a")),
		"empty text format":   combined("format", text(""), ref("db", "/a")),
		"too many parts":      combined("concat", tooMany...),
		"text and source":     combined("format", map[string]any{"text": "a", "source": "db", "output": "/a"}),
		"unknown part field":  combined("format", map[string]any{"source": "db", "output": "/a", "x": 1}),
		"empty part":          combined("format", map[string]any{}),
		"empty part source":   combined("format", ref("", "/a")),
		"text not a string":   combined("format", map[string]any{"text": 1}, ref("db", "/a")),
		"part not object":     {"path": "/properties/url", "parts": []any{"db"}, "render": "format"},
	} {
		_, err := decode(slot)
		require.Error(t, err, name)
	}
	r := result(t, preflighttest.Op(preflight.KindWrite, container))
	body := operation(r)["body"].(map[string]any)
	properties := map[string]any{}
	items := make([]any, len(tooManyRefs))
	for i, slot := range tooManyRefs {
		path := fmt.Sprintf("u%d", i)
		properties[path] = map[string]any{"$runtime": true}
		slot["path"] = "/properties/" + path
		items[i] = slot
	}
	body["content"] = map[string]any{"properties": properties}
	body["runtimeSlots"] = items
	_, err = preflight.DecodeResult(marshal(t, reseal(t, r)))
	require.Error(t, err, "a body reads at most model.MaxBodySlots outputs")
}

// withSlots gives a body one runtime value at /properties/url and slots.
func withSlots(b map[string]any, slots ...map[string]any) {
	b["content"] = map[string]any{"properties": map[string]any{"url": map[string]any{"$runtime": true}}}
	items := make([]any, len(slots))
	for i, slot := range slots {
		items[i] = slot
	}
	b["runtimeSlots"] = items
}

func TestDecodeResultRejects(t *testing.T) {
	t.Parallel()
	nested := func(depth int) preflighttest.Operation {
		op := preflighttest.Op(preflight.KindWrite, container)
		for range depth {
			parent := preflighttest.Op(preflight.KindNestedDeployment, deploymentPath)
			parent.Children = []preflighttest.Operation{op}
			op = parent
		}
		return op
	}
	many := make([]preflighttest.Operation, preflight.MaxOperations+1)
	for i := range many {
		many[i] = preflighttest.Op(preflight.KindRead, container)
	}
	cases := map[string]func(t *testing.T) []byte{
		"missing field": func(t *testing.T) []byte {
			r := result(t, preflighttest.Op(preflight.KindWrite, container))
			delete(operation(r), "extension")
			return marshal(t, reseal(t, r))
		},
		"extra field": func(t *testing.T) []byte {
			r := result(t, preflighttest.Op(preflight.KindWrite, container))
			operation(r)["condition"] = true
			return marshal(t, reseal(t, r))
		},
		"extra top-level field": func(t *testing.T) []byte {
			r := result(t)
			r["warnings"] = []any{}
			return marshal(t, r)
		},
		"duplicate field": func(t *testing.T) []byte {
			data := marshal(t, result(t))
			return []byte(strings.Replace(string(data), `"complete":true`, `"complete":true,"complete":true`, 1))
		},
		"unknown kind": func(t *testing.T) []byte {
			r := result(t, preflighttest.Op(preflight.KindWrite, container))
			operation(r)["kind"] = "delete"
			return marshal(t, reseal(t, r))
		},
		"unknown method": func(t *testing.T) []byte {
			r := result(t, preflighttest.Op(preflight.KindWrite, container))
			operation(r)["method"] = "PATCH"
			return marshal(t, reseal(t, r))
		},
		"unknown reference kind": func(t *testing.T) []byte {
			op := preflighttest.Op(preflight.KindWrite, container)
			op.References = []preflighttest.Reference{preflighttest.Ref("write", container)}
			return marshal(t, result(t, op))
		},
		"unknown reason": func(t *testing.T) []byte {
			op := preflighttest.Op(preflight.KindWrite, container)
			op.ID, op.Unknown = nil, &preflighttest.Unknown{Reason: "other"}
			return marshal(t, result(t, op))
		},
		"missing reference path": func(t *testing.T) []byte {
			op := preflighttest.Op(preflight.KindWrite, container)
			op.References = []preflighttest.Reference{preflighttest.Prop("properties.environment", container)}
			r := result(t, op)
			delete(operation(r)["references"].([]any)[0].(map[string]any), "path")
			return marshal(t, reseal(t, r))
		},
		"missing reference unknown": func(t *testing.T) []byte {
			op := preflighttest.Op(preflight.KindWrite, container)
			op.References = []preflighttest.Reference{preflighttest.Ref(preflight.ReferenceRead, container)}
			r := result(t, op)
			delete(operation(r)["references"].([]any)[0].(map[string]any), "unknown")
			return marshal(t, reseal(t, r))
		},
		"extra reference field": func(t *testing.T) []byte {
			op := preflighttest.Op(preflight.KindWrite, container)
			op.References = []preflighttest.Reference{preflighttest.Prop("properties.environment", container)}
			r := result(t, op)
			operation(r)["references"].([]any)[0].(map[string]any)["value"] = container
			return marshal(t, reseal(t, r))
		},
		"path on a read reference": func(t *testing.T) []byte {
			op := preflighttest.Op(preflight.KindWrite, container)
			ref := preflighttest.Ref(preflight.ReferenceRead, container)
			ref.Path = new(string)
			*ref.Path = "properties.environment"
			op.References = []preflighttest.Reference{ref}
			return marshal(t, result(t, op))
		},
		"unknown on a dependency reference": func(t *testing.T) []byte {
			op := preflighttest.Op(preflight.KindWrite, container)
			ref := preflighttest.Ref(preflight.ReferenceDependency, container)
			ref.ID, ref.Unknown = nil, &preflighttest.Unknown{Reason: "deferredValue"}
			op.References = []preflighttest.Reference{ref}
			return marshal(t, result(t, op))
		},
		"property without path": func(t *testing.T) []byte {
			op := preflighttest.Op(preflight.KindWrite, container)
			op.References = []preflighttest.Reference{preflighttest.Ref(preflight.ReferenceProperty, container)}
			return marshal(t, result(t, op))
		},
		"property with action name": func(t *testing.T) []byte {
			op := preflighttest.Op(preflight.KindWrite, container)
			ref := preflighttest.Prop("properties.environment", container)
			ref.ActionName = new(string)
			*ref.ActionName = "connect"
			op.References = []preflighttest.Reference{ref}
			return marshal(t, result(t, op))
		},
		"property with id and unknown": func(t *testing.T) []byte {
			op := preflighttest.Op(preflight.KindWrite, container)
			ref := preflighttest.Prop("properties.environment", container)
			ref.Unknown = &preflighttest.Unknown{Reason: "deferredValue"}
			op.References = []preflighttest.Reference{ref}
			return marshal(t, result(t, op))
		},
		"property without id or unknown": func(t *testing.T) []byte {
			op := preflighttest.Op(preflight.KindWrite, container)
			ref := preflighttest.Prop("properties.environment", container)
			ref.ID = nil
			op.References = []preflighttest.Reference{ref}
			return marshal(t, result(t, op))
		},
		"property with operation reason": func(t *testing.T) []byte {
			op := preflighttest.Op(preflight.KindWrite, container)
			op.References = []preflighttest.Reference{preflighttest.UnknownProp("properties.environment", "deferredName")}
			return marshal(t, result(t, op))
		},
		"complete with unknown property": func(t *testing.T) []byte {
			op := preflighttest.Op(preflight.KindWrite, container)
			op.References = []preflighttest.Reference{preflighttest.UnknownProp("properties.environment", "secureValue")}
			r := result(t, op)
			r["complete"] = true
			return marshal(t, r)
		},
		"null operations": func(t *testing.T) []byte {
			r := result(t)
			r["deployment"].(map[string]any)["operations"] = nil
			return marshal(t, reseal(t, r))
		},
		"null complete": func(t *testing.T) []byte {
			r := result(t)
			r["complete"] = nil
			return marshal(t, r)
		},
		"unpinned digest": func(t *testing.T) []byte {
			r := result(t)
			r["inputDigest"] = "sha256:ABC"
			return marshal(t, r)
		},
		"expansion digest mismatch": func(t *testing.T) []byte {
			r := result(t, preflighttest.Op(preflight.KindWrite, container))
			operation(r)["id"] = container + "x"
			return marshal(t, r)
		},
		"complete with unknown": func(t *testing.T) []byte {
			op := preflighttest.Op(preflight.KindWrite, container)
			op.ID, op.Unknown = nil, &preflighttest.Unknown{Reason: "deferredName"}
			r := result(t, op)
			r["complete"] = true
			return marshal(t, r)
		},
		"incomplete without unknown": func(t *testing.T) []byte {
			r := result(t, preflighttest.Op(preflight.KindWrite, container))
			r["complete"] = false
			return marshal(t, r)
		},
		"null id without unknown": func(t *testing.T) []byte {
			op := preflighttest.Op(preflight.KindWrite, container)
			op.ID = nil
			return marshal(t, result(t, op))
		},
		"id with unknown": func(t *testing.T) []byte {
			op := preflighttest.Op(preflight.KindWrite, container)
			op.Unknown = &preflighttest.Unknown{Reason: "deferredName"}
			return marshal(t, result(t, op))
		},
		"too deep":       func(t *testing.T) []byte { return marshal(t, result(t, nested(preflight.MaxDepth))) },
		"too many":       func(t *testing.T) []byte { return marshal(t, result(t, many...)) },
		"not JSON":       func(t *testing.T) []byte { return []byte("<html>") },
		"trailing data":  func(t *testing.T) []byte { return append(marshal(t, result(t)), []byte("{}")...) },
		"array response": func(t *testing.T) []byte { return []byte("[]") },
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := preflight.DecodeResult(data(t))
			require.Error(t, err)
		})
	}
	_, err := preflight.DecodeResult(marshal(t, result(t, nested(preflight.MaxDepth-1))))
	require.NoError(t, err, "nesting at the limit decodes")

	for _, path := range []string{
		"", "environment", "Properties.environment", "properties.", "properties..a", "properties.1a", "properties.a-b",
		"properties['a']", "properties['a.b", `properties['it's']`, `properties['a\b']`, "properties[01]", "properties[-1]",
		"properties[a]", `properties["a.b"]`, "properties.a ", "properties.environment" + strings.Repeat("[0]", preflight.MaxPathBytes),
	} {
		op := preflighttest.Op(preflight.KindWrite, container)
		op.References = []preflighttest.Reference{preflighttest.Prop(path, container)}
		_, err := preflight.DecodeResult(marshal(t, result(t, op)))
		require.Error(t, err, "path %q", path)
	}
}

func TestClientPreflight(t *testing.T) {
	t.Parallel()
	request := body("s1", "v")
	server := preflighttest.NewServer(t, func(w http.ResponseWriter, req preflighttest.Request) {
		preflighttest.JSON(w, http.StatusOK, preflighttest.Respond(deploymentPath, req.Body, []preflighttest.Operation{
			preflighttest.Op(preflight.KindWrite, container),
		}))
	})
	client, err := preflight.NewClient(server.URL+"/", http.DefaultTransport, 0)
	require.NoError(t, err)
	r, err := client.Preflight(t.Context(), deploymentPath, request, nil)
	require.NoError(t, err)
	input, err := preflight.ParseInput(request)
	require.NoError(t, err)
	require.Equal(t, input.Digest, r.InputDigest)
	require.Equal(t, []preflighttest.Request{{
		Method: http.MethodPost, Path: deploymentPath + "/preflight", Query: "api-version=2020-10-01",
		ContentType: "application/json", Body: request,
	}}, server.Requests())
}

func TestClientPreflightFailures(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		handle func(w http.ResponseWriter, req preflighttest.Request)
		code   string
		status int
	}{
		"invalid": {
			handle: func(w http.ResponseWriter, _ preflighttest.Request) { preflighttest.InvalidDeployment(w, "Invalid") },
			status: http.StatusBadRequest, code: "Invalid",
		},
		"side effect blocked": {
			handle: func(w http.ResponseWriter, _ preflighttest.Request) {
				preflighttest.InvalidDeployment(w, "PreflightSideEffectBlocked")
			},
			status: http.StatusBadRequest, code: "PreflightSideEffectBlocked",
		},
		"server error": {
			handle: func(w http.ResponseWriter, _ preflighttest.Request) { w.WriteHeader(http.StatusInternalServerError) },
			status: http.StatusInternalServerError,
		},
		"accepted": {
			handle: func(w http.ResponseWriter, req preflighttest.Request) {
				preflighttest.JSON(w, http.StatusAccepted, preflighttest.Respond(deploymentPath, req.Body, nil))
			},
			status: http.StatusAccepted,
		},
		"redirect": {
			handle: func(w http.ResponseWriter, _ preflighttest.Request) {
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(http.StatusTemporaryRedirect)
			},
			status: http.StatusTemporaryRedirect,
		},
		"not JSON": {handle: func(w http.ResponseWriter, req preflighttest.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_ = json.NewEncoder(w).Encode(preflighttest.Respond(deploymentPath, req.Body, nil))
		}},
		"malformed": {handle: func(w http.ResponseWriter, _ preflighttest.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"inputDigest":`))
		}},
		"too large": {handle: func(w http.ResponseWriter, _ preflighttest.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"pad":"` + strings.Repeat("x", preflight.MaxResponseBytes) + `"}`))
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := preflighttest.NewServer(t, tc.handle)
			client, err := preflight.NewClient(server.URL, http.DefaultTransport, 30*time.Second)
			require.NoError(t, err)
			_, err = client.Preflight(t.Context(), deploymentPath, body("s1", "v"), nil)
			require.Error(t, err)
			var rejected *preflight.RejectedError
			if tc.status != 0 {
				require.True(t, errors.As(err, &rejected), err)
				require.Equal(t, tc.status, rejected.StatusCode)
				require.Equal(t, tc.code, rejected.Code)
			} else {
				require.False(t, errors.As(err, &rejected), err)
			}
			require.Len(t, server.Requests(), 1, "the client neither retries nor follows redirects")
		})
	}
}

func TestClientPreflightCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	server := preflighttest.NewServer(t, func(_ http.ResponseWriter, _ preflighttest.Request) {
		cancel()
		<-release
	})
	client, err := preflight.NewClient(server.URL, http.DefaultTransport, 30*time.Second)
	require.NoError(t, err)
	_, err = client.Preflight(ctx, deploymentPath, body("s1", "v"), nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, server.Requests(), 1)
}

func TestNewClientRejectsEndpoints(t *testing.T) {
	t.Parallel()
	for _, endpoint := range []string{"", "bicep-de:6443", "ftp://bicep-de", "https://user@bicep-de", "https://bicep-de?x=1", "https:///path",
		// No TCP connection can reach a destination port outside 1-65535.
		"http://bicep-de:66443", "http://bicep-de:65536", "http://bicep-de:0", "https://bicep-de:00000", "http://bicep-de:99999999999999999999"} {
		_, err := preflight.NewClient(endpoint, http.DefaultTransport, 0)
		require.Error(t, err, endpoint)
	}
	// An omitted or empty port uses the scheme's default; Go's dialer accepts leading zeros.
	for _, endpoint := range []string{"http://bicep-de", "https://bicep-de:", "http://bicep-de:1", "https://bicep-de:65535", "http://bicep-de:06443"} {
		_, err := preflight.NewClient(endpoint, http.DefaultTransport, 0)
		require.NoError(t, err, endpoint)
	}
	_, err := preflight.NewClient("https://bicep-de.radius-system.svc:6443", nil, 0)
	require.Error(t, err)
}

// deVectors are generated by the deployment engine; see their source field.
type deVectors struct {
	ProviderConfigInputs []struct {
		Name        string `json:"name"`
		Body        string `json:"body"`
		Canonical   string `json:"canonical"`
		InputDigest string `json:"inputDigest"`
	} `json:"providerConfigInputs"`
	Inputs []struct {
		Name                 string   `json:"name"`
		Body                 string   `json:"body"`
		InputDigest          string   `json:"inputDigest"`
		ExpansionDigest      string   `json:"expansionDigest"`
		SecureParameterNames []string `json:"secureParameterNames"`
	} `json:"inputs"`
	Rejected []struct {
		Name   string `json:"name"`
		Body   string `json:"body"`
		Status int    `json:"status"`
	} `json:"rejected"`
	Digests []struct {
		Name      string `json:"name"`
		JSON      string `json:"json"`
		Canonical string `json:"canonical"`
		Digest    string `json:"digest"`
	} `json:"digests"`
	Response   string `json:"response"`
	Properties []struct {
		Name     string `json:"name"`
		Body     string `json:"body"`
		Response string `json:"response"`
	} `json:"properties"`
}

func TestDeploymentEngineVectors(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("testdata/de_vectors.json")
	require.NoError(t, err)
	var vectors deVectors
	require.NoError(t, json.Unmarshal(data, &vectors))
	require.NotEmpty(t, vectors.Inputs)
	require.NotEmpty(t, vectors.Rejected)
	require.NotEmpty(t, vectors.Digests)
	require.NotEmpty(t, vectors.ProviderConfigInputs)
	for _, v := range vectors.ProviderConfigInputs {
		input, err := preflight.ParseInput([]byte(v.Body))
		require.NoError(t, err, v.Name)
		require.Equal(t, sha(v.Canonical), v.InputDigest, v.Name)
		require.Equal(t, v.InputDigest, input.Digest, v.Name)
	}

	result, err := preflight.DecodeResult([]byte(vectors.Response))
	require.NoError(t, err)
	digests := map[string]string{}
	for _, v := range vectors.Inputs {
		input, err := preflight.ParseInput([]byte(v.Body))
		require.NoError(t, err, v.Name)
		require.Equal(t, v.InputDigest, input.Digest, v.Name)
		require.ElementsMatch(t, v.SecureParameterNames, input.SecureParameterNames, v.Name)
		if v.Name != "providerconfig-lowercase-azure" {
			require.Equal(t, v.ExpansionDigest, result.ExpansionDigest, v.Name)
		}
		digests[v.Name] = input.Digest
	}
	// rad's lowercase providerconfig is bound: it digests as providerConfig
	// does, and changing it changes the digest.
	require.Equal(t, digests["base"], digests["providerconfig-lowercase"])
	require.NotEqual(t, digests["providerconfig-absent"], digests["providerconfig-lowercase"])
	require.NotEqual(t, digests["providerconfig-lowercase"], digests["providerconfig-lowercase-azure"])
	require.Equal(t, digests["keys-mixed-case"], digests["keys-mixed-case-secret-changed"], "a secure Value is masked")
	// The engine rejects the 400 bodies too. It accepts the 200 bodies, but
	// UCP cannot match how it reads them, so UCP denies them.
	for _, v := range vectors.Rejected {
		require.Contains(t, []int{http.StatusOK, http.StatusBadRequest}, v.Status, v.Name)
		_, err := preflight.ParseInput([]byte(v.Body))
		require.Error(t, err, v.Name)
	}
	refs := result.Deployment.Operations[1].References
	require.Equal(t, preflight.ReferenceProperty, refs[0].Kind)
	require.Equal(t, "properties.environment", *refs[0].Path)

	require.Len(t, vectors.Properties, 2)
	for _, v := range vectors.Properties {
		input, err := preflight.ParseInput([]byte(v.Body))
		require.NoError(t, err, v.Name)
		r, err := preflight.DecodeResult([]byte(v.Response))
		require.NoError(t, err, v.Name)
		require.Equal(t, input.Digest, r.InputDigest, v.Name)
		ref := r.Deployment.Operations[len(r.Deployment.Operations)-1].References[0]
		switch v.Name {
		case "property-literal":
			require.True(t, r.Complete)
			require.NotNil(t, ref.ID)
		case "property-secure":
			require.False(t, r.Complete, "a secure-derived id is unknown")
			require.Equal(t, "secureValue", ref.Unknown.Reason)
		}
	}
	for _, v := range vectors.Digests {
		canonical, err := preflight.Canonical([]byte(v.JSON))
		require.NoError(t, err, v.Name)
		require.Equal(t, v.Canonical, string(canonical), v.Name)
		digest, err := preflight.Digest([]byte(v.JSON))
		require.NoError(t, err, v.Name)
		require.Equal(t, v.Digest, digest, v.Name)
	}
}

// TestParseInputWideBodies checks accepted and duplicate-key bodies near the
// routed body limit, including duplicates at the last member.
func TestParseInputWideBodies(t *testing.T) {
	t.Parallel()
	const keys, parameters = 200_000, 70_000
	var object, declared, supplied strings.Builder
	for i := range keys {
		fmt.Fprintf(&object, `"k%d":0,`, i)
	}
	for i := range parameters {
		typ := "string"
		if i%2 == 0 {
			typ = "secureString"
		}
		fmt.Fprintf(&declared, `"p%d":{"type":%q},`, i, typ)
		fmt.Fprintf(&supplied, `"P%d":{"value":"v"},`, i)
	}
	wide := func(object, declared, supplied string) string {
		return `{"properties":{"mode":"Incremental","template":{"object":{` + strings.TrimSuffix(object, ",") +
			`},"parameters":{` + strings.TrimSuffix(declared, ",") + `}},"parameters":{` + strings.TrimSuffix(supplied, ",") + `}}}`
	}
	for name, tc := range map[string]struct {
		body  string
		valid bool
	}{
		"wide object":                  {body: wide(object.String(), "", ""), valid: true},
		"duplicate key last":           {body: wide(object.String()+`"k0":1`, "", "")},
		"many parameters":              {body: wide("", declared.String(), supplied.String()), valid: true},
		"duplicate declaration last":   {body: wide("", declared.String()+`"P0":{"type":"string"}`, "")},
		"duplicate supplied name last": {body: wide("", declared.String(), supplied.String()+`"p0":{"value":"v"}`)},
	} {
		require.LessOrEqual(t, len(tc.body), 4<<20, name)
		_, err := preflight.ParseInput([]byte(tc.body))
		if tc.valid {
			require.NoError(t, err, name)
		} else {
			require.ErrorContains(t, err, "duplicate", name)
		}
	}
}

// deSlotVectors is deployment engine #746's
// tests/DeploymentEngine.FunctionalTests/Datasets/ucp-runtime-slot-vectors.json
// at 77e9c981, byte for byte: complete preflight reports whose consumer
// takes values from a source write's or a child deployment's output.
type deSlotVectors struct {
	DeploymentID string `json:"deploymentId"`
	Cases        []struct {
		Name               string          `json:"name"`
		Request            json.RawMessage `json:"request"`
		Report             json.RawMessage `json:"report"`
		ConsumerBodyDigest string          `json:"consumerBodyDigest"`
	} `json:"cases"`
}

// The engine's runtime slot reports decode strictly: the slots are sorted by
// their escaped JSON Pointers, each names the output exactly as the engine
// reported its key case, and each source is the operation the consumer
// depends on. The consumer's digest is the engine's.
func TestDeploymentEngineRuntimeSlotVectors(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("testdata/de_runtime_slot_vectors.json")
	require.NoError(t, err)
	require.Equal(t, "sha256:ef0c5a29cfaa9a6b03847ac9f65ec282bf8687cb02a22e94f064dc6ef2e27ce9", sha(string(data)), "the fixture is the engine's file unchanged")
	var vectors deSlotVectors
	require.NoError(t, json.Unmarshal(data, &vectors))

	const (
		source = "/planes/radius/local/resourceGroups/rg/providers/Radius.Core/applications/source"
		child  = "/planes/radius/local/resourceGroups/rg/providers/Microsoft.Resources/deployments/child"
	)
	want := map[string]struct {
		sourceKind string
		sourceID   string
		slots      []preflight.RuntimeSlot
	}{
		"resource-properties": {sourceKind: preflight.KindWrite, sourceID: source, slots: []preflight.RuntimeSlot{
			{Path: "/properties/a~1b~0/0", Output: "/properties/Host"},
			{Path: "/properties/url", Output: "/properties/host"},
		}},
		"module-output": {sourceKind: preflight.KindNestedDeployment, sourceID: child, slots: []preflight.RuntimeSlot{
			{Path: "/properties/url", Output: "/properties/outputs/endpoint/value"},
		}},
	}
	require.Len(t, vectors.Cases, len(want))
	for _, v := range vectors.Cases {
		t.Run(v.Name, func(t *testing.T) {
			t.Parallel()
			w, ok := want[v.Name]
			require.True(t, ok)
			input, err := preflight.ParseInput(v.Request)
			require.NoError(t, err)
			result, err := preflight.DecodeResult(v.Report)
			require.NoError(t, err)
			require.Equal(t, result.InputDigest, input.Digest)
			require.True(t, result.Complete)
			require.Equal(t, vectors.DeploymentID, result.Deployment.ID)

			ops := map[string]preflight.Operation{}
			for _, op := range result.Deployment.Operations {
				ops[op.OperationID] = op
			}
			var consumer preflight.Operation
			for _, op := range result.Deployment.Operations {
				if op.Body != nil && len(op.Body.RuntimeSlots) > 0 {
					consumer = op
				}
			}
			require.NotNil(t, consumer.Body)
			require.Len(t, consumer.DependsOn, 1)
			src := ops[consumer.DependsOn[0]]
			require.Equal(t, w.sourceKind, src.Kind)
			require.NotNil(t, src.ID)
			require.Equal(t, w.sourceID, *src.ID)
			require.Empty(t, src.Body.RuntimeSlots)
			require.Len(t, consumer.References, 1)
			require.Equal(t, preflight.ReferenceDependency, consumer.References[0].Kind)
			require.Equal(t, w.sourceID, *consumer.References[0].ID)

			slots := make([]preflight.RuntimeSlot, len(w.slots))
			for i, s := range w.slots {
				slots[i] = preflight.RuntimeSlot{Path: s.Path, Source: src.OperationID, Output: s.Output}
			}
			require.Equal(t, slots, consumer.Body.RuntimeSlots)
			require.Equal(t, v.ConsumerBodyDigest, consumer.Body.Digest)
			require.Empty(t, consumer.Body.SecurePaths)
		})
	}
}
