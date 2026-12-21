package gcp_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	gcpfake "github.com/radius-project/radius/pkg/gcp/fake"
	"github.com/radius-project/radius/pkg/gcp/schemas"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/gcp"
	"github.com/stretchr/testify/require"
)

func TestRESTBuiltIns(t *testing.T) {
	server := httptest.NewServer(gcpfake.New())
	t.Cleanup(server.Close)
	ctx := t.Context()
	scope := cloudresource.Scope{Plane: "gcp", Values: map[string]string{"project": "test-project", "location": "global"}}
	definitions, err := schemas.All()
	require.NoError(t, err)
	handlers := map[string]*gcp.Handler{}
	for _, schema := range definitions {
		handler, err := gcp.New(schema, server.Client(), server.URL, gcp.ResourceOverrides(schema.TypeName))
		require.NoError(t, err)
		handlers[schema.TypeName] = handler
	}
	_, err = handlers["GCP.PubSub/Topic"].Create(ctx, scope, cloudresource.CreateRequest{Identity: "subscription-source"})
	require.NoError(t, err)
	for _, tt := range []struct {
		resourceType string
		identity     string
		properties   map[string]any
	}{
		{resourceType: "GCP.Storage/Bucket", identity: "demo-bucket"},
		{resourceType: "GCP.PubSub/Topic", identity: "demo-topic"},
		{resourceType: "GCP.PubSub/Subscription", identity: "demo-subscription", properties: map[string]any{"topic": "projects/test-project/topics/subscription-source"}},
	} {
		t.Run(tt.resourceType, func(t *testing.T) {
			h := handlers[tt.resourceType]
			require.NotNil(t, h)
			request := cloudresource.CreateRequest{Identity: tt.identity, Properties: tt.properties}
			created, err := h.Create(ctx, scope, request)
			require.NoError(t, err)
			require.True(t, created.Done)
			require.Equal(t, tt.identity, created.Identity)
			_, err = h.Create(ctx, scope, request)
			require.ErrorIs(t, err, cloudresource.ErrConflict)
			_, err = h.Read(ctx, scope, tt.identity)
			require.NoError(t, err)
			labels := map[string]any{"purpose": "demo"}
			updated, err := h.Update(ctx, scope, cloudresource.UpdateRequest{
				Identity: tt.identity, Properties: map[string]any{"labels": labels},
			})
			require.NoError(t, err)
			require.Equal(t, labels, updated.Properties["labels"])
			listed, err := h.List(ctx, scope)
			require.NoError(t, err)
			require.Contains(t, listed, cloudresource.Resource{Identity: tt.identity, Properties: updated.Properties})
			_, err = h.Delete(ctx, scope, tt.identity)
			require.NoError(t, err)
			_, err = h.Read(ctx, scope, tt.identity)
			require.ErrorIs(t, err, cloudresource.ErrNotFound)
		})
	}
}

type fastPolling struct{ cloudresource.Handler }

func (fastPolling) Options() cloudresource.Options {
	return cloudresource.Options{PollInterval: time.Millisecond}
}

func TestRESTPollsLongRunningCreate(t *testing.T) {
	server := httptest.NewServer(gcpfake.New())
	t.Cleanup(server.Close)
	scope := cloudresource.Scope{Plane: "gcp", Values: map[string]string{"project": "test-project", "location": "global"}}
	schema := cloudresource.Schema{TypeName: "GCP.Examples/Example", API: &cloudresource.RESTAPI{
		CreateMethod: http.MethodPost, CreatePath: "/v1/projects/{project}/examples",
		GetPath: "/v1/projects/{project}/examples/{name}", DeletePath: "/v1/projects/{project}/examples/{name}",
		PatchPath: "/v1/projects/{project}/examples/{name}", UpdateMaskQuery: "updateMask",
		IDQueryParameter: "exampleId", LROStyle: "google.longrunning",
	}}
	h, err := gcp.New(schema, server.Client(), server.URL, gcp.Overrides{})
	require.NoError(t, err)
	start, err := h.Create(t.Context(), scope, cloudresource.CreateRequest{Identity: "demo"})
	require.NoError(t, err)
	require.False(t, start.Done)
	require.NotEmpty(t, start.Token)
	done, err := cloudresource.Wait(t.Context(), fastPolling{h}, scope, cloudresource.PendingOperation{
		Kind: cloudresource.Create, Identity: start.Identity, Token: start.Token,
	})
	require.NoError(t, err)
	require.True(t, done.Done)
	require.Equal(t, "projects/test-project/examples/demo", done.Properties["name"])

	update, err := h.Update(t.Context(), scope, cloudresource.UpdateRequest{
		Identity: "demo", Properties: map[string]any{"labels": map[string]any{"purpose": "demo"}},
	})
	require.NoError(t, err)
	require.False(t, update.Done)
	done, err = cloudresource.Wait(t.Context(), fastPolling{h}, scope, cloudresource.PendingOperation{
		Kind: cloudresource.Update, Identity: "demo", Token: update.Token,
	})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"purpose": "demo"}, done.Properties["labels"])

	noMask := *schema.API
	noMask.UpdateMaskQuery = ""
	h, err = gcp.New(cloudresource.Schema{TypeName: schema.TypeName, API: &noMask}, server.Client(), server.URL, gcp.Overrides{})
	require.NoError(t, err)
	_, err = h.Update(t.Context(), scope, cloudresource.UpdateRequest{Identity: "demo", Properties: map[string]any{"labels": nil}})
	require.Error(t, err)
}

func TestFakeRejectsWrongUpdateShape(t *testing.T) {
	server := httptest.NewServer(gcpfake.New())
	t.Cleanup(server.Close)
	send := func(method, path, body string) int {
		req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, strings.NewReader(body))
		require.NoError(t, err)
		res, err := server.Client().Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		return res.StatusCode
	}
	topic := "/v1/projects/p/topics/t"
	require.Equal(t, http.StatusOK, send(http.MethodPut, topic, `{}`))
	require.Equal(t, http.StatusBadRequest, send(http.MethodPatch, topic+"?updateMask=labels", `{"labels":{"a":"b"}}`))
	require.Equal(t, http.StatusOK, send(http.MethodPatch, topic, `{"topic":{"name":"projects/p/topics/t","labels":{"a":"b"}},"updateMask":"labels"}`))

	example := "/v1/projects/p/examples/e"
	require.Equal(t, http.StatusOK, send(http.MethodPost, "/v1/projects/p/examples?exampleId=e", `{}`))
	require.Equal(t, http.StatusBadRequest, send(http.MethodPatch, example, `{"example":{"labels":{"a":"b"}},"updateMask":"labels"}`))
	require.Equal(t, http.StatusOK, send(http.MethodPatch, example+"?updateMask=labels", `{"labels":{"a":"b"}}`))
}
