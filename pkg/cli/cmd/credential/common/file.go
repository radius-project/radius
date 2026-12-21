/*
Copyright 2026 The Radius Authors.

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

package common

import (
	"os"

	"github.com/radius-project/radius/pkg/cli/clierrors"
)

// ReadCredentialFile reads the credential file at path and checks its content with validate, so an invalid file is
// rejected before it is sent to Radius.
func ReadCredentialFile(path string, validate func([]byte) error) (string, error) {
	if path == "" {
		return "", clierrors.Message("The credential file path cannot be empty.")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", clierrors.Message("Unable to read the credential file %q: %v", path, err)
	}
	if err := validate(data); err != nil {
		return "", clierrors.Message("The credential file %q is not valid: %v", path, err)
	}
	return string(data), nil
}
