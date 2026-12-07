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
// value replaced by {"$secure":true}, the masking inputDigest uses. UCP pins
// the masked body's digest and the JSON Pointers (RFC 6901) of the sentinels,
// and keeps no body content.

var pointerEscaper = strings.NewReplacer("~", "~0", "/", "~1")
var pointerUnescaper = strings.NewReplacer("~1", "/", "~0", "~")

// PinBody returns the digest of a masked body the engine reported and the
// sorted paths of its secure values. A $secure key in any case that is not
// exactly {"$secure":true}, or a sentinel as the whole body, is an error.
func PinBody(content []byte) (string, []string, error) {
	n, err := parseJSON(content)
	if err != nil {
		return "", nil, err
	}
	if n.kind != 'o' {
		return "", nil, errors.New("body content must be a JSON object")
	}
	var paths []string
	if err := collectSecure(n, "", &paths, true); err != nil {
		return "", nil, err
	}
	if len(paths) > model.MaxSecurePaths {
		return "", nil, fmt.Errorf("body has more than %d secure values", model.MaxSecurePaths)
	}
	slices.Sort(paths)
	var buf bytes.Buffer
	n.canonical(&buf)
	return digestBytes(buf.Bytes()), paths, nil
}

func collectSecure(n *node, path string, paths *[]string, root bool) error {
	switch n.kind {
	case 'o':
		i, err := n.index("$secure")
		if err != nil {
			return err
		}
		if i >= 0 {
			if root {
				return errors.New("body content cannot be a secure value")
			}
			if len(n.keys) != 1 || n.keys[0] != "$secure" || n.items[0].kind != 'b' || !n.items[0].value {
				return fmt.Errorf("secure value at %q must be exactly {\"$secure\":true}", path)
			}
			*paths = append(*paths, path)
			return nil
		}
		for j, key := range n.keys {
			if err := collectSecure(n.items[j], path+"/"+pointerEscaper.Replace(key), paths, false); err != nil {
				return err
			}
		}
	case 'a':
		for j, item := range n.items {
			if err := collectSecure(item, path+"/"+strconv.Itoa(j), paths, false); err != nil {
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
	n, err := parseJSON(body)
	if err != nil {
		return "", err
	}
	seen := make(map[string]bool, len(securePaths))
	for _, path := range securePaths {
		if !ValidSecurePath(path) || seen[path] {
			return "", fmt.Errorf("secure path %q is invalid or repeated", path)
		}
		seen[path] = true
		if n, err = maskAt(n, strings.Split(path[1:], "/")); err != nil {
			return "", fmt.Errorf("secure path %q: %w", path, err)
		}
	}
	var buf bytes.Buffer
	n.canonical(&buf)
	return digestBytes(buf.Bytes()), nil
}

// maskAt returns a copy of n with the value at segments replaced by the
// secure sentinel. It copies only the containers on the path.
func maskAt(n *node, segments []string) (*node, error) {
	if len(segments) == 0 {
		return secureValue, nil
	}
	i := -1
	switch n.kind {
	case 'o':
		i = slices.Index(n.keys, pointerUnescaper.Replace(segments[0]))
	case 'a':
		s := segments[0]
		if v, err := strconv.Atoi(s); err == nil && v >= 0 && v < len(n.items) && strconv.Itoa(v) == s {
			i = v
		}
	default:
		return nil, errors.New("path passes through a value that is not an object or array")
	}
	if i < 0 {
		return nil, errors.New("body has no value at the path")
	}
	child, err := maskAt(n.items[i], segments[1:])
	if err != nil {
		return nil, err
	}
	out := *n
	out.items = slices.Clone(n.items)
	out.items[i] = child
	return &out, nil
}
