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

package cloud

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/plugin/folder"
)

// widgetOpenAPI is a small OpenAPI spec of a service with one resource type, under regions.
func widgetOpenAPI(service string) string {
	return fmt.Sprintf(`openapi: 3.0.0
info: {title: %[1]s API, version: v1}
servers: [{url: "https://api.example.com"}]
paths:
  /%[2]s/v1/regions/{region}/%[2]ss:
    post:
      requestBody: {content: {application/json: {schema: {$ref: "#/components/schemas/%[1]s"}}}}
      responses: {"200": {content: {application/json: {schema: {$ref: "#/components/schemas/%[1]s"}}}}}
  /%[2]s/v1/regions/{region}/%[2]ss/{%[2]s_id}:
    get:
      responses: {"200": {content: {application/json: {schema: {$ref: "#/components/schemas/%[1]s"}}}}}
    patch:
      requestBody: {content: {application/json: {schema: {$ref: "#/components/schemas/%[1]s"}}}}
      responses: {"200": {content: {application/json: {schema: {$ref: "#/components/schemas/%[1]s"}}}}}
    delete:
      responses: {"204": {description: ok}}
components:
  schemas:
    %[1]s:
      type: object
      properties: {id: {type: string}, name: {type: string}}
`, service, strings.ToLower(service))
}

// indexSite serves an index of API pages, each linking to its spec, the way some clouds publish their APIs, plus
// links that init must not follow.
func indexSite(t *testing.T) (*httptest.Server, *int) {
	pages := 0
	mux := http.NewServeMux()
	var server *httptest.Server
	mux.HandleFunc("/docs/api/", func(w http.ResponseWriter, r *http.Request) {
		pages++
		switch r.URL.Path {
		case "/docs/api/":
			// A menu that repeats, a page elsewhere on the site, another site, and a page whose spec is broken.
			fmt.Fprint(w, `<html><a href="/docs/api/widget">Widget</a> <a href="gadget">Gadget</a> <a href="/docs/api/widget">again</a>
<a href="/docs/api/broken">Broken</a> <a href="/blog/">Blog</a> <a href="https://elsewhere.example.com/docs/api/x">X</a></html>`)
		case "/docs/api/widget":
			fmt.Fprint(w, `<html><a href="/docs/api/">All APIs</a> <a href="/docs/api/widget/v1/schema.yml">Download</a></html>`)
		case "/docs/api/gadget":
			fmt.Fprintf(w, `<html><a href='%s/docs/api/gadget/v1/schema.yml'>Download</a></html>`, server.URL)
		case "/docs/api/broken":
			fmt.Fprint(w, `<html><a href="/docs/api/broken/v1/schema.yml">Download</a></html>`)
		case "/docs/api/widget/v1/schema.yml":
			fmt.Fprint(w, widgetOpenAPI("Widget"))
		case "/docs/api/gadget/v1/schema.yml":
			fmt.Fprint(w, widgetOpenAPI("Gadget"))
		case "/docs/api/broken/v1/schema.yml":
			fmt.Fprint(w, "not: [a spec")
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("/blog/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("init followed a link outside the index: %s", r.URL)
	})
	server = httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, &pages
}

// One link to a page that lists a cloud's APIs is enough: init follows its links on the same site, under the same
// path, to their specs. A spec that can't be read doesn't stop the others.
func Test_Init_IndexPage(t *testing.T) {
	server, _ := indexSite(t)
	dir := filepath.Join(t.TempDir(), "plugin-widgets")
	out := &output.MockOutput{}
	require.NoError(t, (&InitRunner{Output: out, Name: "widgets", Dir: dir, Specs: []string{server.URL + "/docs/api/"}}).Run(t.Context()))

	loaded, err := folder.Load(dir)
	require.NoError(t, err)
	urls := []string{}
	for _, s := range loaded.Cloud.Specs {
		urls = append(urls, strings.TrimPrefix(s.URL, server.URL))
		require.FileExists(t, filepath.Join(dir, s.File))
	}
	require.ElementsMatch(t, []string{"/docs/api/widget/v1/schema.yml", "/docs/api/gadget/v1/schema.yml"}, urls)
	types := []string{}
	for _, ref := range loaded.Cloud.Types {
		types = append(types, ref.Type)
	}
	require.ElementsMatch(t, []string{"Widgets.Widget/Widget", "Widgets.Gadget/Gadget"}, types)
	require.Equal(t, []string{"regions"}, loaded.Cloud.Scope)

	text := logged(out)
	require.Contains(t, text, "Found 3 specs")
	require.Contains(t, text, "/docs/api/broken/v1/schema.yml")
	require.Contains(t, text, "Read 2 specs")
}

// Google's list of APIs names each API's preferred version.
func Test_SpecLinks_DiscoveryDirectory(t *testing.T) {
	list := `{"kind": "discovery#directoryList", "items": [
  {"name": "storage", "version": "v1", "preferred": true, "discoveryRestUrl": "https://storage.googleapis.com/$discovery/rest?version=v1"},
  {"name": "storage", "version": "v1beta2", "preferred": false, "discoveryRestUrl": "https://storage.googleapis.com/$discovery/rest?version=v1beta2"},
  {"name": "pubsub", "version": "v1", "preferred": true, "discoveryRestUrl": "https://pubsub.googleapis.com/$discovery/rest?version=v1"}]}`
	links, pages, err := specLinks(t.Context(), "https://www.googleapis.com/discovery/v1/apis", []byte(list))
	require.NoError(t, err)
	require.Empty(t, pages)
	require.Equal(t, []string{"https://storage.googleapis.com/$discovery/rest?version=v1", "https://pubsub.googleapis.com/$discovery/rest?version=v1"}, links)

	// A spec isn't an index.
	links, _, err = specLinks(t.Context(), "https://example.com/spec.yml", []byte(widgetOpenAPI("Widget")))
	require.NoError(t, err)
	require.Nil(t, links)
}

// A single spec still works as it did, and a spec that fails alone is an error, since there's nothing to read.
func Test_Init_OneSpecFails(t *testing.T) {
	file := filepath.Join(t.TempDir(), "bad.yml")
	require.NoError(t, os.WriteFile(file, []byte("not: [a spec"), 0o644))
	err := (&InitRunner{Output: &output.MockOutput{}, Name: "widgets", Dir: filepath.Join(t.TempDir(), "plugin-widgets"), Specs: []string{file}}).Run(t.Context())
	require.ErrorContains(t, err, "Failed to read "+file)
}
