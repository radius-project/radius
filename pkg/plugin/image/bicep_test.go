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
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/require"
)

// The Bicep extension goes to the registry in the form Bicep reads: one types.tgz layer with the type files.
func Test_PublishBicepExtension(t *testing.T) {
	server := httptest.NewServer(registry.New())
	t.Cleanup(server.Close)
	host := strings.TrimPrefix(server.URL, "http://")

	require.Equal(t, host+"/plugin-widgets/bicep:0.1.0", BicepExtensionRef(host+"/plugin-widgets:0.1.0"))

	files := map[string][]byte{"index.json": []byte(`{"resources":{}}`), "widgets/types.json": []byte(`[]`)}
	byDigest, err := PublishBicepExtension(t.Context(), host+"/plugin-widgets/bicep:0.1.0", files, true, map[string]string{"org.opencontainers.image.source": "https://github.com/contoso/plugin-widgets"})
	require.NoError(t, err)
	require.Regexp(t, `^`+host+`/plugin-widgets/bicep@sha256:[0-9a-f]{64}$`, byDigest)

	ref, err := name.ParseReference(host+"/plugin-widgets/bicep:0.1.0", name.Insecure)
	require.NoError(t, err)
	desc, err := remote.Get(ref)
	require.NoError(t, err)
	manifest := struct {
		ArtifactType string `json:"artifactType"`
		Config       struct {
			MediaType string `json:"mediaType"`
		} `json:"config"`
		Layers []struct {
			MediaType   string            `json:"mediaType"`
			Digest      string            `json:"digest"`
			Annotations map[string]string `json:"annotations"`
		} `json:"layers"`
		Annotations map[string]string `json:"annotations"`
	}{}
	require.NoError(t, json.Unmarshal(desc.Manifest, &manifest))
	require.Equal(t, "application/vnd.ms.bicep.provider.artifact", manifest.ArtifactType)
	require.Equal(t, "application/vnd.ms.bicep.provider.config.v1+json", manifest.Config.MediaType)
	require.Len(t, manifest.Layers, 1)
	require.Equal(t, "application/vnd.ms.bicep.provider.layer.v1.tar+gzip", manifest.Layers[0].MediaType)
	require.Equal(t, "types.tgz", manifest.Layers[0].Annotations["org.opencontainers.image.title"])
	require.Equal(t, "v1", manifest.Annotations["bicep.serialization.format"])
	require.Equal(t, "https://github.com/contoso/plugin-widgets", manifest.Annotations["org.opencontainers.image.source"])

	layerRef, err := name.NewDigest(host+"/plugin-widgets/bicep@"+manifest.Layers[0].Digest, name.Insecure)
	require.NoError(t, err)
	layer, err := remote.Layer(layerRef)
	require.NoError(t, err)
	rc, err := layer.Compressed()
	require.NoError(t, err)
	defer rc.Close()
	gz, err := gzip.NewReader(rc)
	require.NoError(t, err)
	names := []string{}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		names = append(names, h.Name)
	}
	require.ElementsMatch(t, []string{"index.json", "widgets/types.json"}, names)
}
