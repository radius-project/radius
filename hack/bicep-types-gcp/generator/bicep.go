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

package generator

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/Azure/bicep-types/src/bicep-types-go/factory"
	"github.com/Azure/bicep-types/src/bicep-types-go/index"
	"github.com/Azure/bicep-types/src/bicep-types-go/types"
	"github.com/Azure/bicep-types/src/bicep-types-go/writers"

	"github.com/radius-project/radius/hack/bicep-types-gcp/schema"
)

// configTypesFile holds the extension's configuration type, which index.json references.
const configTypesFile = "config/types.json"

// bicepFiles builds the Bicep types of the schemas: one types.json per service, such as pubsub/v1/types.json, the
// configuration type and index.json. Paths are relative to the generated directory.
func bicepFiles(catalog *Catalog, schemas []*schema.Schema) (map[string][]byte, error) {
	byService := map[string][]*schema.Schema{}
	for _, s := range schemas {
		service := strings.ToLower(strings.TrimPrefix(s.TypeName[:strings.Index(s.TypeName, "/")], "GCP."))
		file := path.Join(service, APIVersion, "types.json")
		byService[file] = append(byService[file], s)
	}

	files := map[string][]byte{}
	typeFiles := []index.TypeFile{}
	for _, file := range sortedKeys(byService) {
		c := newConverter()
		for _, s := range byService[file] {
			if err := c.addResource(s); err != nil {
				return nil, fmt.Errorf("%s: %w", s.TypeName, err)
			}
		}
		typeFiles = append(typeFiles, index.TypeFile{RelativePath: file, Types: c.factory.GetTypes()})
	}

	// The configuration lets a template write `extension gcp with { scope: '...' }`. rad deploy fills the scope from
	// the environment, so it is optional.
	config := factory.NewTypeFactory()
	configType := config.CreateObjectType("configuration", map[string]types.ObjectTypeProperty{
		"scope": {
			Type:        config.GetReference(config.CreateStringType()),
			Flags:       types.TypePropertyFlagsNone,
			Description: "The UCP scope to deploy to, such as /planes/gcp/gcp/projects/{project}/locations/{location}. rad deploy sets it from the environment.",
		},
	}, nil, nil)
	configRef := config.GetReference(configType).(types.TypeReference)
	typeFiles = append(typeFiles, index.TypeFile{RelativePath: configTypesFile, Types: config.GetTypes()})

	settings := &index.TypeSettings{
		Name:              catalog.Extension.Name,
		Version:           catalog.Extension.Version,
		IsSingleton:       false,
		ConfigurationType: types.CrossFileTypeReference{RelativePath: configTypesFile, Ref: configRef.Ref},
	}
	typeIndex := index.BuildIndex(typeFiles, nil, settings, nil)

	writer := writers.NewJSONWriter()
	for _, file := range typeFiles {
		var data bytes.Buffer
		if err := writer.WriteTypes(&data, file.Types); err != nil {
			return nil, err
		}
		files[file.RelativePath] = data.Bytes()
	}
	var data bytes.Buffer
	if err := writer.WriteTypeIndex(&data, typeIndex); err != nil {
		return nil, err
	}
	files["index.json"] = data.Bytes()
	return files, nil
}

// converter turns Radius schemas into Bicep types in one types file.
type converter struct {
	factory *factory.TypeFactory

	// primitives caches the reference of each primitive type, so each is written once.
	primitives map[string]types.ITypeReference

	// shared caches the definitions used where no pointer flags anything inside them, keyed by name and content, so
	// types in the same file share them.
	shared map[string]types.ITypeReference
}

func newConverter() *converter {
	return &converter{factory: factory.NewTypeFactory(), primitives: map[string]types.ITypeReference{}, shared: map[string]types.ITypeReference{}}
}

// resourceConversion is the state of converting one schema.
type resourceConversion struct {
	*converter
	s *schema.Schema

	// flags holds the flags the schema's pointer lists give each property.
	flags map[string]types.TypePropertyFlags
}

// addResource adds a schema's resource type, with the same body as bicep-types-aws: alias, name and properties.
func (c *converter) addResource(s *schema.Schema) error {
	r := &resourceConversion{converter: c, s: s, flags: map[string]types.TypePropertyFlags{}}
	for _, pointer := range s.ReadOnlyProperties {
		r.flags[pointer] |= types.TypePropertyFlagsReadOnly
	}
	for _, pointer := range s.WriteOnlyProperties {
		r.flags[pointer] |= types.TypePropertyFlagsWriteOnly
	}
	for _, pointer := range s.PrimaryIdentifier {
		r.flags[pointer] |= types.TypePropertyFlagsIdentifier
	}
	for pointer := range r.flags {
		if _, err := resolvePointer(s, pointer); err != nil {
			return fmt.Errorf("%s: %w", pointer, err)
		}
	}

	root := &schema.Property{Type: "object", Properties: s.Properties, Required: s.Required}
	properties := r.object(root, propertiesPointer, s.TypeName+"Properties")

	propertiesFlags := types.TypePropertyFlagsIdentifier
	if len(s.Required) > 0 {
		propertiesFlags |= types.TypePropertyFlagsRequired
	}
	body := c.factory.CreateObjectType(s.TypeName, map[string]types.ObjectTypeProperty{
		"name": {
			Type:        c.primitive("string"),
			Flags:       types.TypePropertyFlagsNone,
			Description: "the resource name",
		},
		"alias": {
			Type:        c.primitive("string"),
			Flags:       types.TypePropertyFlagsRequired | types.TypePropertyFlagsIdentifier | types.TypePropertyFlagsDeployTimeConstant,
			Description: "the resource alias, which Radius keys the resource by. The GCP name is properties.name.",
		},
		"properties": {
			Type:        properties,
			Flags:       propertiesFlags,
			Description: "properties of the resource",
		},
	}, nil, nil)
	resource := c.factory.CreateResourceType(s.TypeName+"@"+APIVersion, c.factory.GetReference(body), types.ScopeTypeNone, types.ScopeTypeNone, nil)
	c.factory.GetReference(resource)
	return nil
}

func (c *converter) primitive(kind string) types.ITypeReference {
	if ref, ok := c.primitives[kind]; ok {
		return ref
	}
	var t types.Type
	switch kind {
	case "string":
		t = c.factory.CreateStringType()
	case "integer":
		t = c.factory.CreateIntegerType()
	case "boolean":
		t = c.factory.CreateBooleanType()
	default:
		t = c.factory.CreateAnyType()
	}
	c.primitives[kind] = c.factory.GetReference(t)
	return c.primitives[kind]
}

// flagsUnder reports whether a pointer flags a property under prefix.
func (r *resourceConversion) flagsUnder(prefix string) bool {
	for pointer := range r.flags {
		if strings.HasPrefix(pointer, prefix+"/") {
			return true
		}
	}
	return false
}

// convert returns the Bicep type of the property at pointer. name names an object type.
func (r *resourceConversion) convert(p *schema.Property, pointer, name string) types.ITypeReference {
	if p.Ref != "" {
		definition := strings.TrimPrefix(p.Ref, "#/definitions/")
		if r.flagsUnder(pointer) {
			// Something inside is flagged for this path only, so the definition gets its own copy here.
			return r.convert(r.s.Definitions[definition], pointer, definition)
		}
		return r.sharedDefinition(definition)
	}
	switch p.Type {
	case "string":
		if len(p.Enum) == 0 {
			return r.primitive("string")
		}
		elements := []types.ITypeReference{}
		for _, value := range p.Enum {
			elements = append(elements, r.factory.GetReference(r.factory.CreateStringLiteralType(value)))
		}
		if len(elements) == 1 {
			return elements[0]
		}
		return r.factory.GetReference(r.factory.CreateUnionType(elements))
	case "integer", "boolean":
		return r.primitive(p.Type)
	case "number":
		// Bicep has no floating-point type.
		return r.primitive("any")
	case "array":
		if p.Items == nil {
			return r.factory.GetReference(r.factory.CreateArrayType(r.primitive("any")))
		}
		return r.factory.GetReference(r.factory.CreateArrayType(r.convert(p.Items, pointer+"/*", name+"Item")))
	}
	if p.Properties != nil || p.AdditionalProperties != nil {
		return r.object(p, pointer, name)
	}
	return r.primitive("any")
}

// object returns the Bicep object type of an object property at pointer.
func (r *resourceConversion) object(p *schema.Property, pointer, name string) types.ITypeReference {
	object := r.factory.CreateObjectType(name, map[string]types.ObjectTypeProperty{}, nil, nil)
	ref := r.factory.GetReference(object)
	r.fill(object, p, pointer, name)
	return ref
}

// fill sets an object type's properties from an object property at pointer.
func (r *resourceConversion) fill(object *types.ObjectType, p *schema.Property, pointer, name string) {
	for _, key := range sortedKeys(p.Properties) {
		path := pointer + "/" + key
		flags := r.flags[path]
		if flags&types.TypePropertyFlagsReadOnly == 0 && slices.Contains(p.Required, key) {
			flags |= types.TypePropertyFlagsRequired
		}
		object.Properties[key] = types.ObjectTypeProperty{
			Type:        r.convert(p.Properties[key], path, name+upperFirst(key)),
			Flags:       flags,
			Description: p.Properties[key].Description,
		}
	}
	if p.AdditionalProperties != nil {
		object.AdditionalProperties = r.convert(p.AdditionalProperties, pointer+"/*", name+"Value")
	}
}

// sharedDefinition returns the type of a definition with no flags inside it, shared by every use in the file.
func (r *resourceConversion) sharedDefinition(name string) types.ITypeReference {
	content, _ := json.Marshal(r.s.Definitions[name])
	sum := sha256.Sum256(content)
	key := name + "@" + fmt.Sprintf("%x", sum[:8])
	if ref, ok := r.shared[key]; ok {
		return ref
	}
	// Convert with no flags, and cache the object before its properties so a definition that contains itself ends.
	unflagged := &resourceConversion{converter: r.converter, s: r.s, flags: map[string]types.TypePropertyFlags{}}
	definition := r.s.Definitions[name]
	if definition.Properties == nil && definition.AdditionalProperties == nil {
		r.shared[key] = unflagged.convert(definition, "", name)
		return r.shared[key]
	}
	object := r.factory.CreateObjectType(name, map[string]types.ObjectTypeProperty{}, nil, nil)
	r.shared[key] = r.factory.GetReference(object)
	unflagged.fill(object, definition, "", name)
	return r.shared[key]
}
