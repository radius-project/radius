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

package initializer

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/cli/manifest"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/hosting"
	"github.com/radius-project/radius/pkg/defaults"
	"github.com/radius-project/radius/pkg/to"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// Service implements the hosting.Service interface for registering manifests.
type Service struct {
	options *ucp.Options
}

var _ hosting.Service = (*Service)(nil)

// NewService creates a server to register manifests.
func NewService(options *ucp.Options) *Service {
	return &Service{
		options: options,
	}
}

// Name gets this service name.
func (s *Service) Name() string {
	return "initializer"
}

func (w *Service) Run(ctx context.Context) error {
	logger := ucplog.FromContextOrDiscard(ctx)

	manifestDir := w.options.Config.Initialization.ManifestDirectory
	if manifestDir == "" {
		logger.Info("No manifest directory specified, initialization is complete")
		return nil
	}

	if _, err := os.Stat(manifestDir); os.IsNotExist(err) {
		return fmt.Errorf("manifest directory does not exist: %w", err)
	} else if err != nil {
		return fmt.Errorf("error checking manifest directory: %w", err)
	}

	dbClient, err := w.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return fmt.Errorf("failed to get database client: %w", err)
	}

	files, err := os.ReadDir(manifestDir)
	if err != nil {
		return fmt.Errorf("failed to read manifest directory: %w", err)
	}

	// Read and validate all manifest files, then merge by namespace so that
	// multiple per-type files sharing a namespace (e.g., containers.yaml and
	// persistentVolumes.yaml both under Radius.Compute) are registered as a
	// single resource provider with all types. This makes the on-disk manifest
	// directory the source of truth for the database.
	merged := map[string]*manifest.ResourceProvider{}
	for _, fileInfo := range files {
		if fileInfo.IsDir() {
			continue
		}

		filePath := filepath.Join(manifestDir, fileInfo.Name())

		if strings.EqualFold(filepath.Ext(fileInfo.Name()), ".svg") {
			continue
		}

		logger.Info("Loading manifest", "file", filePath)

		rp, err := manifest.ValidateManifest(ctx, filePath)
		if err != nil {
			return fmt.Errorf("failed to validate manifest %s: %w", filePath, err)
		}

		for typeName, resourceType := range rp.Types {
			icon, err := loadTypeIcon(manifestDir, typeName)
			if err != nil {
				return fmt.Errorf("failed to load icon for %s/%s: %w", rp.Namespace, typeName, err)
			}
			if icon != nil {
				resourceType.Icon = icon
			}
		}

		existing, ok := merged[rp.Namespace]
		if !ok {
			merged[rp.Namespace] = rp
			continue
		}

		// Merge types from this file into the existing provider for this
		// namespace. Error if a type appears in multiple files.
		for typeName := range rp.Types {
			if _, exists := existing.Types[typeName]; exists {
				return fmt.Errorf("duplicate resource type %s/%s found in multiple manifest files", rp.Namespace, typeName)
			}
		}
		maps.Copy(existing.Types, rp.Types)

		// Preserve location from whichever file specifies one. If multiple
		// files set a location, the later file wins.
		if len(rp.Location) > 0 {
			existing.Location = rp.Location
		}
	}

	if w.options.Config.Routing.AuthenticateDeploymentEngine {
		if rp, ok := merged[deploymentEngineNamespace]; ok {
			endpoint, err := deploymentEngineEndpoint(w.options.Config)
			if err != nil {
				return err
			}
			rp.Location = map[string]string{v1.LocationGlobal: endpoint}
		}
	}

	// Register each merged provider.
	for _, rp := range merged {
		logger.Info("Registering manifest", "namespace", rp.Namespace, "types", len(rp.Types))
		if err := hydrateBuiltInResourceProviderMetadata(rp); err != nil {
			return fmt.Errorf("failed to hydrate built-in resource provider metadata for namespace %s: %w", rp.Namespace, err)
		}

		if err := registerResourceProviderDirect(ctx, dbClient, "local", *rp); err != nil {
			return fmt.Errorf("failed to register manifest for namespace %s: %w", rp.Namespace, err)
		}
	}

	logger.Info("Successfully registered manifests", "directory", manifestDir)
	return nil
}

const deploymentEngineNamespace = "Microsoft.Resources"

// deploymentEngineEndpoint returns the engine endpoint configured on the local Radius plane. The
// manifest keeps the address earlier releases registered, so only opted-in installs, whose engine
// authenticates UCP, move to the release-namespace endpoint the downstream transport recognizes.
func deploymentEngineEndpoint(config *ucp.Config) (string, error) {
	var local *ucp.Plane
	for i := range config.Initialization.Planes {
		plane := &config.Initialization.Planes[i]
		if model.SameID(plane.ID, "/planes/radius/local") {
			if local != nil {
				return "", fmt.Errorf("routing.authenticateDeploymentEngine declares /planes/radius/local more than once")
			}
			local = plane
		}
	}
	if local != nil {
		endpoint, ambiguous := ucp.EngineEndpoint(*local)
		if ambiguous {
			return "", fmt.Errorf("routing.authenticateDeploymentEngine: /planes/radius/local declares %s under more than one spelling", deploymentEngineNamespace)
		}
		if endpoint != "" {
			return endpoint, nil
		}
	}
	return "", fmt.Errorf("routing.authenticateDeploymentEngine requires a %s endpoint on /planes/radius/local", deploymentEngineNamespace)
}

// loadTypeIcon looks for <manifestDir>/<typeName>.svg and, when present,
// returns its UTF-8 bytes as a string pointer after validating them
// with datamodel.ValidateIcon. When no such file exists, it returns
// (nil, nil) so the caller treats the type as icon-less.
func loadTypeIcon(manifestDir, typeName string) (*string, error) {
	iconPath := filepath.Join(manifestDir, typeName+".svg")
	bytes, err := os.ReadFile(iconPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read icon file %s: %w", iconPath, err)
	}
	if err := datamodel.ValidateIcon(bytes); err != nil {
		return nil, fmt.Errorf("invalid icon file %s: %w", iconPath, err)
	}
	return to.Ptr(string(bytes)), nil
}

// registerResourceProviderDirect writes the metadata of a built-in resource provider directly to the database,
// bypassing the HTTP API and async operation queue.
//
// It runs on every start, so the records usually exist already. The release owns the resource types in its manifests
// and the location address, so those are overwritten. The provider, location and summary records also hold what users
// added to the namespace, so those records are updated in place. See userTypeEntries.
func registerResourceProviderDirect(ctx context.Context, dbClient database.Client, planeName string, rp manifest.ResourceProvider) error {
	// Determine location name and address
	locationName := v1.LocationGlobal
	var address *string
	for name, addr := range rp.Location {
		locationName = name
		if addr != "" {
			address = &addr
		}
		break
	}

	scope := "/planes/radius/" + planeName + "/providers/System.Resources"
	rpID := scope + "/resourceProviders/" + rp.Namespace
	summaryID := scope + "/resourceProviderSummaries/" + rp.Namespace

	// Build the location and summary entries while iterating
	locationResourceTypes := map[string]datamodel.LocationResourceTypeConfiguration{}
	summaryResourceTypes := map[string]datamodel.ResourceProviderSummaryPropertiesResourceType{}

	// 1. Save ResourceTypes and APIVersions
	for typeName, resourceType := range rp.Types {
		typeID := rpID + "/resourceTypes/" + typeName

		var iconHash *string
		if resourceType.Icon != nil {
			sum := sha256.Sum256([]byte(*resourceType.Icon))
			iconHash = to.Ptr(hex.EncodeToString(sum[:]))
		} else {
			// Substitute the product default icon's hash so every type in the
			// registry has a non-nil iconHash.  DefaultIconHash returns nil
			// when the embedded default failed to load — Icons are cosmetic,
			// so we leave iconHash unset rather than fail registration.
			iconHash = defaults.DefaultIconHash()
		}

		typeModel := datamodel.ResourceType{
			ID:                     typeID,
			Name:                   typeName,
			Type:                   datamodel.ResourceTypeResourceType,
			AsyncProvisioningState: v1.ProvisioningStateSucceeded,
			Properties: datamodel.ResourceTypeProperties{
				Capabilities:      resourceType.Capabilities,
				DefaultAPIVersion: resourceType.DefaultAPIVersion,
				Description:       resourceType.Description,
				Icon:              resourceType.Icon,
				IconHash:          iconHash,
			},
		}

		if err := saveResource(ctx, dbClient, typeID, typeModel); err != nil {
			return fmt.Errorf("failed to save resource type %s/%s: %w", rp.Namespace, typeName, err)
		}

		apiVersions := []datamodel.APIVersion{}
		for apiVersionName, apiVersion := range resourceType.APIVersions {
			avID := typeID + "/apiVersions/" + apiVersionName

			schema, _ := apiVersion.Schema.(map[string]any)
			avModel := datamodel.APIVersion{
				ID:                     avID,
				Name:                   apiVersionName,
				Type:                   datamodel.APIVersionResourceType,
				AsyncProvisioningState: v1.ProvisioningStateSucceeded,
				Properties: datamodel.APIVersionProperties{
					Schema: schema,
				},
			}

			if err := saveResource(ctx, dbClient, avID, avModel); err != nil {
				return fmt.Errorf("failed to save API version %s/%s@%s: %w", rp.Namespace, typeName, apiVersionName, err)
			}

			apiVersions = append(apiVersions, avModel)
		}

		locationResourceTypes[typeName] = newLocationEntry(typeModel, apiVersions)
		summaryResourceTypes[typeName] = newSummaryEntry(typeModel, apiVersions)
	}

	// 2. Save Location, before the summary: a type that the summary does not list is what marks it as lost.
	locationID := rpID + "/locations/" + locationName
	leftOut, err := updateResourceTypes(ctx, dbClient, rpID, summaryID, locationID, nil, locationResourceTypes, newLocationEntry,
		func(location *datamodel.Location) *map[string]datamodel.LocationResourceTypeConfiguration {
			location.ID = locationID
			location.Name = locationName
			location.Type = datamodel.LocationResourceType
			location.AsyncProvisioningState = v1.ProvisioningStateSucceeded
			location.Properties.Address = address
			return &location.Properties.ResourceTypes
		})
	if err != nil {
		return fmt.Errorf("failed to save location %s/%s: %w", rp.Namespace, locationName, err)
	}

	// 3. Save ResourceProviderSummary, without the types that the location left out: a later start restores a type only
	// if neither record lists it.
	_, err = updateResourceTypes(ctx, dbClient, rpID, summaryID, summaryID, leftOut, summaryResourceTypes, newSummaryEntry,
		func(summary *datamodel.ResourceProviderSummary) *map[string]datamodel.ResourceProviderSummaryPropertiesResourceType {
			summary.ID = summaryID
			summary.Name = rp.Namespace
			summary.Type = datamodel.ResourceProviderSummaryResourceType
			if summary.Properties.Locations == nil {
				summary.Properties.Locations = map[string]datamodel.ResourceProviderSummaryPropertiesLocation{}
			}
			summary.Properties.Locations[locationName] = datamodel.ResourceProviderSummaryPropertiesLocation{}
			return &summary.Properties.ResourceTypes
		})
	if err != nil {
		return fmt.Errorf("failed to save resource provider summary %s: %w", rp.Namespace, err)
	}

	// 4. Save ResourceProvider last. Once it exists, `rad resource-type create` expects the other records to exist too.
	err = updateRecord(ctx, dbClient, rpID, func(resourceProvider *datamodel.ResourceProvider) error {
		resourceProvider.ID = rpID
		resourceProvider.Name = rp.Namespace
		resourceProvider.Type = datamodel.ResourceProviderResourceType
		resourceProvider.Location = locationName
		resourceProvider.AsyncProvisioningState = v1.ProvisioningStateSucceeded
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to save resource provider %s: %w", rp.Namespace, err)
	}

	return nil
}

// newLocationEntry returns the entry that a location lists for resourceType.
func newLocationEntry(_ datamodel.ResourceType, apiVersions []datamodel.APIVersion) datamodel.LocationResourceTypeConfiguration {
	entry := datamodel.LocationResourceTypeConfiguration{APIVersions: map[string]datamodel.LocationAPIVersionConfiguration{}}
	for _, apiVersion := range apiVersions {
		entry.APIVersions[apiVersion.Name] = datamodel.LocationAPIVersionConfiguration{}
	}
	return entry
}

// newSummaryEntry returns the entry that a resource provider summary lists for resourceType.
func newSummaryEntry(resourceType datamodel.ResourceType, apiVersions []datamodel.APIVersion) datamodel.ResourceProviderSummaryPropertiesResourceType {
	entry := datamodel.ResourceProviderSummaryPropertiesResourceType{
		DefaultAPIVersion: resourceType.Properties.DefaultAPIVersion,
		Capabilities:      resourceType.Properties.Capabilities,
		Description:       resourceType.Properties.Description,
		APIVersions:       map[string]datamodel.ResourceProviderSummaryPropertiesAPIVersion{},
		Icon:              resourceType.Properties.Icon,
		IconHash:          resourceType.Properties.IconHash,
	}
	for _, apiVersion := range apiVersions {
		entry.APIVersions[apiVersion.Name] = datamodel.ResourceProviderSummaryPropertiesAPIVersion{Schema: apiVersion.Properties.Schema}
	}
	return entry
}

// updateResourceTypes updates the location or summary record with the given id so that it lists the built-in resource
// types and the ones that users added, except for leftOut. update sets the other fields and returns the record's
// resource types.
//
// If the record is too large to store, the largest user types are left out until it fits, because failing would stop
// UCP on every start. Their own records stay, so a later start lists them again once they fit. Every other error is
// returned, so that a database problem never removes a user's type. The result names the types that were left out.
func updateResourceTypes[T any, E any](ctx context.Context, dbClient database.Client, rpID string, summaryID string, id string, leftOut []string, builtIn map[string]E, newEntry func(datamodel.ResourceType, []datamodel.APIVersion) E, update func(record *T) *map[string]E) ([]string, error) {
	var tooLarge error
	var checked bool
	for {
		var userTypes map[string]E
		var restored bool
		err := updateRecord(ctx, dbClient, id, func(record *T) error {
			resourceTypes := update(record)

			var err error
			userTypes, err = userTypeEntries(ctx, dbClient, rpID, summaryID, builtIn, *resourceTypes, newEntry)
			if err != nil {
				return err
			}
			for _, name := range leftOut {
				if key, _, ok := findResourceType(userTypes, name); ok {
					delete(userTypes, key)
				}
			}

			restored = false
			for name := range userTypes {
				if _, ok := (*resourceTypes)[name]; !ok {
					restored = true
				}
			}
			*resourceTypes = maps.Clone(builtIn)
			maps.Copy(*resourceTypes, userTypes)
			return nil
		})
		if errors.Is(err, &database.ErrTooLarge{}) && len(userTypes) > 0 {
			tooLarge = err
			leftOut = append(leftOut, largestEntry(userTypes))
			continue
		}
		if err == nil && restored && !checked {
			// A type deleted since it was read did not change this record, which did not list it yet. Now that it does,
			// update the record once more to remove the type.
			checked = true
			continue
		}

		if err == nil && tooLarge != nil {
			ucplog.FromContextOrDiscard(ctx).Error(tooLarge, "Left out resource types that users added, because the record that lists them is too large. Delete some of them or shorten their descriptions and schemas, then restart UCP",
				"resourceProvider", rpID, "record", id, "resourceTypes", leftOut)
		}
		return leftOut, err
	}
}

// largestEntry returns the name of the entry that takes the most space, counting its name.
func largestEntry[E any](entries map[string]E) string {
	size := func(name string) int {
		data, _ := json.Marshal(map[string]E{name: entries[name]}) // The entries come from stored JSON, so this cannot fail.
		return len(data)
	}
	return slices.MaxFunc(slices.Sorted(maps.Keys(entries)), func(a, b string) int {
		return cmp.Compare(size(a), size(b))
	})
}

// userTypeEntries returns an entry for each resource type that users added to the provider and that is not built in.
//
// A user's type keeps its entry in stored. A type without one was lost if the summary does not list it either, which
// is how releases that removed user types at startup left it, so newEntry builds its entry from its own records. That
// needs a Succeeded type: a create or delete that is in progress or failed has not listed the type or has removed it.
func userTypeEntries[E any](ctx context.Context, dbClient database.Client, rpID string, summaryID string, builtIn map[string]E, stored map[string]E, newEntry func(datamodel.ResourceType, []datamodel.APIVersion) E) (map[string]E, error) {
	userTypes, err := listUserResources[datamodel.ResourceType](ctx, dbClient, rpID, datamodel.ResourceTypeResourceType)
	if err != nil {
		return nil, err
	}

	entries := map[string]E{}
	for _, userType := range userTypes {
		if _, _, ok := findResourceType(builtIn, userType.Name); ok {
			continue
		}
		if name, entry, ok := findResourceType(stored, userType.Name); ok {
			entries[name] = entry
			continue
		}
		if userType.AsyncProvisioningState != v1.ProvisioningStateSucceeded {
			continue
		}

		summary, _, err := readRecord[datamodel.ResourceProviderSummary](ctx, dbClient, summaryID)
		if err != nil {
			return nil, err
		}
		if _, _, ok := findResourceType(summary.Properties.ResourceTypes, userType.Name); ok {
			continue
		}
		apiVersions, err := listUserResources[datamodel.APIVersion](ctx, dbClient, rpID+"/resourceTypes/"+userType.Name, datamodel.APIVersionResourceType)
		if err != nil {
			return nil, err
		}
		entries[userType.Name] = newEntry(userType, apiVersions)
	}
	return entries, nil
}

// findResourceType returns the key and entry of a resource type. Resource type names are case-insensitive.
func findResourceType[E any](entries map[string]E, name string) (string, E, bool) {
	entry, ok := entries[name]
	if ok {
		return name, entry, true
	}
	for key, entry := range entries {
		if strings.EqualFold(key, name) {
			return key, entry, true
		}
	}
	return "", entry, false
}

// listUserResources returns the resources of the given type under parentID that were last written through the API,
// which is how users add them.
//
// Every API write sets UpdatedAPIVersion, and the records that the initializer saves must leave it empty: that is what
// tells a user's type from a built-in type that the release no longer ships. Releases before v0.57 registered built-in
// types through the API as well, but v0.57 rewrote those records and upgrades go one minor version at a time.
func listUserResources[T any, P interface {
	*T
	v1.ResourceDataModel
}](ctx context.Context, dbClient database.Client, parentID string, resourceType string) ([]T, error) {
	parent, err := resources.ParseResource(parentID)
	if err != nil {
		return nil, err
	}

	result, err := dbClient.Query(ctx, database.Query{
		RootScope:          parent.RootScope(),
		ResourceType:       resourceType,
		RoutingScopePrefix: parent.RoutingScope(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list %s of %s: %w", resourceType, parentID, err)
	}

	userResources := []T{}
	for _, item := range result.Items {
		var resource T
		if err := item.As(&resource); err != nil {
			// The API cannot use this record either, so do not let it stop UCP from starting.
			ucplog.FromContextOrDiscard(ctx).Error(err, "Skipped a resource type record that cannot be read", "record", item.ID)
			continue
		}
		if P(&resource).GetBaseResource().UpdatedAPIVersion != "" {
			userResources = append(userResources, resource)
		}
	}
	return userResources, nil
}

// saveResource overwrites a record that only the release writes.
func saveResource(ctx context.Context, dbClient database.Client, id string, data any) error {
	return dbClient.Save(ctx, &database.Object{
		ID:   id,
		Data: data,
	})
}

// maxUpdateAttempts bounds the optimistic retries of updateRecord. Each retry follows a write by an API request or by
// another UCP replica that is starting, so the bound is only reached under sustained contention.
const maxUpdateAttempts = 16

// updateRecord applies update to the stored record, or to an empty one if there is none, and saves the result. If the
// record changes before it is saved, updateRecord reads it again and starts over, so it never discards a write by an
// API request or another replica.
func updateRecord[T any](ctx context.Context, dbClient database.Client, id string, update func(record *T) error) error {
	for range maxUpdateAttempts {
		record, unchanged, err := readRecord[T](ctx, dbClient, id)
		if err != nil {
			return err
		}
		if err := update(record); err != nil {
			return err
		}

		err = dbClient.Save(ctx, &database.Object{ID: id, Data: record}, unchanged)
		if !errors.Is(err, &database.ErrConcurrency{}) {
			return err
		}
	}
	return fmt.Errorf("%s kept changing while it was being updated", id)
}

// readRecord returns the stored record, or an empty one if there is none, and the option that makes a save fail if the
// record has changed since. A record that cannot be decoded is returned as empty, so that startup replaces it.
func readRecord[T any](ctx context.Context, dbClient database.Client, id string) (*T, database.SaveOptions, error) {
	obj, err := dbClient.Get(ctx, id)
	if errors.Is(err, &database.ErrNotFound{}) {
		return new(T), database.WithCreateOnly(), nil
	} else if err != nil {
		return nil, nil, err
	}

	record := new(T)
	if err := obj.As(record); err != nil {
		ucplog.FromContextOrDiscard(ctx).Error(err, "Replacing a record that cannot be read", "record", id)
		record = new(T)
	}
	return record, database.WithETag(obj.ETag), nil
}
