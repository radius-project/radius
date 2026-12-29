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

package delete

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/cli/framework"
	corerpv20250801 "github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	"github.com/radius-project/radius/pkg/sdk"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/radius-project/radius/pkg/to"
	"github.com/radius-project/radius/test/radcli"
)

const cloudTopicID = "/planes/gcp/gcp/projects/p/locations/l/providers/GCP.PubSub/Topic/jobs"

func Test_ValidateCloud(t *testing.T) {
	radcli.SharedValidateValidation(t, NewCommand, []radcli.ValidateInput{
		{
			Name:          "cloud resource with an environment",
			Input:         []string{"GCP.PubSub/Topic", "jobs", "-e", "my-env", "-a", "my-app"},
			ExpectedValid: true,
			ConfigHolder:  framework.ConfigHolder{Config: radcli.LoadConfigWithWorkspace(t)},
			ValidateCallback: func(t *testing.T, runner framework.Runner) {
				r := runner.(*Runner)
				require.Equal(t, "my-env", r.EnvironmentNameOrID)
				require.Equal(t, "my-app", r.ApplicationName)
			},
		},
	})
}

func Test_CloudScope(t *testing.T) {
	providers := &corerpv20250801.Providers{Clouds: map[string]*corerpv20250801.ProvidersCloud{
		"gcp": {Scope: to.Ptr("/planes/gcp/gcp/projects/p/locations/l")},
	}}

	scope, cloud := cloudScope(providers, "GCP.PubSub/Topic")
	require.Equal(t, "/planes/gcp/gcp/projects/p/locations/l", scope)
	require.Equal(t, "GCP", cloud)

	scope, _ = cloudScope(providers, "STACKIT.ObjectStorage/Bucket")
	require.Empty(t, scope)

	scope, _ = cloudScope(nil, "GCP.PubSub/Topic")
	require.Empty(t, scope)
}

func Test_DeleteWithOwner(t *testing.T) {
	var polled atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == cloudTopicID:
			require.Equal(t, "deploy;rg;;env", r.Header.Get(sdkclients.AWSResourceOwnerHeader))
			w.Header().Set("Azure-AsyncOperation", "http://"+r.Host+"/status")
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodGet && r.URL.Path == "/status":
			polled.Store(true)
			_, _ = w.Write([]byte(`{"status": "Succeeded"}`))
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	t.Cleanup(server.Close)
	connection, err := sdk.NewDirectConnection(server.URL)
	require.NoError(t, err)

	deleted, err := deleteWithOwner(t.Context(), connection, cloudTopicID, "deploy;rg;;env")
	require.NoError(t, err)
	require.True(t, deleted)
	require.True(t, polled.Load())

	deleted, err = deleteWithOwner(t.Context(), connection, "/planes/gcp/gcp/projects/p/locations/l/providers/GCP.PubSub/Topic/none", "deploy;rg;;env")
	require.NoError(t, err)
	require.False(t, deleted)
}
