// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package kubernetes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeployments/v3"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	controllerapi "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	inputparameters "github.com/radius-project/radius/pkg/controller/parameters"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// DeploymentInputs isolates live bound inputs, not expanded work or authority.
type DeploymentInputs struct {
	Scope      string
	Deployment sdkclients.Deployment
}

// ErrInvalidDeploymentInputs distinguishes malformed source content from failed live reads.
var ErrInvalidDeploymentInputs = errors.New("invalid deployment inputs")

// ErrSecretParameterReferences refuses a source whose inputs include Secret
// values: a record binds the source spec, not values resolved at dispatch.
var ErrSecretParameterReferences = errors.New("Secret parameter references cannot be bound to a controller execution record")

// NamespaceTargets derives mandatory input scopes independently of expanded work.
// Cloud provider admission requires trusted reference resolution.
func (i DeploymentInputs) NamespaceTargets() (authz.NamespaceTargets, error) {
	if i.Deployment.Properties == nil {
		return authz.NamespaceTargets{}, fmt.Errorf("deployment inputs require properties")
	}
	config, ok := i.Deployment.Properties.ProviderConfig.(sdkclients.ProviderConfig)
	if !ok || config.Deployments == nil || i.Scope == "" || i.Scope != config.Deployments.Value.Scope {
		return authz.NamespaceTargets{}, fmt.Errorf("deployment inputs require the exact decoded deployment scope")
	}
	if config.Az != nil || config.AWS != nil || len(config.Clouds) > 0 {
		return authz.NamespaceTargets{}, fmt.Errorf("controller cloud provider scopes require trusted reference resolution")
	}
	if !strings.EqualFold(config.Deployments.Type, sdkclients.ProviderTypeDeployments) ||
		config.Radius != nil && !strings.EqualFold(config.Radius.Type, sdkclients.ProviderTypeRadius) {
		return authz.NamespaceTargets{}, fmt.Errorf("controller provider slots require Microsoft.Resources and Radius types")
	}
	targets := authz.NamespaceTargets{ResourceGroup: i.Scope}
	if config.Radius != nil {
		targets.References = []string{config.Radius.Value.Scope}
	}
	return targets, nil
}

// LoadDeploymentInputs normalizes the captured template and rechecks its chain.
// Reads are not atomic; issuance and callbacks must still revalidate provenance.
func (v *SourceVerifier) LoadDeploymentInputs(ctx context.Context, prov model.Provenance) (DeploymentInputs, error) {
	if prov.Source.Group != "radapp.io" || prov.Source.Kind != "DeploymentTemplate" ||
		prov.Snapshot == nil || prov.Snapshot.Generation <= 0 || prov.Snapshot.SpecDigest == "" {
		return DeploymentInputs{}, fmt.Errorf("%w: deployment inputs require a captured template generation and spec digest", model.ErrSourceChanged)
	}
	if err := v.verifySource(ctx, prov, true); err != nil {
		return DeploymentInputs{}, err
	}
	object, err := v.readObject(ctx, prov.Source)
	if err != nil {
		return DeploymentInputs{}, err
	}
	if err := checkCreationState(object); err != nil {
		return DeploymentInputs{}, err
	}
	data, snapshot, err := sourceSpec(object, model.ErrSourceChanged)
	if err != nil {
		return DeploymentInputs{}, err
	}
	if snapshot.Generation != prov.Snapshot.Generation || snapshot.SpecDigest != prov.Snapshot.SpecDigest ||
		prov.Snapshot.ResourceVersion != "" && object.GetResourceVersion() != prov.Snapshot.ResourceVersion {
		return DeploymentInputs{}, fmt.Errorf("%w: deployment input snapshot differs", model.ErrSourceChanged)
	}
	var owner *model.ObjectKey
	if len(prov.Owners) > 0 {
		owner = &prov.Owners[0]
	}
	if err := checkOwnerReference(object, owner); err != nil {
		return DeploymentInputs{}, err
	}
	var spec controllerapi.DeploymentTemplateSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		return DeploymentInputs{}, fmt.Errorf("%w: decode source spec: %w", ErrInvalidDeploymentInputs, err)
	}
	input, err := NormalizeDeploymentInputs(spec)
	if err != nil {
		return DeploymentInputs{}, fmt.Errorf("%w: %w", ErrInvalidDeploymentInputs, err)
	}
	if err := v.verifySource(ctx, prov, true); err != nil {
		return DeploymentInputs{}, err
	}
	return input, nil
}

// NormalizeDeploymentInputs decodes a DeploymentTemplate spec into the exact
// deployment UCP binds a controller source record to. The controller marshals
// the returned Deployment as its deployment PUT body, and UCP compares that
// body with the same normalization of the live source before it issues a
// record, so both sides must use this function.
func NormalizeDeploymentInputs(spec controllerapi.DeploymentTemplateSpec) (DeploymentInputs, error) {
	if len(spec.ParameterReferences) != 0 {
		return DeploymentInputs{}, ErrSecretParameterReferences
	}
	// Use B's strict JSON validation, but decode the original number tokens
	// without float64 rounding. ARM expressions remain inputs, not expansion.
	if _, err := model.CanonicalJSON([]byte(spec.Template)); err != nil {
		return DeploymentInputs{}, fmt.Errorf("invalid deployment template: %w", err)
	}
	var template map[string]any
	decoder := json.NewDecoder(strings.NewReader(spec.Template))
	decoder.UseNumber()
	if err := decoder.Decode(&template); err != nil {
		return DeploymentInputs{}, fmt.Errorf("decode deployment template object: %w", err)
	}
	if template == nil {
		return DeploymentInputs{}, fmt.Errorf("deployment template must be a JSON object")
	}
	if err := inputparameters.Validate(spec.Template, spec.Parameters, nil); err != nil {
		return DeploymentInputs{}, err
	}
	configJSON, err := model.CanonicalJSON([]byte(spec.ProviderConfig))
	if err != nil {
		return DeploymentInputs{}, fmt.Errorf("invalid deployment provider config: %w", err)
	}
	if err := checkProviderFields(configJSON, 0); err != nil {
		return DeploymentInputs{}, fmt.Errorf("invalid deployment provider config: %w", err)
	}
	var config sdkclients.ProviderConfig
	decoder = json.NewDecoder(bytes.NewReader(configJSON))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return DeploymentInputs{}, fmt.Errorf("decode deployment provider config: %w", err)
	}

	if config.Deployments == nil {
		return DeploymentInputs{}, fmt.Errorf("deployment provider config requires deployments.value.scope")
	}
	scopes := map[string]string{"deployments": config.Deployments.Value.Scope}
	if config.Radius != nil {
		scopes["radius"] = config.Radius.Value.Scope
	}
	if config.Az != nil {
		scopes["az"] = config.Az.Value.Scope
	}
	if config.AWS != nil {
		scopes["aws"] = config.AWS.Value.Scope
	}
	for provider, scope := range scopes {
		id, err := resources.ParseScope(scope)
		if err != nil || len(id.ScopeSegments()) == 0 || id.String() != scope ||
			path.Clean(scope) != scope || strings.ContainsAny(scope, `%?#\`) ||
			strings.ContainsFunc(scope, func(r rune) bool { return r > '~' || unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return DeploymentInputs{}, fmt.Errorf("provider %q requires an exact canonical named scope: %q", provider, scope)
		}
	}
	parameters := make(map[string]map[string]string, len(spec.Parameters))
	for name, value := range spec.Parameters {
		parameters[name] = map[string]string{"value": value}
	}
	return DeploymentInputs{
		Scope: config.Deployments.Value.Scope,
		Deployment: sdkclients.Deployment{Properties: &sdkclients.DeploymentProperties{
			Template: template, Parameters: parameters, ProviderConfig: config,
			Mode: armdeployments.DeploymentModeIncremental,
		}},
	}, nil
}

// Provider config has three object levels; check aliases before Go's
// case-insensitive struct decoder can select one of two logical fields.
func checkProviderFields(data []byte, level int) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	allowed := [][]string{
		{"deployments", "radius", "az", "aws"},
		{"type", "value"},
		{"scope", "owner"},
	}[level]
	seen := map[string]bool{}
	for name, value := range fields {
		key := ""
		for _, candidate := range allowed {
			if strings.EqualFold(name, candidate) {
				key = candidate
				break
			}
		}
		if key == "" || seen[key] {
			return fmt.Errorf("unknown or duplicate provider config field %q", name)
		}
		seen[key] = true
		if level == 0 || level == 1 && key == "value" {
			if err := checkProviderFields(value, level+1); err != nil {
				return err
			}
		}
	}
	return nil
}
