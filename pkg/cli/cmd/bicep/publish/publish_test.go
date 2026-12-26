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

package publish

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/radius-project/radius/pkg/cli/bicep"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/test/radcli"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content/memory"
	"oras.land/oras-go/v2/registry"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/errcode"
)

func TestRunner_extractDestination(t *testing.T) {
	tests := []struct {
		name    string
		target  string
		want    *destination
		wantErr bool
	}{
		{
			name:    "no target",
			want:    nil,
			wantErr: true,
		},
		{
			name:    "no tag",
			target:  "ghcr.io/test-registry/test/repo",
			want:    nil,
			wantErr: true,
		},
		{
			name:    "no repo",
			target:  "ghcr.io/test-registry",
			want:    nil,
			wantErr: true,
		},
		{
			name:   "host docker.io",
			target: "docker.io/repo:tag",
			want: &destination{
				host: "index.docker.io",
				repo: "repo",
				tag:  "tag",
				name: "docker.io/repo"},
			wantErr: false,
		},
		{
			name:   "host registry-1.docker.io",
			target: "docker.io/repo:tag",
			want: &destination{
				host: "index.docker.io",
				repo: "repo",
				tag:  "tag",
				name: "docker.io/repo"},
			wantErr: false,
		},
		{
			name:   "registry port",
			target: "localhost:5000/repo:tag",
			want: &destination{
				host: "localhost:5000",
				repo: "repo",
				tag:  "tag",
				name: "localhost:5000/repo"},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &Runner{
				Target: tt.target,
			}
			got, err := r.extractDestination()
			if (err != nil) != tt.wantErr {
				t.Errorf("Runner.extractDestination() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Runner.extractDestination() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRunner_extractDestination_EnhancedErrors(t *testing.T) {
	lowercaseHint := "The OCI repository path must be all lowercase."
	filenameHint := "The local Bicep file name may contain uppercase characters."

	tests := []struct {
		name                   string
		target                 string
		wantErr                bool
		expectedErrContains    []string
		expectedErrNotContains []string
	}{
		{
			name:    "uppercase in repository name",
			target:  "localhost:5000/myregistry/Data/mySqlDatabases/kubernetes/kubernetesmysql:latest",
			wantErr: true,
			expectedErrContains: []string{
				"Invalid OCI reference",
				"br:",
				lowercaseHint,
				filenameHint,
			},
			expectedErrNotContains: []string{
				"Bicep templates must be all lower case",
			},
		},
		{
			name:    "uppercase at start of repository",
			target:  "localhost:5000/MyRegistry/data:latest",
			wantErr: true,
			expectedErrContains: []string{
				"Invalid OCI reference",
				"br:",
				lowercaseHint,
				filenameHint,
			},
			expectedErrNotContains: []string{
				"Bicep templates must be all lower case",
			},
		},
		{
			name:    "original issue uppercase repository path",
			target:  "ghcr.io/zachcasper/tutorial/webServices:latest",
			wantErr: true,
			expectedErrContains: []string{
				"Invalid OCI reference",
				`br:ghcr.io/zachcasper/tutorial/webServices:latest`,
				lowercaseHint,
				filenameHint,
			},
			expectedErrNotContains: []string{
				"Bicep templates must be all lower case",
			},
		},
		{
			name:    "uppercase repository with digest",
			target:  "ghcr.io/team/Recipe@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			wantErr: true,
			expectedErrContains: []string{
				"Invalid OCI reference",
				lowercaseHint,
				filenameHint,
			},
			expectedErrNotContains: []string{
				"Bicep templates must be all lower case",
			},
		},
		{
			name:    "invalid registry with uppercase repository path",
			target:  "invalid host!/Team/repo:latest",
			wantErr: true,
			expectedErrContains: []string{
				"Invalid OCI reference",
				"br:",
				"invalid registry",
			},
			expectedErrNotContains: []string{
				lowercaseHint,
			},
		},
		{
			name:    "invalid registry whose host contains the repository error prefix",
			target:  "foo: invalid repository/Team/repo:latest",
			wantErr: true,
			expectedErrContains: []string{
				"Invalid OCI reference",
				"br:",
				"invalid registry",
			},
			expectedErrNotContains: []string{
				lowercaseHint,
			},
		},
		{
			name:    "invalid registry whose host is the phrase invalid repository",
			target:  "invalid repository/Team/repo:latest",
			wantErr: true,
			expectedErrContains: []string{
				"Invalid OCI reference",
				"br:",
				"invalid registry",
			},
			expectedErrNotContains: []string{
				lowercaseHint,
			},
		},
		{
			name:    "empty registry with uppercase repository path",
			target:  "/webServices:latest",
			wantErr: true,
			expectedErrContains: []string{
				"Invalid OCI reference",
				"br:",
			},
			expectedErrNotContains: []string{
				lowercaseHint,
			},
		},
		{
			name:    "invalid tag starting with hyphen",
			target:  "localhost:5000/myregistry/data:-invalid",
			wantErr: true,
			expectedErrContains: []string{
				"Invalid OCI reference",
				"br:",
			},
			expectedErrNotContains: []string{
				lowercaseHint,
			},
		},
		{
			name:    "invalid tag with uppercase letters",
			target:  "ghcr.io/team/recipe:feature/AddCache",
			wantErr: true,
			expectedErrContains: []string{
				"Invalid OCI reference",
				"br:",
			},
			expectedErrNotContains: []string{
				lowercaseHint,
			},
		},
		{
			name:    "missing repository",
			target:  "localhost:5000",
			wantErr: true,
			expectedErrContains: []string{
				"Invalid OCI reference",
				"br:",
			},
			expectedErrNotContains: []string{
				lowercaseHint,
			},
		},
		{
			name:    "valid lowercase repository",
			target:  "localhost:5000/myregistry/data/mysqldatabases/kubernetes/kubernetesmysql:latest",
			wantErr: false,
		},
		{
			name:    "valid with hyphens and underscores",
			target:  "localhost:5000/my-registry/my_data:v1.0.0",
			wantErr: false,
		},
		{
			name:    "valid uppercase tag",
			target:  "ghcr.io/team/recipe:Latest",
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &Runner{
				Target: tt.target,
			}
			_, err := r.extractDestination()
			if (err != nil) != tt.wantErr {
				t.Errorf("Runner.extractDestination() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err != nil && tt.wantErr {
				errStr := err.Error()
				for _, expectedStr := range tt.expectedErrContains {
					if !strings.Contains(errStr, expectedStr) {
						t.Errorf("Runner.extractDestination() error = %q, expected to contain %q", errStr, expectedStr)
					}
				}
				for _, unexpectedStr := range tt.expectedErrNotContains {
					if strings.Contains(errStr, unexpectedStr) {
						t.Errorf("Runner.extractDestination() error = %q, did not expect to contain %q", errStr, unexpectedStr)
					}
				}
			}
		})
	}
}

func Test_ociRepositoryPath(t *testing.T) {
	tests := []struct {
		name   string
		target string
		want   string
	}{
		{
			name:   "host and tag",
			target: "ghcr.io/zachcasper/tutorial/webServices:latest",
			want:   "zachcasper/tutorial/webServices",
		},
		{
			name:   "registry port",
			target: "localhost:5000/MyRegistry/data:latest",
			want:   "MyRegistry/data",
		},
		{
			name:   "ipv6 registry port",
			target: "[::1]:5000/Team/repo:latest",
			want:   "Team/repo",
		},
		{
			name:   "digest",
			target: "ghcr.io/team/Recipe@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			want:   "team/Recipe",
		},
		{
			name:   "tag and digest",
			target: "ghcr.io/team/Recipe:latest@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			want:   "team/Recipe",
		},
		{
			name:   "uppercase letters only in tag",
			target: "ghcr.io/team/recipe:feature/AddCache",
			want:   "team/recipe",
		},
		{
			name:   "hostless reference",
			target: "webServices:latest",
			want:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ociRepositoryPath(tt.target); got != tt.want {
				t.Errorf("ociRepositoryPath(%q) = %q, want %q", tt.target, got, tt.want)
			}
		})
	}
}

func Test_pushBlob(t *testing.T) {
	tests := []struct {
		name      string
		mediaType string
		blob      []byte
		target    oras.Target
		wantDesc  ocispec.Descriptor
		wantErr   bool
	}{
		{
			name:      "push layer blob",
			mediaType: layerMediaType,
			blob:      []byte("layer"),
			target:    memory.New(),
			wantDesc: ocispec.Descriptor{
				MediaType: layerMediaType,
				Digest:    digest.FromBytes([]byte("layer")),
				Size:      int64(len([]byte("layer"))),
			},
			wantErr: false,
		},
		{
			name:      "push config blob",
			mediaType: configMediaType,
			blob:      []byte("config"),
			target:    memory.New(),
			wantDesc: ocispec.Descriptor{
				MediaType: configMediaType,
				Digest:    digest.FromBytes([]byte("config")),
				Size:      int64(len([]byte("config"))),
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotDesc, err := pushBlob(t.Context(), tt.mediaType, tt.blob, tt.target)
			if (err != nil) != tt.wantErr {
				t.Errorf("pushBlob() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(gotDesc, tt.wantDesc) {
				t.Errorf("pushBlob() = %v, want %v", gotDesc, tt.wantDesc)
			}
		})
	}
}

func Test_generateManifestContent(t *testing.T) {
	tests := []struct {
		name             string
		config           ocispec.Descriptor
		layers           []ocispec.Descriptor
		expectedManifest ocispec.Manifest
		wantErr          bool
	}{
		{
			name: "generate manifest content",
			config: ocispec.Descriptor{
				MediaType: configMediaType,
				Digest:    digest.FromBytes([]byte("config")),
				Size:      int64(len([]byte("config"))),
			},
			layers: []ocispec.Descriptor{
				{
					MediaType: layerMediaType,
					Digest:    digest.FromBytes([]byte("layer")),
					Size:      int64(len([]byte("layer"))),
				},
			},
			expectedManifest: ocispec.Manifest{
				Config: ocispec.Descriptor{
					MediaType: configMediaType,
					Digest:    digest.FromBytes([]byte("config")),
					Size:      int64(len([]byte("config"))),
				},
				Layers: []ocispec.Descriptor{
					{
						MediaType: layerMediaType,
						Digest:    digest.FromBytes([]byte("layer")),
						Size:      int64(len([]byte("layer"))),
					},
				},
				Versioned: specs.Versioned{SchemaVersion: 2},
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := generateManifestContent(tt.config, tt.layers...)
			if (err != nil) != tt.wantErr {
				t.Errorf("generateManifestContent() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			want, err := json.Marshal(tt.expectedManifest)
			require.NoError(t, err)

			if !reflect.DeepEqual(got, want) {
				t.Errorf("generateManifestContent() = %v, want %v", got, want)
			}
		})
	}
}

func TestRunner_prepareDestination(t *testing.T) {
	tests := []struct {
		name      string
		dest      *destination
		plainHTTP bool
		want      *remote.Repository
		wantErr   bool
	}{
		{
			name: "prepare destination",
			dest: &destination{
				host: "index.docker.io",
				repo: "repo",
				tag:  "tag",
			},
			plainHTTP: false,
			want: &remote.Repository{
				Reference: registry.Reference{
					Registry:   "index.docker.io",
					Repository: "repo",
					Reference:  "tag",
				},
			},
			wantErr: false,
		},
		{
			name: "prepare destination : local registry",
			dest: &destination{
				host: "localhost:8000",
				repo: "repo",
				tag:  "tag",
			},
			plainHTTP: true,
			want: &remote.Repository{
				Reference: registry.Reference{
					Registry:   "localhost:8000",
					Repository: "repo",
					Reference:  "tag",
				},
				PlainHTTP: true,
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &Runner{
				Destination: tt.dest,
				PlainHTTP:   tt.plainHTTP,
			}
			got, err := r.prepareDestination()
			if (err != nil) != tt.wantErr {
				t.Errorf("Runner.prepareDestination() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			require.Equal(t, tt.want.Reference.Registry, got.Reference.Registry)
			require.Equal(t, tt.want.Reference.Repository, got.Reference.Repository)
			require.Equal(t, tt.want.PlainHTTP, got.PlainHTTP)
		})
	}
}

func TestRunner_Validate(t *testing.T) {
	tests := []radcli.ValidateInput{
		{
			Name:          "No flags",
			Input:         []string{},
			ExpectedValid: false,
			ConfigHolder: framework.ConfigHolder{
				ConfigFilePath: "",
			},
		},
		{
			Name: "With file flag but no target flag",
			Input: []string{
				"--file",
				"redis.recipe.bicep",
			},
			ExpectedValid: false,
			ConfigHolder: framework.ConfigHolder{
				ConfigFilePath: "",
			},
		},
		{
			Name: "With file and target flags",
			Input: []string{
				"--file",
				"redis.recipe.bicep",
				"--target",
				"br:ghcr.io/test-registry/test/repo:tag",
			},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				ConfigFilePath: "",
			},
		},
		{
			Name: "With file and target w/o `br` flags",
			Input: []string{
				"--file",
				"redis.recipe.bicep",
				"--target",
				"ghcr.io/test-registry/test/repo:tag",
			},
			ExpectedValid: false,
			ConfigHolder: framework.ConfigHolder{
				ConfigFilePath: "",
			},
		},
	}
	radcli.SharedValidateValidation(t, NewCommand, tests)
}

func TestRunner_Run_PrepareTemplateError(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	bicepMock := bicep.NewMockInterface(ctrl)
	bicepMock.EXPECT().
		PrepareTemplate(gomock.Any(), "redis.recipe.bicep").
		Return(nil, bicep.RadiusExtensionPin{}, errors.New("failed to build template")).
		Times(1)

	runner := &Runner{
		Bicep:  bicepMock,
		Output: &output.MockOutput{},
		File:   "redis.recipe.bicep",
		Target: "ghcr.io/test-registry/test/repo:tag",
	}

	err := runner.Run(t.Context())
	require.Error(t, err)
	require.Contains(t, err.Error(), `Failed to prepare Bicep file "redis.recipe.bicep"`)
}

func getError(registerUrl string, statusCode int) *errcode.ErrorResponse {

	err := &errcode.ErrorResponse{
		URL:        &url.URL{Host: registerUrl},
		StatusCode: statusCode,
	}

	return err
}

func TestHandleErrorResponse(t *testing.T) {

	httpErrA := getError("myregistry.azurecr.io", http.StatusUnauthorized)
	httpErrB := getError("otherregistry.gcr.io", http.StatusUnauthorized)
	httpErrC := getError("myregistry.azurecr.io", http.StatusForbidden)
	httpErrD := getError("myregistry.azurecr.io", http.StatusNotFound)
	httpErrE := getError("myregistry.azurecr.io", http.StatusInternalServerError)

	testCases := []struct {
		httpErr       *errcode.ErrorResponse
		message       string
		expectedError string
	}{
		{httpErrA, "Unauthorized - Includes Azure login info", fmt.Sprintf("Unauthorized: Please login to %q\nFor more details visit: https://learn.microsoft.com/en-us/azure/container-registry/container-registry-authentication?tabs=azure-cli Cause: \"//myregistry.azurecr.io\": response status code 401: Unauthorized.", httpErrA.URL.Host)},
		{httpErrB, "Standard unauthorized message", fmt.Sprintf("Unauthorized: Please login to %q Cause: %q: response status code 401: Unauthorized.", httpErrB.URL.Host, "//"+httpErrB.URL.Host)},
		{httpErrC, "Forbidden error", fmt.Sprintf("Forbidden: You don't have permission to push to %q Cause: %q: response status code 403: Forbidden.", httpErrC.URL.Host, "//"+httpErrC.URL.Host)},
		{httpErrD, "Not found error", fmt.Sprintf("Not Found: Unable to find registry %q Cause: %q: response status code 404: Not Found.", httpErrD.URL.Host, "//"+httpErrD.URL.Host)},
		{httpErrE, "Internal server error", fmt.Sprintf("Something went wrong Cause: %q: response status code 500: Internal Server Error.", "//"+httpErrE.URL.Host)},
	}

	for _, tc := range testCases {
		t.Run(tc.message, func(t *testing.T) {
			httpErr := &errcode.ErrorResponse{
				Method:     tc.httpErr.Method,
				URL:        tc.httpErr.URL,
				StatusCode: tc.httpErr.StatusCode,
			}

			result := handleErrorResponse(httpErr, tc.message)
			expected := fmt.Sprintf("%s\n%s", tc.message, tc.expectedError)
			require.Equal(t, expected, result.Error())
		})
	}
}

func TestRunner_Run_PrintsPinnedRecipeURL(t *testing.T) {
	// The fake registry accepts every push: HEAD reports that nothing exists yet,
	// POST starts a blob upload, and PUT completes a blob upload or stores a manifest.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			w.Header().Set("Location", r.URL.Path+"upload")
			w.WriteHeader(http.StatusAccepted)
		case http.MethodPut:
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	bicepMock := bicep.NewMockInterface(gomock.NewController(t))
	bicepMock.EXPECT().PrepareTemplate(gomock.Any(), "recipe.bicep").Return(map[string]any{}, bicep.RadiusExtensionPin{}, nil)
	outputSink := &output.MockOutput{}
	repository := strings.TrimPrefix(server.URL, "http://") + "/test/recipe"
	runner := &Runner{
		Bicep:     bicepMock,
		Output:    outputSink,
		File:      "recipe.bicep",
		Target:    repository + ":v1",
		PlainHTTP: true,
	}

	require.NoError(t, runner.Run(t.Context()))

	var lines []string
	for _, write := range outputSink.Writes {
		logOutput := write.(output.LogOutput)
		lines = append(lines, fmt.Sprintf(logOutput.Format, logOutput.Params...))
	}
	printed := strings.Join(lines, "\n")
	pinned := regexp.QuoteMeta(repository) + "@sha256:[0-9a-f]{64}$"
	require.Regexp(t, "(?m)^Pushed to "+pinned, printed)
	require.Regexp(t, "(?m)Recipe url: "+pinned, printed)
}
