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
	"time"

	model "github.com/radius-project/radius/pkg/authz/execution"
)

// Input is the part of a deployment PUT body that a preflight result binds.
type Input struct {
	// Digest is "sha256:<hex>" over the canonical JSON of
	// {mode, parameters, providerConfig, template}, with each secure
	// parameter's supplied value and template defaultValue replaced by
	// {"$secure":true}.
	Digest string
	// SecureParameterNames are the template's securestring and secureobject
	// parameters, as declared.
	SecureParameterNames []string
}

var (
	bodyKeys       = []string{"properties", "location", "tags"}
	propertiesKeys = []string{"mode", "parameters", "providerConfig", "template"}
	secureValue    = &node{kind: 'o', keys: []string{"$secure"}, items: []*node{{kind: 'b', value: true}}}
)

// ParseInput reads a deployment PUT body and computes the input digest the
// deployment engine reports for it. It accepts only inline templates and
// parameter values in incremental mode: linked templates and parameters, Key
// Vault references, complete mode and other deployment properties are
// rejected, because a preflight cannot bound the work they cause. Top-level
// location and tags are accepted and are not part of the digest.
//
// The digest must equal the inputDigest the deployment engine reports. The
// engine reads request property names case-insensitively. Provider configuration,
// including rad's "providerconfig", is hashed under the canonical providerConfig
// key; other case variants are conservatively rejected here. The parser also
// retains round-trip checks for decimals and date-shaped strings that the
// engine's earlier Newtonsoft MVC reader could change.
func ParseInput(body []byte) (Input, error) {
	root, err := parseJSON(body)
	if err != nil {
		return Input{}, err
	}
	if err := checkRoundTrip(root); err != nil {
		return Input{}, err
	}
	if root.kind != 'o' {
		return Input{}, errors.New("deployment body must be an object")
	}
	if err := onlyKeys(root, bodyKeys); err != nil {
		return Input{}, err
	}
	properties, err := root.exactField("properties")
	if err != nil {
		return Input{}, err
	}
	if properties == nil || properties.kind != 'o' {
		return Input{}, errors.New("deployment properties must be an object")
	}
	if err := onlyKeys(properties, propertiesKeys); err != nil {
		return Input{}, err
	}
	values := map[string]*node{}
	for _, key := range propertiesKeys {
		var value *node
		var err error
		if key == "providerConfig" {
			value, err = properties.field(key)
		} else {
			value, err = properties.exactField(key)
		}
		if err != nil {
			return Input{}, err
		}
		if value == nil {
			value = &node{kind: 'z'}
		}
		values[key] = value
	}
	if mode := values["mode"]; mode.kind != 's' || !model.SameID(mode.text, "Incremental") {
		return Input{}, errors.New("deployment mode must be Incremental")
	}
	template := values["template"]
	if template.kind != 'o' {
		return Input{}, errors.New("deployment template must be an inline object")
	}
	template, secure, err := maskTemplate(template)
	if err != nil {
		return Input{}, err
	}
	parameters, err := maskParameters(values["parameters"], secure)
	if err != nil {
		return Input{}, err
	}
	digest := &node{kind: 'o', keys: propertiesKeys, items: []*node{values["mode"], parameters, values["providerConfig"], template}}
	var buf bytes.Buffer
	digest.canonical(&buf)
	return Input{Digest: digestBytes(buf.Bytes()), SecureParameterNames: secure}, nil
}

// onlyKeys rejects keys outside allowed, allowing ASCII providerConfig variants.
func onlyKeys(n *node, allowed []string) error {
	for _, key := range n.keys {
		if !slices.Contains(allowed, key) &&
			!(isASCII(key) && strings.EqualFold(key, "providerConfig") && slices.Contains(allowed, "providerConfig")) {
			return fmt.Errorf("deployment property %q is not supported", key)
		}
	}
	return nil
}

// field finds an ASCII key ignoring case and rejects ambiguous spellings.
func (n *node) field(name string) (*node, error) {
	var found *node
	for i, key := range n.keys {
		if !isASCII(key) {
			return nil, fmt.Errorf("JSON key %q is not ASCII", key)
		}
		if strings.EqualFold(key, name) {
			if found != nil {
				return nil, fmt.Errorf("duplicate JSON key %q ignoring case", name)
			}
			found = n.items[i]
		}
	}
	return found, nil
}

// exactField returns the value of the key name, or nil. A key that differs
// from name only in case is an error.
func (n *node) exactField(name string) (*node, error) {
	var found *node
	for i, key := range n.keys {
		switch {
		case key == name:
			found = n.items[i]
		case model.SameID(key, name):
			return nil, fmt.Errorf("JSON key %q must be spelled %q", key, name)
		}
	}
	return found, nil
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] > 0x7f {
			return false
		}
	}
	return true
}

// parameterNames returns a function that rejects a parameter name that is
// empty, non-ASCII or a case variant of a name it accepted before. The
// deployment engine matches names with ordinal case-insensitive comparison,
// which agrees with ASCII lowercasing only for ASCII names.
func parameterNames() func(string) error {
	seen := map[string]struct{}{}
	return func(name string) error {
		if name == "" {
			return errors.New("parameter name is empty")
		}
		if !isASCII(name) {
			return fmt.Errorf("parameter name %q is not ASCII", name)
		}
		folded := strings.ToLower(name)
		if _, ok := seen[folded]; ok {
			return fmt.Errorf("duplicate parameter %q", name)
		}
		seen[folded] = struct{}{}
		return nil
	}
}

// maskTemplate returns a copy of template in which each secure parameter's
// defaultValue is replaced, and the secure parameter names. Every declared
// parameter must have a string type, so a secure type cannot hide behind an
// expression that UCP does not evaluate. The rest of each declaration is
// digested as written.
func maskTemplate(template *node) (*node, []string, error) {
	secure := []string{}
	declared, err := template.exactField("parameters")
	if err != nil {
		return nil, nil, err
	}
	if declared == nil {
		return template, secure, nil
	}
	if declared.kind != 'o' {
		return nil, nil, errors.New("template parameters must be an object")
	}
	masked := &node{kind: 'o', keys: declared.keys, items: slices.Clone(declared.items)}
	checkName := parameterNames()
	for i, name := range declared.keys {
		if err := checkName(name); err != nil {
			return nil, nil, fmt.Errorf("template %w", err)
		}
		definition := declared.items[i]
		if definition.kind != 'o' {
			return nil, nil, fmt.Errorf("template parameter %q must be an object", name)
		}
		typ, err := definition.exactField("type")
		if err != nil {
			return nil, nil, err
		}
		if typ == nil || typ.kind != 's' || !isASCII(typ.text) {
			return nil, nil, fmt.Errorf("template parameter %q must declare an ASCII string type", name)
		}
		// Both operands are ASCII, so Unicode folding cannot introduce another type.
		if !strings.EqualFold(typ.text, "securestring") && !strings.EqualFold(typ.text, "secureobject") {
			continue
		}
		secure = append(secure, name)
		if _, err := definition.exactField("defaultValue"); err != nil {
			return nil, nil, err
		}
		items := slices.Clone(definition.items)
		for j, key := range definition.keys {
			if key == "defaultValue" {
				items[j] = secureValue
			}
		}
		masked.items[i] = &node{kind: 'o', keys: definition.keys, items: items}
	}
	copied := &node{kind: 'o', keys: template.keys, items: slices.Clone(template.items)}
	for i, key := range template.keys {
		if key == "parameters" {
			copied.items[i] = masked
		}
	}
	return copied, secure, nil
}

// maskParameters returns parameters with every secure value replaced. Each
// parameter must be {"value": ...}; a Key Vault "reference" or any other key
// is rejected, because the deployment engine does not mask it.
func maskParameters(parameters *node, secure []string) (*node, error) {
	if parameters.kind == 'z' {
		return parameters, nil
	}
	if parameters.kind != 'o' {
		return nil, errors.New("deployment parameters must be an object")
	}
	secureNames := make(map[string]struct{}, len(secure))
	for _, name := range secure {
		secureNames[strings.ToLower(name)] = struct{}{}
	}
	masked := &node{kind: 'o', keys: parameters.keys, items: make([]*node, len(parameters.items))}
	checkName := parameterNames()
	for i, name := range parameters.keys {
		if err := checkName(name); err != nil {
			return nil, fmt.Errorf("deployment %w", err)
		}
		entry := parameters.items[i]
		if entry.kind != 'o' || len(entry.keys) != 1 || entry.keys[0] != "value" {
			return nil, fmt.Errorf("deployment parameter %q must have only an inline value", name)
		}
		masked.items[i] = entry
		if _, ok := secureNames[strings.ToLower(name)]; ok {
			masked.items[i] = &node{kind: 'o', keys: entry.keys, items: []*node{secureValue}}
		}
	}
	return masked, nil
}

// checkRoundTrip rejects a body that the deployment engine's preflight route
// would change before digesting it. The route reads the body with
// Newtonsoft.Json's MVC defaults and serializes it again: a number with a
// fraction becomes a double, written in shortest round-trip form, and a string
// that the reader converts to a DateTime can be written in a different form,
// one that can depend on the host's time zone.
func checkRoundTrip(n *node) error {
	switch n.kind {
	case 'o', 'a':
		for _, item := range n.items {
			if err := checkRoundTrip(item); err != nil {
				return err
			}
		}
	case 'n':
		if !strings.Contains(n.text, ".") {
			return nil
		}
		value, err := strconv.ParseFloat(n.text, 64)
		if err != nil {
			return fmt.Errorf("JSON number %q is outside the double range", n.text)
		}
		shortest := strconv.FormatFloat(value, 'f', -1, 64)
		if !strings.Contains(shortest, ".") {
			shortest += ".0"
		}
		if shortest != n.text {
			return fmt.Errorf("JSON number %q is not in shortest double form %q", n.text, shortest)
		}
	case 's':
		if readAsDate(n.text) {
			return fmt.Errorf("JSON string %q would be read as a date", n.text)
		}
	}
	return nil
}

// readAsDate reports whether Newtonsoft.Json 13.0.3's
// DateTimeUtils.TryParseDateTime, with no DateFormatString, may convert s to a
// date. It follows that method's ISO 8601 parser (DateTimeParser.Parse)
// exactly, so a string with a date-like prefix that the parser does not
// accept, such as an image tag "2026-11-30T14-30-00Z", is not a date. Any
// "/Date(...)/" string the method would try is treated as a date without
// checking its contents.
func readAsDate(s string) bool {
	if len(s) >= 9 && strings.HasPrefix(s, "/Date(") && strings.HasSuffix(s, ")/") {
		return true
	}
	// The ISO parser accepts only ASCII, so the byte length equals the
	// UTF-16 length the method checks.
	if len(s) < 19 || len(s) > 40 {
		return false
	}
	return isoDate(s)
}

// isoDate reports whether Newtonsoft.Json 13.0.3's DateTimeParser.Parse
// accepts s: "yyyy-MM-ddTHH:mm:ss", an optional fraction of 1 to 7 digits and
// an optional zone, with the parser's lenient zone grammar.
func isoDate(s string) bool {
	digits := func(i, n int) (int, bool) {
		if i+n > len(s) {
			return 0, false
		}
		v := 0
		for _, c := range []byte(s[i : i+n]) {
			if c < '0' || c > '9' {
				return 0, false
			}
			v = v*10 + int(c-'0')
		}
		return v, true
	}
	char := func(i int, c byte) bool { return i < len(s) && s[i] == c }

	year, ok := digits(0, 4)
	if !ok || year < 1 || !char(4, '-') {
		return false
	}
	month, ok := digits(5, 2)
	if !ok || month < 1 || month > 12 || !char(7, '-') {
		return false
	}
	day, ok := digits(8, 2)
	if !ok || day < 1 || day > daysIn(year, month) || !char(10, 'T') {
		return false
	}
	hour, ok := digits(11, 2)
	if !ok || hour > 24 || !char(13, ':') {
		return false
	}
	minute, ok := digits(14, 2)
	if !ok || minute >= 60 || !char(16, ':') {
		return false
	}
	second, ok := digits(17, 2)
	if !ok || second >= 60 || (hour == 24 && (minute != 0 || second != 0)) {
		return false
	}

	i := 19
	if char(i, '.') {
		const maxFractionDigits = 7
		count, nonZero := 0, false
		for i++; i < len(s) && count < maxFractionDigits; i++ {
			if s[i] < '0' || s[i] > '9' {
				break
			}
			nonZero = nonZero || s[i] != '0'
			count++
		}
		if count == 0 || (hour == 24 && nonZero) {
			return false
		}
	}

	if i < len(s) {
		if s[i] == 'Z' || s[i] == 'z' {
			i++
		} else {
			if _, ok := digits(i+1, 2); ok && i+2 < len(s) && (s[i] == '-' || s[i] == '+') {
				i += 3
			}
			if i < len(s) {
				if char(i, ':') {
					i++
				}
				if _, ok := digits(i, 2); ok {
					i += 2
				}
			}
		}
	}
	return i == len(s)
}

// daysIn returns the number of days in month of year, in the proleptic
// Gregorian calendar.
func daysIn(year, month int) int {
	return time.Date(year, time.Month(month)+1, 0, 0, 0, 0, 0, time.UTC).Day()
}
