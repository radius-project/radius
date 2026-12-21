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
	"net/http"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	armrpc_controller "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	armrpc_rest "github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/components/secret"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/datamodel/converter"
	"github.com/radius-project/radius/pkg/ucp/frontend/controller/credentials"
	"github.com/radius-project/radius/pkg/ucp/gcp/credentialconfig"
)

var _ armrpc_controller.Controller = (*CreateOrUpdateGCPCredential)(nil)

// CreateOrUpdateGCPCredential is the controller implementation to create/update a UCP GCP credential.
type CreateOrUpdateGCPCredential struct {
	armrpc_controller.Operation[*datamodel.GCPCredential, datamodel.GCPCredential]
	secretClient secret.Client
}

// NewCreateOrUpdateGCPCredential creates a new CreateOrUpdateGCPCredential controller which is used to create or update
// GCP credentials in the secret store.
func NewCreateOrUpdateGCPCredential(opts armrpc_controller.Options, secretClient secret.Client) (armrpc_controller.Controller, error) {
	return &CreateOrUpdateGCPCredential{
		Operation: armrpc_controller.NewOperation(opts,
			armrpc_controller.ResourceOptions[datamodel.GCPCredential]{
				RequestConverter:  converter.GCPCredentialDataModelFromVersioned,
				ResponseConverter: converter.GCPCredentialDataModelToVersioned,
			},
		),
		secretClient: secretClient,
	}, nil
}

// Run validates the request, saves the GCP credential secret, and saves the resource in the metadata store. If an
// error occurs, it returns an error response.
func (c *CreateOrUpdateGCPCredential) Run(ctx context.Context, w http.ResponseWriter, req *http.Request) (armrpc_rest.Response, error) {
	serviceCtx := v1.ARMRequestContextFromContext(ctx)
	newResource, err := c.GetResourceFromRequest(ctx, req)
	if err != nil {
		return nil, err
	}

	if r := validateGCPCredential(newResource.Properties); r != nil {
		return r, nil
	}

	old, etag, err := c.GetResource(ctx, serviceCtx.ResourceID)
	if err != nil {
		return nil, err
	}

	if r, err := c.PrepareResource(ctx, req, newResource, old, etag); r != nil || err != nil {
		return r, err
	}

	secretName := credentials.GetSecretName(serviceCtx.ResourceID)
	if newResource.Properties.Storage.Kind == datamodel.InternalStorageKind {
		newResource.Properties.Storage.InternalCredential.SecretName = secretName
	}

	// Save the credential secret
	err = secret.SaveSecret(ctx, c.secretClient, secretName, newResource.Properties.GCPCredential)
	if err != nil {
		return nil, err
	}

	// Do not save the secret in metadata store.
	if newResource.Properties.GCPCredential.Kind == datamodel.GCPServiceAccountKeyCredentialKind {
		newResource.Properties.GCPCredential.ServiceAccountKey.ServiceAccountKey = ""
	}

	newResource.SetProvisioningState(v1.ProvisioningStateSucceeded)
	newEtag, err := c.SaveResource(ctx, serviceCtx.ResourceID.String(), newResource, etag)
	if err != nil {
		return nil, err
	}

	return c.ConstructSyncResponse(ctx, req.Method, newEtag, newResource)
}

// validateGCPCredential returns a bad request response when the credential kind or its JSON is not valid.
func validateGCPCredential(p *datamodel.GCPCredentialResourceProperties) armrpc_rest.Response {
	var err error
	switch p.Kind {
	case datamodel.GCPWorkloadIdentityFederationCredentialKind:
		err = credentialconfig.ValidateWorkloadIdentityFederationConfig([]byte(p.GCPCredential.WorkloadIdentityFederation.CredentialConfig))
	case datamodel.GCPServiceAccountKeyCredentialKind:
		err = credentialconfig.ValidateServiceAccountKey([]byte(p.GCPCredential.ServiceAccountKey.ServiceAccountKey))
	default:
		return armrpc_rest.NewBadRequestResponse("Invalid Credential Kind")
	}
	if err != nil {
		return armrpc_rest.NewBadRequestResponse(err.Error())
	}
	return nil
}
