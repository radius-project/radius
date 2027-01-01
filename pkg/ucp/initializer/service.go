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
	"context"
	"crypto/sha256"
	"encoding/hex"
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

// registerResourceProviderDirect writes resource provider metadata directly to the database,
// bypassing the HTTP API and async operation queue. This is used during server initialization
// where the resources are known to not exist yet.
func registerResourceProviderDirect(ctx context.Context, dbClient database.Client, planeName string, rp manifest.ResourceProvider) error {
	rootScope := "/planes/radius/" + planeName

	// Determine location name and address
	locationName := v1.LocationGlobal
	var address string
	for name, addr := range rp.Location {
		locationName = name
		address = addr
		break
	}

	rpID := rootScope + "/providers/System.Resources/resourceProviders/" + rp.Namespace

	// 1. Save ResourceProvider
	rpModel := &datamodel.ResourceProvider{
		ID:                     rpID,
		Name:                   rp.Namespace,
		Type:                   datamodel.ResourceProviderResourceType,
		Location:               locationName,
		AsyncProvisioningState: v1.ProvisioningStateSucceeded,
	}

	if err := saveResource(ctx, dbClient, rpID, rpModel); err != nil {
		return fmt.Errorf("failed to save resource provider %s: %w", rp.Namespace, err)
	}

	// Build summary while iterating
	summaryResourceTypes := map[string]datamodel.ResourceProviderSummaryPropertiesResourceType{}

	// 2. Save ResourceTypes and APIVersions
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

		typeModel := &datamodel.ResourceType{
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

		summaryAPIVersions := map[string]datamodel.ResourceProviderSummaryPropertiesAPIVersion{}

		for apiVersionName, apiVersion := range resourceType.APIVersions {
			avID := typeID + "/apiVersions/" + apiVersionName

			schema, _ := apiVersion.Schema.(map[string]any)
			avModel := &datamodel.APIVersion{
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

			summaryAPIVersions[apiVersionName] = datamodel.ResourceProviderSummaryPropertiesAPIVersion{
				Schema: schema,
			}
		}

		summaryResourceTypes[typeName] = datamodel.ResourceProviderSummaryPropertiesResourceType{
			DefaultAPIVersion: resourceType.DefaultAPIVersion,
			Capabilities:      resourceType.Capabilities,
			Description:       resourceType.Description,
			APIVersions:       summaryAPIVersions,
			Icon:              resourceType.Icon,
			IconHash:          iconHash,
		}
	}

	// 3. Save Location
	locationID := rpID + "/locations/" + locationName
	locationResourceTypes := map[string]datamodel.LocationResourceTypeConfiguration{}
	for typeName, resourceType := range rp.Types {
		apiVersions := map[string]datamodel.LocationAPIVersionConfiguration{}
		for apiVersionName := range resourceType.APIVersions {
			apiVersions[apiVersionName] = datamodel.LocationAPIVersionConfiguration{}
		}
		locationResourceTypes[typeName] = datamodel.LocationResourceTypeConfiguration{
			APIVersions: apiVersions,
		}
	}

	locationModel := &datamodel.Location{
		ID:                     locationID,
		Name:                   locationName,
		Type:                   datamodel.LocationResourceType,
		AsyncProvisioningState: v1.ProvisioningStateSucceeded,
		Properties: datamodel.LocationProperties{
			ResourceTypes: locationResourceTypes,
		},
	}
	if address != "" {
		locationModel.Properties.Address = &address
	}

	summaryID := rootScope + "/providers/System.Resources/resourceProviderSummaries/" + rp.Namespace
	if err := mergeAPIRegistrations(ctx, dbClient, rpID, locationID, summaryID, locationResourceTypes, summaryResourceTypes); err != nil {
		return fmt.Errorf("failed to merge existing registrations for %s: %w", rp.Namespace, err)
	}

	if err := saveResource(ctx, dbClient, locationID, locationModel); err != nil {
		return fmt.Errorf("failed to save location %s/%s: %w", rp.Namespace, locationName, err)
	}

	// 4. Save ResourceProviderSummary
	summaryModel := &datamodel.ResourceProviderSummary{
		ID:   summaryID,
		Name: rp.Namespace,
		Type: datamodel.ResourceProviderSummaryResourceType,
		Properties: datamodel.ResourceProviderSummaryProperties{
			Locations: map[string]datamodel.ResourceProviderSummaryPropertiesLocation{
				locationName: {},
			},
			ResourceTypes: summaryResourceTypes,
		},
	}

	if err := saveResource(ctx, dbClient, summaryID, summaryModel); err != nil {
		return fmt.Errorf("failed to save resource provider summary %s: %w", rp.Namespace, err)
	}

	return nil
}

// mergeAPIRegistrations adds to the location and summary entries the resource types and API
// versions that a user registered through the API and that the manifest does not declare. Without
// this, a startup after an upgrade that adds a namespace to the manifest would remove routing for
// types or API versions that the user registered in that namespace earlier. Entries that an
// earlier startup wrote from the manifest are not kept, so the manifest stays the source of truth
// for built-in types.
func mergeAPIRegistrations(
	ctx context.Context,
	dbClient database.Client,
	rpID, locationID, summaryID string,
	locationTypes map[string]datamodel.LocationResourceTypeConfiguration,
	summaryTypes map[string]datamodel.ResourceProviderSummaryPropertiesResourceType,
) error {
	existingLocation := &datamodel.Location{}
	if err := loadResource(ctx, dbClient, locationID, existingLocation); err != nil {
		return err
	}
	existingSummary := &datamodel.ResourceProviderSummary{}
	if err := loadResource(ctx, dbClient, summaryID, existingSummary); err != nil {
		return err
	}

	// Collect the stored type names and their API versions. Type names are case-insensitive.
	storedTypeNames := map[string]string{}
	storedVersions := map[string]map[string]struct{}{}
	addStored := func(typeName string, versions []string) {
		key := strings.ToLower(typeName)
		if _, ok := storedTypeNames[key]; !ok {
			storedTypeNames[key] = typeName
			storedVersions[key] = map[string]struct{}{}
		}
		for _, version := range versions {
			storedVersions[key][version] = struct{}{}
		}
	}
	for typeName, config := range existingLocation.Properties.ResourceTypes {
		addStored(typeName, slices.Collect(maps.Keys(config.APIVersions)))
	}
	for typeName, entry := range existingSummary.Properties.ResourceTypes {
		addStored(typeName, slices.Collect(maps.Keys(entry.APIVersions)))
	}

	for key, storedName := range storedTypeNames {
		typeID := rpID + "/resourceTypes/" + storedName
		manifestName, inManifest := lookupFold(locationTypes, storedName)
		if !inManifest {
			userAdded, err := writtenThroughAPI(ctx, dbClient, typeID)
			if err != nil {
				return err
			}
			if !userAdded {
				continue
			}
			if name, ok := lookupFold(existingLocation.Properties.ResourceTypes, storedName); ok {
				locationTypes[name] = existingLocation.Properties.ResourceTypes[name]
			}
			if name, ok := lookupFold(existingSummary.Properties.ResourceTypes, storedName); ok {
				summaryTypes[name] = existingSummary.Properties.ResourceTypes[name]
			}
			continue
		}

		locationEntry := locationTypes[manifestName]
		summaryEntry := summaryTypes[manifestName]
		for version := range storedVersions[key] {
			if _, ok := lookupFold(locationEntry.APIVersions, version); ok {
				continue
			}
			userAdded, err := writtenThroughAPI(ctx, dbClient, typeID+"/apiVersions/"+version)
			if err != nil {
				return err
			}
			if !userAdded {
				continue
			}
			if storedLocationName, ok := lookupFold(existingLocation.Properties.ResourceTypes, storedName); ok {
				if storedVersion, ok := existingLocation.Properties.ResourceTypes[storedLocationName].APIVersions[version]; ok {
					if locationEntry.APIVersions == nil {
						locationEntry.APIVersions = map[string]datamodel.LocationAPIVersionConfiguration{}
					}
					locationEntry.APIVersions[version] = storedVersion
				}
			}
			if storedSummaryName, ok := lookupFold(existingSummary.Properties.ResourceTypes, storedName); ok {
				if storedVersion, ok := existingSummary.Properties.ResourceTypes[storedSummaryName].APIVersions[version]; ok {
					if summaryEntry.APIVersions == nil {
						summaryEntry.APIVersions = map[string]datamodel.ResourceProviderSummaryPropertiesAPIVersion{}
					}
					summaryEntry.APIVersions[version] = storedVersion
				}
			}
		}
		locationTypes[manifestName] = locationEntry
		summaryTypes[manifestName] = summaryEntry
	}

	return nil
}

// writtenThroughAPI reports whether the record exists and the last write came from the API. API
// writes set UpdatedAPIVersion; registerResourceProviderDirect leaves it empty.
func writtenThroughAPI(ctx context.Context, dbClient database.Client, id string) (bool, error) {
	record := &v1.BaseResource{}
	obj, err := dbClient.Get(ctx, id)
	if errors.Is(err, &database.ErrNotFound{}) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("failed to read %s: %w", id, err)
	}
	if err := obj.As(record); err != nil {
		return false, fmt.Errorf("failed to decode %s: %w", id, err)
	}
	return record.UpdatedAPIVersion != "", nil
}

// loadResource decodes the record into out. A missing record leaves out unchanged.
func loadResource(ctx context.Context, dbClient database.Client, id string, out any) error {
	obj, err := dbClient.Get(ctx, id)
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil
	} else if err != nil {
		return fmt.Errorf("failed to read %s: %w", id, err)
	}
	if err := obj.As(out); err != nil {
		return fmt.Errorf("failed to decode %s: %w", id, err)
	}
	return nil
}

// lookupFold returns the key in m that matches name without regard to case.
func lookupFold[V any](m map[string]V, name string) (string, bool) {
	if _, ok := m[name]; ok {
		return name, true
	}
	for key := range m {
		if strings.EqualFold(key, name) {
			return key, true
		}
	}
	return "", false
}

func saveResource(ctx context.Context, dbClient database.Client, id string, data any) error {
	return dbClient.Save(ctx, &database.Object{
		ID:   id,
		Data: data,
	})
}
