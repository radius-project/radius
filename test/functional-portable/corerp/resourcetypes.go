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

package corerp

import (
	"io"
	"maps"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/cli/manifest"
	"github.com/radius-project/radius/test/rp"
	"github.com/radius-project/radius/test/testutil"
)

// engineResourceTypes are registered by the built-in manifests but served by the deployment
// engine, not by Applications RP or Dynamic RP.
var engineResourceTypes = []string{"Microsoft.Resources/deployments"}

// builtInResourceTypes maps each user resource type that the built-in manifests register at
// install to its API version. The images copy these manifests into UCP (build/docker.mk
// MANIFEST_DIR), so a type added there is covered here without a table to update.
func builtInResourceTypes(t *testing.T) map[string]string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	dir := filepath.Join(filepath.Dir(file), "..", "..", "..", "deploy", "manifest", "built-in-providers", "self-hosted")
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	require.NoError(t, err)
	require.NotEmpty(t, files, "no built-in manifests in %s", dir)

	types := map[string]string{}
	for _, file := range files {
		provider, err := manifest.ReadFile(file)
		require.NoError(t, err)
		for name, resourceType := range provider.Types {
			fullName := provider.Namespace + "/" + name
			if slices.Contains(engineResourceTypes, fullName) {
				continue
			}
			versions := slices.Sorted(maps.Keys(resourceType.APIVersions))
			require.NotEmptyf(t, versions, "%s in %s has no API version", fullName, file)
			version := versions[len(versions)-1]
			if resourceType.DefaultAPIVersion != nil {
				version = *resourceType.DefaultAPIVersion
			}
			types[fullName] = version
		}
	}
	return types
}

// testResourceTypes lists each built-in user resource type, which also shows it is registered,
// and reads a missing resource of each through UCP, as rad does. These calls do not use the
// deployment engine, so they also run in enforce.
func testResourceTypes(t *testing.T) {
	options := rp.NewRPTestOptions(t)
	resourceTypes := builtInResourceTypes(t)

	scope := "/" + strings.Trim(options.Workspace.Scope, "/")
	endpoint := strings.TrimRight(options.Connection.Endpoint(), "/")
	call := func(t *testing.T, path, apiVersion string) (int, []byte) {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint+path+"?api-version="+apiVersion, nil)
		require.NoError(t, err)
		response, err := options.Connection.Client().Do(request)
		require.NoError(t, err)
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		return response.StatusCode, body
	}

	for _, name := range slices.Sorted(maps.Keys(resourceTypes)) {
		apiVersion := resourceTypes[name]
		t.Run(name, func(t *testing.T) {
			collection := scope + "/providers/" + name
			status, body := call(t, collection, apiVersion)
			require.Equalf(t, http.StatusOK, status, "LIST %s: %s", name, body)

			// A missing route is also NotFound, so check that the provider's handler answered.
			missing := collection + "/missing-" + uuid.NewString()
			status, body = call(t, missing, apiVersion)
			require.Equalf(t, http.StatusNotFound, status, "GET of a missing %s: %s", name, body)
			testutil.RequireDispatchedNotFound(t, body, missing)
		})
	}
}
