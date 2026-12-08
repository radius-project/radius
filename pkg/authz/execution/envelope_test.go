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
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const canonicalHeader = "v=1;recordId=" + recordA + ";operationId=" + operation1

func TestEnvelopeHeader_RoundTrip(t *testing.T) {
	value, err := Envelope{RecordID: recordA, OperationID: operation1}.MarshalHeader()
	require.NoError(t, err)
	require.Equal(t, canonicalHeader, value)
	require.LessOrEqual(t, len(value), MaxEnvelopeHeaderBytes)

	header := http.Header{}
	header.Set(EnvelopeHeader, value)
	envelope, err := EnvelopeFromHeader(header)
	require.NoError(t, err)
	require.Equal(t, Envelope{RecordID: recordA, OperationID: operation1}, envelope)
}

func TestEnvelopeHeader_MarshalRejectsNoncanonicalIDs(t *testing.T) {
	for name, envelope := range map[string]Envelope{
		"empty":             {},
		"missing record":    {OperationID: operation1},
		"uppercase":         {RecordID: strings.ToUpper("0000000a-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), OperationID: operation1},
		"braced":            {RecordID: "{" + recordA + "}", OperationID: operation1},
		"separator smuggle": {RecordID: recordA + ";v=2", OperationID: operation1},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := envelope.MarshalHeader()
			require.ErrorIs(t, err, ErrEnvelopeMalformed)
		})
	}
}

func TestEnvelopeHeader_StrictDecode(t *testing.T) {
	record := "recordId=" + recordA
	op := "operationId=" + operation1
	cases := map[string]struct {
		value string
		want  error
	}{
		"empty":               {"", ErrEnvelopeMalformed},
		"oversize":            {canonicalHeader + ";" + strings.Repeat("x", MaxEnvelopeHeaderBytes), ErrEnvelopeTooLarge},
		"unknown version":     {"v=2;" + record + ";" + op, ErrEnvelopeUnsupportedVersion},
		"version not first":   {record + ";v=1;" + op, ErrEnvelopeMalformed},
		"missing version":     {record + ";" + op, ErrEnvelopeMalformed},
		"missing operation":   {"v=1;" + record, ErrEnvelopeMalformed},
		"unknown field":       {canonicalHeader + ";subject=alice", ErrEnvelopeMalformed},
		"duplicate field":     {"v=1;" + record + ";" + record, ErrEnvelopeMalformed},
		"duplicate operation": {"v=1;" + op + ";" + op, ErrEnvelopeMalformed},
		"oversize duplicate":  {canonicalHeader + ";" + op, ErrEnvelopeTooLarge},
		"reordered fields":    {"v=1;" + op + ";" + record, ErrEnvelopeMalformed},
		"whitespace":          {"v=1; " + record + ";" + op, ErrEnvelopeMalformed},
		"trailing separator":  {canonicalHeader + ";", ErrEnvelopeMalformed},
		"empty value":         {"v=1;recordId=;" + op, ErrEnvelopeMalformed},
		"missing equals":      {"v=1;recordId;" + op, ErrEnvelopeMalformed},
		"uppercase key":       {"v=1;RecordId=" + recordA + ";" + op, ErrEnvelopeMalformed},
		"uppercase uuid":      {"v=1;recordId=0000000A-0000-0000-0000-00000000000A;" + op, ErrEnvelopeMalformed},
		"braced uuid":         {"v=1;recordId={" + recordA + "};" + op, ErrEnvelopeMalformed},
		"json":                {`{"recordId":"` + recordA + `","operationId":"` + operation1 + `"}`, ErrEnvelopeMalformed},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseEnvelopeHeader(tc.value)
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func TestEnvelopeFromHeader_RequiresExactlyOneValue(t *testing.T) {
	_, err := EnvelopeFromHeader(http.Header{})
	require.ErrorIs(t, err, ErrEnvelopeMissing)

	_, err = EnvelopeFromHeader(nil)
	require.ErrorIs(t, err, ErrEnvelopeMissing)

	twice := http.Header{}
	twice.Add(EnvelopeHeader, canonicalHeader)
	twice.Add(EnvelopeHeader, canonicalHeader)
	_, err = EnvelopeFromHeader(twice)
	require.ErrorIs(t, err, ErrEnvelopeMalformed)

	// A noncanonical header key is not reached by Get and must not be accepted
	// as a second, hidden value either.
	raw := http.Header{"x-radius-execution-envelope": {canonicalHeader}}
	raw.Set(EnvelopeHeader, canonicalHeader)
	_, err = EnvelopeFromHeader(raw)
	require.ErrorIs(t, err, ErrEnvelopeMalformed)
}

func TestEnvelopeHeader_NameIdentity(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  string
		want bool
	}{
		{"canonical", EnvelopeHeader, true},
		{"ASCII lower", strings.ToLower(EnvelopeHeader), true},
		{"ASCII upper", strings.ToUpper(EnvelopeHeader), true},
		{"long s", "X-Radiu\u017f-Execution-Envelope", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{tc.key: {canonicalHeader}}
			envelope, err := EnvelopeFromHeader(header)
			if tc.want {
				require.NoError(t, err)
				require.Equal(t, Envelope{RecordID: recordA, OperationID: operation1}, envelope)
			} else {
				require.ErrorIs(t, err, ErrEnvelopeMissing)
			}
			RemoveEnvelopeHeader(header)
			require.Equal(t, !tc.want, len(header) == 1)
		})
	}
}
