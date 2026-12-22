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
	"fmt"
	"regexp"
	"slices"
	"strings"

	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/radius-project/radius/hack/bicep-types-gcp/schema"
)

const (
	nameProperty      = "name"
	idProperty        = "id"
	propertiesPointer = "/properties"
)

// builder builds one type's schema.
type builder struct {
	t        CatalogType
	doc      *discoveryDocument
	proto    *protoType
	override *Override

	// createMethod is the ID of the Discovery create method, such as storage.buckets.insert, whose
	// annotations.required marks the fields a create needs.
	createMethod string

	s          *schema.Schema
	readOnly   set
	createOnly set
	writeOnly  set
	required   set

	// unmatched lists the proto fields with behaviors that the Discovery document doesn't have.
	unmatched []string
}

// buildSchema builds a type's Radius schema.
func buildSchema(t CatalogType, doc *discoveryDocument, proto *protoType, override *Override) (*schema.Schema, error) {
	b := &builder{
		t: t, doc: doc, proto: proto, override: override,
		s:        &schema.Schema{TypeName: t.Type, Definitions: map[string]*schema.Property{}},
		readOnly: set{}, createOnly: set{}, writeOnly: set{}, required: set{},
	}
	if err := b.build(); err != nil {
		return nil, fmt.Errorf("%s: %w", t.Type, err)
	}
	return b.s, nil
}

func (b *builder) build() error {
	kind := b.t.Kind()
	root := b.doc.Schemas[kind]
	if root == nil {
		return fmt.Errorf("the Discovery document %s has no schema %s", b.doc.ID, kind)
	}
	if root.Properties[nameProperty] == nil {
		return fmt.Errorf("the Discovery schema %s has no name field", kind)
	}
	b.s.Description = root.Description
	if b.override.Description != "" {
		b.s.Description = b.override.Description
	}
	b.s.Properties = b.convertProperties(root.Properties)
	if len(b.s.Definitions) == 0 {
		b.s.Definitions = nil
	}

	// The API calls come from the proto when there is one, since its HTTP rules say where the update mask goes.
	var c calls
	var err error
	collection, collectionErr := b.doc.findCollection(kind, b.override.DiscoveryCollection)
	if collectionErr == nil {
		if create, err := collection.method("insert", "create"); err == nil {
			b.createMethod = create.ID
		}
	}
	if b.proto != nil {
		if c, err = b.proto.calls(); err != nil {
			return err
		}
	} else {
		if collectionErr != nil {
			return collectionErr
		}
		if c, err = b.doc.discoveryCalls(collection, kind); err != nil {
			return err
		}
	}
	if b.s.API, err = fitAPI(b.t.Type, b.doc.RootURL, b.doc.ServicePath, c); err != nil {
		return err
	}

	var message protoreflect.MessageDescriptor
	if b.proto != nil {
		message = b.proto.message
	}
	b.walk(root, message, propertiesPointer, []string{kind})
	if len(b.unmatched) > 0 {
		return fmt.Errorf("the proto has field behaviors for fields the Discovery document doesn't have: %s. Check that the googleapis and Discovery pins are close in time", strings.Join(b.unmatched, ", "))
	}

	if err := b.applyName(); err != nil {
		return err
	}
	if err := b.applyOverride(); err != nil {
		return err
	}
	return b.finish()
}

// convertProperties turns Discovery properties into JSON Schemas, copying the schemas they reference into the
// definitions.
func (b *builder) convertProperties(properties map[string]*discoverySchema) map[string]*schema.Property {
	result := map[string]*schema.Property{}
	for name, property := range properties {
		result[name] = b.convert(property)
	}
	return result
}

func (b *builder) convert(d *discoverySchema) *schema.Property {
	p := &schema.Property{
		Description: d.Description, Format: d.Format, Enum: d.Enum, Pattern: d.Pattern,
		Minimum: d.Minimum, Maximum: d.Maximum, Deprecated: d.Deprecated,
	}
	if d.Ref != "" {
		b.addDefinition(d.Ref)
		p.Ref = "#/definitions/" + d.Ref
		return p
	}
	if d.Type != "any" {
		p.Type = d.Type
	}
	if d.Properties != nil {
		p.Properties = b.convertProperties(d.Properties)
		for _, name := range sortedKeys(d.Properties) {
			if d.Properties[name].Required {
				p.Required = append(p.Required, name)
			}
		}
	}
	if d.AdditionalProperties != nil {
		p.AdditionalProperties = b.convert(d.AdditionalProperties)
	}
	if d.Items != nil {
		p.Items = b.convert(d.Items)
	}
	return p
}

func (b *builder) addDefinition(name string) {
	if _, ok := b.s.Definitions[name]; ok {
		return
	}
	// Reserve the name first, so a schema that references itself doesn't recurse forever.
	b.s.Definitions[name] = nil
	b.s.Definitions[name] = b.convert(b.doc.Schemas[name])
}

// resolve follows a Discovery $ref.
func (b *builder) resolve(d *discoverySchema) *discoverySchema {
	if d != nil && d.Ref != "" {
		return b.doc.Schemas[d.Ref]
	}
	return d
}

// walk visits the properties of a Discovery object schema and, in parallel, the fields of its proto message, and
// records what each says about the property at pointer. stack holds the definitions on the way, so a schema that
// contains itself is visited once.
func (b *builder) walk(object *discoverySchema, message protoreflect.MessageDescriptor, pointer string, stack []string) {
	matched := map[string]bool{}
	for _, name := range sortedKeys(object.Properties) {
		property := object.Properties[name]
		path := pointer + "/" + name
		if property.ReadOnly {
			b.readOnly.add(path)
		}
		if property.Required || slices.Contains(property.Annotations.Required, b.createMethod) && b.createMethod != "" {
			b.required.add(path)
		}
		var field protoreflect.FieldDescriptor
		if message != nil {
			field = message.Fields().ByJSONName(name)
		}
		if field != nil {
			matched[string(field.Name())] = true
			b.applyBehaviors(path, field)
		}
		b.descend(property, field, path, stack)
	}
	if message == nil {
		return
	}
	for i := 0; i < message.Fields().Len(); i++ {
		field := message.Fields().Get(i)
		if matched[string(field.Name())] {
			continue
		}
		for _, behavior := range fieldBehaviors(field) {
			if behavior != annotations.FieldBehavior_OPTIONAL {
				b.unmatched = append(b.unmatched, string(field.FullName()))
				break
			}
		}
	}
}

// descend walks into a property's object, array items or map values. field is the property's proto field, if any.
func (b *builder) descend(property *discoverySchema, field protoreflect.FieldDescriptor, path string, stack []string) {
	var message protoreflect.MessageDescriptor
	switch {
	case field == nil:
	case field.IsMap():
		message = field.MapValue().Message()
	default:
		message = field.Message()
	}
	// Well-known types such as Duration and Timestamp are strings in JSON and have no fields to walk.
	if message != nil && strings.HasPrefix(string(message.FullName()), "google.protobuf.") {
		message = nil
	}
	b.descendValue(property, message, path, stack)
}

// descendValue walks into a value whose proto message, for an object or the items or values of one, is message.
func (b *builder) descendValue(property *discoverySchema, message protoreflect.MessageDescriptor, path string, stack []string) {
	if property.Ref != "" {
		if slices.Contains(stack, property.Ref) {
			return
		}
		stack = append(slices.Clone(stack), property.Ref)
	}
	target := b.resolve(property)
	switch {
	case target == nil:
	case target.Items != nil:
		b.descendValue(target.Items, message, path+"/*", stack)
	case target.AdditionalProperties != nil:
		b.descendValue(target.AdditionalProperties, message, path+"/*", stack)
	case target.Properties != nil:
		b.walk(target, message, path, stack)
	}
}

// applyBehaviors records a proto field's google.api.field_behavior values.
func (b *builder) applyBehaviors(path string, field protoreflect.FieldDescriptor) {
	for _, behavior := range fieldBehaviors(field) {
		switch behavior {
		case annotations.FieldBehavior_OUTPUT_ONLY:
			b.readOnly.add(path)
		case annotations.FieldBehavior_IMMUTABLE:
			b.createOnly.add(path)
		case annotations.FieldBehavior_INPUT_ONLY:
			b.writeOnly.add(path)
		case annotations.FieldBehavior_REQUIRED:
			b.required.add(path)
		}
	}
}

// applyName sets up the resource's name. properties.name is always the short ID the template sets. When the API's
// name field holds the full resource name, as Pub/Sub's does, the full name is exposed in the read-only id.
func (b *builder) applyName() error {
	namePath := propertiesPointer + "/" + nameProperty
	if b.readOnly[namePath] {
		return fmt.Errorf("the name is output only, so GCP assigns it. Server-assigned names aren't supported yet")
	}
	b.s.PrimaryIdentifier = []string{namePath}
	b.createOnly.add(namePath)
	b.required.add(namePath)
	if b.proto == nil || b.proto.resource == nil {
		return nil
	}
	b.s.API.FullName = true
	if b.s.Properties[idProperty] != nil {
		return fmt.Errorf("the API has its own %s field, so the full name can't be exposed in it", idProperty)
	}
	full := b.s.API.ResourcePath
	kind := strings.ToLower(b.t.Kind())
	b.s.Properties[nameProperty] = &schema.Property{
		Type:        "string",
		Description: fmt.Sprintf("The %s's ID, {name} in its full name %s. Radius sends the full name to GCP.", kind, full),
	}
	b.s.Properties[idProperty] = &schema.Property{
		Type:        "string",
		Description: fmt.Sprintf("The %s's full name, %s. Reference it from another resource that takes the full name.", kind, full),
	}
	b.readOnly.add(propertiesPointer + "/" + idProperty)
	return nil
}

func (b *builder) applyOverride() error {
	o := b.override
	for _, entry := range []struct {
		name     string
		pointers []string
		target   set
	}{
		{"readOnly", o.ReadOnly, b.readOnly},
		{"createOnly", o.CreateOnly, b.createOnly},
		{"writeOnly", o.WriteOnly, b.writeOnly},
		{"required", o.Required, b.required},
	} {
		for _, pointer := range entry.pointers {
			if _, err := resolvePointer(b.s, pointer); err != nil {
				return fmt.Errorf("the override's %s entry %s: %w", entry.name, pointer, err)
			}
			if entry.target[pointer] {
				return fmt.Errorf("the override's %s entry %s is already in the generated set. Remove it from the override", entry.name, pointer)
			}
			entry.target.add(pointer)
		}
	}
	for _, pointer := range o.Unordered {
		property, err := propertyNode(b.s, pointer)
		if err != nil {
			return fmt.Errorf("the override's unordered entry %s: %w", pointer, err)
		}
		if array, _ := resolvePointer(b.s, pointer); array == nil || array.Type != "array" {
			return fmt.Errorf("the override's unordered entry %s isn't an array", pointer)
		}
		unordered := false
		property.InsertionOrder = &unordered
	}
	for _, pointer := range sortedKeys(o.PropertyTransform) {
		if b.readOnly[pointer] {
			return fmt.Errorf("the override's propertyTransform entry %s is read-only, so a template never sets it", pointer)
		}
		if err := checkTransform(b.s, pointer, o.PropertyTransform[pointer]); err != nil {
			return fmt.Errorf("the override's propertyTransform entry %s: %w", pointer, err)
		}
	}
	if len(o.PropertyTransform) > 0 {
		b.s.PropertyTransform = o.PropertyTransform
	}
	b.s.Metadata.IdentityScope = o.Metadata.IdentityScope
	b.s.Metadata.OnDelete = o.Metadata.OnDelete
	b.s.API.WaitAfterCreate = o.WaitAfterCreate
	return nil
}

// finish turns the sets into the schema's lists and puts each required property in its object's required list.
func (b *builder) finish() error {
	for _, pointer := range b.writeOnly.sorted() {
		if b.readOnly[pointer] {
			return fmt.Errorf("%s is both read-only and write-only", pointer)
		}
	}
	for _, s := range []set{b.readOnly, b.createOnly, b.writeOnly} {
		for pointer := range s {
			if _, err := resolvePointer(b.s, pointer); err != nil {
				return fmt.Errorf("%s: %w", pointer, err)
			}
		}
	}
	b.s.ReadOnlyProperties = b.readOnly.sorted()
	b.s.WriteOnlyProperties = b.writeOnly.sorted()
	for _, pointer := range b.createOnly.sorted() {
		// A read-only property can't be set at all, so create-only says nothing more.
		if !b.readOnly[pointer] {
			b.s.CreateOnlyProperties = append(b.s.CreateOnlyProperties, pointer)
		}
	}
	for _, pointer := range b.required.sorted() {
		if b.readOnly[pointer] {
			continue
		}
		parent, name := pointer[:strings.LastIndex(pointer, "/")], pointer[strings.LastIndex(pointer, "/")+1:]
		if parent == propertiesPointer {
			b.s.Required = appendUnique(b.s.Required, name)
			continue
		}
		object, err := resolvePointer(b.s, parent)
		if err != nil {
			return fmt.Errorf("%s: %w", pointer, err)
		}
		object.Required = appendUnique(object.Required, name)
		slices.Sort(object.Required)
	}
	slices.Sort(b.s.Required)
	return nil
}

// transformFunction matches a function call in a property transform.
var transformFunction = regexp.MustCompile(`\$([A-Za-z]+)\s*\(`)

// transformFunctions are the functions UCP evaluates in a property transform. UCP compares a property whose transform
// uses anything else as it is, so the generator rejects other functions rather than emit a rule UCP ignores.
var transformFunctions = []string{"lowercase", "uppercase", "join", "string"}

// checkTransform checks that a property transform names a string property that a template can set, or the string
// items of such an array, and uses only the functions UCP evaluates.
func checkTransform(s *schema.Schema, pointer, expression string) error {
	property, err := resolvePointer(s, pointer)
	if err != nil {
		return err
	}
	if property.Type != "string" {
		return fmt.Errorf("the property is a %q, but a transform applies to a string", property.Type)
	}
	if parent, ok := strings.CutSuffix(pointer, "/*"); ok {
		// UCP reads an array's item by the array's name. A map value has no such name.
		holder, err := resolvePointer(s, parent)
		if err != nil {
			return err
		}
		if holder.Type != "array" {
			return fmt.Errorf("a transform can name an array's items, but not a map's values")
		}
	}
	matches := transformFunction.FindAllStringSubmatch(expression, -1)
	if len(matches) == 0 {
		return fmt.Errorf("the expression %q calls no function", expression)
	}
	for _, match := range matches {
		if !slices.Contains(transformFunctions, match[1]) {
			return fmt.Errorf("the expression %q uses $%s. UCP evaluates only $%s", expression, match[1], strings.Join(transformFunctions, ", $"))
		}
	}
	return nil
}

// propertyNode returns the property a JSON Pointer names as it appears in its parent, without following a $ref on
// it, so a keyword set on it, such as insertionOrder, sits next to the $ref.
func propertyNode(s *schema.Schema, pointer string) (*schema.Property, error) {
	index := strings.LastIndex(pointer, "/")
	parentPointer, name := pointer[:index], pointer[index+1:]
	if name == "*" {
		return nil, fmt.Errorf("the pointer names an item or value, not a property")
	}
	if parentPointer == propertiesPointer {
		if p := s.Properties[name]; p != nil {
			return p, nil
		}
		return nil, fmt.Errorf("the schema has no property %s", name)
	}
	parent, err := resolvePointer(s, parentPointer)
	if err != nil {
		return nil, err
	}
	if p := parent.Properties[name]; p != nil {
		return p, nil
	}
	return nil, fmt.Errorf("the schema has no property %s", name)
}

// resolvePointer returns the property a JSON Pointer such as /properties/pushConfig/attributes/* names, following
// $refs into the definitions. A property that is a $ref resolves to its definition.
func resolvePointer(s *schema.Schema, pointer string) (*schema.Property, error) {
	rest, ok := strings.CutPrefix(pointer, propertiesPointer+"/")
	if !ok {
		return nil, fmt.Errorf("the pointer isn't under %s/", propertiesPointer)
	}
	deref := func(p *schema.Property) *schema.Property {
		for p != nil && p.Ref != "" {
			p = s.Definitions[strings.TrimPrefix(p.Ref, "#/definitions/")]
		}
		return p
	}
	current := &schema.Property{Properties: s.Properties}
	for _, part := range strings.Split(rest, "/") {
		var next *schema.Property
		switch {
		case part == "*" && current.Items != nil:
			next = current.Items
		case part == "*" && current.AdditionalProperties != nil:
			next = current.AdditionalProperties
		default:
			next = current.Properties[part]
		}
		current = deref(next)
		if current == nil {
			return nil, fmt.Errorf("the schema has no property %s", part)
		}
	}
	return current, nil
}
