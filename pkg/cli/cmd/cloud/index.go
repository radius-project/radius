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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/plugin/folder"
	"github.com/radius-project/radius/pkg/plugin/spec"
)

const (
	// maxIndexPages is how many pages of an index init reads to find specs, and maxIndexSpecs how many specs it takes.
	maxIndexPages = 300
	maxIndexSpecs = 400
	// fetchWorkers is how many downloads init runs at once.
	fetchWorkers = 8
)

var (
	hrefPattern = regexp.MustCompile(`(?i)href\s*=\s*["']([^"'#]+)`)
	// specFile matches a link to a spec file, such as .../v1/schema.yml or Google's .../$discovery/rest?version=v1.
	specFile = regexp.MustCompile(`(?i)(\.(ya?ml|json)$|/\$discovery/rest$)`)
)

// specLinks returns the specs an index lists, or nil when data isn't an index. An index is Google's Discovery
// directory, whose preferred versions it takes, or a web page: its links on the same site and under the same path
// that are spec files, and the spec files linked from its other pages there. pages are pages init couldn't read.
func specLinks(ctx context.Context, source string, data []byte) (links []string, pages []string, err error) {
	if _, err := spec.Read(data, ""); err == nil {
		return nil, nil, nil
	}
	directory := struct {
		Kind  string `json:"kind"`
		Items []struct {
			DiscoveryRestURL string `json:"discoveryRestUrl"`
			Preferred        bool   `json:"preferred"`
		} `json:"items"`
	}{}
	if json.Unmarshal(data, &directory) == nil && directory.Kind == "discovery#directoryList" {
		for _, item := range directory.Items {
			if item.Preferred && item.DiscoveryRestURL != "" {
				links = append(links, item.DiscoveryRestURL)
			}
		}
		return links, nil, nil
	}
	base, err := url.Parse(source)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || !bytes.Contains(bytes.ToLower(data), []byte("<a ")) {
		return nil, nil, nil
	}
	prefix := strings.TrimSuffix(base.Path, "/") + "/"
	inside := func(u *url.URL) bool {
		return u.Scheme == base.Scheme && u.Host == base.Host && strings.HasPrefix(path.Clean(u.Path)+"/", prefix)
	}
	others := []string{}
	seen := map[string]bool{}
	collect := func(page *url.URL, html []byte, follow bool) []string {
		found := []string{}
		for _, m := range hrefPattern.FindAllSubmatch(html, -1) {
			ref, err := url.Parse(strings.TrimSpace(string(m[1])))
			if err != nil {
				continue
			}
			u := page.ResolveReference(ref)
			u.Fragment = ""
			key := u.String()
			if !inside(u) || seen[key] {
				continue
			}
			seen[key] = true
			if specFile.MatchString(u.Path) {
				found = append(found, key)
			} else if follow {
				others = append(others, key)
			}
		}
		return found
	}
	seen[base.String()] = true
	links = collect(base, data, true)
	if len(others) > maxIndexPages {
		others = others[:maxIndexPages]
	}
	// Each page an index links to, such as one API's reference, may link its spec.
	results := make([][]string, len(others))
	failed := make([]bool, len(others))
	var mu sync.Mutex
	forEach(len(others), func(i int) {
		page, _ := url.Parse(others[i])
		html, err := fetch(ctx, others[i], "", "")
		if err != nil {
			failed[i] = true
			return
		}
		mu.Lock()
		defer mu.Unlock()
		results[i] = collect(page, html, false)
	})
	for i, found := range results {
		links = append(links, found...)
		if failed[i] {
			pages = append(pages, others[i])
		}
	}
	return links, pages, nil
}

// forEach calls f for 0..n-1, fetchWorkers at a time.
func forEach(n int, f func(i int)) {
	work := make(chan int)
	var wg sync.WaitGroup
	for range min(fetchWorkers, n) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				f(i)
			}
		}()
	}
	for i := range n {
		work <- i
	}
	close(work)
	wg.Wait()
}

// downloaded is a spec source, read.
type downloaded struct {
	spec folder.Spec
	data []byte
	err  error
}

// download reads each source, fetchWorkers at a time, in order.
func (r *InitRunner) download(ctx context.Context, sources []folder.Spec) []downloaded {
	out := make([]downloaded, len(sources))
	forEach(len(sources), func(i int) {
		out[i].spec = sources[i]
		out[i].data, out[i].err = fetch(ctx, sources[i].URL, r.Dir, sources[i].File)
		// A spec already in cloud.yaml that can't be downloaded now keeps the copy in spec/.
		if out[i].err != nil && sources[i].URL != "" && sources[i].File != "" {
			if data, err := os.ReadFile(filepath.Join(r.Dir, sources[i].File)); err == nil {
				r.Output.LogInfo("Couldn't download %s, so init used the copy in %s: %v", sources[i].URL, sources[i].File, out[i].err)
				out[i].data, out[i].err = data, nil
			}
		}
	})
	return out
}

// readSpecs downloads and reads the specs, and writes each to spec/. A source --spec gives may be an index, such as a
// page that lists a cloud's APIs, and then its specs are read instead. A spec that can't be downloaded or read doesn't
// stop the others: init names it, and fails only when it read none.
func (r *InitRunner) readSpecs(ctx context.Context, sources []folder.Spec, pathDefaults map[string]string) ([]folder.Spec, []*spec.Document, error) {
	type failure struct{ source, reason string }
	failures := []failure{}
	given := map[string]bool{}
	for _, s := range r.Specs {
		given[s] = true
	}
	listed := map[string]bool{}
	for _, s := range sources {
		listed[s.URL] = true
	}

	specs, docs := []folder.Spec{}, []*spec.Document{}
	files := map[string]bool{}
	indexes := 0
	read := func(results []downloaded, expand bool) []folder.Spec {
		more := []folder.Spec{}
		for _, d := range results {
			name := d.spec.URL
			if name == "" {
				name = d.spec.File
			}
			if d.err != nil {
				failures = append(failures, failure{name, "download: " + d.err.Error()})
				continue
			}
			doc, err := spec.Read(d.data, d.spec.Service)
			if err != nil {
				if expand && given[d.spec.URL] {
					links, pages, _ := specLinks(ctx, d.spec.URL, d.data)
					for _, page := range pages {
						failures = append(failures, failure{page, "download: the page couldn't be read"})
					}
					if links != nil {
						indexes++
						r.Output.LogInfo("Found %d specs on %s.", len(links), d.spec.URL)
						if len(links) > maxIndexSpecs {
							r.Output.LogInfo("init reads the first %d. Pass --spec for each one you need instead.", maxIndexSpecs)
							links = links[:maxIndexSpecs]
						}
						for _, link := range links {
							if !listed[link] {
								listed[link] = true
								more = append(more, folder.Spec{URL: link})
							}
						}
						continue
					}
				}
				failures = append(failures, failure{name, err.Error()})
				continue
			}
			doc.PathDefaults, doc.Host, doc.GlobalHost = pathDefaults, d.spec.Host, d.spec.GlobalHost
			s := d.spec
			if s.File == "" {
				s.File = uniqueFile(files, "spec/"+specFileName(d.data, doc))
			}
			files[s.File] = true
			if err := os.WriteFile(filepath.Join(r.Dir, s.File), d.data, 0o644); err != nil {
				failures = append(failures, failure{name, err.Error()})
				continue
			}
			specs, docs = append(specs, s), append(docs, doc)
		}
		return more
	}
	more := read(r.download(ctx, sources), true)
	read(r.download(ctx, more), false)

	if len(specs) <= 5 && indexes == 0 {
		for i, s := range specs {
			r.Output.LogInfo("Read %s (%s, %s): %d resources", s.File, docs[i].Title, docs[i].Format, len(docs[i].Candidates))
		}
	} else {
		resources := 0
		for _, doc := range docs {
			resources += len(doc.Candidates)
		}
		r.Output.LogInfo("Read %d specs into spec/: %d resources.", len(specs), resources)
	}
	if len(failures) > 0 {
		if len(specs) == 0 && len(failures) == 1 {
			f := failures[0]
			if reason, ok := strings.CutPrefix(f.reason, "download: "); ok {
				return nil, nil, clierrors.MessageWithCause(errors.New(reason), "Failed to download %s", f.source)
			}
			return nil, nil, clierrors.MessageWithCause(errors.New(f.reason), "Failed to read %s", f.source)
		}
		lines := []string{}
		for _, f := range failures {
			lines = append(lines, fmt.Sprintf("  %s: %s", f.source, strings.TrimPrefix(f.reason, "download: ")))
		}
		if len(specs) == 0 {
			return nil, nil, clierrors.Message("Couldn't read any of the specs:\n%s", strings.Join(lines, "\n"))
		}
		r.Output.LogInfo("Couldn't read %d, so their types are left out:\n%s", len(failures), strings.Join(lines, "\n"))
	}
	return specs, docs, nil
}

// uniqueFile returns file, or file with a number added when another spec has it.
func uniqueFile(taken map[string]bool, file string) string {
	if !taken[file] {
		return file
	}
	ext := filepath.Ext(file)
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s-%d%s", strings.TrimSuffix(file, ext), i, ext)
		if !taken[candidate] {
			return candidate
		}
	}
}
