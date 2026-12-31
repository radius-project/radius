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

package awsapi

import (
	"encoding/json"
	"fmt"
	"math/big"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// accountID matches an AWS account ID, which services store in a principal as the account's root ARN.
var accountID = regexp.MustCompile(`^[0-9]{12}$`)

// SamePolicy reports whether two resource policies, as JSON, mean the same in the forms services store them: with any
// whitespace and key order, a list in any order and without duplicates, a list of one value as the value, an account
// ID in a principal as the account's root ARN in the partition of the policy's resource, a boolean or number as the
// string services store it as, such as true in a Condition as "true", which the IAM policy grammar allows, and
// defaultVersion, the
// Version the service gives a policy that has none, such as 2008-10-17 for SES. With defaultVersion "", a policy with
// no Version differs from one with any. A root ARN counts only as itself, so one in another partition never matches.
// It reports false when either isn't a JSON object.
func SamePolicy(a string, b string, defaultVersion string) bool {
	ca, ok := canonicalPolicy(a, defaultVersion)
	if !ok {
		return false
	}
	cb, ok := canonicalPolicy(b, defaultVersion)
	return ok && reflect.DeepEqual(ca, cb)
}

// PolicyEquivalent returns a native.Options.Equivalent that counts the value of property, a resource policy as JSON,
// as unchanged when AWS stores it in another form that means the same, as SamePolicy says with defaultVersion. It
// compares no other property, and no value that isn't a string.
func PolicyEquivalent(property string, defaultVersion string) func(path string, template any, aws any) bool {
	return func(path string, template any, aws any) bool {
		t, tok := template.(string)
		a, aok := aws.(string)
		return path == property && tok && aok && SamePolicy(t, a, defaultVersion)
	}
}

// canonicalPolicy returns policy in one form for each meaning, as SamePolicy describes, and whether it is a JSON
// object.
func canonicalPolicy(policy string, defaultVersion string) (any, bool) {
	// UseNumber keeps a number as written, so two large integers that differ past float64's precision stay different.
	decoder := json.NewDecoder(strings.NewReader(policy))
	decoder.UseNumber()
	var doc map[string]any
	if err := decoder.Decode(&doc); err != nil || doc == nil || decoder.More() {
		return nil, false
	}
	if _, ok := doc["Version"]; !ok && defaultVersion != "" {
		doc["Version"] = defaultVersion
	}
	return canonical(doc, partitionOf(doc), false), true
}

// partitionOf returns the partition of the first resource ARN in doc's statements, such as aws-cn, or aws when it has
// none, such as a policy whose only resource is "*".
func partitionOf(doc map[string]any) string {
	statements, _ := doc["Statement"].([]any)
	if statement, ok := doc["Statement"].(map[string]any); ok {
		statements = []any{statement}
	}
	for _, s := range statements {
		statement, _ := s.(map[string]any)
		resources, _ := statement["Resource"].([]any)
		if resource, ok := statement["Resource"].(string); ok {
			resources = []any{resource}
		}
		for _, r := range resources {
			parts := strings.SplitN(fmt.Sprint(r), ":", 3)
			if len(parts) == 3 && parts[0] == "arn" && parts[1] != "" {
				return parts[1]
			}
		}
	}
	return "aws"
}

// canonical returns v in one form for each meaning. principal is true inside the AWS principals of a statement,
// where an account ID means the root ARN of the account in partition.
func canonical(v any, partition string, principal bool) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, value := range v {
			switch key {
			case "Principal", "NotPrincipal":
				if principals, ok := value.(map[string]any); ok {
					value = withAWSPrincipals(principals, partition)
				}
			}
			out[key] = canonical(value, partition, false)
		}
		return out
	case []any:
		type item struct {
			key   string
			value any
		}
		items := []item{}
		for _, value := range v {
			c := canonical(value, partition, principal)
			b, _ := json.Marshal(c)
			if !slices.ContainsFunc(items, func(i item) bool { return i.key == string(b) }) {
				items = append(items, item{key: string(b), value: c})
			}
		}
		if len(items) == 1 {
			return items[0].value
		}
		slices.SortFunc(items, func(a, b item) int { return strings.Compare(a.key, b.key) })
		out := make([]any, len(items))
		for i, item := range items {
			out[i] = item.value
		}
		return out
	case bool:
		return canonical(strconv.FormatBool(v), partition, principal)
	case json.Number:
		return canonical(numberString(v), partition, principal)
	case string:
		if principal && accountID.MatchString(v) {
			return "arn:" + partition + ":iam::" + v + ":root"
		}
		return v
	}
	return v
}

// numberString returns n as services store a number in a policy, as a string: a whole number exactly, in any size,
// such as 1e3 as "1000" and 1700000000 as "1700000000", and any other number in its shortest decimal form.
func numberString(n json.Number) string {
	r, ok := new(big.Rat).SetString(string(n))
	if !ok {
		return string(n)
	}
	if r.IsInt() {
		return r.Num().String()
	}
	f, _ := r.Float64()
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// withAWSPrincipals returns principals with its AWS principals in canonical form, for a policy in partition.
func withAWSPrincipals(principals map[string]any, partition string) map[string]any {
	out := make(map[string]any, len(principals))
	for key, value := range principals {
		if key == "AWS" {
			value = canonical(value, partition, true)
		}
		out[key] = value
	}
	return out
}
