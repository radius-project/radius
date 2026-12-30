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

package folder

import (
	"regexp"
	"slices"
	"strings"

	"github.com/radius-project/radius/pkg/plugin/rest"
	"github.com/radius-project/radius/pkg/plugin/spec"
)

var (
	// secretStart matches a field whose name starts with secret, such as secret_environment_variables or secretData.
	secretStart = regexp.MustCompile(`(?i)^secrets?([_A-Z]|$)`)

	// secretValue matches a description that starts by naming a secret value, such as "The password of the device".
	secretValue = regexp.MustCompile(`(?i)^\W*(the |a |an |optional\. |required\. )?(password|passphrase|private key|secret (value|key|data|token)|api key|access key secret)\b`)

	// notASecret matches a name that refers to a secret or describes one, rather than holding it, such as secretName,
	// passwordPolicy, or secretVersionForApiKey.
	notASecret = regexp.MustCompile(`(?i)(name|id|ids|ref|refs|reference|version|versions|manager|arn|uri|url|path|policy|config|configuration|settings|rotation|length|interval|complexity|state|enabled|required|count|type|hash|checksum|expir[a-z]*|time|at)$|secretVersion`)
)

// SecretSuspects returns the JSON pointers of the fields of a type that look like they hold a secret, by name, format,
// or description, and have no write-only rule. Radius stores the values of fields that aren't write-only, so each one
// needs a writeOnlyProperties rule, or a notSecretProperties rule from the docs. Read-only fields aren't listed: the
// template can't set them.
func SecretSuspects(s *rest.Schema) []string {
	out := []string{}
	var walk func(segments []string, depth int)
	walk = func(segments []string, depth int) {
		node := s.NodeAt(segments)
		properties, _ := node["properties"].(map[string]any)
		for _, name := range sortedKeys(properties) {
			field := append(slices.Clone(segments), name)
			pointer := "/properties/" + strings.Join(field, "/")
			if covered(pointer, s.ReadOnlyProperties) || covered(pointer, s.WriteOnlyProperties) || covered(pointer, s.NotSecretProperties) {
				continue
			}
			// An object with fields of its own, such as usernamePassword, is looked into: its fields hold the secret.
			// A map, a list, or a plain value is the secret, including a map whose spec also lists a placeholder field.
			if (!s.HasFields(field) || s.IsMap(field)) && looksSecret(name, s.NodeAt(field)) {
				out = append(out, pointer)
				continue
			}
			if depth < 8 {
				walk(field, depth+1)
			}
		}
	}
	walk(nil, 0)
	return out
}

// looksSecret reports whether a field's name, format, or description says it holds a secret.
func looksSecret(name string, node map[string]any) bool {
	description, _ := node["description"].(string)
	format, _ := node["format"].(string)
	kind, _ := node["type"].(string)
	switch {
	case format == "password":
		return true
	case spec.NamesASecret(description) || notASecret.MatchString(name) || kind == "boolean" || kind == "integer" || kind == "number":
		return false
	case spec.SecretName(name) || secretStart.MatchString(name):
		return true
	}
	return secretValue.MatchString(description)
}

// covered reports whether a rule in paths applies to pointer: the same path, or one of its parents.
func covered(pointer string, paths []string) bool {
	for _, p := range paths {
		if p == pointer || strings.HasPrefix(pointer, p+"/") {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
