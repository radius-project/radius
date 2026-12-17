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

package graph

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	corerpv20250801 "github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// display builds the formatted output for the application graph as text.
func display(applicationResources []*corerpv20250801.ApplicationGraphResource, applicationName string) string {
	containerType := "Applications.Core/containers"
	sort.Slice(applicationResources, func(i, j int) bool {
		if strings.EqualFold(*applicationResources[i].Type, containerType) !=
			strings.EqualFold(*applicationResources[j].Type, containerType) {
			return strings.EqualFold(*applicationResources[i].Type, containerType)
		}
		if *applicationResources[i].Type != *applicationResources[j].Type {
			return *applicationResources[i].Type < *applicationResources[j].Type
		}
		if *applicationResources[i].Name != *applicationResources[j].Name {
			return *applicationResources[i].Name < *applicationResources[j].Name
		}
		return *applicationResources[i].ID < *applicationResources[j].ID
	})

	out := &strings.Builder{}
	out.WriteString(fmt.Sprintf("Displaying application: %s\n\n", applicationName))

	if len(applicationResources) == 0 {
		out.WriteString("(empty)")
		out.WriteString("\n\n")
		return out.String()
	}

	for _, resource := range applicationResources {
		out.WriteString(fmt.Sprintf("Name: %s (%s)\n", *resource.Name, *resource.Type))
		if resource.FailureReason != nil {
			fmt.Fprintf(out, "Provisioning failed: %s\n", *resource.FailureReason)
		}
		if recipe := resource.Recipe; recipe != nil && recipe.TemplateKind != nil && recipe.TemplatePath != nil {
			fmt.Fprintf(out, "Recipe: %s %s", *recipe.TemplateKind, *recipe.TemplatePath)
			if recipe.TemplateVersion != nil {
				fmt.Fprintf(out, " (%s)", *recipe.TemplateVersion)
			}
			out.WriteByte('\n')
		}
		if resource.ProvisioningState != nil && *resource.ProvisioningState == "Succeeded" {
			if endpoint := listenerAddress(resource.Properties); endpoint != "" {
				fmt.Fprintf(out, "Listener: %s\n", endpoint)
			}
		}

		if len(resource.Connections) == 0 {
			out.WriteString("Connections: (none)\n")
		} else {
			out.WriteString("Connections:\n")
			for _, connection := range resource.Connections {
				connectionID, err := resources.Parse(*connection.ID)
				if err != nil {
					out.WriteString(fmt.Sprintf("Error: %s\n", err.Error()))
					continue
				}
				connectionName := connectionID.Name()
				connectionType := connectionID.Type()

				if connection.Kind != nil && *connection.Kind == corerpv20250801.ConnectionKindDelegation {
					if *connection.Direction == corerpv20250801.DirectionOutbound {
						fmt.Fprintf(out, "  %s is provisioned by %s (%s)\n", *resource.Name, connectionName, connectionType)
					} else {
						fmt.Fprintf(out, "  %s provisions %s (%s)\n", *resource.Name, connectionName, connectionType)
					}
				} else if *connection.Direction == corerpv20250801.DirectionOutbound {
					out.WriteString(fmt.Sprintf("  %s -> %s (%s)\n", *resource.Name, connectionName, connectionType))
				} else {
					out.WriteString(fmt.Sprintf("  %s (%s) -> %s\n", connectionName, connectionType, *resource.Name))
				}
			}
		}

		if len(resource.OutputResources) == 0 {
			out.WriteString("Resources: (none)\n")
		} else {
			out.WriteString("Resources:\n")
			for _, outputResource := range resource.OutputResources {
				link := makeHyperlink(outputResource)
				if link == "" {
					out.WriteString(fmt.Sprintf("  %s (%s)\n", *outputResource.Name, *outputResource.Type))
				} else {
					out.WriteString(fmt.Sprintf("  %s (%s)\n", link, *outputResource.Type))
				}
			}
		}

		out.WriteString("\n")
	}

	return out.String()
}

var listenerHost = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]*$`)

func listenerAddress(properties map[string]any) string {
	listener, _ := properties["listener"].(map[string]any)
	host, _ := listener["hostname"].(string)
	protocol, _ := listener["protocol"].(string)
	port, _ := listener["port"].(float64)
	if !listenerHost.MatchString(host) || port < 1 || port > 65535 || port != float64(int(port)) {
		return ""
	}
	switch protocol {
	case "HTTP", "HTTPS", "TCP", "UDP", "TLS":
		return fmt.Sprintf("%s %s:%d", protocol, host, int(port))
	default:
		return ""
	}
}

func makeHyperlink(resource *corerpv20250801.ApplicationGraphOutputResource) string {
	return MakeResourceHyperlink(resource.PortalURL, *resource.Name)
}

// MakeResourceHyperlink wraps the given portal URL in a terminal hyperlink escape sequence using
// resourceName as the link text. It returns an empty string when no portal URL is available (for
// example, for Kubernetes resources, AWS resources of a type with no known console page, or Azure
// resources when no Azure credential is registered).
func MakeResourceHyperlink(portalURL *string, resourceName string) string {
	if portalURL == nil || *portalURL == "" {
		return ""
	}

	// Terminal hyperlink escape sequence.
	// \x1b]8;;{URL}\x07{link text}\x1b]8;;\x07
	return fmt.Sprintf("\x1b]8;;%s\x07%s\x1b]8;;\x07", *portalURL, resourceName)
}
