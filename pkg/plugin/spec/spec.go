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

// Package spec reads a cloud's API specs, Google's Discovery format or OpenAPI 3, and finds the resource types in
// them: the resources a REST API creates, reads, updates, and deletes, with their fields and the calls that do it.
// A type that doesn't fit the pattern UCP's REST handler serves is left out, with the reason.
//
// Reading a spec doesn't need to know the cloud. A path parameter is a scope parameter when its name is a scope
// segment's, such as projectsId or project for projects, and the resource's own parameter is the last one in its
// path. Everything else is a reason to leave the type out.
package spec

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/radius-project/radius/pkg/plugin/auth"
	"github.com/radius-project/radius/pkg/plugin/rest"
)

// Document is a spec that has been read.
type Document struct {
	// Format is discovery or openapi.
	Format string

	// Title is the API's title, such as Cloud Pub/Sub API.
	Title string

	// Service is the service part of type names, such as PubSub. It comes from the title unless the reader is told.
	Service string

	// Candidates are the resources the spec has, whether or not they fit.
	Candidates []*Candidate

	// PathDefaults are path parameters a template may set and what they are when it doesn't, such as region:
	// "{location}". The caller sets them before Build.
	PathDefaults map[string]string

	// Host, when set, replaces the host the spec gives, such as {location}-aiplatform.googleapis.com.
	Host string

	// GlobalHost, when set, is the host of the resources in the global location or in none, for an API whose Host has a location.
	GlobalHost string

	// Credentials are the ways to sign in the spec's security schemes describe, such as an API key in a header.
	Credentials []auth.Credential
}

// Candidate is one resource a spec has.
type Candidate struct {
	// Kind is the resource's kind, such as Bucket, and Resource where the spec has it, such as buckets or
	// projects.topics.
	Kind     string
	Resource string

	// Collection is the kind its collection's name gives, such as RegionDisk for regionDisks, which tells apart
	// resources with the same kind.
	Collection string

	// Reason is why the resource doesn't fit, or "".
	Reason string

	// ScopeSegments are the segments its path has before its own name, such as projects and locations, in order.
	ScopeSegments []string

	// build builds the schema for a scope and a type name.
	build func(typeName string, scope []string) (*rest.Schema, error)

	// path is the resource's path with its raw parameters.
	path string

	// created is true when the API has a call that creates the resource, so its collection holds resources and isn't
	// a scope segment.
	created bool
}

var schemaPrefix = regexp.MustCompile(`^Google(Cloud)?[A-Z][A-Za-z]*?V\d+(alpha|beta)?\d*`)

// kindFromSchema returns a kind from the resource's schema name, without a versioned prefix such as
// GoogleCloudRunV2, or from its collection's name when that leaves nothing.
func kindFromSchema(schema, collection string) string {
	if kind := schemaPrefix.ReplaceAllString(schema, ""); kind != "" {
		return kind
	}
	return kindName(collection)
}

// Type returns the candidate's type name in a namespace, such as GCP.Storage/Bucket.
func (d *Document) Type(namespace string, c *Candidate) string {
	return namespace + "." + d.Service + "/" + c.Kind
}

// Names returns a name for each candidate's type, such as GCP.Compute/Disk, by its resource. When several candidates
// have the same kind, the one closest to the first scope segment keeps it, and the others are named after their
// collection, such as RegionDisk, or their parent, such as FolderSink.
func (d *Document) Names(namespace string, scope []string) map[string]string {
	order := slices.Clone(d.Candidates)
	inScope := func(c *Candidate) bool {
		return len(scope) == 0 || len(c.ScopeSegments) == 0 || normalize(c.ScopeSegments[0]) == normalize(scope[0])
	}
	slices.SortStableFunc(order, func(a, b *Candidate) int {
		if inScope(a) != inScope(b) {
			if inScope(a) {
				return -1
			}
			return 1
		}
		// addresses has the kind Address by its own name, and globalAddresses doesn't.
		if own := a.Collection == a.Kind; own != (b.Collection == b.Kind) {
			if own {
				return -1
			}
			return 1
		}
		return len(a.ScopeSegments) - len(b.ScopeSegments)
	})
	names, taken := map[string]string{}, map[string]bool{}
	for _, usable := range []bool{true, false} {
		for _, c := range order {
			if (c.Reason == "") != usable {
				continue
			}
			options := []string{c.Kind}
			if c.Collection != "" {
				options = append(options, c.Collection)
			}
			for _, segment := range slices.Backward(c.ScopeSegments) {
				options = append(options, kindName(segment)+c.Kind)
			}
			names[c.Resource] = d.Type(namespace, c)
			for _, kind := range options {
				if name := namespace + "." + d.Service + "/" + kind; !taken[strings.ToLower(name)] {
					names[c.Resource], taken[strings.ToLower(name)] = name, true
					break
				}
			}
		}
	}
	return names
}

// Build returns the candidate's schema for a scope, or the reason it doesn't fit.
func (d *Document) Build(namespace string, c *Candidate, scope []string) (*rest.Schema, error) {
	if c.Reason != "" {
		return nil, fmt.Errorf("%s", c.Reason)
	}
	return c.build(d.Type(namespace, c), scope)
}

// BuildAnyway returns the schema of a candidate whose Reason the caller takes care of, such as with a fixes file that
// says how it is created, or Go code.
func (d *Document) BuildAnyway(namespace string, c *Candidate, scope []string) (*rest.Schema, error) {
	if c.build == nil {
		return nil, fmt.Errorf("%s", c.Reason)
	}
	return c.build(d.Type(namespace, c), scope)
}

// Find returns the candidate with the resource, or nil.
func (d *Document) Find(resource string) *Candidate {
	for _, c := range d.Candidates {
		if c.Resource == resource {
			return c
		}
	}
	return nil
}

// Read reads a spec in either format. service, when set, replaces the service name the title gives.
func Read(data []byte, service string) (*Document, error) {
	probe := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &probe); err != nil {
		// OpenAPI may be YAML.
		return readOpenAPI(data, service)
	}
	if _, ok := probe["discoveryVersion"]; ok {
		return readDiscovery(data, service)
	}
	if _, ok := probe["openapi"]; ok {
		return readOpenAPI(data, service)
	}
	return nil, fmt.Errorf("the spec is neither a Discovery document nor an OpenAPI 3 document")
}

// InferScope returns the scope most of the specs share: the first segment the most specs' paths start with, then each
// next segment that at least half of the specs under the scope so far use. A type whose path uses fewer segments
// still works under it, such as a global resource under a scope with locations. A segment after the first that the specs create resources in, such as secrets in
// regions/{region}/secrets/{secret}/versions, ends that spec's paths' scope there: it holds resources, so it isn't
// a scope segment, however many paths go through it. So does a segment after the first that only one of several specs uses.
func InferScope(docs []*Document) []string {
	// Each spec's own creates say which of its segments hold resources: another spec may create a resource with the
	// same name, such as a location, under a segment that is scope everywhere else.
	resources := map[*Document]map[string]bool{}
	for _, d := range docs {
		resources[d] = map[string]bool{}
		for _, c := range d.Candidates {
			if c.created {
				resources[d][scopeKey(append(slices.Clone(c.ScopeSegments), collectionSegment(c.path)))] = true
			}
		}
	}
	// With several specs, a segment after the first must be in the paths of more than one, as locations is.
	specsUsing := map[string]map[*Document]bool{}
	for _, d := range docs {
		for _, c := range d.Candidates {
			for i := 2; i <= len(c.ScopeSegments); i++ {
				key := scopeKey(c.ScopeSegments[:i])
				if specsUsing[key] == nil {
					specsUsing[key] = map[*Document]bool{}
				}
				specsUsing[key][d] = true
			}
		}
	}
	// scopeOf returns the part of a candidate's segments that can be scope.
	scopeOf := func(d *Document, segments []string) []string {
		for i := 1; i < len(segments); i++ {
			key := scopeKey(segments[:i+1])
			if resources[d][key] || (len(docs) > 1 && len(specsUsing[key]) < 2) {
				return segments[:i]
			}
		}
		return segments
	}
	type scoped struct {
		doc   *Document
		scope []string
	}
	scopes := []scoped{}
	for _, d := range docs {
		for _, c := range d.Candidates {
			if c.Reason == "" {
				scopes = append(scopes, scoped{d, scopeOf(d, c.ScopeSegments)})
			}
		}
	}
	// using counts the specs, and their candidates, whose scope starts with prefix.
	using := func(prefix []string) (int, int) {
		specs, count := map[*Document]bool{}, 0
		for _, s := range scopes {
			if isPrefix(prefix, s.scope) {
				specs[s.doc] = true
				count++
			}
		}
		return len(specs), count
	}
	// Start with the first segment the most specs use, then add the next one while at least half of the specs under
	// the scope use it, as most of a cloud's APIs use its locations.
	best := []string{}
	for {
		next := map[string]string{}
		for _, s := range scopes {
			if len(s.scope) > len(best) && isPrefix(best, s.scope) {
				next[normalize(s.scope[len(best)])] = s.scope[len(best)]
			}
		}
		keys := slices.Sorted(maps.Keys(next))
		var pick []string
		pickSpecs, pickCount := 0, 0
		for _, k := range keys {
			candidate := append(slices.Clone(best), next[k])
			specs, count := using(candidate)
			if specs > pickSpecs || (specs == pickSpecs && count > pickCount) {
				pick, pickSpecs, pickCount = candidate, specs, count
			}
		}
		if pick == nil {
			return best
		}
		if len(best) > 0 {
			if under, _ := using(best); pickSpecs*2 < under {
				return best
			}
		}
		best = pick
	}
}

func scopeKey(segments []string) string {
	out := []string{}
	for _, s := range segments {
		out = append(out, normalize(s))
	}
	return strings.Join(out, "/")
}

// collectionSegment returns the segment before a path's last parameter, such as secrets for
// regions/{region}/secrets/{secret_id}.
func collectionSegment(path string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	for i := len(parts) - 1; i > 0; i-- {
		if paramPattern.MatchString(parts[i]) && !paramPattern.MatchString(parts[i-1]) {
			return parts[i-1]
		}
	}
	return ""
}

func isPrefix(prefix, of []string) bool {
	if len(prefix) > len(of) {
		return false
	}
	for i := range prefix {
		if normalize(prefix[i]) != normalize(of[i]) {
			return false
		}
	}
	return true
}

// paramPattern matches a path parameter, {name} or {+name}.
var paramPattern = regexp.MustCompile(`\{\+?([^}]+)\}`)

// normalize returns the scope segment a parameter name stands for, such as project for projectsId, project, or
// project_id. It removes an id suffix and a plural s, and compares the rest.
func normalize(name string) string {
	n := strings.ToLower(name)
	for _, suffix := range []string{"_id", "id"} {
		n = strings.TrimSuffix(n, suffix)
	}
	return strings.TrimSuffix(n, "s")
}

// singular returns a segment's placeholder, such as project for projects.
func singular(segment string) string {
	return strings.TrimSuffix(segment, "s")
}

// scopeParam returns the scope placeholder a parameter fills, such as {project}, or "".
func scopeParam(param string, scope []string) string {
	for _, segment := range scope {
		if normalize(param) == normalize(segment) {
			return "{" + singular(segment) + "}"
		}
	}
	return ""
}

// ownParam returns the parameter of a resource's own name, the last part of its path, or "" when the path is fixed, such
// as projects/{projectsId}/settings.
func ownParam(path string) string {
	last := path[strings.LastIndex(path, "/")+1:]
	if m := paramPattern.FindStringSubmatch(last); m != nil && m[0] == last {
		return m[1]
	}
	return ""
}

// lastParam returns a path's last parameter.
func lastParam(path string) string {
	all := paramPattern.FindAllStringSubmatch(path, -1)
	if len(all) == 0 {
		return ""
	}
	return all[len(all)-1][1]
}

// scopeSegmentsOf returns the collection names before each parameter of a path except the last, such as projects and
// locations for projects/{projectsId}/locations/{locationsId}/services/{servicesId}.
func scopeSegmentsOf(path string) []string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	out := []string{}
	for i := 1; i < len(parts); i++ {
		if paramPattern.MatchString(parts[i]) && !paramPattern.MatchString(parts[i-1]) {
			out = append(out, parts[i-1])
		}
	}
	if len(out) > 0 {
		out = out[:len(out)-1]
	}
	return out
}

// serviceName turns an API title into the service part of type names: Cloud Pub/Sub API is PubSub, and Cloud
// Storage JSON API is Storage.
func serviceName(title string) string {
	drop := map[string]bool{"cloud": true, "api": true, "apis": true, "json": true, "admin": true, "google": true, "rest": true, "service": true, "amazon": true, "aws": true}
	out := ""
	for _, word := range strings.Fields(title) {
		if drop[strings.ToLower(word)] {
			continue
		}
		for _, part := range strings.FieldsFunc(word, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			out += strings.ToUpper(part[:1]) + part[1:]
		}
	}
	return out
}

// kindName turns a collection name into a kind, such as Bucket for buckets and WorkerPool for workerPools.
func kindName(collection string) string {
	name := collection
	switch {
	case strings.HasSuffix(name, "ies"):
		name = strings.TrimSuffix(name, "ies") + "y"
	case strings.HasSuffix(name, "sses"), strings.HasSuffix(name, "xes"), strings.HasSuffix(name, "ches"), strings.HasSuffix(name, "shes"):
		name = strings.TrimSuffix(name, "es")
	case strings.HasSuffix(name, "s") && !strings.HasSuffix(name, "ss"):
		name = strings.TrimSuffix(name, "s")
	}
	if name == "" {
		return name
	}
	return strings.ToUpper(name[:1]) + name[1:]
}

// describedReadOnly reports whether a description says the cloud sets the field, as Google's do with Output only.
func describedReadOnly(description string) bool {
	d := strings.ToLower(first(description, 400))
	return strings.HasPrefix(d, "output only") || strings.Contains(d, "[output only]") || strings.Contains(d, "output only.")
}

// describedWriteOnly reports whether a description says the cloud takes the field and never returns it, as Google's do
// with Input only.
func describedWriteOnly(description string) bool {
	d := strings.ToLower(strings.TrimSpace(first(description, 400)))
	return strings.HasPrefix(d, "input only") || strings.HasPrefix(d, "[input only]") || strings.Contains(d, ". input only.") || strings.Contains(d, "[input only]")
}

// secretName matches the name of a field that holds a secret, such as password, clientSecret or sharedSecret.
var secretName = regexp.MustCompile(`(?i)(password|passphrase|private_?key|raw_?key|key_?string|secret|access_?key|api_?key|signer_?key|webhook_?key|client_?key|(access|refresh|id|sas|security|session)_?token)$|^token$`)

// secretNamed matches a field that only names a secret, such as a Secret Manager version.
var secretNamed = regexp.MustCompile(`(?i)secret ?manager|resource name|fully qualified|name of (the|a) secret|parameter name|\$context`)

// holdsSecret reports whether a string field holds a secret, though the spec doesn't say it is write-only. Many specs
// don't, such as Cloud SQL's for a user's password. Radius keeps only a fingerprint of a write-only value, so a wrong yes
// costs little, and a wrong no would store a password.
func holdsSecret(name string, description string) bool {
	return SecretName(name) && !secretNamed.MatchString(description)
}

// NamesASecret reports whether a description says its field only names a secret, such as a Secret Manager version,
// rather than holding one.
func NamesASecret(description string) bool {
	return secretNamed.MatchString(description)
}

// SecretName reports whether a field's name says it holds a secret.
func SecretName(name string) bool {
	return secretName.MatchString(name) && !strings.HasPrefix(name, "secretVersion") && !strings.HasPrefix(name, "secretManager")
}

// describedImmutable reports whether a description says the field can't change after create.
func describedImmutable(description string) bool {
	d := strings.ToLower(first(description, 400))
	return strings.Contains(d, "immutable") || strings.Contains(d, "cannot be mutated")
}

// describedRequired reports whether a description says a field is required, as Google's do with Required.
func describedRequired(description string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(description)), "required.")
}

// describedFullName reports whether a name field's description says it holds the full resource name, such as
// projects/{project}/topics/{topic}.
func describedFullName(description string) bool {
	d := strings.ToLower(description)
	if strings.Contains(d, "client-assigned") {
		return false
	}
	return containers.MatchString(d) || strings.Contains(d, "resource name") || strings.Contains(d, "full name") || strings.Contains(d, "fully qualified") || strings.Contains(d, "fully-qualified") || strings.HasPrefix(d, "identifier")
}

// containers matches a full name's first segments, such as projects/{project} or a literal example of one.
var containers = regexp.MustCompile(`(projects?|organizations?|folders|billingaccounts|accesspolicies|sites|liens|tagkeys|tagvalues|groups|[a-z]+)/[\[{*$]|projects/|organizations/|folders/|liens/`)

// referenceDescription matches a description that says a field names another resource.
var referenceDescription = regexp.MustCompile(`(partial url|urls? of (the|an?|one)|urls? for (the|an?)|resource urls?|self[- ]?link|relative (resource )?name|resource names?|references? to (the|an?|one)|fully[- ]qualified name|projects?/[\[{*$a-z]|https://www\.googleapis\.com/compute)`)

// describedReference reports whether a description says a field names another resource.
func describedReference(description string) bool {
	return referenceDescription.MatchString(strings.ToLower(first(description, 600)))
}

// describedLater reports whether a description says a create ignores a field, such as "can only be added or modified by
// the setLabels method".
func describedLater(description string) bool {
	return strings.Contains(strings.ToLower(description), "can only be added")
}

// describedAssigned reports whether a name field's description says the cloud picks it.
func describedAssigned(name *discoverySchema) bool {
	d := strings.ToLower(name.Description)
	if strings.Contains(d, "caller-specified") || strings.Contains(d, "client-assigned") {
		return false
	}
	return name.ReadOnly || describedReadOnly(name.Description) || strings.Contains(d, "assigned by") || strings.Contains(d, "generated by") || strings.Contains(d, "server-assigned") || strings.Contains(d, "service-assigned") || strings.Contains(d, "server-generated") || strings.Contains(d, "system-assigned") || strings.Contains(d, "auto-generated") || strings.Contains(d, "automatically generated") || strings.Contains(d, "system-generated") || strings.Contains(d, "generates unique") || strings.Contains(d, "is the generated")
}

// describedGiven reports whether a name field's description says the caller must set it.
func describedGiven(description string) bool {
	d := strings.ToLower(description)
	return describedRequired(description) || strings.Contains(d, "caller-specified and required") || strings.Contains(d, "user-defined") || strings.Contains(d, "client-assigned")
}

func describedDeprecated(description string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(description)), "deprecated")
}

func first(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "\n"); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

type set map[string]bool

func (s set) add(v string)   { s[v] = true }
func (s set) clear(v string) { s[v] = false }
func (s set) sorted() []string {
	out := []string{}
	for v, on := range s {
		if on {
			out = append(out, v)
		}
	}
	slices.Sort(out)
	return out
}

func toMap(v any) map[string]any {
	data, _ := json.Marshal(v)
	out := map[string]any{}
	_ = json.Unmarshal(data, &out)
	return out
}
