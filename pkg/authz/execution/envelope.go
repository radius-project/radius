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

package execution

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// EnvelopeHeader carries an Envelope on a request UCP forwards to a resource
// provider. The header is never authority: a receiver must verify it against
// UCP's store and the caller's authenticated identity, for example with
// UCPRequestVerifier.VerifyRequestFromUCP. UCP removes any inbound copy before
// forwarding.
const EnvelopeHeader = "X-Radius-Execution-Envelope"

// EnvelopeWireVersion is the only accepted envelope encoding version.
const EnvelopeWireVersion = "1"

// MaxEnvelopeHeaderBytes bounds the header value a receiver will parse. The
// canonical v1 value is 98 bytes: two 36-byte UUIDs and 26 bytes of syntax.
const MaxEnvelopeHeaderBytes = 128

// MaxRoutedBodyBytes is the body limit UCP and resource providers use when
// they hash routed input, so both sides derive the hash from the same bytes.
const MaxRoutedBodyBytes int64 = 4 << 20

var (
	// ErrEnvelopeMissing means a request carried no envelope header.
	ErrEnvelopeMissing = errors.New("execution envelope header is missing")
	// ErrEnvelopeMalformed means the header is not exactly one canonical value.
	ErrEnvelopeMalformed = errors.New("execution envelope header is malformed")
	// ErrEnvelopeTooLarge means the header exceeds MaxEnvelopeHeaderBytes.
	ErrEnvelopeTooLarge = errors.New("execution envelope header is too large")
	// ErrEnvelopeUnsupportedVersion means the header names an unknown version.
	ErrEnvelopeUnsupportedVersion = errors.New("execution envelope header version is not supported")
)

const (
	envelopeVersionField   = "v"
	envelopeRecordField    = "recordId"
	envelopeOperationField = "operationId"
)

// MarshalHeader returns the canonical v1 value:
// "v=1;recordId=<uuid>;operationId=<uuid>", with both IDs canonical lowercase
// UUIDs. It rejects any other ID so the value always parses back unchanged.
func (e Envelope) MarshalHeader() (string, error) {
	if !canonicalUUID(e.RecordID) || !canonicalUUID(e.OperationID) {
		return "", fmt.Errorf("%w: identifiers must be canonical lowercase UUIDs", ErrEnvelopeMalformed)
	}
	return envelopeVersionField + "=" + EnvelopeWireVersion + ";" +
		envelopeRecordField + "=" + e.RecordID + ";" +
		envelopeOperationField + "=" + e.OperationID, nil
}

// ParseEnvelopeHeader decodes one header value strictly. It checks the size,
// then requires "v" as the first field and rejects any version other than
// EnvelopeWireVersion. It then rejects unknown, duplicate, missing, empty or
// reordered fields, whitespace and noncanonical UUIDs.
func ParseEnvelopeHeader(value string) (Envelope, error) {
	if len(value) > MaxEnvelopeHeaderBytes {
		return Envelope{}, ErrEnvelopeTooLarge
	}
	fields := strings.Split(value, ";")
	version, ok := strings.CutPrefix(fields[0], envelopeVersionField+"=")
	if !ok {
		return Envelope{}, fmt.Errorf("%w: the version field must come first", ErrEnvelopeMalformed)
	}
	if version != EnvelopeWireVersion {
		return Envelope{}, ErrEnvelopeUnsupportedVersion
	}

	values := map[string]string{}
	for _, field := range fields[1:] {
		key, val, ok := strings.Cut(field, "=")
		if !ok || val == "" {
			return Envelope{}, fmt.Errorf("%w: every field must be a nonempty key=value", ErrEnvelopeMalformed)
		}
		if key != envelopeRecordField && key != envelopeOperationField {
			return Envelope{}, fmt.Errorf("%w: unknown field", ErrEnvelopeMalformed)
		}
		if _, dup := values[key]; dup {
			return Envelope{}, fmt.Errorf("%w: duplicate field", ErrEnvelopeMalformed)
		}
		values[key] = val
	}
	envelope := Envelope{RecordID: values[envelopeRecordField], OperationID: values[envelopeOperationField]}
	// Re-encoding rejects missing fields, noncanonical IDs and any field order
	// or spelling other than the single canonical form.
	canonical, err := envelope.MarshalHeader()
	if err != nil {
		return Envelope{}, err
	}
	if canonical != value {
		return Envelope{}, fmt.Errorf("%w: value is not in canonical form", ErrEnvelopeMalformed)
	}
	return envelope, nil
}

// EnvelopeFromHeader requires exactly one EnvelopeHeader value across every
// spelling of the header name, then decodes it with ParseEnvelopeHeader.
func EnvelopeFromHeader(header http.Header) (Envelope, error) {
	var values []string
	for key, vals := range header {
		if SameID(key, EnvelopeHeader) {
			values = append(values, vals...)
		}
	}
	switch len(values) {
	case 0:
		return Envelope{}, ErrEnvelopeMissing
	case 1:
		return ParseEnvelopeHeader(values[0])
	default:
		return Envelope{}, fmt.Errorf("%w: header must appear exactly once", ErrEnvelopeMalformed)
	}
}

// RemoveEnvelopeHeader deletes every value of EnvelopeHeader under any
// spelling of the header name.
func RemoveEnvelopeHeader(header http.Header) {
	for key := range header {
		if SameID(key, EnvelopeHeader) {
			delete(header, key)
		}
	}
}
