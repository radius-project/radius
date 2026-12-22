// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package preflight

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// numberPattern is the number syntax the deployment engine re-serializes
// verbatim. It parses integers as Int64 and other numbers as System.Decimal
// and writes them back unchanged only in this form, so exponents are rejected.
var numberPattern = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?$`)

// maxDecimalDigits is the number of decimal digits System.Decimal always
// represents exactly. Longer numbers would be rounded by the engine.
const maxDecimalDigits = 28

// node is a parsed JSON value that keeps number tokens verbatim and rejects
// duplicate object keys, so canonical output never depends on which duplicate
// a decoder keeps.
type node struct {
	kind  byte // 'o' object, 'a' array, 's' string, 'n' number, 'b' bool, 'z' null
	text  string
	value bool
	keys  []string
	items []*node
}

func parseJSON(data []byte) (*node, error) {
	if !utf8.Valid(data) {
		return nil, errors.New("JSON is not valid UTF-8")
	}
	if err := checkSurrogates(data); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	n, err := parseValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("JSON has trailing data")
	}
	return n, nil
}

func parseValue(dec *json.Decoder) (*node, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	switch v := tok.(type) {
	case json.Delim:
		n := &node{kind: 'a'}
		var seen map[string]struct{}
		if v == '{' {
			n.kind = 'o'
			seen = map[string]struct{}{}
		}
		for dec.More() {
			if n.kind == 'o' {
				key, err := dec.Token()
				if err != nil {
					return nil, fmt.Errorf("invalid JSON: %w", err)
				}
				name, _ := key.(string)
				if _, ok := seen[name]; ok {
					return nil, fmt.Errorf("duplicate JSON key %q", name)
				}
				seen[name] = struct{}{}
				n.keys = append(n.keys, name)
			}
			child, err := parseValue(dec)
			if err != nil {
				return nil, err
			}
			n.items = append(n.items, child)
		}
		if _, err := dec.Token(); err != nil {
			return nil, fmt.Errorf("invalid JSON: %w", err)
		}
		return n, nil
	case string:
		return &node{kind: 's', text: v}, nil
	case json.Number:
		if err := checkNumber(v.String()); err != nil {
			return nil, err
		}
		return &node{kind: 'n', text: v.String()}, nil
	case bool:
		return &node{kind: 'b', value: v}, nil
	default:
		return &node{kind: 'z'}, nil
	}
}

// checkNumber rejects a number the deployment engine would not write back
// verbatim: exponents, -0, integers outside int64 and decimals with more
// digits than System.Decimal holds exactly.
func checkNumber(text string) error {
	if !numberPattern.MatchString(text) {
		return fmt.Errorf("JSON number %q is not a plain decimal", text)
	}
	digits := strings.TrimPrefix(text, "-")
	if digits != text && strings.Trim(digits, "0.") == "" {
		return fmt.Errorf("JSON number %q is negative zero", text)
	}
	whole, fraction, decimal := strings.Cut(digits, ".")
	if !decimal {
		if _, err := strconv.ParseInt(text, 10, 64); err != nil {
			return fmt.Errorf("JSON number %q is outside the int64 range", text)
		}
		return nil
	}
	if whole == "0" {
		whole = ""
	}
	if len(fraction) > maxDecimalDigits || len(whole)+len(fraction) > maxDecimalDigits {
		return fmt.Errorf("JSON number %q has more than %d digits", text, maxDecimalDigits)
	}
	return nil
}

// checkSurrogates rejects a \u escape of an unpaired UTF-16 surrogate. Go
// decodes it as U+FFFD while the deployment engine keeps the surrogate, so the
// same digest could describe different strings.
func checkSurrogates(data []byte) error {
	inString := false
	pendingHigh := false
	for i := 0; i < len(data); i++ {
		c := data[i]
		if !inString {
			inString = c == '"'
			continue
		}
		unit := -1
		switch {
		case c == '"':
			inString = false
		case c == '\\' && i+1 < len(data):
			i++
			if data[i] == 'u' && i+4 < len(data) {
				if value, err := strconv.ParseUint(string(data[i+1:i+5]), 16, 16); err == nil {
					unit = int(value)
				}
				i += 4
			}
		}
		low := unit >= 0xDC00 && unit <= 0xDFFF
		if pendingHigh != low {
			return errors.New("JSON string has an unpaired surrogate escape")
		}
		pendingHigh = unit >= 0xD800 && unit <= 0xDBFF
	}
	return nil
}

// canonical writes n with object keys recursively sorted by UTF-16 code unit
// (ordinal) order, no insignificant whitespace, number tokens as received and
// strings escaped as Newtonsoft.Json's default writer escapes them.
func (n *node) canonical(buf *bytes.Buffer) {
	switch n.kind {
	case 'o':
		order := make([]int, len(n.keys))
		for i := range order {
			order[i] = i
		}
		slices.SortFunc(order, func(a, b int) int { return ordinal(n.keys[a], n.keys[b]) })
		buf.WriteByte('{')
		for i, index := range order {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeString(buf, n.keys[index])
			buf.WriteByte(':')
			n.items[index].canonical(buf)
		}
		buf.WriteByte('}')
	case 'a':
		buf.WriteByte('[')
		for i, item := range n.items {
			if i > 0 {
				buf.WriteByte(',')
			}
			item.canonical(buf)
		}
		buf.WriteByte(']')
	case 's':
		writeString(buf, n.text)
	case 'n':
		buf.WriteString(n.text)
	case 'b':
		buf.WriteString(strconv.FormatBool(n.value))
	default:
		buf.WriteString("null")
	}
}

func ordinal(a, b string) int {
	return slices.Compare(utf16.Encode([]rune(a)), utf16.Encode([]rune(b)))
}

func writeString(buf *bytes.Buffer, s string) {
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
		case '\u0085', '\u2028', '\u2029':
			fmt.Fprintf(buf, `\u%04x`, r)
		default:
			if r < 0x20 {
				fmt.Fprintf(buf, `\u%04x`, r)
			} else {
				buf.WriteRune(r)
			}
		}
	}
	buf.WriteByte('"')
}

// Canonical returns the canonical form of the JSON value data: object keys
// recursively sorted by UTF-16 code unit order, no whitespace, number tokens
// verbatim and Newtonsoft.Json string escapes. It rejects invalid UTF-8,
// unpaired surrogate escapes, numbers the deployment engine would rewrite,
// duplicate keys and trailing data.
func Canonical(data []byte) ([]byte, error) {
	n, err := parseJSON(data)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	n.canonical(&buf)
	return buf.Bytes(), nil
}

// Digest returns "sha256:<hex>" over the canonical form of data.
func Digest(data []byte) (string, error) {
	canonical, err := Canonical(data)
	if err != nil {
		return "", err
	}
	return digestBytes(canonical), nil
}

func digestBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}
