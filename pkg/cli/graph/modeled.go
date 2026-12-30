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

package graph

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	corerpv20250801preview "github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	"github.com/radius-project/radius/pkg/defaults"
	"github.com/radius-project/radius/pkg/graph/edges"
	"github.com/radius-project/radius/pkg/graph/sanitization"
	"github.com/radius-project/radius/pkg/to"
)

// Default scope segments used when constructing fully-qualified Radius
// resource IDs for a modeled graph. The modeled graph is built from a Bicep
// definition without contacting any control plane, so the actual plane and
// resource group are unknown at build time.
const (
	defaultPlane             = "local"
	defaultResourceGroup     = "default"
	applicationsResourceType = "Applications.Core/applications"
	environmentsResourceType = "Applications.Core/environments"
	recipePacksResourceType  = "Radius.Core/recipePacks"

	// secureStringParameterType and secureObjectParameterType are the
	// two ARM parameter types Bicep emits for `@secure()` parameter
	// declarations (respectively for `string` and `object` bases).
	// Values that reference such a parameter via `parameters('name')`
	// — including nested inside larger ARM expressions or the result of
	// dotted property access on a secureObject — are treated as sensitive
	// on the static graph and nulled in the emitted Properties bag. Both
	// types are handled uniformly because the redaction contract does
	// not distinguish scalar from structured secrets. See
	// eng/design-notes/security/2026-07-static-graph-sensitive-redaction.md.
	secureStringParameterType = "secureString"
	secureObjectParameterType = "secureObject"

	// moduleResourceType is the type Bicep gives a module.
	moduleResourceType = "Microsoft.Resources/deployments"
)

// dropOnGraph lists top-level property keys that are stripped from the
// resource-specific Properties bag before it is written into an
// ApplicationGraphResource. Mirrors the runtime graph's `existingKeys`
// in pkg/corerp/frontend/controller/applications/graph_util.go so the
// static and runtime graphs surface the same shape:
//
//   - "provisioningState" and "connections" are already first-class
//     fields on the resource; keeping duplicates in Properties would
//     confuse diff tooling.
//   - "status" is dropped in its entirety on the runtime side because
//     status subtrees may include computed values that carry secrets
//     (connection strings, endpoints). The same rule applies here to
//     keep the two graphs comparable, even though the static graph's
//     status is always empty in practice.
var dropOnGraph = map[string]struct{}{
	"provisioningState": {},
	"connections":       {},
	"status":            {},
}

// sensitiveKeyBlocklist enumerates property names whose values are
// unconditionally nulled in the static graph's Properties bag,
// regardless of how the value was assigned in the source Bicep. The
// list is short, curated, and case-insensitive; it complements the
// secureString parameter tracing (which only catches values threaded
// through `@secure()` parameters) by catching hard-coded literals and
// values whose provenance the static graph cannot trace.
//
// See eng/design-notes/security/2026-07-static-graph-sensitive-redaction.md
// for the rationale on inclusion. New entries should be added
// conservatively: a false positive redacts one graph cell, but the
// list is not the place to litigate ambiguously-named properties like
// "key" or "config".
var sensitiveKeyBlocklist = map[string]struct{}{
	"password":         {},
	"connectionstring": {},
	"apikey":           {},
	"secret":           {},
	"secrets":          {},
	"initsql":          {},
	"token":            {},
	"privatekey":       {},
	"sastoken":         {},
}

// armExpressionPattern matches an ARM template expression — any value
// bracketed in `[...]`. Used as a cheap filter before running the more
// specific secureString-parameter substring check; ordinary string
// literals cannot reference a parameter, so this early-out avoids
// pointless work on the majority of property values.
var armExpressionPattern = regexp.MustCompile(`^\[.*\]$`)

// resourceIDExpression matches an ARM template resourceId() expression
// produced by `bicep build` for Radius resource references, e.g.
//
//	[resourceId('Applications.Datastores/redisCaches', 'cache')]
//
// It captures the type and the name. Both must be string literals, in which a
// quote is escaped by doubling it. Any other form is left unresolved (the
// connection edge is dropped from the modeled graph).
//
// It also matches scopedResourceId('SCOPE', 'TYPE', 'NAME'), which only
// modeledEntry.resourceIDExpression writes, and captures the scope.
var resourceIDExpression = regexp.MustCompile(`^\[(?:resourceId\(|scopedResourceId\('((?:[^']|'')+)',)\s*'((?:[^']|'')+)'\s*,\s*'((?:[^']|'')+)'\s*\)\]$`)

// BuildModeledGraph parses an ARM JSON template (typically the output of
// `bicep build` on an application's app.bicep) and returns the corresponding
// modeled application graph. The graph contains application resources,
// their connections and dependsOn relationships, resource-specific
// authored properties (with sensitive values nulled), and a stable diff
// hash for each resource. It does not contain output resources or
// runtime status — those are only available for planned and deployed
// graphs.
//
// Sensitive values are redacted using three rules applied to every
// property in the emitted Properties bag:
//
//  1. Values that reference a Bicep `@secure() param` (surfaced in the
//     compiled template as `parameters.<name>.type == "secureString"`
//     for scalar and `"secureObject"` for structured secrets) are
//     nulled.
//  2. Values whose property key case-insensitively matches a well-known
//     secret name (`password`, `connectionString`, `apiKey`, etc.) are
//     nulled regardless of source.
//  3. Values that only the resource type marks as secret are removed (see
//     redactByType).
//
// See eng/design-notes/security/2026-07-static-graph-sensitive-redaction.md
// for the reasons behind the first two rules.
func BuildModeledGraph(template map[string]any, includeIcons bool) (*corerpv20250801preview.ApplicationGraphResponse, error) {
	rawResources := collectResources(template["resources"])
	if rawResources == nil {
		return emptyGraph(), nil
	}

	secureParams := sensitiveParamNames(template)

	graphResources := make([]*corerpv20250801preview.ApplicationGraphResource, 0, len(rawResources))
	cloudResources := map[string]*corerpv20250801preview.ApplicationGraphResource{}
	for _, entry := range rawResources {
		resource, err := buildModeledResource(entry, secureParams)
		if err != nil {
			return nil, err
		}
		if resource == nil {
			continue
		}
		// A template can declare one cloud resource twice, such as an Azure
		// resource that it creates under one condition and reads as existing
		// under the opposite one. The graph shows it once, and its hash covers
		// both declarations.
		if !entry.isRadiusType {
			key := strings.ToLower(*resource.ID)
			if first, ok := cloudResources[key]; ok {
				hash, err := ComputeDiffHash(nil, *first.DiffHash, *resource.DiffHash)
				if err != nil {
					return nil, err
				}
				first.DiffHash = to.Ptr(hash)
				continue
			}
			cloudResources[key] = resource
		}
		graphResources = append(graphResources, resource)
	}

	graph := &corerpv20250801preview.ApplicationGraphResponse{Resources: graphResources}

	// Mirror the author-declared Connection outbound edges (populated on
	// each resource by buildModeledResource via outboundConnections) as
	// inbound entries on their targets. This gives us a complete
	// Connection-only graph before we merge in the Bicep dependsOn edges.
	addInboundConnections(graph)

	// Overlay Bicep dependsOn edges as Kind: Dependency, subject to the
	// exclusion set and Connection-wins de-dup. The static graph is the
	// only Kind: Dependency producer today; runtime dependency edges
	// arrive via caller-supplied dependsOnEdges on GetGraphRequest and
	// go through the same MergeDependencyEdges primitive server-side.
	//
	// The modeled graph is standalone (no control plane), so we build
	// IDs under the default plane / resource group used elsewhere in
	// this file. Callers targeting a specific workspace scope should use
	// ExtractDependsOnEdges directly with their scope instead.
	edges.MergeDependencyEdges(graph, ExtractDependsOnEdges(template, ""))

	if includeIcons {
		graph.Icons = collectStaticGraphIcons(graphResources)
	}
	return graph, nil
}

// ExtractDependsOnEdges walks a compiled ARM JSON template and returns
// a map from each resource's canonical Radius ID to the list of
// outbound Kind: Dependency edges implied by that resource's dependsOn.
// The shape matches GetGraphRequest.dependsOnEdges on
// Radius.Core/2025-08-01-preview, so callers can attach the result
// directly to a deployed-graph request to enrich it with the same
// implicit dependencies the static graph would surface.
//
// rootScope selects the plane / resource-group prefix used when
// constructing source and target resource IDs. It must match the
// scope of the deployed graph the extracted edges will be merged
// against, because MergeDependencyEdges performs exact-string ID
// matching. Callers targeting the current workspace should pass
// workspace.Scope (typically "/planes/radius/local/resourceGroups/<rg>").
// An empty rootScope falls back to the modeled-graph default plane
// and resource group, which is only appropriate when the extracted
// edges are merged into a modeled graph built by BuildModeledGraph.
//
// Resources whose type is in edges.ExcludedResourceTypes are omitted as
// sources (they are never edge sources anyway). Individual dependsOn
// entries that resolve to a canonical ID are included regardless of
// target type; edges.MergeDependencyEdges applies the target-type
// exclusion server- and CLI-side. Unresolvable entries (dynamic
// resourceId expressions, references to modules) are dropped. Edges of a
// cloud's own resources are included, and the merge drops them when the
// deployed graph has no node with that ID.
func ExtractDependsOnEdges(template map[string]any, rootScope string) map[string][]*corerpv20250801preview.ApplicationGraphConnection {
	rawResources := collectResources(template["resources"])
	if rawResources == nil {
		return nil
	}
	out := map[string][]*corerpv20250801preview.ApplicationGraphConnection{}
	for _, entry := range rawResources {
		if entry.resourceType == "" || entry.name == "" {
			continue
		}
		if isExcludedResourceType(entry.resourceType) {
			continue
		}
		resolved := resolveDependsOn(entry.dependsOn, rootScope)
		if len(resolved) == 0 {
			continue
		}
		sourceID := entry.id(rootScope)
		entries := make([]*corerpv20250801preview.ApplicationGraphConnection, 0, len(resolved))
		for _, target := range resolved {
			entries = append(entries, &corerpv20250801preview.ApplicationGraphConnection{
				ID:        to.Ptr(target),
				Direction: to.Ptr(corerpv20250801preview.DirectionOutbound),
				Kind:      to.Ptr(corerpv20250801preview.ConnectionKindDependency),
			})
		}
		out[sourceID] = append(out[sourceID], entries...)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// sensitiveParamNames returns the set of parameter names declared with
// a secure ARM type in the compiled template. Bicep emits
// `secureString` for `@secure() param foo string` and `secureObject`
// for `@secure() param foo object`; both are treated as sensitive
// sources for the value-tracing rule. Comparison is case-insensitive
// to survive ARM's occasional case-normalization of type names (the
// bicep recipe driver applies the same case-insensitive rule for
// symmetry — see pkg/recipes/driver/bicep/bicep.go:isSecureARMOutputType).
// Returns an empty map when the template has no parameters or the
// parameters block is malformed — downstream callers use
// `_, ok := secureParams[name]` and are safe on nil / empty maps.
func sensitiveParamNames(template map[string]any) map[string]struct{} {
	out := map[string]struct{}{}
	params, ok := template["parameters"].(map[string]any)
	if !ok {
		return out
	}
	for name, raw := range params {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		t, _ := entry["type"].(string)
		if strings.EqualFold(t, secureStringParameterType) || strings.EqualFold(t, secureObjectParameterType) {
			out[name] = struct{}{}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// collectStaticGraphIcons walks the modeled-graph resources and returns a
// deduped `iconHash -> SVG bytes` map that mirrors the shape used by the
// runtime graph. Every distinct hash referenced by the resources is included:
// built-in types resolve to their per-type SVG from the embedded product
// manifest, and everything else (user-defined types, external cloud types,
// or built-in types whose SVG has not yet been shipped in resource-types-contrib)
// falls through to the product default icon. The CLI has no control plane to
// query, so this map is the sole byte source for a static graph consumer.
func collectStaticGraphIcons(resources []*corerpv20250801preview.ApplicationGraphResource) map[string]*string {
	if len(resources) == 0 {
		return nil
	}
	defaultIcon := defaults.DefaultIcon()
	hasDefault := defaultIcon.Hash != "" && len(defaultIcon.Bytes) > 0
	out := map[string]*string{}
	for _, r := range resources {
		if r == nil || r.IconHash == nil {
			continue
		}
		hash := *r.IconHash
		if _, already := out[hash]; already {
			continue
		}
		if hasDefault && hash == defaultIcon.Hash {
			bytes := string(defaultIcon.Bytes)
			out[hash] = &bytes
			continue
		}
		if icon, ok := defaults.LookupIcon(to.String(r.Type)); ok {
			bytes := string(icon.Bytes)
			out[hash] = &bytes
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// resolveIconHash returns the icon hash to stamp on a modeled resource
// node. It prefers a per-type icon shipped in the built-in provider
// manifest (radius-project/resource-types-contrib mirror at
// deploy/manifest/built-in-providers/self-hosted), and falls back to
// the product default icon when the type is not registered. Returns
// nil if the default itself is unavailable (embedded asset broken),
// which the wire model represents as "no icon" and downstream
// consumers render without decoration.
func resolveIconHash(resourceType string) *string {
	if icon, ok := defaults.LookupIcon(resourceType); ok {
		h := icon.Hash
		return &h
	}
	return defaults.DefaultIconHash()
}

// modeledEntry is one resource of a compiled template, in the same form for
// both of the layouts Bicep emits.
type modeledEntry struct {
	resourceType string
	name         string
	properties   map[string]any
	dependsOn    []any

	// scope is where an Azure resource is, when the template says so: another
	// resource group, or the resource it extends. Two resources can have the
	// same type and name in different scopes.
	scope string

	// hashed is what the diff hash covers.
	hashed map[string]any

	// isRadiusType is true only for a type that a Bicep extension defines and
	// that has no alias, which marks a cloud's own type. The graph shows no
	// properties of any other type: it can't tell which of them are secret, and
	// the graph can be published where the template is not.
	isRadiusType bool
}

// collectResources reads the "resources" section of an ARM JSON template.
// Bicep emits two layouts:
//
//   - languageVersion 1.x: an array of entries that refer to each other by
//     "[resourceId('TYPE', 'NAME')]". Bicep uses it for a template without
//     extensions, so without Radius types.
//   - languageVersion 2.0 (symbolic-name codegen): an object keyed by
//     symbolic name, whose entries refer to each other by that name.
//
// In the symbolic case we rewrite symbolic references to the equivalent
// [resourceId('TYPE', 'NAME')] form so the rest of the pipeline (and the
// stable diff hash) is independent of codegen mode.
func collectResources(raw any) []modeledEntry {
	switch v := raw.(type) {
	case []any:
		out := make([]modeledEntry, 0, len(v))
		for _, item := range v {
			if entry, ok := item.(map[string]any); ok {
				out = append(out, readEntry(entry))
			}
		}
		return out
	case map[string]any:
		// Iterate symbolic-name keys in sorted order so the resulting
		// resource slice (and the stable diff hash derived from it) is
		// deterministic across runs. Go map iteration is randomized,
		// which would otherwise produce noisy diffs.
		out := make([]modeledEntry, 0, len(v))
		symbols := make(map[string]modeledEntry, len(v))
		for _, symbol := range slices.Sorted(maps.Keys(v)) {
			if entry, ok := v[symbol].(map[string]any); ok {
				symbols[symbol] = readEntry(entry)
				out = append(out, symbols[symbol])
			}
		}
		for i := range out {
			resolveSymbols(&out[i], symbols)
		}
		return out
	default:
		return nil
	}
}

// readEntry reads one resource of either layout. The name is empty for an
// entry that is not a graph node, such as a module.
func readEntry(entry map[string]any) modeledEntry {
	out := modeledEntry{
		resourceType: stripAPIVersion(stringAt(entry, "type")),
		name:         stringAt(entry, "name"),
	}
	if strings.EqualFold(out.resourceType, moduleResourceType) {
		return modeledEntry{}
	}
	out.dependsOn, _ = entry["dependsOn"].([]any)

	scope := []string{}
	for _, key := range []string{"subscriptionId", "resourceGroup", "scope"} {
		if value := stringAt(entry, key); value != "" {
			scope = append(scope, value)
		}
	}
	out.scope = strings.Join(scope, ":")
	if strings.EqualFold(out.scope, defaultResourceGroup) {
		// Keep it apart from the placeholder group of resources without a scope.
		out.scope = ":" + out.scope
	}

	// Clone the properties, because resolveSymbols changes them.
	body, _ := deepCloneValue(entry["properties"]).(map[string]any)

	// Only a type that no Bicep extension defines has its name on the entry
	// itself. That is an Azure type, or a custom type missing from its
	// extension.
	if out.name != "" {
		out.properties = body
		out.hashed = hashableSettings(entry)
		return out
	}

	// A resource of a Bicep extension has its name and properties one level
	// down, in body. AWS.S3/Bucket and other cloud types are named by their
	// alias, which ends the ID of the resource in UCP. Their optional name is
	// the cloud's own identifier for the resource, so it does not name the node.
	out.properties, _ = body["properties"].(map[string]any)
	out.name = cmp.Or(stringAt(body, "alias"), stringAt(body, "name"))
	if _, isCloudType := body["alias"]; isCloudType {
		out.hashed = hashableSettings(entry)
		out.hashed["properties"] = hashableSettings(body)
		return out
	}

	out.hashed = out.properties
	out.isRadiusType = true
	return out
}

// hashableSettings returns the settings of a resource that is not known to be
// a Radius type, for its diff hash. Any text in them can be a secret, so text
// is masked except in the settings that never hold one. A change to masked text
// does not change the hash.
func hashableSettings(settings map[string]any) map[string]any {
	out := make(map[string]any, len(settings))
	for key, value := range settings {
		switch key {
		case "dependsOn", "apiVersion", "import":
			// The hash gets the resolved dependsOn separately. The API version
			// and the extension's local name don't change the resource.
		case "type", "name", "alias", "kind", "location", "sku":
			out[key] = value
		default:
			out[key] = maskText(value)
		}
	}
	return out
}

// maskText returns a copy of v in which every string is replaced.
func maskText(v any) any {
	switch typed := v.(type) {
	case string:
		return "<text>"
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, item := range typed {
			out[k] = maskText(item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = maskText(item)
		}
		return out
	default:
		return v
	}
}

// indexedSymbol matches the expression for one item of a resource loop, such
// as format('caches[{0}]', 0), and captures the loop's symbolic name. The
// graph has one node for the whole loop.
const indexedSymbol = `format\('([^'\[]+)\[\{0\}\]', .+\)`

var (
	// symbolicReference matches a reference() expression that points to a
	// resource by symbolic name in languageVersion 2.0 templates.
	symbolicReference = regexp.MustCompile(`^\[reference\((?:'([^']+)'|` + indexedSymbol + `)\)\.[^\]]+\]$`)

	// indexedDependency matches a dependsOn item that points to one item of a
	// resource loop.
	indexedDependency = regexp.MustCompile(`^\[` + indexedSymbol + `\]$`)

	// childName matches the name Bicep gives a child of an Azure resource, such
	// as [format('{0}/{1}', 'photos', 'default')], and captures its parts.
	childName = regexp.MustCompile(`^\[format\('\{0\}(?:/\{\d+\})+', (.+)\)\]$`)
)

// id returns the entry's resource ID under rootScope, or under its own scope
// when it has one.
func (e modeledEntry) id(rootScope string) string {
	if e.scope != "" {
		rootScope = fmt.Sprintf("/planes/radius/%s/resourcegroups/%s", defaultPlane, e.scope)
	}
	return buildResourceIDInScope(rootScope, e.resourceType, e.name)
}

// resourceIDExpression returns the expression that the rest of the pipeline
// reads the entry's ID from. The name can itself be an expression with quotes,
// such as [parameters('cacheName')], so quotes are escaped.
func (e modeledEntry) resourceIDExpression() string {
	escape := func(s string) string { return strings.ReplaceAll(s, "'", "''") }
	if e.scope != "" {
		return fmt.Sprintf("[scopedResourceId('%s', '%s', '%s')]", escape(e.scope), e.resourceType, escape(e.name))
	}
	return fmt.Sprintf("[resourceId('%s', '%s')]", e.resourceType, escape(e.name))
}

// computedIDExpression returns the expression Bicep writes for the ID of an
// Azure resource whose name is an expression. It returns "" when the name is
// plain text or the resource is in another scope. Bicep repeats the name's own expression in it, so comparing the text finds
// the resource without evaluating anything.
func (e modeledEntry) computedIDExpression() string {
	if e.isRadiusType || e.scope != "" || !armExpressionPattern.MatchString(e.name) {
		return ""
	}
	args := e.name[1 : len(e.name)-1]
	if parts := childName.FindStringSubmatch(e.name); parts != nil {
		args = parts[1]
	}
	return fmt.Sprintf("[resourceId('%s', %s)]", e.resourceType, args)
}

// resolveSymbols rewrites the entry's dependsOn and connection sources that
// point to another entry of the template to that entry's resourceId()
// expression. Anything else is left as it is.
func resolveSymbols(entry *modeledEntry, symbols map[string]modeledEntry) {
	resolved := make([]any, 0, len(entry.dependsOn))
	for _, item := range entry.dependsOn {
		symbol, ok := item.(string)
		if !ok {
			continue
		}
		if matches := indexedDependency.FindStringSubmatch(symbol); matches != nil {
			symbol = matches[1]
		}
		if target, ok := symbols[symbol]; ok && target.name != "" {
			item = target.resourceIDExpression()
		}
		resolved = append(resolved, item)
	}
	entry.dependsOn = resolved

	connections, _ := entry.properties["connections"].(map[string]any)
	for _, raw := range connections {
		connection, _ := raw.(map[string]any)
		source := stringAt(connection, "source")
		if source == "" {
			continue
		}
		if matches := symbolicReference.FindStringSubmatch(source); matches != nil {
			// Another property of a cloud resource can be the ID of something
			// else, such as the serverFarmId of a web app.
			target := symbols[matches[1]+matches[2]]
			if target.name != "" && (target.isRadiusType || strings.HasSuffix(source, ").id]")) {
				connection["source"] = target.resourceIDExpression()
			}
			continue
		}
		for _, target := range symbols {
			if target.computedIDExpression() == source {
				connection["source"] = target.resourceIDExpression()
				break
			}
		}
	}
}

// stripAPIVersion removes the trailing "@version" suffix from an ARM type
// string. languageVersion 2.0 emits types as "Foo/bar@2024-01-01" while
// the classic codegen uses a separate "apiVersion" field; the modeled
// graph stores only the bare type.
func stripAPIVersion(t string) string {
	if before, _, ok := strings.Cut(t, "@"); ok {
		return before
	}
	return t
}

func stringAt(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

// buildModeledResource converts a single ARM JSON resource entry into an
// ApplicationGraphResource. It returns (nil, nil) for entries that should
// not appear as graph nodes (Radius applications and environments are
// containers rather than graph members, and recipe packs are catalog
// resources defined only in Radius.Core that hold reusable recipes).
//
// The resource-specific Properties bag is populated from the entry's
// authored properties (minus the well-known runtime keys enumerated in
// dropOnGraph) and then walked to null out any value that either
// references a secureString parameter or is stored under a sensitive
// property name (see resolveGraphProperties). It is empty for a resource that
// is not known to be a Radius type.
func buildModeledResource(entry modeledEntry, secureParams map[string]struct{}) (*corerpv20250801preview.ApplicationGraphResource, error) {
	resourceType, name := entry.resourceType, entry.name
	if resourceType == "" || name == "" {
		return nil, nil
	}
	if isExcludedResourceType(resourceType) {
		return nil, nil
	}

	dependsOn := resolveDependsOn(entry.dependsOn, "")

	var graphProperties map[string]any
	if entry.isRadiusType {
		graphProperties = sanitization.OmitContainerEnvironment(resourceType, resolveGraphProperties(entry.properties, secureParams))
		redactByType(resourceType, graphProperties)
	}

	// For most Radius types, DiffHash is computed over the authored properties
	// (pre-redaction) so the hash detects authored changes, including changes
	// to sensitive values that never leave the local machine. See the design
	// note's `DiffHash` section. For a secret resource, the hash covers the
	// redacted properties instead. For any other type, see hashableSettings.
	hashed := entry.hashed
	if entry.isRadiusType && isSecretType(resourceType) {
		hashed = graphProperties
	}
	hash, err := ComputeDiffHash(hashed, dependsOn...)
	if err != nil {
		return nil, fmt.Errorf("compute diffHash for %s/%s: %w", resourceType, name, err)
	}

	return &corerpv20250801preview.ApplicationGraphResource{
		ID:                to.Ptr(entry.id("")),
		Name:              to.Ptr(name),
		Type:              to.Ptr(resourceType),
		ProvisioningState: to.Ptr(string(v1.ProvisioningStateNotSpecified)),
		Connections:       outboundConnections(entry.properties),
		OutputResources:   []*corerpv20250801preview.ApplicationGraphOutputResource{},
		DiffHash:          to.Ptr(hash),
		IconHash:          resolveIconHash(resourceType),
		Properties:        graphProperties,
	}, nil
}

// resolveGraphProperties returns the redacted, resource-specific
// Properties bag suitable for embedding in ApplicationGraphResource. It
// clones the authored map (so the caller retains its original,
// pre-redaction copy for ComputeDiffHash and connection extraction),
// drops the graph-level top-level keys enumerated in dropOnGraph, then
// walks the clone applying the secureString-tracing and name-blocklist
// rules to every leaf.
//
// Returns nil for a nil or empty input so the emitted graph node omits
// the Properties field entirely rather than serializing an empty map —
// this preserves the pre-population wire shape for resources that
// authored nothing.
func resolveGraphProperties(authoredProperties map[string]any, secureParams map[string]struct{}) map[string]any {
	if len(authoredProperties) == 0 {
		return nil
	}
	clonedProperties := make(map[string]any, len(authoredProperties))
	for k, v := range authoredProperties {
		if _, drop := dropOnGraph[k]; drop {
			continue
		}
		clonedProperties[k] = deepCloneValue(v)
	}
	if len(clonedProperties) == 0 {
		return nil
	}
	redactSensitive(clonedProperties, secureParams)
	return clonedProperties
}

// isSecretType reports whether the type holds secrets in data, under names the
// author chooses.
func isSecretType(resourceType string) bool {
	return strings.EqualFold(resourceType, "Radius.Security/secrets") || strings.EqualFold(resourceType, "Applications.Core/secretStores")
}

// redactByType removes the secrets in a Radius resource's properties that only
// its type tells apart: the values in the data of a secret, of which the names
// stay, and the environment of a container.
func redactByType(resourceType string, properties map[string]any) {
	switch {
	case isSecretType(resourceType):
		data := objectOrNull(properties, "data")
		for name := range data {
			data[name] = nil
		}
	case strings.EqualFold(resourceType, "Applications.Core/containers"):
		delete(objectOrNull(properties, "container"), "env")
	case strings.EqualFold(resourceType, "Radius.Compute/containers"):
		// OmitContainerEnvironment removed env from each container object.
		containers := objectOrNull(properties, "containers")
		for name := range containers {
			objectOrNull(containers, name)
		}
	}
}

// objectOrNull returns the object at key. Any other value there is replaced by
// null, because an expression that builds the object, such as union(), has the
// object's secrets in its text.
func objectOrNull(properties map[string]any, key string) map[string]any {
	object, ok := properties[key].(map[string]any)
	if _, found := properties[key]; found && !ok {
		properties[key] = nil
	}
	return object
}

// redactSensitive walks m recursively, nulling any value that either
// (a) is stored under a case-insensitively sensitive property name, or
// (b) is a string containing a `parameters('<secure>')` reference to a
// declared secureString parameter. The two rules are OR-composed: a
// cell matching either is nulled. Recurses into nested map values and
// array items; leaf primitives are checked only for the string-based
// rule via their containing key's blocklist match.
func redactSensitive(m map[string]any, secureParams map[string]struct{}) {
	for key, val := range m {
		if isSensitiveKey(key) {
			m[key] = nil
			continue
		}
		m[key] = redactValue(val, secureParams)
	}
}

// redactValue applies the secureString-tracing rule to leaf strings
// and recurses into nested maps and array items. Non-string leaves are
// returned unchanged; the name-blocklist rule is applied by the
// containing map's key check in redactSensitive, so it does not need
// to travel through the value dispatcher.
func redactValue(v any, secureParams map[string]struct{}) any {
	switch typed := v.(type) {
	case string:
		if containsSecureParamReference(typed, secureParams) {
			return nil
		}
		return typed
	case map[string]any:
		redactSensitive(typed, secureParams)
		return typed
	case []any:
		for i, item := range typed {
			typed[i] = redactValue(item, secureParams)
		}
		return typed
	default:
		return v
	}
}

// containsSecureParamReference reports whether s is an ARM expression
// that references any of the given secureString parameters. The check
// is intentionally coarse: a single sensitive substring nulls the
// entire value. Trying to redact a substring inside a `format(...)`
// expression would produce a partially-decoded value the user cannot
// interpret; nil is the safer signal.
//
// Whitespace tolerance: Bicep normally emits `parameters('name')` with
// no whitespace, but the check accepts a small amount of internal
// whitespace around the argument to survive hand-authored ARM JSON.
func containsSecureParamReference(s string, secureParams map[string]struct{}) bool {
	if len(secureParams) == 0 || !armExpressionPattern.MatchString(s) {
		return false
	}
	for name := range secureParams {
		// Match both single- and double-quote forms; ARM canonically
		// emits single-quoted string literals but hand-authored ARM
		// JSON in the wild uses either.
		if strings.Contains(s, "parameters('"+name+"')") || strings.Contains(s, `parameters("`+name+`")`) {
			return true
		}
	}
	return false
}

// isSensitiveKey reports whether the property key case-insensitively
// matches an entry in sensitiveKeyBlocklist. Exact match —
// `passwordHash` does not match `password`.
func isSensitiveKey(key string) bool {
	_, ok := sensitiveKeyBlocklist[strings.ToLower(key)]
	return ok
}

// deepCloneValue returns a shallow-recursive copy of v that is safe to
// mutate without touching the caller's original data structure. Only
// containers (maps and slices) need cloning; primitive leaves are
// value-copied by assignment. This matters because redactSensitive
// mutates its input in place and the authored properties are also
// consumed by ComputeDiffHash — which must observe the pre-redaction
// values.
func deepCloneValue(v any) any {
	switch typed := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, vv := range typed {
			out[k] = deepCloneValue(vv)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = deepCloneValue(item)
		}
		return out
	default:
		return v
	}
}

// resolveConnectionSources removed — superseded by inline
// outboundConnections (below) which builds ApplicationGraphConnection
// entries directly with Kind: Connection.

// outboundConnections extracts the resource's `connections` map and
// emits one outbound Kind: Connection edge per resource that a source can
// be resolved to. The reciprocal inbound entries
// on the target resources are added by addInboundConnections after all
// resources have been built.
func outboundConnections(properties map[string]any) []*corerpv20250801preview.ApplicationGraphConnection {
	if properties == nil {
		return []*corerpv20250801preview.ApplicationGraphConnection{}
	}
	connections, ok := properties["connections"].(map[string]any)
	if !ok {
		return []*corerpv20250801preview.ApplicationGraphConnection{}
	}
	result := make([]*corerpv20250801preview.ApplicationGraphConnection, 0, len(connections))
	seen := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(connections)) {
		entry, ok := connections[name].(map[string]any)
		if !ok {
			continue
		}
		source, _ := entry["source"].(string)
		resolved := resolveResourceIDExpression(source, "")
		if resolved == "" || seen[strings.ToLower(resolved)] {
			continue
		}
		seen[strings.ToLower(resolved)] = true
		result = append(result, &corerpv20250801preview.ApplicationGraphConnection{
			ID:        to.Ptr(resolved),
			Direction: to.Ptr(corerpv20250801preview.DirectionOutbound),
			Kind:      to.Ptr(corerpv20250801preview.ConnectionKindConnection),
		})
	}
	return result
}

// addInboundConnections walks every outbound Kind: Connection edge on
// the graph and inserts the reciprocal Direction: Inbound entry on the
// destination resource so each resource surfaces both sides of its
// author-declared connections. Only Kind: Connection edges are
// mirrored here — Kind: Dependency edges are added later by
// edges.MergeDependencyEdges which does its own mirroring.
//
// Like that function, it finds the destination ignoring case, and gives the
// outbound entry the destination's own ID, so a consumer can look it up by an
// exact match.
func addInboundConnections(graph *corerpv20250801preview.ApplicationGraphResponse) {
	byID := make(map[string]*corerpv20250801preview.ApplicationGraphResource, len(graph.Resources))
	for _, r := range graph.Resources {
		if r != nil && r.ID != nil {
			byID[strings.ToLower(*r.ID)] = r
		}
	}
	for _, src := range graph.Resources {
		if src == nil || src.ID == nil {
			continue
		}
		for _, conn := range src.Connections {
			if conn == nil || conn.ID == nil || conn.Direction == nil {
				continue
			}
			if *conn.Direction != corerpv20250801preview.DirectionOutbound {
				continue
			}
			dest, ok := byID[strings.ToLower(*conn.ID)]
			if !ok {
				continue
			}
			conn.ID = dest.ID
			dest.Connections = append(dest.Connections, &corerpv20250801preview.ApplicationGraphConnection{
				ID:        src.ID,
				Direction: to.Ptr(corerpv20250801preview.DirectionInbound),
				Kind:      to.Ptr(corerpv20250801preview.ConnectionKindConnection),
			})
		}
	}
}

// resolveDependsOn resolves each ARM expression in an ARM JSON dependsOn
// list to a fully-qualified Radius resource ID under rootScope.
// Unresolvable entries are dropped so the diffHash remains stable
// across builds.
func resolveDependsOn(in []any, rootScope string) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		expr, ok := v.(string)
		if !ok {
			continue
		}
		if resolved := resolveResourceIDExpression(expr, rootScope); resolved != "" {
			out = append(out, resolved)
		}
	}
	return out
}

// resolveResourceIDExpression converts an ARM expression of the form
// [resourceId('TYPE', 'NAME')] into a fully-qualified Radius resource ID
// under rootScope. Returns an empty string if the input is not a
// recognised literal-argument resourceId expression.
func resolveResourceIDExpression(expr string, rootScope string) string {
	matches := resourceIDExpression.FindStringSubmatch(expr)
	if matches == nil {
		return ""
	}
	unescape := func(s string) string { return strings.ReplaceAll(s, "''", "'") }
	target := modeledEntry{scope: unescape(matches[1]), resourceType: matches[2], name: unescape(matches[3])}
	return target.id(rootScope)
}

// buildResourceIDInScope returns the fully-qualified Radius resource ID
// under the given root scope (for example "/planes/radius/local/resourceGroups/my-rg").
// An empty rootScope falls back to the modeled-graph default plane
// and resource group.
func buildResourceIDInScope(rootScope, resourceType, name string) string {
	if rootScope == "" {
		return fmt.Sprintf("/planes/radius/%s/resourcegroups/%s/providers/%s/%s", defaultPlane, defaultResourceGroup, resourceType, name)
	}
	return fmt.Sprintf("%s/providers/%s/%s", strings.TrimSuffix(rootScope, "/"), resourceType, name)
}

// isExcludedResourceType reports whether the given resource type is one of
// the app/env/recipe-pack types that must be excluded from the graph.
func isExcludedResourceType(resourceType string) bool {
	for excluded := range edges.ExcludedResourceTypes {
		if strings.EqualFold(resourceType, excluded) {
			return true
		}
	}
	return false
}

// emptyGraph returns a fresh graph with an empty (non-nil) Resources slice
// so it serializes to "resources": [] rather than "resources": null.
func emptyGraph() *corerpv20250801preview.ApplicationGraphResponse {
	return &corerpv20250801preview.ApplicationGraphResponse{
		Resources: []*corerpv20250801preview.ApplicationGraphResource{},
	}
}
