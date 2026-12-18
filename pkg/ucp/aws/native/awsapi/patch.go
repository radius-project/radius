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

	jsonpatch "github.com/evanphx/json-patch/v5"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
)

// Patched returns the properties an update leaves the resource with: request.Current, what AWS has, with
// request.Patch applied. UCP's patch changes only what the template manages, so a handler whose AWS call replaces a
// whole value, such as a list or an object, sends what Patched returns, which keeps the values the template never set
// as AWS has them, and leaves out a value the template no longer sets. A patch that doesn't apply to Current is a
// failure AWS applied none of, and the next deploy reads AWS and computes it again. what names what AWS has in that
// failure's message, such as "the settings".
func Patched(request native.UpdateRequest, what string) (map[string]any, error) {
	// Both hold JSON values already, so they always encode.
	current, _ := json.Marshal(request.Current)
	ops, _ := json.Marshal(request.Patch)
	patch, err := jsonpatch.DecodePatch(ops)
	if err == nil {
		current, err = patch.Apply(current)
	}
	if err != nil {
		return nil, &native.Failure{Message: "UCP's update doesn't apply to " + what + " AWS has: " + err.Error() + ". Deploy again.", Outcome: native.OutcomeRejected}
	}
	out := map[string]any{}
	_ = json.Unmarshal(current, &out)
	return out, nil
}
