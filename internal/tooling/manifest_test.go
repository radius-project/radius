package tooling

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLoadRepositoryManifest(t *testing.T) {
	buildPath := filepath.Join("..", "..", "build")
	manifestPath := filepath.Join(buildPath, "tools.yaml")
	manifest, err := LoadManifest(manifestPath)
	if err != nil {
		t.Fatalf("LoadManifest() error = %v", err)
	}

	contents, err := GenerateMake(manifest)
	if err != nil {
		t.Fatalf("GenerateMake() error = %v", err)
	}
	committed, err := os.ReadFile(filepath.Join(buildPath, "tools.generated.mk"))
	if err != nil {
		t.Fatalf("read committed Make metadata: %v", err)
	}
	if string(contents) != string(committed) {
		t.Fatal("generated Make metadata differs from build/tools.generated.mk; run make update-tools")
	}
}

func TestRepositoryVersionFiles(t *testing.T) {
	t.Parallel()

	repositoryRoot := filepath.Join("..", "..")
	manifest, err := LoadManifest(filepath.Join(repositoryRoot, "build", "tools.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	for _, tool := range manifest.Tools {
		if len(tool.VersionFiles) == 0 {
			continue
		}
		t.Run(tool.Name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			originals := make(map[string][]byte)
			for _, versionFile := range tool.VersionFiles {
				path := filepath.FromSlash(versionFile.Path)
				if _, exists := originals[path]; exists {
					continue
				}
				contents, err := os.ReadFile(filepath.Join(repositoryRoot, path))
				if err != nil {
					t.Fatalf("read version consumer %s: %v", path, err)
				}
				destination := filepath.Join(root, path)
				if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(destination, contents, 0o644); err != nil {
					t.Fatal(err)
				}
				originals[path] = contents
			}

			if err := SyncVersionFiles(root, tool); err != nil {
				t.Fatal(err)
			}
			for path, original := range originals {
				generated, err := os.ReadFile(filepath.Join(root, path))
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(generated, original) {
					t.Errorf("%s differs from the tool manifest; run make update-tools", path)
				}
			}
		})
	}
}

func TestLoadManifestRejectsUnknownFields(t *testing.T) {
	contents, err := os.ReadFile(filepath.Join("..", "..", "build", "tools.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	invalid := append(contents, []byte("\nunknownField: true\n")...)
	path := filepath.Join(t.TempDir(), "tools.yaml")
	if err := os.WriteFile(path, invalid, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err = LoadManifest(path)
	if err == nil || !strings.Contains(err.Error(), "field unknownField not found") {
		t.Fatalf("LoadManifest() error = %v, want unknown-field error", err)
	}
}

func TestLoadManifestRejectsMultipleDocuments(t *testing.T) {
	contents, err := os.ReadFile(filepath.Join("..", "..", "build", "tools.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "tools.yaml")
	if err := os.WriteFile(path, append(contents, []byte("\n---\nextra: document\n")...), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err = LoadManifest(path)
	if err == nil || !strings.Contains(err.Error(), "multiple YAML documents") {
		t.Fatalf("LoadManifest() error = %v, want multiple-document error", err)
	}
}

func TestManifestValidationRejectsInvalidSourcesAndFormats(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*Manifest)
		want  string
	}{
		{
			name: "unsupported source type",
			setup: func(manifest *Manifest) {
				manifest.Tools[0].Source.Type = "github"
			},
			want: "unsupported version source",
		},
		{
			name: "insecure latest URL",
			setup: func(manifest *Manifest) {
				manifest.Tools[0].Source.LatestURL = "http://example.test/latest"
			},
			want: "valid HTTPS URL",
		},
		{
			name: "insecure download URL",
			setup: func(manifest *Manifest) {
				manifest.Tools[0].DownloadTemplate = "http://example.test/{version}/{asset}"
			},
			want: "downloadTemplate must expand to a valid HTTPS URL",
		},
		{
			name: "insecure checksum URL",
			setup: func(manifest *Manifest) {
				manifest.Tools[0].ChecksumSource.URLTemplate = "http://example.test/checksums"
			},
			want: "checksumSource.urlTemplate must expand to a valid HTTPS URL",
		},
		{
			name: "unsupported checksum format",
			setup: func(manifest *Manifest) {
				manifest.Tools[0].ChecksumSource.Format = "md5"
			},
			want: "unsupported checksum format",
		},
		{
			name: "GitHub checksum source without repository",
			setup: func(manifest *Manifest) {
				manifest.Tools[0].ChecksumSource = ChecksumSource{
					Type:         "github-release-file",
					FileTemplate: "checksums.txt",
					Format:       "standard",
				}
			},
			want: "repository is required for GitHub checksum source",
		},
		{
			name: "yq format for URL checksum source",
			setup: func(manifest *Manifest) {
				manifest.Tools[0].ChecksumSource.Format = "yq"
			},
			want: "unsupported checksum format",
		},
		{
			name: "negative cooldown",
			setup: func(manifest *Manifest) {
				manifest.CooldownDays = -1
			},
			want: "cooldownDays must not be negative",
		},
		{
			name: "cooldown without a resolvable release date",
			setup: func(manifest *Manifest) {
				manifest.CooldownDays = 7
			},
			want: "cannot resolve a release date for the 7-day cooldown",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			manifest := validManifestForValidation()
			test.setup(&manifest)
			err := manifest.Validate()
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Validate() error = %v, want substring %q", err, test.want)
			}
		})
	}
}

func validManifestForValidation() Manifest {
	return Manifest{
		SchemaVersion: 1,
		Platforms:     []string{"linux_amd64"},
		Tools: []Tool{{
			Name:       "tool",
			MakePrefix: "TOOL",
			Version:    "v1.0.0",
			Source: Source{
				Type:      "stable-text",
				LatestURL: "https://example.test/latest",
			},
			DownloadTemplate: "https://example.test/{version}/{asset}",
			Platforms: map[string]Platform{
				"linux_amd64": {
					Asset:    "tool",
					Checksum: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				},
			},
			ChecksumSource: ChecksumSource{
				Type:        "url-file",
				URLTemplate: "https://example.test/checksums",
				Format:      "standard",
			},
		}},
	}
}

func TestExpandTemplate(t *testing.T) {
	values := map[string]string{
		"version": "v4.2.3",
		"asset":   "helm-v4.2.3-linux-amd64.tar.gz",
	}
	got, err := ExpandTemplate("https://example.test/{version}/{asset}", values)
	if err != nil {
		t.Fatalf("ExpandTemplate() error = %v", err)
	}
	want := "https://example.test/v4.2.3/helm-v4.2.3-linux-amd64.tar.gz"
	if got != want {
		t.Fatalf("ExpandTemplate() = %q, want %q", got, want)
	}

	if _, err := ExpandTemplate("{missing}", values); err == nil {
		t.Fatal("ExpandTemplate() accepted an unknown variable")
	}
}

func TestParseChecksum(t *testing.T) {
	tests := []struct {
		name    string
		format  string
		content string
		asset   string
		want    string
	}{
		{
			name:    "standard",
			format:  "standard",
			content: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef  tool.tar.gz\n",
			asset:   "tool.tar.gz",
			want:    "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		},
		{
			name:    "basename",
			format:  "basename",
			content: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef  _dist/tool\n",
			asset:   "tool",
			want:    "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		},
		{
			name:    "first",
			format:  "first",
			content: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef  tool\n",
			asset:   "tool",
			want:    "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseChecksum([]byte(test.content), test.format, test.asset)
			if err != nil {
				t.Fatalf("parseChecksum() error = %v", err)
			}
			if got != test.want {
				t.Fatalf("parseChecksum() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestParseYQChecksum(t *testing.T) {
	checksum := "asset 1111111111111111111111111111111111111111111111111111111111111111 2222222222222222222222222222222222222222222222222222222222222222\n"
	got, err := parseYQChecksum([]byte("MD5\nSHA-256\n"), []byte(checksum), "asset")
	if err != nil {
		t.Fatalf("parseYQChecksum() error = %v", err)
	}
	want := "2222222222222222222222222222222222222222222222222222222222222222"
	if got != want {
		t.Fatalf("parseYQChecksum() = %q, want %q", got, want)
	}
}

func TestSyncVersionFiles(t *testing.T) {
	root := t.TempDir()
	goFile := filepath.Join(root, "version.go")
	chartFile := filepath.Join(root, "values.yaml")
	if err := os.WriteFile(goFile, []byte("var terraformVersion = \"1.0.0\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(chartFile, []byte("    version: \"1.0.0\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tool := Tool{
		Name:    "terraform",
		Version: "1.1.0",
		VersionFiles: []VersionFile{
			{
				Path:   "version.go",
				Format: "replace",
				Prefix: `var terraformVersion = "`,
				Suffix: `"`,
			},
			{
				Path:   "values.yaml",
				Format: "replace",
				Prefix: `    version: "`,
				Suffix: `"`,
			},
		},
	}
	if err := SyncVersionFiles(root, tool); err != nil {
		t.Fatalf("SyncVersionFiles() error = %v", err)
	}

	for _, path := range []string{goFile, chartFile} {
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(contents), "1.1.0") {
			t.Errorf("%s does not contain the updated version: %s", path, contents)
		}
	}
}

func TestSyncChecksumFiles(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "pins.go")
	if err := os.WriteFile(path, []byte("package pins\n\nvar checksums = map[string]string{\n\"stale\": \"old\",\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tool := validManifestForValidation().Tools[0]
	tool.Platforms["windows_arm64"] = Platform{Asset: "tool-{version}.exe", Checksum: strings.Repeat("b", 64)}
	tool.VersionFiles = []VersionFile{{
		Path: "pins.go", Format: "go-checksums",
		Prefix: "var checksums = map[string]string{", Suffix: "\n}",
	}}
	if err := SyncVersionFiles(root, tool); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "package pins\n\nvar checksums = map[string]string{\n" +
		"\t\"tool\":            \"" + strings.Repeat("a", 64) + "\",\n" +
		"\t\"tool-v1.0.0.exe\": \"" + strings.Repeat("b", 64) + "\",\n}\n"
	if string(contents) != want {
		t.Fatalf("generated checksum map = %s, want %s", contents, want)
	}
}

func TestWriteManifestPreservesComments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tools.yaml")
	contents := `schemaVersion: 1
platforms:
  - linux_amd64
tools:
  - name: tool
    makePrefix: TOOL
    version: v1.0.0 # keep this inline note
    source:
      type: stable-text
      latestURL: https://example.test/stable
    downloadTemplate: https://example.test/{version}
    platforms:
      linux_amd64:
        asset: tool
        checksum: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
    checksumSource:
      type: download
    # Keep the reason for this tool close to its metadata.
    notes: important tool
`
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest, err := LoadManifest(path)
	if err != nil {
		t.Fatalf("LoadManifest() error = %v", err)
	}
	manifest.Tools[0].Version = "v1.1.0"
	manifest.Tools[0].Platforms["linux_amd64"] = Platform{
		Asset:    "tool",
		Checksum: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}
	if _, err := WriteManifest(path, manifest); err != nil {
		t.Fatalf("WriteManifest() error = %v", err)
	}
	updated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(updated)
	for _, expected := range []string{
		"version: v1.1.0 # keep this inline note",
		"checksum: bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		"# Keep the reason for this tool close to its metadata.",
	} {
		if !strings.Contains(text, expected) {
			t.Errorf("updated manifest does not contain %q:\n%s", expected, text)
		}
	}
}

func TestUpdateManifestYAMLOnlyRewritesChangedValues(t *testing.T) {
	path := filepath.Join("..", "..", "build", "tools.yaml")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := LoadManifest(path)
	if err != nil {
		t.Fatalf("LoadManifest() error = %v", err)
	}

	const newVersion = "v99.99.99"
	const newChecksum = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	tool := &manifest.Tools[0]
	platform := manifest.Platforms[0]
	entry := tool.Platforms[platform]
	entry.Checksum = newChecksum
	tool.Platforms[platform] = entry
	tool.Version = newVersion

	updated, err := updateManifestYAML(path, manifest)
	if err != nil {
		t.Fatalf("updateManifestYAML() error = %v", err)
	}

	originalLines := strings.Split(string(original), "\n")
	updatedLines := strings.Split(string(updated), "\n")
	if len(originalLines) != len(updatedLines) {
		t.Fatalf("line count changed from %d to %d; the manifest was reformatted", len(originalLines), len(updatedLines))
	}
	var changed []string
	for index := range originalLines {
		if originalLines[index] != updatedLines[index] {
			changed = append(changed, strings.TrimSpace(updatedLines[index]))
		}
	}
	want := []string{"version: " + newVersion, "checksum: " + newChecksum}
	if !slices.Equal(changed, want) {
		t.Fatalf("changed lines = %q, want only %q", changed, want)
	}
}

func TestReplaceFilePreservesDestinationForUnrelatedRenameError(t *testing.T) {
	directory := t.TempDir()
	destination := filepath.Join(directory, "destination")
	if err := os.WriteFile(destination, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := replaceFile(filepath.Join(directory, "missing"), destination)
	if err == nil {
		t.Fatal("replaceFile() error = nil, want rename error")
	}
	contents, readErr := os.ReadFile(destination)
	if readErr != nil {
		t.Fatalf("read destination after failed rename: %v", readErr)
	}
	if string(contents) != "keep" {
		t.Fatalf("destination contents = %q, want %q", contents, "keep")
	}
}
