// Command gcp-types generates Radius resource schemas and the `gcp` Bicep
// extension from Magic Modules definitions. See hack/bicep-types-gcp/README.md.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/radius-project/radius/bicep-tools/pkg/gcp"
)

func main() {
	dir := flag.String("dir", "hack/bicep-types-gcp", "generator directory that holds resources.yaml")
	fetch := flag.Bool("fetch", false, "download the listed Magic Modules definitions at the pinned commit before generating")
	flag.Parse()

	if err := run(*dir, *fetch); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1) //nolint:forbidigo // main reports the failure.
	}
}

func run(dir string, fetch bool) error {
	config, err := gcp.LoadConfig(dir)
	if err != nil {
		return err
	}
	if fetch {
		if err := gcp.Fetch(dir, config); err != nil {
			return err
		}
	}
	return gcp.Generate(dir, config)
}
