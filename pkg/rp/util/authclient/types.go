/*
Copyright 2023 The Radius Authors.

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

package authclient

import (
	"context"
	"errors"
	"fmt"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/recipes"
	"oras.land/oras-go/v2/registry/remote"
)

//go:generate go tool mockgen -typed -destination=./mock_authclient.go -package=authclient -self_package github.com/radius-project/radius/pkg/rp/util/authclient github.com/radius-project/radius/pkg/rp/util/authclient AuthClient

// AuthClient is an interface for getting appropriate ORAS auth client based on the auth type.
type AuthClient interface {
	// GetAuthClient returns ORAS authentication client used to authenticate private bicep registry.
	GetAuthClient(ctx context.Context, templatePath string) (remote.Client, error)
}

const (
	// AWSIRSAType is the registry secret type that authenticates with the pod's AWS IRSA token.
	AWSIRSAType = "awsIRSA"
	// AzureWorkloadIdentityType is the registry secret type that authenticates with the pod's Azure workload identity token.
	AzureWorkloadIdentityType = "azureWorkloadIdentity"
	// BasicAuthenticationType is the registry secret type that authenticates with a username and password.
	BasicAuthenticationType = "basicAuthentication"
)

// GetNewRegistryAuthClientForMode returns GetNewRegistryAuthClient for secrets, except that authorization
// mode enforce rejects the pod-identity types. In enforce the applications-rp and dynamic-rp pods carry no
// workload identity or IRSA token, and the credential broker issues no registry tokens. Any mode other
// than off, dryRun or enforce, including the empty zero value, fails closed: callers pass the effective mode.
func GetNewRegistryAuthClientForMode(mode authz.Mode, secrets recipes.SecretData) (AuthClient, error) {
	switch mode {
	case authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce:
	default:
		return nil, fmt.Errorf("registry authentication requires an effective authorization mode, got %q", mode)
	}
	if mode == authz.ModeEnforce &&
		(secrets.Type == AWSIRSAType || secrets.Type == AzureWorkloadIdentityType) {
		return nil, v1.NewClientErrInvalidRequest(fmt.Sprintf("registry authentication type %q is not available in authorization mode %q: "+
			"resource provider pods have no workload identity credentials in that mode. Store the registry credentials as type %q "+
			"(bicepSettings authenticationMethod \"BasicAuth\") instead", secrets.Type, authz.ModeEnforce, BasicAuthenticationType))
	}
	return GetNewRegistryAuthClient(secrets)
}

// GetNewRegistryAuthClient creates and returns an appropriate AuthClient based on the provided secret data type.
func GetNewRegistryAuthClient(secrets recipes.SecretData) (AuthClient, error) {
	secretsData := secrets.Data
	switch secrets.Type {
	case AWSIRSAType:
		return NewAwsIRSA(secretsData["roleARN"]), nil
	case AzureWorkloadIdentityType:
		return NewAzureWorkloadIdentity(secretsData["clientId"], secretsData["tenantId"]), nil
	case BasicAuthenticationType:
		return NewBasicAuthentication(secretsData["username"], secretsData["password"]), nil
	default:
		return nil, errors.New("invalid type")
	}

}
