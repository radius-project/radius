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

// Package manifest reads cloud.yaml, the manifest of a cloud provider: the cloud's plane and scope, its credential
// kinds and how each becomes a token, where its type schemas and Bicep types are, how the generator builds them, and
// how a Terraform Recipe configures the cloud's Terraform provider. The provider SDK, the rad cloud commands, and
// Radius read the same manifest, so adding a cloud changes no Radius code.
package manifest

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"sigs.k8s.io/yaml"
)

// FileName is the manifest's file name at the root of a provider repository.
const FileName = "cloud.yaml"

// Manifest is cloud.yaml.
type Manifest struct {
	// Name is the plane type and the Bicep extension name, such as stackit. Lower case letters and digits.
	Name string `json:"name"`

	// DisplayName is how messages name the cloud, such as STACKIT.
	DisplayName string `json:"displayName"`

	// Namespace is the type namespace prefix, such as STACKIT for STACKIT.ObjectStorage/Bucket.
	Namespace string `json:"namespace"`

	// Scope are the scope segment types after /planes/{name}/{planeName}, in order, such as projects and regions.
	Scope []string `json:"scope"`

	// ConsoleURL is a template of a link to a resource in the cloud's console, with {type}, {identifier}, and the
	// scope's values by singular segment type, such as {project}.
	ConsoleURL string `json:"consoleURL,omitempty"`

	// Credentials are the credential kinds the provider accepts.
	Credentials []Credential `json:"credentials,omitempty"`

	// Types is the directory of the type schemas, relative to the manifest. Default types.
	Types string `json:"types,omitempty"`

	// Bicep is the directory of the generated Bicep extension, relative to the manifest. Default bicep.
	Bicep string `json:"bicep,omitempty"`

	// Version is the extension's version. Default 0.1.0.
	Version string `json:"version,omitempty"`

	// Generate says how rad cloud generate builds the type schemas.
	Generate *Generate `json:"generate,omitempty"`

	// Terraform says how a Terraform Recipe configures the cloud's Terraform provider.
	Terraform *Terraform `json:"terraform,omitempty"`

	// Provider says how rad cloud test and rad cloud install run the provider and its fake.
	Provider Provider `json:"provider,omitempty"`

	dir string
}

// Credential is one credential kind.
type Credential struct {
	// Kind is the credential kind, such as serviceAccountKey.
	Kind string `json:"kind"`

	// Description says what the credential holds, for rad cloud credential register.
	Description string `json:"description,omitempty"`

	// Fields are the credential's fields, such as key. Each is read from a file or a flag when registering.
	Fields []string `json:"fields"`

	// Auth is the building block that turns the credential into a bearer token: jwtBearer or staticToken.
	Auth string `json:"auth"`

	// JWTBearer configures the jwtBearer block.
	JWTBearer *JWTBearer `json:"jwtBearer,omitempty"`
}

// JWTBearer is the OAuth 2.0 JWT bearer grant (RFC 7523) with a service account key, as GCP and STACKIT use it. The
// key field holds a JSON document. Values are templates with {path} for a value of the document, such as
// {credentials.iss}.
type JWTBearer struct {
	// KeyField is the credential field that holds the key document. Default key.
	KeyField string `json:"keyField,omitempty"`

	// TokenURL is the token endpoint, such as https://service-account.api.stackit.cloud/token or {token_uri}.
	TokenURL string `json:"tokenURL"`

	// PrivateKey is the template of the PEM private key, such as {private_key}.
	PrivateKey string `json:"privateKey"`

	// KeyID is the template of the key ID, sent as the JWT's kid header.
	KeyID string `json:"keyID,omitempty"`

	// Claims are the JWT's claims, such as iss and aud. iat, exp, and jti are added.
	Claims map[string]string `json:"claims"`

	// Algorithm is the JWT's signing algorithm: RS256 (the default) or RS512.
	Algorithm string `json:"algorithm,omitempty"`
}

// Generate says how rad cloud generate builds type schemas from OpenAPI documents.
type Generate struct {
	OpenAPI []OpenAPI `json:"openapi"`
}

// OpenAPI is one OpenAPI document and the types the generator builds from it.
type OpenAPI struct {
	// Spec is the document, relative to the manifest, JSON or YAML.
	Spec string `json:"spec"`

	// Host is the API's host, such as object-storage.api.stackit.cloud. Default: the document's first server.
	Host string `json:"host,omitempty"`

	// Types are the types to build.
	Types []GenerateType `json:"types"`
}

// GenerateType is one type the generator builds from an OpenAPI document.
type GenerateType struct {
	// Type is the Radius type, such as STACKIT.ObjectStorage/Bucket.
	Type string `json:"type"`

	// Resource is the path of one resource in the document, such as /v2/project/{projectId}/region/{region}/bucket/{bucketName}.
	Resource string `json:"resource"`

	// Collection is the path of the collection, for List and a create on the collection.
	Collection string `json:"collection,omitempty"`

	// Params maps the document's path parameters to placeholders, such as projectId: project. The resource's own
	// parameter maps to name.
	Params map[string]string `json:"params"`

	// Schema is the component schema of the resource's properties, such as Bucket.
	Schema string `json:"schema"`

	// Identifier is the property that identifies the resource, such as name or id. Default name.
	Identifier string `json:"identifier,omitempty"`

	// Host replaces the document's host for this type.
	Host string `json:"host,omitempty"`

	// Overrides is a file of schema overrides, relative to the manifest.
	Overrides string `json:"overrides,omitempty"`
}

// Terraform maps the environment's scope and credential to the cloud's Terraform provider configuration.
type Terraform struct {
	// Source is the provider's registry source, such as stackitcloud/stackit.
	Source string `json:"source"`

	// Version is the provider's version constraint.
	Version string `json:"version,omitempty"`

	// Config is the provider block, with values as templates of {scope.<segment>} and {credential.<field>}, such as
	// default_region: "{scope.region}".
	Config map[string]string `json:"config"`
}

// Provider says how to run the provider and its fake.
type Provider struct {
	// Image is the provider's container image, for rad cloud install.
	Image string `json:"image,omitempty"`

	// Port is the port the provider serves the protocol on. Default 50051.
	Port int `json:"port,omitempty"`

	// Main is the Go package of the provider, relative to the manifest. Default ./cmd/provider.
	Main string `json:"main,omitempty"`

	// Fake is the Go package of the cloud's fake. Default ./cmd/fake.
	Fake string `json:"fake,omitempty"`

	// FakePort is the port the fake listens on. Default 8080.
	FakePort int `json:"fakePort,omitempty"`
}

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9]*$`)

// Load reads the manifest at path, or the cloud.yaml in path when it is a directory.
func Load(path string) (*Manifest, error) {
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		path = filepath.Join(path, FileName)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	m, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	m.dir = filepath.Dir(path)
	return m, nil
}

// Parse reads a manifest and fills its defaults.
func Parse(data []byte) (*Manifest, error) {
	m := &Manifest{}
	if err := yaml.UnmarshalStrict(data, m); err != nil {
		return nil, err
	}
	if m.Types == "" {
		m.Types = "types"
	}
	if m.Bicep == "" {
		m.Bicep = "bicep"
	}
	if m.Version == "" {
		m.Version = "0.1.0"
	}
	if m.DisplayName == "" {
		m.DisplayName = strings.ToUpper(m.Name)
	}
	if m.Namespace == "" {
		m.Namespace = m.DisplayName
	}
	if m.Provider.Port == 0 {
		m.Provider.Port = 50051
	}
	if m.Provider.Main == "" {
		m.Provider.Main = "./cmd/provider"
	}
	if m.Provider.Fake == "" {
		m.Provider.Fake = "./cmd/fake"
	}
	if m.Provider.FakePort == 0 {
		m.Provider.FakePort = 8080
	}
	for i := range m.Credentials {
		c := &m.Credentials[i]
		if c.JWTBearer != nil && c.JWTBearer.KeyField == "" {
			c.JWTBearer.KeyField = "key"
		}
	}
	return m, m.Validate()
}

// Validate checks the manifest.
func (m *Manifest) Validate() error {
	if !namePattern.MatchString(m.Name) {
		return fmt.Errorf("name must be lower case letters and digits, not %q", m.Name)
	}
	if len(m.Scope) == 0 {
		return fmt.Errorf("scope must list at least one scope segment type, such as projects")
	}
	for _, c := range m.Credentials {
		switch c.Auth {
		case "jwtBearer":
			if c.JWTBearer == nil || c.JWTBearer.TokenURL == "" || c.JWTBearer.PrivateKey == "" {
				return fmt.Errorf("the credential %s needs jwtBearer.tokenURL and jwtBearer.privateKey", c.Kind)
			}
			switch c.JWTBearer.Algorithm {
			case "", "RS256", "RS512":
			default:
				return fmt.Errorf("the credential %s has the unknown algorithm %q: use RS256 or RS512", c.Kind, c.JWTBearer.Algorithm)
			}
		case "staticToken":
		default:
			return fmt.Errorf("the credential %s has the unknown auth block %q: use jwtBearer or staticToken", c.Kind, c.Auth)
		}
	}
	return nil
}

// Dir is the directory of the manifest.
func (m *Manifest) Dir() string { return m.dir }

// Path returns a path relative to the manifest.
func (m *Manifest) Path(rel string) string { return filepath.Join(m.dir, rel) }

// Credential returns the credential kind, or nil.
func (m *Manifest) Credential(kind string) *Credential {
	for i := range m.Credentials {
		if strings.EqualFold(m.Credentials[i].Kind, kind) {
			return &m.Credentials[i]
		}
	}
	return nil
}

// CredentialKinds returns the credential kinds.
func (m *Manifest) CredentialKinds() []string {
	kinds := []string{}
	for _, c := range m.Credentials {
		kinds = append(kinds, c.Kind)
	}
	return kinds
}

// Singular returns the placeholder of a scope segment type, such as project for projects.
func Singular(segmentType string) string {
	return strings.TrimSuffix(segmentType, "s")
}
