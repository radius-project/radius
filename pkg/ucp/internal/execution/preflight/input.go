// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package preflight

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf16"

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
	// Azure is the subscription and resource group the deployment's
	// AzureResourceManager provider configuration names, or nil when it names
	// none.
	Azure *AzureScope
	// AWS is the lowercased /planes/aws/aws/accounts/<account>/regions/<region>
	// scope the deployment's AWS provider configuration names, or empty when
	// it names none.
	AWS string
}

var (
	bodyKeys       = []string{"properties", "location", "tags"}
	propertiesKeys = []string{"mode", "parameters", "providerConfig", "template"}
	secureValue    = &node{kind: 'o', keys: []string{"$secure"}, items: []*node{{kind: 'b', value: true}}}
	runtimeValue   = &node{kind: 'o', keys: []string{"$runtime"}, items: []*node{{kind: 'b', value: true}}}
)

// ParseInput reads a deployment PUT body and computes the input digest the
// deployment engine reports for it. It accepts only inline templates and
// parameter values in incremental mode: linked templates and parameters, Key
// Vault references, complete mode and other deployment properties are
// rejected, because a preflight cannot bound the work they cause. Top-level
// location and tags are accepted and are not part of the digest.
//
// The digest must equal the inputDigest the deployment engine reports. The
// engine digests the raw body text, so strings and numbers are digested as
// written. Like the engine, ParseInput reads the request keys properties,
// mode, parameters, providerConfig and template, the template's parameters,
// each declaration's type and defaultValue and each parameter's value
// case-insensitively, digests the top-level properties under their canonical
// names, and rejects two case variants of one key. So rad's "providerconfig"
// is bound by the digest.
func ParseInput(body []byte) (Input, error) {
	root, err := parseJSON(body)
	if err != nil {
		return Input{}, err
	}
	if root.kind != 'o' {
		return Input{}, errors.New("deployment body must be an object")
	}
	if err := onlyKeys(root, bodyKeys); err != nil {
		return Input{}, err
	}
	properties, err := root.field("properties")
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
		value, err := properties.field(key)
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
	azure, err := azureScope(values["providerConfig"])
	if err != nil {
		return Input{}, err
	}
	aws, err := awsScope(values["providerConfig"])
	if err != nil {
		return Input{}, err
	}
	digest := &node{kind: 'o', keys: propertiesKeys, items: []*node{values["mode"], parameters, values["providerConfig"], template}}
	var buf bytes.Buffer
	digest.canonical(&buf)
	return Input{Digest: digestBytes(buf.Bytes()), SecureParameterNames: secure, Azure: azure, AWS: aws}, nil
}

// azureScope returns the subscription and resource group that the
// providerConfig entry of type AzureResourceManager names in value.scope, as
// the deployment engine reads it: the type is matched ignoring case, a
// missing or blank scope names none, and any other scope must be
// /subscriptions/<subscription>/resourceGroups/<group>, ignoring empty
// segments and the case of the segment names. The engine uses the first such
// entry, so more than one is rejected rather than depend on its order.
func azureScope(config *node) (*AzureScope, error) {
	scope, err := providerScope(config, "AzureResourceManager")
	if err != nil || scope == "" {
		return nil, err
	}
	segments := strings.FieldsFunc(scope, func(r rune) bool { return r == '/' })
	if len(segments) != 4 || !strings.EqualFold(segments[0], "subscriptions") || !strings.EqualFold(segments[2], "resourceGroups") ||
		strings.TrimSpace(segments[1]) == "" || strings.TrimSpace(segments[3]) == "" {
		return nil, errors.New("deployment AzureResourceManager provider scope must be /subscriptions/{subscriptionId}/resourceGroups/{resourceGroupName}")
	}
	return &AzureScope{SubscriptionID: segments[1], ResourceGroupName: segments[3]}, nil
}

// awsScope returns the lowercased UCP scope that the providerConfig entry of
// type AWS names in value.scope, read like azureScope. A scope must be
// /planes/aws/aws/accounts/<account>/regions/<region>.
func awsScope(config *node) (string, error) {
	scope, err := providerScope(config, "AWS")
	if err != nil || scope == "" {
		return "", err
	}
	segments := strings.FieldsFunc(scope, func(r rune) bool { return r == '/' })
	if len(segments) != 7 || !strings.EqualFold(segments[0], "planes") || !strings.EqualFold(segments[1], "aws") ||
		!strings.EqualFold(segments[2], "aws") || !strings.EqualFold(segments[3], "accounts") || !strings.EqualFold(segments[5], "regions") ||
		strings.TrimSpace(segments[4]) == "" || strings.TrimSpace(segments[6]) == "" {
		return "", errors.New("deployment AWS provider scope must be /planes/aws/aws/accounts/{accountId}/regions/{region}")
	}
	return strings.ToLower("/planes/aws/aws/accounts/" + segments[4] + "/regions/" + segments[6]), nil
}

// providerScope returns value.scope of the providerConfig entry whose type is
// kind, ignoring case, or "" when none names a non-blank scope. The engine
// uses the first such entry, so more than one is rejected rather than depend
// on its order.
func providerScope(config *node, kind string) (string, error) {
	if config.kind == 'z' {
		return "", nil
	}
	if config.kind != 'o' {
		return "", errors.New("deployment providerConfig must be an object")
	}
	var found *node
	for _, entry := range config.items {
		if entry.kind != 'o' {
			continue
		}
		t, err := entry.field("type")
		if err != nil {
			return "", err
		}
		if t == nil || t.kind != 's' || !strings.EqualFold(t.text, kind) {
			continue
		}
		if found != nil {
			return "", fmt.Errorf("deployment providerConfig names more than one %s provider", kind)
		}
		found = entry
	}
	if found == nil {
		return "", nil
	}
	value, err := found.field("value")
	if err != nil || value == nil || value.kind == 'z' {
		return "", err
	}
	if value.kind != 'o' {
		return "", fmt.Errorf("deployment %s provider value must be an object", kind)
	}
	scope, err := value.field("scope")
	if err != nil || scope == nil || scope.kind == 'z' {
		return "", err
	}
	if scope.kind != 's' {
		return "", fmt.Errorf("deployment %s provider scope must be a string", kind)
	}
	return strings.TrimSpace(scope.text), nil
}

// onlyKeys rejects keys that are not a case variant of an allowed key, and
// two case variants of one allowed key.
func onlyKeys(n *node, allowed []string) error {
	for _, key := range n.keys {
		if !isASCII(key) || !slices.ContainsFunc(allowed, func(a string) bool { return strings.EqualFold(a, key) }) {
			return fmt.Errorf("deployment property %q is not supported", key)
		}
	}
	for _, name := range allowed {
		if _, err := n.index(name); err != nil {
			return err
		}
	}
	return nil
}

// index returns the position of the key that equals the ASCII name ignoring
// case, or -1. Two such keys are an error, as they are for the deployment
// engine. The engine compares with .NET's OrdinalIgnoreCase, which folds some
// non-ASCII characters, such as U+017F, to ASCII letters differently from
// Go, so a non-ASCII key of the same UTF-16 length as name is also an error.
func (n *node) index(name string) (int, error) {
	found := -1
	for i, key := range n.keys {
		if !isASCII(key) {
			if len(utf16.Encode([]rune(key))) == len(name) {
				return -1, fmt.Errorf("JSON key %q is not ASCII and might be read as %q", key, name)
			}
			continue
		}
		if !strings.EqualFold(key, name) {
			continue
		}
		if found >= 0 {
			return -1, fmt.Errorf("JSON keys %q and %q differ only by case", n.keys[found], key)
		}
		found = i
	}
	return found, nil
}

// field returns the value of the key that index finds, or nil.
func (n *node) field(name string) (*node, error) {
	i, err := n.index(name)
	if err != nil || i < 0 {
		return nil, err
	}
	return n.items[i], nil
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
// parameter must have a string type, directly or through user-defined type
// references, so a secure type cannot hide behind an expression that UCP does
// not evaluate. The rest of each declaration is digested as written.
func maskTemplate(template *node) (*node, []string, error) {
	secure := []string{}
	at, err := template.index("parameters")
	if err != nil {
		return nil, nil, err
	}
	if at < 0 {
		return template, secure, nil
	}
	declared := template.items[at]
	if declared.kind != 'o' {
		return nil, nil, errors.New("template parameters must be an object")
	}
	definitions, err := template.field("definitions")
	if err != nil {
		return nil, nil, err
	}
	if definitions != nil {
		if definitions.kind != 'o' {
			return nil, nil, errors.New("template definitions must be an object")
		}
		checkDefinition := parameterNames()
		for _, name := range definitions.keys {
			if err := checkDefinition(name); err != nil {
				return nil, nil, fmt.Errorf("template definition: %w", err)
			}
		}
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
		resolved, err := resolveParameterType(name, definition, definitions)
		if err != nil {
			return nil, nil, err
		}
		typ, err := resolved.field("type")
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
		j, err := definition.index("defaultValue")
		if err != nil {
			return nil, nil, err
		}
		if j >= 0 {
			items := slices.Clone(definition.items)
			items[j] = secureValue
			masked.items[i] = &node{kind: 'o', keys: definition.keys, items: items}
		}
	}
	copied := &node{kind: 'o', keys: template.keys, items: slices.Clone(template.items)}
	copied.items[at] = masked
	return copied, secure, nil
}

const (
	definitionReferencePrefix      = "#/definitions/"
	maxParameterTypeReferenceDepth = 32
)

// resolveParameterType follows a parameter's user-defined type references
// ({"$ref":"#/definitions/<name>"}, as Bicep emits) to the declaration that
// carries its type, as the deployment engine does, so both mask the same
// values. A reference that does not resolve to exactly one definition is an
// error: guessing could miss a secure type.
func resolveParameterType(name string, declaration, definitions *node) (*node, error) {
	visited := map[string]struct{}{}
	for depth := 0; ; depth++ {
		if declaration.kind != 'o' {
			return nil, fmt.Errorf("template parameter %q must reference an object definition", name)
		}
		reference, err := declaration.field("$ref")
		if err != nil {
			return nil, err
		}
		if reference == nil {
			return declaration, nil
		}
		typ, err := declaration.field("type")
		if err != nil {
			return nil, err
		}
		invalid := fmt.Errorf("template parameter %q must reference a template definition as %q", name, definitionReferencePrefix+"<name>")
		if typ != nil || depth >= maxParameterTypeReferenceDepth || reference.kind != 's' ||
			!strings.HasPrefix(reference.text, definitionReferencePrefix) {
			return nil, invalid
		}
		target := strings.TrimPrefix(reference.text, definitionReferencePrefix)
		if target == "" || strings.Contains(target, "/") || definitions == nil {
			return nil, invalid
		}
		if _, ok := visited[target]; ok {
			return nil, invalid
		}
		visited[target] = struct{}{}
		// The engine matches definition names exactly.
		i := slices.Index(definitions.keys, target)
		if i < 0 {
			return nil, invalid
		}
		declaration = definitions.items[i]
	}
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
		if entry.kind != 'o' || len(entry.keys) != 1 {
			return nil, fmt.Errorf("deployment parameter %q must have only an inline value", name)
		}
		if j, err := entry.index("value"); err != nil || j != 0 {
			return nil, fmt.Errorf("deployment parameter %q must have only an inline value", name)
		}
		masked.items[i] = entry
		if _, ok := secureNames[strings.ToLower(name)]; ok {
			masked.items[i] = &node{kind: 'o', keys: entry.keys, items: []*node{secureValue}}
		}
	}
	return masked, nil
}
