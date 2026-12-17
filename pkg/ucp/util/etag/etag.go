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

package etag

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/radius-project/radius/pkg/hashutil"
)

// New generates a unique string based on the SHA-256 hash of the input data.
func New(data []byte) string {
	return fmt.Sprintf("%d-%s", sha256.Size, hashutil.Hex(data))
}

// NewVersion returns a storage version for a write of data. Each call mixes in
// fresh randomness, so a version is never reused across writes or resource
// incarnations even when identical content is written again. Callers must
// treat the result as opaque and compare it only with a previously read value.
func NewVersion(data []byte) string {
	var nonce [versionNonceSize]byte
	// crypto/rand.Read never returns an error and always fills the buffer.
	_, _ = rand.Read(nonce[:])
	// Hash the nonce and data incrementally so no buffer is sized from len(data).
	h := sha256.New()
	_, _ = h.Write(nonce[:])
	_, _ = h.Write(data)
	return fmt.Sprintf("%d-%s", sha256.Size, hex.EncodeToString(h.Sum(nil)))
}

const versionNonceSize = 16

// NewFromRevision takes in an int64 and returns a hexadecimal string representation of it.
func NewFromRevision(revision int64) string {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, uint64(revision))
	return hex.EncodeToString(b)
}

// ParseRevision decodes a hexadecimal string into an int64 value and returns it, or an error if the string is invalid.
func ParseRevision(etag string) (int64, error) {
	b, err := hex.DecodeString(etag)
	if err != nil {
		return 0, errors.New("etag value is invalid")
	}

	return int64(binary.LittleEndian.Uint64(b)), nil
}
