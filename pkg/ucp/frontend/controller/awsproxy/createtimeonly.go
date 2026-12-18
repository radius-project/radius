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

package awsproxy

import (
	"fmt"
	"slices"
	"strings"

	"github.com/wI2L/jsondiff"

	armrpc_rest "github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
)

// createTimeOnly are write-only properties that AWS takes only when it creates the resource, although the type's
// CloudFormation schema doesn't mark them create-only. Their descriptions say so. when, if set, says whether the rule
// applies to a template. always is true when every resource the rule applies to was created with the property, so a
// record without its fingerprint lost it (see typeSchema.alwaysSet), unless optional, if set, says a resource with
// these properties can be created without it.
var createTimeOnly = map[string][]struct {
	path     string
	when     func(properties map[string]any) bool
	always   bool
	optional func(properties map[string]any) bool
}{
	// "For RabbitMQ, this should be one user, created when the broker is created, and changes thereafter are ignored."
	// Cloud Control rejects an update that sends Users to a RabbitMQ broker, even with the same values. ActiveMQ users
	// can change.
	"AWS::AmazonMQ::Broker": {
		{path: "Users", always: true, when: func(properties map[string]any) bool {
			engine, _ := properties["EngineType"].(string)
			return strings.EqualFold(engine, "RABBITMQ")
		}, optional: func(properties map[string]any) bool {
			// A broker that signs users in some other way than with its own users, such as OAuth 2.0
			// (config_managed), can have none.
			strategy, _ := properties["AuthenticationStrategy"].(string)
			return strategy != "" && !strings.EqualFold(strategy, "SIMPLE")
		}},
		// "This field is only used at creation-time. Changes to it subsequently are ignored."
		{path: "DataReplicationPrimaryBrokerArn"},
	},
	// "Information about code is only used in resource creation."
	"AWS::CodeCommit::Repository": {{path: "Code"}},
	// "Modification after creation will have no effect."
	"AWS::EVS::Environment": {{path: "Hosts"}, {path: "InitialVlans"}},
	// "This property cannot be changed after resource creation."
	"AWS::Transfer::Server": {{path: "CreateWithHostKey"}},
}

// addCreateTimeOnly adds to the schema's create-only properties the write-only properties of typeName that AWS takes
// only at create, for a resource with properties (see createTimeOnly). An update calls it again with the properties
// AWS has, because a template that takes a resource over can leave out what a rule reads, such as a broker's
// EngineType. Adding a rule twice changes nothing. A property either call finds optional is never always set.
func (s *typeSchema) addCreateTimeOnly(typeName string, properties map[string]any) {
	for name, rules := range createTimeOnly {
		if !strings.EqualFold(name, typeName) {
			continue
		}
		for _, rule := range rules {
			if rule.when != nil && !rule.when(properties) {
				continue
			}
			if p := "/properties/" + rule.path; !slices.Contains(s.CreateOnlyProperties, p) {
				s.CreateOnlyProperties = append(s.CreateOnlyProperties, p)
			}
			switch {
			case !rule.always:
			case rule.optional != nil && rule.optional(properties):
				s.alwaysSet = slices.DeleteFunc(s.alwaysSet, func(p string) bool { return p == rule.path })
				s.optional = append(s.optional, rule.path)
			case !slices.Contains(s.alwaysSet, rule.path) && !slices.Contains(s.optional, rule.path):
				s.alwaysSet = append(s.alwaysSet, rule.path)
			}
		}
	}
}

// markUnsent lists as unknown, in fingerprints, the fingerprints this deploy saves, the paths of the values
// withoutUnsentWriteOnly left out because the record had no usable fingerprint for them (unsent), such as after a
// take-over or a new fingerprint key. AWS still has the value it had, which may not be the template's, so a later
// deploy reads the value as unknown again instead of comparing it with the template's digest, and setting the value
// AWS has isn't rejected as a change. A create-and-delete-only type is left as it was.
func markUnsent(fingerprints *datamodel.AWSFingerprints, immutable bool, unsent []string) {
	if fingerprints == nil || immutable {
		return
	}
	for _, path := range unsent {
		if !slices.Contains(fingerprints.Unknown, path) {
			fingerprints.Unknown = append(fingerprints.Unknown, path)
		}
	}
}

// createOnlyWriteOnlyChanged returns the 400 response for a patch that sends a write-only value AWS takes only at
// create. withoutUnsentWriteOnly leaves such a value in the patch only when its fingerprint shows it changed. AWS can't
// apply it, and Cloud Control rejects some, such as the users of a RabbitMQ broker. An update that sent it would fail
// and leave the value's fingerprint unknown, so UCP fails the deploy before it calls AWS, and the record keeps the
// fingerprint of the value the resource was created with. A native handler's type is checked by createOnlyChanged.
func createOnlyWriteOnlyChanged(r *request, schema *typeSchema, patch jsondiff.Patch) armrpc_rest.Response {
	if r.handler != nil {
		return nil
	}
	changed := []string{}
	for _, op := range patch {
		if op.Type != jsondiff.OperationAdd && op.Type != jsondiff.OperationReplace {
			continue
		}
		for _, leaf := range leafPaths(op.Path, op.Value) {
			pattern, ok := schema.writeOnlyPattern(leaf)
			if ok && schema.isCreateOnly(pattern) && !slices.Contains(changed, pattern) {
				changed = append(changed, pattern)
			}
		}
	}
	if len(changed) == 0 {
		return nil
	}
	slices.Sort(changed)
	return badRequest(fmt.Sprintf("These write-only properties of the AWS resource %q can only be set when it is created, and the template changes them: %s. Set them back to the values the resource was created with, or delete the resource and deploy again.", r.id.Name(), strings.Join(changed, ", ")))
}
