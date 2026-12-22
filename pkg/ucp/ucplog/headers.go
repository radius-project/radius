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

package ucplog

import "strings"

// RedactedHeaderValue replaces the value of a header that must never be logged.
const RedactedHeaderValue = "[REDACTED]"

// redactedHeaders lists, in lowercase, the request headers whose values are
// secret. X-Radius-Execution-Attempt carries the winner-only lease proof.
var redactedHeaders = map[string]struct{}{
	"authorization":              {},
	"proxy-authorization":        {},
	"cookie":                     {},
	"x-radius-execution-attempt": {},
}

// HeaderLogValue returns the value to log for an HTTP header. It returns
// RedactedHeaderValue for a secret header, matching the name
// case-insensitively, and value otherwise.
func HeaderLogValue(name string, value []string) any {
	if _, ok := redactedHeaders[strings.ToLower(name)]; ok {
		return RedactedHeaderValue
	}
	return value
}
