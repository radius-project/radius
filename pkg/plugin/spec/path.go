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

package spec

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/radius-project/radius/pkg/plugin/rest"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// parent is a path parameter that is neither the scope nor the resource's own name, such as the instance of a
// database. The template sets it as a property, and it is part of the resource's identifier.
type parent struct {
	// param is the parameter's name in the spec, such as instancesId, and property the property's, such as instance.
	param, property string

	// value is what the property is when the template leaves it out, or "" when the template must set it.
	value string
}

// resourceTemplate is a resource's path with placeholders for the scope, the parents, and {name}.
type resourceTemplate struct {
	path    string
	parents []parent
}

var paramSuffix = regexp.MustCompile(`(_id|Id|ID)\d*$`)

// propertyName returns the property a path parameter becomes, such as instance for instancesId.
func propertyName(param string) string {
	name := kindName(paramSuffix.ReplaceAllString(param, ""))
	if name == "" {
		return param
	}
	return strings.ToLower(name[:1]) + name[1:]
}

// template turns a path with raw parameters into one with the scope's placeholders, {name}, and a placeholder for each
// parent. A parameter defaults names, such as region, becomes a property with a default even when the scope has it.
func template(path string, nameParam string, scope []string, defaults map[string]string) (resourceTemplate, error) {
	out := resourceTemplate{}
	var err error
	out.path = paramPattern.ReplaceAllStringFunc(path, func(match string) string {
		param := paramPattern.FindStringSubmatch(match)[1]
		if param == nameParam {
			return "{name}"
		}
		property := propertyName(param)
		value, optional := defaults[property]
		if placeholder := scopeParam(param, scope); placeholder != "" && !optional {
			return placeholder
		}
		if property == "name" || slices.ContainsFunc(out.parents, func(p parent) bool { return p.property == property }) {
			err = fmt.Errorf("its path needs two values for %s", property)
			return match
		}
		out.parents = append(out.parents, parent{param: param, property: property, value: value})
		return "{" + property + "}"
	})
	out.path = strings.TrimPrefix(out.path, "/")
	return out, err
}

// addParents adds the path's parents to a type: each is a property the template sets, can't change, and is part of the
// identifier. A field of the resource with the same name is the parent as the cloud shows it, so the parent replaces it.
func addParents(s *rest.Schema, t resourceTemplate, properties map[string]any, required []string) []string {
	identifier := []string{}
	for _, p := range t.parents {
		pointer := "/properties/" + p.property
		description := fmt.Sprintf("The %s the resource is in.", words(p.property))
		if p.value != "" {
			description += " Default: the environment's."
			if s.Defaults == nil {
				s.Defaults = map[string]string{}
			}
			s.Defaults[pointer] = p.value
			required = slices.DeleteFunc(required, func(name string) bool { return name == p.property })
		} else if !slices.Contains(required, p.property) {
			required = append(required, p.property)
		}
		properties[p.property] = map[string]any{"type": "string", "description": description}
		identifier = append(identifier, pointer)
	}
	s.PrimaryIdentifier = append(identifier, s.PrimaryIdentifier...)
	return required
}

// identityScope returns how far an identifier reaches: the deepest scope segment the path takes from the scope, or the
// whole plane when it takes none, such as an organization's resource.
func identityScope(path string, scope []string) cloudresource.IdentityScope {
	for i := len(scope) - 1; i >= 0; i-- {
		if strings.Contains(path, "{"+singular(scope[i])+"}") {
			if i == len(scope)-1 {
				return cloudresource.IdentityScopeFull
			}
			return cloudresource.IdentityScope(singular(scope[i]))
		}
	}
	return cloudresource.IdentityScopePlane
}

var upperCase = regexp.MustCompile(`([a-z0-9])([A-Z])`)

// words returns a property's name as words, such as key ring for keyRing.
func words(property string) string {
	return strings.ToLower(upperCase.ReplaceAllString(property, "$1 $2"))
}
