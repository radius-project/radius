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

package definition

import (
	"encoding/json"

	"github.com/radius-project/radius/pkg/cloud/bicep"
)

// ExtensionVersion is the version of every cloud's Bicep extension.
const ExtensionVersion = "0.1.0"

// BicepFiles builds the definition's Bicep extension: index.json and the types it references, by path.
func (d *Definition) BicepFiles() (map[string][]byte, error) {
	resources := []*bicep.Resource{}
	for _, t := range d.Types {
		r := &bicep.Resource{
			TypeName:            t.TypeName,
			Required:            t.Required,
			PrimaryIdentifier:   t.PrimaryIdentifier,
			ReadOnlyProperties:  t.ReadOnlyProperties,
			WriteOnlyProperties: t.WriteOnlyProperties,
		}
		if err := remarshal(t.Properties, &r.Properties); err != nil {
			return nil, err
		}
		if err := remarshal(t.Definitions, &r.Definitions); err != nil {
			return nil, err
		}
		resources = append(resources, r)
	}
	scopeExample := "/planes/" + d.Name + "/" + d.Name
	for _, segment := range d.Scope {
		scopeExample += "/" + segment + "/{" + segment[:len(segment)-1] + "}"
	}
	return bicep.BicepFiles(bicep.Extension{Name: d.Name, Version: ExtensionVersion, DisplayName: d.DisplayName, ScopeExample: scopeExample}, resources)
}

func remarshal(in any, out any) error {
	data, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}
