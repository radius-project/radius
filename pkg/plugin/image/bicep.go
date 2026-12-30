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
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/memory"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/credentials"
	"oras.land/oras-go/v2/registry/remote/retry"
)

// The media types of a Bicep extension in a registry, as Bicep publishes and restores one.
const (
	bicepArtifactType = "application/vnd.ms.bicep.provider.artifact"
	bicepConfigType   = "application/vnd.ms.bicep.provider.config.v1+json"
	bicepLayerType    = "application/vnd.ms.bicep.provider.layer.v1.tar+gzip"
)

// BicepExtensionRef returns where the Bicep extension of a plugin image goes: the image's repository with /bicep, and
// the same tag, such as ghcr.io/contoso/plugin-gcp/bicep:0.1.0 for ghcr.io/contoso/plugin-gcp:0.1.0. It returns ""
// for an image with no tag.
func BicepExtensionRef(image string) string {
	ref, err := name.NewTag(image, name.StrictValidation)
	if err != nil {
		return ""
	}
	return ref.Context().Name() + "/bicep:" + ref.TagStr()
}

// PublishBicepExtension pushes the Bicep extension made of files, such as folder.Plugin.BicepFiles returns, to ref,
// and returns it by digest. It signs in to the registry as docker does.
func PublishBicepExtension(ctx context.Context, ref string, files map[string][]byte, insecure bool, annotations map[string]string) (string, error) {
	tag, err := name.NewTag(ref, refOptions(insecure)...)
	if err != nil {
		return "", err
	}
	layer, err := typesArchive(files)
	if err != nil {
		return "", err
	}
	store := memory.New()
	config := content.NewDescriptorFromBytes(bicepConfigType, []byte("{}"))
	if err := store.Push(ctx, config, bytes.NewReader([]byte("{}"))); err != nil {
		return "", err
	}
	layerDesc := content.NewDescriptorFromBytes(bicepLayerType, layer)
	layerDesc.Annotations = map[string]string{ocispec.AnnotationTitle: "types.tgz"}
	if err := store.Push(ctx, layerDesc, bytes.NewReader(layer)); err != nil {
		return "", err
	}
	manifestAnnotations := map[string]string{"bicep.serialization.format": "v1"}
	for k, v := range annotations {
		manifestAnnotations[k] = v
	}
	manifest, err := oras.PackManifest(ctx, store, oras.PackManifestVersion1_1, bicepArtifactType, oras.PackManifestOptions{
		ConfigDescriptor: &config, Layers: []ocispec.Descriptor{layerDesc}, ManifestAnnotations: manifestAnnotations,
	})
	if err != nil {
		return "", err
	}
	if err := store.Tag(ctx, manifest, tag.TagStr()); err != nil {
		return "", err
	}
	repo, err := remote.NewRepository(tag.Context().Name())
	if err != nil {
		return "", err
	}
	docker, err := credentials.NewStoreFromDocker(credentials.StoreOptions{})
	if err != nil {
		return "", err
	}
	repo.Client = &auth.Client{Client: retry.DefaultClient, Cache: auth.NewCache(), Credential: credentials.Credential(docker)}
	repo.PlainHTTP = insecure
	if _, err := oras.Copy(ctx, store, tag.TagStr(), repo, tag.TagStr(), oras.DefaultCopyOptions); err != nil {
		return "", fmt.Errorf("failed to push the Bicep extension to %s: %w", ref, err)
	}
	return tag.Context().Digest(manifest.Digest.String()).String(), nil
}

// typesArchive returns the files as a gzipped tar, in a fixed order with no times, so the same files give the same
// digest.
func typesArchive(files map[string][]byte) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	for _, path := range paths {
		if strings.HasPrefix(path, "/") || strings.Contains(path, "..") {
			return nil, fmt.Errorf("the Bicep file %s isn't a relative path", path)
		}
		if err := tw.WriteHeader(&tar.Header{Name: path, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(files[path]))}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(files[path]); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
