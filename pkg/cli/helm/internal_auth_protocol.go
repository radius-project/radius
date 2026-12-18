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

package helm

import (
	"fmt"

	"github.com/radius-project/radius/pkg/authz"
	chart "helm.sh/helm/v4/pkg/chart/v2"
)

const (
	// internalAuthProtocolAnnotation declares in Chart.yaml that the chart's own images implement the
	// internal authentication protocol. Components do not report capability at runtime.
	internalAuthProtocolAnnotation = "radius.io/internal-auth-protocol"
	internalAuthProtocolVersion    = "1"
)

// internalAuthParticipants are the chart components that carry internal authentication credentials.
// The chart template radius.internalAuth.protocolImages applies the same list.
var internalAuthParticipants = []string{"ucp", "rp", "dynamicrp", "controller"}

// checkInternalAuthProtocol refuses an action that would run components without the internal
// authentication protocol while authorization is, or becomes, dryRun or enforce. An action from
// Off to Off is never checked. values are the effective values of the selected chart. It reports
// whether the deployment engine image is overridden, a pairing the chart cannot verify.
func checkInternalAuthProtocol(deployed, target authz.Mode, selected *chart.Chart, values map[string]any) (bool, error) {
	if deployed == authz.ModeOff && target == authz.ModeOff {
		return false, nil
	}
	if selected == nil || selected.Metadata == nil || selected.Metadata.Annotations[internalAuthProtocolAnnotation] != internalAuthProtocolVersion {
		return false, fmt.Errorf("selected Radius chart does not declare internal authentication protocol v%s, which authorization mode %s (deployed %s) requires for every component; use a chart that declares it or keep authorization off", internalAuthProtocolVersion, target, deployed)
	}
	for _, key := range internalAuthParticipants {
		if imageOverridden(selected.Values, values, key) {
			return false, fmt.Errorf("%s.image/%s.tag override the chart's internal authentication protocol v%s images, which authorization mode %s (deployed %s) requires; remove them and use global.imageRegistry/global.imageTag to select this chart's images from another registry", key, key, internalAuthProtocolVersion, target, deployed)
		}
	}
	return target != authz.ModeOff && imageOverridden(selected.Values, values, "de"), nil
}

func imageOverridden(defaults, values map[string]any, key string) bool {
	for _, field := range []string{"image", "tag"} {
		if valueText(nestedValue(values, key, field)) != valueText(nestedValue(defaults, key, field)) {
			return true
		}
	}
	return false
}

// valueText compares --set scalars, which Helm may parse as numbers, by their rendered text.
func valueText(value any) string {
	if value == nil {
		return ""
	}
	return fmt.Sprint(value)
}
