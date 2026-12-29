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

package execution

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// AttemptHeader carries the lease attempt under which a component makes a
// callback: the attempt it holds on the operation its envelope names, with
// the proof UCP returned only to that claim's winner. Its single canonical
// value is "v=2;attemptId=<lowercase UUID>;generation=<decimal>;proof=<base64url>".
// The proofless v=1 form is rejected. UCP removes it, and the callback's
// envelope, before forwarding in every mode, so a child provider never
// receives its parent's proof. The proof is kept only in memory and must not
// be logged.
const AttemptHeader = "X-Radius-Execution-Attempt"

// RecipeHeader declares, on a provider's recipe deployment PUT, the recipe the
// provider resolved from its environment. Its value is the canonical
// url.Values encoding of a RecipeDeclaration. UCP checks the declaration
// against the environment's registration and removes the header before
// forwarding. See ProviderRequest.
const RecipeHeader = "X-Radius-Execution-Recipe"

// maxRecipeHeaderBytes bounds a RecipeHeader value.
const maxRecipeHeaderBytes = 4096

// FormatAttemptHeader encodes attempt as an AttemptHeader value. The attempt
// must carry a canonical proof.
func FormatAttemptHeader(attempt Attempt) (string, error) {
	if _, err := uuid.Parse(attempt.ID); err != nil || strings.ToLower(attempt.ID) != attempt.ID || len(attempt.ID) != 36 {
		return "", errors.New("attempt ID must be a canonical lowercase UUID")
	}
	if attempt.Generation == 0 {
		return "", errors.New("attempt generation must be positive")
	}
	if attempt.ProofDigest() == "" {
		return "", errors.New("attempt proof must be a canonical base64url 256-bit value")
	}
	return fmt.Sprintf("v=2;attemptId=%s;generation=%d;proof=%s", attempt.ID, attempt.Generation, attempt.Proof), nil
}

// ParseAttemptHeader decodes an AttemptHeader value. Only the canonical
// encoding is accepted.
func ParseAttemptHeader(value string) (Attempt, error) {
	var attempt Attempt
	for _, field := range strings.Split(value, ";") {
		key, val, ok := strings.Cut(field, "=")
		switch {
		case !ok:
			return Attempt{}, errors.New("malformed attempt header")
		case key == "attemptId":
			attempt.ID = val
		case key == "generation":
			n, err := strconv.ParseUint(val, 10, 64)
			if err != nil {
				return Attempt{}, errors.New("malformed attempt generation")
			}
			attempt.Generation = n
		case key == "proof":
			attempt.Proof = val
		}
	}
	canonical, err := FormatAttemptHeader(attempt)
	if err != nil {
		return Attempt{}, err
	}
	if canonical != value {
		return Attempt{}, errors.New("attempt header is not in canonical form")
	}
	return attempt, nil
}

// CallbackHeaders returns the headers a component sends on a request it makes
// under the operation it holds: the operation's envelope and the attempt
// header with its proof. The proof must not be logged.
func CallbackHeaders(envelope Envelope, attempt Attempt) (http.Header, error) {
	value, err := envelope.MarshalHeader()
	if err != nil {
		return nil, err
	}
	proof, err := FormatAttemptHeader(attempt)
	if err != nil {
		return nil, err
	}
	return http.Header{EnvelopeHeader: {value}, AttemptHeader: {proof}}, nil
}

// RecipeDeclaration is the recipe a provider declares on a recipe deployment
// PUT. TemplatePath is the environment's registered path, and Digest the OCI
// manifest digest the provider resolved it to and read the template from.
type RecipeDeclaration struct {
	Environment  string
	ResourceType string
	Name         string
	TemplatePath string
	Digest       string
}

const (
	recipeEnvironmentField  = "environment"
	recipeResourceTypeField = "resourceType"
	recipeNameField         = "name"
	recipeTemplatePathField = "templatePath"
	recipeDigestField       = "digest"
)

// MarshalHeader returns the canonical RecipeHeader value of d.
func (d RecipeDeclaration) MarshalHeader() (string, error) {
	if err := d.validate(); err != nil {
		return "", err
	}
	value := url.Values{
		recipeEnvironmentField: {d.Environment}, recipeResourceTypeField: {d.ResourceType},
		recipeNameField: {d.Name}, recipeTemplatePathField: {d.TemplatePath}, recipeDigestField: {d.Digest},
	}.Encode()
	if len(value) > maxRecipeHeaderBytes {
		return "", errors.New("recipe declaration is too large")
	}
	return value, nil
}

// ParseRecipeHeader decodes a RecipeHeader value. Only the canonical encoding
// is accepted.
func ParseRecipeHeader(value string) (RecipeDeclaration, error) {
	if len(value) > maxRecipeHeaderBytes {
		return RecipeDeclaration{}, errors.New("recipe declaration is too large")
	}
	values, err := url.ParseQuery(value)
	if err != nil {
		return RecipeDeclaration{}, fmt.Errorf("malformed recipe declaration: %w", err)
	}
	if len(values) != 5 {
		return RecipeDeclaration{}, errors.New("recipe declaration must carry exactly its five fields")
	}
	field := func(name string) string {
		if len(values[name]) != 1 {
			return ""
		}
		return values[name][0]
	}
	d := RecipeDeclaration{
		Environment: field(recipeEnvironmentField), ResourceType: field(recipeResourceTypeField),
		Name: field(recipeNameField), TemplatePath: field(recipeTemplatePathField), Digest: field(recipeDigestField),
	}
	canonical, err := d.MarshalHeader()
	if err != nil {
		return RecipeDeclaration{}, err
	}
	if canonical != value {
		return RecipeDeclaration{}, errors.New("recipe declaration is not in canonical form")
	}
	return d, nil
}

func (d RecipeDeclaration) validate() error {
	for _, v := range []string{d.Environment, d.ResourceType, d.Name, d.TemplatePath} {
		if strings.TrimSpace(v) == "" {
			return errors.New("recipe declaration requires an environment, resource type, name and template path")
		}
	}
	if !pinnedDigestPattern.MatchString(d.Digest) {
		return errors.New("recipe declaration digest must be a sha256 digest")
	}
	return nil
}

// ProviderRequestKind names the work a provider may request under the
// operation it holds.
type ProviderRequestKind string

const (
	// ProviderRequestRecipe is a Bicep recipe deployment the deployment engine
	// runs for the resource the provider's operation deploys.
	ProviderRequestRecipe ProviderRequestKind = "recipe"
	// ProviderRequestManagedSecret is the write or delete of the managed
	// Radius.Security/secrets resource that holds the operation's resource's
	// recipe secret outputs.
	ProviderRequestManagedSecret ProviderRequestKind = "managedSecret"
)

// ManagedSecretWriteAction and ManagedSecretDeleteAction are the only actions
// a managed-secret provider request approves.
const (
	ManagedSecretWriteAction  = "Radius.Security/secrets/write"
	ManagedSecretDeleteAction = "Radius.Security/secrets/delete"
)

// ProviderRequest marks a nested record UCP issued for work a resource
// provider requested while it held an operation of the parent record, rather
// than for work the parent's own approval planned. Component is that
// provider, OperationID its operation and Resource the operation's resource.
// The record keeps the parent's subject, submitter and scope, but its bounds
// come from UCP's own resolution of the request: a recipe's preflight, or the
// one managed secret the operation's resource owns. See ValidateNarrowing.
type ProviderRequest struct {
	Kind        ProviderRequestKind `json:"kind"`
	Component   string              `json:"component"`
	OperationID string              `json:"operationId"`
	Resource    string              `json:"resource"`
}

// providerRequestChild reports whether child is a new provider request under
// p rather than p's own work: p is not a provider request, or p is a managed
// secret, whose provider runs the secret type's recipe, and child is that
// recipe. Any other child of a provider-request record must keep p's request.
func providerRequestChild(p, child Approval) bool {
	if child.ProviderRequest == nil {
		return false
	}
	return p.ProviderRequest == nil ||
		(p.ProviderRequest.Kind == ProviderRequestManagedSecret && child.ProviderRequest.Kind == ProviderRequestRecipe)
}

// validateProviderRequest checks a provider-request record child against its
// parent p (see providerRequestChild). It replaces the parent bounds checks
// of ValidateNarrowing: a recipe may create what its environment's credential
// allows, which the parent did not plan. Under a controller source's
// creation record the child keeps the source's provenance, so it is bound to,
// and rechecked against, the same source as its parent.
func validateProviderRequest(p, child Approval) error {
	r := child.ProviderRequest
	if !providerRequestChild(p, child) || p.DeleteOnly {
		return narrowing("a provider request requires a deployment or managed-secret parent that is not delete-only")
	}
	if !ValidComponentName(r.Component) || r.OperationID == "" || r.Resource == "" || r.Component == p.Submitter {
		return narrowing("provider request record must name a provider, its operation and its resource")
	}
	if !sameProvenance(child.Provenance, p.Provenance) || child.DeleteOnly || child.RootInputHash != "" || child.NestedDeployment != "" {
		return narrowing("provider request record keeps its parent's provenance and has no delete-only restriction, root input or nested deployment")
	}
	if !pinnedDigestPattern.MatchString(child.TemplateDigest) {
		return narrowing("provider request record requires a pinned template digest")
	}
	if len(child.Bounds) == 0 || len(child.Routes) == 0 {
		return narrowing("provider request record requires approved pairs and routes")
	}
	for _, route := range child.Routes {
		if !slices.Contains(child.Bounds, route) {
			return narrowing("provider request routes must be its bounds")
		}
	}
	if !summarizesBounds(child) {
		return narrowing("provider request actions and targets must summarize its bounds")
	}
	switch r.Kind {
	case ProviderRequestRecipe:
		if child.Recipe == nil || child.Recipe.Validate() != nil || !strings.Contains(child.Recipe.Reference, "@") ||
			!pinnedDigestPattern.MatchString(child.Recipe.Checksum) {
			return narrowing("recipe provider request must pin its recipe digest and template checksum")
		}
		if child.ExpansionDigest != "" && !pinnedDigestPattern.MatchString(child.ExpansionDigest) {
			return narrowing("recipe provider request requires a pinned expansion digest")
		}
		// UCP approved the recipe's Kubernetes namespaces from its own
		// preflight; the environment's template identity's RBAC limits them.
	case ProviderRequestManagedSecret:
		if child.Recipe != nil || child.ExpansionDigest != "" || len(child.PropertyReferences) != 0 || len(child.Bodies) != 0 ||
			!slices.Equal(child.KubernetesNamespaces, p.KubernetesNamespaces) {
			return narrowing("managed-secret provider request carries no recipe or deployment state and keeps its parent's Kubernetes namespaces")
		}
		if len(child.Bounds) != 1 || !reflect.DeepEqual(child.Routes, child.Bounds) ||
			(!SameID(child.Bounds[0].Action, ManagedSecretWriteAction) && !SameID(child.Bounds[0].Action, ManagedSecretDeleteAction)) {
			return narrowing("managed-secret provider request approves exactly one managed secret write or delete")
		}
	default:
		return narrowing("unknown provider request kind")
	}
	return nil
}
