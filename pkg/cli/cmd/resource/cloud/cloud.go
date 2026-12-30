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

// Package cloud finds and reads the resources of a cloud a plugin adds to Radius, such as a GCP.Storage/Bucket, for
// the rad resource commands. Such a resource lives in the cloud's scope in the environment, under the alias a template
// deployed it with.
package cloud

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"

	generated "github.com/radius-project/radius/pkg/cli/clients_new/generated"
	"github.com/radius-project/radius/pkg/cli/cmd"
	"github.com/radius-project/radius/pkg/cli/workspaces"
	corerpv20250801 "github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/pkg/to"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/version"
)

// APIVersion is the API version of a cloud's resources in UCP.
const APIVersion = "2025-08-01-preview"

// MayBeType reports whether a resource type may be a cloud's, such as GCP.Storage/Bucket: its namespace is not a
// Radius one. The environment's clouds decide.
func MayBeType(resourceType string) bool {
	namespace := strings.ToLower(strings.SplitN(resourceType, ".", 2)[0])
	return namespace != "applications" && namespace != "radius" && namespace != "microsoft"
}

// ScopeIn returns the scope of a cloud type in the environment's providers, and the cloud's name, or "" when the
// environment has no scope for the type's cloud. The type's namespace, lowercased, names the cloud in
// providers.clouds, so GCP.Storage/Bucket is the gcp cloud's.
func ScopeIn(providers *corerpv20250801.Providers, resourceType string) (string, string) {
	if providers == nil {
		return "", ""
	}
	namespace := strings.ToLower(strings.SplitN(resourceType, ".", 2)[0])
	if cloud := providers.Clouds[namespace]; cloud != nil && to.String(cloud.Scope) != "" {
		return to.String(cloud.Scope), strings.SplitN(resourceType, ".", 2)[0]
	}
	return "", ""
}

// Environment is a Radius.Core environment's ID and its scope for a cloud type.
type Environment struct {
	ID    string
	Scope string
	Cloud string
}

// Find returns the environment's scope for a cloud type, or nil when the environment isn't a Radius.Core one or has
// no scope for the type's cloud, so the type isn't a cloud's.
func Find(ctx context.Context, workspace *workspaces.Workspace, environmentNameOrID string, resourceType string) (*Environment, error) {
	if environmentNameOrID == "" || !MayBeType(resourceType) {
		return nil, nil
	}
	clientFactory, err := cmd.InitializeRadiusCoreClientFactory(ctx, workspace)
	if err != nil {
		return nil, err
	}
	name, scope := environmentNameOrID, workspace.Scope
	if id, err := resources.ParseResource(environmentNameOrID); err == nil {
		name, scope = id.Name(), id.RootScope()
	}
	env, err := clientFactory.NewEnvironmentsClient().Get(ctx, scope, name, nil)
	if err != nil || env.Properties == nil {
		return nil, nil
	}
	cloudScope, cloud := ScopeIn(env.Properties.Providers, resourceType)
	if cloudScope == "" {
		return nil, nil
	}
	return &Environment{ID: to.String(env.ID), Scope: cloudScope, Cloud: cloud}, nil
}

// Get reads the resource a template deployed under alias, or returns nil when UCP has no such resource.
func Get(ctx context.Context, connection sdk.Connection, env *Environment, resourceType string, alias string) (*generated.GenericResource, error) {
	out := &generated.GenericResource{}
	found, err := send(ctx, connection, env.Scope+"/providers/"+resourceType+"/"+url.PathEscape(alias), out)
	if err != nil || !found {
		return nil, err
	}
	return out, nil
}

// List returns the resources of a type that Radius deployed in the environment's scope for the type's cloud.
func List(ctx context.Context, connection sdk.Connection, env *Environment, resourceType string) ([]*generated.GenericResource, error) {
	out := struct {
		Value []*generated.GenericResource `json:"value"`
	}{}
	if _, err := send(ctx, connection, env.Scope+"/providers/"+resourceType, &out); err != nil {
		return nil, err
	}
	return out.Value, nil
}

func send(ctx context.Context, connection sdk.Connection, path string, out any) (bool, error) {
	options := sdk.NewClientOptions(connection)
	pipeline := runtime.NewPipeline("rad", version.Channel(), runtime.PipelineOptions{}, &options.ClientOptions)
	request, err := runtime.NewRequest(ctx, http.MethodGet, strings.TrimSuffix(connection.Endpoint(), "/")+path+"?api-version="+APIVersion)
	if err != nil {
		return false, err
	}
	response, err := pipeline.Do(request)
	if err != nil {
		return false, err
	}
	switch response.StatusCode {
	case http.StatusOK:
		body, err := runtime.Payload(response)
		if err != nil {
			return false, err
		}
		return true, json.Unmarshal(body, out)
	case http.StatusNotFound:
		return false, nil
	default:
		return false, runtime.NewResponseError(response)
	}
}
