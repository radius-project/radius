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

package datamodel

import v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"

const (
	// GCPWorkloadIdentityFederationCredentialKind represents ucp credential kind for GCP Workload Identity Federation credentials.
	GCPWorkloadIdentityFederationCredentialKind = "WorkloadIdentityFederation"
	// GCPServiceAccountKeyCredentialKind represents ucp credential kind for GCP service account key credentials.
	GCPServiceAccountKeyCredentialKind = "ServiceAccountKey"
)

// GCPCredential represents a UCP GCP credential.
type GCPCredential struct {
	v1.BaseResource

	Properties *GCPCredentialResourceProperties `json:"properties,omitempty"`
}

// ResourceTypeName gives the type of ucp resource.
func (c *GCPCredential) ResourceTypeName() string {
	return c.Type
}

// GCPCredentialResourceProperties represents UCP GCP credential properties.
type GCPCredentialResourceProperties struct {
	// Kind is the kind of GCP credential resource.
	Kind string `json:"kind,omitempty"`
	// GCPCredential is the GCP credential.
	GCPCredential *GCPCredentialProperties `json:"gcpCredential,omitempty"`
	// Storage contains the properties of the storage associated with the kind.
	Storage *CredentialStorageProperties `json:"storage,omitempty"`
}

// GCPWorkloadIdentityFederationCredentialProperties contains ucp GCP Workload Identity Federation credential properties.
type GCPWorkloadIdentityFederationCredentialProperties struct {
	// CredentialConfig is the external_account credential configuration JSON. It holds no secret.
	CredentialConfig string `json:"credentialConfig"`
}

// GCPServiceAccountKeyCredentialProperties contains ucp GCP service account key credential properties.
type GCPServiceAccountKeyCredentialProperties struct {
	// ServiceAccountKey is the service account key JSON. It is a secret.
	ServiceAccountKey string `json:"serviceAccountKey,omitempty"`
}

// GCPCredentialProperties contains ucp GCP credential properties.
type GCPCredentialProperties struct {
	// Kind is the kind of GCP credential.
	Kind string `json:"kind,omitempty"`
	// WorkloadIdentityFederation represents the Workload Identity Federation credential properties.
	WorkloadIdentityFederation *GCPWorkloadIdentityFederationCredentialProperties `json:"workloadIdentityFederation,omitempty"`
	// ServiceAccountKey represents the service account key credential properties.
	ServiceAccountKey *GCPServiceAccountKeyCredentialProperties `json:"serviceAccountKey,omitempty"`
}

// CredentialJSON returns the credential JSON for the kind: the external_account config or the service account key.
// It returns nil when the properties for the kind are not set.
func (p *GCPCredentialProperties) CredentialJSON() []byte {
	switch {
	case p == nil:
		return nil
	case p.Kind == GCPWorkloadIdentityFederationCredentialKind && p.WorkloadIdentityFederation != nil:
		return []byte(p.WorkloadIdentityFederation.CredentialConfig)
	case p.Kind == GCPServiceAccountKeyCredentialKind && p.ServiceAccountKey != nil:
		return []byte(p.ServiceAccountKey.ServiceAccountKey)
	default:
		return nil
	}
}
