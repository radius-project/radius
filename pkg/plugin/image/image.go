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

// Package image builds and reads plugin images. A plugin's image is a base image with a layer with the plugin's files
// and a layer with its binary: a build of its Go code, or else cmd/plugin. With no base image given, the base is a
// public distroless image and the binary is built with the Go toolchain against rad's Radius version; a plugin base
// image that already holds cmd/plugin saves that build. No Dockerfile is needed.
//
//	/plugin/plugin   the binary
//	/plugin/files/   cloud.yaml, spec/, fixes/, tests/, and the schema file of each type that has one
package image

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/radius-project/radius/pkg/plugin/build"
	"github.com/radius-project/radius/pkg/plugin/folder"
	"github.com/radius-project/radius/pkg/plugin/protocol"
)

const (
	// LabelName holds the plugin's cloud name, such as gcp, and LabelProtocol the protocol version it speaks.
	LabelName     = "io.radapp.plugin.name"
	LabelProtocol = "io.radapp.plugin.protocol"

	// LabelBicep holds where rad cloud publish pushed the plugin's Bicep extension, such as
	// br:ghcr.io/contoso/plugin-gcp/bicep:0.1.0.
	LabelBicep = "io.radapp.plugin.bicep"

	// BinaryPath is where the image holds the plugin binary, and FilesDir its files.
	BinaryPath = "/plugin/plugin"
	FilesDir   = "/plugin/files"

	// DistrolessBase is the base image when no plugin base image is given: it has no shell, runs as nonroot, and has
	// CA certificates.
	DistrolessBase = "gcr.io/distroless/static-debian12:nonroot"
)

// Options configure Publish.
type Options struct {
	// Dir is the plugin's repo.
	Dir string

	// Name is the plugin's cloud name, such as gcp.
	Name string

	// Ref is the image to push, such as ghcr.io/contoso/plugin-gcp:1.0.0.
	Ref string

	// Base, when set, is a plugin base image that holds cmd/plugin. Empty means DistrolessBase, with the binary built
	// from source.
	Base string

	// Platforms are the platforms to build, such as linux/amd64. Default linux/amd64 and linux/arm64.
	Platforms []string

	// Insecure pulls and pushes over plain HTTP.
	Insecure bool

	// Labels are more labels of the image, such as org.opencontainers.image.source.
	Labels map[string]string
}

func refOptions(insecure bool) []name.Option {
	if insecure {
		return []name.Option{name.Insecure}
	}
	return nil
}

func remoteOptions(ctx context.Context) []remote.Option {
	return []remote.Option{remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain)}
}

// Publish builds the plugin's image for each platform and pushes it. It returns the pushed image by digest.
func Publish(ctx context.Context, options Options) (string, error) {
	buildBinary := options.Base == "" || build.HasCode(options.Dir)
	if options.Base == "" {
		options.Base = DistrolessBase
	}
	if len(options.Platforms) == 0 {
		options.Platforms = []string{"linux/amd64", "linux/arm64"}
	}
	ref, err := name.ParseReference(options.Ref, refOptions(options.Insecure)...)
	if err != nil {
		return "", err
	}
	baseRef, err := name.ParseReference(options.Base, refOptions(options.Insecure)...)
	if err != nil {
		return "", err
	}
	files, err := filesLayer(options.Dir)
	if err != nil {
		return "", err
	}
	images := []v1.Image{}
	platforms := []*v1.Platform{}
	for _, p := range options.Platforms {
		platform, err := v1.ParsePlatform(p)
		if err != nil {
			return "", err
		}
		base, err := remote.Image(baseRef, append(remoteOptions(ctx), remote.WithPlatform(*platform))...)
		if err != nil {
			return "", fmt.Errorf("failed to read the plugin base image %s for %s: %w", options.Base, p, err)
		}
		layers := []v1.Layer{files}
		if buildBinary {
			binary, err := binaryLayer(ctx, options.Dir, options.Name, platform)
			if err != nil {
				return "", err
			}
			layers = append(layers, binary)
		}
		img, err := mutate.AppendLayers(base, layers...)
		if err != nil {
			return "", err
		}
		config, err := img.ConfigFile()
		if err != nil {
			return "", err
		}
		config = config.DeepCopy()
		if config.Config.Labels == nil {
			config.Config.Labels = map[string]string{}
		}
		for k, v := range options.Labels {
			config.Config.Labels[k] = v
		}
		config.Config.Labels[LabelName] = options.Name
		config.Config.Labels[LabelProtocol] = protocol.Version
		config.Config.Entrypoint = []string{BinaryPath}
		config.Config.Env = append(config.Config.Env, "RADIUS_PLUGIN_DIR="+FilesDir)
		config.Created = v1.Time{Time: time.Now().UTC()}
		if img, err = mutate.ConfigFile(img, config); err != nil {
			return "", err
		}
		images = append(images, img)
		platforms = append(platforms, platform)
	}

	if len(images) == 1 {
		if err := remote.Write(ref, images[0], remoteOptions(ctx)...); err != nil {
			return "", err
		}
		digest, err := images[0].Digest()
		if err != nil {
			return "", err
		}
		return ref.Context().Digest(digest.String()).String(), nil
	}
	var index v1.ImageIndex = mutate.IndexMediaType(empty.Index, types.OCIImageIndex)
	for i, img := range images {
		index = mutate.AppendManifests(index, mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{Platform: platforms[i]}})
	}
	if err := remote.WriteIndex(ref, index, remoteOptions(ctx)...); err != nil {
		return "", err
	}
	digest, err := index.Digest()
	if err != nil {
		return "", err
	}
	return ref.Context().Digest(digest.String()).String(), nil
}

// Inspect reads an image's plugin name and protocol version, and returns the image by digest, so a cluster runs
// exactly what was inspected, and the image's labels.
func Inspect(ctx context.Context, image string, insecure bool) (pluginName string, byDigest string, labels map[string]string, err error) {
	ref, err := name.ParseReference(image, refOptions(insecure)...)
	if err != nil {
		return "", "", nil, err
	}
	descriptor, err := remote.Get(ref, remoteOptions(ctx)...)
	if err != nil {
		return "", "", nil, fmt.Errorf("failed to read the image %s: %w", image, err)
	}
	var img v1.Image
	if descriptor.MediaType.IsIndex() {
		index, err := descriptor.ImageIndex()
		if err != nil {
			return "", "", nil, err
		}
		manifest, err := index.IndexManifest()
		if err != nil || len(manifest.Manifests) == 0 {
			return "", "", nil, fmt.Errorf("the image %s has no images", image)
		}
		if img, err = index.Image(manifest.Manifests[0].Digest); err != nil {
			return "", "", nil, err
		}
	} else if img, err = descriptor.Image(); err != nil {
		return "", "", nil, err
	}
	config, err := img.ConfigFile()
	if err != nil {
		return "", "", nil, err
	}
	pluginName = config.Config.Labels[LabelName]
	if pluginName == "" {
		return "", "", nil, fmt.Errorf("the image %s isn't a plugin: it has no %s label. Build it with rad cloud publish", image, LabelName)
	}
	if v := config.Config.Labels[LabelProtocol]; v != protocol.Version {
		return "", "", nil, fmt.Errorf("the plugin in %s speaks protocol %q, and this rad speaks %q", image, v, protocol.Version)
	}
	return pluginName, ref.Context().Digest(descriptor.Digest.String()).String(), config.Config.Labels, nil
}

// filesLayer is a layer with the repo's cloud.yaml, spec/, fixes/, and tests/ under FilesDir, and the schema file of
// each type that has one of its own, wherever it is, such as code/<type>.yaml.
func filesLayer(dir string) (v1.Layer, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	paths := []string{}
	entries := []string{"cloud.yaml", "spec", "fixes", "tests"}
	repo, err := folder.Load(dir)
	if err != nil {
		return nil, err
	}
	for _, t := range repo.Cloud.Types {
		if t.Schema != "" {
			entries = append(entries, filepath.FromSlash(t.Schema))
		}
	}
	seen := map[string]bool{}
	for _, entry := range entries {
		root := filepath.Join(dir, entry)
		if _, err := os.Stat(root); err != nil {
			continue
		}
		err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if !info.IsDir() && !seen[path] {
				seen[path] = true
				paths = append(paths, path)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Strings(paths)
	dirs := map[string]bool{}
	for _, path := range paths {
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return nil, err
		}
		target := strings.TrimPrefix(FilesDir, "/") + "/" + filepath.ToSlash(rel)
		parents := []string{}
		for d := filepath.ToSlash(filepath.Dir(target)); d != "." && !dirs[d]; d = filepath.ToSlash(filepath.Dir(d)) {
			parents = append([]string{d}, parents...)
		}
		for _, d := range parents {
			dirs[d] = true
			if err := tw.WriteHeader(&tar.Header{Name: d + "/", Typeflag: tar.TypeDir, Mode: 0o555}); err != nil {
				return nil, err
			}
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if err := tw.WriteHeader(&tar.Header{Name: target, Typeflag: tar.TypeReg, Mode: 0o444, Size: int64(len(data))}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	data := buf.Bytes()
	return tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil })
}

// binaryLayer builds the plugin's binary for platform into a layer at BinaryPath.
func binaryLayer(ctx context.Context, dir string, pluginName string, platform *v1.Platform) (v1.Layer, error) {
	tmp, err := os.MkdirTemp("", "rad-cloud-publish-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	out := filepath.Join(tmp, "plugin")
	arch := platform.Architecture
	if arch == "" {
		arch = runtime.GOARCH
	}
	if build.HasCode(dir) {
		err = build.Binary(ctx, dir, pluginName, platform.OS, arch, out)
	} else {
		err = build.Generic(ctx, platform.OS, arch, out)
	}
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(out)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "plugin/", Typeflag: tar.TypeDir, Mode: 0o555}); err != nil {
		return nil, err
	}
	if err := tw.WriteHeader(&tar.Header{Name: strings.TrimPrefix(BinaryPath, "/"), Typeflag: tar.TypeReg, Mode: 0o555, Size: int64(len(data))}); err != nil {
		return nil, err
	}
	if _, err := tw.Write(data); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	layer := buf.Bytes()
	return tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(layer)), nil })
}
