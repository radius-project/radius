// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package preflight_test

import (
	"testing"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"github.com/stretchr/testify/require"
)

const maskedContent = `{"properties":{"image":"x","password":{"$secure":true},` +
	`"env":[{"name":"A","value":"1"},{"name":"B","value":{"$secure":true}}],"a/b~c":{"$secure":true}}}`

// A reported body carries {"$secure":true} where a secure parameter's value
// goes. UCP pins the digest of the masked body and where the sentinels are.
func TestPinBody(t *testing.T) {
	t.Parallel()
	digest, paths, err := preflight.PinBody([]byte(maskedContent))
	require.NoError(t, err)
	want, err := preflight.Digest([]byte(maskedContent))
	require.NoError(t, err)
	require.Equal(t, want, digest, "the pin is the inputDigest-style digest of the masked body")
	require.Equal(t, []string{"/properties/a~1b~0c", "/properties/env/1/value", "/properties/password"}, paths)

	digest, paths, err = preflight.PinBody([]byte(`{"properties":{"secrets":{"name":"db-creds"}}}`))
	require.NoError(t, err)
	require.Nil(t, paths, "a secret reference is an ordinary value")
	require.NotEmpty(t, digest)

	for name, content := range map[string]string{
		"false":         `{"p":{"$secure":false}}`,
		"string":        `{"p":{"$secure":"true"}}`,
		"extra key":     `{"p":{"$secure":true,"value":"s"}}`,
		"case variant":  `{"p":{"$SECURE":true}}`,
		"whole body":    `{"$secure":true}`,
		"not an object": `[]`,
		"in array":      `{"p":[{"$secure":true,"x":1}]}`,
		"duplicate key": `{"p":1,"p":2}`,
		"invalid":       `{"p":`,
		"lossy number":  `{"p":1e3}`,
		"empty":         ``,
	} {
		_, _, err := preflight.PinBody([]byte(content))
		require.Error(t, err, name)
	}
}

// MaskedDigest replaces each secure path in a request body before digesting,
// so a callback matches its pin whatever secure value it carries, and no
// other change.
func TestMaskedDigest(t *testing.T) {
	t.Parallel()
	pin, paths, err := preflight.PinBody([]byte(maskedContent))
	require.NoError(t, err)
	plain := func(password, b, image string) []byte {
		return []byte(`{"properties":{"env":[{"name":"A","value":"1"},{"name":"B","value":` + b + `}],` +
			`"image":"` + image + `","password":` + password + `,"a/b~c":"k"}}`)
	}
	for name, body := range map[string][]byte{
		"plaintext":            plain(`"s3cret"`, `"b"`, "x"),
		"other secure values":  plain(`{"nested":["object"]}`, `2`, "x"),
		"sentinels in request": plain(`{"$secure":true}`, `{"$secure":true}`, "x"),
	} {
		got, err := preflight.MaskedDigest(body, paths)
		require.NoError(t, err, name)
		require.Equal(t, pin, got, name)
	}

	changed, err := preflight.MaskedDigest(plain(`"s3cret"`, `"b"`, "attacker"), paths)
	require.NoError(t, err)
	require.NotEqual(t, pin, changed, "a non-secure value stays bound")

	extra, err := preflight.MaskedDigest([]byte(`{"properties":{"env":[{"name":"A","value":{"$secure":true}},{"name":"B","value":"b"}],`+
		`"image":"x","password":"s","a/b~c":"k"}}`), paths)
	require.NoError(t, err)
	require.NotEqual(t, pin, extra, "a sentinel where none was approved changes the digest")

	for name, body := range map[string]string{
		"missing path":  `{"properties":{"env":[{"name":"A","value":"1"},{"name":"B","value":"b"}],"image":"x","a/b~c":"k"}}`,
		"short array":   `{"properties":{"env":[{"name":"A","value":"1"}],"image":"x","password":"s","a/b~c":"k"}}`,
		"not container": `{"properties":"x"}`,
		"invalid JSON":  `{"properties":`,
		"duplicate key": `{"properties":{},"properties":{}}`,
	} {
		_, err := preflight.MaskedDigest([]byte(body), paths)
		require.Error(t, err, name)
	}
	_, err = preflight.MaskedDigest([]byte(`{"properties":{"env":[{"value":1},{"value":2}]}}`), []string{"/properties/env/01/value"})
	require.Error(t, err, "an array index has no leading zero")
	_, err = preflight.MaskedDigest([]byte(`{"p":1}`), []string{"/p", "/p"})
	require.Error(t, err, "secure paths are distinct")

	for _, path := range []string{"", "properties", "/a~2", "/a~"} {
		require.False(t, preflight.ValidSecurePath(path), path)
	}
	for _, path := range paths {
		require.True(t, preflight.ValidSecurePath(path), path)
	}
}

// A reported body carries {"$runtime":true} where the engine fills a value
// while it runs. UCP pins the masked body and where those values are, and a
// request matches its pin whatever runtime value it carries.
func TestRuntimeValues(t *testing.T) {
	t.Parallel()
	const content = `{"properties":{"url":{"$runtime":true},"password":{"$secure":true},"list":[{"$runtime":true}],"image":"x"}}`
	pin, secure, runtime, err := preflight.PinSlotBody([]byte(content))
	require.NoError(t, err)
	require.Equal(t, []string{"/properties/password"}, secure)
	require.Equal(t, []string{"/properties/list/0", "/properties/url"}, runtime)
	_, _, err = preflight.PinBody([]byte(content))
	require.Error(t, err, "PinBody admits no runtime value")

	request := func(url, image string) []byte {
		return []byte(`{"properties":{"url":` + url + `,"password":"s3cret","list":[1],"image":"` + image + `"}}`)
	}
	for _, url := range []string{`"https://db"`, `null`, `{"a":[1]}`} {
		got, err := preflight.MaskedSlotDigest(request(url, "x"), secure, runtime)
		require.NoError(t, err, url)
		require.Equal(t, pin, got, url)
	}
	changed, err := preflight.MaskedSlotDigest(request(`"u"`, "attacker"), secure, runtime)
	require.NoError(t, err)
	require.NotEqual(t, pin, changed, "values outside the slots stay bound")
	unmasked, err := preflight.MaskedDigest(request(`"u"`, "x"), secure)
	require.NoError(t, err)
	require.NotEqual(t, pin, unmasked, "a runtime value must be masked as one")
	_, err = preflight.MaskedSlotDigest([]byte(`{"properties":{"password":"s","list":[1],"image":"x"}}`), secure, runtime)
	require.Error(t, err, "a missing runtime value is not null")
	_, err = preflight.MaskedSlotDigest(request(`"u"`, "x"), []string{"/properties"}, runtime)
	require.Error(t, err, "masked paths must not overlap")

	for name, content := range map[string]string{
		"extra key":    `{"p":{"$runtime":true,"value":"s"}}`,
		"case variant": `{"p":{"$RUNTIME":true}}`,
		"whole body":   `{"$runtime":true}`,
		"both markers": `{"p":{"$runtime":true,"$secure":true}}`,
	} {
		_, _, _, err := preflight.PinSlotBody([]byte(content))
		require.Error(t, err, name)
	}
}

// SlotValues renders each value as the deployment engine does in each render
// mode, keeping the response's object key order. concat() renders only
// strings, integers and booleans; format() renders any value.
func TestSlotValuesRender(t *testing.T) {
	t.Parallel()
	none := "<none>"
	cases := []struct {
		name, value, format, concat string
	}{
		{"string", `"a\"b"`, `a"b`, `a"b`},
		{"integer", `-42`, `-42`, `-42`},
		{"true", `true`, `True`, `True`},
		{"null", `null`, ``, none},
		{"float", `1.5`, `1.5`, none},
		{"whole float", `2.0`, `2.0`, none},
		{"empty array", `[]`, `[]`, none},
		{"ordered", `[{"z":"O'Brien","a":false},[1.5,null],{}]`, `[{'z':'O'Brien','a':false},[1.5,null],{}]`, none},
		{"escapes", `{"k":"q\"b\\n\n<&>é"}`, `{'k':'q\'b\\n\n<&>é'}`, none},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			values, err := preflight.SlotValues([]byte(`{"v":`+tc.value+`}`), []string{"/v"})
			require.NoError(t, err)
			require.Len(t, values, 1)
			for render, want := range map[string]string{model.RenderFormat: tc.format, model.RenderConcat: tc.concat} {
				got, ok := values[0].Renderings[render]
				if want == none {
					require.False(t, ok, render)
					continue
				}
				require.True(t, ok, render)
				require.Equal(t, want, got, render)
			}
		})
	}

	// Keys match exactly and a missing value differs from null.
	values, err := preflight.SlotValues([]byte(`{"a":[1,{"y":2,"x":3}],"s":"t","n":1,"z":null,"a/b":[true]}`),
		[]string{"/a", "/s", "/missing", "/S", "/a/1/x", "/n", "/z", "/a~1b/0", "/a/2", "/s/x"})
	require.NoError(t, err)
	require.Equal(t, [][]byte{[]byte(`1`), []byte(`{"x":3,"y":2}`)}, values[0].Items, "array items are canonical")
	require.Equal(t, []byte(`[1,{"x":3,"y":2}]`), preflight.CanonicalArray(values[0].Items))
	require.Equal(t, values[0].Canonical, preflight.CanonicalArray(values[0].Items))
	require.Nil(t, values[1].Items)
	require.True(t, values[1].String)
	require.Equal(t, "t", values[1].Text)
	require.Equal(t, []byte(`3`), values[4].Canonical)
	require.False(t, values[5].String, "values keep their JSON type")
	require.Empty(t, values[5].Text)
	require.Equal(t, []byte(`null`), values[6].Canonical)
	require.Equal(t, []byte(`true`), values[7].Canonical)
	for _, i := range []int{2, 3, 8, 9} {
		require.Nil(t, values[i], i)
	}
	require.Equal(t, []byte(`[]`), preflight.CanonicalArray(nil))
	_, err = preflight.SlotValues([]byte(`{"n":1}`), []string{"n"})
	require.Error(t, err, "paths are JSON Pointers")
	_, err = preflight.SlotValues([]byte(`{`), []string{"/n"})
	require.Error(t, err)
}
