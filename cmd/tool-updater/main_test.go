package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/radius-project/radius/internal/tooling"
)

func TestSyncVersionFilesUpdatesEveryTool(t *testing.T) {
	root := t.TempDir()
	manifest := tooling.Manifest{
		Tools: []tooling.Tool{
			{
				Name:    "first",
				Version: "1.2.3",
				VersionFiles: []tooling.VersionFile{{
					Path:   "first.version",
					Format: "plain",
				}},
			},
			{
				Name:    "second",
				Version: "v4.5.6",
				VersionFiles: []tooling.VersionFile{{
					Path:   "second.version",
					Format: "plain",
				}},
			},
		},
	}
	for _, name := range []string{"first.version", "second.version"} {
		if err := os.WriteFile(filepath.Join(root, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := syncVersionFiles(root, manifest); err != nil {
		t.Fatalf("syncVersionFiles() error = %v", err)
	}
	for path, want := range map[string]string{
		"first.version":  "1.2.3\n",
		"second.version": "v4.5.6\n",
	} {
		contents, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}
		if got := string(contents); got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
}

func TestWritePullRequestBody(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pull-request-body.md")
	const warning = "Please check https://github.com/example/blocked/releases manually and update if a newer version is available."
	result := tooling.UpdateResult{
		Warnings: []string{warning},
		VersionUpdates: []tooling.VersionUpdate{{
			Tool:            "tool",
			PreviousVersion: "v1.0.0",
			NewVersion:      "v2.0.0",
			ReleaseURL:      "https://github.com/example/tool/releases/tag/v2.0.0",
		}},
	}

	if err := writePullRequestBody(path, result); err != nil {
		t.Fatalf("writePullRequestBody() error = %v", err)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(contents), result.VersionUpdates[0].ReleaseURL) {
		t.Fatalf("release notes do not contain %q: %s", result.VersionUpdates[0].ReleaseURL, contents)
	}
	if !strings.Contains(string(contents), warning) {
		t.Fatalf("PR body does not contain manual-check warning: %s", contents)
	}
}

func TestReportUpdateWarnings(t *testing.T) {
	t.Parallel()

	const warning = "Please check https://github.com/example/blocked/releases manually and update if a newer version is available."
	const manualSummary = "no tool metadata changes applied; some tools require manual checks\n"
	tests := []struct {
		name          string
		result        tooling.UpdateResult
		githubActions bool
		want          string
	}{
		{
			name:   "local warnings only",
			result: tooling.UpdateResult{Warnings: []string{warning}},
			want:   "warning: " + warning + "\n" + manualSummary,
		},
		{
			name:          "GitHub Actions annotation escapes source text",
			result:        tooling.UpdateResult{Warnings: []string{warning + "\r\n::error::not a command 100%"}},
			githubActions: true,
			want:          "::warning::" + warning + "%0D%0A::error::not a command 100%25\n" + manualSummary,
		},
		{
			name: "warnings with successful updates",
			result: tooling.UpdateResult{
				Warnings: []string{warning},
				Changes:  []string{"healthy version v1.0.0 -> v2.0.0"},
			},
			want: "warning: " + warning + "\nupdated healthy version v1.0.0 -> v2.0.0\n",
		},
		{
			name: "warnings with cooldown holds",
			result: tooling.UpdateResult{
				Warnings: []string{warning},
				Held:     []string{"healthy v2.0.0 is inside the cooldown"},
			},
			want: "warning: " + warning + "\nheld healthy v2.0.0 is inside the cooldown\n" + manualSummary,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var output strings.Builder
			reportUpdate(&output, test.result, test.githubActions)
			if got := output.String(); got != test.want {
				t.Errorf("output = %q, want %q", got, test.want)
			}
		})
	}
}
