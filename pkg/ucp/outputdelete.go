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

package ucp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	armrpc_controller "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	armrpc_rest "github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	radius_ctrl "github.com/radius-project/radius/pkg/ucp/frontend/controller/radius"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// installOutputDeletes gives the controller host the executor that deletes a
// terminating source's owned outputs. Each delete goes through the same proxy
// controller, downstream transport and default downstream as UCP's radius
// proxy routes, so the owning provider receives it exactly as it would a user's
// delete forwarded by UCP. Without a host or runtime nothing is installed, and
// a source with owned outputs keeps its finalizer.
func installOutputDeletes(options *Options, db database.Client) error {
	if options == nil || options.Controller == nil || options.Execution == nil || db == nil {
		return nil
	}
	transport, err := NewDownstreamTransport(options.Config)
	if err != nil {
		return err
	}
	options.Controller.InstallOutputDeletes(options.Execution, &outputDeleteDispatcher{
		options: armrpc_controller.Options{
			Address:        options.Config.Server.Address(),
			DatabaseClient: db,
			PathBase:       options.Config.Server.PathBase,
			StatusManager:  options.StatusManager,
		},
		transport:  transport,
		downstream: options.Config.Routing.DefaultDownstreamEndpoint,
	})
	return nil
}

// outputDeleteDispatcher forwards an owned output's DELETE through UCP's radius
// proxy controller, binding it with the executor's binder instead of the
// request binder that serves inbound requests.
type outputDeleteDispatcher struct {
	options    armrpc_controller.Options
	transport  http.RoundTripper
	downstream string
}

func (d *outputDeleteDispatcher) DispatchOutputDelete(ctx context.Context, id resources.ID, force bool, bind execution.OutputDeleteBinder) error {
	version, err := resolveAPIVersion(ctx, d.options.DatabaseClient, id)
	if err != nil {
		return err
	}
	proxy, err := radius_ctrl.NewProxyController(d.options, d.transport, d.downstream,
		radius_ctrl.WithRequestBinder(outputDeleteBinder(bind)))
	if err != nil {
		return err
	}
	original, err := url.Parse(d.options.PathBase + id.String())
	if err != nil {
		return err
	}
	query := url.Values{"api-version": []string{version}}
	if force {
		query.Set("force", "true")
	}
	original.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, original.String(), nil)
	if err != nil {
		return err
	}
	req.Host = d.options.Address
	ctx = v1.WithARMRequestContext(ctx, &v1.ARMRequestContext{
		ResourceID: id, APIVersion: version, HTTPMethod: http.MethodDelete, OriginalURL: *original,
	})
	recorder := httptest.NewRecorder()
	response, err := proxy.Run(ctx, recorder, req.WithContext(ctx))
	if err != nil {
		return err
	}
	if response != nil {
		// Run returns a response only when it did not forward, so the binder
		// either refused the delete or the route could not be resolved.
		if err := response.Apply(ctx, recorder, req); err != nil {
			return err
		}
		return fmt.Errorf("delete of %s was not forwarded: status %d: %s", id, recorder.Code, strings.TrimSpace(recorder.Body.String()))
	}
	if recorder.Code < http.StatusOK || recorder.Code >= http.StatusMultipleChoices {
		return fmt.Errorf("provider refused the delete of %s: status %d: %s", id, recorder.Code, strings.TrimSpace(recorder.Body.String()))
	}
	return nil
}

// outputDeleteBinder adapts the executor's binder to the proxy controller. A
// refusal is returned as the runtime's error response, so it is never forwarded.
type outputDeleteBinder execution.OutputDeleteBinder

func (b outputDeleteBinder) BindProxyRequest(req *http.Request, escapedPath string) (*http.Request, armrpc_rest.Response) {
	bound, err := b(req, escapedPath)
	if err != nil {
		return nil, execution.ErrorResponse(req.Context(), err, req.Method, req.URL.Path)
	}
	return bound, nil
}

// resolveAPIVersion returns the API version UCP uses to delete id: its type's
// default API version when that version is supported, else its lowest
// supported version. It reads the provider summary UCP stores for id's
// provider, as the CLI's resolver reads it through UCP's API.
func resolveAPIVersion(ctx context.Context, db database.Client, id resources.ID) (string, error) {
	if !strings.HasPrefix(strings.ToLower(id.PlaneNamespace()), "radius/") {
		return "", fmt.Errorf("resource %q is not in a Radius plane", id.String())
	}
	if db == nil {
		return "", errors.New("no database is configured to resolve the API version")
	}
	summaryID, err := datamodel.ResourceProviderSummaryIDFromParts(id.PlaneScope(), id.ProviderNamespace())
	if err != nil {
		return "", err
	}
	obj, err := db.Get(ctx, summaryID.String())
	if err != nil {
		return "", fmt.Errorf("read the provider summary of %q: %w", id.ProviderNamespace(), err)
	}
	summary := datamodel.ResourceProviderSummary{}
	if err := obj.As(&summary); err != nil {
		return "", err
	}
	_, shortType, _ := strings.Cut(id.Type(), "/")
	for name, resourceType := range summary.Properties.ResourceTypes {
		if !strings.EqualFold(name, shortType) {
			continue
		}
		if v := resourceType.DefaultAPIVersion; v != nil && *v != "" {
			if _, ok := resourceType.APIVersions[*v]; ok {
				return *v, nil
			}
		}
		selected := ""
		for version := range resourceType.APIVersions {
			if version != "" && (selected == "" || version < selected) {
				selected = version
			}
		}
		if selected == "" {
			return "", fmt.Errorf("resource type %q has no supported API versions", id.Type())
		}
		return selected, nil
	}
	return "", fmt.Errorf("resource type %q was not found in provider %q", id.Type(), id.ProviderNamespace())
}
