// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package preflight

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// AzureMetadataHeader carries the Azure subscription and resource group
// metadata UCP read for a preflight. Preflight runs before any lease, so the
// deployment engine has no credential to read ARM with; in enforce it reads
// this metadata only from UCP's authenticated call, and fails a preflight that
// needs a pair UCP did not supply. UCP sets it only on its own preflight
// request and removes it from every request it receives.
const AzureMetadataHeader = "X-Radius-Azure-Metadata"

// maxAzureMetadataHeader is the longest header value the engine accepts.
const maxAzureMetadataHeader = 64 * 1024

const azureResourceGroupType = "Microsoft.Resources/resourceGroups"

// AzureScope is the Azure subscription and resource group a deployment's
// AzureResourceManager provider configuration names, as the request spells
// them.
type AzureScope struct {
	SubscriptionID    string `json:"subscriptionId"`
	ResourceGroupName string `json:"resourceGroupName"`
}

// AzureTarget is the metadata of one subscription and resource group, built
// from ARM's responses exactly as the deployment engine builds it when it
// reads ARM itself, so preflight and the leased deployment expand the same
// objects. SubscriptionID and ResourceGroupName are the names the deployment
// requested; the other values are ARM's.
type AzureTarget struct {
	SubscriptionID    string             `json:"subscriptionId"`
	ResourceGroupName string             `json:"resourceGroupName"`
	TenantID          string             `json:"tenantId"`
	Subscription      AzureSubscription  `json:"subscription"`
	ResourceGroup     AzureResourceGroup `json:"resourceGroup"`
}

// AzureSubscription is ARM's subscription. A nil DisplayName is null.
type AzureSubscription struct {
	ID          string  `json:"id"`
	DisplayName *string `json:"displayName"`
}

// AzureResourceGroup is ARM's resource group. A nil ManagedBy or Tags is null,
// which the engine reads as ARM's default.
type AzureResourceGroup struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Location  string            `json:"location"`
	ManagedBy *string           `json:"managedBy"`
	Tags      map[string]string `json:"tags"`
	Type      string            `json:"type"`
}

// Scope returns the subscription and resource group t describes.
func (t AzureTarget) Scope() AzureScope {
	return AzureScope{SubscriptionID: t.SubscriptionID, ResourceGroupName: t.ResourceGroupName}
}

// MaxAzureMetadataTargets bounds the subscription and resource group pairs
// UCP reads and sends for one preflight.
const MaxAzureMetadataTargets = 16

// SameScope reports whether a and b name the same pair. ARM compares the
// names without regard to case.
func (a AzureScope) SameScope(b AzureScope) bool {
	return strings.EqualFold(a.SubscriptionID, b.SubscriptionID) && strings.EqualFold(a.ResourceGroupName, b.ResourceGroupName)
}

// EncodeAzureMetadata returns the AzureMetadataHeader value for targets, in
// order: base64url without padding of the UTF-8 JSON
// {"version":1,"targets":[...]}. It rejects what the engine would reject: no
// target, a pair given twice, an empty required value, ARM IDs that do not
// name the requested subscription and resource group, or another resource
// type.
func EncodeAzureMetadata(targets ...AzureTarget) (string, error) {
	if len(targets) == 0 || len(targets) > MaxAzureMetadataTargets {
		return "", fmt.Errorf("Azure metadata requires 1 to %d targets", MaxAzureMetadataTargets)
	}
	for i, target := range targets {
		if err := validTarget(target); err != nil {
			return "", err
		}
		for _, earlier := range targets[:i] {
			if earlier.Scope().SameScope(target.Scope()) {
				return "", errors.New("Azure metadata names a subscription and resource group twice")
			}
		}
	}
	data, err := json.Marshal(struct {
		Version int           `json:"version"`
		Targets []AzureTarget `json:"targets"`
	}{Version: 1, Targets: targets})
	if err != nil {
		return "", err
	}
	value := base64.RawURLEncoding.EncodeToString(data)
	if len(value) > maxAzureMetadataHeader {
		return "", errors.New("Azure metadata is too large")
	}
	return value, nil
}

func validTarget(target AzureTarget) error {
	for name, value := range map[string]string{
		"subscriptionId": target.SubscriptionID, "resourceGroupName": target.ResourceGroupName,
		"tenantId": target.TenantID, "subscription.id": target.Subscription.ID,
		"resourceGroup.id": target.ResourceGroup.ID, "resourceGroup.name": target.ResourceGroup.Name,
		"resourceGroup.location": target.ResourceGroup.Location, "resourceGroup.type": target.ResourceGroup.Type,
	} {
		if value == "" {
			return fmt.Errorf("Azure metadata requires %s", name)
		}
	}
	if !strings.EqualFold(target.Subscription.ID, "/subscriptions/"+target.SubscriptionID) {
		return errors.New("Azure metadata subscription id does not name the requested subscription")
	}
	if !strings.EqualFold(target.ResourceGroup.Name, target.ResourceGroupName) ||
		!strings.EqualFold(target.ResourceGroup.ID, "/subscriptions/"+target.SubscriptionID+"/resourceGroups/"+target.ResourceGroupName) {
		return errors.New("Azure metadata resource group does not name the requested resource group")
	}
	if !strings.EqualFold(target.ResourceGroup.Type, azureResourceGroupType) {
		return errors.New("Azure metadata resource group has another type")
	}
	return nil
}

// AzureMetadataRequiredError is the engine's 400 response naming the
// subscription and resource group pairs a preflight needs metadata for:
// error.details[0].code AzureMetadataRequired with an additionalInfo entry of
// type RadiusAzureMetadataTargets whose info is {"version":1,"targets":[...]}.
type AzureMetadataRequiredError struct {
	Targets []AzureScope
}

// Error implements error.
func (e *AzureMetadataRequiredError) Error() string {
	return fmt.Sprintf("deployment preflight requires Azure metadata for %d resource groups", len(e.Targets))
}

// azureMetadataRequired decodes an AzureMetadataRequiredError from a 400
// response body, or returns nil when the body is not exactly that shape.
func azureMetadataRequired(data []byte) *AzureMetadataRequiredError {
	var body struct {
		Error struct {
			Details []struct {
				Code           string `json:"code"`
				AdditionalInfo []struct {
					Type string          `json:"type"`
					Info json.RawMessage `json:"info"`
				} `json:"additionalInfo"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &body) != nil || len(body.Error.Details) == 0 || body.Error.Details[0].Code != "AzureMetadataRequired" {
		return nil
	}
	var info json.RawMessage
	for _, entry := range body.Error.Details[0].AdditionalInfo {
		if entry.Type == "RadiusAzureMetadataTargets" {
			if info != nil {
				return nil
			}
			info = entry.Info
		}
	}
	var targets struct {
		Version int          `json:"version"`
		Targets []AzureScope `json:"targets"`
	}
	decoder := json.NewDecoder(bytes.NewReader(info))
	decoder.DisallowUnknownFields()
	if info == nil || decoder.Decode(&targets) != nil || targets.Version != 1 ||
		len(targets.Targets) == 0 || len(targets.Targets) > MaxAzureMetadataTargets {
		return nil
	}
	out := make([]AzureScope, 0, len(targets.Targets))
	for _, target := range targets.Targets {
		if !azureName(target.SubscriptionID) || !azureName(target.ResourceGroupName) {
			return nil
		}
		if !slices.ContainsFunc(out, target.SameScope) {
			out = append(out, target)
		}
	}
	return &AzureMetadataRequiredError{Targets: out}
}

// azureName reports whether name can be one segment of an ARM resource
// group ID: 1 to 90 characters, none a path, query, escape or control
// character, and not a dot segment.
func azureName(name string) bool {
	if name == "" || len(name) > 90 || name == "." || name == ".." {
		return false
	}
	return !strings.ContainsFunc(name, func(r rune) bool {
		return r <= ' ' || r == 0x7f || strings.ContainsRune(`/\?#%`, r)
	})
}
