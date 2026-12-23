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

package nativetest

import (
	"encoding/json"
	"strconv"
)

// QuotedScalars returns v, a policy decoded from JSON, with every boolean and number as a string, as AWS stores a
// policy: a Condition value written as true or 3600 reads back as "true" or "3600". A fake of a resource policy API
// stores a policy through it, so a handler that compares a read with the template meets AWS's form.
func QuotedScalars(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for key, value := range v {
			v[key] = QuotedScalars(value)
		}
		return v
	case []any:
		for i, value := range v {
			v[i] = QuotedScalars(value)
		}
		return v
	case bool:
		return strconv.FormatBool(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return v
}

// WithUnquotedCondition returns policy, as JSON, with a Condition on each statement whose values are an unquoted
// boolean and number, which the IAM policy grammar allows and AWS stores as strings.
func WithUnquotedCondition(policy string) string {
	var doc map[string]any
	if err := json.Unmarshal([]byte(policy), &doc); err != nil {
		return policy
	}
	statements, _ := doc["Statement"].([]any)
	if statement, ok := doc["Statement"].(map[string]any); ok {
		statements = []any{statement}
	}
	for _, s := range statements {
		if statement, ok := s.(map[string]any); ok {
			statement["Condition"] = map[string]any{
				"Bool":            map[string]any{"aws:SecureTransport": true},
				"NumericLessThan": map[string]any{"aws:MultiFactorAuthAge": 3600},
			}
		}
	}
	b, _ := json.Marshal(doc)
	return string(b)
}
