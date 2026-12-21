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

// Package credentialconfig checks the Google credential JSON files that UCP stores as GCP credentials. It has no
// dependencies, so the CLI can check a file before it sends it.
package credentialconfig

import (
	"encoding/json"
	"errors"
	"fmt"
)

const (
	// ExternalAccountType is the "type" of a Workload Identity Federation credential config.
	ExternalAccountType = "external_account"
	// ServiceAccountType is the "type" of a service account key.
	ServiceAccountType = "service_account"
)

// credentialFile holds the fields of a Google credential JSON file that UCP checks.
type credentialFile struct {
	Type             string `json:"type"`
	Audience         string `json:"audience"`
	SubjectTokenType string `json:"subject_token_type"`
	TokenURL         string `json:"token_url"`
	CredentialSource *struct {
		File string `json:"file"`
	} `json:"credential_source"`
	PrivateKey  string `json:"private_key"`
	ClientEmail string `json:"client_email"`
}

func parseCredentialFile(data []byte) (*credentialFile, error) {
	if len(data) == 0 {
		return nil, errors.New("the credential JSON is empty")
	}
	f := &credentialFile{}
	if err := json.Unmarshal(data, f); err != nil {
		return nil, fmt.Errorf("the credential is not valid JSON: %w", err)
	}
	return f, nil
}

// ValidateWorkloadIdentityFederationConfig checks that data is an external_account credential config that reads the
// subject token from a file, such as a projected Kubernetes service account token. The config holds no secret, so a
// config that carries a private key is rejected.
func ValidateWorkloadIdentityFederationConfig(data []byte) error {
	f, err := parseCredentialFile(data)
	if err != nil {
		return err
	}
	switch {
	case f.Type == ServiceAccountType:
		return errors.New("the Workload Identity Federation credential config is a service account key; use the ServiceAccountKey credential kind for a key")
	case f.Type != ExternalAccountType:
		return fmt.Errorf("the Workload Identity Federation credential config must have \"type\": %q, got %q", ExternalAccountType, f.Type)
	case f.PrivateKey != "":
		return errors.New("the Workload Identity Federation credential config must not contain a private key")
	case f.Audience == "":
		return errors.New("the Workload Identity Federation credential config must have an \"audience\"")
	case f.SubjectTokenType == "":
		return errors.New("the Workload Identity Federation credential config must have a \"subject_token_type\"")
	case f.TokenURL == "":
		return errors.New("the Workload Identity Federation credential config must have a \"token_url\"")
	case f.CredentialSource == nil || f.CredentialSource.File == "":
		return errors.New("the Workload Identity Federation credential config must have a \"credential_source\" with a \"file\", such as a projected Kubernetes service account token")
	}
	return nil
}

// ValidateServiceAccountKey checks that data is a service account key with a private key.
func ValidateServiceAccountKey(data []byte) error {
	f, err := parseCredentialFile(data)
	if err != nil {
		return err
	}
	switch {
	case f.Type == ExternalAccountType:
		return errors.New("the service account key is a Workload Identity Federation credential config; use the WorkloadIdentityFederation credential kind for it")
	case f.Type != ServiceAccountType:
		return fmt.Errorf("the service account key must have \"type\": %q, got %q", ServiceAccountType, f.Type)
	case f.PrivateKey == "":
		return errors.New("the service account key must have a \"private_key\"")
	case f.ClientEmail == "":
		return errors.New("the service account key must have a \"client_email\"")
	}
	return nil
}
