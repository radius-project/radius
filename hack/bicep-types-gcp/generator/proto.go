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
	"context"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"strings"

	"github.com/bufbuild/protocompile"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/radius-project/radius/hack/bicep-types-gcp/schema"
)

const (
	longRunningOperation = "google.longrunning.Operation"
	fieldMask            = "google.protobuf.FieldMask"
)

// protoType is what a proto says about one resource type.
type protoType struct {
	file     string
	message  protoreflect.MessageDescriptor
	resource *annotations.ResourceDescriptor

	// The AIP standard methods of the resource.
	create, get, update, delete, list protoreflect.MethodDescriptor
}

// compileProtos compiles the vendored googleapis protos. The standard google/protobuf files come with the compiler.
func compileProtos(ctx context.Context, inputs fs.FS, files []string) (map[string]protoreflect.FileDescriptor, error) {
	compiler := protocompile.Compiler{
		Resolver: protocompile.WithStandardImports(&protocompile.SourceResolver{
			Accessor: func(file string) (io.ReadCloser, error) {
				return inputs.Open(path.Join(googleapisDir, file))
			},
		}),
	}
	compiled, err := compiler.Compile(ctx, files...)
	if err != nil {
		return nil, fmt.Errorf("failed to compile the protos: %w", err)
	}
	result := map[string]protoreflect.FileDescriptor{}
	for _, file := range compiled {
		result[file.Path()] = file
	}
	return result, nil
}

// readProtoType finds a kind's message and its standard methods in a compiled proto file.
func readProtoType(file protoreflect.FileDescriptor, kind string) (*protoType, error) {
	message := file.Messages().ByName(protoreflect.Name(kind))
	if message == nil {
		return nil, fmt.Errorf("the proto %s has no message %s", file.Path(), kind)
	}
	t := &protoType{file: file.Path(), message: message}
	if resource, ok := extension(message.Options(), annotations.E_Resource).(*annotations.ResourceDescriptor); ok && resource != nil {
		t.resource = resource
	}
	plural := kind + "s"
	if t.resource != nil && t.resource.GetPlural() != "" {
		plural = upperFirst(t.resource.GetPlural())
	}
	methods := map[string]*protoreflect.MethodDescriptor{
		"Create" + kind: &t.create, "Get" + kind: &t.get, "Update" + kind: &t.update,
		"Delete" + kind: &t.delete, "List" + plural: &t.list,
	}
	for i := 0; i < file.Services().Len(); i++ {
		service := file.Services().Get(i)
		for name, target := range methods {
			if method := service.Methods().ByName(protoreflect.Name(name)); method != nil {
				*target = method
			}
		}
	}
	for name, target := range methods {
		if *target == nil {
			return nil, fmt.Errorf("the proto %s has no %s method", file.Path(), name)
		}
	}
	return t, nil
}

// extension reads an extension from an options message. The compiler leaves custom options as unknown fields, so
// they are parsed again with the registered google.api extensions.
func extension(options proto.Message, xt protoreflect.ExtensionType) any {
	if options == nil {
		return nil
	}
	data, err := proto.Marshal(options)
	if err != nil {
		return nil
	}
	parsed := options.ProtoReflect().New().Interface()
	if err := (proto.UnmarshalOptions{Resolver: protoregistry.GlobalTypes}).Unmarshal(data, parsed); err != nil {
		return nil
	}
	if !proto.HasExtension(parsed, xt) {
		return nil
	}
	return proto.GetExtension(parsed, xt)
}

// fieldBehaviors returns a field's google.api.field_behavior values.
func fieldBehaviors(field protoreflect.FieldDescriptor) []annotations.FieldBehavior {
	behaviors, _ := extension(field.Options(), annotations.E_FieldBehavior).([]annotations.FieldBehavior)
	return behaviors
}

// httpRule returns a method's google.api.http rule.
func httpRule(method protoreflect.MethodDescriptor) (*annotations.HttpRule, error) {
	rule, _ := extension(method.Options(), annotations.E_Http).(*annotations.HttpRule)
	if rule == nil {
		return nil, fmt.Errorf("the method %s has no google.api.http rule", method.FullName())
	}
	return rule, nil
}

// ruleVerb returns the HTTP method and path of a rule.
func ruleVerb(rule *annotations.HttpRule) (string, string) {
	switch pattern := rule.GetPattern().(type) {
	case *annotations.HttpRule_Get:
		return "GET", pattern.Get
	case *annotations.HttpRule_Put:
		return "PUT", pattern.Put
	case *annotations.HttpRule_Post:
		return "POST", pattern.Post
	case *annotations.HttpRule_Delete:
		return "DELETE", pattern.Delete
	case *annotations.HttpRule_Patch:
		return "PATCH", pattern.Patch
	case *annotations.HttpRule_Custom:
		return pattern.Custom.GetKind(), pattern.Custom.GetPath()
	}
	return "", ""
}

// resourceName turns the resource's google.api.resource pattern into a template with the Radius variables, such as
// projects/{project}/topics/{name} for projects/{project}/topics/{topic}, and the same pattern with wildcards, as in
// HTTP rules, such as projects/*/topics/*.
func (t *protoType) resourceName() (template, wildcard string, err error) {
	for _, pattern := range t.resource.GetPattern() {
		if !strings.HasPrefix(pattern, "projects/{project}/") {
			continue
		}
		segments := strings.Split(pattern, "/")
		last := len(segments) - 1
		for i, segment := range segments {
			if !strings.HasPrefix(segment, "{") {
				continue
			}
			switch {
			case i == last:
				segments[i] = "{name}"
			case segment == "{project}" || segment == "{location}":
			default:
				return "", "", fmt.Errorf("the resource pattern %s has a parent %s. Parent resources aren't supported yet", pattern, segment)
			}
		}
		template = strings.Join(segments, "/")
		wildcard = variablePattern.ReplaceAllString(pattern, "*")
		return template, wildcard, nil
	}
	return "", "", fmt.Errorf("the message %s has no resource pattern under projects/{project}", t.message.FullName())
}

var (
	variablePattern = regexp.MustCompile(`\{[a-z_]+\}`)
	bindingPattern  = regexp.MustCompile(`\{([a-z_.]+)(?:=([^}]+))?\}`)
)

// call turns a standard method into a call. Each path binding must be the resource's full name or a parent of it,
// such as {topic=projects/*/topics/*} or {project=projects/*}.
func (t *protoType) call(method protoreflect.MethodDescriptor) (call, *annotations.HttpRule, error) {
	rule, err := httpRule(method)
	if err != nil {
		return call{}, nil, err
	}
	template, wildcard, err := t.resourceName()
	if err != nil {
		return call{}, nil, err
	}
	verb, rulePath := ruleVerb(rule)
	var bindingErr error
	translated := bindingPattern.ReplaceAllStringFunc(rulePath, func(binding string) string {
		match := bindingPattern.FindStringSubmatch(binding)
		pattern := match[2]
		if pattern == "" {
			pattern = "*"
		}
		if pattern == wildcard {
			return template
		}
		if strings.HasPrefix(wildcard, pattern+"/") {
			return strings.Join(strings.Split(template, "/")[:len(strings.Split(pattern, "/"))], "/")
		}
		bindingErr = fmt.Errorf("the method %s binds %s, which is neither %s nor a parent of it", method.FullName(), binding, wildcard)
		return binding
	})
	if bindingErr != nil {
		return call{}, nil, bindingErr
	}
	result := call{method: verb, path: strings.TrimPrefix(translated, "/")}
	result.longRunning = method.Output().FullName() == longRunningOperation
	return result, rule, nil
}

// calls reads the standard methods' calls.
func (t *protoType) calls() (calls, error) {
	c := calls{}
	var err error
	var rule *annotations.HttpRule

	if c.create, rule, err = t.call(t.create); err != nil {
		return c, err
	}
	request := t.create.Input()
	if request.FullName() != t.message.FullName() && rule.GetBody() == "*" {
		field, err := t.resourceField(request)
		if err != nil {
			return c, err
		}
		c.create.bodyField = field.JSONName()
	}
	if idField := request.Fields().ByName(protoreflect.Name(snakeCase(string(t.message.Name())) + "_id")); idField != nil {
		c.create.query = map[string]string{idField.JSONName(): "{name}"}
	}

	if c.get, _, err = t.call(t.get); err != nil {
		return c, err
	}
	if c.delete, _, err = t.call(t.delete); err != nil {
		return c, err
	}

	if c.update, rule, err = t.call(t.update); err != nil {
		return c, err
	}
	request = t.update.Input()
	field, err := t.resourceField(request)
	if err != nil {
		return c, err
	}
	hasMask := false
	for i := 0; i < request.Fields().Len(); i++ {
		f := request.Fields().Get(i)
		if f.Message() != nil && f.Message().FullName() == fieldMask {
			hasMask = true
		}
	}
	c.update.mask = schema.MaskNone
	switch rule.GetBody() {
	case "*":
		c.update.bodyField = field.JSONName()
		if hasMask {
			c.update.mask = schema.MaskInBody
		}
	case string(field.Name()):
		if hasMask {
			c.update.mask = schema.MaskInQuery
		}
	default:
		return c, fmt.Errorf("the method %s has body %q, which isn't the resource", t.update.FullName(), rule.GetBody())
	}

	if c.list, _, err = t.call(t.list); err != nil {
		return c, err
	}
	response := t.list.Output()
	for i := 0; i < response.Fields().Len(); i++ {
		f := response.Fields().Get(i)
		if f.IsList() && f.Message() != nil && f.Message().FullName() == t.message.FullName() {
			c.list.itemsField = f.JSONName()
		}
	}
	if c.list.itemsField == "" {
		return c, fmt.Errorf("the method %s returns no list of %s", t.list.FullName(), t.message.Name())
	}
	return c, nil
}

// resourceField returns the field of a request message that holds the resource.
func (t *protoType) resourceField(request protoreflect.MessageDescriptor) (protoreflect.FieldDescriptor, error) {
	for i := 0; i < request.Fields().Len(); i++ {
		f := request.Fields().Get(i)
		if f.Message() != nil && f.Message().FullName() == t.message.FullName() {
			return f, nil
		}
	}
	return nil, fmt.Errorf("the request %s has no %s field", request.FullName(), t.message.Name())
}
