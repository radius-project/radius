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

package bicep

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"strings"

	"github.com/radius-project/radius/pkg/cli/clients"
	"github.com/radius-project/radius/pkg/cli/filesystem"
	radapp "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	inputparameters "github.com/radius-project/radius/pkg/controller/parameters"
)

// ParameterParser is used to parse the parameters as part of the `rad deploy` command. See the docs for `rad deploy` for examples
// of what we need to support here.
type ParameterParser struct {
	FileSystem filesystem.FileSystem
	Bicep      Interface
}

type ParameterFile struct {
	Parameters               clients.DeploymentParameters `json:"parameters"`
	ParametersJSON           string                       `json:"parametersJson"`
	ExternalInputDefinitions map[string]json.RawMessage   `json:"externalInputDefinitions,omitempty"`
}

// ParseKubernetesInputs compiles linked parameter files and preserves references for
// manifest generation. It never reads Kubernetes Secrets.
func (pp ParameterParser) ParseKubernetesInputs(compiler Interface, inputs ...string) (clients.DeploymentParameters, map[string]radapp.ParameterReference, error) {
	output := clients.DeploymentParameters{}
	references := map[string]radapp.ParameterReference{}
	for _, input := range inputs {
		literals := clients.DeploymentParameters{}
		inputReferences := map[string]radapp.ParameterReference{}
		if file, ok := strings.CutPrefix(input, "@"); ok {
			var data []byte
			var err error
			if strings.EqualFold(filepath.Ext(file), ".bicepparam") {
				parser := pp
				parser.Bicep = compiler
				data, err = parser.buildBicepParams(file)
			} else {
				data, err = pp.FileSystem.ReadFile(file)
			}
			if err != nil {
				return nil, nil, err
			}
			document, err := inputparameters.Parse(data)
			if err != nil {
				return nil, nil, err
			}
			// Literal overrides are merged before checking their final types.
			// Expressions and reference conflicts must still be checked per input.
			for name, binding := range document.Parameters {
				if value, ok := binding["value"]; ok && len(binding) == 1 {
					var literal any
					if err := json.Unmarshal(value, &literal); err != nil {
						return nil, nil, err
					}
					literals[name] = NewParameter(literal)
					delete(document.Parameters, name)
				}
			}
			_, refs, err := inputparameters.Translate(document)
			if err != nil {
				return nil, nil, err
			}
			inputReferences = refs
		} else if err := pp.parseSingle(input, literals); err != nil {
			return nil, nil, err
		}
		for name := range literals {
			if _, exists := references[name]; exists {
				return nil, nil, fmt.Errorf("SecretInputConflict: parameter %q cannot override a reference", name)
			}
		}
		for name, reference := range inputReferences {
			if _, exists := output[name]; exists {
				return nil, nil, fmt.Errorf("SecretInputConflict: parameter %q already has a literal", name)
			}
			if _, exists := references[name]; exists {
				return nil, nil, fmt.Errorf("SecretInputConflict: parameter %q already has a reference", name)
			}
			references[name] = reference
		}
		pp.mergeParameters(output, literals)
	}
	for name, binding := range output {
		if value := binding["value"]; value != nil {
			if _, ok := value.(string); !ok {
				return nil, nil, fmt.Errorf("parameter %q must be a string", name)
			}
		}
	}
	return output, references, nil
}

// ParseFileContents takes in a map of strings and any type and returns a DeploymentParameters object and
// an error if one occurs during the process.
func (pp ParameterParser) ParseFileContents(input map[string]any) (clients.DeploymentParameters, error) {
	output := clients.DeploymentParameters{}

	b, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}

	err = pp.unmarshalParameters(b, output)
	if err != nil {
		return nil, err
	}

	return output, err
}

// Parse takes in a variable number of strings and returns a DeploymentParameters object and an error, if any. It
// processes each string input and merges the parameters with the later ones taking precedence, and returns an
// error if any of the strings fail to be processed.
func (pp ParameterParser) Parse(inputs ...string) (clients.DeploymentParameters, error) {
	output := clients.DeploymentParameters{}
	for _, input := range inputs {
		// Parameters get merged with the later ones taking precedence. ParseSingleParameter handles
		// this logic.
		err := pp.parseSingle(input, output)
		if err != nil {
			return nil, fmt.Errorf("failed to process parameter %q: %w", input, err)
		}
	}

	return output, nil
}

func (pp ParameterParser) parseSingle(input string, output clients.DeploymentParameters) error {
	// Parameters come in one of three forms:
	//
	// --parameter @foo.json - declares multiple parameters
	// --parameter foo=@bar.json - declares a single parameter as JSON
	// --parameter foo=bar - declares a single parameter with a string value

	if after, ok := strings.CutPrefix(input, "@"); ok {
		// input is a file that declares multiple parameters
		filePath := after
		if strings.EqualFold(filepath.Ext(filePath), ".bicepparam") {
			b, err := pp.buildBicepParams(filePath)
			if err != nil {
				return err
			}

			return pp.unmarshalParameters(b, output)
		}

		b, err := pp.FileSystem.ReadFile(filePath)
		if err != nil {
			return err
		}

		return pp.unmarshalParameters(b, output)
	}

	// If we get here the parameter needs to have a prefix. We'll split the parameter on the first =. This
	// we we avoid quoting issues.
	parts := strings.SplitN(input, "=", 2)
	if len(parts) != 2 {
		return fmt.Errorf("cannot parse parameter %q", input)
	}

	parameterName := parts[0]
	parameterValue := parts[1]

	if after, ok := strings.CutPrefix(parameterValue, "@"); ok {
		// input is a file that declares a single parameter
		filePath := after
		b, err := pp.FileSystem.ReadFile(filePath)
		if err != nil {
			return err
		}

		var data any
		err = json.Unmarshal(b, &data)
		if err != nil {
			return err
		}

		pp.mergeSingleParameter(output, parameterName, data)
		return nil
	}

	// input is an inline string
	pp.mergeSingleParameter(output, parameterName, parameterValue)
	return nil
}

func (pp ParameterParser) buildBicepParams(filePath string) ([]byte, error) {
	bicep := pp.Bicep
	if bicep == nil {
		bicep = &Impl{FileSystem: pp.FileSystem}
	}

	return bicep.Call("build-params", "--stdout", filePath)
}

func (pp ParameterParser) unmarshalParameters(b []byte, output clients.DeploymentParameters) error {
	data := ParameterFile{}
	err := json.Unmarshal(b, &data)
	if err != nil {
		return err
	}

	if data.Parameters == nil && data.ParametersJSON != "" {
		inner := ParameterFile{}
		if err := json.Unmarshal([]byte(data.ParametersJSON), &inner); err != nil {
			return err
		}
		data.Parameters = inner.Parameters
		if len(inner.ExternalInputDefinitions) != 0 {
			data.ExternalInputDefinitions = inner.ExternalInputDefinitions
		}
	}

	if len(data.ExternalInputDefinitions) != 0 {
		return fmt.Errorf("external inputs require rad bicep generate-kubernetes-manifest and controller-side resolution")
	}
	for name, binding := range data.Parameters {
		if _, exists := binding["expression"]; exists {
			return fmt.Errorf("parameter %q has an unsupported expression; use rad bicep generate-kubernetes-manifest for Secret references", name)
		}
	}
	pp.mergeParameters(output, data.Parameters)
	return nil
}

func (pp ParameterParser) mergeParameters(output clients.DeploymentParameters, input clients.DeploymentParameters) {
	// We intentionally overwrite duplicates.
	maps.Copy(output, input)
}

func (pp ParameterParser) mergeSingleParameter(output clients.DeploymentParameters, name string, input any) {
	// We intentionally overwrite duplicates.
	output[name] = NewParameter(input)
}

// NewParameter creates a map containing a single key-value pair, where the key is "value" and the value is the parameter
// passed to the function. If the parameter is invalid, an empty map is returned.
func NewParameter(value any) map[string]any {
	return map[string]any{
		"value": value,
	}
}
