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

package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/radius-project/radius/pkg/cloud/auth"
	"github.com/radius-project/radius/pkg/cloud/definition"
	"github.com/radius-project/radius/pkg/components/secret"
	"github.com/radius-project/radius/pkg/components/secret/secretprovider"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/pkg/ucp/frontend/controller/credentials"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// CloudProvidersKey is the key, in the map GetUCPConfiguredTerraformProviders returns, of the builder for the
// clouds installed from cloud definitions. A Recipe's required provider that no other builder serves goes to it.
const CloudProvidersKey = "*clouds"

// CloudProviders builds the Terraform provider config of a cloud installed from a cloud definition.
type CloudProviders interface {
	Provider

	// BuildConfigFor returns the config of the Terraform provider named name, such as google, from the
	// environment's cloud whose definition maps to it, or nil when none does.
	BuildConfigFor(ctx context.Context, name string, envConfig *recipes.Configuration) (map[string]any, error)
}

// NewCloudProviders returns the builder that reads each cloud's Terraform mapping from its plane in UCP, and its
// credential from UCP's secret store.
func NewCloudProviders(ucpConn sdk.Connection, secretProvider *secretprovider.SecretProvider) CloudProviders {
	return &cloudProviders{ucpConn: ucpConn, secretProvider: secretProvider}
}

type cloudProviders struct {
	ucpConn        sdk.Connection
	secretProvider *secretprovider.SecretProvider
}

// BuildConfig returns nothing: the builder answers only BuildConfigFor.
func (p *cloudProviders) BuildConfig(ctx context.Context, envConfig *recipes.Configuration) (map[string]any, error) {
	return nil, nil
}

func (p *cloudProviders) BuildConfigFor(ctx context.Context, name string, envConfig *recipes.Configuration) (map[string]any, error) {
	if envConfig == nil {
		return nil, nil
	}
	clouds := envConfig.Providers.Clouds
	for _, cloud := range slices.Sorted(maps.Keys(clouds)) {
		scope, err := resources.ParseScope(clouds[cloud].Scope)
		if err != nil {
			return nil, fmt.Errorf("the scope of %s is not a UCP scope: %w", cloud, err)
		}
		planeName := scope.FindScope(cloud)
		plane, err := p.plane(ctx, cloud, planeName)
		if err != nil {
			return nil, err
		}
		if plane.Terraform == nil || TerraformName(plane.Terraform.Source) != name {
			continue
		}
		secretClient, err := p.secretProvider.GetClient(ctx)
		if err != nil {
			return nil, err
		}
		var credential *auth.Stored
		stored, err := secret.GetSecret[auth.Stored](ctx, secretClient, credentials.GetSecretName(resources.MustParse("/planes/"+cloud+"/"+planeName+"/providers/System.Cloud/credentials/default")))
		if err == nil {
			credential = &stored
		} else if !errors.Is(err, &secret.ErrNotFound{}) {
			return nil, err
		}
		return RenderTerraform(plane.Terraform, scope, credential)
	}
	return nil, nil
}

// plane reads what a cloud's definition says about its plane from UCP.
func (p *cloudProviders) plane(ctx context.Context, cloud, planeName string) (*definition.Info, error) {
	url := fmt.Sprintf("%s/planes/%s/%s?api-version=2023-10-01-preview", strings.TrimSuffix(p.ucpConn.Endpoint(), "/"), cloud, planeName)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.ucpConn.Client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("UCP has no plane for %s: %d %s", cloud, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	plane := struct {
		Properties definition.Info `json:"properties"`
	}{}
	if err := json.Unmarshal(data, &plane); err != nil {
		return nil, err
	}
	return &plane.Properties, nil
}

// TerraformName returns a provider's name in required_providers from its source, such as google for
// hashicorp/google.
func TerraformName(source string) string {
	return source[strings.LastIndex(source, "/")+1:]
}

var terraformPlaceholder = regexp.MustCompile(`\{(scope|credential)\.([A-Za-z0-9_]+)\}`)

// RenderTerraform fills a cloud's Terraform provider block: {scope.<segment>} with the scope's value of the segment,
// singular or plural, such as {scope.region}, and {credential.<field>} with the credential's field. A value that
// names something the scope or the credential doesn't have is an error, so a Recipe never runs half configured.
func RenderTerraform(tf *definition.Terraform, scope resources.ID, credential *auth.Stored) (map[string]any, error) {
	config := map[string]any{}
	for key, template := range tf.Config {
		var missing error
		value := terraformPlaceholder.ReplaceAllStringFunc(template, func(match string) string {
			parts := terraformPlaceholder.FindStringSubmatch(match)
			switch parts[1] {
			case "scope":
				for _, segment := range scope.ScopeSegments() {
					if strings.EqualFold(segment.Type, parts[2]) || strings.EqualFold(strings.TrimSuffix(segment.Type, "s"), parts[2]) {
						return segment.Name
					}
				}
				missing = fmt.Errorf("the scope %s has no %s for the Terraform provider's %s", scope.String(), parts[2], key)
			case "credential":
				if credential != nil {
					if v, ok := credential.Data[parts[2]]; ok {
						return v
					}
				}
				missing = fmt.Errorf("no registered credential has the field %s for the Terraform provider's %s", parts[2], key)
			}
			return ""
		})
		if missing != nil {
			return nil, missing
		}
		config[key] = value
	}
	return config, nil
}
