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

// Package folder reads a plugin's repo: the files that add a cloud to Radius, and what a plugin builds from them.
//
//	plugin-gcp/
//	  cloud.yaml   how to sign in, what the scope is, which types to include
//	  spec/        the cloud's own API specs, downloaded
//	  fixes/       what the specs leave out or get wrong, one file per type
//	  tests/       example requests and replies, copied from the cloud's documentation
//	  code/        Go code, only for types that need it
//
// Build reads the specs, finds each type cloud.yaml lists, and applies its fixes. There are no generated files: the
// plugin builds the types from its files when it starts.
package folder

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/radius-project/radius/pkg/plugin/auth"
	"github.com/radius-project/radius/pkg/plugin/rest"
	"github.com/radius-project/radius/pkg/plugin/spec"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// FileName is the name of the folder's main file.
const FileName = "cloud.yaml"

// Cloud is cloud.yaml.
type Cloud struct {
	// Name is the plane type and the Bicep extension's name, such as gcp.
	Name string `json:"name"`

	// DisplayName is how messages name the cloud, such as GCP.
	DisplayName string `json:"displayName,omitempty"`

	// Namespace starts every type name, such as GCP in GCP.Storage/Bucket.
	Namespace string `json:"namespace"`

	// Scope are the scope segments after /planes/{name}/{planeName}, in order, such as projects and locations.
	Scope []string `json:"scope"`

	// PathDefaults are path parameters a template may set itself, and what they are when it doesn't, such as region:
	// "{location}" for the environment's location. A resource can then be in another location than its environment.
	PathDefaults map[string]string `json:"pathDefaults,omitempty"`

	// ConsoleURL is a template of a link to a resource in the cloud's console.
	ConsoleURL string `json:"consoleURL,omitempty"`

	// Credentials are the credential kinds the cloud accepts, and how each becomes a token.
	Credentials []auth.Credential `json:"credentials,omitempty"`

	// Terraform maps the environment's scope and the credential to the cloud's Terraform provider, for Recipes.
	Terraform *Terraform `json:"terraform,omitempty"`

	// Specs are the API specs in spec/.
	Specs []Spec `json:"specs"`

	// Types are the types to include.
	Types []TypeRef `json:"types"`
}

// Spec is one API spec.
type Spec struct {
	// File is the spec's path in the folder, such as spec/storage-v1.json.
	File string `json:"file"`

	// URL is where rad cloud init downloaded it.
	URL string `json:"url,omitempty"`

	// Service, when set, replaces the service name the spec's title gives, such as PubSub.
	Service string `json:"service,omitempty"`

	// Host, when set, replaces the host the spec gives, for an API that has one per location, such as
	// {location}-aiplatform.googleapis.com.
	Host string `json:"host,omitempty"`

	// GlobalHost, when set, is the host of the resources in the global location or in none, for an API whose Host has a location.
	GlobalHost string `json:"globalHost,omitempty"`
}

// TypeRef is a type to include: where its spec has it.
type TypeRef struct {
	Type     string `json:"type"`
	Spec     string `json:"spec,omitempty"`
	Resource string `json:"resource,omitempty"`

	// Schema is the type's own schema file, such as code/iam-member.yaml, for a type no spec describes. The calls in its api block serve it, or Go code when it has none.
	Schema string `json:"schema,omitempty"`

	// Fixed is true for a type rad cloud init leaves out, when a fixes file or Go code covers what the reason says.
	Fixed bool `json:"fixed,omitempty"`
}

// Terraform maps an environment's scope and the plane's credential to the cloud's Terraform provider block.
type Terraform struct {
	// Source is the provider's registry source, such as hashicorp/google.
	Source string `json:"source"`

	// Version is the provider's version constraint.
	Version string `json:"version,omitempty"`

	// Config is the provider block, with values as templates of {scope.<segment>} and {credential.<field>}.
	Config map[string]string `json:"config"`
}

// Plugin is what a plugin serves: cloud.yaml's settings and the built types. UCP stores it when the plugin is
// installed.
type Plugin struct {
	Name        string            `json:"name"`
	DisplayName string            `json:"displayName"`
	Namespace   string            `json:"namespace"`
	Scope       []string          `json:"scope"`
	ConsoleURL  string            `json:"consoleURL,omitempty"`
	Credentials []auth.Credential `json:"credentials,omitempty"`
	Terraform   *Terraform        `json:"terraform,omitempty"`
	Types       []*rest.Schema    `json:"types"`
}

// Info is what a plane shows about its cloud, without the types' schemas.
type Info struct {
	Name            string     `json:"name"`
	DisplayName     string     `json:"displayName"`
	Namespace       string     `json:"namespace"`
	ScopeSegments   []string   `json:"scopeSegments"`
	ConsoleURL      string     `json:"consoleURL,omitempty"`
	CredentialKinds []string   `json:"credentialKinds,omitempty"`
	Terraform       *Terraform `json:"terraform,omitempty"`
	Types           []string   `json:"types"`
}

// Info returns what a plane shows about the cloud.
func (d *Plugin) Info() Info {
	info := Info{Name: d.Name, DisplayName: d.DisplayName, Namespace: d.Namespace, ScopeSegments: d.Scope, ConsoleURL: d.ConsoleURL, Terraform: d.Terraform}
	for _, c := range d.Credentials {
		info.CredentialKinds = append(info.CredentialKinds, c.Kind)
	}
	for _, t := range d.Types {
		info.Types = append(info.Types, t.TypeName)
	}
	return info
}

// Type returns the type with the name, ignoring case, or nil.
func (d *Plugin) Type(name string) *rest.Schema {
	for _, t := range d.Types {
		if strings.EqualFold(t.TypeName, name) {
			return t
		}
	}
	return nil
}

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9]*$`)

// ReservedNames are plane types a cloud can't take, and ReservedNamespaces type namespaces it can't take.
var (
	ReservedNames      = []string{"aws", "azure", "radius", "kubernetes", "system", "local"}
	ReservedNamespaces = []string{"radius", "applications", "microsoft", "system", "aws", "azure", "kubernetes"}
)

// Validate checks that Radius can serve the plugin: its name and namespace, its credentials, and that every type
// asks only for what Radius supports.
func (d *Plugin) Validate() error {
	if !namePattern.MatchString(d.Name) {
		return fmt.Errorf("the cloud's name must be lower case letters and digits, not %q", d.Name)
	}
	if slices.Contains(ReservedNames, d.Name) {
		return fmt.Errorf("the name %q is in use by Radius", d.Name)
	}
	if d.Namespace == "" || strings.Contains(d.Namespace, "/") {
		return fmt.Errorf("the cloud needs a namespace, such as GCP")
	}
	if slices.Contains(ReservedNamespaces, strings.ToLower(strings.SplitN(d.Namespace, ".", 2)[0])) {
		return fmt.Errorf("the namespace %q is in use by Radius", d.Namespace)
	}
	if len(d.Scope) == 0 {
		return fmt.Errorf("the scope must list at least one segment, such as projects")
	}
	for i := range d.Credentials {
		if err := d.Credentials[i].Validate(); err != nil {
			return err
		}
	}
	if d.Terraform != nil && d.Terraform.Source == "" {
		return fmt.Errorf("the terraform block needs a source, such as hashicorp/google")
	}
	seen := map[string]bool{}
	for _, t := range d.Types {
		if err := Supported(d.Namespace, t); err != nil {
			return err
		}
		if scope := t.Metadata.IdentityScope; scope != cloudresource.IdentityScopeFull && scope != cloudresource.IdentityScopePlane && !slices.Contains(d.Scope, scope.SegmentType()) {
			return fmt.Errorf("the identityScope of %s must be a scope segment in the singular, such as %s, not %q", t.TypeName, strings.TrimSuffix(d.Scope[0], "s"), scope)
		}
		key := strings.ToLower(t.TypeName)
		if seen[key] {
			return fmt.Errorf("the type %s is in the plugin twice", t.TypeName)
		}
		seen[key] = true
	}
	return nil
}

// Supported returns why Radius can't serve a type, or nil.
func Supported(namespace string, t *rest.Schema) error {
	if !strings.HasPrefix(t.TypeName, namespace+".") {
		return fmt.Errorf("the type %s is not in the namespace %s", t.TypeName, namespace)
	}
	if err := t.Validate(); err != nil {
		return err
	}
	if t.OnDeleteAction() == cloudresource.OnDeleteReset {
		return fmt.Errorf("the type %s resets on delete, which a plugin can't do yet", t.TypeName)
	}
	return nil
}

// Folder is a plugin's repo.
type Folder struct {
	Dir   string
	Cloud *Cloud
}

// Load reads the folder's cloud.yaml.
func Load(dir string) (*Folder, error) {
	data, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		return nil, err
	}
	c := &Cloud{}
	if err := yaml.UnmarshalStrict(data, c); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, FileName), err)
	}
	if c.DisplayName == "" {
		c.DisplayName = strings.ToUpper(c.Name)
	}
	return &Folder{Dir: dir, Cloud: c}, nil
}

// FileName returns the name of a type's fixes and tests files, without the extension, such as gcp-storage-bucket.
func TypeFileName(typeName string) string {
	return strings.ToLower(strings.NewReplacer(".", "-", "/", "-").Replace(typeName))
}

// ReadSpecs reads the folder's specs, by file.
func (f *Folder) ReadSpecs() (map[string]*spec.Document, error) {
	docs := map[string]*spec.Document{}
	for _, s := range f.Cloud.Specs {
		data, err := os.ReadFile(filepath.Join(f.Dir, s.File))
		if err != nil {
			return nil, err
		}
		doc, err := spec.Read(data, s.Service)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.File, err)
		}
		doc.PathDefaults, doc.Host, doc.GlobalHost = f.Cloud.PathDefaults, s.Host, s.GlobalHost
		docs[s.File] = doc
	}
	return docs, nil
}

// Build builds the plugin: each listed type from its spec, with its fixes. A type that doesn't build is an
// error, since cloud.yaml lists it.
func (f *Folder) Build() (*Plugin, error) {
	docs, err := f.ReadSpecs()
	if err != nil {
		return nil, err
	}
	c := f.Cloud
	d := &Plugin{Name: c.Name, DisplayName: c.DisplayName, Namespace: c.Namespace, Scope: c.Scope, ConsoleURL: c.ConsoleURL, Credentials: c.Credentials, Terraform: c.Terraform}
	for _, ref := range c.Types {
		if ref.Schema != "" {
			s, err := readSchema(filepath.Join(f.Dir, ref.Schema))
			if err != nil {
				return nil, fmt.Errorf("%s: %w", ref.Type, err)
			}
			s.TypeName = ref.Type
			d.Types = append(d.Types, s)
			continue
		}
		doc := docs[ref.Spec]
		if doc == nil {
			return nil, fmt.Errorf("%s: cloud.yaml lists no spec %s", ref.Type, ref.Spec)
		}
		candidate := doc.Find(ref.Resource)
		if candidate == nil {
			return nil, fmt.Errorf("%s: %s has no resource %s", ref.Type, ref.Spec, ref.Resource)
		}
		build := doc.Build
		if ref.Fixed {
			build = doc.BuildAnyway
		}
		s, err := build(c.Namespace, candidate, c.Scope)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", ref.Type, err)
		}
		s.TypeName = ref.Type
		fixes := filepath.Join(f.Dir, "fixes", TypeFileName(ref.Type)+".yaml")
		if _, err := os.Stat(fixes); err == nil {
			if s, err = ApplyFixes(s, fixes); err != nil {
				return nil, fmt.Errorf("%s: %w", ref.Type, err)
			}
		}
		d.Types = append(d.Types, s)
	}
	return d, d.Validate()
}

// readSchema reads a type's own schema file.
func readSchema(path string) (*rest.Schema, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s := &rest.Schema{}
	if err := yaml.UnmarshalStrict(data, s); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

// Tests returns the folder's test files by the type each tests, from each file's type field.
func (f *Folder) Tests() (map[string][]string, error) {
	files, err := filepath.Glob(filepath.Join(f.Dir, "tests", "*.yaml"))
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		head := struct {
			Type string `json:"type"`
		}{}
		if err := yaml.Unmarshal(data, &head); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		if head.Type != "" {
			out[strings.ToLower(head.Type)] = append(out[strings.ToLower(head.Type)], file)
		}
	}
	return out, nil
}

// WithoutUntested returns the plugin without the types that have no test, and their names.
func (d *Plugin) WithoutUntested(tests map[string][]string) (*Plugin, []string) {
	out := *d
	out.Types = nil
	left := []string{}
	for _, t := range d.Types {
		if len(tests[strings.ToLower(t.TypeName)]) > 0 {
			out.Types = append(out.Types, t)
		} else {
			left = append(left, t.TypeName)
		}
	}
	return &out, left
}

// ApplyFixes merges a fixes file onto a type: lists of pointers are added to, and every other field is replaced,
// with the api block merged field by field. A list item is a pointer, or {path, source} with a link to the
// documentation that says so.
//
//	readOnlyProperties:
//	  - path: /properties/etag
//	    source: https://cloud.google.com/storage/docs/json_api/v1/buckets#resource
//	createOnlyProperties: [/properties/location]
//	propertyTransform: {/properties/location: $uppercase(location)}
//	unordered: [/properties/customPlacementConfig/dataLocations]
//	metadata: {identityScope: project}
//	api: {waitAfterCreate: 60s}
func ApplyFixes(s *rest.Schema, path string) (*rest.Schema, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	fixes := map[string]any{}
	if err := yaml.Unmarshal(data, &fixes); err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", path, err)
	}
	current := map[string]any{}
	raw, _ := json.Marshal(s)
	_ = json.Unmarshal(raw, &current)
	pointers := func(value any) []any {
		out := []any{}
		list, _ := value.([]any)
		for _, item := range list {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m["path"])
			} else {
				out = append(out, item)
			}
		}
		return out
	}
	for key, value := range fixes {
		switch key {
		case "readOnlyProperties", "createOnlyProperties", "writeOnlyProperties", "autoIncreasedProperties", "notSecretProperties", "radiusOnlyProperties", "required":
			list, _ := current[key].([]any)
			for _, v := range pointers(value) {
				if !slices.Contains(list, v) {
					list = append(list, v)
				}
			}
			current[key] = list
		case "removeReadOnlyProperties", "removeCreateOnlyProperties", "removeRequired":
			target := strings.ToLower(key[len("remove"):len("remove")+1]) + key[len("remove")+1:]
			list, _ := current[target].([]any)
			remove := pointers(value)
			current[target] = slices.DeleteFunc(list, func(v any) bool { return slices.Contains(remove, v) })
		case "properties":
			// A property the spec doesn't have, such as the content of a file that a call of its own uploads.
			properties, _ := current["properties"].(map[string]any)
			added, _ := value.(map[string]any)
			current["properties"] = mergeMaps(properties, added)
		case "api":
			api, _ := current["api"].(map[string]any)
			current["api"] = mergeMaps(api, value.(map[string]any))
		case "unordered":
			for _, pointer := range pointers(value) {
				if err := markUnordered(current, fmt.Sprint(pointer)); err != nil {
					return nil, fmt.Errorf("%s: %w", path, err)
				}
			}
		case "sources":
			// Links to the documentation the whole file follows.
		default:
			current[key] = value
		}
	}
	// A read-only property is never create-only or required.
	readOnly, _ := current["readOnlyProperties"].([]any)
	createOnly, _ := current["createOnlyProperties"].([]any)
	current["createOnlyProperties"] = slices.DeleteFunc(createOnly, func(v any) bool { return slices.Contains(readOnly, v) })
	required, _ := current["required"].([]any)
	current["required"] = slices.DeleteFunc(required, func(v any) bool { return slices.Contains(readOnly, any("/properties/"+fmt.Sprint(v))) })
	for _, key := range []string{"readOnlyProperties", "createOnlyProperties", "writeOnlyProperties"} {
		if list, ok := current[key].([]any); ok {
			slices.SortFunc(list, func(a, b any) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
		}
	}
	raw, _ = json.Marshal(current)
	out := &rest.Schema{}
	if err := json.Unmarshal(raw, out); err != nil {
		return nil, err
	}
	return out, nil
}

// mergeMaps returns base with over's values on top, object by object, so a fix can set api.update.alone without
// replacing the rest of api.update.
func mergeMaps(base map[string]any, over map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range over {
		a, ok1 := out[k].(map[string]any)
		b, ok2 := v.(map[string]any)
		if ok1 && ok2 {
			out[k] = mergeMaps(a, b)
			continue
		}
		out[k] = v
	}
	return out
}

// markUnordered marks the array at a pointer as one whose order the cloud doesn't keep, so UCP compares it ignoring
// order. It follows $ref into the schema's definitions.
func markUnordered(schema map[string]any, pointer string) error {
	segments := strings.Split(strings.TrimPrefix(pointer, "/properties/"), "/")
	definitions, _ := schema["definitions"].(map[string]any)
	node := map[string]any{"properties": schema["properties"]}
	for _, segment := range segments {
		for {
			ref, ok := node["$ref"].(string)
			if !ok {
				break
			}
			next, ok := definitions[strings.TrimPrefix(ref, "#/definitions/")].(map[string]any)
			if !ok {
				return fmt.Errorf("unordered %s: no definition %s", pointer, ref)
			}
			node = next
		}
		var next map[string]any
		if segment == "*" {
			next, _ = node["items"].(map[string]any)
			if next == nil {
				next, _ = node["additionalProperties"].(map[string]any)
			}
		} else {
			properties, _ := node["properties"].(map[string]any)
			next, _ = properties[segment].(map[string]any)
		}
		if next == nil {
			return fmt.Errorf("unordered %s: the type has no %s", pointer, segment)
		}
		node = next
	}
	node["insertionOrder"] = false
	return nil
}
