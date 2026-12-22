// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package preflight

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	model "github.com/radius-project/radius/pkg/authz/execution"
)

// Operation kinds a deployment engine preflight reports.
const (
	KindWrite            = "write"
	KindRead             = "read"
	KindAction           = "action"
	KindNestedDeployment = "nestedDeployment"
	KindSkipped          = "skipped"
	KindUnsupported      = "unsupported"
)

// Reference kinds a deployment engine preflight reports.
const (
	ReferenceRead       = "read"
	ReferenceAction     = "action"
	ReferenceDependency = "dependency"
	// ReferenceProperty is a resource ID in a write operation's body. It
	// authorizes nothing on its own.
	ReferenceProperty = "property"
)

const (
	// MaxDepth bounds operation nesting in a decoded result.
	MaxDepth = 32
	// MaxOperations bounds the operations and references in a decoded result.
	MaxOperations = 4096
	// MaxPathBytes bounds a property reference path.
	MaxPathBytes = 2048
)

var (
	kinds          = []string{KindWrite, KindRead, KindAction, KindNestedDeployment, KindSkipped, KindUnsupported}
	methods        = []string{"PUT", "GET", "POST"}
	referenceKinds = []string{ReferenceRead, ReferenceAction, ReferenceDependency, ReferenceProperty}
	reasons        = []string{
		"deferredName", "deferredParameters", "secretReference", "linkedTemplateNotFetched",
		"expansionLimitReached", "unaddressableScope", "unresolvedIdentity", "deferredValue", "secureValue",
	}
	propertyReasons = []string{"deferredValue", "secureValue", "secretReference"}
	// propertyPath is the engine's body path grammar: properties, then .name
	// for simple names, ['name'] with \\ and \' escapes for others, and [i].
	propertyPath = regexp.MustCompile(`^properties(?:\.[A-Za-z_][A-Za-z0-9_]*|\['(?:[^'\\]|\\['\\])*'\]|\[(?:0|[1-9][0-9]*)\])*$`)
	simpleName   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	quotedName   = regexp.MustCompile(`\['((?:[^'\\]|\\['\\])*)'\]`)
	pinnedDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// Result is a DeploymentPreflightResult.
type Result struct {
	InputDigest          string
	ExpansionDigest      string
	SecureParameterNames []string
	Complete             bool
	Deployment           Deployment
}

// Deployment is a PreflightDeployment.
type Deployment struct {
	ID         string
	Scope      string
	Operations []Operation
}

// Operation is a PreflightOperation. Optional fields are nil when the engine
// returned null.
type Operation struct {
	OperationID  string
	SymbolicName *string
	Kind         string
	Method       *string
	Type         *string
	APIVersion   *string
	ID           *string
	ActionName   *string
	Extension    *string
	DependsOn    []string
	References   []Reference
	Unknown      *Unknown
	Children     []Operation
	// Body is the request body the engine reports it will send for this
	// operation, or nil when it reported none.
	Body *Body
}

// Body is a PreflightOperationBody: the exact request body the engine will
// send for an operation, with each secure value masked as {"$secure":true}
// and each value it resolves only while it runs masked as {"$runtime":true}.
// Content is the masked body's canonical JSON object, Digest its sha256
// digest and SecurePaths the JSON Pointers of the secure values. RuntimeSlots,
// sorted by Path, name each runtime value exactly once.
type Body struct {
	Content      []byte
	Digest       string
	SecurePaths  []string
	RuntimeSlots []RuntimeSlot
}

// RuntimeSlot is the value at Path, a JSON Pointer in a body, that the engine
// fills while it runs. A whole-value slot takes the value at Output, a JSON
// Pointer in the JSON response the engine consumed for the operation whose
// operationId is Source: a write's resource representation, or the response
// of a list action. A combined slot instead has Parts and takes the string
// the engine renders from them. Exactly one of Source and Output, or Parts,
// is set.
type RuntimeSlot struct {
	Path   string
	Source string
	Output string
	Parts  []SlotPart
	Render string
}

// SlotPart is one part of a combined runtime slot: literal Text, or the value
// at Output in the response of the operation whose operationId is Source,
// rendered as the deployment engine renders it into a string.
type SlotPart struct {
	Text   string
	Source string
	Output string
}

// Ref reports whether p reads an operation's output rather than literal text.
func (p SlotPart) Ref() bool { return p.Source != "" }

// Reference is a PreflightReference. Path and Unknown are set only on
// property references.
type Reference struct {
	ID           *string
	SymbolicName *string
	Kind         string
	ActionName   *string
	Path         *string
	Unknown      *Unknown
}

// Unknown is a PreflightUnknown.
type Unknown struct {
	Reason     string
	KnownScope *string
	Detail     *string
}

// DecodeResult strictly decodes a preflight response body. Every field except
// an operation's body must be present (nulls included), unknown and duplicate fields are rejected, enum
// values must be known, both digests must be pinned and expansionDigest must
// be the digest of the deployment as returned. complete must be false exactly
// when an unknown exists. DecodeResult does not decide whether the result is
// approvable.
func DecodeResult(data []byte) (*Result, error) {
	if _, err := parseJSON(data); err != nil {
		return nil, err
	}
	d := &decoder{}
	f, err := d.object(data, "inputDigest", "expansionDigest", "secureParameterNames", "complete", "deployment")
	if err != nil {
		return nil, err
	}
	r := &Result{}
	if r.InputDigest, err = d.str(f["inputDigest"]); err != nil {
		return nil, err
	}
	if r.ExpansionDigest, err = d.str(f["expansionDigest"]); err != nil {
		return nil, err
	}
	if !pinnedDigest.MatchString(r.InputDigest) || !pinnedDigest.MatchString(r.ExpansionDigest) {
		return nil, errors.New("preflight digests must be sha256:<hex>")
	}
	if r.SecureParameterNames, err = d.strs(f["secureParameterNames"]); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(f["complete"], &r.Complete); err != nil || isNull(f["complete"]) {
		return nil, errors.New("preflight complete must be a boolean")
	}
	if r.Deployment, err = d.deployment(f["deployment"]); err != nil {
		return nil, err
	}
	expansion, err := Digest(f["deployment"])
	if err != nil {
		return nil, err
	}
	if expansion != r.ExpansionDigest {
		return nil, errors.New("preflight expansionDigest does not match its deployment")
	}
	if r.Complete == d.unknowns {
		return nil, errors.New("preflight complete must be false exactly when an unknown exists")
	}
	return r, nil
}

type decoder struct {
	count    int
	unknowns bool
}

func isNull(raw json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(raw), []byte("null")) }

// object returns raw's fields, which must be exactly keys.
func (d *decoder) object(raw json.RawMessage, keys ...string) (map[string]json.RawMessage, error) {
	return d.fields(raw, keys, nil)
}

// fields returns raw's fields, which must be all of keys and any of optional.
func (d *decoder) fields(raw json.RawMessage, keys, optional []string) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("preflight value must be an object")
	}
	fields := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := tok.(string)
		if !slices.Contains(keys, key) && !slices.Contains(optional, key) {
			return nil, fmt.Errorf("preflight field %q is not supported", key)
		}
		if _, ok := fields[key]; ok {
			return nil, fmt.Errorf("preflight field %q is duplicated", key)
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		fields[key] = value
	}
	for _, key := range keys {
		if _, ok := fields[key]; !ok {
			return nil, errors.New("preflight object is missing fields")
		}
	}
	return fields, nil
}

func (d *decoder) str(raw json.RawMessage) (string, error) {
	var s string
	if isNull(raw) || json.Unmarshal(raw, &s) != nil {
		return "", errors.New("preflight value must be a string")
	}
	return s, nil
}

func (d *decoder) optional(raw json.RawMessage) (*string, error) {
	if isNull(raw) {
		return nil, nil
	}
	s, err := d.str(raw)
	return &s, err
}

func (d *decoder) array(raw json.RawMessage) ([]json.RawMessage, error) {
	var items []json.RawMessage
	if isNull(raw) || json.Unmarshal(raw, &items) != nil {
		return nil, errors.New("preflight value must be an array")
	}
	return items, nil
}

func (d *decoder) strs(raw json.RawMessage) ([]string, error) {
	items, err := d.array(raw)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, err := d.str(item)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

func (d *decoder) enum(raw json.RawMessage, allowed []string) (string, error) {
	s, err := d.str(raw)
	if err != nil || !slices.Contains(allowed, s) {
		return "", fmt.Errorf("preflight value %s is not supported", raw)
	}
	return s, nil
}

func (d *decoder) deployment(raw json.RawMessage) (Deployment, error) {
	f, err := d.object(raw, "id", "scope", "operations")
	if err != nil {
		return Deployment{}, err
	}
	var out Deployment
	if out.ID, err = d.str(f["id"]); err != nil {
		return Deployment{}, err
	}
	if out.Scope, err = d.str(f["scope"]); err != nil {
		return Deployment{}, err
	}
	out.Operations, err = d.operations(f["operations"], 1)
	return out, err
}

func (d *decoder) operations(raw json.RawMessage, depth int) ([]Operation, error) {
	items, err := d.array(raw)
	if err != nil {
		return nil, err
	}
	if len(items) > 0 && depth > MaxDepth {
		return nil, errors.New("preflight operations are nested too deeply")
	}
	out := make([]Operation, 0, len(items))
	for _, item := range items {
		op, err := d.operation(item, depth)
		if err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, nil
}

func (d *decoder) count1() error {
	d.count++
	if d.count > MaxOperations {
		return errors.New("preflight result has too many operations")
	}
	return nil
}

func (d *decoder) operation(raw json.RawMessage, depth int) (Operation, error) {
	if err := d.count1(); err != nil {
		return Operation{}, err
	}
	// body is optional so that a result from an engine that does not report
	// bodies still decodes; the resolver refuses to approve its writes.
	f, err := d.fields(raw, []string{"operationId", "symbolicName", "kind", "method", "type", "apiVersion", "id",
		"actionName", "extension", "dependsOn", "references", "unknown", "children"}, []string{"body"})
	if err != nil {
		return Operation{}, err
	}
	var op Operation
	if op.OperationID, err = d.str(f["operationId"]); err != nil {
		return Operation{}, err
	}
	if op.Kind, err = d.enum(f["kind"], kinds); err != nil {
		return Operation{}, err
	}
	if !isNull(f["method"]) {
		method, err := d.enum(f["method"], methods)
		if err != nil {
			return Operation{}, err
		}
		op.Method = &method
	}
	for key, target := range map[string]**string{
		"symbolicName": &op.SymbolicName, "type": &op.Type, "apiVersion": &op.APIVersion,
		"id": &op.ID, "actionName": &op.ActionName, "extension": &op.Extension,
	} {
		if *target, err = d.optional(f[key]); err != nil {
			return Operation{}, err
		}
	}
	if op.DependsOn, err = d.strs(f["dependsOn"]); err != nil {
		return Operation{}, err
	}
	references, err := d.array(f["references"])
	if err != nil {
		return Operation{}, err
	}
	for _, item := range references {
		reference, err := d.reference(item)
		if err != nil {
			return Operation{}, err
		}
		op.References = append(op.References, reference)
	}
	if !isNull(f["unknown"]) {
		d.unknowns = true
		unknown, err := d.unknown(f["unknown"])
		if err != nil {
			return Operation{}, err
		}
		op.Unknown = &unknown
	}
	if (op.ID == nil) != (op.Unknown != nil) {
		return Operation{}, errors.New("preflight operation id must be null exactly when unknown is set")
	}
	if op.Children, err = d.operations(f["children"], depth+1); err != nil {
		return Operation{}, err
	}
	if raw, ok := f["body"]; ok && !isNull(raw) {
		if op.Body, err = d.body(raw); err != nil {
			return Operation{}, err
		}
	}
	return op, nil
}

func (d *decoder) body(raw json.RawMessage) (*Body, error) {
	f, err := d.object(raw, "content", "runtimeSlots")
	if err != nil {
		return nil, err
	}
	digest, paths, runtime, err := PinSlotBody(f["content"])
	if err != nil {
		return nil, fmt.Errorf("preflight body content must be a canonicalizable JSON object with secure and runtime values masked: %w", err)
	}
	content, err := Canonical(f["content"])
	if err != nil {
		return nil, err
	}
	out := &Body{Content: content, Digest: digest, SecurePaths: paths}
	slots, err := d.array(f["runtimeSlots"])
	if err != nil {
		return nil, err
	}
	refs := 0
	for _, item := range slots {
		if err := d.count1(); err != nil {
			return nil, err
		}
		slot, err := d.runtimeSlot(item)
		if err != nil {
			return nil, err
		}
		if refs += slot.refs(); refs > model.MaxBodySlots {
			return nil, fmt.Errorf("preflight body reads more than %d runtime outputs", model.MaxBodySlots)
		}
		out.RuntimeSlots = append(out.RuntimeSlots, slot)
	}
	// Each runtime value must be exactly one slot's, and each slot must
	// name one.
	slices.SortFunc(out.RuntimeSlots, func(a, b RuntimeSlot) int { return strings.Compare(a.Path, b.Path) })
	if !slices.EqualFunc(out.RuntimeSlots, runtime, func(slot RuntimeSlot, path string) bool { return slot.Path == path }) {
		return nil, errors.New("preflight runtime slots must name exactly the body's runtime values, once each")
	}
	return out, nil
}

// runtimeSlot decodes a whole-value slot, exactly {path, source, output}, or
// a combined slot, exactly {path, parts, render}.
func (d *decoder) runtimeSlot(raw json.RawMessage) (RuntimeSlot, error) {
	sf, err := d.fields(raw, []string{"path"}, []string{"source", "output", "parts", "render"})
	if err != nil {
		return RuntimeSlot{}, err
	}
	var slot RuntimeSlot
	if slot.Path, err = d.str(sf["path"]); err != nil {
		return RuntimeSlot{}, err
	}
	if !ValidSecurePath(slot.Path) {
		return RuntimeSlot{}, errors.New("preflight runtime slot path must be a JSON Pointer")
	}
	_, source := sf["source"]
	_, output := sf["output"]
	_, parts := sf["parts"]
	_, render := sf["render"]
	switch {
	case source && output && !parts && !render:
		if slot.Source, slot.Output, err = d.slotRef(sf); err != nil {
			return RuntimeSlot{}, err
		}
		return slot, nil
	case parts && render && !source && !output:
		if slot.Render, err = d.str(sf["render"]); err != nil {
			return RuntimeSlot{}, err
		}
		if !model.ValidRender(slot.Render) {
			return RuntimeSlot{}, fmt.Errorf("preflight runtime slot render must be %q, %q or %q", model.RenderFormat, model.RenderConcat, model.RenderString)
		}
		slot.Parts, err = d.slotParts(sf["parts"], slot.Render)
		return slot, err
	default:
		return RuntimeSlot{}, errors.New("preflight runtime slot must have exactly source and output, or parts and render")
	}
}

func (d *decoder) slotRef(f map[string]json.RawMessage) (string, string, error) {
	source, err := d.str(f["source"])
	if err != nil {
		return "", "", err
	}
	output, err := d.str(f["output"])
	if err != nil {
		return "", "", err
	}
	if source == "" || !ValidSecurePath(output) {
		return "", "", errors.New("preflight runtime slot reference must have a source and a JSON Pointer output")
	}
	return source, output, nil
}

// slotParts decodes a combined slot's parts: at most model.MaxSlotParts, at
// least one reference, and no two adjacent texts, so each combined string
// has one form. A text may be empty only in render mode model.RenderConcat,
// where any text makes the slot a string. A slot in render mode
// model.RenderString has exactly one part, a reference.
func (d *decoder) slotParts(raw json.RawMessage, render string) ([]SlotPart, error) {
	items, err := d.array(raw)
	if err != nil {
		return nil, err
	}
	if len(items) > model.MaxSlotParts {
		return nil, fmt.Errorf("preflight runtime slot has more than %d parts", model.MaxSlotParts)
	}
	parts := make([]SlotPart, 0, len(items))
	for _, item := range items {
		if err := d.count1(); err != nil {
			return nil, err
		}
		f, err := d.fields(item, nil, []string{"text", "source", "output"})
		if err != nil {
			return nil, err
		}
		var part SlotPart
		if _, text := f["text"]; (text && len(f) != 1) || (!text && len(f) != 2) {
			return nil, errors.New("preflight runtime slot part must have exactly text, or source and output")
		} else if text {
			if part.Text, err = d.str(f["text"]); err != nil {
				return nil, err
			}
			if part.Text == "" && render != model.RenderConcat {
				return nil, errors.New("preflight runtime slot text part must not be empty")
			}
			if len(parts) > 0 && !parts[len(parts)-1].Ref() {
				return nil, errors.New("preflight runtime slot must not have adjacent text parts")
			}
		} else if part.Source, part.Output, err = d.slotRef(f); err != nil {
			return nil, err
		}
		parts = append(parts, part)
	}
	if !slices.ContainsFunc(parts, SlotPart.Ref) {
		return nil, errors.New("preflight runtime slot parts must read at least one output")
	}
	if render == model.RenderString && len(parts) != 1 {
		return nil, fmt.Errorf("preflight runtime slot in render mode %q must have exactly one part", model.RenderString)
	}
	return parts, nil
}

// refs returns the number of outputs slot reads.
func (slot RuntimeSlot) refs() int {
	if slot.Parts == nil {
		return 1
	}
	n := 0
	for _, part := range slot.Parts {
		if part.Ref() {
			n++
		}
	}
	return n
}

func (d *decoder) reference(raw json.RawMessage) (Reference, error) {
	if err := d.count1(); err != nil {
		return Reference{}, err
	}
	f, err := d.object(raw, "id", "symbolicName", "kind", "actionName", "path", "unknown")
	if err != nil {
		return Reference{}, err
	}
	var out Reference
	if out.Kind, err = d.enum(f["kind"], referenceKinds); err != nil {
		return Reference{}, err
	}
	for key, target := range map[string]**string{
		"id": &out.ID, "symbolicName": &out.SymbolicName, "actionName": &out.ActionName, "path": &out.Path,
	} {
		if *target, err = d.optional(f[key]); err != nil {
			return Reference{}, err
		}
	}
	if !isNull(f["unknown"]) {
		d.unknowns = true
		unknown, err := d.unknown(f["unknown"])
		if err != nil {
			return Reference{}, err
		}
		out.Unknown = &unknown
	}
	if out.Kind != ReferenceProperty {
		if out.Path != nil || out.Unknown != nil {
			return Reference{}, fmt.Errorf("preflight %s reference must have a null path and unknown", out.Kind)
		}
		return out, nil
	}
	if out.ActionName != nil || out.Path == nil || !validPath(*out.Path) {
		return Reference{}, errors.New("preflight property reference must have a valid path and no action name")
	}
	if (out.ID == nil) != (out.Unknown != nil) {
		return Reference{}, errors.New("preflight property reference id must be null exactly when unknown is set")
	}
	if out.Unknown != nil && !slices.Contains(propertyReasons, out.Unknown.Reason) {
		return Reference{}, fmt.Errorf("preflight property reference has unexpected unknown reason %q", out.Unknown.Reason)
	}
	return out, nil
}

// validPath reports whether path is a bounded body path in the engine's
// canonical form: names that can use .name never use ['name'].
func validPath(path string) bool {
	if len(path) > MaxPathBytes || !propertyPath.MatchString(path) {
		return false
	}
	for _, m := range quotedName.FindAllStringSubmatch(path, -1) {
		if simpleName.MatchString(m[1]) {
			return false
		}
	}
	return true
}

func (d *decoder) unknown(raw json.RawMessage) (Unknown, error) {
	f, err := d.object(raw, "reason", "knownScope", "detail")
	if err != nil {
		return Unknown{}, err
	}
	var out Unknown
	if out.Reason, err = d.enum(f["reason"], reasons); err != nil {
		return Unknown{}, err
	}
	if out.KnownScope, err = d.optional(f["knownScope"]); err != nil {
		return Unknown{}, err
	}
	out.Detail, err = d.optional(f["detail"])
	return out, err
}
