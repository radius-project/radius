package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/radius-project/radius/internal/tooling"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "tool-updater: %v\n", err)
		os.Exit(1) //nolint:forbidigo // this is OK inside the main function.
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("a command is required: generate-make or update")
	}

	switch args[0] {
	case "generate-make":
		return generateMake(args[1:])
	case "update":
		return update(args[1:])
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func generateMake(args []string) error {
	flags := flag.NewFlagSet("generate-make", flag.ContinueOnError)
	manifestPath := flags.String("manifest", "build/tools.yaml", "tool manifest path")
	outputPath := flags.String("output", "build/tools.generated.mk", "generated Make include path")
	err := flags.Parse(args)
	if err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}

	manifest, err := tooling.LoadManifest(*manifestPath)
	if err != nil {
		return fmt.Errorf("load manifest: %w", err)
	}
	changed, err := tooling.WriteMakeFile(*outputPath, manifest)
	if err != nil {
		return fmt.Errorf("write Make metadata: %w", err)
	}
	if changed {
		fmt.Printf("generated %s\n", *outputPath)
	}
	return nil
}

func update(args []string) error {
	flags := flag.NewFlagSet("update", flag.ContinueOnError)
	manifestPath := flags.String("manifest", "build/tools.yaml", "tool manifest path")
	makePath := flags.String("makefile", "build/tools.generated.mk", "generated Make include path")
	pullRequestBodyPath := flags.String("pr-body-output", "", "pull request body output path")
	err := flags.Parse(args)
	if err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}

	manifest, err := tooling.LoadManifest(*manifestPath)
	if err != nil {
		return fmt.Errorf("load manifest: %w", err)
	}
	result, err := tooling.UpdateManifest(context.Background(), &manifest, tooling.NewClient(""))
	if err != nil {
		return fmt.Errorf("update tool metadata: %w", err)
	}
	reportUpdate(os.Stdout, result, os.Getenv("GITHUB_ACTIONS") == "true")
	if len(result.Changes) > 0 {
		if _, err := tooling.WriteManifest(*manifestPath, manifest); err != nil {
			return fmt.Errorf("write manifest: %w", err)
		}
	}

	if err := syncVersionFiles(".", manifest); err != nil {
		return err
	}
	if _, err := tooling.WriteMakeFile(*makePath, manifest); err != nil {
		return fmt.Errorf("write Make metadata: %w", err)
	}
	if err := writePullRequestBody(*pullRequestBodyPath, result); err != nil {
		return err
	}
	return nil
}

func reportUpdate(output io.Writer, result tooling.UpdateResult, githubActions bool) {
	for _, warning := range result.Warnings {
		if githubActions {
			escaped := strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(warning)
			fmt.Fprintf(output, "::warning::%s\n", escaped)
		} else {
			fmt.Fprintf(output, "warning: %s\n", warning)
		}
	}
	for _, held := range result.Held {
		fmt.Fprintf(output, "held %s\n", held)
	}
	switch {
	case len(result.Changes) > 0:
		for _, change := range result.Changes {
			fmt.Fprintf(output, "updated %s\n", change)
		}
	case len(result.Warnings) > 0:
		fmt.Fprintln(output, "no tool metadata changes applied; some tools require manual checks")
	case len(result.Held) > 0:
		fmt.Fprintln(output, "no tool metadata changes applied; every newer release is still inside the cooldown")
	default:
		fmt.Fprintln(output, "tool metadata is current")
	}
}

func writePullRequestBody(path string, result tooling.UpdateResult) error {
	if path == "" {
		return nil
	}
	if err := os.WriteFile(path, []byte(result.PullRequestBodyMarkdown()), 0o644); err != nil {
		return fmt.Errorf("write pull request body: %w", err)
	}
	return nil
}

func syncVersionFiles(root string, manifest tooling.Manifest) error {
	for _, tool := range manifest.Tools {
		if err := tooling.SyncVersionFiles(root, tool); err != nil {
			return fmt.Errorf("sync %s version consumers: %w", tool.Name, err)
		}
	}
	return nil
}
