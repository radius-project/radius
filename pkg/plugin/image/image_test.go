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

package image

import (
	"archive/tar"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A type with a schema of its own, such as one Go code serves, may keep it anywhere in the repo, and the plugin reads
// it at start, so the image has it.
func Test_FilesLayer_HasEachTypesSchema(t *testing.T) {
	dir := t.TempDir()
	write := func(path, content string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, path)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, path), []byte(content), 0o644))
	}
	write("cloud.yaml", "name: widgets\nnamespace: Widgets\nscope: [projects]\ntypes:\n  - {type: Widgets.Widgets/Widget, schema: code/widgets-widgets-widget.yaml}\n")
	write("code/widgets-widgets-widget.yaml", "typeName: Widgets.Widgets/Widget\n")
	write("code/widget.go", "package code\n")

	layer, err := filesLayer(dir)
	require.NoError(t, err)
	rc, err := layer.Uncompressed()
	require.NoError(t, err)
	defer rc.Close()
	names := []string{}
	tr := tar.NewReader(rc)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if h.Typeflag == tar.TypeReg {
			names = append(names, h.Name)
		}
	}
	require.ElementsMatch(t, []string{"plugin/files/cloud.yaml", "plugin/files/code/widgets-widgets-widget.yaml"}, names)
}
