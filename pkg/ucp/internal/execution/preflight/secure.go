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
	var buf bytes.Buffer
	n.canonical(&buf)
	return digestBytes(buf.Bytes()), secure, runtime, nil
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
	var buf bytes.Buffer
	n.canonical(&buf)
	return digestBytes(buf.Bytes()), nil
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

// ValueDigest returns the digest of the canonical JSON value at the JSON
// Pointer path in document, matching keys exactly. ok is false when document
// has no value there; a JSON null is a value.
func ValueDigest(document []byte, path string) (digest string, ok bool, err error) {
	n, err := parseJSON(document)
	if err != nil {
		return "", false, err
	}
	if !ValidSecurePath(path) {
		return "", false, fmt.Errorf("value path %q is invalid", path)
	}
	for _, segment := range strings.Split(path[1:], "/") {
		i := n.child(segment)
		if i < 0 {
			return "", false, nil
		}
		n = n.items[i]
	}
	var buf bytes.Buffer
	n.canonical(&buf)
	return digestBytes(buf.Bytes()), true, nil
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
