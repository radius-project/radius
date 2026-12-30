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

package cloudplane

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	armrpc_rest "github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/components/secret"
	"github.com/radius-project/radius/pkg/plugin/auth"
	"github.com/radius-project/radius/pkg/ucp/frontend/controller/credentials"
)

// credentialController serves a cloud plane's credential: one generic resource whose kind is one the plugin
// accepts, and whose data UCP keeps in its secret store and sends on the plane's calls. GET never returns the data.
//
//	PUT /planes/{cloud}/{planeName}/providers/System.Cloud/credentials/{name}
//	{"properties": {"kind": "serviceAccountKey", "data": {"key": "..."}}}
type credentialController struct {
	plane        *cloud
	secretClient secret.Client
	method       v1.OperationMethod
}

type credentialBody struct {
	ID         string               `json:"id,omitempty"`
	Name       string               `json:"name,omitempty"`
	Type       string               `json:"type,omitempty"`
	Properties credentialProperties `json:"properties"`
}

type credentialProperties struct {
	Kind              string            `json:"kind"`
	Data              map[string]string `json:"data,omitempty"`
	ProvisioningState string            `json:"provisioningState,omitempty"`
}

// Run serves GET, PUT, and DELETE.
func (c *credentialController) Run(ctx context.Context, w http.ResponseWriter, req *http.Request) (armrpc_rest.Response, error) {
	id := v1.ARMRequestContextFromContext(ctx).ResourceID
	secretName := credentials.GetSecretName(id)
	response := func(kind string) armrpc_rest.Response {
		return armrpc_rest.NewOKResponse(credentialBody{
			ID: id.String(), Name: id.Name(), Type: CredentialResourceType,
			Properties: credentialProperties{Kind: kind, ProvisioningState: string(v1.ProvisioningStateSucceeded)},
		})
	}

	switch c.method {
	case v1.OperationGet:
		stored, err := secret.GetSecret[auth.Stored](ctx, c.secretClient, secretName)
		if errors.Is(err, &secret.ErrNotFound{}) {
			return armrpc_rest.NewNotFoundResponse(id), nil
		} else if err != nil {
			return nil, err
		}
		return response(stored.Kind), nil

	case v1.OperationDelete:
		if err := c.secretClient.Delete(ctx, secretName); err != nil && !errors.Is(err, &secret.ErrNotFound{}) {
			return nil, err
		}
		return armrpc_rest.NewOKResponse(nil), nil

	case v1.OperationPut:
		data, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		body := credentialBody{}
		if err := json.Unmarshal(data, &body); err != nil {
			return armrpc_rest.NewBadRequestResponse("the credential is not JSON: " + err.Error()), nil
		}
		if !kindAllowed(c.plane, body.Properties.Kind) {
			kinds := []string{}
			for _, k := range c.plane.def.Credentials {
				kinds = append(kinds, k.Kind)
			}
			return armrpc_rest.NewBadRequestResponse("the credential kind " + body.Properties.Kind + " is not one the " + c.plane.def.DisplayName +
				" cloud accepts: " + strings.Join(kinds, ", ")), nil
		}
		for _, k := range c.plane.def.Credentials {
			if strings.EqualFold(k.Kind, body.Properties.Kind) {
				if missing := k.Missing(body.Properties.Data); len(missing) > 0 {
					return armrpc_rest.NewBadRequestResponse("the " + k.Kind + " credential needs the fields " + strings.Join(missing, ", ") +
						": register them with rad credential register cloud --file FIELD=PATH or --value FIELD=VALUE"), nil
				}
			}
		}
		if err := secret.SaveSecret(ctx, c.secretClient, secretName, auth.Stored{Kind: body.Properties.Kind, Data: body.Properties.Data}); err != nil {
			return nil, err
		}
		return response(body.Properties.Kind), nil
	}
	return armrpc_rest.NewMethodNotAllowedResponse(id.String(), "the method is not allowed"), nil
}
