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

package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/radius-project/radius/internal/tooling"
	"github.com/stretchr/testify/require"
)

func TestDownloadToFolder(t *testing.T) {
	t.Parallel()

	const contents = "downloaded binary"
	checksum := fmt.Sprintf("%x", sha256.Sum256([]byte(contents)))
	for _, tt := range []struct {
		name             string
		status           int
		truncated        bool
		expectedChecksum string
		wantErr          string
	}{
		{name: "success", status: http.StatusOK, expectedChecksum: checksum},
		{name: "uppercase checksum", status: http.StatusOK, expectedChecksum: strings.ToUpper(checksum)},
		{name: "checksum mismatch", status: http.StatusOK, expectedChecksum: strings.Repeat("0", 64), wantErr: "checksum verification failed"},
		{name: "missing checksum", status: http.StatusOK, wantErr: "no pinned SHA-256 checksum"},
		{name: "malformed checksum", status: http.StatusOK, expectedChecksum: "invalid", wantErr: "invalid pinned SHA-256 checksum"},
		{name: "not found", status: http.StatusNotFound, expectedChecksum: checksum, wantErr: "404 Not Found"},
		{name: "gateway timeout", status: http.StatusGatewayTimeout, expectedChecksum: checksum, wantErr: "504 Gateway Timeout"},
		{name: "partial content", status: http.StatusPartialContent, expectedChecksum: checksum, wantErr: "206 Partial Content"},
		{name: "interrupted download", status: http.StatusOK, expectedChecksum: checksum, truncated: true, wantErr: "unexpected EOF"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.expectedChecksum == "" || tt.expectedChecksum == "invalid" {
					t.Error("download attempted without a valid checksum pin")
				}
				if tt.truncated {
					w.Header().Set("Content-Length", fmt.Sprint(len(contents)+10))
				}
				w.WriteHeader(tt.status)
				_, err := w.Write([]byte(contents))
				if err != nil {
					t.Errorf("write download response: %v", err)
				}
			}))
			defer server.Close()

			for _, installed := range []bool{false, true} {
				t.Run(fmt.Sprintf("installed=%t", installed), func(t *testing.T) {
					filename := filepath.Join(t.TempDir(), "bin", "bicep")
					const previous = "previous binary"
					if installed {
						require.NoError(t, os.MkdirAll(filepath.Dir(filename), 0o755))
						require.NoError(t, os.WriteFile(filename, []byte(previous), 0o755))
					}

					err := downloadToFolder(filename, server.URL, tt.expectedChecksum)
					if tt.wantErr == "" {
						require.NoError(t, err)
						actual, err := os.ReadFile(filename)
						require.NoError(t, err)
						require.Equal(t, contents, string(actual))
						if runtime.GOOS != "windows" {
							info, err := os.Stat(filename)
							require.NoError(t, err)
							require.Equal(t, os.FileMode(0o755), info.Mode().Perm())
						}
					} else {
						require.ErrorContains(t, err, tt.wantErr)
						require.ErrorContains(t, err, server.URL)
						if tt.status == http.StatusOK && !tt.truncated {
							require.ErrorIs(t, err, ErrChecksum)
						}
						if installed {
							actual, err := os.ReadFile(filename)
							require.NoError(t, err)
							require.Equal(t, previous, string(actual))
						} else {
							_, err := os.Stat(filename)
							require.ErrorIs(t, err, os.ErrNotExist)
						}
					}

					temporaryFiles, err := filepath.Glob(filepath.Join(filepath.Dir(filename), ".bicep-*"))
					require.NoError(t, err)
					require.Empty(t, temporaryFiles)
				})
			}
		})
	}
}

func TestBicepToolManifest(t *testing.T) {
	t.Parallel()

	manifest, err := tooling.LoadManifest(filepath.Join("..", "..", "..", "..", "build", "tools.yaml"))
	require.NoError(t, err)

	for _, tool := range manifest.Tools {
		if tool.Name != "bicep" {
			continue
		}

		require.Equal(t, tool.Version, bicepVersion, "the build and distributed CLI must pin the same Bicep version")
		for platform, entry := range tool.Platforms {
			t.Run(platform, func(t *testing.T) {
				t.Parallel()

				currentOS, currentArch, ok := strings.Cut(platform, "_")
				require.True(t, ok)
				asset, err := GetValidPlatform(currentOS, currentArch)
				require.NoError(t, err)
				if currentOS == "windows" {
					asset += ".exe"
				}
				require.Equal(t, entry.Asset, asset, "the installer and distributed CLI must download the same asset")
				require.Equal(t, entry.Checksum, bicepChecksums[asset], "the build and distributed CLI must pin the same Bicep checksum")
				values, err := tool.TemplateValues(platform, tool.Version)
				require.NoError(t, err)
				downloadURL, err := tooling.ExpandTemplate(tool.DownloadTemplate, values)
				require.NoError(t, err)
				require.Equal(t, downloadURL, binaryRepo+asset)
			})
		}
		root := t.TempDir()
		sourcePath := filepath.Join("pkg", "cli", "bicep", "tools", "download_tools.go")
		contents, err := os.ReadFile("download_tools.go")
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, sourcePath)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, sourcePath), contents, 0o644))
		require.NoError(t, tooling.SyncVersionFiles(root, tool))
		generated, err := os.ReadFile(filepath.Join(root, sourcePath))
		require.NoError(t, err)
		require.Equal(t, string(contents), string(generated), "run make update-tools to synchronize the embedded Bicep pins")
		return
	}

	t.Fatal("Bicep is missing from build/tools.yaml")
}

func TestGetValidPlatform(t *testing.T) {
	osArchTests := []struct {
		currentOS   string
		currentArch string
		out         string
		err         error
	}{
		{
			currentOS:   "darwin",
			currentArch: "amd64",
			out:         "bicep-osx-x64",
		},
		{
			currentOS:   "darwin",
			currentArch: "arm64",
			out:         "bicep-osx-arm64",
		},
		{
			currentOS:   "windows",
			currentArch: "amd64",
			out:         "bicep-win-x64",
		},
		{
			currentOS:   "windows",
			currentArch: "arm64",
			out:         "bicep-win-arm64",
		},
		{
			currentOS:   "linux",
			currentArch: "amd64",
			out:         "bicep-linux-x64",
		},
		{
			currentOS:   "linux",
			currentArch: "arm",
			out:         "",
			err:         errors.New("unsupported platform linux/arm"),
		},
		{
			currentOS:   "linux",
			currentArch: "arm64",
			out:         "bicep-linux-arm64",
		},
	}

	for _, tc := range osArchTests {
		t.Run(tc.currentOS+"-"+tc.currentArch, func(t *testing.T) {
			platform, err := GetValidPlatform(tc.currentOS, tc.currentArch)
			if tc.err != nil {
				require.ErrorContains(t, err, err.Error())
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.out, platform, "GetValidPlatform() got = %v, want %v", platform, tc.out)
			if tc.err == nil {
				if tc.currentOS == "windows" {
					platform += ".exe"
				}
				checksum, err := hex.DecodeString(bicepChecksums[platform])
				require.NoError(t, err)
				require.Len(t, checksum, sha256.Size, "every supported platform must have a pinned SHA-256 checksum")
			}
		})
	}
}
