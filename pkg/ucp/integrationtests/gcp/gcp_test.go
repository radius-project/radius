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

// Package gcp tests UCP's GCP plane through its HTTP API, with UCP's frontend and worker running against the GCP
// fake, the way the Deployment Engine calls it.
package gcp

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/rpctest"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	ucp_gcp_frontend "github.com/radius-project/radius/pkg/ucp/frontend/gcp"
	"github.com/radius-project/radius/pkg/ucp/frontend/modules"
	"github.com/radius-project/radius/pkg/ucp/gcp/gcpfake"
	"github.com/radius-project/radius/pkg/ucp/testhost"
)

const (
	scope     = "/planes/gcp/gcp/projects/contoso-dev/locations/us-central1"
	providers = scope + "/providers/"
	owner     = "deploy;/planes/radius/local/resourceGroups/rg;;"
)

type response struct {
	status  int
	headers http.Header
	body    map[string]any
	raw     string
}

func start(t *testing.T, options gcpfake.Options) (*testhost.TestHost, *gcpfake.Fake) {
	previous := cloudresource.PollInterval
	cloudresource.PollInterval = 10 * time.Millisecond
	t.Cleanup(func() { cloudresource.PollInterval = previous })

	fake, server := gcpfake.NewServer(options)
	t.Cleanup(server.Close)
	host := testhost.Start(t, testhost.TestHostOptionFunc(func(o *ucp.Options) {
		o.Config.GCP.Endpoint = server.URL
		o.Config.GCP.StaticToken = "fake-token"
		o.Config.AWS.FingerprintKeyFile = writeFingerprintKey(t)
		o.Modules = []modules.Initializer{ucp_gcp_frontend.NewModule(o)}
	}))
	return host, fake
}

// writeFingerprintKey writes a fingerprint key, like the one the Helm chart mounts, and returns its path.
func writeFingerprintKey(t *testing.T) string {
	path := filepath.Join(t.TempDir(), "key")
	require.NoError(t, os.WriteFile(path, bytes.Repeat([]byte{1}, cloudresource.MinFingerprintKeyLength), 0o600))
	return path
}

func send(t *testing.T, host *testhost.TestHost, method string, path string, owner string, body any) response {
	t.Helper()
	var content []byte
	if body != nil {
		var err error
		content, err = json.Marshal(body)
		require.NoError(t, err)
	}
	url := path
	if strings.HasPrefix(path, "/") {
		url = host.BaseURL() + path
	}
	request, err := rpctest.NewHTTPRequestWithContent(t.Context(), method, url, content)
	require.NoError(t, err)
	if owner != "" {
		request.Header.Set(sdkclients.AWSResourceOwnerHeader, owner)
	}
	resp, err := host.Client().Do(request)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	out := response{status: resp.StatusCode, headers: resp.Header, raw: string(raw), body: map[string]any{}}
	_ = json.Unmarshal(raw, &out.body)
	return out
}

// deploy sends a PUT and, when UCP accepts it as an operation, polls the operation status until it finishes, as the
// Deployment Engine does. It returns the PUT's status, and the operation's final state or the error body.
func deploy(t *testing.T, host *testhost.TestHost, path string, owner string, body map[string]any) (int, string) {
	t.Helper()
	resp := send(t, host, http.MethodPut, path, owner, body)
	switch resp.status {
	case http.StatusOK:
		return resp.status, string(v1.ProvisioningStateSucceeded)
	case http.StatusCreated, http.StatusAccepted:
		return resp.status, wait(t, host, resp)
	default:
		return resp.status, resp.raw
	}
}

func remove(t *testing.T, host *testhost.TestHost, path string, owner string) (int, string) {
	t.Helper()
	resp := send(t, host, http.MethodDelete, path, owner, nil)
	if resp.status == http.StatusAccepted {
		return resp.status, wait(t, host, resp)
	}
	return resp.status, resp.raw
}

func wait(t *testing.T, host *testhost.TestHost, resp response) string {
	t.Helper()
	statusURL := resp.headers.Get("Azure-AsyncOperation")
	require.NotEmpty(t, statusURL)
	state := ""
	require.Eventually(t, func() bool {
		status := send(t, host, http.MethodGet, statusURL, "", nil)
		require.Equal(t, http.StatusOK, status.status, status.raw)
		state, _ = status.body["status"].(string)
		return v1.ProvisioningState(state).IsTerminal()
	}, 15*time.Second, 20*time.Millisecond)
	return state
}

func properties(resp response) map[string]any {
	p, _ := resp.body["properties"].(map[string]any)
	return p
}

func Test_GCP_Bucket(t *testing.T) {
	host, fake := start(t, gcpfake.Options{})
	path := providers + "GCP.Storage/Bucket/uploads"
	bucket := map[string]any{"properties": map[string]any{
		"name":             "contoso-uploads-7f3a",
		"location":         "us-central1",
		"labels":           map[string]any{"team": "a", "env": "dev"},
		"iamConfiguration": map[string]any{"uniformBucketLevelAccess": map[string]any{"enabled": true}},
	}}

	status, state := deploy(t, host, path, owner, bucket)
	require.Equal(t, http.StatusCreated, status)
	require.Equal(t, "Succeeded", state)
	require.Equal(t, "US-CENTRAL1", fake.Get("storage/b/contoso-uploads-7f3a")["location"])

	get := send(t, host, http.MethodGet, path, "", nil)
	require.Equal(t, http.StatusOK, get.status, get.raw)
	require.Equal(t, "uploads", get.body["name"])
	require.Equal(t, "contoso-uploads-7f3a", properties(get)["id"])

	// The same template again changes nothing, though GCP returns the location in upper case.
	calls := len(fake.Requests())
	status, _ = deploy(t, host, path, owner, bucket)
	require.Equal(t, http.StatusOK, status)
	for _, r := range fake.Requests()[calls:] {
		require.Equal(t, http.MethodGet, r.Method)
	}

	// Removing a label the last deploy set clears it in GCP.
	bucket["properties"].(map[string]any)["labels"] = map[string]any{"team": "a"}
	status, state = deploy(t, host, path, owner, bucket)
	require.Equal(t, http.StatusCreated, status)
	require.Equal(t, "Succeeded", state)
	require.Equal(t, map[string]any{"team": "a"}, fake.Get("storage/b/contoso-uploads-7f3a")["labels"])

	// A create-only change fails without calling GCP.
	changed := map[string]any{"properties": map[string]any{"name": "contoso-uploads-7f3a", "location": "europe-west1", "labels": map[string]any{"team": "a"}}}
	status, raw := deploy(t, host, path, owner, changed)
	require.Equal(t, http.StatusBadRequest, status, raw)
	require.Contains(t, raw, "location")

	status, state = remove(t, host, path, owner)
	require.Equal(t, http.StatusAccepted, status)
	require.Equal(t, "Succeeded", state)
	require.Nil(t, fake.Get("storage/b/contoso-uploads-7f3a"))
	get = send(t, host, http.MethodGet, path, "", nil)
	require.Equal(t, http.StatusNotFound, get.status)
	require.Contains(t, get.raw, sdkclients.AWSResourceNoRecordCode)

	// A second delete of the alias finds no record and changes nothing.
	status, _ = remove(t, host, path, owner)
	require.Equal(t, http.StatusNoContent, status)
}

func Test_GCP_TopicAndSubscription(t *testing.T) {
	host, fake := start(t, gcpfake.Options{ConsistencyDelay: 300 * time.Millisecond})
	topicPath := providers + "GCP.PubSub/Topic/jobs"
	subscriptionPath := providers + "GCP.PubSub/Subscription/jobs-worker"

	topic := map[string]any{"properties": map[string]any{"name": "jobs", "labels": map[string]any{"team": "a"}}}
	_, state := deploy(t, host, topicPath, owner, topic)
	require.Equal(t, "Succeeded", state)

	// The worker waited for Pub/Sub to show the topic, so a GET right after the deploy reads it, with its full name.
	get := send(t, host, http.MethodGet, topicPath, "", nil)
	require.Equal(t, http.StatusOK, get.status, get.raw)
	topicID := properties(get)["id"]
	require.Equal(t, "projects/contoso-dev/topics/jobs", topicID)
	require.Equal(t, "jobs", properties(get)["name"])

	subscription := map[string]any{"properties": map[string]any{"name": "jobs-worker", "topic": topicID, "ackDeadlineSeconds": 20}}
	_, state = deploy(t, host, subscriptionPath, owner, subscription)
	require.Equal(t, "Succeeded", state)
	require.Equal(t, float64(20), fake.Get("pubsub/projects/contoso-dev/subscriptions/jobs-worker")["ackDeadlineSeconds"])

	// The same templates again change nothing.
	status, _ := deploy(t, host, topicPath, owner, topic)
	require.Equal(t, http.StatusOK, status)
	status, _ = deploy(t, host, subscriptionPath, owner, subscription)
	require.Equal(t, http.StatusOK, status)

	// An update sends the mask in the body.
	subscription["properties"].(map[string]any)["ackDeadlineSeconds"] = 30
	subscription["properties"].(map[string]any)["labels"] = map[string]any{"tier": "1"}
	status, state = deploy(t, host, subscriptionPath, owner, subscription)
	require.Equal(t, http.StatusCreated, status)
	require.Equal(t, "Succeeded", state)
	var patch *gcpfake.Request
	for _, r := range fake.Requests() {
		if r.Method == http.MethodPatch {
			patch = &r
		}
	}
	require.NotNil(t, patch)
	require.Equal(t, "ackDeadlineSeconds,labels", patch.Body["updateMask"])
	require.Equal(t, float64(30), fake.Get("pubsub/projects/contoso-dev/subscriptions/jobs-worker")["ackDeadlineSeconds"])

	// existing: by name, by properties, and by alias.
	for _, body := range []map[string]any{
		{"name": "jobs"},
		{"properties": map[string]any{"name": "jobs"}},
		{"alias": "jobs"},
		// A Bicep existing block always sends an alias, which has no record here.
		{"alias": "jobs-ref", "properties": map[string]any{"name": "jobs"}},
	} {
		resp := send(t, host, http.MethodPost, providers+"GCP.PubSub/Topic/:get", "", body)
		require.Equal(t, http.StatusOK, resp.status, resp.raw)
		require.Equal(t, topicID, properties(resp)["id"])
	}
	resp := send(t, host, http.MethodPost, providers+"GCP.PubSub/Topic/:get", "", map[string]any{"name": "missing"})
	require.Equal(t, http.StatusNotFound, resp.status)

	// Another owner can't change or delete the alias.
	other := "deploy;/planes/radius/local/resourceGroups/other;;"
	status, raw := deploy(t, host, topicPath, other, topic)
	require.Equal(t, http.StatusConflict, status, raw)
	status, raw = remove(t, host, topicPath, other)
	require.Equal(t, http.StatusConflict, status, raw)

	// Topics are global in a project: another alias, even in another location, can't take the same topic.
	otherLocation := "/planes/gcp/gcp/projects/contoso-dev/locations/europe-west1/providers/GCP.PubSub/Topic/jobs-copy"
	status, raw = deploy(t, host, otherLocation, owner, topic)
	require.Equal(t, http.StatusConflict, status, raw)
	require.Contains(t, raw, "already managed under the alias")

	// PUT needs the owner.
	require.Equal(t, http.StatusBadRequest, send(t, host, http.MethodPut, topicPath, "", topic).status)

	_, state = remove(t, host, subscriptionPath, owner)
	require.Equal(t, "Succeeded", state)
	_, state = remove(t, host, topicPath, owner)
	require.Equal(t, "Succeeded", state)
	require.Empty(t, fake.Keys())
}

func Test_GCP_TakeOverAndRecreate(t *testing.T) {
	host, fake := start(t, gcpfake.Options{})
	path := providers + "GCP.PubSub/Topic/events"
	key := "pubsub/projects/contoso-dev/topics/events"

	// A topic made outside Radius is taken over by the deploy that names it, and keeps the labels it had.
	fake.Put(key, map[string]any{"name": "projects/contoso-dev/topics/events", "labels": map[string]any{"owner": "ops"}})
	status, state := deploy(t, host, path, owner, map[string]any{"properties": map[string]any{"name": "events"}})
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "Succeeded", state)
	require.Equal(t, map[string]any{"owner": "ops"}, fake.Get(key)["labels"])

	// A topic deleted outside Radius is created again by the next deploy.
	fake.Delete(key)
	status, state = deploy(t, host, path, owner, map[string]any{"properties": map[string]any{"name": "events"}})
	require.Equal(t, http.StatusCreated, status)
	require.Equal(t, "Succeeded", state)
	require.NotNil(t, fake.Get(key))
}

func Test_GCP_FailedCreate(t *testing.T) {
	host, fake := start(t, gcpfake.Options{})
	path := providers + "GCP.PubSub/Subscription/orphan"

	// GCP rejects a subscription to a topic that doesn't exist, so UCP keeps no record.
	status, raw := deploy(t, host, path, owner, map[string]any{"properties": map[string]any{"name": "orphan", "topic": "projects/contoso-dev/topics/none"}})
	require.Equal(t, http.StatusBadRequest, status, raw)
	require.Contains(t, raw, "Resource not found")
	get := send(t, host, http.MethodGet, path, "", nil)
	require.Equal(t, http.StatusNotFound, get.status)
	require.Contains(t, get.raw, sdkclients.AWSResourceNoRecordCode)

	// A create whose outcome GCP doesn't report keeps the record, and the next deploy finds or sends it again.
	fake.Inject(func(r *http.Request) (int, string) {
		if r.Method == http.MethodPut {
			return http.StatusServiceUnavailable, "try later"
		}
		return 0, ""
	})
	topicPath := providers + "GCP.PubSub/Topic/flaky"
	topic := map[string]any{"properties": map[string]any{"name": "flaky"}}
	status, raw = deploy(t, host, topicPath, owner, topic)
	require.Equal(t, http.StatusInternalServerError, status, raw)
	get = send(t, host, http.MethodGet, topicPath, "", nil)
	require.Equal(t, http.StatusNotFound, get.status)
	require.NotContains(t, get.raw, sdkclients.AWSResourceNoRecordCode)

	fake.Inject(nil)
	_, state := deploy(t, host, topicPath, owner, topic)
	require.Equal(t, "Succeeded", state)
	require.NotNil(t, fake.Get("pubsub/projects/contoso-dev/topics/flaky"))
}

func Test_GCP_UnsupportedType(t *testing.T) {
	host, _ := start(t, gcpfake.Options{})
	resp := send(t, host, http.MethodPut, providers+"GCP.Compute/Instance/vm", owner, map[string]any{"properties": map[string]any{"name": "vm"}})
	require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
	require.Contains(t, resp.raw, "doesn't support")
}

// Read-only and write-only paths can be nested, and the generated Pub/Sub schemas reach them through $ref
// definitions, such as bigqueryConfig/state and the input-only tags.
func Test_GCP_NestedReadOnlyAndWriteOnly(t *testing.T) {
	host, fake := start(t, gcpfake.Options{})
	_, state := deploy(t, host, providers+"GCP.PubSub/Topic/jobs", owner, map[string]any{"properties": map[string]any{
		"name": "jobs",
		"tags": map[string]any{"tagKeys/123": "tagValues/456"},
	}})
	require.Equal(t, "Succeeded", state)
	create := fake.Requests()[1]
	require.Equal(t, http.MethodPut, create.Method)
	require.NotContains(t, create.Body, "name", "the path names the topic")
	require.Equal(t, map[string]any{"tagKeys/123": "tagValues/456"}, create.Body["tags"])

	// GCP never returns tags, and the fingerprint shows they didn't change.
	status, state := deploy(t, host, providers+"GCP.PubSub/Topic/jobs", owner, map[string]any{"properties": map[string]any{
		"name": "jobs",
		"tags": map[string]any{"tagKeys/123": "tagValues/456"},
	}})
	require.Equal(t, http.StatusOK, status, state)

	// Tags can't change after create.
	status, raw := deploy(t, host, providers+"GCP.PubSub/Topic/jobs", owner, map[string]any{"properties": map[string]any{
		"name": "jobs",
		"tags": map[string]any{"tagKeys/123": "tagValues/789"},
	}})
	require.Equal(t, http.StatusBadRequest, status, raw)
	require.Contains(t, raw, "tags")

	// A nested read-only value the template sets is never sent, and doesn't count as a change.
	subscriptionPath := providers + "GCP.PubSub/Subscription/export"
	subscription := map[string]any{"properties": map[string]any{
		"name":           "export",
		"topic":          "projects/contoso-dev/topics/jobs",
		"bigqueryConfig": map[string]any{"table": "contoso-dev.events.jobs", "state": "ACTIVE"},
	}}
	_, state = deploy(t, host, subscriptionPath, owner, subscription)
	require.Equal(t, "Succeeded", state)
	key := "pubsub/projects/contoso-dev/subscriptions/export"
	require.Equal(t, map[string]any{"table": "contoso-dev.events.jobs"}, fake.Get(key)["bigqueryConfig"])

	// GCP reports the state, and a redeploy leaves it alone.
	stored := fake.Get(key)
	stored["bigqueryConfig"] = map[string]any{"table": "contoso-dev.events.jobs", "state": "PERMISSION_DENIED"}
	fake.Put(key, stored)
	status, _ = deploy(t, host, subscriptionPath, owner, subscription)
	require.Equal(t, http.StatusOK, status)
}

// GCP returns values in other forms than the template sets them, and fills in values the template never set. A
// redeploy of the same templates must still change nothing.
func Test_GCP_ServerFormsAndDefaults(t *testing.T) {
	host, fake := start(t, gcpfake.Options{})
	// customPlacementConfig.dataLocations, which GCP upper-cases and reorders, needs the generated schema to mark the
	// array unordered and transform its items (see propertypatch's Test_SchemaRules_GoogleDurationsAndItemTransforms).
	bucket := map[string]any{"properties": map[string]any{
		"name":     "dual-region",
		"location": "us",
	}}
	topic := map[string]any{"properties": map[string]any{"name": "events", "messageRetentionDuration": "600.5s"}}
	subscription := map[string]any{"properties": map[string]any{
		"name":                     "events-push",
		"topic":                    "projects/contoso-dev/topics/events",
		"messageRetentionDuration": "3600.25s",
		"expirationPolicy":         map[string]any{"ttl": "86400.1s"},
		"retryPolicy":              map[string]any{"minimumBackoff": "3.5s", "maximumBackoff": "60s"},
		"pushConfig":               map[string]any{"pushEndpoint": "https://example.com/push", "attributes": map[string]any{"team": "a"}},
	}}
	deployments := []struct {
		path string
		body map[string]any
	}{
		{providers + "GCP.Storage/Bucket/dual", bucket},
		{providers + "GCP.PubSub/Topic/events", topic},
		{providers + "GCP.PubSub/Subscription/events-push", subscription},
	}
	for _, d := range deployments {
		_, state := deploy(t, host, d.path, owner, d.body)
		require.Equal(t, "Succeeded", state, d.path)
	}

	// GCP's forms and defaults.
	stored := fake.Get("storage/b/dual-region")
	require.Equal(t, "US", stored["location"])
	require.Equal(t, "inherited", stored["iamConfiguration"].(map[string]any)["publicAccessPrevention"])
	require.Equal(t, "DEFAULT", stored["rpo"])
	require.NotNil(t, fake.Get("pubsub/projects/contoso-dev/topics/events")["messageStoragePolicy"])
	sub := fake.Get("pubsub/projects/contoso-dev/subscriptions/events-push")
	require.Equal(t, "3.500s", sub["retryPolicy"].(map[string]any)["minimumBackoff"])
	require.Equal(t, "86400.100s", sub["expirationPolicy"].(map[string]any)["ttl"])
	require.Equal(t, "v1", sub["pushConfig"].(map[string]any)["attributes"].(map[string]any)["x-goog-version"])
	require.Equal(t, float64(10), sub["ackDeadlineSeconds"])

	calls := len(fake.Requests())
	for _, d := range deployments {
		status, raw := deploy(t, host, d.path, owner, d.body)
		require.Equal(t, http.StatusOK, status, "%s: %s", d.path, raw)
	}
	for _, r := range fake.Requests()[calls:] {
		require.Equal(t, http.MethodGet, r.Method, "an unchanged redeploy only reads GCP")
	}

	// A real change to a duration is still an update.
	subscription["properties"].(map[string]any)["retryPolicy"] = map[string]any{"minimumBackoff": "4s", "maximumBackoff": "60s"}
	status, state := deploy(t, host, providers+"GCP.PubSub/Subscription/events-push", owner, subscription)
	require.Equal(t, http.StatusCreated, status)
	require.Equal(t, "Succeeded", state)
	require.Equal(t, "4s", fake.Get("pubsub/projects/contoso-dev/subscriptions/events-push")["retryPolicy"].(map[string]any)["minimumBackoff"])
}
