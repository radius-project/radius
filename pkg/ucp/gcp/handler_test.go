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

package gcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/gcp/schemas"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/gcp/gcpfake"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

var testScope = cloudresource.Scope{
	PlaneType: "gcp",
	PlaneName: "gcp",
	Segments:  []resources.ScopeSegment{{Type: "projects", Name: "contoso-dev"}, {Type: "locations", Name: "us-central1"}},
}

// repositorySchema is an AIP-style type whose create and delete return google.longrunning operations, like Artifact
// Registry repositories.
const repositorySchema = `{
  "typeName": "GCP.ArtifactRegistry/Repository",
  "properties": {"name": {"type": "string"}, "format": {"type": "string"}, "description": {"type": "string"}, "labels": {"type": "object"}},
  "primaryIdentifier": ["/properties/name"],
  "createOnlyProperties": ["/properties/name", "/properties/format"],
  "readOnlyProperties": ["/properties/id", "/properties/createTime", "/properties/updateTime"],
  "api": {
    "host": "artifactregistry.googleapis.com",
    "basePath": "v1",
    "resourcePath": "projects/{project}/locations/{location}/repositories/{name}",
    "collectionPath": "projects/{project}/locations/{location}/repositories",
    "fullName": true,
    "create": {"idParam": "repositoryId"},
    "operation": "longrunning",
    "listField": "repositories"
  }
}`

func setup(t *testing.T, options gcpfake.Options) (map[string]*Handler, *gcpfake.Fake) {
	fake, server := gcpfake.NewServer(options)
	t.Cleanup(server.Close)
	all, err := schemas.Load()
	require.NoError(t, err)
	repo := &schemas.Schema{}
	require.NoError(t, json.Unmarshal([]byte(repositorySchema), repo))
	require.NoError(t, repo.Validate())
	all["gcp.artifactregistry/repository"] = repo

	client := &Client{Endpoint: server.URL, Tokens: StaticToken("test-token")}
	handlers := map[string]*Handler{}
	for name, s := range all {
		handlers[name] = NewHandler(s, client, Hooks{})
	}
	return handlers, fake
}

// update computes the patch from current to desired as UCP's core does, and sends it.
func update(t *testing.T, h *Handler, identifier string, desired map[string]any) error {
	current, err := h.Read(context.Background(), testScope, identifier)
	require.NoError(t, err)
	currentJSON, _ := json.Marshal(current)
	targetJSON := map[string]any{}
	for k, v := range current {
		targetJSON[k] = v
	}
	for k, v := range desired {
		if v == nil {
			delete(targetJSON, k)
		} else {
			targetJSON[k] = v
		}
	}
	target, _ := json.Marshal(targetJSON)
	patch, err := jsondiff.CompareJSON(currentJSON, target)
	require.NoError(t, err)
	_, err = h.Update(context.Background(), cloudresource.UpdateRequest{Scope: testScope, Identifier: identifier, Current: current, Desired: desired, Patch: patch})
	return err
}

func TestBucket(t *testing.T) {
	handlers, fake := setup(t, gcpfake.Options{})
	h := handlers["gcp.storage/bucket"]
	ctx := context.Background()

	started, err := h.Create(ctx, cloudresource.CreateRequest{Scope: testScope, Identifier: "uploads-7f3a", Properties: map[string]any{
		"name":             "uploads-7f3a",
		"location":         "us-central1",
		"labels":           map[string]any{"team": "a", "env": "dev"},
		"iamConfiguration": map[string]any{"uniformBucketLevelAccess": map[string]any{"enabled": true}},
	}})
	require.NoError(t, err)
	require.Empty(t, started.Token, "Cloud Storage has no long-running operations")

	create := fake.Requests()[0]
	require.Equal(t, http.MethodPost, create.Method)
	require.Equal(t, "/storage/v1/b", create.Path)
	require.Equal(t, "contoso-dev", create.Query.Get("project"))
	require.Equal(t, "uploads-7f3a", create.Body["name"])

	progress, err := h.Progress(ctx, cloudresource.ProgressRequest{Scope: testScope, Identifier: "uploads-7f3a", Operation: cloudresource.OperationCreate})
	require.NoError(t, err)
	require.True(t, progress.Done)

	properties, err := h.Read(ctx, testScope, "uploads-7f3a")
	require.NoError(t, err)
	require.Equal(t, "US-CENTRAL1", properties["location"])
	require.Equal(t, "uploads-7f3a", properties["name"])

	_, err = h.Create(ctx, cloudresource.CreateRequest{Scope: testScope, Identifier: "uploads-7f3a", Properties: map[string]any{"name": "uploads-7f3a"}})
	var failure *cloudresource.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Conflict)
	require.Equal(t, cloudresource.OutcomeRejected, failure.Outcome)

	// Removing one label sends it as null, with no mask.
	require.NoError(t, update(t, h, "uploads-7f3a", map[string]any{"labels": map[string]any{"team": "b"}}))
	patch := fake.Requests()[len(fake.Requests())-1]
	require.Equal(t, http.MethodPatch, patch.Method)
	require.False(t, patch.Query.Has("updateMask"))
	require.Equal(t, map[string]any{"labels": map[string]any{"team": "b", "env": nil}}, patch.Body)
	require.Equal(t, map[string]any{"team": "b"}, fake.Get("storage/b/uploads-7f3a")["labels"])

	_, err = h.Delete(ctx, testScope, "uploads-7f3a")
	require.NoError(t, err)
	_, err = h.Read(ctx, testScope, "uploads-7f3a")
	require.ErrorIs(t, err, cloudresource.ErrNotFound)
	_, err = h.Delete(ctx, testScope, "uploads-7f3a")
	require.ErrorIs(t, err, cloudresource.ErrNotFound)
}

func TestTopicAndSubscription(t *testing.T) {
	handlers, fake := setup(t, gcpfake.Options{ConsistencyDelay: 200 * time.Millisecond})
	topics, subscriptions := handlers["gcp.pubsub/topic"], handlers["gcp.pubsub/subscription"]
	ctx := context.Background()
	require.Equal(t, time.Minute, topics.Options().CreateVisibility)

	_, err := topics.Create(ctx, cloudresource.CreateRequest{Scope: testScope, Identifier: "jobs", Properties: map[string]any{"name": "jobs", "labels": map[string]any{"team": "a"}}})
	require.NoError(t, err)
	create := fake.Requests()[0]
	require.Equal(t, http.MethodPut, create.Method)
	require.Equal(t, "/v1/projects/contoso-dev/topics/jobs", create.Path)

	// Pub/Sub is eventually consistent: the worker keeps polling while a read answers 404.
	_, err = topics.Progress(ctx, cloudresource.ProgressRequest{Scope: testScope, Identifier: "jobs", Operation: cloudresource.OperationCreate})
	require.ErrorIs(t, err, cloudresource.ErrNotFound)
	require.Eventually(t, func() bool {
		p, err := topics.Progress(ctx, cloudresource.ProgressRequest{Scope: testScope, Identifier: "jobs", Operation: cloudresource.OperationCreate})
		return err == nil && p.Done
	}, 5*time.Second, 50*time.Millisecond)

	properties, err := topics.Read(ctx, testScope, "jobs")
	require.NoError(t, err)
	require.Equal(t, "jobs", properties["name"])
	require.Equal(t, "projects/contoso-dev/topics/jobs", properties["id"])

	require.NoError(t, update(t, topics, "jobs", map[string]any{"labels": nil, "messageRetentionDuration": "86400s"}))
	patch := fake.Requests()[len(fake.Requests())-1]
	require.False(t, patch.Query.Has("updateMask"))
	require.Equal(t, "labels,messageRetentionDuration", patch.Body["updateMask"])
	require.Equal(t, map[string]any{"name": "projects/contoso-dev/topics/jobs", "messageRetentionDuration": "86400s"}, patch.Body["topic"])
	require.NotContains(t, fake.Get("pubsub/projects/contoso-dev/topics/jobs"), "labels")

	// A subscription takes the topic's full name, its id.
	_, err = subscriptions.Create(ctx, cloudresource.CreateRequest{Scope: testScope, Identifier: "jobs-worker", Properties: map[string]any{"name": "jobs-worker", "topic": "jobs"}})
	var failure *cloudresource.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	_, err = subscriptions.Create(ctx, cloudresource.CreateRequest{Scope: testScope, Identifier: "jobs-worker", Properties: map[string]any{"name": "jobs-worker", "topic": properties["id"], "ackDeadlineSeconds": 20}})
	require.NoError(t, err)
	require.Equal(t, float64(20), fake.Get("pubsub/projects/contoso-dev/subscriptions/jobs-worker")["ackDeadlineSeconds"])

	_, err = subscriptions.Delete(ctx, testScope, "jobs-worker")
	require.NoError(t, err)
	_, err = topics.Delete(ctx, testScope, "jobs")
	require.NoError(t, err)
	p, err := topics.Progress(ctx, cloudresource.ProgressRequest{Scope: testScope, Identifier: "jobs", Operation: cloudresource.OperationDelete})
	require.ErrorIs(t, err, cloudresource.ErrNotFound)
	require.False(t, p.Done)
}

func TestFakeRejectsWrongShapes(t *testing.T) {
	handlers, _ := setup(t, gcpfake.Options{})
	ctx := context.Background()

	// A Pub/Sub handler that sends the mask in the query, as AIP-134 says, is rejected.
	topicSchema := *handlers["gcp.pubsub/topic"].schema
	topicSchema.API.Update.Mask = schemas.MaskInQuery
	wrong := NewHandler(&topicSchema, handlers["gcp.pubsub/topic"].client, Hooks{})
	_, err := wrong.Create(ctx, cloudresource.CreateRequest{Scope: testScope, Identifier: "t", Properties: map[string]any{"name": "t"}})
	require.NoError(t, err)
	err = update(t, wrong, "t", map[string]any{"labels": map[string]any{"a": "b"}})
	var failure *cloudresource.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Contains(t, failure.Message, "updateMask in the request body")

	// A Pub/Sub create by POST on the collection is rejected.
	topicSchema.API.Create.Target = schemas.CreateOnCollection
	wrong = NewHandler(&topicSchema, handlers["gcp.pubsub/topic"].client, Hooks{})
	_, err = wrong.Create(ctx, cloudresource.CreateRequest{Scope: testScope, Identifier: "u", Properties: map[string]any{"name": "u"}})
	require.Error(t, err)

	// A Storage handler that sends a mask is rejected.
	bucketSchema := *handlers["gcp.storage/bucket"].schema
	bucketSchema.API.Update.Mask = schemas.MaskInQuery
	wrong = NewHandler(&bucketSchema, handlers["gcp.storage/bucket"].client, Hooks{})
	_, err = wrong.Create(ctx, cloudresource.CreateRequest{Scope: testScope, Identifier: "b1", Properties: map[string]any{"name": "b1"}})
	require.NoError(t, err)
	err = update(t, wrong, "b1", map[string]any{"labels": map[string]any{"a": "b"}})
	require.ErrorAs(t, err, &failure)
	require.Contains(t, failure.Message, "updateMask")
}

func TestLongRunningOperations(t *testing.T) {
	handlers, fake := setup(t, gcpfake.Options{OperationPolls: 2})
	h := handlers["gcp.artifactregistry/repository"]
	ctx := context.Background()

	started, err := h.Create(ctx, cloudresource.CreateRequest{Scope: testScope, Identifier: "images", Properties: map[string]any{"name": "images", "format": "DOCKER"}})
	require.NoError(t, err)
	require.Equal(t, "projects/contoso-dev/locations/us-central1/operations/op-1", started.Token)
	create := fake.Requests()[0]
	require.Equal(t, "images", create.Query.Get("repositoryId"))
	require.NotContains(t, create.Body, "name")

	request := cloudresource.ProgressRequest{Scope: testScope, Identifier: "images", Operation: cloudresource.OperationCreate, Token: started.Token}
	for range 2 {
		p, err := h.Progress(ctx, request)
		require.NoError(t, err)
		require.False(t, p.Done)
	}
	p, err := h.Progress(ctx, request)
	require.NoError(t, err)
	require.True(t, p.Done)
	require.Equal(t, "images", p.Identifier)

	require.NoError(t, update(t, h, "images", map[string]any{"description": "app images"}))
	patch := fake.Requests()[len(fake.Requests())-1]
	require.Equal(t, "description", patch.Query.Get("updateMask"))

	started, err = h.Delete(ctx, testScope, "images")
	require.NoError(t, err)
	require.NotEmpty(t, started.Token)
	request = cloudresource.ProgressRequest{Scope: testScope, Identifier: "images", Operation: cloudresource.OperationDelete, Token: started.Token}
	require.Eventually(t, func() bool {
		p, err := h.Progress(ctx, request)
		return err == nil && p.Done
	}, 5*time.Second, 10*time.Millisecond)
	require.Nil(t, fake.Get("artifactregistry/projects/contoso-dev/locations/us-central1/repositories/images"))
}

func TestStartFailures(t *testing.T) {
	handlers, fake := setup(t, gcpfake.Options{})
	h := handlers["gcp.storage/bucket"]
	ctx := context.Background()
	cases := map[int]func(f *cloudresource.Failure){
		http.StatusServiceUnavailable: func(f *cloudresource.Failure) { require.Equal(t, cloudresource.OutcomeUnknown, f.Outcome) },
		http.StatusTooManyRequests: func(f *cloudresource.Failure) {
			require.True(t, f.Throttled)
			require.Equal(t, cloudresource.OutcomeRejected, f.Outcome)
		},
		http.StatusForbidden: func(f *cloudresource.Failure) {
			require.True(t, f.ClientError)
			require.Equal(t, cloudresource.OutcomeRejected, f.Outcome)
		},
	}
	for status, check := range cases {
		fake.Inject(func(r *http.Request) (int, string) { return status, "injected" })
		_, err := h.Create(ctx, cloudresource.CreateRequest{Scope: testScope, Identifier: "b", Properties: map[string]any{"name": "b"}})
		var failure *cloudresource.Failure
		require.ErrorAs(t, err, &failure, status)
		require.True(t, strings.Contains(failure.Message, "injected"))
		check(failure)
	}
	fake.Inject(nil)

	noToken := NewHandler(h.schema, &Client{Endpoint: h.client.Endpoint, Tokens: TokenSourceFunc(func(context.Context) (string, error) {
		return "", errors.New("no credential")
	})}, Hooks{})
	_, err := noToken.Read(ctx, testScope, "b")
	require.ErrorContains(t, err, "no credential")
}

func TestList(t *testing.T) {
	handlers, _ := setup(t, gcpfake.Options{})
	ctx := context.Background()
	for _, name := range []string{"a", "b"} {
		_, err := handlers["gcp.pubsub/topic"].Create(ctx, cloudresource.CreateRequest{Scope: testScope, Identifier: name, Properties: map[string]any{"name": name}})
		require.NoError(t, err)
		_, err = handlers["gcp.storage/bucket"].Create(ctx, cloudresource.CreateRequest{Scope: testScope, Identifier: "bucket-" + name, Properties: map[string]any{"name": "bucket-" + name}})
		require.NoError(t, err)
	}
	for _, typeName := range []string{"gcp.pubsub/topic", "gcp.storage/bucket"} {
		list, err := handlers[typeName].List(ctx, testScope)
		require.NoError(t, err)
		require.Len(t, list, 2)
	}
}

func TestNewPlane(t *testing.T) {
	plane, err := NewPlane(&Client{}, nil)
	require.NoError(t, err)
	require.Equal(t, "GCPRESOURCE", plane.OperationType())
	require.NotNil(t, plane.Registry.Get("GCP.Storage/Bucket"))
	require.NotNil(t, plane.Registry.Get("gcp.pubsub/topic"))
	require.NotNil(t, plane.Registry.Get("GCP.PubSub/Subscription"))
}
