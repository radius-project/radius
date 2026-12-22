// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// maxBodyDepth bounds the nesting the body scanner follows.
const maxBodyDepth = 64

var simpleMember = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ErrInvalidPropertyReference means a deployment's property reference violates
// the catalog's reference rules.
var ErrInvalidPropertyReference = errors.New("deployment property reference is invalid")

// bodyReference is a resource ID found at Path in a request body.
type bodyReference struct {
	Path   string
	Target string
}

// scanBodyReferences returns every string value in body that the deployment
// engine's preflight would report as a resource ID, with its path in the
// engine's grammar. Unlike the engine, it scans the whole document, not only
// properties, so an ID anywhere else can never match an approved reference.
// An empty body has none. A body that is not a single JSON value, or that
// repeats an object member, is rejected so UCP and the provider cannot read
// different values.
func scanBodyReferences(body []byte) ([]bodyReference, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var refs []bodyReference
	if err := scanValue(dec, "", 0, &refs); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("request body must be a single JSON value")
	}
	return refs, nil
}

func scanValue(dec *json.Decoder, path string, depth int, refs *[]bodyReference) error {
	if depth > maxBodyDepth {
		return errors.New("request body is nested too deeply")
	}
	token, err := dec.Token()
	if err != nil {
		return fmt.Errorf("request body is not valid JSON: %w", err)
	}
	switch t := token.(type) {
	case string:
		if isResourceID(t) {
			*refs = append(*refs, bodyReference{Path: path, Target: t})
		}
	case json.Delim:
		switch t {
		case '{':
			seen := map[string]bool{}
			for dec.More() {
				key, err := dec.Token()
				if err != nil {
					return fmt.Errorf("request body is not valid JSON: %w", err)
				}
				name, ok := key.(string)
				if !ok || seen[name] {
					return errors.New("request body repeats an object member")
				}
				seen[name] = true
				if err := scanValue(dec, appendMember(path, name), depth+1, refs); err != nil {
					return err
				}
			}
		case '[':
			for i := 0; dec.More(); i++ {
				if err := scanValue(dec, path+"["+strconv.Itoa(i)+"]", depth+1, refs); err != nil {
					return err
				}
			}
		}
		if _, err := dec.Token(); err != nil {
			return fmt.Errorf("request body is not valid JSON: %w", err)
		}
	}
	return nil
}

// appendMember extends path with an object member in the engine's grammar:
// .name for a simple name, otherwise ['name'] with \ and ' escaped.
func appendMember(path, name string) string {
	if simpleMember.MatchString(name) {
		if path == "" {
			return name
		}
		return path + "." + name
	}
	escaped := strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(name)
	return path + "['" + escaped + "']"
}

// isResourceID is the deployment engine's IsResourceId: a rooted, canonical
// planes or subscriptions scope followed by at least one provider segment
// with at least one type/name pair each.
func isResourceID(value string) bool {
	if value == "" || value[0] != '/' || strings.HasSuffix(value, "/") || strings.Contains(value, "//") ||
		strings.ContainsAny(value, "?#") || strings.ContainsFunc(value, isSpace) {
		return false
	}
	segs := strings.Split(value[1:], "/")
	var idx int
	switch strings.ToLower(segs[0]) {
	case "planes":
		idx = 3
	case "subscriptions":
		idx = 2
	default:
		return false
	}
	for idx < len(segs) && !model.SameID(segs[idx], "providers") {
		idx += 2
	}
	if idx >= len(segs) {
		return false
	}
	for idx < len(segs) {
		if !model.SameID(segs[idx], "providers") || idx+1 >= len(segs) {
			return false
		}
		idx += 2
		pairs := 0
		for idx+1 < len(segs) && !model.SameID(segs[idx], "providers") {
			idx += 2
			pairs++
		}
		if pairs == 0 || (idx < len(segs) && !model.SameID(segs[idx], "providers")) {
			return false
		}
	}
	return true
}

// checkBodyReferences requires body to carry only approved property
// references of a write to source: approved IDs at their approved paths. When
// exact, it must carry every one of them; a route with several approved
// bodies is not exact, since references are approved per resource, not per
// body, and each body is already bound to its own digest. Any other method's
// body must carry no resource IDs.
//
// slots are the JSON Pointers of the runtime slots of the approved body that
// body matched, whose values already match their outputs' evidence. A PUT's
// resource ID at or below a slot is returned as a runtime reference instead:
// it was not known when the work was approved, so the caller must still check
// it as a reference.
func checkBodyReferences(method, source string, body []byte, approved []model.PropertyReference, exact bool, slots []string) ([]model.PropertyReference, error) {
	found, err := scanBodyReferences(body)
	if err != nil {
		return nil, err
	}
	if method != http.MethodPut {
		if len(found) > 0 {
			return nil, fmt.Errorf("%s body carries resource ID %q at %s", method, found[0].Target, found[0].Path)
		}
		return nil, nil
	}
	want := sourceReferences(approved, source)
	var runtime []model.PropertyReference
	pinned := 0
	for _, ref := range found {
		if inSlot(ref.Path, slots) {
			runtime = append(runtime, model.PropertyReference{Source: source, Path: ref.Path, Target: ref.Target})
			continue
		}
		pinned++
		if !slices.ContainsFunc(want, func(w model.PropertyReference) bool { return w.Path == ref.Path && w.Target == ref.Target }) {
			return nil, fmt.Errorf("write body resource ID %q at %s is not approved", ref.Target, ref.Path)
		}
	}
	if exact && pinned != len(want) {
		return nil, fmt.Errorf("write body carries %d resource IDs, but %d are approved", pinned, len(want))
	}
	return runtime, nil
}

// inSlot reports whether path, a body path in the engine's grammar, is at or
// below one of slots, JSON Pointers into the body. A path outside properties
// is never in a slot.
func inSlot(path string, slots []string) bool {
	if len(slots) == 0 {
		return false
	}
	pointer, err := pathPointer(path)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(slots, func(slot string) bool {
		return pointer == slot || strings.HasPrefix(pointer, slot+"/")
	})
}

func sourceReferences(refs []model.PropertyReference, source string) []model.PropertyReference {
	var out []model.PropertyReference
	for _, ref := range refs {
		if model.SameID(ref.Source, source) {
			out = append(out, ref)
		}
	}
	return out
}

// cloudPlanes are the trusted credential planes of the clouds a reference can
// name.
var cloudPlanes = map[string]string{"aws": "/planes/aws/aws", "azure": "/planes/azure/azure"}

// propertyChecks returns the semantic checks the property references require,
// sorted and without duplicates, and the cloud resources they name, which the
// caller plans as dependency reads. Each reference is checked alone, at its
// path, by the catalog's reference rules, such as use of an environment or
// connect to a connection source. A reference the rules reject is an error. A
// reference the rules do not cover is rejected with ErrUnboundPropertyWrite:
// route write permission alone does not authorize what the reference grants.
func propertyChecks(catalog *authorization.Catalog, refs []model.PropertyReference) ([]authorization.Check, []string, error) {
	var checks []authorization.Check
	var dependencies []string
	for _, ref := range refs {
		body, err := pathBody(ref.Path, ref.Target)
		if err != nil {
			return nil, nil, err
		}
		credential, err := credentialPropertyCheck(catalog, ref, body)
		if err != nil {
			return nil, nil, err
		}
		if credential != nil {
			checks = append(checks, *credential)
			continue
		}
		volumeKind(ref.Source, body)
		found, err := catalog.ReferenceChecks(http.MethodPut, ref.Source, body, authorization.ReferenceOptions{CloudPlanes: cloudPlanes})
		if err != nil {
			return nil, nil, fmt.Errorf("%w: property reference at %s: %w", ErrInvalidPropertyReference, ref.Path, err)
		}
		if target := armToUCP(ref.Target); isCloudPath(target) {
			// A cloud resource a Radius resource names, such as a connection
			// source, is read with the environment's credential. It is a
			// dependency read, so the environment must declare its cloud and
			// the user overlay checks credential use on its plane.
			checks = append(checks, found...)
			dependencies = appendFold(dependencies, target)
			continue
		}
		covered := len(checks)
		for _, check := range found {
			if model.SameID(check.Target, ref.Target) {
				checks = append(checks, check)
			}
		}
		if len(checks) == covered {
			return nil, nil, fmt.Errorf("%w: property at %s", ErrUnboundPropertyWrite, ref.Path)
		}
	}
	slices.SortFunc(checks, func(a, b authorization.Check) int {
		return strings.Compare(a.Permission+"\x00"+a.Target, b.Permission+"\x00"+b.Target)
	})
	return slices.Compact(checks), dependencies, nil
}

// credentialPropertyCheck covers credential fields the catalog's generic
// reference rules do not yet describe. The body contains just this reference,
// so each path member is unambiguous and dictionary keys can be matched whole.
func credentialPropertyCheck(catalog *authorization.Catalog, ref model.PropertyReference, body map[string]any) (*authorization.Check, error) {
	source, err := resources.ParseResource(ref.Source)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid source", ErrInvalidPropertyReference)
	}
	sourceType := strings.ToLower(source.Type())
	field, ok := credentialFields[sourceType]
	if !ok {
		return nil, nil
	}
	var value any = body
	for _, name := range field.path {
		members, ok := value.(map[string]any)
		if !ok || len(members) != 1 {
			return nil, nil
		}
		for key, next := range members {
			if name != "*" && !model.SameID(name, key) {
				return nil, nil
			}
			value = next
		}
	}
	if leaf, ok := value.(string); !ok || leaf != ref.Target {
		return nil, nil
	}
	target, err := resources.ParseResource(ref.Target)
	if err != nil || !target.IsResource() {
		return nil, fmt.Errorf("%w: credential reference requires %s", ErrInvalidPropertyReference, strings.Join(field.targetTypes, " or "))
	}
	i := slices.IndexFunc(field.targetTypes, func(typ string) bool { return model.SameID(target.Type(), typ) })
	if i < 0 {
		return nil, fmt.Errorf("%w: credential reference requires %s", ErrInvalidPropertyReference, strings.Join(field.targetTypes, " or "))
	}
	check := authorization.Check{Permission: field.targetTypes[i] + "/connect/action", Target: strings.ToLower(ref.Target)}
	if err := catalog.ValidatePermissions([]string{check.Permission}); err != nil {
		return nil, fmt.Errorf("%w: credential permission: %w", ErrInvalidPropertyReference, err)
	}
	return &check, nil
}

// volumeKind gives a container volume in a reference body built from one
// property the kind the catalog needs: persistent, the only kind with a
// source, for a source, so its rule for a persistent volume source applies;
// otherwise ephemeral, whose other properties the catalog does not check.
func volumeKind(source string, body map[string]any) {
	id, err := resources.ParseResource(source)
	if err != nil || !model.SameID(id.Type(), "Applications.Core/containers") {
		return
	}
	properties, _ := body["properties"].(map[string]any)
	container, _ := properties["container"].(map[string]any)
	volumes, _ := container["volumes"].(map[string]any)
	for _, value := range volumes {
		if volume, ok := value.(map[string]any); ok {
			volume["kind"] = "ephemeral"
			if _, ok := volume["source"]; ok {
				volume["kind"] = "persistent"
			}
		}
	}
}

// pathBody builds the smallest body with value at path, a path in the
// engine's grammar: properties, then .name, ['escaped'] or [index]. An index
// becomes a one-element array, since reference rules do not depend on
// position.
func pathBody(path, value string) (map[string]any, error) {
	segments, err := parsePath(path)
	if err != nil {
		return nil, err
	}
	var v any = value
	for i := len(segments) - 1; i >= 0; i-- {
		if segments[i].index {
			v = []any{v}
			continue
		}
		v = map[string]any{segments[i].name: v}
	}
	return map[string]any{"properties": v}, nil
}

// pathPointer returns the JSON Pointer of path, a path in the engine's
// grammar; see pathBody.
func pathPointer(path string) (string, error) {
	segments, err := parsePath(path)
	if err != nil {
		return "", err
	}
	escape := strings.NewReplacer("~", "~0", "/", "~1")
	var pointer strings.Builder
	pointer.WriteString("/properties")
	for _, segment := range segments {
		pointer.WriteString("/" + escape.Replace(segment.name))
	}
	return pointer.String(), nil
}

// pathSegment is a member, or an array index, of a path below properties.
type pathSegment struct {
	name  string
	index bool
}

// parsePath returns the segments below properties of path, a path in the
// engine's grammar.
func parsePath(path string) ([]pathSegment, error) {
	rest, ok := strings.CutPrefix(path, "properties")
	if !ok {
		return nil, fmt.Errorf("property path %q does not start with properties", path)
	}
	var segments []pathSegment
	for rest != "" {
		switch {
		case strings.HasPrefix(rest, "."):
			end := 1
			for end < len(rest) && rest[end] != '.' && rest[end] != '[' {
				end++
			}
			name := rest[1:end]
			if !simpleMember.MatchString(name) {
				return nil, fmt.Errorf("property path %q has an invalid member", path)
			}
			segments = append(segments, pathSegment{name: name})
			rest = rest[end:]
		case strings.HasPrefix(rest, "['"):
			var name strings.Builder
			i := 2
			for ; i < len(rest) && rest[i] != '\''; i++ {
				if rest[i] == '\\' {
					i++
					if i >= len(rest) || (rest[i] != '\\' && rest[i] != '\'') {
						return nil, fmt.Errorf("property path %q has an invalid escape", path)
					}
				}
				name.WriteByte(rest[i])
			}
			if !strings.HasPrefix(rest[min(i, len(rest)):], "']") {
				return nil, fmt.Errorf("property path %q has an unterminated member", path)
			}
			segments = append(segments, pathSegment{name: name.String()})
			rest = rest[i+2:]
		case strings.HasPrefix(rest, "["):
			end := strings.IndexByte(rest, ']')
			if end < 0 {
				return nil, fmt.Errorf("property path %q has an unterminated index", path)
			}
			if _, err := strconv.ParseUint(rest[1:end], 10, 31); err != nil {
				return nil, fmt.Errorf("property path %q has an invalid index", path)
			}
			segments = append(segments, pathSegment{name: rest[1:end], index: true})
			rest = rest[end+1:]
		default:
			return nil, fmt.Errorf("property path %q is not in the engine's grammar", path)
		}
	}
	return segments, nil
}
