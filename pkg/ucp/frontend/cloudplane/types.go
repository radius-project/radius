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

package cloudplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/plugin/client"
	"github.com/radius-project/radius/pkg/plugin/protocol"
	"github.com/radius-project/radius/pkg/plugin/rest"
)

// TypeResourceType is the type of a stored plugin type. UCP stores each of a plugin's types in a record of its own,
// because a cloud can have a thousand types and megabytes of schemas, more than one record holds.
const TypeResourceType = "System.Cloud/plugins/types"

// typeKey is a type's name in its record's ID, such as gcp.storage--bucket.
func typeKey(typeName string) string {
	return strings.ReplaceAll(strings.ToLower(typeName), "/", "--")
}

// TypeID returns the ID of a plugin's stored type.
func TypeID(plugin string, typeName string) string {
	return PluginID(plugin) + "/types/" + typeKey(typeName)
}

// TypeResource is a plugin's type, as UCP stores and returns it.
type TypeResource struct {
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	Type       string         `json:"type"`
	Properties TypeProperties `json:"properties"`
}

// TypeProperties are what the plugin described of a type.
type TypeProperties struct {
	Plugin   string            `json:"plugin"`
	TypeName string            `json:"typeName"`
	Digest   string            `json:"digest"`
	Schema   *rest.Schema      `json:"schema"`
	Options  *protocol.Options `json:"options,omitempty"`
}

// fetchConcurrency is how many types install asks a plugin for at once.
const fetchConcurrency = 8

// fetchTypes asks the plugin for each type it summarized.
func fetchTypes(ctx context.Context, conn *client.Conn, plugin string, summaries []*protocol.TypeSummary) ([]*TypeProperties, error) {
	out := make([]*TypeProperties, len(summaries))
	errs := make([]error, len(summaries))
	work := make(chan int)
	var wg sync.WaitGroup
	for range fetchConcurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				t, err := conn.GetType(ctx, summaries[i].GetName())
				if err != nil {
					errs[i] = err
					continue
				}
				s := &rest.Schema{}
				if err := json.Unmarshal(t.GetSchemaJson(), s); err != nil {
					errs[i] = fmt.Errorf("the plugin described the type %s, which UCP can't read: %w", summaries[i].GetName(), err)
					continue
				}
				out[i] = &TypeProperties{Plugin: plugin, TypeName: s.TypeName, Digest: t.GetDigest(), Schema: s, Options: t.GetOptions()}
			}
		}()
	}
	for i := range summaries {
		work <- i
	}
	close(work)
	wg.Wait()
	return out, errors.Join(errs...)
}

// saveTypes stores the plugin's types, and removes the stored types it no longer has.
func (m *Manager) saveTypes(ctx context.Context, plugin string, types []*TypeProperties, previous map[string]string) error {
	db, err := m.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return err
	}
	current := map[string]bool{}
	for _, t := range types {
		current[typeKey(t.TypeName)] = true
		if previous[t.TypeName] == t.Digest {
			continue
		}
		id := TypeID(plugin, t.TypeName)
		record := TypeResource{ID: id, Name: typeKey(t.TypeName), Type: TypeResourceType, Properties: *t}
		if err := db.Save(ctx, &database.Object{Metadata: database.Metadata{ID: id}, Data: record}); err != nil {
			return fmt.Errorf("failed to store the type %s: %w", t.TypeName, err)
		}
	}
	for name := range previous {
		if !current[typeKey(name)] {
			if err := db.Delete(ctx, TypeID(plugin, name)); err != nil && !errors.Is(err, &database.ErrNotFound{}) {
				return err
			}
		}
	}
	return nil
}

// loadType reads a stored type, or returns nil when there is none.
func (m *Manager) loadType(ctx context.Context, plugin string, typeName string) (*TypeProperties, error) {
	db, err := m.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return nil, err
	}
	obj, err := db.Get(ctx, TypeID(plugin, typeName))
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	record := TypeResource{}
	if err := convert(obj.Data, &record); err != nil {
		return nil, err
	}
	return &record.Properties, nil
}

// deleteTypes removes every stored type of a plugin.
func (m *Manager) deleteTypes(ctx context.Context, plugin string, names map[string]string) error {
	return m.saveTypes(ctx, plugin, nil, names)
}

// sortedNames returns a plugin's type names in order.
func sortedNames(types map[string]string) []string {
	names := []string{}
	for name := range types {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// canonicalName returns the name of a plugin's type, ignoring case, or "".
func canonicalName(types map[string]string, typeName string) string {
	for name := range types {
		if strings.EqualFold(name, typeName) {
			return name
		}
	}
	return ""
}

// showType serves GET of one of a plugin's types, such as for rad cloud install to write the Bicep extension.
func (m *Manager) showType(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	plugin := chi.URLParam(r, "pluginName")
	c := m.get(ctx, plugin)
	if c == nil {
		fail(w, http.StatusNotFound, v1.CodeNotFound, fmt.Sprintf("no plugin named %s is installed", plugin))
		return
	}
	name := ""
	for n := range c.installed.Types {
		if typeKey(n) == strings.ToLower(chi.URLParam(r, "typeKey")) {
			name = n
		}
	}
	if name == "" {
		fail(w, http.StatusNotFound, v1.CodeNotFound, fmt.Sprintf("the %s plugin has no such type", plugin))
		return
	}
	t, err := m.loadType(ctx, plugin, name)
	if err != nil || t == nil {
		fail(w, http.StatusInternalServerError, v1.CodeInternal, fmt.Sprintf("failed to read the stored type %s: %v", name, err))
		return
	}
	write(w, http.StatusOK, TypeResource{ID: TypeID(plugin, name), Name: typeKey(name), Type: TypeResourceType, Properties: *t})
}
