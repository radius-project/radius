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

package generate

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/Azure/bicep-types/src/bicep-types-go/factory"
	"github.com/Azure/bicep-types/src/bicep-types-go/index"
	"github.com/Azure/bicep-types/src/bicep-types-go/types"
	"github.com/Azure/bicep-types/src/bicep-types-go/writers"
)

// APIVersion is the Bicep API version of every generated type, as in GCP.Storage/Bucket@v1.
const APIVersion = "v1"

const configTypesFile = "config/types.json"

const propertiesPointer = "/properties"

// Extension says what the Bicep extension is: its name, version, and how its configuration's scope looks.
type Extension struct {
	Name         string
	Version      string
	DisplayName  string
	ScopeExample string
}

// BicepFiles builds the Bicep types of the resources: one types.json per service, the configuration type, and
// index.json. Paths are relative to the extension's directory.
func BicepFiles(extension Extension, resources []*Resource) (map[string][]byte, error) {
	byService := map[string][]*Resource{}
	for _, r := range resources {
		service := strings.ToLower(r.TypeName[strings.Index(r.TypeName, ".")+1 : strings.Index(r.TypeName, "/")])
		file := path.Join(service, APIVersion, "types.json")
		byService[file] = append(byService[file], r)
	}

	files := map[string][]byte{}
	typeFiles := []index.TypeFile{}
	for _, file := range slices.Sorted(maps.Keys(byService)) {
		c := newConverter(extension)
		for _, r := range byService[file] {
			c.addResource(r)
		}
		typeFiles = append(typeFiles, index.TypeFile{RelativePath: file, Types: c.factory.GetTypes()})
	}

	// The configuration lets a template write `extension <name> with { scope: '...' }`. rad deploy fills the scope
	// from the environment, so it is optional.
	config := factory.NewTypeFactory()
	configType := config.CreateObjectType("configuration", map[string]types.ObjectTypeProperty{
		"scope": {
			Type:        config.GetReference(config.CreateStringType()),
			Flags:       types.TypePropertyFlagsNone,
			Description: "The UCP scope to deploy to, such as " + extension.ScopeExample + ". rad deploy sets it from the environment.",
		},
	}, nil, nil)
	configRef := config.GetReference(configType).(types.TypeReference)
	typeFiles = append(typeFiles, index.TypeFile{RelativePath: configTypesFile, Types: config.GetTypes()})

	settings := &index.TypeSettings{
		Name:              extension.Name,
		Version:           extension.Version,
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

type converter struct {
	extension  Extension
	factory    *factory.TypeFactory
	primitives map[string]types.ITypeReference
	shared     map[string]types.ITypeReference
}

func newConverter(extension Extension) *converter {
	return &converter{extension: extension, factory: factory.NewTypeFactory(), primitives: map[string]types.ITypeReference{}, shared: map[string]types.ITypeReference{}}
}

type resourceConversion struct {
	*converter
	r     *Resource
	flags map[string]types.TypePropertyFlags
}

// addResource adds a resource type with the same body as bicep-types-aws: alias, name, and properties.
func (c *converter) addResource(r *Resource) {
	rc := &resourceConversion{converter: c, r: r, flags: map[string]types.TypePropertyFlags{}}
	for _, pointer := range r.ReadOnlyProperties {
		rc.flags[pointer] |= types.TypePropertyFlagsReadOnly
	}
	for _, pointer := range r.WriteOnlyProperties {
		rc.flags[pointer] |= types.TypePropertyFlagsWriteOnly
	}
	for _, pointer := range r.PrimaryIdentifier {
		rc.flags[pointer] |= types.TypePropertyFlagsIdentifier
	}

	root := &Property{Type: "object", Properties: r.Properties, Required: r.Required}
	properties := rc.object(root, propertiesPointer, r.TypeName+"Properties")
	propertiesFlags := types.TypePropertyFlagsIdentifier
	if len(r.Required) > 0 {
		propertiesFlags |= types.TypePropertyFlagsRequired
	}
	body := c.factory.CreateObjectType(r.TypeName, map[string]types.ObjectTypeProperty{
		"name": {
			Type:        c.primitive("string"),
			Flags:       types.TypePropertyFlagsNone,
			Description: "the resource name",
		},
		"alias": {
			Type:        c.primitive("string"),
			Flags:       types.TypePropertyFlagsRequired | types.TypePropertyFlagsIdentifier | types.TypePropertyFlagsDeployTimeConstant,
			Description: fmt.Sprintf("the resource alias, which Radius keys the resource by. The %s identifier is in properties.", c.extension.DisplayName),
		},
		"properties": {
			Type:        properties,
			Flags:       propertiesFlags,
			Description: "properties of the resource",
		},
	}, nil, nil)
	resource := c.factory.CreateResourceType(r.TypeName+"@"+APIVersion, c.factory.GetReference(body), types.ScopeTypeNone, types.ScopeTypeNone, nil)
	c.factory.GetReference(resource)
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

func (r *resourceConversion) flagsUnder(prefix string) bool {
	for pointer := range r.flags {
		if strings.HasPrefix(pointer, prefix+"/") {
			return true
		}
	}
	return false
}

func (r *resourceConversion) convert(p *Property, pointer, name string) types.ITypeReference {
	if p.Ref != "" {
		definition := strings.TrimPrefix(p.Ref, "#/definitions/")
		if r.flagsUnder(pointer) {
			return r.convert(r.r.Definitions[definition], pointer, definition)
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

func (r *resourceConversion) object(p *Property, pointer, name string) types.ITypeReference {
	object := r.factory.CreateObjectType(name, map[string]types.ObjectTypeProperty{}, nil, nil)
	ref := r.factory.GetReference(object)
	r.fill(object, p, pointer, name)
	return ref
}

func (r *resourceConversion) fill(object *types.ObjectType, p *Property, pointer, name string) {
	for _, key := range slices.Sorted(maps.Keys(p.Properties)) {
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

func (r *resourceConversion) sharedDefinition(name string) types.ITypeReference {
	content, _ := json.Marshal(r.r.Definitions[name])
	sum := sha256.Sum256(content)
	key := name + "@" + fmt.Sprintf("%x", sum[:8])
	if ref, ok := r.shared[key]; ok {
		return ref
	}
	unflagged := &resourceConversion{converter: r.converter, r: r.r, flags: map[string]types.TypePropertyFlags{}}
	definition := r.r.Definitions[name]
	if definition.Properties == nil && definition.AdditionalProperties == nil {
		r.shared[key] = unflagged.convert(definition, "", name)
		return r.shared[key]
	}
	object := r.factory.CreateObjectType(name, map[string]types.ObjectTypeProperty{}, nil, nil)
	r.shared[key] = r.factory.GetReference(object)
	unflagged.fill(object, definition, "", name)
	return r.shared[key]
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
