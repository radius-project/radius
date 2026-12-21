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

// Command gcp-types generates the Radius schemas and the Bicep types of GCP resource types.
//
//	gcp-types generate       writes the Radius schemas and the Bicep types from the vendored inputs
//	gcp-types update-inputs  downloads the inputs at the catalog's pinned commits (needs network)
//
// Run it from the repository root, or pass -root and -schemas.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/radius-project/radius/hack/bicep-types-gcp/generator"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1) //nolint:forbidigo // main exits on error.
	}
}

func run(args []string) error {
	flags := flag.NewFlagSet("gcp-types", flag.ContinueOnError)
	root := flags.String("root", generator.DefaultRoot, "the generator's directory, with catalog.yaml, inputs and overrides")
	schemas := flags.String("schemas", generator.DefaultSchemasDir, "the directory the Radius schemas are written to")
	if len(args) == 0 {
		return fmt.Errorf("usage: gcp-types generate|update-inputs [-root dir] [-schemas dir]")
	}
	command := args[0]
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	switch command {
	case "generate":
		return generator.Write(generator.Options{Root: *root, SchemasDir: *schemas})
	case "update-inputs":
		return generator.UpdateInputs(context.Background(), *root, generator.HTTPFetcher)
	default:
		return fmt.Errorf("unknown command %q: use generate or update-inputs", command)
	}
}
