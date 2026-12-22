// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package preflight

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	model "github.com/radius-project/radius/pkg/authz/execution"
)

// The engine reports each body it will send with every secure parameter's
// value replaced by {"$secure":true}, the masking inputDigest uses, and every
// value it resolves only while it runs replaced by {"$runtime":true}. UCP
// pins the masked body's digest and the JSON Pointers (RFC 6901) of the
// sentinels, and keeps no body content.

var pointerEscaper = strings.NewReplacer("~", "~0", "/", "~1")
var pointerUnescaper = strings.NewReplacer("~1", "/", "~0", "~")

// PinBody returns the digest of a masked body the engine reported and the
// sorted paths of its secure values. A $secure key in any case that is not
// exactly {"$secure":true}, or a sentinel as the whole body, is an error, and
// so is any runtime value; see PinSlotBody.
func PinBody(content []byte) (string, []string, error) {
	digest, secure, runtime, err := PinSlotBody(content)
	if err != nil {
		return "", nil, err
	}
	if len(runtime) > 0 {
		return "", nil, errors.New("body has runtime values")
	}
	return digest, secure, nil
}

// PinSlotBody is PinBody for a body that may also have runtime values: the
// values the engine resolves only while it runs, each masked as
// {"$runtime":true}. It returns the sorted paths of the secure and of the
// runtime values. A $runtime key in any case that is not exactly
// {"$runtime":true}, or a runtime sentinel as the whole body, is an error.
func PinSlotBody(content []byte) (string, []string, []string, error) {
	n, err := parseJSON(content)
	if err != nil {
		return "", nil, nil, err
	}
	if n.kind != 'o' {
		return "", nil, nil, errors.New("body content must be a JSON object")
	}
	var secure, runtime []string
	if err := collectMarkers(n, "", &secure, &runtime, true); err != nil {
		return "", nil, nil, err
	}
	if len(secure) > model.MaxSecurePaths {
		return "", nil, nil, fmt.Errorf("body has more than %d secure values", model.MaxSecurePaths)
	}
	if len(runtime) > model.MaxBodySlots {
		return "", nil, nil, fmt.Errorf("body has more than %d runtime values", model.MaxBodySlots)
	}
	slices.Sort(secure)
	slices.Sort(runtime)
	return digestBytes(canonicalBytes(n)), secure, runtime, nil
}

// collectMarkers appends the paths of the secure and runtime sentinels in n.
func collectMarkers(n *node, path string, secure, runtime *[]string, root bool) error {
	switch n.kind {
	case 'o':
		for _, marker := range []struct {
			key   string
			paths *[]string
		}{{"$secure", secure}, {"$runtime", runtime}} {
			i, err := n.index(marker.key)
			if err != nil {
				return err
			}
			if i < 0 {
				continue
			}
			if root {
				return fmt.Errorf("body content cannot be a %s value", marker.key)
			}
			if len(n.keys) != 1 || n.keys[0] != marker.key || n.items[0].kind != 'b' || !n.items[0].value {
				return fmt.Errorf("%s value at %q must be exactly {%q:true}", marker.key, path, marker.key)
			}
			*marker.paths = append(*marker.paths, path)
			return nil
		}
		for j, key := range n.keys {
			if err := collectMarkers(n.items[j], path+"/"+pointerEscaper.Replace(key), secure, runtime, false); err != nil {
				return err
			}
		}
	case 'a':
		for j, item := range n.items {
			if err := collectMarkers(item, path+"/"+strconv.Itoa(j), secure, runtime, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// ValidSecurePath reports whether path is a non-empty JSON Pointer.
func ValidSecurePath(path string) bool {
	if !strings.HasPrefix(path, "/") {
		return false
	}
	for i := 0; i < len(path); i++ {
		if path[i] == '~' && (i+1 == len(path) || (path[i+1] != '0' && path[i+1] != '1')) {
			return false
		}
	}
	return true
}

// MaskedDigest returns the digest of body with the value at each secure path
// replaced by {"$secure":true}, for comparison with a PinBody digest. A path
// that body does not have is an error.
func MaskedDigest(body []byte, securePaths []string) (string, error) {
	return MaskedSlotDigest(body, securePaths, nil)
}

// MaskedSlotDigest is MaskedDigest that also replaces the value at each
// runtime path by {"$runtime":true}, for comparison with a PinSlotBody
// digest. A path must not repeat or lie inside another.
func MaskedSlotDigest(body []byte, securePaths, runtimePaths []string) (string, error) {
	n, err := parseJSON(body)
	if err != nil {
		return "", err
	}
	if PathsOverlap(append(slices.Clone(securePaths), runtimePaths...)) {
		return "", errors.New("masked paths repeat or overlap")
	}
	for _, set := range []struct {
		paths []string
		value *node
	}{{securePaths, secureValue}, {runtimePaths, runtimeValue}} {
		for _, path := range set.paths {
			if !ValidSecurePath(path) {
				return "", fmt.Errorf("masked path %q is invalid", path)
			}
			if n, err = maskAt(n, strings.Split(path[1:], "/"), set.value); err != nil {
				return "", fmt.Errorf("masked path %q: %w", path, err)
			}
		}
	}
	return digestBytes(canonicalBytes(n)), nil
}

// InlineSlots returns body with the runtime value at each path in values
// replaced by the JSON value values holds for it, and the slots of those
// paths removed, so the result pins those values as approved content. Each
// path must be one of body's runtime slots. The values must leave the secure
// values as they are and add no runtime values.
func InlineSlots(body Body, values map[string][]byte) (Body, error) {
	n, err := parseJSON(body.Content)
	if err != nil {
		return Body{}, err
	}
	remaining := make([]RuntimeSlot, 0, len(body.RuntimeSlots))
	for _, slot := range body.RuntimeSlots {
		raw, ok := values[slot.Path]
		if !ok {
			remaining = append(remaining, slot)
			continue
		}
		value, err := parseJSON(raw)
		if err != nil {
			return Body{}, fmt.Errorf("inlined value at %q: %w", slot.Path, err)
		}
		if n, err = maskAt(n, strings.Split(slot.Path[1:], "/"), value); err != nil {
			return Body{}, fmt.Errorf("inlined path %q: %w", slot.Path, err)
		}
	}
	if len(remaining)+len(values) != len(body.RuntimeSlots) {
		return Body{}, errors.New("inlined path is not a runtime value of the body")
	}
	content := canonicalBytes(n)
	digest, secure, runtime, err := PinSlotBody(content)
	if err != nil {
		return Body{}, err
	}
	paths := make([]string, len(remaining))
	for i, slot := range remaining {
		paths[i] = slot.Path
	}
	slices.Sort(paths)
	if !slices.Equal(secure, body.SecurePaths) || !slices.Equal(runtime, paths) {
		return Body{}, errors.New("inlined values change the body's secure or runtime values")
	}
	return Body{Content: content, Digest: digest, SecurePaths: body.SecurePaths, RuntimeSlots: remaining}, nil
}

// PathsOverlap reports whether two of paths are equal or one names a value
// inside the other.
func PathsOverlap(paths []string) bool {
	for i, a := range paths {
		for _, b := range paths[i+1:] {
			if a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/") {
				return true
			}
		}
	}
	return false
}

// CanonicalArray returns the canonical JSON of the array of items, each the
// canonical JSON of an item; see SlotValue.Items.
func CanonicalArray(items [][]byte) []byte {
	return append(append([]byte{'['}, bytes.Join(items, []byte{','})...), ']')
}

// SlotValue is a JSON value a runtime slot carries or reads. Canonical is its
// canonical JSON. Renderings holds, for each render mode of a combined slot
// (model.RenderFormat, model.RenderConcat, model.RenderString) the deployment
// engine renders the value in, the text it renders. String reports whether
// the value is a JSON string.
type SlotValue struct {
	Canonical  []byte
	Renderings map[string]string
	String     bool
	// Text is the value of a JSON string.
	Text string
	// Items holds the canonical JSON of each item of an array, in order,
	// and is nil for any other value.
	Items [][]byte
}

// SlotValues returns, for each JSON Pointer of paths, the value at it in
// document, matching keys exactly, or nil when document has no value there; a
// JSON null is a value. Renderings keep the document's object key order.
func SlotValues(document []byte, paths []string) ([]*SlotValue, error) {
	root, err := parseJSON(document)
	if err != nil {
		return nil, err
	}
	values := make([]*SlotValue, len(paths))
	for i, path := range paths {
		if !ValidSecurePath(path) {
			return nil, fmt.Errorf("value path %q is invalid", path)
		}
		n := root
		for _, segment := range strings.Split(path[1:], "/") {
			j := n.child(segment)
			if j < 0 {
				n = nil
				break
			}
			n = n.items[j]
		}
		if n == nil {
			continue
		}
		value := &SlotValue{Canonical: canonicalBytes(n), Renderings: map[string]string{}, String: n.kind == 's'}
		if value.String {
			value.Text = n.text
		}
		if n.kind == 'a' {
			value.Items = make([][]byte, len(n.items))
			for j, item := range n.items {
				value.Items[j] = canonicalBytes(item)
			}
		}
		if text, ok := n.renderFormat(); ok {
			value.Renderings[model.RenderFormat] = text
		}
		if text, ok := n.renderConcat(); ok {
			value.Renderings[model.RenderConcat] = text
		}
		if text, ok := n.renderString(); ok {
			value.Renderings[model.RenderString] = text
		}
		values[i] = value
	}
	return values, nil
}

func canonicalBytes(n *node) []byte {
	var buf bytes.Buffer
	n.canonical(&buf)
	return buf.Bytes()
}

// renderConcat returns the text concat() and string interpolation render n
// as: a string as it is, an integer in decimal and a boolean as True or
// False. Any other value has none.
func (n *node) renderConcat() (string, bool) {
	switch {
	case n.kind == 's':
		return n.text, true
	case n.kind == 'n' && !strings.Contains(n.text, "."):
		return n.text, true
	case n.kind == 'b':
		return dotnetBool(n.value), true
	}
	return "", false
}

// renderFormat returns the text format() renders n as: a string as it is,
// a number in decimal, a boolean as True or False, null as nothing, and an
// object or array as Newtonsoft.Json writes it compactly, keeping key
// order, with each double quote replaced by a single quote.
func (n *node) renderFormat() (string, bool) {
	switch n.kind {
	case 's':
		return n.text, true
	case 'n':
		return renderNumber(n.text)
	case 'b':
		return dotnetBool(n.value), true
	case 'z':
		return "", true
	}
	var buf strings.Builder
	if !n.newtonsoft(&buf) {
		return "", false
	}
	return strings.ReplaceAll(buf.String(), `"`, "'"), true
}

// renderString returns the text string() renders an object or array as: its
// compact JSON as Newtonsoft.Json writes it, keeping key order. Any other
// value has none, so a slot that reads one is denied.
func (n *node) renderString() (string, bool) {
	if n.kind != 'o' && n.kind != 'a' {
		return "", false
	}
	var buf strings.Builder
	if !n.newtonsoft(&buf) {
		return "", false
	}
	return buf.String(), true
}

func dotnetBool(v bool) string {
	if v {
		return "True"
	}
	return "False"
}

// renderNumber returns a JSON number token as Newtonsoft.Json writes the
// value it reads: an integer as it is, and any other number as the shortest
// decimal that round-trips its double, with at least one fraction digit. A
// double that needs an exponent has no rendering.
func renderNumber(text string) (string, bool) {
	if !strings.Contains(text, ".") {
		return text, true
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return "", false
	}
	out := strconv.FormatFloat(f, 'g', -1, 64)
	if strings.ContainsAny(out, "eE") {
		return "", false
	}
	if !strings.Contains(out, ".") {
		out += ".0"
	}
	return out, true
}

// newtonsoft writes n as Newtonsoft.Json writes it compactly with its default
// settings, keeping object key order. It reports false for a value it cannot
// render.
func (n *node) newtonsoft(buf *strings.Builder) bool {
	switch n.kind {
	case 'o', 'a':
		open, end := byte('['), byte(']')
		if n.kind == 'o' {
			open, end = '{', '}'
		}
		buf.WriteByte(open)
		for i, item := range n.items {
			if i > 0 {
				buf.WriteByte(',')
			}
			if n.kind == 'o' {
				newtonsoftString(buf, n.keys[i])
				buf.WriteByte(':')
			}
			if !item.newtonsoft(buf) {
				return false
			}
		}
		buf.WriteByte(end)
	case 's':
		newtonsoftString(buf, n.text)
	case 'n':
		text, ok := renderNumber(n.text)
		if !ok {
			return false
		}
		buf.WriteString(text)
	case 'b':
		buf.WriteString(strconv.FormatBool(n.value))
	default:
		buf.WriteString("null")
	}
	return true
}

// newtonsoftString writes s as a JSON string with Newtonsoft.Json's default
// escaping: quote, backslash and control characters, U+0085, U+2028 and
// U+2029 are escaped; other text, HTML characters included, is written as
// it is.
func newtonsoftString(buf *strings.Builder, s string) {
	buf.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			buf.WriteString(`\"`)
		case '\\':
			buf.WriteString(`\\`)
		case '\b':
			buf.WriteString(`\b`)
		case '\f':
			buf.WriteString(`\f`)
		case '\n':
			buf.WriteString(`\n`)
		case '\r':
			buf.WriteString(`\r`)
		case '\t':
			buf.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x85 || r == 0x2028 || r == 0x2029 {
				fmt.Fprintf(buf, `\u%04x`, r)
				continue
			}
			buf.WriteRune(r)
		}
	}
	buf.WriteByte('"')
}

// child returns the index of the item at the JSON Pointer segment of an
// object or array, or -1.
func (n *node) child(segment string) int {
	switch n.kind {
	case 'o':
		return slices.Index(n.keys, pointerUnescaper.Replace(segment))
	case 'a':
		if v, err := strconv.Atoi(segment); err == nil && v >= 0 && v < len(n.items) && strconv.Itoa(v) == segment {
			return v
		}
	}
	return -1
}

// maskAt returns a copy of n with the value at segments replaced by value. It
// copies only the containers on the path.
func maskAt(n *node, segments []string, value *node) (*node, error) {
	if len(segments) == 0 {
		return value, nil
	}
	if n.kind != 'o' && n.kind != 'a' {
		return nil, errors.New("path passes through a value that is not an object or array")
	}
	i := n.child(segments[0])
	if i < 0 {
		return nil, errors.New("body has no value at the path")
	}
	child, err := maskAt(n.items[i], segments[1:], value)
	if err != nil {
		return nil, err
	}
	out := *n
	out.items = slices.Clone(n.items)
	out.items[i] = child
	return &out, nil
}
