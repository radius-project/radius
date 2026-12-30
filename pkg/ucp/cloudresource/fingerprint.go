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

package cloudresource

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/radius-project/radius/pkg/ucp/cloudresource/propertypatch"
)

const (
	// MinFingerprintKeyLength is the shortest HMAC key accepted, in bytes.
	MinFingerprintKeyLength = 32

	// fingerprintDomain is the first input of every fingerprint. It keeps these fingerprints apart from any other use
	// of the key, including AWS's (pkg/ucp/aws/fingerprintkey.go uses its own domain with the same key), and names the
	// version of the encoding.
	fingerprintDomain = "radius-cloud-write-only-fingerprint/v1"
)

// FingerprintKey is the HMAC key UCP uses to fingerprint write-only property values, so a redeploy can tell whether a
// value changed without storing it. It follows pkg/ucp/aws.FingerprintKey, with its own domain, and the key is never
// written to the data store.
type FingerprintKey struct {
	key []byte
	id  string
}

// NewFingerprintKey creates a FingerprintKey from a key of at least MinFingerprintKeyLength bytes.
func NewFingerprintKey(key []byte) (*FingerprintKey, error) {
	if len(key) < MinFingerprintKeyLength {
		return nil, fmt.Errorf("the fingerprint key is %d bytes; it must be at least %d bytes", len(key), MinFingerprintKeyLength)
	}
	sum := sha256.Sum256(append([]byte(fingerprintDomain+"\x00"), key...))
	return &FingerprintKey{key: slices.Clone(key), id: hex.EncodeToString(sum[:])[:12]}, nil
}

// LoadFingerprintKey reads the key from path.
func LoadFingerprintKey(path string) (*FingerprintKey, error) {
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read the fingerprint key from %s: %w", path, err)
	}
	return NewFingerprintKey(key)
}

// ID returns an identifier for the key that does not reveal it.
func (k *FingerprintKey) ID() string {
	return k.id
}

// Fingerprint returns the HMAC-SHA-256 of a write-only property value, base64-encoded, bound to the resource and to the
// property path. The value is encoded as JSON, which sorts object keys, and each input is prefixed with its length.
func (k *FingerprintKey) Fingerprint(resourceID string, path string, value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("failed to encode the value of %s for its fingerprint: %w", path, err)
	}
	mac := hmac.New(sha256.New, k.key)
	for _, input := range [][]byte{[]byte(fingerprintDomain), []byte(strings.ToLower(resourceID)), []byte(path), encoded} {
		mac.Write(binary.BigEndian.AppendUint64(nil, uint64(len(input))))
		mac.Write(input)
	}
	return base64.RawStdEncoding.EncodeToString(mac.Sum(nil)), nil
}

// fingerprintsOf returns the fingerprints of the write-only values properties set, or nil when they set none. A
// write-only path inside array items, such as users/*/password, is covered by a fingerprint of its top-level property.
func fingerprintsOf(key *FingerprintKey, resourceID string, schema *Schema, properties map[string]any) (*Fingerprints, error) {
	paths := writeOnlyRoots(schema)
	if len(paths) == 0 {
		return nil, nil
	}
	digests := map[string]string{}
	for _, path := range paths {
		value, ok := valueAt(properties, propertypatch.PathSegments(path))
		if !ok {
			continue
		}
		if key == nil {
			return nil, fmt.Errorf("the template sets the write-only property %s, and UCP has no fingerprint key to compare it with the last deploy", path)
		}
		digest, err := key.Fingerprint(resourceID, path, value)
		if err != nil {
			return nil, err
		}
		digests[path] = digest
	}
	for _, path := range schema.setAtCreatePaths() {
		values := valuesAt(properties, propertypatch.PathSegments(path))
		if len(values) == 0 || key == nil {
			continue
		}
		digest, err := key.Fingerprint(resourceID, path, values)
		if err != nil {
			return nil, err
		}
		digests[path] = digest
	}
	if len(digests) == 0 {
		return nil, nil
	}
	return &Fingerprints{KeyID: key.ID(), Digests: digests}, nil
}

// writeOnlyRoots returns the write-only paths, each cut at its first "*" segment, without duplicates.
func writeOnlyRoots(schema *Schema) []string {
	out := []string{}
	for _, path := range schema.WriteOnlyPaths() {
		segments := propertypatch.PathSegments(path)
		if i := slices.Index(segments, "*"); i >= 0 {
			segments = segments[:i]
		}
		root := propertypatch.JoinPath(segments)
		if root != "" && !slices.Contains(out, root) {
			out = append(out, root)
		}
	}
	return out
}

// setAtCreatePaths returns the paths of values the cloud takes only when it creates the resource and never returns, such
// as disks/*/initializeParams of a VM. No update can change them.
func (s *Schema) setAtCreatePaths() []string {
	createOnly := s.CreateOnlyPaths()
	out := []string{}
	for _, path := range s.WriteOnlyPaths() {
		if slices.Contains(createOnly, path) {
			out = append(out, path)
		}
	}
	return out
}

// changedAtCreate returns the paths from setAtCreatePaths whose value isn't what the last deploy set. A value whose
// last fingerprint UCP doesn't have, such as after a failed update, counts as unchanged, because the update can't have
// changed it.
func changedAtCreate(schema *Schema, previous *Fingerprints, current *Fingerprints) []string {
	if previous == nil || current == nil || previous.KeyID != current.KeyID {
		return nil
	}
	out := []string{}
	for _, path := range schema.setAtCreatePaths() {
		if before, now := previous.Digests[path], current.Digests[path]; before != "" && now != "" && before != now {
			out = append(out, path)
		}
	}
	return out
}

// valuesAt returns the values at segments, where * is every item of a list or map in order.
func valuesAt(value any, segments []string) []any {
	if len(segments) == 0 {
		return []any{value}
	}
	out := []any{}
	switch v := value.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			if segments[0] == "*" || segments[0] == key {
				out = append(out, valuesAt(v[key], segments[1:])...)
			}
		}
	case []any:
		if segments[0] == "*" {
			for _, item := range v {
				out = append(out, valuesAt(item, segments[1:])...)
			}
		}
	}
	return out
}

// unchangedWriteOnly returns the write-only paths whose value the last deploy set to the same value: both
// fingerprints have the same key and digest. The cloud never returns write-only values, so UCP leaves these out of an
// update.
func unchangedWriteOnly(previous *Fingerprints, current *Fingerprints) []string {
	if previous == nil || current == nil || previous.KeyID != current.KeyID {
		return nil
	}
	out := []string{}
	for path, digest := range current.Digests {
		if previous.Digests[path] == digest {
			out = append(out, path)
		}
	}
	return out
}
