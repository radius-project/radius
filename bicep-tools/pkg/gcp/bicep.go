package gcp

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/Azure/bicep-types/src/bicep-types-go/factory"
	"github.com/Azure/bicep-types/src/bicep-types-go/index"
	"github.com/Azure/bicep-types/src/bicep-types-go/types"
	"github.com/Azure/bicep-types/src/bicep-types-go/writers"
)

// ExtensionName is the name templates use to import the GCP types: `extension gcp`.
const ExtensionName = "gcp"

// BicepTypes holds the files of a Bicep extension.
type BicepTypes struct {
	Types string
	Index string
}

// GenerateBicep builds the Bicep types of the schemas. Each resource has `name`
// as its identifier and the rest of its properties under `properties`. The GCP
// project and location aren't resource properties: a template sets them in the
// extension configuration, `extension gcp with { project: '...' }`, or leaves
// them to the Radius environment.
func GenerateBicep(schemas []*Schema, version string) (*BicepTypes, error) {
	f := factory.NewTypeFactory()
	idx := &index.TypeIndex{
		Resources:         map[string]index.ResourceVersionMap{},
		ResourceFunctions: map[string]index.ResourceFunctionVersionMap{},
		Settings: &index.TypeSettings{
			Name:              ExtensionName,
			Version:           version,
			ConfigurationType: configurationType(f),
		},
	}

	primitives := map[string]types.ITypeReference{}
	sorted := slices.Clone(schemas)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].TypeName < sorted[j].TypeName })
	for _, s := range sorted {
		ref, err := addResource(f, primitives, s)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.TypeName, err)
		}
		if idx.Resources[s.TypeName] == nil {
			idx.Resources[s.TypeName] = index.ResourceVersionMap{}
		}
		idx.Resources[s.TypeName][s.APIVersion] = types.CrossFileTypeReference{Ref: ref, RelativePath: "types.json"}
	}

	w := writers.NewJSONWriter()
	typesJSON, err := w.WriteTypesToString(f.GetTypes())
	if err != nil {
		return nil, fmt.Errorf("writing types: %w", err)
	}
	indexJSON, err := w.WriteTypeIndexToString(idx)
	if err != nil {
		return nil, fmt.Errorf("writing index: %w", err)
	}
	return &BicepTypes{Types: typesJSON, Index: indexJSON}, nil
}

func configurationType(f *factory.TypeFactory) types.ITypeReference {
	str := f.GetReference(f.CreateStringType())
	config := f.CreateObjectType("configuration", map[string]types.ObjectTypeProperty{
		"project":  {Type: str, Description: "The GCP project to deploy to. Defaults to the project of the Radius environment."},
		"location": {Type: str, Description: "The GCP region or zone of regional and zonal resources. Defaults to the location of the Radius environment."},
	}, nil, nil)
	ref := f.GetReference(config).(types.TypeReference)
	// The index lives next to types.json, so it refers to the type across files.
	return types.CrossFileTypeReference{Ref: ref.Ref, RelativePath: "types.json"}
}

// addResource adds a resource type and returns its index in types.json.
func addResource(f *factory.TypeFactory, primitives map[string]types.ITypeReference, s *Schema) (int, error) {
	if !slices.Equal(s.PrimaryIdentifier, []string{"/properties/name"}) {
		return 0, fmt.Errorf("primary identifier %v isn't supported; it must be /properties/name", s.PrimaryIdentifier)
	}
	nameSchema, ok := s.Properties["name"]
	if !ok {
		return 0, fmt.Errorf("schema has no name property")
	}

	b := &bicepBuilder{
		factory:    f,
		createOnly: set(s.CreateOnlyProperties),
		readOnly:   set(s.ReadOnlyProperties),
		writeOnly:  set(s.WriteOnlyProperties),
		primitives: primitives,
	}
	kind := s.TypeName[strings.LastIndex(s.TypeName, "/")+1:]

	rest := &JSONSchema{Type: "object", Properties: map[string]*JSONSchema{}}
	for key, value := range s.Properties {
		if key != "name" {
			rest.Properties[key] = value
		}
	}
	for _, key := range s.Required {
		if key != "name" {
			rest.Required = append(rest.Required, key)
		}
	}
	properties, err := b.object(rest, kind+"Properties", "/properties")
	if err != nil {
		return 0, err
	}
	propertiesFlags := types.TypePropertyFlagsNone
	if len(rest.Required) > 0 {
		propertiesFlags = types.TypePropertyFlagsRequired
	}

	nameFlags := types.TypePropertyFlagsRequired | types.TypePropertyFlagsIdentifier
	if s.ServerAssignedName {
		nameFlags = types.TypePropertyFlagsReadOnly | types.TypePropertyFlagsIdentifier
	}
	body := f.CreateObjectType(s.TypeName, map[string]types.ObjectTypeProperty{
		"name": {
			Type:        b.primitive("string"),
			Flags:       nameFlags,
			Description: nameSchema.Description,
		},
		"properties": {
			Type:        properties,
			Flags:       propertiesFlags,
			Description: "The properties of the resource.",
		},
	}, nil, nil)

	resource := f.CreateResourceType(
		fmt.Sprintf("%s@%s", s.TypeName, s.APIVersion),
		f.GetReference(body),
		types.ScopeTypeNone,
		types.ScopeTypeNone,
		nil,
	)
	f.GetReference(resource)
	return f.GetTypeIndex(resource), nil
}

type bicepBuilder struct {
	factory                         *factory.TypeFactory
	createOnly, readOnly, writeOnly map[string]bool
	primitives                      map[string]types.ITypeReference
}

// primitive returns one shared reference per primitive type, so types.json
// doesn't repeat them.
func (b *bicepBuilder) primitive(kind string) types.ITypeReference {
	if ref, ok := b.primitives[kind]; ok {
		return ref
	}
	f := b.factory
	var t types.Type
	switch kind {
	case "string":
		t = f.CreateStringType()
	case "integer":
		t = f.CreateIntegerType()
	case "boolean":
		t = f.CreateBooleanType()
	default:
		t = f.CreateAnyType()
	}
	ref := f.GetReference(t)
	b.primitives[kind] = ref
	return ref
}

// typeOf converts a JSON Schema at the JSON Pointer ptr to a Bicep type. Every
// object gets its own Bicep type, so flags set for one path never reach another.
func (b *bicepBuilder) typeOf(s *JSONSchema, name, ptr string) (types.ITypeReference, error) {
	f := b.factory
	switch s.Type {
	case "string":
		if len(s.Enum) == 0 {
			return b.primitive("string"), nil
		}
		return f.GetReference(f.CreateStringUnionType(s.Enum)), nil
	case "integer", "boolean":
		return b.primitive(s.Type), nil
	case "number":
		// Bicep has no floating point type.
		return b.primitive("any"), nil
	case "array":
		if s.Items == nil {
			return nil, fmt.Errorf("%s: array has no items", ptr)
		}
		items, err := b.typeOf(s.Items, name+"Item", ptr+"/*")
		if err != nil {
			return nil, err
		}
		return f.GetReference(f.CreateArrayType(items)), nil
	case "object":
		return b.object(s, name, ptr)
	default:
		return nil, fmt.Errorf("%s: unsupported type %q", ptr, s.Type)
	}
}

func (b *bicepBuilder) object(s *JSONSchema, name, ptr string) (types.ITypeReference, error) {
	properties := map[string]types.ObjectTypeProperty{}
	keys := make([]string, 0, len(s.Properties))
	for key := range s.Properties {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		child := s.Properties[key]
		childPtr := ptr + "/" + key
		ref, err := b.typeOf(child, upperFirst(key), childPtr)
		if err != nil {
			return nil, err
		}

		flags := types.TypePropertyFlagsNone
		if slices.Contains(s.Required, key) {
			flags |= types.TypePropertyFlagsRequired
		}
		if b.readOnly[childPtr] {
			flags |= types.TypePropertyFlagsReadOnly
		}
		if b.writeOnly[childPtr] {
			flags |= types.TypePropertyFlagsWriteOnly
		}
		description := child.Description
		// Bicep has no create-only flag, so say it in the description.
		if b.createOnly[childPtr] {
			description = strings.TrimSpace(description + " Can't be changed after the resource is created.")
		}
		properties[key] = types.ObjectTypeProperty{Type: ref, Flags: flags, Description: description}
	}

	var additional types.ITypeReference
	if s.AdditionalProperties != nil {
		ref, err := b.typeOf(s.AdditionalProperties, name+"Value", ptr+"/*")
		if err != nil {
			return nil, err
		}
		additional = ref
	}
	return b.factory.GetReference(b.factory.CreateObjectType(name, properties, additional, nil)), nil
}

func set(values []string) map[string]bool {
	m := make(map[string]bool, len(values))
	for _, v := range values {
		m[v] = true
	}
	return m
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
