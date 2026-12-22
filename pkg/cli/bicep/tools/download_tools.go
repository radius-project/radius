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
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"time"
)

const (
	// bicepVersion is the pinned version of the Bicep CLI to download.
	// Keep synchronized with build/tools.yaml; upgrades require registry compatibility testing.
	bicepVersion = "v0.49.2"

	// BicepVersion is the version of the Bicep CLI downloaded by rad.
	BicepVersion = bicepVersion

	// binaryRepo is the name of the remote bicep binary repository
	binaryRepo = "https://github.com/Azure/bicep/releases/download/" + bicepVersion + "/"

	// bicepDownloadTimeout bounds one HTTP attempt, including reading the body.
	bicepDownloadTimeout = 5 * time.Minute
)

// validPlatforms is a map of valid platforms to download for. The key is the combination of GOOS and GOARCH.
var validPlatforms = map[string]string{
	"windows-amd64": "bicep-win-x64",
	"windows-arm64": "bicep-win-arm64",
	"linux-amd64":   "bicep-linux-x64",
	"linux-arm64":   "bicep-linux-arm64",
	"darwin-amd64":  "bicep-osx-x64",
	"darwin-arm64":  "bicep-osx-arm64",
}

// Generated from build/tools.yaml by make update-tools; do not edit these pins.
var bicepChecksums = map[string]string{
	"bicep-osx-x64":       "1403cd4b17178c40ee87a40222ce318a31a2b95db7bbcd964c03780cad89dc5e",
	"bicep-osx-arm64":     "8ae74a6cf9cbba0cb220c40cf0e955f98d59df950afab07c21b7bcb78c9c5d68",
	"bicep-linux-x64":     "0ab9de90c2493f206f8281bae74f9ee2d5ed3605548dab1adf41fef185e1f7c5",
	"bicep-linux-arm64":   "48d8f152bd78c8848a41a07ac2d12b573306d9329fc961a85354a98a95cc275e",
	"bicep-win-x64.exe":   "acfff0453c9bcf442aa97103acbcd845ef366634e6ea2a2ba5734514409ce9c3",
	"bicep-win-arm64.exe": "0576e45158736546ef16bf0f5f6403cb3ec88cc560b23f802bb9d48e0edf65ea",
}

// GetLocalFilepath returns the local binary file path. It does not verify that the file
// exists on disk.
//

// GetLocalFilepath checks for an override path in an environment variable, and if it exists, returns it. If not, it
// returns the path to the binary in the user's home directory. It returns an error if it cannot find the user's home
// directory or if the filename is invalid.
func GetLocalFilepath(overrideEnvVarName string, binaryName string) (string, error) {
	override, err := getOverridePath(overrideEnvVarName, binaryName)
	if err != nil {
		return "", err
	} else if override != "" {
		return override, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("could not find home directory: %v", err)
	}

	filename, err := getFilename(binaryName)
	if err != nil {
		return "", err
	}

	return path.Join(home, ".rad", "bin", filename), nil
}

func getOverridePath(overrideEnvVarName string, binaryName string) (string, error) {
	override := os.Getenv(overrideEnvVarName)
	if override == "" {
		// not overridden
		return "", nil
	}

	file, err := os.Stat(override)
	if err != nil {
		return "", fmt.Errorf("cannot locate %s on overridden path %s: %v", binaryName, override, err)
	}

	if !file.IsDir() {
		return override, nil
	}

	filename, err := getFilename(binaryName)
	if err != nil {
		return "", err
	}
	override = path.Join(override, filename)
	_, err = os.Stat(override)
	if err != nil {
		return "override", fmt.Errorf("cannot locate %s on overridden path %s: %v", binaryName, override, err)
	}

	return override, nil
}

// GetValidPlatform returns the valid platform for the current OS and architecture.
//

// GetValidPlatform checks if the given OS and architecture combination is supported and returns the corresponding
// platform string if it is, or an error if it is not.
func GetValidPlatform(currentOS, currentArch string) (string, error) {
	platform, ok := validPlatforms[currentOS+"-"+currentArch]
	if !ok {
		return "", fmt.Errorf("unsupported platform %s/%s", currentOS, currentArch)
	}
	return platform, nil
}

// DownloadToFolder downloads Bicep, replacing the destination only after verifying its SHA-256 checksum.
func DownloadToFolder(filepath string) error {
	binary, err := GetValidPlatform(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return err
	}

	binaryName, err := getFilename(binary)
	if err != nil {
		return err
	}

	return downloadToFolder(filepath, binaryRepo+binaryName, bicepChecksums[binaryName])
}

func downloadToFolder(filename, downloadURL, expectedChecksum string) error {
	if expectedChecksum == "" {
		return fmt.Errorf("%w: no pinned SHA-256 checksum for bicep from %s", ErrChecksum, downloadURL)
	}
	expected, err := hex.DecodeString(expectedChecksum)
	if err != nil || len(expected) != sha256.Size {
		return fmt.Errorf("%w: invalid pinned SHA-256 checksum for bicep from %s", ErrChecksum, downloadURL)
	}

	client := &http.Client{Timeout: bicepDownloadTimeout}
	resp, err := client.Get(downloadURL)
	if err != nil {
		return fmt.Errorf("failed to download bicep from %s: %w", downloadURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to download bicep from %s: unexpected HTTP status %s", downloadURL, resp.Status)
	}

	if err := os.MkdirAll(filepath.Dir(filename), os.ModePerm); err != nil {
		return fmt.Errorf("failed to create folder %s: %w", filepath.Dir(filename), err)
	}

	// Keep the installed binary intact if the download or file write fails.
	bicepBinary, err := os.CreateTemp(filepath.Dir(filename), ".bicep-*")
	if err != nil {
		return fmt.Errorf("failed to create temporary bicep file: %w", err)
	}
	defer os.Remove(bicepBinary.Name())
	defer bicepBinary.Close()

	hash := sha256.New()
	if _, err := io.Copy(io.MultiWriter(bicepBinary, hash), resp.Body); err != nil {
		return fmt.Errorf("failed to download bicep from %s: %w", downloadURL, err)
	}
	if actualChecksum := hash.Sum(nil); !bytes.Equal(actualChecksum, expected) {
		return fmt.Errorf("%w for bicep from %s: expected SHA-256 %s, got %x", ErrChecksum, downloadURL, expectedChecksum, actualChecksum)
	}
	if err := bicepBinary.Chmod(0o755); err != nil {
		return fmt.Errorf("failed to change permissions for %s: %w", filename, err)
	}
	if err := bicepBinary.Close(); err != nil {
		return fmt.Errorf("failed to close downloaded bicep file %s: %w", filename, err)
	}
	if err := os.Rename(bicepBinary.Name(), filename); err != nil {
		return fmt.Errorf("failed to replace bicep binary %s: %w", filename, err)
	}

	return nil
}

func getFilename(base string) (string, error) {
	switch runtime.GOOS {
	case "darwin", "linux":
		return base, nil
	case "windows":
		return base + ".exe", nil
	default:
		return "", fmt.Errorf("unsupported platform %s/%s", runtime.GOOS, runtime.GOARCH)
	}
}
