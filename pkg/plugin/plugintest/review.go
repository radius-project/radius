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

package plugintest

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/radius-project/radius/pkg/plugin/folder"
	"github.com/radius-project/radius/pkg/plugin/replay"
	"github.com/radius-project/radius/pkg/plugin/rest"
)

// review returns what a person should check in the tested types that their tests and rules don't show: fields that
// look like secrets with no write-only rule, and maps or objects whose update no test checks.
func review(tested *folder.Plugin, tests map[string][]string) ([]string, error) {
	out := []string{}
	for _, t := range tested.Types {
		for _, pointer := range folder.SecretSuspects(t) {
			out = append(out, fmt.Sprintf("%s: %s looks like a secret and has no write-only rule, so Radius would store its value. Add a writeOnlyProperties rule, or a notSecretProperties rule if the docs say it isn't one.",
				t.TypeName, strings.TrimPrefix(pointer, "/properties/")))
		}
		untested, err := untestedObjects(t, tests[strings.ToLower(t.TypeName)])
		if err != nil {
			return nil, err
		}
		if len(untested) > 0 {
			out = append(out, fmt.Sprintf("%s: no test changes one key of %s and keeps another. Check in the docs whether an update merges objects (api.update.mask: none) or replaces each field it gets (fields, the default), and add a step that does.",
				t.TypeName, strings.Join(untested, ", ")))
		}
	}
	return out, nil
}

// untestedObjects returns the top-level maps and objects of a type a template can change, when its update sends no
// mask, that no test changes one key of while keeping another. A whole-resource update or a field mask replaces the
// field whatever the API does with the rest, so those aren't checked.
func untestedObjects(t *rest.Schema, files []string) ([]string, error) {
	if mask := t.API.Update.Mask; mask != rest.MaskNone && mask != rest.MaskFields {
		return nil, nil
	}
	fields := []string{}
	for name := range t.Properties {
		pointer := "/properties/" + name
		node := t.NodeAt([]string{name})
		object := node["type"] == "object" || t.HasFields([]string{name}) || t.IsMap([]string{name})
		if object && !slices.Contains(t.ReadOnlyProperties, pointer) && !slices.Contains(t.CreateOnlyProperties, pointer) && !slices.Contains(t.WriteOnlyProperties, pointer) {
			fields = append(fields, name)
		}
	}
	slices.Sort(fields)
	if len(fields) == 0 {
		return nil, nil
	}
	tested := map[string]bool{}
	for _, file := range files {
		s, err := replay.Load(file)
		if err != nil {
			return nil, err
		}
		var previous map[string]any
		for _, step := range s.Steps {
			if step.Delete {
				previous = nil
				continue
			}
			if previous != nil && step.Fails == "" {
				for _, f := range fields {
					if changesOneKeyKeepsAnother(previous[f], step.Deploy[f]) {
						tested[f] = true
					}
				}
			}
			if step.Fails == "" {
				previous = step.Deploy
			}
		}
	}
	out := []string{}
	for _, f := range fields {
		if !tested[f] {
			out = append(out, f)
		}
	}
	return out, nil
}

// changesOneKeyKeepsAnother reports whether two objects share a key with the same value and differ in another.
func changesOneKeyKeepsAnother(before, after any) bool {
	a, ok1 := before.(map[string]any)
	b, ok2 := after.(map[string]any)
	if !ok1 || !ok2 {
		return false
	}
	kept, changed := false, false
	for k, v := range a {
		w, ok := b[k]
		switch {
		case ok && reflect.DeepEqual(v, w):
			kept = true
		default:
			changed = true
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			changed = true
		}
	}
	return kept && changed
}
