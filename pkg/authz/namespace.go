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

package authz

import (
	"fmt"
	"strings"

	"github.com/radius-project/radius/pkg/ucp/resources"
	"go.yaml.in/yaml/v3"
	"k8s.io/apimachinery/pkg/util/validation"
)

// NamespaceMappings maps source Kubernetes namespaces to administrator-approved targets.
// Load it only from trusted service configuration, never workload annotations or status.
type NamespaceMappings map[string]NamespaceMapping

// NamespaceMapping grants resource groups and exact environments independently.
type NamespaceMapping struct {
	// Revision is the administrator's positive, monotonically increasing policy version.
	Revision       int64    `yaml:"revision"`
	ResourceGroups []string `yaml:"resourceGroups,omitempty"`
	Environments   []string `yaml:"environments,omitempty"`
}

// UnmarshalYAML requires an integer revision without YAML's float-to-integer coercion.
func (m *NamespaceMapping) UnmarshalYAML(node *yaml.Node) error {
	var fields map[string]yaml.Node
	if err := node.Decode(&fields); err != nil {
		return err
	}
	for name, value := range fields {
		switch name {
		case "revision":
			if value.ShortTag() != "!!int" {
				return fmt.Errorf("namespace mapping revision must be a positive integer")
			}
		case "resourceGroups", "environments":
			list := &value
			for list.Kind == yaml.AliasNode {
				list = list.Alias
			}
			for _, entry := range list.Content {
				if entry.ShortTag() == "!!null" {
					return fmt.Errorf("namespace mapping %s must not contain null elements", name)
				}
			}
		default:
			return fmt.Errorf("unknown namespace mapping field %q", name)
		}
	}
	type rawMapping NamespaceMapping
	var decoded rawMapping
	if err := node.Decode(&decoded); err != nil {
		return err
	}
	if decoded.Revision <= 0 {
		return fmt.Errorf("namespace mapping revision must be a positive integer")
	}
	*m = NamespaceMapping(decoded)
	return nil
}

// UnmarshalYAML validates the complete mapping, including unknown fields, at config load.
func (m *NamespaceMappings) UnmarshalYAML(node *yaml.Node) error {
	type rawMappings NamespaceMappings
	var decoded rawMappings
	if err := node.Decode(&decoded); err != nil {
		return err
	}
	if _, err := NewNamespacePolicy(NamespaceMappings(decoded)); err != nil {
		return err
	}
	*m = NamespaceMappings(decoded)
	return nil
}

// NamespacePolicy is immutable; its zero value denies all. Callers verify source identity/ownership.
type NamespacePolicy struct {
	mappings map[string]namespaceAuthority
}

type namespaceAuthority struct {
	revision     int64
	groups       map[string]bool
	environments map[string]bool
}

// NewNamespacePolicy uses default installation options; custom installations use Options.NewNamespacePolicy.
func NewNamespacePolicy(mappings NamespaceMappings) (*NamespacePolicy, error) {
	return (Options{NamespaceMappings: mappings}).NewNamespacePolicy()
}

// IsControllerSourceNamespace reports reserved controller source namespaces.
// Distinct deployment targets never relax source isolation.
func (o Options) IsControllerSourceNamespace(namespace string) bool {
	o.TargetClusterIsDistinct = false
	if (Options{}).IsControlPlaneNamespace(namespace) || o.IsControlPlaneNamespace(namespace) {
		return true
	}
	o.ControlPlaneNamespace = o.Namespace
	return o.IsControlPlaneNamespace(namespace)
}

// NewNamespacePolicy validates and copies this installation's namespace mappings.
func (o Options) NewNamespacePolicy() (*NamespacePolicy, error) {
	mappings := o.NamespaceMappings
	policy := &NamespacePolicy{mappings: make(map[string]namespaceAuthority, len(mappings))}
	for namespace, mapping := range mappings {
		if problems := validation.IsDNS1123Label(namespace); len(problems) != 0 {
			return nil, fmt.Errorf("invalid source namespace %q: %s", namespace, strings.Join(problems, ", "))
		}
		if o.IsControllerSourceNamespace(namespace) {
			return nil, fmt.Errorf("control-plane source namespace %q cannot have a namespace mapping", namespace)
		}
		if mapping.Revision <= 0 {
			return nil, fmt.Errorf("namespace %q requires a positive mapping revision", namespace)
		}
		authority := namespaceAuthority{
			revision:     mapping.Revision,
			groups:       make(map[string]bool, len(mapping.ResourceGroups)),
			environments: make(map[string]bool, len(mapping.Environments)),
		}
		for _, group := range mapping.ResourceGroups {
			id, err := parseNamespaceTarget(group)
			if err != nil || !id.IsScope() {
				return nil, fmt.Errorf("namespace %q requires a canonical Radius resource group: %q", namespace, group)
			}
			authority.groups[id.String()] = true
		}
		for _, environment := range mapping.Environments {
			id, err := parseNamespaceTarget(environment)
			if err != nil || !isNamespaceEnvironment(id) {
				return nil, fmt.Errorf("namespace %q requires a canonical Radius environment: %q", namespace, environment)
			}
			authority.environments[id.String()] = true
		}
		policy.mappings[namespace] = authority
	}
	return policy, nil
}

// MappingRevision returns the immutable administrator revision for a configured namespace.
// Publication must separately reject older revisions and conflicting content at the same revision.
func (p NamespacePolicy) MappingRevision(namespace string) (int64, bool) {
	authority, ok := p.mappings[namespace]
	return authority.revision, ok
}

// NamespaceTargets supplies a required group, optional environment and every resolved reference.
type NamespaceTargets struct {
	ResourceGroup string
	Environment   string
	References    []string
}

// Check evaluates every target without I/O. Pass its Decision to Apply for mode handling.
func (p NamespacePolicy) Check(namespace, action string, targets NamespaceTargets) Decision {
	decision := Decision{Code: CodeAuthorizationFailed, Action: action, Target: targets.ResourceGroup}
	if strings.TrimSpace(decision.Target) == "" {
		decision.Target = "namespace:" + namespace
	}
	authority, ok := p.mappings[namespace]
	if !ok {
		return decision
	}
	group, err := parseNamespaceTarget(targets.ResourceGroup)
	if err != nil || !group.IsScope() || !authority.groups[group.String()] {
		return decision
	}
	if targets.Environment != "" {
		environment, err := parseNamespaceTarget(targets.Environment)
		if err != nil || !authority.allowsEnvironment(environment) {
			return decision
		}
	}
	for _, reference := range targets.References {
		if !authority.allowsReference(reference) {
			return decision
		}
	}
	decision.Allowed = true
	decision.Code = ""
	return decision
}

func (a namespaceAuthority) allowsReference(reference string) bool {
	id, err := parseNamespaceTarget(reference)
	if err != nil {
		return false
	}
	types := id.TypeSegments()
	if len(types) > 0 && isEnvironmentType(types[0].Type) {
		// An environment grant authorizes only that environment, not nested or
		// extension resources; a group grant must not bypass this check.
		return a.allowsEnvironment(id)
	}
	return a.groups[id.RootScope()]
}

func (a namespaceAuthority) allowsEnvironment(id resources.ID) bool {
	return isNamespaceEnvironment(id) && a.environments[id.String()]
}

func isEnvironmentType(resourceType string) bool {
	resourceType = strings.ToLower(resourceType)
	return resourceType == "radius.core/environments" || resourceType == "applications.core/environments"
}

func isNamespaceEnvironment(id resources.ID) bool {
	return id.IsResource() && !id.IsExtensionResource() &&
		len(id.TypeSegments()) == 1 && isEnvironmentType(id.Type())
}

func parseNamespaceTarget(target string) (resources.ID, error) {
	invalid := fmt.Errorf("target must be a canonical Radius resource group or resource ID: %q", target)
	if strings.ContainsAny(target, "%?#\\*{}") ||
		strings.ContainsFunc(target, func(r rune) bool { return r <= ' ' || r >= 127 }) {
		return resources.ID{}, invalid
	}
	for _, segment := range strings.Split(target, "/") {
		if segment == "." || segment == ".." {
			return resources.ID{}, invalid
		}
	}
	canonical := strings.ToLower(target)
	id, err := resources.Parse(canonical)
	if err != nil {
		return resources.ID{}, invalid
	}
	scopes := id.ScopeSegments()
	if !id.IsUCPQualified() || len(scopes) != 2 ||
		scopes[0].Type != "radius" || scopes[0].Name == "" ||
		scopes[1].Type != "resourcegroups" || scopes[1].Name == "" ||
		(!id.IsScope() && !id.IsResource()) || canonical != id.String() {
		return resources.ID{}, invalid
	}
	return id, nil
}
