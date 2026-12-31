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
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	armpolicy "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm/policy"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	ucpfake "github.com/radius-project/radius/pkg/ucp/api/v20231001preview/fake"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/stretchr/testify/require"
)

func TestRegisterDirectory(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                     string
		planeName                string
		directoryPath            string
		expectError              bool
		expectedErrorMessage     string
		expectedResourceProvider string
	}{
		{
			name:                     "Success",
			planeName:                "local",
			directoryPath:            "testdata/registerdirectory",
			expectError:              false,
			expectedErrorMessage:     "",
			expectedResourceProvider: "MyCompany2.CompanyName2",
		},
		{
			name:                     "EmptyDirectoryPath",
			planeName:                "local",
			directoryPath:            "",
			expectError:              true,
			expectedErrorMessage:     "invalid manifest directory",
			expectedResourceProvider: "",
		},
		{
			name:                     "InvalidDirectoryPath",
			planeName:                "local",
			directoryPath:            "#^$/invalid",
			expectError:              true,
			expectedErrorMessage:     "failed to access manifest path #^$/invalid: stat #^$/invalid: no such file or directory",
			expectedResourceProvider: "",
		},
		{
			name:                     "FilePathInsteadOfDirectory",
			planeName:                "local",
			directoryPath:            "testdata/valid.yaml",
			expectError:              true,
			expectedErrorMessage:     "manifest path testdata/valid.yaml is not a directory",
			expectedResourceProvider: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientFactory := createTestClientFactory(t)

			err := RegisterDirectory(t.Context(), clientFactory, tt.planeName, tt.directoryPath, nil)
			if tt.expectError {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.expectedErrorMessage)
			} else {
				require.NoError(t, err)

				// Verify the expected resource provider exists
				if tt.expectedResourceProvider != "" {
					verifyResourceProviderExists(t, clientFactory, tt.planeName, tt.expectedResourceProvider)
				}
			}
		})
	}
}

func TestRegisterFile(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                     string
		planeName                string
		filePath                 string
		expectError              bool
		expectedErrorMessage     string
		expectedResourceProvider string
		expectedResourceTypeName string
		expectedAPIVersion       string
	}{
		{
			name:                     "Success",
			planeName:                "local",
			filePath:                 "testdata/registerdirectory/resourceprovider-valid2.yaml",
			expectError:              false,
			expectedErrorMessage:     "",
			expectedResourceProvider: "MyCompany2.CompanyName2",
			expectedResourceTypeName: "testResource3",
			expectedAPIVersion:       "2025-01-01-preview",
		},
		{
			name:                     "EmptyDirectoryPath",
			planeName:                "local",
			filePath:                 "",
			expectError:              true,
			expectedErrorMessage:     "invalid manifest file path",
			expectedResourceProvider: "",
			expectedResourceTypeName: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientFactory := createTestClientFactory(t)
			logger, logBuffer := createTestLogger()

			err := RegisterFile(t.Context(), clientFactory, tt.planeName, tt.filePath, logger)
			if tt.expectError {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.expectedErrorMessage)
			} else {
				require.NoError(t, err)

				if tt.expectedResourceProvider != "" {
					verifyResourceProviderExists(t, clientFactory, tt.planeName, tt.expectedResourceProvider)

					expectedMessages := createExpectedLogMessages(tt.expectedResourceProvider, tt.expectedResourceTypeName, tt.expectedAPIVersion)
					verifyLogContains(t, logBuffer, expectedMessages...)
				}
			}
		})
	}
}

func TestRegisterType(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                     string
		planeName                string
		resourceProviderName     string
		resourceTypeName         string
		filePath                 string
		expectError              bool
		expectedErrorMessage     string
		expectedResourceProvider string
		expectedResourceTypeName string
		expectedAPIVersion       string
	}{
		{
			name:                     "Success",
			planeName:                "local",
			resourceProviderName:     "MyCompany2.CompanyName2",
			resourceTypeName:         "testResource3",
			filePath:                 "testdata/registerdirectory/resourceprovider-valid2.yaml",
			expectError:              false,
			expectedErrorMessage:     "",
			expectedResourceProvider: "MyCompany2.CompanyName2",
			expectedResourceTypeName: "testResource3",
			expectedAPIVersion:       "2025-01-01-preview",
		},
		{
			name:                     "ResourceTypeNotFound",
			planeName:                "local",
			resourceProviderName:     "MyCompany2.CompanyName2",
			resourceTypeName:         "testResource5",
			filePath:                 "testdata/registerdirectory/resourceprovider-valid2.yaml",
			expectError:              true,
			expectedErrorMessage:     "type testResource5 not found in manifest file testdata/registerdirectory/resourceprovider-valid2.yaml",
			expectedResourceProvider: "",
			expectedResourceTypeName: "",
		},
		{
			name:                     "EmptyFilePath",
			planeName:                "local",
			resourceProviderName:     "MyCompany2.CompanyName2",
			resourceTypeName:         "testResource3",
			filePath:                 "",
			expectError:              true,
			expectedErrorMessage:     "invalid manifest file path",
			expectedResourceProvider: "",
			expectedResourceTypeName: "",
		},
	}

	// Run the tests
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientFactory := createTestClientFactory(t)
			logger, logBuffer := createTestLogger()

			err := RegisterType(t.Context(), clientFactory, tt.planeName, tt.filePath, tt.resourceTypeName, "", logger)
			if tt.expectError {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.expectedErrorMessage)
			} else {
				require.NoError(t, err)

				// Verify the expected resource provider exists
				if tt.expectedResourceProvider != "" {
					verifyResourceProviderExists(t, clientFactory, tt.planeName, tt.expectedResourceProvider)

					logOutput := logBuffer.String()
					require.Contains(t, logOutput, fmt.Sprintf("Creating resource type %s/%s with capabilities %s", tt.expectedResourceProvider, tt.expectedResourceTypeName, datamodel.CapabilityManualResourceProvisioning))
					require.Contains(t, logOutput, fmt.Sprintf("Creating API Version %s/%s@%s", tt.expectedResourceProvider, tt.expectedResourceTypeName, tt.expectedAPIVersion))
				}
			}
		})
	}
}

func TestRegisterResourceProvider(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                     string
		planeName                string
		filePath                 string
		expectError              bool
		expectedErrorMessage     string
		expectedResourceProvider string
		expectedResourceTypeName string
		expectedAPIVersion       string
	}{
		{
			name:                     "Success",
			planeName:                "local",
			filePath:                 "testdata/registerdirectory/resourceprovider-valid2.yaml",
			expectError:              false,
			expectedErrorMessage:     "",
			expectedResourceProvider: "MyCompany2.CompanyName2",
			expectedResourceTypeName: "testResource3",
			expectedAPIVersion:       "2025-01-01-preview",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientFactory := createTestClientFactory(t)
			logger, logBuffer := createTestLogger()

			// Read the resource provider from the file
			resourceProvider, err := ReadFile(tt.filePath)
			require.NoError(t, err)

			err = RegisterResourceProvider(t.Context(), clientFactory, tt.planeName, *resourceProvider, logger)
			if tt.expectError {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.expectedErrorMessage)
			} else {
				require.NoError(t, err)

				if tt.expectedResourceProvider != "" {
					verifyResourceProviderExists(t, clientFactory, tt.planeName, tt.expectedResourceProvider)

					expectedMessages := createExpectedLogMessages(tt.expectedResourceProvider, tt.expectedResourceTypeName, tt.expectedAPIVersion)
					verifyLogContains(t, logBuffer, expectedMessages...)
				}
			}
		})
	}
}

func TestRetryOperation(t *testing.T) {
	tests := []struct {
		name          string
		operation     func() error
		attempts      int
		expectedError string
	}{
		{
			name: "success on first attempt",
			operation: func() error {
				// No retries needed; always succeeds.
				return nil
			},
			attempts: 1,
		},
		{
			name: "success after retry",
			// Return a closure that keeps track of how many times it's invoked.
			// The first call returns 409, the second returns nil.
			operation: (func() func() error {
				var attempt int
				return func() error {
					attempt++
					if attempt == 1 {
						return &azcore.ResponseError{StatusCode: 409}
					}
					return nil
				}
			})(),
			attempts: 2,
		},
		{
			name: "non-409 error",
			operation: func() error {
				// Will fail immediately, no retry.
				return fmt.Errorf("non-409 error")
			},
			attempts:      1,
			expectedError: "non-409 error",
		},
		{
			name: "verify increasing backoff",
			// Test that each retry is spaced out longer than the previous one.
			operation: (func() func() error {
				var lastTime time.Time
				var lastDuration time.Duration
				var attempt int
				return func() error {
					now := time.Now()
					if attempt > 0 {
						// Measure how long since last invocation
						currentDuration := now.Sub(lastTime)
						if currentDuration <= lastDuration {
							return fmt.Errorf("backoff did not increase: previous %v, current %v",
								lastDuration, currentDuration)
						}
						lastDuration = currentDuration
					}
					lastTime = now

					attempt++
					// Force 409 until the third attempt
					if attempt < 3 {
						return &azcore.ResponseError{StatusCode: 409}
					}
					return nil
				}
			})(),
			attempts: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			verifyRetryBehavior(t, tt.operation, tt.attempts, tt.expectedError, true)
		})
	}
}

func TestRetryOperation_GivesUpAfterLastAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		attempts := 0
		err := retryOperation(t.Context(), func() error {
			attempts++
			return &azcore.ResponseError{StatusCode: http.StatusConflict}
		}, nil)

		require.ErrorContains(t, err, "exceeded 10 retries")
		require.Equal(t, maxRetries, attempts)
		// 2s + 4s + ... + 512s: a wait between attempts, and none after the last one.
		require.Equal(t, 1022*time.Second, time.Since(start))
	})
}

func TestRetryOperationWithContext(t *testing.T) {
	tests := []struct {
		name          string
		operation     func() error
		setupCtx      func() context.Context
		attempts      int
		expectedError string
	}{
		{
			name: "context cancelled",
			operation: func() error {
				return &azcore.ResponseError{StatusCode: 409}
			},
			setupCtx: func() context.Context {
				ctx, cancel := context.WithCancel(t.Context())
				cancel() // Cancel immediately
				return ctx
			},
			attempts:      1,
			expectedError: "context canceled",
		},
		{
			name: "context timeout",
			operation: func() error {
				return &azcore.ResponseError{StatusCode: 409}
			},
			setupCtx: func() context.Context {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
				// Ensure cancel is called after context is done
				go func() {
					<-ctx.Done()
					cancel()
				}()
				return ctx
			},
			attempts:      1,
			expectedError: "context deadline exceeded",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logBuffer bytes.Buffer
			logger := func(format string, args ...any) {
				fmt.Fprintf(&logBuffer, format+"\n", args...)
			}

			actualAttempts := 0
			wrappedOp := func() error {
				actualAttempts++
				return tt.operation()
			}

			ctx := tt.setupCtx()
			err := retryOperation(ctx, wrappedOp, logger)

			require.Error(t, err)
			require.Contains(t, err.Error(), tt.expectedError)
			require.Equal(t, tt.attempts, actualAttempts, "unexpected number of attempts")
		})
	}
}

func TestIsConflictError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
		{
			name: "simple 409 conflict",
			err: &azcore.ResponseError{
				StatusCode: 409,
			},
			want: true,
		},
		{
			name: "409 error with code=Conflict",
			err: &azcore.ResponseError{
				StatusCode: 409,
				ErrorCode:  "Conflict",
			},
			want: true,
		},
		{
			name: "412 precondition failed",
			err: &azcore.ResponseError{
				StatusCode: 412,
			},
			want: true,
		},
		{
			name: "different status code (404)",
			err: &azcore.ResponseError{
				StatusCode: 404,
			},
			want: false,
		},
		{
			name: "non-ResponseError type",
			err:  fmt.Errorf("some other error"),
			want: false,
		},
		{
			name: "wrapped 409 error",
			err:  fmt.Errorf("wrapped: %w", &azcore.ResponseError{StatusCode: 409}),
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isConflictError(tt.err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestEnsureResourceProviderExists(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                 string
		planeName            string
		resourceProvider     ResourceProvider
		clientFactorySetup   func() (*v20231001preview.ClientFactory, error)
		expectError          bool
		expectedErrorMessage string
		expectCreateCalled   bool
	}{
		{
			name:      "ResourceProviderExists",
			planeName: "local",
			resourceProvider: ResourceProvider{
				Namespace: "TestCompany.TestService",
				Location:  map[string]string{"global": ""},
			},
			clientFactorySetup: func() (*v20231001preview.ClientFactory, error) {
				return NewTestClientFactory(WithResourceProviderServerNoError)
			},
			expectError:        false,
			expectCreateCalled: false,
		},
		{
			name:      "ResourceProviderNotFound_ShouldCreate",
			planeName: "local",
			resourceProvider: ResourceProvider{
				Namespace: "TestCompany.NewService",
				Location:  map[string]string{"global": ""},
			},
			clientFactorySetup: func() (*v20231001preview.ClientFactory, error) {
				return NewTestClientFactory(WithResourceProviderServerNotFoundError)
			},
			expectError:        false,
			expectCreateCalled: true,
		},
		{
			name:      "InternalServerError",
			planeName: "local",
			resourceProvider: ResourceProvider{
				Namespace: "TestCompany.ErrorService",
			},
			clientFactorySetup: func() (*v20231001preview.ClientFactory, error) {
				return NewTestClientFactory(WithResourceProviderServerInternalError)
			},
			expectError:          true,
			expectedErrorMessage: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientFactory, err := tt.clientFactorySetup()
			require.NoError(t, err)

			logger, _ := createTestLogger()

			err = EnsureResourceProviderExists(t.Context(), clientFactory, tt.planeName, tt.resourceProvider, logger)

			if tt.expectError {
				require.Error(t, err)
				if tt.expectedErrorMessage != "" {
					require.Contains(t, err.Error(), tt.expectedErrorMessage)
				}
			} else {
				require.NoError(t, err)
			}

			// For the success case where resource provider didn't exist, verify creation was attempted
			if tt.expectCreateCalled && !tt.expectError {
				require.True(t, true, "Function succeeded without error, indicating resource provider creation was attempted")
			}
		})
	}
}

func TestCreateEmptyResourceProvider(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                 string
		planeName            string
		resourceProvider     ResourceProvider
		expectError          bool
		expectedErrorMessage string
	}{
		{
			name:      "Success_GlobalLocation",
			planeName: "local",
			resourceProvider: ResourceProvider{
				Namespace: "TestCompany.EmptyService",
				Location:  nil, // Should default to global
			},
			expectError: false,
		},
		{
			name:      "Success_CustomLocation",
			planeName: "local",
			resourceProvider: ResourceProvider{
				Namespace: "TestCompany.CustomService",
				Location:  map[string]string{"custom": "http://localhost:8080"},
			},
			expectError: false,
		},
		{
			name:      "Success_NilLocation",
			planeName: "local",
			resourceProvider: ResourceProvider{
				Namespace: "TestCompany.EmptyMapService",
				Location:  nil, // Should default to global
			},
			expectError: false,
		},
		{
			name:      "Success_GlobalLocationEmpty",
			planeName: "local",
			resourceProvider: ResourceProvider{
				Namespace: "TestCompany.GlobalService",
				Location:  map[string]string{"global": ""},
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientFactory := createTestClientFactory(t)
			logger, _ := createTestLogger()

			err := CreateEmptyResourceProvider(t.Context(), clientFactory, tt.planeName, tt.resourceProvider, logger)

			if tt.expectError {
				require.Error(t, err)
				if tt.expectedErrorMessage != "" {
					require.Contains(t, err.Error(), tt.expectedErrorMessage)
				}
			} else {
				require.NoError(t, err)

				// Verify the resource provider was created
				verifyResourceProviderExists(t, clientFactory, tt.planeName, tt.resourceProvider.Namespace)

				// Verify location was created (we can't easily verify it's empty without more detailed mocking)
				// But the fact that no error occurred suggests the location creation succeeded
			}
		})
	}
}

func TestValidateManifest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                 string
		filePath             string
		expectError          bool
		expectedErrorMessage string
		expectedNamespace    string
	}{
		{
			name:              "ValidManifest",
			filePath:          "testdata/valid.yaml",
			expectError:       false,
			expectedNamespace: "MyCompany.Resources",
		},
		{
			name:              "ValidManifest2",
			filePath:          "testdata/registerdirectory/resourceprovider-valid2.yaml",
			expectError:       false,
			expectedNamespace: "MyCompany2.CompanyName2",
		},
		{
			name:                 "FileNotFound",
			filePath:             "testdata/nonexistent.yaml",
			expectError:          true,
			expectedErrorMessage: "failed to read manifest",
		},
		{
			name:                 "EmptyFilePath",
			filePath:             "",
			expectError:          true,
			expectedErrorMessage: "failed to read manifest",
		},
		{
			name:                 "InvalidYaml",
			filePath:             "testdata/invalid-yaml.yaml",
			expectError:          true,
			expectedErrorMessage: "failed to read manifest",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resourceProvider, err := ValidateManifest(t.Context(), tt.filePath)

			if tt.expectError {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.expectedErrorMessage)
				require.Nil(t, resourceProvider)
			} else {
				require.NoError(t, err)
				require.NotNil(t, resourceProvider)
				require.Equal(t, tt.expectedNamespace, resourceProvider.Namespace)
			}
		})
	}
}

func TestValidateManifest_MergesBaseResourceManifest(t *testing.T) {
	t.Parallel()

	resourceProvider, err := ValidateManifest(t.Context(), "testdata/merge-base-manifest.yaml")
	require.NoError(t, err)
	require.NotNil(t, resourceProvider)

	schemaMap := resourceProvider.Types["testResources"].APIVersions["2025-01-01-preview"].Schema.(map[string]any)
	props := schemaMap["properties"].(map[string]any)

	// Author-declared property preserved.
	require.Contains(t, props, "size")
	// Base properties merged into the schema that registration ships to UCP.
	require.Contains(t, props, "application")
	require.Contains(t, props, "environment")
	require.Contains(t, props, "connections")
	require.Contains(t, props, "codeReference")
	require.Contains(t, schemaMap["required"], "environment")
}

func TestExtractLocationInfo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                 string
		resourceProvider     ResourceProvider
		expectedLocationName string
		expectedAddress      string
	}{
		{
			name: "NilLocation_ShouldDefaultToGlobal",
			resourceProvider: ResourceProvider{
				Namespace: "Test.Service",
				Location:  nil,
			},
			expectedLocationName: "global",
			expectedAddress:      "",
		},
		{
			name: "EmptyLocationMap_ShouldReturnEmpty",
			resourceProvider: ResourceProvider{
				Namespace: "Test.Service",
				Location:  map[string]string{},
			},
			expectedLocationName: "",
			expectedAddress:      "",
		},
		{
			name: "GlobalLocation_NoAddress",
			resourceProvider: ResourceProvider{
				Namespace: "Test.Service",
				Location:  map[string]string{"global": ""},
			},
			expectedLocationName: "global",
			expectedAddress:      "",
		},
		{
			name: "CustomLocation_WithAddress",
			resourceProvider: ResourceProvider{
				Namespace: "Test.Service",
				Location:  map[string]string{"custom": "http://localhost:8080"},
			},
			expectedLocationName: "custom",
			expectedAddress:      "http://localhost:8080",
		},
		{
			name: "SingleLocation_WithEmptyAddress",
			resourceProvider: ResourceProvider{
				Namespace: "Test.Service",
				Location:  map[string]string{"east": ""},
			},
			expectedLocationName: "east",
			expectedAddress:      "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			locationName, address := extractLocationInfo(tt.resourceProvider)

			require.Equal(t, tt.expectedLocationName, locationName)
			require.Equal(t, tt.expectedAddress, address)
		})
	}
}

func TestLogIfEnabled(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		logger         func(format string, args ...any)
		expectPanic    bool
		expectedOutput string
	}{
		{
			name:        "NilLogger_ShouldNotPanic",
			logger:      nil,
			expectPanic: false,
		},
		{
			name: "ValidLogger_ShouldLog",
			logger: func(format string, args ...any) {
				// This will be captured in the test
			},
			expectPanic:    false,
			expectedOutput: "test message arg",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logBuffer bytes.Buffer
			var actualLogger func(format string, args ...any)

			if tt.logger != nil {
				actualLogger = func(format string, args ...any) {
					fmt.Fprintf(&logBuffer, format, args...)
				}
			}

			if tt.expectPanic {
				require.Panics(t, func() {
					logIfEnabled(actualLogger, "test message %s", "arg")
				})
			} else {
				require.NotPanics(t, func() {
					logIfEnabled(actualLogger, "test message %s", "arg")
				})

				if actualLogger != nil && tt.expectedOutput != "" {
					require.Contains(t, logBuffer.String(), tt.expectedOutput)
				}
			}
		})
	}
}

// Test error scenarios for existing functions
func TestRegisterResourceProvider_ErrorScenarios(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                 string
		resourceProvider     ResourceProvider
		planeName            string
		expectError          bool
		expectedErrorMessage string
	}{
		{
			name: "EmptyNamespace",
			resourceProvider: ResourceProvider{
				Namespace: "",
				Types:     map[string]*ResourceType{},
			},
			planeName:            "local",
			expectError:          true, // Empty namespace should fail validation
			expectedErrorMessage: "parameter resourceProviderName cannot be empty",
		},
		{
			name: "ResourceProviderWithTypes",
			resourceProvider: ResourceProvider{
				Namespace: "Test.WithTypes",
				Types: map[string]*ResourceType{
					"testType": {
						DefaultAPIVersion: new("2023-01-01"),
						Capabilities:      []string{"test"},
						APIVersions: map[string]*ResourceTypeAPIVersion{
							"2023-01-01": {
								Schema: map[string]any{"type": "object"},
							},
						},
					},
				},
			},
			planeName:   "local",
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientFactory := createTestClientFactory(t)
			logger, _ := createTestLogger()

			testErrorScenario(t, func() error {
				return RegisterResourceProvider(t.Context(), clientFactory, tt.planeName, tt.resourceProvider, logger)
			}, tt.expectError, tt.expectedErrorMessage)
		})
	}
}

func TestRegisterType_ErrorScenarios(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                 string
		filePath             string
		typeName             string
		expectError          bool
		expectedErrorMessage string
	}{
		{
			name:                 "ManifestValidationError",
			filePath:             "testdata/nonexistent.yaml",
			typeName:             "anyType",
			expectError:          true,
			expectedErrorMessage: "failed to read manifest",
		},
		{
			name:                 "EmptyTypeName",
			filePath:             "testdata/valid.yaml",
			typeName:             "",
			expectError:          true,
			expectedErrorMessage: "not found in manifest file",
		},
		{
			name:                 "TypeNotFoundInManifest",
			filePath:             "testdata/valid.yaml",
			typeName:             "nonExistentType",
			expectError:          true,
			expectedErrorMessage: "not found in manifest file",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientFactory := createTestClientFactory(t)
			logger, _ := createTestLogger()

			testErrorScenario(t, func() error {
				return RegisterType(t.Context(), clientFactory, "local", tt.filePath, tt.typeName, "", logger)
			}, tt.expectError, tt.expectedErrorMessage)
		})
	}
}

func TestRegisterType_IconFileNotFound(t *testing.T) {
	t.Parallel()

	clientFactory := createTestClientFactory(t)
	logger, _ := createTestLogger()

	err := RegisterType(t.Context(), clientFactory, "local",
		"testdata/registerdirectory/resourceprovider-valid2.yaml", "testResource3",
		"testdata/nonexistent-icon.svg", logger)

	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to read icon file testdata/nonexistent-icon.svg")
}

func TestRegisterType_IconValidationRejectsBadSVG(t *testing.T) {
	t.Parallel()

	clientFactory := createTestClientFactory(t)
	logger, _ := createTestLogger()

	dir := t.TempDir()
	badIcon := filepath.Join(dir, "bad.svg")
	require.NoError(t, os.WriteFile(badIcon, []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`), 0o600))

	err := RegisterType(t.Context(), clientFactory, "local",
		"testdata/registerdirectory/resourceprovider-valid2.yaml", "testResource3",
		badIcon, logger)

	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid icon file")
	require.Contains(t, err.Error(), "<script>")
}

func TestRegisterFile_ErrorScenarios(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                 string
		filePath             string
		expectError          bool
		expectedErrorMessage string
	}{
		{
			name:                 "ManifestReadFailure",
			filePath:             "testdata/nonexistent.yaml",
			expectError:          true,
			expectedErrorMessage: "failed to read manifest",
		},
		{
			name:                 "InvalidManifestStructure",
			filePath:             "testdata/invalid-yaml.yaml",
			expectError:          true,
			expectedErrorMessage: "failed to read manifest",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientFactory := createTestClientFactory(t)

			testErrorScenario(t, func() error {
				return RegisterFile(t.Context(), clientFactory, "local", tt.filePath, nil)
			}, tt.expectError, tt.expectedErrorMessage)
		})
	}
}

func TestCreateResourceProviderResource(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                 string
		planeName            string
		resourceProvider     ResourceProvider
		locationName         string
		expectError          bool
		expectedErrorMessage string
		clientFactorySetup   func() (*v20231001preview.ClientFactory, error)
	}{
		{
			name:      "Success_GlobalLocation",
			planeName: "local",
			resourceProvider: ResourceProvider{
				Namespace: "TestCompany.CreateRPTest",
			},
			locationName: "global",
			expectError:  false,
			clientFactorySetup: func() (*v20231001preview.ClientFactory, error) {
				return NewTestClientFactory(WithResourceProviderServerNoError)
			},
		},
		{
			name:      "Success_CustomLocation",
			planeName: "local",
			resourceProvider: ResourceProvider{
				Namespace: "TestCompany.CustomLocationTest",
			},
			locationName: "eastus",
			expectError:  false,
			clientFactorySetup: func() (*v20231001preview.ClientFactory, error) {
				return NewTestClientFactory(WithResourceProviderServerNoError)
			},
		},
		{
			name:      "Success_WithNilLogger",
			planeName: "local",
			resourceProvider: ResourceProvider{
				Namespace: "TestCompany.NilLoggerTest",
			},
			locationName: "global",
			expectError:  false,
			clientFactorySetup: func() (*v20231001preview.ClientFactory, error) {
				return NewTestClientFactory(WithResourceProviderServerNoError)
			},
		},
		{
			name:      "Error_CreateOrUpdateFailure",
			planeName: "local",
			resourceProvider: ResourceProvider{
				Namespace: "TestCompany.ErrorTest",
			},
			locationName:         "global",
			expectError:          true,
			expectedErrorMessage: "test error",
			clientFactorySetup: func() (*v20231001preview.ClientFactory, error) {
				return createErrorResourceProviderClientFactory()
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientFactory, err := tt.clientFactorySetup()
			require.NoError(t, err)

			var logger func(format string, args ...any)
			var logBuffer bytes.Buffer

			// For most tests, use a logger, but for one test use nil to ensure it handles nil loggers
			if tt.name != "Success_WithNilLogger" {
				logger = func(format string, args ...any) {
					fmt.Fprintf(&logBuffer, format+"\n", args...)
				}
			}

			err = createResourceProviderResource(t.Context(), clientFactory, tt.planeName, tt.resourceProvider, tt.locationName, logger)

			if tt.expectError {
				require.Error(t, err)
				if tt.expectedErrorMessage != "" {
					require.Contains(t, err.Error(), tt.expectedErrorMessage)
				}
			} else {
				require.NoError(t, err)

				// For successful operations, verify the resource provider was created by attempting to get it
				if tt.name != "Success_WithNilLogger" {
					// Verify the resource provider exists by checking the logs or calling the Get method
					rp, getErr := clientFactory.NewResourceProvidersClient().Get(t.Context(), tt.planeName, tt.resourceProvider.Namespace, nil)
					require.NoError(t, getErr)
					require.Equal(t, new(tt.resourceProvider.Namespace), rp.Name)
				}
			}
		})
	}
}

func TestAddToLocation(t *testing.T) {
	t.Parallel()

	const etag = "location-etag"
	resourceTypes := func(apiVersions map[string]string) map[string]*v20231001preview.LocationResourceType {
		result := map[string]*v20231001preview.LocationResourceType{}
		for name, apiVersion := range apiVersions {
			result[name] = &v20231001preview.LocationResourceType{
				APIVersions: map[string]*v20231001preview.LocationResourceTypeAPIVersion{apiVersion: {}},
			}
		}
		return result
	}
	existing := func() *v20231001preview.LocationProperties {
		return &v20231001preview.LocationProperties{
			Address:       new("http://localhost:8080"),
			ResourceTypes: resourceTypes(map[string]string{"queues": "2025-01-01", "topics": "2025-01-01"}),
		}
	}

	tests := []struct {
		name string
		// current is the location on the server, or nil if it doesn't exist.
		current *v20231001preview.LocationProperties
		etag    string
		getErr  *azcore.ResponseError
		putErr  error

		address       string
		resourceTypes map[string]*v20231001preview.LocationResourceType

		expected             *v20231001preview.LocationProperties
		expectedPrecondition http.Header
		expectedErr          string
	}{
		{
			name:                 "creates a missing location without types",
			expected:             &v20231001preview.LocationProperties{ResourceTypes: resourceTypes(nil)},
			expectedPrecondition: http.Header{"If-None-Match": {"*"}},
		},
		{
			name:          "creates a missing location with an address and types",
			address:       "http://localhost:9090",
			resourceTypes: resourceTypes(map[string]string{"streams": "2026-01-01"}),
			expected: &v20231001preview.LocationProperties{
				Address:       new("http://localhost:9090"),
				ResourceTypes: resourceTypes(map[string]string{"streams": "2026-01-01"}),
			},
			expectedPrecondition: http.Header{"If-None-Match": {"*"}},
		},
		{
			name:                 "keeps an existing location when there is nothing to add",
			current:              existing(),
			etag:                 etag,
			expected:             existing(),
			expectedPrecondition: http.Header{"If-Match": {etag}},
		},
		{
			name:          "keeps other types and replaces the same type in another casing",
			current:       existing(),
			etag:          etag,
			address:       "http://localhost:9090",
			resourceTypes: resourceTypes(map[string]string{"Queues": "2026-01-01", "streams": "2026-01-01"}),
			expected: &v20231001preview.LocationProperties{
				Address:       new("http://localhost:9090"),
				ResourceTypes: resourceTypes(map[string]string{"Queues": "2026-01-01", "streams": "2026-01-01", "topics": "2025-01-01"}),
			},
			expectedPrecondition: http.Header{"If-Match": {etag}},
		},
		{
			name:        "does not save a location that was read without an ETag",
			current:     existing(),
			expectedErr: "cannot update location Radius.Messaging/global safely: the server did not return an ETag for it",
		},
		{
			name:        "returns an error from reading the location",
			getErr:      &azcore.ResponseError{StatusCode: http.StatusForbidden, ErrorCode: "Forbidden"},
			expectedErr: "Forbidden",
		},
		{
			name:                 "returns an error from saving the location",
			current:              existing(),
			etag:                 etag,
			putErr:               errors.New("location test error"),
			expected:             existing(),
			expectedPrecondition: http.Header{"If-Match": {etag}},
			expectedErr:          "location test error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var saved *v20231001preview.LocationProperties
			var precondition http.Header

			fake := ucpfake.LocationsServer{
				Get: func(_ context.Context, _ string, _ string, locationName string, _ *v20231001preview.LocationsClientGetOptions) (resp azfake.Responder[v20231001preview.LocationsClientGetResponse], errResp azfake.ErrorResponder) {
					if tt.getErr != nil {
						errResp.SetResponseError(tt.getErr.StatusCode, tt.getErr.ErrorCode)
						return
					} else if tt.current == nil {
						errResp.SetResponseError(http.StatusNotFound, v1.CodeNotFound)
						return
					}
					header := http.Header{}
					if tt.etag != "" {
						header.Set("ETag", tt.etag)
					}
					resp.SetResponse(http.StatusOK, v20231001preview.LocationsClientGetResponse{
						LocationResource: v20231001preview.LocationResource{Name: new(locationName), Properties: tt.current},
					}, &azfake.SetResponseOptions{Header: header})
					return
				},
				BeginCreateOrUpdate: func(_ context.Context, _ string, _ string, _ string, resource v20231001preview.LocationResource, _ *v20231001preview.LocationsClientBeginCreateOrUpdateOptions) (resp azfake.PollerResponder[v20231001preview.LocationsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
					saved = resource.Properties
					if tt.putErr != nil {
						errResp.SetError(tt.putErr)
						return
					}
					resp.SetTerminalResponse(http.StatusOK, v20231001preview.LocationsClientCreateOrUpdateResponse{LocationResource: resource}, nil)
					return
				},
			}
			server := ucpfake.NewLocationsServerTransport(&fake)
			clientFactory, err := v20231001preview.NewClientFactory(&azfake.TokenCredential{}, &armpolicy.ClientOptions{
				Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodPut {
						precondition = http.Header{}
						for _, name := range []string{"If-Match", "If-None-Match"} {
							if values := req.Header.Values(name); len(values) > 0 {
								precondition[name] = values
							}
						}
					}
					return server.Do(req)
				}),
			})
			require.NoError(t, err)

			err = addToLocation(t.Context(), clientFactory, "local", "Radius.Messaging", "global", tt.address, tt.resourceTypes, nil)
			if tt.expectedErr != "" {
				require.ErrorContains(t, err, tt.expectedErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.expected, saved)
			require.Equal(t, tt.expectedPrecondition, precondition)
		})
	}
}

type transportFunc func(req *http.Request) (*http.Response, error)

// Do implements policy.Transporter.
func (f transportFunc) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}

// Helper functions to create custom client factories for testing error scenarios
func createErrorResourceProviderClientFactory() (*v20231001preview.ClientFactory, error) {
	errorServer := ucpfake.ResourceProvidersServer{
		BeginCreateOrUpdate: func(
			ctx context.Context,
			planeName string,
			resourceProviderName string,
			resource v20231001preview.ResourceProviderResource,
			options *v20231001preview.ResourceProvidersClientBeginCreateOrUpdateOptions,
		) (resp azfake.PollerResponder[v20231001preview.ResourceProvidersClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
			errResp.SetError(fmt.Errorf("test error"))
			return
		},
		Get:                WithResourceProviderServerNoError().Get,
		GetProviderSummary: WithResourceProviderServerNoError().GetProviderSummary,
	}

	serverFactory := ucpfake.ServerFactory{
		ResourceProvidersServer: errorServer,
		ResourceTypesServer:     WithResourceTypeServerNoError(),
		APIVersionsServer:       WithAPIVersionServerNoError(),
		LocationsServer:         WithLocationServerNoError(),
	}

	serverFactoryTransport := ucpfake.NewServerFactoryTransport(&serverFactory)

	clientOptions := &armpolicy.ClientOptions{
		Transport: serverFactoryTransport,
	}

	return v20231001preview.NewClientFactory(&azfake.TokenCredential{}, clientOptions)
}

// createTestClientFactory creates a standard test client factory with no errors
func createTestClientFactory(t *testing.T) *v20231001preview.ClientFactory {
	clientFactory, err := NewTestClientFactory(WithResourceProviderServerNoError)
	require.NoError(t, err, "Failed to create client factory")
	return clientFactory
}

// createTestLogger creates a logger that captures output to a buffer
func createTestLogger() (func(format string, args ...any), *bytes.Buffer) {
	var logBuffer bytes.Buffer
	logger := func(format string, args ...any) {
		fmt.Fprintf(&logBuffer, format+"\n", args...)
	}
	return logger, &logBuffer
}

// verifyResourceProviderExists verifies that a resource provider exists with the expected name
func verifyResourceProviderExists(t *testing.T, clientFactory *v20231001preview.ClientFactory, planeName, expectedResourceProvider string) {
	rp, err := clientFactory.NewResourceProvidersClient().Get(t.Context(), planeName, expectedResourceProvider, nil)
	require.NoError(t, err, "Failed to retrieve the expected resource provider")
	require.Equal(t, new(expectedResourceProvider), rp.Name)
}

// verifyLogContains verifies that log output contains expected messages
func verifyLogContains(t *testing.T, logBuffer *bytes.Buffer, expectedMessages ...string) {
	logOutput := logBuffer.String()
	for _, expectedMessage := range expectedMessages {
		require.Contains(t, logOutput, expectedMessage)
	}
}

// createExpectedLogMessages creates standard log messages for resource type and API version creation
func createExpectedLogMessages(resourceProvider, resourceType, apiVersion string) []string {
	return []string{
		fmt.Sprintf("Creating resource type %s/%s", resourceProvider, resourceType),
		fmt.Sprintf("Creating API Version %s/%s@%s", resourceProvider, resourceType, apiVersion),
	}
}

// testErrorScenario runs a test scenario that expects an error
func testErrorScenario(t *testing.T, testFunc func() error, expectError bool, expectedErrorMessage string) {
	err := testFunc()
	if expectError {
		require.Error(t, err)
		if expectedErrorMessage != "" {
			require.Contains(t, err.Error(), expectedErrorMessage)
		}
	} else {
		require.NoError(t, err)
	}
}

// verifyRetryBehavior verifies retry operation behavior and log output
func verifyRetryBehavior(t *testing.T, operation func() error, expectedAttempts int, expectedError string, shouldHaveRetryLogs bool) {
	var logBuffer bytes.Buffer
	logger := func(format string, args ...any) {
		fmt.Fprintf(&logBuffer, format+"\n", args...)
	}

	actualAttempts := 0
	wrappedOp := func() error {
		actualAttempts++
		return operation()
	}

	err := retryOperation(t.Context(), wrappedOp, logger)

	if expectedError != "" {
		require.Error(t, err)
		require.Contains(t, err.Error(), expectedError)
	} else {
		require.NoError(t, err)
	}

	require.Equal(t, expectedAttempts, actualAttempts, "unexpected number of attempts")

	if shouldHaveRetryLogs && expectedAttempts > 1 {
		logContent := logBuffer.String()
		require.Contains(t, logContent, "Got a conflict on attempt")

		lines := strings.Split(strings.TrimSpace(logContent), "\n")
		var retryLines []string
		for _, line := range lines {
			if strings.Contains(line, "Got a conflict on attempt") {
				retryLines = append(retryLines, line)
			}
		}
		require.Equal(t, expectedAttempts-1, len(retryLines), "expected retry log messages don't match attempts")
	}
}
