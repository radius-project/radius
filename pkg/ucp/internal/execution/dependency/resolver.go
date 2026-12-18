// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

// Package dependency extracts the resources an operation's bound input declares
// it depends on. UCP owns the extraction: a provider never supplies its own
// allowed dependencies.
package dependency

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	model "github.com/radius-project/radius/pkg/authz/execution"
	corev20231001 "github.com/radius-project/radius/pkg/corerp/api/v20231001preview"
	corev20250801 "github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	daprv20231001 "github.com/radius-project/radius/pkg/daprrp/api/v20231001preview"
	dsv20231001 "github.com/radius-project/radius/pkg/datastoresrp/api/v20231001preview"
	msgv20231001 "github.com/radius-project/radius/pkg/messagingrp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/resources/radius"
)

var (
	// ErrUnsupported reports input whose method, resource type or API version
	// has no extractor. Callers must deny.
	ErrUnsupported = errors.New("dependency extraction is not supported for this input")
	// ErrInvalidInput reports bound input that does not declare its
	// dependencies in exactly the shape the extractor knows. Callers must deny.
	ErrInvalidInput = errors.New("bound input does not declare well-formed dependencies")
	// ErrInputMismatch reports input that is not the operation's bound input.
	// Callers must deny.
	ErrInputMismatch = errors.New("input is not the operation's bound input")
)

const (
	apiVersion20231001 = "2023-10-01-preview"
	apiVersion20250801 = "2025-08-01-preview"

	coreApplications   = "Applications.Core/applications"
	coreEnvironments   = "Applications.Core/environments"
	coreSecretStores   = "Applications.Core/secretStores"
	coreVolumes        = "Applications.Core/volumes"
	radiusEnvironments = "Radius.Core/environments"
	radiusRecipePacks  = "Radius.Core/recipePacks"
	radiusBicep        = "Radius.Core/bicepSettings"
	radiusTerraform    = "Radius.Core/terraformSettings"
	securitySecrets    = "Radius.Security/secrets"
)

var environments = []string{coreEnvironments, radiusEnvironments}

// Support names one resource type and exact API version the resolver extracts.
type Support struct {
	ResourceType string
	APIVersion   string
}

// Declarations describes references in typed routed input, not authorization or
// proof that referenced resources exist. An omitted association stays empty.
type Declarations struct {
	Application  string
	Environment  string
	Dependencies []string
}

type extractor func(body []byte, c *collector) error

type entry struct {
	Support
	extract extractor
}

// table is the complete, UCP-owned list of extractors, sorted by type then
// version. Types and versions absent from it fail closed.
var table = []entry{
	{Support{"Applications.Core/applications", apiVersion20231001}, coreApplication},
	{Support{"Applications.Core/containers", apiVersion20231001}, coreContainer},
	{Support{"Applications.Core/extenders", apiVersion20231001}, coreExtender},
	{Support{"Applications.Core/gateways", apiVersion20231001}, coreGateway},
	{Support{"Applications.Core/secretStores", apiVersion20231001}, coreSecretStore},
	{Support{"Applications.Core/volumes", apiVersion20231001}, coreVolume},
	{Support{"Applications.Dapr/configurationStores", apiVersion20231001}, portable(func(r *daprv20231001.DaprConfigurationStoreResource) (*string, *string, bool) {
		return propertyRefs(r.Properties, func(p *daprv20231001.DaprConfigurationStoreProperties) (*string, *string) {
			return p.Environment, p.Application
		})
	})},
	{Support{"Applications.Dapr/pubSubBrokers", apiVersion20231001}, portable(func(r *daprv20231001.DaprPubSubBrokerResource) (*string, *string, bool) {
		return propertyRefs(r.Properties, func(p *daprv20231001.DaprPubSubBrokerProperties) (*string, *string) {
			return p.Environment, p.Application
		})
	})},
	{Support{"Applications.Dapr/secretStores", apiVersion20231001}, portable(func(r *daprv20231001.DaprSecretStoreResource) (*string, *string, bool) {
		return propertyRefs(r.Properties, func(p *daprv20231001.DaprSecretStoreProperties) (*string, *string) {
			return p.Environment, p.Application
		})
	})},
	{Support{"Applications.Dapr/stateStores", apiVersion20231001}, portable(func(r *daprv20231001.DaprStateStoreResource) (*string, *string, bool) {
		return propertyRefs(r.Properties, func(p *daprv20231001.DaprStateStoreProperties) (*string, *string) {
			return p.Environment, p.Application
		})
	})},
	{Support{"Applications.Datastores/mongoDatabases", apiVersion20231001}, portable(func(r *dsv20231001.MongoDatabaseResource) (*string, *string, bool) {
		return propertyRefs(r.Properties, func(p *dsv20231001.MongoDatabaseProperties) (*string, *string) { return p.Environment, p.Application })
	})},
	{Support{"Applications.Datastores/redisCaches", apiVersion20231001}, portable(func(r *dsv20231001.RedisCacheResource) (*string, *string, bool) {
		return propertyRefs(r.Properties, func(p *dsv20231001.RedisCacheProperties) (*string, *string) { return p.Environment, p.Application })
	})},
	{Support{"Applications.Datastores/sqlDatabases", apiVersion20231001}, portable(func(r *dsv20231001.SQLDatabaseResource) (*string, *string, bool) {
		return propertyRefs(r.Properties, func(p *dsv20231001.SQLDatabaseProperties) (*string, *string) { return p.Environment, p.Application })
	})},
	{Support{"Applications.Messaging/rabbitMQQueues", apiVersion20231001}, portable(func(r *msgv20231001.RabbitMQQueueResource) (*string, *string, bool) {
		return propertyRefs(r.Properties, func(p *msgv20231001.RabbitMQQueueProperties) (*string, *string) { return p.Environment, p.Application })
	})},
	{Support{"Radius.Core/applications", apiVersion20250801}, radiusApplication},
	{Support{"Radius.Core/bicepSettings", apiVersion20250801}, radiusBicepSettings},
	{Support{"Radius.Core/environments", apiVersion20250801}, radiusEnvironment},
	{Support{"Radius.Core/recipePacks", apiVersion20250801}, radiusRecipePack},
	{Support{"Radius.Core/terraformSettings", apiVersion20250801}, radiusTerraformSettings},
}

// Resolver is UCP's trusted execution.DependencyResolver. It reads only the
// operation's hash-verified bound input and returns the exact canonical
// Radius resource IDs that input declares.
type Resolver struct {
	extractors map[string]extractor
}

// NewResolver returns a resolver over the built-in extractor table.
func NewResolver() *Resolver {
	extractors := make(map[string]extractor, len(table))
	for _, e := range table {
		extractors[key(e.ResourceType, e.APIVersion)] = e.extract
	}
	return &Resolver{extractors: extractors}
}

// Supported returns every resource type and exact API version with an
// extractor, sorted by type then version.
func Supported() []Support {
	supported := make([]Support, 0, len(table))
	for _, e := range table {
		supported = append(supported, e.Support)
	}
	return supported
}

func key(resourceType, apiVersion string) string {
	return strings.ToLower(resourceType) + "@" + apiVersion
}

// Dependencies returns the exact canonical resource IDs that input declares.
// input must be the operation's bound input: its hash must equal the stored
// input hash, its path must name the operation's resource, and its method must
// match the operation's action. PUT input is decoded with the resource
// provider's own versioned model. DELETE input must have no body and declares
// no dependencies. The result is non-nil, deduplicated without regard to case
// and sorted. Any error means the caller must deny.
func (r *Resolver) Dependencies(ctx context.Context, op model.Operation, input model.Input) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil || r.extractors == nil {
		return nil, fmt.Errorf("%w: resolver is not initialized", ErrUnsupported)
	}
	if !model.ValidInputHash(op.Approval.InputHash) {
		return nil, fmt.Errorf("%w: operation input hash is missing or legacy", ErrInputMismatch)
	}
	if hash, err := input.Hash(); err != nil || hash != op.Approval.InputHash {
		return nil, fmt.Errorf("%w: input hash does not match the operation", ErrInputMismatch)
	}
	id, err := canonicalID(input.Path)
	if err != nil {
		return nil, fmt.Errorf("%w: input path: %v", ErrInvalidInput, err)
	}
	var verb string
	switch input.Method {
	case http.MethodPut:
		verb = "write"
	case http.MethodDelete:
		verb = "delete"
	default:
		return nil, fmt.Errorf("%w: method %s", ErrUnsupported, input.Method)
	}
	if !model.SameID(op.Approval.ResourceID, input.Path) {
		return nil, fmt.Errorf("%w: input path does not name the operation's resource", ErrInputMismatch)
	}
	if !model.SameID(op.Approval.Action, id.Type()+"/"+verb) {
		return nil, fmt.Errorf("%w: input method does not match the operation's action", ErrInputMismatch)
	}
	declarations, err := r.inspect(input, id)
	if err != nil {
		return nil, err
	}
	return declarations.Dependencies, nil
}

// Inspect extracts declarations without an operation or authorization decision.
// Callers needing operation authority must use Dependencies, which additionally
// verifies the persisted input binding. Inspect never resolves live state.
func (r *Resolver) Inspect(ctx context.Context, input model.Input) (Declarations, error) {
	if err := ctx.Err(); err != nil {
		return Declarations{}, err
	}
	if r == nil || r.extractors == nil {
		return Declarations{}, fmt.Errorf("%w: resolver is not initialized", ErrUnsupported)
	}
	if _, err := input.Hash(); err != nil {
		return Declarations{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	id, err := canonicalID(input.Path)
	if err != nil {
		return Declarations{}, fmt.Errorf("%w: input path: %v", ErrInvalidInput, err)
	}
	return r.inspect(input, id)
}

func (r *Resolver) inspect(input model.Input, id resources.ID) (Declarations, error) {
	if input.Method != http.MethodPut && input.Method != http.MethodDelete {
		return Declarations{}, fmt.Errorf("%w: method %s", ErrUnsupported, input.Method)
	}
	extract, ok := r.extractors[key(id.Type(), input.APIVersion)]
	if !ok {
		return Declarations{}, fmt.Errorf("%w: %s at api-version %s", ErrUnsupported, id.Type(), input.APIVersion)
	}
	if input.Method == http.MethodDelete {
		if len(input.Body) > 0 {
			return Declarations{}, fmt.Errorf("%w: delete input has a body", ErrInvalidInput)
		}
		return Declarations{Dependencies: []string{}}, nil
	}
	if len(input.Body) == 0 {
		return Declarations{}, fmt.Errorf("%w: body is absent", ErrInvalidInput)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(input.Body, &object); err != nil || object == nil {
		return Declarations{}, fmt.Errorf("%w: body is not a JSON object", ErrInvalidInput)
	}
	c := &collector{ids: []string{}, seen: map[string]struct{}{}, target: id}
	if err := extract(input.Body, c); err != nil {
		return Declarations{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	if model.SameID(id.Type(), coreApplications) || model.SameID(id.Type(), "Radius.Core/applications") {
		c.application = input.Path
	}
	slices.SortFunc(c.ids, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
	return Declarations{Application: c.application, Environment: c.environment, Dependencies: c.ids}, nil
}

// canonicalID parses value as a single resource ID whose text is already
// canonical. It rejects scopes, collections, relative names and any escaped,
// reserved, whitespace or non-ASCII character.
func canonicalID(value string) (resources.ID, error) {
	if value == "" {
		return resources.ID{}, errors.New("resource ID is empty")
	}
	for i := 0; i < len(value); i++ {
		if c := value[i]; c <= ' ' || c >= 0x7f || strings.IndexByte(`%?#\`, c) >= 0 {
			return resources.ID{}, fmt.Errorf("resource ID %q has an escaped, reserved or non-ASCII character", value)
		}
	}
	id, err := resources.ParseResource(value)
	if err != nil {
		return resources.ID{}, fmt.Errorf("resource ID %q is invalid: %v", value, err)
	}
	if !id.IsResource() || id.String() != value {
		return resources.ID{}, fmt.Errorf("resource ID %q is not a canonical resource ID", value)
	}
	return id, nil
}

func isRadiusPlane(id resources.ID) bool {
	scopes := id.ScopeSegments()
	return id.IsUCPQualified() && len(scopes) > 0 && model.SameID(scopes[0].Type, radius.PlaneTypeRadius)
}

type collector struct {
	// target is the resource the body is written to.
	target      resources.ID
	ids         []string
	seen        map[string]struct{}
	application string
	environment string
}

func (c *collector) add(id string) {
	k := strings.ToLower(id)
	if _, ok := c.seen[k]; ok {
		return
	}
	c.seen[k] = struct{}{}
	c.ids = append(c.ids, id)
}

// reference records a Radius resource ID of one of the allowed types. A nil
// value is accepted only when the field is optional; an empty value is never
// accepted.
func (c *collector) reference(field string, value *string, required bool, allowed ...string) error {
	if value == nil {
		if required {
			return fmt.Errorf("%s is required", field)
		}
		return nil
	}
	id, err := canonicalID(*value)
	if err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	if !isRadiusPlane(id) {
		return fmt.Errorf("%s: %q is not a Radius resource", field, *value)
	}
	if !slices.ContainsFunc(allowed, func(t string) bool { return model.SameID(t, id.Type()) }) {
		return fmt.Errorf("%s: %q is not one of %s", field, *value, strings.Join(allowed, ", "))
	}
	c.add(*value)
	switch field {
	case "properties.application":
		c.application = *value
	case "properties.environment":
		c.environment = *value
	}
	return nil
}

// connection mirrors the container renderer: a URL is not a resource, a value
// starting with "/" must be a resource ID, and anything else is invalid. Only
// Radius-plane IDs are dependency reads; Azure and AWS IDs are validated and
// left out.
func (c *collector) connection(field string, value *string) error {
	if value == nil || *value == "" {
		return fmt.Errorf("%s is required", field)
	}
	if strings.HasPrefix(*value, "/") {
		id, err := canonicalID(*value)
		if err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
		if isRadiusPlane(id) {
			c.add(*value)
		}
		return nil
	}
	if _, err := url.ParseRequestURI(*value); err == nil {
		return nil
	}
	return fmt.Errorf("%s: %q is neither a resource ID nor a URL", field, *value)
}

func decode[T any](body []byte) (*T, error) {
	var v T
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, fmt.Errorf("body does not match the API model: %v", err)
	}
	return &v, nil
}

func validateExtensions(extensions []corev20231001.ExtensionClassification) error {
	for i, extension := range extensions {
		switch extension.(type) {
		case *corev20231001.DaprSidecarExtension, *corev20231001.KubernetesMetadataExtension,
			*corev20231001.KubernetesNamespaceExtension, *corev20231001.ManualScalingExtension:
		default:
			return fmt.Errorf("properties.extensions[%d] has an unknown or missing kind", i)
		}
	}
	return nil
}

func coreApplication(body []byte, c *collector) error {
	r, err := decode[corev20231001.ApplicationResource](body)
	if err != nil {
		return err
	}
	p := r.Properties
	if p == nil {
		return errors.New("properties is required")
	}
	if err := c.reference("properties.environment", p.Environment, true, environments...); err != nil {
		return err
	}
	return validateExtensions(p.Extensions)
}

func coreContainer(body []byte, c *collector) error {
	r, err := decode[corev20231001.ContainerResource](body)
	if err != nil {
		return err
	}
	p := r.Properties
	if p == nil {
		return errors.New("properties is required")
	}
	if err := c.reference("properties.application", p.Application, true, coreApplications); err != nil {
		return err
	}
	if err := c.reference("properties.environment", p.Environment, false, environments...); err != nil {
		return err
	}
	for _, name := range sortedKeys(p.Connections) {
		field := "properties.connections." + name + ".source"
		connection := p.Connections[name]
		if connection == nil {
			return fmt.Errorf("properties.connections.%s is null", name)
		}
		if err := c.connection(field, connection.Source); err != nil {
			return err
		}
	}
	if p.Container == nil {
		return errors.New("properties.container is required")
	}
	for _, name := range sortedKeys(p.Container.Env) {
		variable := p.Container.Env[name]
		if variable == nil {
			return fmt.Errorf("properties.container.env.%s is null", name)
		}
		if variable.ValueFrom == nil {
			continue
		}
		ref := variable.ValueFrom.SecretRef
		if ref == nil {
			return fmt.Errorf("properties.container.env.%s.valueFrom.secretRef is required", name)
		}
		field := "properties.container.env." + name + ".valueFrom.secretRef.source"
		if ref.Source == nil || *ref.Source == "" {
			return fmt.Errorf("%s is required", field)
		}
		if !strings.HasPrefix(*ref.Source, "/") {
			// A Kubernetes secret name in the target namespace, not a resource.
			continue
		}
		if err := c.reference(field, ref.Source, true, coreSecretStores); err != nil {
			return err
		}
	}
	for _, name := range sortedKeys(p.Container.Volumes) {
		field := "properties.container.volumes." + name
		switch v := p.Container.Volumes[name].(type) {
		case *corev20231001.PersistentVolume:
			if err := c.reference(field+".source", v.Source, true, coreVolumes); err != nil {
				return err
			}
		case *corev20231001.EphemeralVolume:
		default:
			return fmt.Errorf("%s is null or has an unknown or missing kind", field)
		}
	}
	return validateExtensions(p.Extensions)
}

func coreGateway(body []byte, c *collector) error {
	r, err := decode[corev20231001.GatewayResource](body)
	if err != nil {
		return err
	}
	p := r.Properties
	if p == nil {
		return errors.New("properties is required")
	}
	if err := c.reference("properties.application", p.Application, true, coreApplications); err != nil {
		return err
	}
	if err := c.reference("properties.environment", p.Environment, false, environments...); err != nil {
		return err
	}
	if p.TLS != nil {
		return c.reference("properties.tls.certificateFrom", p.TLS.CertificateFrom, false, coreSecretStores)
	}
	return nil
}

func coreVolume(body []byte, c *collector) error {
	r, err := decode[corev20231001.VolumeResource](body)
	if err != nil {
		return err
	}
	p, ok := r.Properties.(*corev20231001.AzureKeyVaultVolumeProperties)
	if !ok {
		return errors.New("properties is null or has an unknown or missing kind")
	}
	if err := c.reference("properties.application", p.Application, true, coreApplications); err != nil {
		return err
	}
	return c.reference("properties.environment", p.Environment, false, environments...)
}

func coreSecretStore(body []byte, c *collector) error {
	r, err := decode[corev20231001.SecretStoreResource](body)
	if err != nil {
		return err
	}
	p := r.Properties
	if p == nil {
		return errors.New("properties is required")
	}
	if err := c.reference("properties.application", p.Application, false, coreApplications); err != nil {
		return err
	}
	return c.reference("properties.environment", p.Environment, false, environments...)
}

func coreExtender(body []byte, c *collector) error {
	return portable(func(r *corev20231001.ExtenderResource) (*string, *string, bool) {
		return propertyRefs(r.Properties, func(p *corev20231001.ExtenderProperties) (*string, *string) { return p.Environment, p.Application })
	})(body, c)
}

// portable extracts the environment (required) and application (optional)
// that every portable resource declares. refs reports false when properties
// is absent.
func portable[T any](refs func(*T) (environment, application *string, ok bool)) extractor {
	return func(body []byte, c *collector) error {
		r, err := decode[T](body)
		if err != nil {
			return err
		}
		environment, application, ok := refs(r)
		if !ok {
			return errors.New("properties is required")
		}
		if err := c.reference("properties.environment", environment, true, environments...); err != nil {
			return err
		}
		return c.reference("properties.application", application, false, coreApplications)
	}
}

func propertyRefs[P any](p *P, refs func(*P) (*string, *string)) (*string, *string, bool) {
	if p == nil {
		return nil, nil, false
	}
	environment, application := refs(p)
	return environment, application, true
}

func radiusApplication(body []byte, c *collector) error {
	r, err := decode[corev20250801.ApplicationResource](body)
	if err != nil {
		return err
	}
	if r.Properties == nil {
		return errors.New("properties is required")
	}
	return c.reference("properties.environment", r.Properties.Environment, true, environments...)
}

func radiusEnvironment(body []byte, c *collector) error {
	r, err := decode[corev20250801.EnvironmentResource](body)
	if err != nil {
		return err
	}
	p := r.Properties
	if p == nil {
		return errors.New("properties is required")
	}
	for i, pack := range p.RecipePacks {
		// The environments frontend resolves a bare pack name, one without
		// "/", against the environment's own plane and resource group.
		if pack != nil && *pack != "" && !strings.Contains(*pack, "/") {
			resolved := c.target.RootScope() + "/providers/" + radiusRecipePacks + "/" + *pack
			pack = &resolved
		}
		if err := c.reference(fmt.Sprintf("properties.recipePacks[%d]", i), pack, true, radiusRecipePacks); err != nil {
			return err
		}
	}
	if err := c.reference("properties.bicepSettings", p.BicepSettings, false, radiusBicep); err != nil {
		return err
	}
	return c.reference("properties.terraformSettings", p.TerraformSettings, false, radiusTerraform)
}

func radiusBicepSettings(body []byte, c *collector) error {
	r, err := decode[corev20250801.BicepSettingsResource](body)
	if err != nil {
		return err
	}
	p := r.Properties
	if p == nil {
		return errors.New("properties is required")
	}
	for _, name := range sortedKeys(p.RegistryAuthentications) {
		auth := p.RegistryAuthentications[name]
		field := "properties.registryAuthentications." + name
		if auth == nil {
			return fmt.Errorf("%s is null", field)
		}
		if err := c.reference(field+".basicAuthSecretId", auth.BasicAuthSecretID, false, securitySecrets); err != nil {
			return err
		}
	}
	return nil
}

func radiusTerraformSettings(body []byte, c *collector) error {
	r, err := decode[corev20250801.TerraformSettingsResource](body)
	if err != nil {
		return err
	}
	p := r.Properties
	if p == nil {
		return errors.New("properties is required")
	}
	if p.Terraformrc == nil {
		return nil
	}
	for _, host := range sortedKeys(p.Terraformrc.Credentials) {
		credential := p.Terraformrc.Credentials[host]
		field := "properties.terraformrc.credentials." + host
		if credential == nil {
			return fmt.Errorf("%s is null", field)
		}
		if err := c.reference(field+".secret", credential.Secret, false, securitySecrets); err != nil {
			return err
		}
	}
	return nil
}

func radiusRecipePack(body []byte, _ *collector) error {
	r, err := decode[corev20250801.RecipePackResource](body)
	if err != nil {
		return err
	}
	if r.Properties == nil {
		return errors.New("properties is required")
	}
	for _, name := range sortedKeys(r.Properties.Recipes) {
		if r.Properties.Recipes[name] == nil {
			return fmt.Errorf("properties.recipes.%s is null", name)
		}
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
