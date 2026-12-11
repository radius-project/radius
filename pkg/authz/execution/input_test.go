/*
Copyright 2026 The Radius Authors.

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

package execution

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	core "github.com/radius-project/radius/pkg/corerp/api/v20231001preview"
	"github.com/stretchr/testify/require"
)

func TestInputHashBindsEffectiveHeaders(t *testing.T) {
	for _, header := range []string{"Content-Type", "X-Ms-Arm-Resource-System-Data"} {
		t.Run(header, func(t *testing.T) {
			hash := func(values ...string) (string, error) {
				req := httptest.NewRequest(http.MethodPost, testPath+"?api-version=2023-10-01-preview", strings.NewReader(`{"includeIcons":true}`))
				for _, value := range values {
					req.Header.Add(header, value)
				}
				in, err := InputFromRequest(req, "", 1024)
				if err != nil {
					return "", err
				}
				return in.Hash()
			}
			absent, err := hash()
			require.NoError(t, err)
			value := "application/json"
			if header != "Content-Type" {
				value = `{"lastModifiedBy":"alice"}`
			}
			present, err := hash(value)
			require.NoError(t, err)
			require.NotEqual(t, absent, present)
			_, err = hash(value, value)
			require.ErrorIs(t, err, ErrInvalidInput)
		})
	}
}

func TestInputRejectsMutableRecipe(t *testing.T) {
	for _, recipe := range []*RecipeReference{
		{}, {Reference: "registry/recipe:latest"}, {Reference: "registry/recipe@sha256:bad"},
	} {
		in := testInput(approvedBody)
		in.Recipe = recipe
		_, err := in.Hash()
		require.ErrorIs(t, err, ErrInvalidInput)
	}
}

func TestInputHashBindsResolvedRecipeParameters(t *testing.T) {
	in := testInput(approvedBody)
	in.Recipe = &RecipeReference{Reference: "registry/recipe@sha256:" + strings.Repeat("a", 64)}
	in.RecipeParameters = []byte(`{"name":"approved","count":1}`)
	a, err := in.Hash()
	require.NoError(t, err)
	in.RecipeParameters = []byte(`{"count":1, "name":"approved"}`)
	b, err := in.Hash()
	require.NoError(t, err)
	require.Equal(t, a, b)
	in.RecipeParameters = []byte(`{"name":"substituted","count":1}`)
	b, err = in.Hash()
	require.NoError(t, err)
	require.NotEqual(t, a, b)
	in.RecipeParameters = nil
	absent, err := in.Hash()
	require.NoError(t, err)
	in.RecipeParameters = []byte(`{}`)
	empty, err := in.Hash()
	require.NoError(t, err)
	require.NotEqual(t, absent, empty)
	in.RecipeParameters = []byte(`{"name":1,"name":2}`)
	_, err = in.Hash()
	require.ErrorIs(t, err, ErrInvalidInput)
	in.RecipeParameters = []byte(`{}`)
	in.Recipe = nil
	_, err = in.Hash()
	require.ErrorIs(t, err, ErrInvalidInput)
}

func TestInputHashPreservesDecoderNumericDistinctions(t *testing.T) {
	var integer, decimal core.ManualScalingExtension
	require.NoError(t, json.Unmarshal([]byte(`{"replicas":1}`), &integer))
	require.Error(t, json.Unmarshal([]byte(`{"replicas":1.0}`), &decimal))
	a, err := testInput(`{"replicas":1}`).Hash()
	require.NoError(t, err)
	b, err := testInput(`{"replicas":1.0}`).Hash()
	require.NoError(t, err)
	require.NotEqual(t, a, b)
}

const testPath = "/planes/radius/local/resourceGroups/rg/providers/Applications.Core/containers/frontend"

func testInput(body string) Input {
	return Input{Method: http.MethodPut, Path: testPath, APIVersion: "2023-10-01-preview", Body: []byte(body)}
}

func TestCanonicalJSON(t *testing.T) {
	t.Parallel()
	longValue := strings.Repeat("x", maxInlineJSONBytes)
	cases := map[string]string{
		`{"b":{"d":1.50,"c":-0},"a":"\u00e9\n"}`: `{"a":"é\n","b":{"c":-0,"d":1.50}}`,
		" [ 100 , 1e2 , 0.001 , -12E+0 , 0e9 ] ": `[100,1e2,0.001,-12E+0,0e9]`,
		`{"\u0061":true,"A":null,"é":false}`:     `{"a":true,"A":null,"é":false}`,
		`"\"\\\/\b\f\n\r\t\u0001\u2028"`:         "\"\\\"\\\\/\\b\\f\\n\\r\\t\\u0001\u2028\"",
		`"\ud83d\ude00"`:                         `"😀"`,
		`1.000e-007`:                             `1.000e-007`,
		`{}`:                                     `{}`,
		`[]`:                                     `[]`,
		`[1,{"b":[true,{},2],"a":null},[],3]`:    `[1,{"a":null,"b":[true,{},2]},[],3]`,
		`[0,{"z":"` + longValue + `","a":1},["` + longValue + `"],true]`: `[0,{"a":1,"z":"` + longValue + `"},["` + longValue + `"],true]`,
	}
	for in, want := range cases {
		got, err := CanonicalJSON([]byte(in))
		require.NoError(t, err, in)
		require.Equal(t, want, string(got), in)
	}
}

func TestCanonicalJSONRejectsAmbiguousEncodings(t *testing.T) {
	t.Parallel()
	deep := strings.Repeat("[", maxJSONDepth+1) + strings.Repeat("]", maxJSONDepth+1)
	for name, in := range map[string]string{
		"duplicate key":         `{"a":1,"a":1}`,
		"escaped duplicate key": `{"a":1,"\u0061":2}`,
		"nested duplicate key":  `{"x":[{"k":1,"k":2}]}`,
		"invalid utf8":          "\"\xff\"",
		"lone high surrogate":   `"\ud800"`,
		"lone low surrogate":    `"\udc00"`,
		"reversed surrogates":   `"\ude00\ud83d"`,
		"byte order mark":       "\ufeff{}",
		"trailing value":        `{} {}`,
		"leading zero":          `01`,
		"bare fraction":         `1.`,
		"bare exponent":         `1e`,
		"plus sign":             `+1`,
		"nan":                   `NaN`,
		"comment":               `{} // c`,
		"single quotes":         `{'a':1}`,
		"trailing comma":        `[1,]`,
		"control character":     "\"a\x01\"",
		"unknown escape":        `"\x"`,
		"huge exponent":         `1e99999999999`,
		"empty":                 ` `,
		"too deep":              deep,
		"vertical tab space":    "\v{}",
	} {
		_, err := CanonicalJSON([]byte(in))
		require.ErrorIs(t, err, ErrInvalidInput, name)
	}
}

func TestCanonicalJSONNestedAllocation(t *testing.T) {
	const size = 32 * 1024
	input := func(depth int) []byte {
		return []byte(strings.Repeat(`{"value":`, depth) +
			`"` + strings.Repeat("x", size-depth*10-2) + `"` + strings.Repeat("}", depth))
	}
	allocated := func(data []byte) int64 {
		require.Len(t, data, size)
		canonical, err := CanonicalJSON(data)
		require.NoError(t, err)
		require.Equal(t, data, canonical)
		return testing.Benchmark(func(b *testing.B) {
			for b.Loop() {
				if _, err := CanonicalJSON(data); err != nil {
					b.Fatal(err)
				}
			}
		}).AllocedBytesPerOp()
	}
	shallow := allocated(input(1))
	nested := allocated(input(maxJSONDepth))
	t.Logf("canonical JSON bytes/op: shallow=%d nested=%d", shallow, nested)
	require.Less(t, nested, shallow*4, "nested objects must not copy their entire subtree at every level")
}

func TestCanonicalJSONContainerArrayAllocation(t *testing.T) {
	allocated := func(element string) int64 {
		data := []byte("[" + strings.TrimSuffix(strings.Repeat(element+",", 4096), ",") + "]")
		canonical, err := CanonicalJSON(data)
		require.NoError(t, err)
		require.Equal(t, data, canonical)
		return testing.Benchmark(func(b *testing.B) {
			for b.Loop() {
				if _, err := CanonicalJSON(data); err != nil {
					b.Fatal(err)
				}
			}
		}).AllocedBytesPerOp()
	}
	scalars := allocated("-1")
	for _, element := range []string{"{}", "[]", "[-1]", `{"a":0}`} {
		containers := allocated(element)
		relativeSize := int64((len(element) + 2) / 3)
		t.Logf("%s bytes/op=%d scalar bytes/op=%d", element, containers, scalars)
		require.Less(t, containers, scalars*relativeSize*8,
			"small containers must not retain separate value and separator nodes")
	}
}

func TestInputHashNormalizesOnlyInsignificantEncoding(t *testing.T) {
	t.Parallel()
	base, err := testInput(`{"properties":{"image":"nginx","replicas":1},"location":"global"}`).Hash()
	require.NoError(t, err)
	require.True(t, ValidInputHash(base))
	require.True(t, strings.HasPrefix(base, InputHashPrefix))

	reordered, err := testInput(" {\n \"location\" : \"global\",\"properties\":{\"replicas\":1,\"image\":\"\\u006eginx\"}}\r\n").Hash()
	require.NoError(t, err)
	require.Equal(t, base, reordered)

	for name, in := range map[string]Input{
		"body":        testInput(`{"properties":{"image":"evil","replicas":1},"location":"global"}`),
		"method":      {Method: http.MethodPatch, Path: testPath, APIVersion: "2023-10-01-preview", Body: []byte(`{"properties":{"image":"nginx","replicas":1},"location":"global"}`)},
		"path":        {Method: http.MethodPut, Path: testPath + "2", APIVersion: "2023-10-01-preview", Body: []byte(`{"properties":{"image":"nginx","replicas":1},"location":"global"}`)},
		"path case":   {Method: http.MethodPut, Path: strings.ToLower(testPath), APIVersion: "2023-10-01-preview", Body: []byte(`{"properties":{"image":"nginx","replicas":1},"location":"global"}`)},
		"api version": {Method: http.MethodPut, Path: testPath, APIVersion: "2025-08-01-preview", Body: []byte(`{"properties":{"image":"nginx","replicas":1},"location":"global"}`)},
	} {
		hash, err := in.Hash()
		require.NoError(t, err, name)
		require.NotEqual(t, base, hash, name)
	}

	absent, err := Input{Method: http.MethodDelete, Path: testPath, APIVersion: "2023-10-01-preview"}.Hash()
	require.NoError(t, err)
	null, err := Input{Method: http.MethodDelete, Path: testPath, APIVersion: "2023-10-01-preview", Body: []byte("null")}.Hash()
	require.NoError(t, err)
	require.NotEqual(t, absent, null)
}

func TestInputRejectsAmbiguousRoutes(t *testing.T) {
	t.Parallel()
	valid := testInput(`{}`)
	for name, mutate := range map[string]func(*Input){
		"lowercase method":   func(in *Input) { in.Method = "put" },
		"read method":        func(in *Input) { in.Method = http.MethodGet },
		"empty path":         func(in *Input) { in.Path = "" },
		"relative path":      func(in *Input) { in.Path = "planes/radius" },
		"trailing slash":     func(in *Input) { in.Path = testPath + "/" },
		"empty segment":      func(in *Input) { in.Path = "/planes//radius" },
		"dot segment":        func(in *Input) { in.Path = "/planes/./radius" },
		"dot dot segment":    func(in *Input) { in.Path = "/planes/radius/../aws" },
		"percent encoding":   func(in *Input) { in.Path = "/planes/radius/local%2Fx" },
		"query in path":      func(in *Input) { in.Path = testPath + "?api-version=x" },
		"fragment in path":   func(in *Input) { in.Path = testPath + "#x" },
		"backslash":          func(in *Input) { in.Path = `/planes\radius` },
		"space":              func(in *Input) { in.Path = "/planes/ radius" },
		"non ascii":          func(in *Input) { in.Path = "/planes/rädius" },
		"empty api version":  func(in *Input) { in.APIVersion = "" },
		"api version symbol": func(in *Input) { in.APIVersion = "2023&x=1" },
		"invalid body":       func(in *Input) { in.Body = []byte(`{"a":1,"a":2}`) },
	} {
		in := valid
		mutate(&in)
		_, err := in.Hash()
		require.ErrorIs(t, err, ErrInvalidInput, name)
	}
}

func TestInputFromRequest(t *testing.T) {
	t.Parallel()
	const base = "/apis/api.ucp.dev/v1alpha3"
	body := `{"properties":{}}`
	req := httptest.NewRequest(http.MethodPut, base+testPath+"?api-version=2023-10-01-preview", strings.NewReader(body))
	in, err := InputFromRequest(req, base, 1024)
	require.NoError(t, err)
	require.Equal(t, Input{Method: http.MethodPut, Path: testPath, APIVersion: "2023-10-01-preview", Body: []byte(body)}, in)
	restored, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	require.Equal(t, body, string(restored), "handlers must still receive the hashed body")

	noBase := httptest.NewRequest(http.MethodDelete, testPath+"?api-version=2023-10-01-preview", nil)
	in, err = InputFromRequest(noBase, "", 1024)
	require.NoError(t, err)
	require.Empty(t, in.Body)

	for name, target := range map[string]string{
		"missing base":          testPath + "?api-version=2023-10-01-preview",
		"missing api version":   base + testPath,
		"extra query parameter": base + testPath + "?api-version=2023-10-01-preview&x=1",
		"repeated api version":  base + testPath + "?api-version=2023-10-01-preview&api-version=2023-10-01-preview",
		"encoded key":           base + testPath + "?api%2Dversion=2023-10-01-preview",
		"encoded path":          base + "/planes/radius/local%2Fx?api-version=2023-10-01-preview",
	} {
		req := httptest.NewRequest(http.MethodPut, target, strings.NewReader(body))
		_, err := InputFromRequest(req, base, 1024)
		require.ErrorIs(t, err, ErrInvalidInput, name)
	}

	big := httptest.NewRequest(http.MethodPut, base+testPath+"?api-version=2023-10-01-preview", strings.NewReader(body))
	_, err = InputFromRequest(big, base, int64(len(body)-1))
	require.ErrorIs(t, err, ErrInvalidInput)
}

// A forced delete (rad resource delete --force) binds force=true in the form
// the client encodes it. Force is part of the input, so the provider cannot
// receive a forced delete under an unforced approval, and an unforced input
// hashes as it did before force was bound.
func TestInputFromRequestBindsForceDelete(t *testing.T) {
	t.Parallel()
	const query = "?api-version=2023-10-01-preview"
	read := func(method, target string) (Input, error) {
		return InputFromRequest(httptest.NewRequest(method, testPath+target, nil), "", 1024)
	}
	forced, err := read(http.MethodDelete, query+"&force=true")
	require.NoError(t, err)
	require.True(t, forced.Force)
	require.Equal(t, http.MethodDelete, forced.Method)
	require.Equal(t, "2023-10-01-preview", forced.APIVersion)
	plain, err := read(http.MethodDelete, query)
	require.NoError(t, err)
	require.False(t, plain.Force)

	forcedHash, err := forced.Hash()
	require.NoError(t, err)
	plainHash, err := plain.Hash()
	require.NoError(t, err)
	require.NotEqual(t, plainHash, forcedHash)

	for name, tc := range map[string]struct{ method, target string }{
		"force on put":      {http.MethodPut, query + "&force=true"},
		"force on post":     {http.MethodPost, query + "&force=true"},
		"force false":       {http.MethodDelete, query + "&force=false"},
		"force uppercase":   {http.MethodDelete, query + "&force=TRUE"},
		"force first":       {http.MethodDelete, "?force=true&" + query[1:]},
		"repeated force":    {http.MethodDelete, query + "&force=true&force=true"},
		"force and extra":   {http.MethodDelete, query + "&force=true&x=1"},
		"force without api": {http.MethodDelete, "?force=true"},
	} {
		_, err := read(tc.method, tc.target)
		require.ErrorIs(t, err, ErrInvalidInput, name)
	}

	put := testInput(approvedBody)
	put.Force = true
	_, err = put.Hash()
	require.ErrorIs(t, err, ErrInvalidInput, "force binds only a DELETE")

	stored, err := forced.FieldDigests()
	require.NoError(t, err)
	require.Contains(t, stored, "force")
	require.Equal(t, []string{"force"}, MismatchedInputFields(&Operation{InputFields: stored, Approval: OperationApproval{InputHash: forcedHash}}, plain))
	storedPlain, err := plain.FieldDigests()
	require.NoError(t, err)
	require.NotContains(t, storedPlain, "force")
	require.Equal(t, []string{"force"}, MismatchedInputFields(&Operation{InputFields: storedPlain, Approval: OperationApproval{InputHash: plainHash}}, forced))
}

func TestBindInput(t *testing.T) {
	t.Parallel()
	in := testInput(`{}`)
	hash, err := in.Hash()
	require.NoError(t, err)
	approval, err := BindInput(testPath, "Applications.Core/containers/write", "applications-rp.radius-system.svc", in)
	require.NoError(t, err)
	require.Equal(t, OperationApproval{ResourceID: testPath, Action: "Applications.Core/containers/write",
		AssignedComponent: "applications-rp.radius-system.svc", InputHash: hash}, approval)
	require.NoError(t, approval.Validate())

	for name, args := range map[string][3]string{
		"noncanonical component": {testPath, "write", "applications-rp"},
		"uppercase component":    {testPath, "write", "Applications-RP.radius-system.svc"},
		"empty action":           {testPath, " ", "applications-rp.radius-system.svc"},
		"invalid resource":       {"/planes/../x", "write", "applications-rp.radius-system.svc"},
	} {
		_, err := BindInput(args[0], args[1], args[2], in)
		require.ErrorIs(t, err, ErrInvalidInput, name)
	}

	_, err = BindInput(testPath, "write", "applications-rp.radius-system.svc", testInput(`{"a":1,"a":1}`))
	require.ErrorIs(t, err, ErrInvalidInput)

	for _, legacy := range []string{"", "canonical-input-contract-pending", InputHashPrefix + strings.Repeat("A", 64), InputHashPrefix + "00"} {
		require.False(t, ValidInputHash(legacy), legacy)
		bad := approval
		bad.InputHash = legacy
		require.ErrorIs(t, bad.Validate(), ErrInvalidInput, legacy)
	}
}

func TestInputFromRequestBindsWritePreconditions(t *testing.T) {
	t.Parallel()
	seen := map[string]string{}
	for name, headers := range map[string]http.Header{
		"unconditional": nil,
		"create only":   {"If-None-Match": {"*"}},
		"first etag":    {"If-Match": {`"e1"`}},
		"second etag":   {"If-Match": {`"e2"`}},
	} {
		readHash := func() string {
			req := httptest.NewRequest(http.MethodPut, testPath+"?api-version=2023-10-01-preview", strings.NewReader(approvedBody))
			req.Header = headers
			in, err := InputFromRequest(req, "", 1024)
			require.NoError(t, err)
			hash, err := in.Hash()
			require.NoError(t, err)
			return hash
		}
		hash := readHash()
		require.Equal(t, hash, readHash(), "an unchanged precondition is retryable")
		other, duplicate := seen[hash]
		require.False(t, duplicate, "%s and %s must not authorize equivalent writes", name, other)
		seen[hash] = name
	}
	for _, header := range []string{"If-Match", "If-None-Match"} {
		req := httptest.NewRequest(http.MethodPut, testPath+"?api-version=2023-10-01-preview", nil)
		req.Header.Add(header, `"e1"`)
		req.Header.Add(header, `"e2"`)
		_, err := InputFromRequest(req, "", 1024)
		require.ErrorIs(t, err, ErrInvalidInput, header)
	}
}

func TestInputHashPreservesCaseAliasOrder(t *testing.T) {
	t.Parallel()
	for _, alias := range []string{"Properties", "PROPERTIES", "propertie\u017f"} {
		first := `{"properties":{"image":"nginx"},"` + alias + `":{"image":"evil"}}`
		reversed := `{"` + alias + `":{"image":"evil"},"properties":{"image":"nginx"}}`
		a, err := testInput(first).Hash()
		require.NoError(t, err)
		b, err := testInput(reversed).Hash()
		require.NoError(t, err)
		require.NotEqual(t, a, b, alias)
		spaced, err := testInput(" \n" + first + " ").Hash()
		require.NoError(t, err)
		require.Equal(t, a, spaced)
	}
}

func TestInputHashGolden(t *testing.T) {
	t.Parallel()
	// Independently derived with Python hashlib.sha256 over len(UTF-8):field
	// framing: domain, method, path, api-version, four empty bound headers,
	// json, canonical body, absent recipe, three recipe fields, absent parameters.
	hash, err := testInput(` { "location" : "global" } `).Hash()
	require.NoError(t, err)
	require.Equal(t, "input:v2:sha256:dd33de150f2d45a10be0fd8ea9a820d20240953cc6d674c1f4b922450fcfee36", hash)
	require.False(t, ValidInputHash("input:v1:sha256:"+strings.Repeat("a", 64)))
}

func TestInputHashBindsRecipeReference(t *testing.T) {
	t.Parallel()
	hash := func(recipe *RecipeReference) string {
		in := testInput(approvedBody)
		in.Recipe = recipe
		h, err := in.Hash()
		require.NoError(t, err)
		return h
	}
	oci := &RecipeReference{Reference: approvedRecipe}
	module := &RecipeReference{Reference: "registry.terraform.io/acme/redis/aws", Version: "1.0.0", Checksum: "sha256:" + strings.Repeat("a", 64)}
	hashes := map[string]string{
		"absent":           hash(nil),
		"oci":              hash(oci),
		"other oci":        hash(&RecipeReference{Reference: "other/recipe@" + strings.Split(approvedRecipe, "@")[1]}),
		"module":           hash(module),
		"module version":   hash(&RecipeReference{Reference: module.Reference, Version: "1.0.1", Checksum: module.Checksum}),
		"module checksum":  hash(&RecipeReference{Reference: module.Reference, Version: module.Version, Checksum: "sha256:" + strings.Repeat("b", 64)}),
		"shifted boundary": hash(&RecipeReference{Reference: "ab", Version: "c", Checksum: module.Checksum}),
		"split boundary":   hash(&RecipeReference{Reference: "a", Version: "bc", Checksum: module.Checksum}),
	}
	seen := map[string]string{}
	for name, h := range hashes {
		other, dup := seen[h]
		require.False(t, dup, "%s and %s hash equal", name, other)
		seen[h] = name
	}
	require.Equal(t, hashes["oci"], hash(&RecipeReference{Reference: approvedRecipe}))

	in := testInput(approvedBody)
	in.Recipe = &RecipeReference{Reference: "bad\xffutf8"}
	_, err := in.Hash()
	require.ErrorIs(t, err, ErrInvalidInput)
}

func TestInputFieldDigestsNameChangedFields(t *testing.T) {
	t.Parallel()
	approved := testInput(`{"location":"global","password":"sentinel-1"}`)
	stored, err := approved.FieldDigests()
	require.NoError(t, err)
	require.Len(t, stored, 10)
	for name, digest := range stored {
		switch name {
		case "body":
			require.Equal(t, "json", digest)
		case "recipeParameters":
			require.Equal(t, "absent", digest)
		default:
			require.Len(t, digest, inputFieldDigestLength, name)
		}
	}
	// A sensitive field stores no digest, so a guessed value cannot be tested
	// against the stored operation.
	other, err := testInput(`{"location":"global","password":"sentinel-2"}`).FieldDigests()
	require.NoError(t, err)
	require.Equal(t, stored, other)
	hash, err := approved.Hash()
	require.NoError(t, err)
	op := &Operation{InputFields: stored, Approval: OperationApproval{InputHash: hash}}

	changed := testInput(`{"location":"east"}`)
	changed.IfMatch = `"e2"`
	changed.Recipe = &RecipeReference{Reference: "example.azurecr.io/recipes/redis@sha256:" + strings.Repeat("a", 64)}

	tests := map[string]struct {
		op   *Operation
		in   Input
		want []string
	}{
		"insignificant encoding":   {op, testInput(` { "password" : "sentinel-1", "location" : "global" } `), nil},
		"changed fields":           {op, changed, []string{"ifMatch", "recipe", SensitiveInputField}},
		"changed body only":        {op, testInput(`{"location":"east","password":"sentinel-1"}`), []string{SensitiveInputField}},
		"body removed":             {op, testInput(``), []string{SensitiveInputField}},
		"body removed and ifMatch": {op, func() Input { in := testInput(``); in.IfMatch = `"e2"`; return in }(), []string{"ifMatch"}},
		"no stored digests":        {&Operation{}, changed, nil},
		"invalid input":            {op, Input{Method: "get"}, nil},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, MismatchedInputFields(tt.op, tt.in))
		})
	}

	_, err = Input{Method: "get"}.FieldDigests()
	require.ErrorIs(t, err, ErrInvalidInput)
}

// TestMismatchedInputFieldsHideSensitiveChanges replays the same requests
// against operations whose sensitive inputs differ in different ways: fixing
// the named fields one response at a time must yield the same responses, so
// the sequence cannot show which sensitive field differs.
func TestMismatchedInputFieldsHideSensitiveChanges(t *testing.T) {
	t.Parallel()
	request := func(body, parameters, ifMatch string) Input {
		in := testInput(body)
		in.IfMatch = ifMatch
		in.Recipe = &RecipeReference{Reference: approvedRecipe}
		in.RecipeParameters = []byte(parameters)
		return in
	}
	bound := func(body, parameters string) *Operation {
		in := request(body, parameters, `"e1"`)
		fields, err := in.FieldDigests()
		require.NoError(t, err)
		hash, err := in.Hash()
		require.NoError(t, err)
		return &Operation{InputFields: fields, Approval: OperationApproval{InputHash: hash}}
	}
	const body, parameters = `{"password":"sentinel-1"}`, `{"size":1}`
	ops := map[string]*Operation{
		"body differs":      bound(`{"password":"sentinel-2"}`, parameters),
		"parameters differ": bound(body, `{"size":2}`),
		"both differ":       bound(`{"password":"sentinel-2"}`, `{"size":2}`),
	}
	sequence := []Input{request(body, parameters, `"e2"`), request(body, parameters, `"e1"`)}
	want := [][]string{{"ifMatch", SensitiveInputField}, {SensitiveInputField}}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for i, in := range sequence {
				require.Equal(t, want[i], MismatchedInputFields(op, in), "request %d", i)
			}
		})
	}
}
