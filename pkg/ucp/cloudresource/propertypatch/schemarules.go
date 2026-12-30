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

package propertypatch

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"time"
)

// schemaRules are the rules of a CloudFormation resource type schema for values AWS reports in a different form than
// the template set them:
//
//   - Arrays the schema marks "insertionOrder": false are compared ignoring order, as multisets.
//
//   - A property with a "propertyTransform" matches when AWS's value matches the transformed template value. See
//     transform for the supported expressions.
//
//   - A string property with "format": "google-duration" matches a value of the same length of time in another form,
//     such as 3.5s and 3.500s, as Google APIs return durations with 0, 3, 6, or 9 fractional digits.
//
//   - An enum's first value is what Google's APIs leave out of a read, so one the cloud reports nothing for is unchanged
//     when the last deploy set it too.
//
//   - A transform at an array's items, such as "/properties/dataLocations/*", reads the item by the array's name, such
//     as "$uppercase(dataLocations)".
//
// Paths are relative to the properties object, like the keys of FlattenProperties, with "*" for the items of an array.
type schemaRules struct {
	unordered  map[string]bool
	transforms map[string]*transform
	durations  map[string]bool

	// firsts are the first values of the enums.
	firsts map[string]any
}

type schemaNode struct {
	Ref            string                `json:"$ref"`
	InsertionOrder *bool                 `json:"insertionOrder"`
	Items          *schemaNode           `json:"items"`
	Properties     map[string]schemaNode `json:"properties"`
	OneOf          []schemaNode          `json:"oneOf"`
	AnyOf          []schemaNode          `json:"anyOf"`
	AllOf          []schemaNode          `json:"allOf"`
	Format         string                `json:"format"`
	Enum           []any                 `json:"enum"`
}

type rulesSchema struct {
	Properties  map[string]schemaNode `json:"properties"`
	Definitions map[string]schemaNode `json:"definitions"`
}

type transformsSchema struct {
	PropertyTransform map[string]any `json:"propertyTransform"`
}

// maxSchemaDepth bounds the walk through nested and recursive definitions.
const maxSchemaDepth = 12

// parseSchemaRules reads the unordered arrays and the property transforms of a CloudFormation resource type schema.
// A part of the schema in a shape it does not expect is skipped, so those properties are compared as they are.
func parseSchemaRules(schema []byte) *schemaRules {
	r := &schemaRules{unordered: map[string]bool{}, transforms: map[string]*transform{}, durations: map[string]bool{}, firsts: map[string]any{}}

	parsed := rulesSchema{}
	if err := json.Unmarshal(schema, &parsed); err == nil {
		for name, node := range parsed.Properties {
			r.walk(parsed.Definitions, node, name, 0)
		}
	}

	transforms := transformsSchema{}
	if err := json.Unmarshal(schema, &transforms); err == nil {
		for pointer, value := range transforms.PropertyTransform {
			path, ok := strings.CutPrefix(pointer, "/properties/")
			expression, isString := value.(string)
			if !ok || !isString {
				continue
			}
			// A transform with an unsupported function or syntax is left out, so the property is compared as it is.
			if t, err := parseTransform(expression); err == nil {
				r.transforms[path] = t
			}
		}
	}
	return r
}

func (r *schemaRules) walk(definitions map[string]schemaNode, node schemaNode, path string, depth int) {
	if depth > maxSchemaDepth {
		return
	}
	if ref, ok := strings.CutPrefix(node.Ref, "#/definitions/"); ok {
		if def, found := definitions[ref]; found {
			// Fields set next to $ref, such as insertionOrder, apply too.
			if node.InsertionOrder != nil && def.InsertionOrder == nil {
				def.InsertionOrder = node.InsertionOrder
			}
			r.walk(definitions, def, path, depth+1)
		}
		return
	}
	if node.InsertionOrder != nil && !*node.InsertionOrder {
		r.unordered[path] = true
	}
	if node.Format == "google-duration" {
		r.durations[path] = true
	}
	if len(node.Enum) > 0 {
		r.firsts[path] = node.Enum[0]
	}
	if node.Items != nil {
		r.walk(definitions, *node.Items, path+"/*", depth+1)
	}
	for name, child := range node.Properties {
		r.walk(definitions, child, path+"/"+name, depth+1)
	}
	for _, branches := range [][]schemaNode{node.OneOf, node.AnyOf, node.AllOf} {
		for _, branch := range branches {
			r.walk(definitions, branch, path, depth+1)
		}
	}
}

// equivalentAt reports whether the template's value of the property at path and the value AWS reports mean the same
// thing. Values are JSON decoded into any, as GeneratePatch reads them. desiredRoot is the template's whole properties
// object, which property transforms read.
func (r *schemaRules) equivalentAt(path string, desired any, current any, desiredRoot map[string]any) bool {
	if reflect.DeepEqual(desired, current) {
		return true
	}
	if r == nil || (len(r.unordered) == 0 && len(r.transforms) == 0 && len(r.durations) == 0) {
		return false
	}
	segments := PathSegments(path)
	parent, _ := valueAt(desiredRoot, segments[:len(segments)-1])
	parentMap, _ := parent.(map[string]any)
	return r.equivalent(segments, desired, current, parentMap, desiredRoot)
}

func (r *schemaRules) equivalent(segments []string, desired any, current any, parent map[string]any, root map[string]any) bool {
	if reflect.DeepEqual(desired, current) {
		return true
	}
	path := JoinPath(segments)
	switch d := desired.(type) {
	case []any:
		c, ok := current.([]any)
		if !ok || len(d) != len(c) {
			return false
		}
		items := append(append([]string{}, segments...), "*")
		// A transform at the items reads each item by the array's name.
		item := func(v any) map[string]any {
			if len(segments) == 0 {
				return nil
			}
			return map[string]any{segments[len(segments)-1]: v}
		}
		if !r.unordered[path] {
			for i := range d {
				if !r.equivalent(items, d[i], c[i], item(d[i]), root) {
					return false
				}
			}
			return true
		}
		matches := make([][]bool, len(d))
		for i := range d {
			matches[i] = make([]bool, len(c))
			for j := range c {
				matches[i][j] = r.equivalent(items, d[i], c[j], item(d[i]), root)
			}
		}
		return perfectMatching(matches)
	case map[string]any:
		c, ok := current.(map[string]any)
		if !ok {
			return false
		}
		for k := range c {
			if _, set := d[k]; !set && c[k] != nil {
				return false
			}
		}
		for k, v := range d {
			if !r.equivalent(append(append([]string{}, segments...), k), v, c[k], d, root) {
				return false
			}
		}
		return true
	default:
		if r.durations[path] && sameDuration(desired, current) {
			return true
		}
		t := r.transforms[path]
		return t != nil && t.matches(parent, root, current)
	}
}

// sameDuration reports whether two google-duration values, such as 3.5s and 3.500s, are the same length of time.
func sameDuration(a any, b any) bool {
	as, ok1 := a.(string)
	bs, ok2 := b.(string)
	if !ok1 || !ok2 || !strings.HasSuffix(as, "s") || !strings.HasSuffix(bs, "s") {
		return false
	}
	ad, err1 := time.ParseDuration(as)
	bd, err2 := time.ParseDuration(bs)
	return err1 == nil && err2 == nil && ad == bd
}

// listFields says which fields inside list items fillAt can take from AWS. Paths are segments, with "*" for the items
// of a list, so a map key that holds a "/", such as aws:PrincipalTag/team, stays one segment.
type listFields struct {
	// writeOnly are the schema's write-only paths, relative to the properties object, such as Users/*/Password. AWS
	// never returns them, so the template's value is kept, and the fingerprints decide whether to send it.
	writeOnly [][]string

	// awsOwned reports whether a field AWS has inside a list item and the template doesn't set, such as
	// VpcConfigs/*/SecurityGroups, is AWS's, so it stays. Otherwise the patch removes it.
	awsOwned func(path []string) bool

	// leftOut reports whether a read may leave out v, at path. Nil means isEmptyValue.
	leftOut func(path []string, v any) bool
}

// writeOnlyAt reports whether path is at or inside a write-only path.
func (f listFields) writeOnlyAt(path []string) bool {
	return slices.ContainsFunc(f.writeOnly, func(w []string) bool {
		return len(path) >= len(w) && slices.Equal(path[:len(w)], w)
	})
}

// onlyWriteOnly reports whether v, at path, holds only values at write-only paths, such as an Auth object that holds
// only a write-only Password. AWS never returns such a value.
func (f listFields) onlyWriteOnly(path []string, v any) bool {
	if f.writeOnlyAt(path) {
		return true
	}
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			if !f.onlyWriteOnly(append(slices.Clone(path), k), child) {
				return false
			}
		}
		return len(t) > 0
	case []any:
		for _, item := range t {
			if !f.onlyWriteOnly(append(slices.Clone(path), "*"), item) {
				return false
			}
		}
		return len(t) > 0
	}
	return false
}

// readsAsNothing reports whether a read that leaves out empty values reports nothing for v, at path: v is an empty
// list, "", or an object that holds only such values, and none of them is at a write-only path. An empty object
// counts as a value, so it is sent.
func (f listFields) readsAsNothing(path []string, v any) bool {
	if f.writeOnlyAt(path) {
		return false
	}
	if m, ok := v.(map[string]any); ok {
		for k, child := range m {
			if !f.readsAsNothing(append(slices.Clone(path), k), child) {
				return false
			}
		}
		return len(m) > 0
	}
	if f.leftOut != nil {
		return f.leftOut(path, v)
	}
	return isEmptyValue(v)
}

// leftOut reports whether a read may leave out v, at path: an empty value, or an enum's first value.
func (r *schemaRules) leftOut(path []string, v any) bool {
	first, ok := r.firsts[JoinPath(path)]
	return isEmptyValue(v) || (ok && reflect.DeepEqual(first, v))
}

// fillAt returns the template's value of the list at path with the fields AWS filled in inside its items, such as a
// default security group, and whether every value the template sets inside the list matches AWS's, by the schema's
// rules. It doesn't match when AWS lacks an item or a field the template sets: then the template's value is sent.
// desiredRoot is the template's whole properties object, which property transforms read.
func (r *schemaRules) fillAt(path string, desired []any, current any, desiredRoot map[string]any, fields listFields) (any, bool) {
	segments := PathSegments(path)
	parent, _ := valueAt(desiredRoot, segments[:len(segments)-1])
	parentMap, _ := parent.(map[string]any)
	return r.fill(segments, desired, current, parentMap, desiredRoot, fields)
}

func (r *schemaRules) fill(segments []string, desired any, current any, parent map[string]any, root map[string]any, fields listFields) (any, bool) {
	if r.equivalent(segments, desired, current, parent, root) {
		return current, true
	}
	switch d := desired.(type) {
	case []any:
		c, ok := current.([]any)
		if !ok || len(d) != len(c) {
			return nil, false
		}
		items := append(slices.Clone(segments), "*")
		out := make([]any, len(c))
		if !r.unordered[JoinPath(segments)] {
			for i := range d {
				if out[i], ok = r.fill(items, d[i], c[i], nil, root, fields); !ok {
					return nil, false
				}
			}
			return out, true
		}
		filled := make([][]any, len(d))
		matches := make([][]bool, len(d))
		for i := range d {
			filled[i] = make([]any, len(c))
			matches[i] = make([]bool, len(c))
			for j := range c {
				filled[i][j], matches[i][j] = r.fill(items, d[i], c[j], nil, root, fields)
			}
		}
		owner, ok := matchItems(matches)
		if !ok {
			return nil, false
		}
		// Keep AWS's order, so items that match produce no patch.
		for j, i := range owner {
			out[j] = filled[i][j]
		}
		return out, true
	case map[string]any:
		c, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		out := map[string]any{}
		for k, v := range d {
			field := append(slices.Clone(segments), k)
			cv, has := c[k]
			switch {
			case cv == nil && fields.readsAsNothing(field, v) && fields.awsOwned(field):
				// AWS reports nothing (missing or null), and a read may leave out an empty list, string, or object.
				// The last deploy set nothing the template drops here.
				if has {
					out[k] = nil
				}
			case has:
				if out[k], ok = r.fill(field, v, cv, d, root, fields); !ok {
					return nil, false
				}
			case v == nil:
			case fields.onlyWriteOnly(field, v):
				out[k] = v
			default:
				return nil, false
			}
		}
		for k, cv := range c {
			if _, set := d[k]; !set && fields.awsOwned(append(slices.Clone(segments), k)) {
				out[k] = cv
			}
		}
		return out, true
	}
	return nil, false
}

// perfectMatching reports whether every template item can be paired with its own AWS item, where matches[i][j]
// reports whether template item i matches AWS item j. An item can match more than one counterpart when transforms
// overlap, such as "8.4" and "8.4.11" both matching "8.4.11", so an earlier pairing moves when that frees a match for
// a later item (augmenting paths).
func perfectMatching(matches [][]bool) bool {
	_, ok := matchItems(matches)
	return ok
}

// matchItems pairs every template item with its own AWS item, as perfectMatching does. It returns the template item
// paired with each AWS item, and whether every template item has one.
func matchItems(matches [][]bool) (map[int]int, bool) {
	owner := map[int]int{}
	var assign func(i int, seen map[int]bool) bool
	assign = func(i int, seen map[int]bool) bool {
		for j, ok := range matches[i] {
			if !ok || seen[j] {
				continue
			}
			seen[j] = true
			if k, taken := owner[j]; !taken || assign(k, seen) {
				owner[j] = i
				return true
			}
		}
		return false
	}
	for i := range matches {
		if !assign(i, map[int]bool{}) {
			return nil, false
		}
	}
	return owner, true
}

// valueAt returns the value at the path given by segments inside obj.
func valueAt(obj any, segments []string) (any, bool) {
	current := obj
	for _, segment := range segments {
		// A value that is not an object has no fields: the lookup on a nil map finds nothing.
		m, _ := current.(map[string]any)
		var ok bool
		if current, ok = m[segment]; !ok {
			return nil, false
		}
	}
	return current, true
}
