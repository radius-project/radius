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

package manifest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/cli/clients"
	"github.com/radius-project/radius/pkg/to"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
)

const (
	initialBackoff = 2 * time.Second
	// maxRetries is the maximum number of retry attempts for conflict errors.
	// With exponential backoff starting at 2s, this allows approximately 1022 seconds
	// (~17 minutes) of retry time (2s + 4s + 8s + 16s + 32s + 64s + 128s + 256s + 512s).
	// This is necessary to handle async operations that may take several minutes
	// to complete, especially during UCP initialization when multiple resources
	// are being created sequentially. See: https://github.com/radius-project/radius/issues/11017
	maxRetries = 10
)

// RegisterFile registers a manifest file
func RegisterFile(ctx context.Context, clientFactory *v20231001preview.ClientFactory, planeName string, filePath string, logger func(format string, args ...any)) error {
	if filePath == "" {
		return fmt.Errorf("invalid manifest file path")
	}

	resourceProvider, err := ValidateManifest(ctx, filePath)
	if err != nil {
		return err
	}

	return RegisterResourceProvider(ctx, clientFactory, planeName, *resourceProvider, logger)
}

// RegisterResourceProvider registers a resource provider and the types in its manifest. Types that are already registered
// in the namespace and aren't in the manifest stay registered.
func RegisterResourceProvider(ctx context.Context, clientFactory *v20231001preview.ClientFactory, planeName string, resourceProvider ResourceProvider, logger func(format string, args ...any)) error {
	locationName, address := extractLocationInfo(resourceProvider)

	// Create the resource provider itself
	err := createResourceProviderResource(ctx, clientFactory, planeName, resourceProvider, locationName, logger)
	if err != nil {
		return err
	}

	// The location resource contains references to all of the resource types and API versions that the resource provider supports.
	// We're instantiating the struct here so we can update it as we loop.
	resourceTypes := map[string]*v20231001preview.LocationResourceType{}

	for resourceTypeName, resourceType := range resourceProvider.Types {
		logIfEnabled(logger, "Creating resource type %s/%s", resourceProvider.Namespace, resourceTypeName)
		err = retryOperation(ctx, func() error {
			resourceTypePoller, err := clientFactory.NewResourceTypesClient().BeginCreateOrUpdate(ctx, planeName, resourceProvider.Namespace, resourceTypeName, v20231001preview.ResourceTypeResource{
				Properties: &v20231001preview.ResourceTypeProperties{
					Capabilities:      to.SliceOfPtrs(resourceType.Capabilities...),
					DefaultAPIVersion: resourceType.DefaultAPIVersion,
					Description:       resourceType.Description,
				},
			}, nil)
			if err != nil {
				return err
			}
			_, err = resourceTypePoller.PollUntilDone(ctx, nil)
			if err != nil {
				return err
			}
			return nil
		}, logger)
		if err != nil {
			return err
		}

		locationResourceType := &v20231001preview.LocationResourceType{
			APIVersions: map[string]*v20231001preview.LocationResourceTypeAPIVersion{},
		}

		for apiVersionName := range resourceType.APIVersions {
			logIfEnabled(logger, "Creating API Version %s/%s@%s", resourceProvider.Namespace, resourceTypeName, apiVersionName)
			schema := resourceType.APIVersions[apiVersionName].Schema.(map[string]any)
			err = retryOperation(ctx, func() error {
				apiVersionsPoller, err := clientFactory.NewAPIVersionsClient().BeginCreateOrUpdate(ctx, planeName, resourceProvider.Namespace, resourceTypeName, apiVersionName, v20231001preview.APIVersionResource{
					Properties: &v20231001preview.APIVersionProperties{
						Schema: schema,
					},
				}, nil)
				if err != nil {
					return err
				}
				_, err = apiVersionsPoller.PollUntilDone(ctx, nil)
				if err != nil {
					return err
				}
				return nil
			}, logger)
			if err != nil {
				return err
			}
			locationResourceType.APIVersions[apiVersionName] = &v20231001preview.LocationResourceTypeAPIVersion{}
		}

		resourceTypes[resourceTypeName] = locationResourceType
	}

	logIfEnabled(logger, "Creating location %s/%s/%s", resourceProvider.Namespace, locationName, address)
	err = addToLocation(ctx, clientFactory, planeName, resourceProvider.Namespace, locationName, address, resourceTypes, logger)
	if err != nil {
		return err
	}

	_, err = clientFactory.NewResourceProvidersClient().Get(ctx, planeName, resourceProvider.Namespace, nil)
	if err != nil {
		return err
	}

	return nil
}

// RegisterDirectory registers all manifest files in a directory
func RegisterDirectory(ctx context.Context, clientFactory *v20231001preview.ClientFactory, planeName string, directoryPath string, logger func(format string, args ...any)) error {
	if directoryPath == "" {
		return fmt.Errorf("invalid manifest directory")
	}

	info, err := os.Stat(directoryPath)
	if err != nil {
		return fmt.Errorf("failed to access manifest path %s: %w", directoryPath, err)
	}

	if !info.IsDir() {
		return fmt.Errorf("manifest path %s is not a directory", directoryPath)
	}

	files, err := os.ReadDir(directoryPath)
	if err != nil {
		return err
	}

	for _, fileInfo := range files {
		if fileInfo.IsDir() {
			continue
		}
		filePath := filepath.Join(directoryPath, fileInfo.Name())

		logIfEnabled(logger, "Registering manifest %s", filePath)
		err = RegisterFile(ctx, clientFactory, planeName, filePath, logger)
		if err != nil {
			return fmt.Errorf("failed to register manifest file %s: %w", filePath, err)
		}
	}

	return nil
}

// EnsureResourceProviderExists ensures a resource provider exists, creating it if necessary
func EnsureResourceProviderExists(ctx context.Context, clientFactory *v20231001preview.ClientFactory, planeName string, resourceProvider ResourceProvider, logger func(format string, args ...any)) error {
	_, err := clientFactory.NewResourceProvidersClient().Get(ctx, planeName, resourceProvider.Namespace, nil)
	if clients.Is404Error(err) {
		return CreateEmptyResourceProvider(ctx, clientFactory, planeName, resourceProvider, logger)
	} else if err != nil {
		return err
	}
	return nil
}

// CreateEmptyResourceProvider creates a resource provider with an empty location (no types). A location that something
// else created in the meantime keeps its types.
func CreateEmptyResourceProvider(ctx context.Context, clientFactory *v20231001preview.ClientFactory, planeName string, resourceProvider ResourceProvider, logger func(format string, args ...any)) error {
	locationName, address := extractLocationInfo(resourceProvider)

	// Create the resource provider itself
	err := createResourceProviderResource(ctx, clientFactory, planeName, resourceProvider, locationName, logger)
	if err != nil {
		return fmt.Errorf("failed to create resource provider: %w", err)
	}

	err = addToLocation(ctx, clientFactory, planeName, resourceProvider.Namespace, locationName, address, nil, logger)
	if err != nil {
		return fmt.Errorf("failed to create location: %w", err)
	}

	return nil
}

// RegisterType registers a type specified in a manifest file. When iconFilePath is
// non-empty, the SVG file at that path is read and its verbatim UTF-8 bytes are set
// as the resource type's `icon` on ResourceTypeProperties. The control plane computes
// and returns the `iconHash`.
func RegisterType(ctx context.Context, clientFactory *v20231001preview.ClientFactory, planeName string, filePath string, typeName string, iconFilePath string, logger func(format string, args ...any)) error {
	if filePath == "" {
		return fmt.Errorf("invalid manifest file path")
	}

	resourceProvider, err := ValidateManifest(ctx, filePath)
	if err != nil {
		return err
	}

	locationName, address := extractLocationInfo(*resourceProvider)

	resourceType, ok := resourceProvider.Types[typeName]
	if !ok {
		return fmt.Errorf("type %s not found in manifest file %s", typeName, filePath)
	}

	// Resolve the icon once (if provided). The verbatim SVG bytes are sent to the
	// control plane, which computes the hash.
	var icon *string
	if iconFilePath != "" {
		bytes, err := os.ReadFile(iconFilePath)
		if err != nil {
			return fmt.Errorf("failed to read icon file %s: %w", iconFilePath, err)
		}
		if err := datamodel.ValidateIcon(bytes); err != nil {
			return fmt.Errorf("invalid icon file %s: %w", iconFilePath, err)
		}
		icon = to.Ptr(string(bytes))
	}

	if len(resourceType.Capabilities) == 0 {
		logIfEnabled(logger, "Creating resource type %s/%s", resourceProvider.Namespace, typeName)
	} else {
		logIfEnabled(logger, "Creating resource type %s/%s with capabilities %s ", resourceProvider.Namespace, typeName, strings.Join(resourceType.Capabilities, ","))
	}

	err = retryOperation(ctx, func() error {
		resourceTypePoller, err := clientFactory.NewResourceTypesClient().BeginCreateOrUpdate(ctx, planeName, resourceProvider.Namespace, typeName, v20231001preview.ResourceTypeResource{
			Properties: &v20231001preview.ResourceTypeProperties{
				Capabilities:      to.SliceOfPtrs(resourceType.Capabilities...),
				DefaultAPIVersion: resourceType.DefaultAPIVersion,
				Description:       resourceType.Description,
				Icon:              icon,
			},
		}, nil)
		if err != nil {
			return err
		}

		_, err = resourceTypePoller.PollUntilDone(ctx, nil)
		if err != nil {
			return err
		}
		return nil
	}, logger)
	if err != nil {
		return err
	}

	for apiVersionName := range resourceType.APIVersions {
		schema := resourceType.APIVersions[apiVersionName].Schema.(map[string]any)
		logIfEnabled(logger, "Creating API Version %s/%s@%s", resourceProvider.Namespace, typeName, apiVersionName)
		apiVersionsPoller, err := clientFactory.NewAPIVersionsClient().BeginCreateOrUpdate(ctx, planeName, resourceProvider.Namespace, typeName, apiVersionName, v20231001preview.APIVersionResource{
			Properties: &v20231001preview.APIVersionProperties{
				Schema: schema,
			},
		}, nil)
		if err != nil {
			return err
		}

		_, err = apiVersionsPoller.PollUntilDone(ctx, nil)
		if err != nil {
			return err
		}
	}

	locationResourceType := &v20231001preview.LocationResourceType{
		APIVersions: map[string]*v20231001preview.LocationResourceTypeAPIVersion{},
	}
	for apiVersionName := range resourceType.APIVersions {
		locationResourceType.APIVersions[apiVersionName] = &v20231001preview.LocationResourceTypeAPIVersion{}
	}

	err = addToLocation(ctx, clientFactory, planeName, resourceProvider.Namespace, locationName, address,
		map[string]*v20231001preview.LocationResourceType{typeName: locationResourceType}, logger)
	if err != nil {
		return err
	}

	logIfEnabled(logger, "Resource type %s/%s created successfully", resourceProvider.Namespace, typeName)
	return nil
}

// Define an optional logger to prevent nil pointer dereference
func logIfEnabled(logger func(format string, args ...any), format string, args ...any) {
	if logger != nil {
		logger(format, args...)
	}
}

// retryOperation retries an operation with exponential backoff upon a conflict.
// It also handles context cancellation or timeouts, returning immediately if ctx is done.
func retryOperation(ctx context.Context, operation func() error, logger func(format string, args ...any)) error {
	backoff := initialBackoff

	var err error
	for attempt := 1; attempt <= maxRetries; attempt++ {
		err = operation()
		if err != nil {
			if isConflictError(err) {
				if attempt == maxRetries {
					break
				}
				if logger != nil {
					logger("Got a conflict on attempt %d/%d with error: %v. Retrying in %s...", attempt, maxRetries, err, backoff)
				}
				// Wait for either the context to be cancelled or the backoff duration to pass
				select {
				case <-ctx.Done():
					// Context cancelled or timed out
					return ctx.Err()
				case <-time.After(backoff):
					// Increase backoff and try again
					backoff *= 2
					continue
				}
			}
			return err
		}
		return nil
	}
	return fmt.Errorf("exceeded %d retries, err: %w", maxRetries, err)
}

// isConflictError returns true if the error is a 409 Conflict error, or a 412 Precondition Failed error, which means
// that the resource changed after it was read.
func isConflictError(err error) bool {
	if err == nil {
		return false
	}

	var respErr *azcore.ResponseError
	return errors.As(err, &respErr) &&
		(respErr.StatusCode == http.StatusConflict || respErr.StatusCode == http.StatusPreconditionFailed)
}

// ValidateManifest validates manifest file and returns a resourceprovider if no errors
func ValidateManifest(ctx context.Context, path string) (resourceProvider *ResourceProvider, err error) {
	resourceProvider, err = ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read manifest: %w", err)
	}

	// Merge the common base resource properties into every schema before
	// validation and registration. This mutates resourceProvider in place; the
	// same schema maps are what registration ships to UCP.
	if err := applyBaseResourceManifest(resourceProvider); err != nil {
		return nil, fmt.Errorf("failed to apply base resource manifest: %w", err)
	}

	if err := validateManifestSchemas(ctx, resourceProvider); err != nil {
		return nil, fmt.Errorf("failed to validate manifest schemas: %w", err)
	}

	return resourceProvider, nil
}

// extractLocationInfo extracts location name and address from resource provider
func extractLocationInfo(resourceProvider ResourceProvider) (string, string) {
	var locationName string
	var address string

	if resourceProvider.Location == nil {
		locationName = v1.LocationGlobal
	} else {
		for name, addr := range resourceProvider.Location {
			locationName = name
			address = addr
			break // We support one location per resourceProvider
		}
	}
	return locationName, address
}

// createResourceProviderResource creates the resource provider entity
func createResourceProviderResource(ctx context.Context, clientFactory *v20231001preview.ClientFactory, planeName string, resourceProvider ResourceProvider, locationName string, logger func(format string, args ...any)) error {
	return retryOperation(ctx, func() error {
		resourceProviderPoller, err := clientFactory.NewResourceProvidersClient().BeginCreateOrUpdate(
			ctx, planeName, resourceProvider.Namespace,
			v20231001preview.ResourceProviderResource{
				Location:   new(locationName),
				Properties: &v20231001preview.ResourceProviderProperties{},
			}, nil)
		if err != nil {
			return err
		}
		_, err = resourceProviderPoller.PollUntilDone(ctx, nil)
		return err
	}, logger)
}

// addToLocation adds resourceTypes to a location, and sets its address if address isn't empty. It creates the location if
// it doesn't exist. It keeps the other resource types of the location, because UCP startup and other users register
// types in the same namespace.
//
// The server saves the location only if it is still the version that was read here. Otherwise the save fails as a
// conflict, and the retry reads the location again.
func addToLocation(ctx context.Context, clientFactory *v20231001preview.ClientFactory, planeName string, namespace string, locationName string, address string, resourceTypes map[string]*v20231001preview.LocationResourceType, logger func(format string, args ...any)) error {
	client := clientFactory.NewLocationsClient()

	return retryOperation(ctx, func() error {
		location, precondition, err := getLocationForUpdate(ctx, client, planeName, namespace, locationName)
		if err != nil {
			return err
		}

		if address != "" {
			location.Properties.Address = new(address)
		}
		for typeName, resourceType := range resourceTypes {
			// Resource type names are case-insensitive, so an entry with another casing is the same type.
			maps.DeleteFunc(location.Properties.ResourceTypes, func(existing string, _ *v20231001preview.LocationResourceType) bool {
				return strings.EqualFold(existing, typeName)
			})
			location.Properties.ResourceTypes[typeName] = resourceType
		}

		poller, err := client.BeginCreateOrUpdate(policy.WithHTTPHeader(ctx, precondition), planeName, namespace, locationName, location, nil)
		if err != nil {
			return err
		}
		_, err = poller.PollUntilDone(ctx, nil)
		return err
	}, logger)
}

// getLocationForUpdate returns a location, or an empty one if it doesn't exist, and the header that makes a save of it
// fail if the location was created or changed since.
func getLocationForUpdate(ctx context.Context, client *v20231001preview.LocationsClient, planeName string, namespace string, locationName string) (v20231001preview.LocationResource, http.Header, error) {
	var response *http.Response
	current, err := client.Get(policy.WithCaptureResponse(ctx, &response), planeName, namespace, locationName, nil)
	if clients.Is404Error(err) {
		return v20231001preview.LocationResource{
			Properties: &v20231001preview.LocationProperties{
				ResourceTypes: map[string]*v20231001preview.LocationResourceType{},
			},
		}, http.Header{v1.IfNoneMatch: {"*"}}, nil
	} else if err != nil {
		return v20231001preview.LocationResource{}, nil, err
	}

	etag := response.Header.Get("ETag")
	if etag == "" {
		return v20231001preview.LocationResource{}, nil, fmt.Errorf("cannot update location %s/%s safely: the server did not return an ETag for it", namespace, locationName)
	}

	return current.LocationResource, http.Header{v1.IfMatch: {etag}}, nil
}
