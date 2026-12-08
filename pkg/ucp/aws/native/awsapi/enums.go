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

package awsapi

import (
	"maps"
	"reflect"
	"slices"
	"strings"
)

// emptyEnum returns the failure for the first value of v, a template value Decode reads into the type t, that sets an
// enum field to "", or nil when there is none. The AWS SDK sends an enum field only when it isn't "", so AWS would
// keep its value or use its default, and the template would read as changed on every deploy. path is the path of v.
func emptyEnum(v any, t reflect.Type, path string) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch v := v.(type) {
	case map[string]any:
		if t.Kind() == reflect.Map {
			for _, k := range slices.Sorted(maps.Keys(v)) {
				if err := emptyEnum(v[k], t.Elem(), join(path, k)); err != nil {
					return err
				}
			}
			return nil
		}
		if t.Kind() != reflect.Struct {
			return nil
		}
		for _, k := range slices.Sorted(maps.Keys(v)) {
			if field, ok := fieldOf(t, k); ok {
				if err := emptyEnum(v[k], field.Type, join(path, k)); err != nil {
					return err
				}
			}
		}
	case []any:
		if t.Kind() != reflect.Slice && t.Kind() != reflect.Array {
			return nil
		}
		for _, item := range v {
			// An enum item of a list is sent even when it is "", so only objects in lists, including lists of
			// lists such as a CodeBuild webhook's FilterGroups, are checked.
			switch item.(type) {
			case map[string]any, []any:
				if err := emptyEnum(item, t.Elem(), join(path, "*")); err != nil {
					return err
				}
			}
		}
	case string:
		if values, ok := enumValues(t); ok && v == "" {
			return emptyEnumFailure(path, values)
		}
	}
	return nil
}

// CheckEnums returns the failure Decode returns for properties that set an enum field of out, an AWS SDK struct or a
// pointer to one, to "". A handler that builds out itself, rather than with Decode, uses it.
func CheckEnums(properties map[string]any, out any) error {
	return emptyEnum(properties, reflect.TypeOf(out), "")
}

// EmptyEnum returns the Empty failure for the property at path, an enum of type T such as types.ChannelClass, that a
// template sets to "", naming the values AWS takes. A handler that builds an enum field itself, rather than with
// Decode, uses it.
func EmptyEnum[T interface {
	~string
	Values() []T
}](path string) error {
	values, _ := enumValues(reflect.TypeFor[T]())
	return emptyEnumFailure(path, values)
}

func emptyEnumFailure(path string, values []string) error {
	return Empty(path, "set one of "+strings.Join(values, ", "))
}

func join(path string, name string) string {
	if path == "" {
		return name
	}
	return path + "/" + name
}

// fieldOf returns the field of the struct type t that encoding/json sets from the property name: the field its json
// tag names, or else the one named name, ignoring case, including fields of embedded structs.
func fieldOf(t reflect.Type, name string) (reflect.StructField, bool) {
	var folded *reflect.StructField
	for i := range t.NumField() {
		f := t.Field(i)
		tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if tag == "-" {
			continue
		}
		if f.Anonymous && tag == "" {
			inner := f.Type
			if inner.Kind() == reflect.Pointer {
				inner = inner.Elem()
			}
			if inner.Kind() == reflect.Struct {
				if found, ok := fieldOf(inner, name); ok {
					return found, true
				}
			}
			continue
		}
		if !f.IsExported() {
			continue
		}
		key := f.Name
		if tag != "" {
			key = tag
		}
		if key == name {
			return f, true
		}
		if folded == nil && strings.EqualFold(key, name) {
			folded = &f
		}
	}
	if folded != nil {
		return *folded, true
	}
	return reflect.StructField{}, false
}

// enumValues returns the values of t, sorted, when t is an AWS SDK enum: a string type with a Values method that
// returns them.
func enumValues(t reflect.Type) ([]string, bool) {
	if t.Kind() != reflect.String || t.PkgPath() == "" {
		return nil, false
	}
	method, ok := t.MethodByName("Values")
	if !ok || method.Type.NumIn() != 1 || method.Type.NumOut() != 1 || method.Type.Out(0) != reflect.SliceOf(t) {
		return nil, false
	}
	list := reflect.Zero(t).MethodByName("Values").Call(nil)[0]
	out := make([]string, 0, list.Len())
	for i := range list.Len() {
		out = append(out, list.Index(i).String())
	}
	slices.Sort(out)
	return out, true
}
