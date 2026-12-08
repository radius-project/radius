// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package preflight_test

import (
	"testing"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"github.com/stretchr/testify/require"
)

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
