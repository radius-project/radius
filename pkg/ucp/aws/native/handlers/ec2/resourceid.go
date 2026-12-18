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

package ec2

import (
	"fmt"
	"regexp"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

// resourceID is a property that names an EC2 resource by its ID, such as VpcId.
type resourceID struct {
	name    string
	form    *regexp.Regexp
	example string
}

// idProperty returns the property name, whose IDs are prefix, such as vpc, a hyphen, and 8 or 17 lowercase hex digits,
// as EC2's are.
func idProperty(name string, prefix string, example string) resourceID {
	return resourceID{name: name, form: regexp.MustCompile(`^` + regexp.QuoteMeta(prefix) + `-([0-9a-f]{8}|[0-9a-f]{17})$`), example: example}
}

// checkIDs rejects a template whose properties set one of ids to a value that isn't an ID of its kind, such as "" or a
// name, before any AWS call. AWS would reject it, or for "", the SDK would leave it out of the call. A property the
// template leaves out isn't checked. typeName names the type in the message.
func checkIDs(typeName string, properties map[string]any, ids ...resourceID) error {
	for _, id := range ids {
		value, ok := properties[id.name]
		if !ok || value == nil {
			continue
		}
		s, ok := value.(string)
		switch {
		case ok && s == "":
			return awsapi.Empty(id.name, "set the ID of an existing resource, such as "+id.example)
		case !ok || !id.form.MatchString(s):
			return &native.Failure{
				Message:     fmt.Sprintf("%s of an %s must be an ID such as %s", id.name, typeName, id.example),
				ClientError: true,
				Outcome:     native.OutcomeRejected,
			}
		}
	}
	return nil
}

// requireIDs returns a rejected client failure naming the first of ids that properties don't set.
func requireIDs(typeName string, properties map[string]any, ids ...resourceID) error {
	for _, id := range ids {
		if awsapi.String(properties, id.name) == "" {
			return &native.Failure{
				Message:     fmt.Sprintf("set %s of the %s", id.name, typeName),
				ClientError: true,
				Outcome:     native.OutcomeRejected,
			}
		}
	}
	return nil
}

// readBeforeChange returns the error of a read a change makes before its first call, which changed nothing, as a
// rejected failure: a client failure for a 4xx answer, and throttled for a throttle.
func readBeforeChange(err error) error {
	return awsapi.Unapplied(err.Error(), err)
}
