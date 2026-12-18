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

package testutil

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
)

const (
	// AuthzExpectedModeEnv names the authorization mode a functional job installed Radius with.
	AuthzExpectedModeEnv = "AUTHZ_EXPECTED_MODE"

	// AuthzRunKnownFailuresEnv, when "true", runs enforce known failures instead of skipping
	// them, for example to check a deployment engine or UCP fix.
	AuthzRunKnownFailuresEnv = "AUTHZ_RUN_KNOWN_FAILURES"

	// AggregatedIngressPrerequisite names what enforce rejection on UCP's aggregated API listener
	// waits on: until Stack R's first internal authentication layer authenticates every aggregated
	// route, UCP serves a caller that sends neither the aggregation proxy's client certificate nor
	// a UCP token.
	AggregatedIngressPrerequisite = "until UCP authenticates every aggregated API route with the aggregation proxy certificate " +
		"or a UCP token (Stack R internal authentication), UCP serves credential-free callers on its aggregated listener. " +
		"Tracked in https://github.com/radius-project/radius/issues/14047"
)

// SkipKnownFailureInMode skips t when mode is "enforce", naming the prerequisite the test waits
// on, unless AuthzRunKnownFailuresEnv is "true".
func SkipKnownFailureInMode(t testing.TB, mode string, prerequisite string) {
	t.Helper()
	if mode == "enforce" && os.Getenv(AuthzRunKnownFailuresEnv) != "true" {
		t.Skipf("known enforce failure: %s. Set %s=true to run it", prerequisite, AuthzRunKnownFailuresEnv)
	}
}

// AuthzTLSProviderEnv names the internal TLS provider a functional job installed Radius with.
const AuthzTLSProviderEnv = "AUTHZ_TLS_PROVIDER"

// AuthzInstallMode returns the authorization mode the functional job selected in
// AUTHZ_EXPECTED_MODE. Suites that install Radius themselves install in this mode.
func AuthzInstallMode() (authz.Mode, error) {
	return authz.ParseMode(os.Getenv(AuthzExpectedModeEnv))
}

// RadiusInstallArgs returns the rad or Helm --set arguments that install the Radius images from
// registry and tag in mode. With authorization off they pin each Radius image. DryRun and enforce
// refuse participant image overrides, so they select the build through global.imageRegistry and
// global.imageTag, take the dashboard and Deployment Engine, which CI does not build, from their
// public edge images, and turn on the mode. Enforce also turns on deployment engine internal
// authentication; dryRun leaves it off until dryRun tolerates engine callbacks without an active
// execution record (#14047). A later de.image/de.tag argument overrides that Deployment Engine
// default. tlsProvider selects the internal TLS provider in those modes; empty keeps the chart
// default.
func RadiusInstallArgs(mode authz.Mode, tlsProvider, registry, tag string) []string {
	if mode == authz.ModeOff || mode == "" {
		var args []string
		for _, component := range []struct{ key, image string }{
			{"controller", "controller"},
			{"rp", "applications-rp"},
			{"dynamicrp", "dynamic-rp"},
			{"ucp", "ucpd"},
			{"bicep", "bicep"},
			{"preupgrade", "pre-upgrade"},
		} {
			args = append(args, "--set", fmt.Sprintf("%s.image=%s/%s,%s.tag=%s", component.key, registry, component.image, component.key, tag))
		}
		return args
	}
	args := []string{
		"--set", fmt.Sprintf("global.imageRegistry=%s,global.imageTag=%s", registry, tag),
		"--set", "dashboard.image=ghcr.io/radius-project/dashboard,dashboard.tag=edge",
		"--set", "de.image=ghcr.io/radius-project/deployment-engine,de.tag=edge",
	}
	if mode == authz.ModeDryRun {
		args = append(args, "--set", "global.rbac.dryRun=true")
	} else {
		args = append(args, "--set", "de.internalAuth.enabled=true", "--set", "global.rbac.enabled=true,global.rbac.dryRun=false")
	}
	if tlsProvider != "" {
		args = append(args, "--set", "global.rbac.tls.provider="+tlsProvider)
	}
	return args
}

// CheckDispatchedNotFound checks that body is the NotFound error a resource provider handler
// returns for the resource or operation id. A request that matches no route also gets a 404
// NotFound, but its error has no target, so only a request that reached the handler passes.
func CheckDispatchedNotFound(body []byte, id string) error {
	var response v1.ErrorResponse
	if err := json.Unmarshal(body, &response); err != nil || response.Error == nil {
		return fmt.Errorf("expected an ARM error body, got %q", body)
	}
	if response.Error.Code != v1.CodeNotFound || !strings.EqualFold(response.Error.Target, id) {
		return fmt.Errorf("expected NotFound for %s from its handler, got code %q, target %q: %s",
			id, response.Error.Code, response.Error.Target, response.Error.Message)
	}
	return nil
}

// RequireDispatchedNotFound fails t unless CheckDispatchedNotFound accepts body.
func RequireDispatchedNotFound(t testing.TB, body []byte, id string) {
	t.Helper()
	require.NoError(t, CheckDispatchedNotFound(body, id))
}
