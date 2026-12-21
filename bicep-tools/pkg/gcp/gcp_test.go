package gcp

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

const repoTypesDir = "../../../hack/bicep-types-gcp"

func TestConvert(t *testing.T) {
	product := &Product{Name: "Widgets", Versions: []ProductVersion{{Name: "ga", BaseURL: "https://widgets.googleapis.com/v1/"}}}
	var resource Resource
	require.NoError(t, yaml.Unmarshal([]byte(`
name: Widget
base_url: projects/{{project}}/locations/{{location}}/widgets
create_url: projects/{{project}}/locations/{{location}}/widgets?widgetId={{name}}
update_verb: PATCH
update_mask: true
async:
  type: OpAsync
properties:
  - name: name
    type: String
    required: true
    immutable: true
  - name: parts
    type: Array
    item_type:
      type: NestedObject
      properties:
        - name: serial
          type: String
          output: true
        - name: secret
          type: String
          sensitive: true
  - name: byKey
    type: Map
    value_type:
      type: NestedObject
      properties:
        - name: size
          api_name: sizeBytes
          type: Integer
          required: true
  - name: preview
    type: String
    min_version: beta
`), &resource))

	schema, err := Convert(product, &resource, "GCP.Widgets/Widget", "v1")
	require.NoError(t, err)

	require.Empty(t, schema.Required, "the name is the identifier, so it isn't listed")
	require.Equal(t, []string{"/properties/name"}, schema.CreateOnlyProperties)
	require.Equal(t, []string{"/properties/parts/*/serial"}, schema.ReadOnlyProperties)
	require.Equal(t, []string{"/properties/parts/*/secret"}, schema.WriteOnlyProperties)
	require.NotContains(t, schema.Properties, "preview")
	require.Equal(t, []string{"sizeBytes"}, schema.Properties["byKey"].AdditionalProperties.Required)
	require.Equal(t, &RESTAPI{
		BaseURL:          "https://widgets.googleapis.com",
		CreateMethod:     "POST",
		CreatePath:       "/v1/projects/{project}/locations/{location}/widgets",
		GetPath:          "/v1/projects/{project}/locations/{location}/widgets/{name}",
		PatchPath:        "/v1/projects/{project}/locations/{location}/widgets/{name}",
		DeletePath:       "/v1/projects/{project}/locations/{location}/widgets/{name}",
		ListPath:         "/v1/projects/{project}/locations/{location}/widgets",
		ListField:        "widgets",
		IDQueryParameter: "widgetId",
		UpdateMaskQuery:  "updateMask",
		LROStyle:         LROStyleLongRunning,
	}, schema.API)
}

func TestConvertRejectsWhatTheContractCantExpress(t *testing.T) {
	product := &Product{Versions: []ProductVersion{{Name: "ga", BaseURL: "https://example.googleapis.com/"}}}
	name := []Property{{Name: "name", Type: "String"}}
	tests := map[string]Resource{
		"PUT update":           {Name: "A", BaseURL: "things", Properties: name},
		"unknown query":        {Name: "A", BaseURL: "things?view=FULL", UpdateVerb: "PATCH", Properties: name},
		"unknown variable":     {Name: "A", BaseURL: "folders/{{folder}}/things", UpdateVerb: "PATCH", Properties: name},
		"no name property":     {Name: "A", BaseURL: "things", UpdateVerb: "PATCH"},
		"unsupported type":     {Name: "A", BaseURL: "things", UpdateVerb: "PATCH", Properties: append(name, Property{Name: "x", Type: "Blob"})},
		"beta-only resource":   {Name: "A", MinVersion: "beta", BaseURL: "things", UpdateVerb: "PATCH", Properties: name},
		"POST delete":          {Name: "A", BaseURL: "things", UpdateVerb: "PATCH", DeleteVerb: "POST", Properties: name},
		"name in get as query": {Name: "A", BaseURL: "things", SelfLink: "things?id={{name}}", UpdateVerb: "PATCH", Properties: name},
	}
	for name, resource := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := Convert(product, &resource, "GCP.Example/A", "v1")
			require.Error(t, err)
		})
	}
}

func TestGenerateBicepFlags(t *testing.T) {
	schema := &Schema{
		TypeName:   "GCP.Example/Thing",
		APIVersion: "v1",
		Properties: map[string]*JSONSchema{
			"name":  {Type: "string", Description: "The name."},
			"zone":  {Type: "string"},
			"state": {Type: "string"},
			"token": {Type: "string"},
		},
		Required:             []string{"name", "zone"},
		CreateOnlyProperties: []string{"/properties/name", "/properties/zone"},
		ReadOnlyProperties:   []string{"/properties/state"},
		WriteOnlyProperties:  []string{"/properties/token"},
		PrimaryIdentifier:    []string{"/properties/name"},
	}
	out, err := GenerateBicep([]*Schema{schema}, "0.0.1")
	require.NoError(t, err)

	var all []map[string]any
	require.NoError(t, json.Unmarshal([]byte(out.Types), &all))
	var body, properties map[string]any
	for _, t := range all {
		switch t["name"] {
		case "GCP.Example/Thing":
			body = t["properties"].(map[string]any)
		case "ThingProperties":
			properties = t["properties"].(map[string]any)
		}
	}
	require.NotNil(t, body)
	require.NotNil(t, properties)

	flags := func(p map[string]any, key string) float64 { return p[key].(map[string]any)["flags"].(float64) }
	require.Equal(t, float64(1|16), flags(body, "name"), "name is required and the identifier")
	require.Equal(t, float64(1), flags(body, "properties"), "properties is required when a property in it is")
	require.NotContains(t, properties, "name")
	require.Equal(t, float64(1), flags(properties, "zone"))
	require.Equal(t, float64(2), flags(properties, "state"))
	require.Equal(t, float64(4), flags(properties, "token"))
	require.Contains(t, properties["zone"].(map[string]any)["description"], "Can't be changed after the resource is created.")
}

// TestGeneratedFilesAreUpToDate fails when the checked-in output differs from
// what the generator produces. Run `make generate-gcp-types` to update it.
func TestGeneratedFilesAreUpToDate(t *testing.T) {
	config, err := LoadConfig(repoTypesDir)
	require.NoError(t, err)

	dir := t.TempDir()
	copyTree(t, repoTypesDir, dir, "resources.yaml", mmv1Dir, overridesDir)
	require.NoError(t, Generate(dir, config))

	for _, sub := range []string{schemasDir, bicepDir} {
		want := readTree(t, filepath.Join(dir, sub))
		got := readTree(t, filepath.Join(repoTypesDir, sub))
		require.Equal(t, want, got, "%s is out of date; run `make generate-gcp-types`", sub)
	}
}

// TestBicepBuild packages the generated extension and compiles a template that
// uses every type with the Bicep CLI.
func TestBicepBuild(t *testing.T) {
	bicep, err := exec.LookPath("bicep")
	if err != nil {
		t.Skip("bicep CLI not found in PATH")
	}

	dir := t.TempDir()
	run(t, bicep, "publish-extension", filepath.Join(repoTypesDir, bicepDir, "index.json"), "--target", filepath.Join(dir, "gcp.tgz"))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bicepconfig.json"), []byte(`{"extensions": {"gcp": "./gcp.tgz"}}`), 0o644))
	sample, err := os.ReadFile("testdata/sample.bicep")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.bicep"), sample, 0o644))

	var template struct {
		Imports   map[string]map[string]any `json:"imports"`
		Resources map[string]struct {
			Import     string         `json:"import"`
			Type       string         `json:"type"`
			Properties map[string]any `json:"properties"`
		} `json:"resources"`
	}
	require.NoError(t, json.Unmarshal(run(t, bicep, "build", filepath.Join(dir, "main.bicep"), "--stdout"), &template))

	require.Equal(t, "gcp", template.Imports["gcp"]["provider"])
	require.Equal(t, map[string]any{"project": "my-project"}, template.Imports["gcp"]["config"])

	want := map[string]string{
		"bucket":       "GCP.Storage/Bucket@v1",
		"topic":        "GCP.PubSub/Topic@v1",
		"subscription": "GCP.PubSub/Subscription@v1",
	}
	require.Len(t, template.Resources, len(want))
	for name, typeName := range want {
		r := template.Resources[name]
		require.Equal(t, "gcp", r.Import, name)
		require.Equal(t, typeName, r.Type, name)
		require.IsType(t, "", r.Properties["name"], name)
		require.IsType(t, map[string]any{}, r.Properties["properties"], name)
	}
	require.Equal(t, map[string]any{
		"name": "my-bucket",
		"properties": map[string]any{
			"location":     "US",
			"storageClass": "STANDARD",
			"versioning":   map[string]any{"enabled": true},
		},
	}, template.Resources["bucket"].Properties)
}

func run(t *testing.T, name string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	require.NoError(t, err, "%s %v", name, args)
	return out
}

func copyTree(t *testing.T, from, to string, paths ...string) {
	t.Helper()
	for _, p := range paths {
		src := filepath.Join(from, p)
		info, err := os.Stat(src)
		require.NoError(t, err)
		if info.IsDir() {
			require.NoError(t, os.CopyFS(filepath.Join(to, p), os.DirFS(src)))
			continue
		}
		data, err := os.ReadFile(src)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(to, p), data, 0o644))
	}
}

func readTree(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	require.NoError(t, filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		files[rel] = string(data)
		return nil
	}))
	return files
}
