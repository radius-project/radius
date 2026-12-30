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

// The cloud demo's fake: it answers a cloud's calls from the examples in a plugin's tests/, in the replay
// fake's serving mode. UCP's clouds.endpoints setting sends an installed cloud's calls to it. GET /_fake/calls lists
// the calls it got. It is for demos only: rad cloud test runs its own, stricter fake.
package main

import (
	"flag"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/radius-project/radius/pkg/plugin/replay"
)

func main() {
	tests := flag.String("tests", "/tests", "the folder of the plugin's test files")
	addr := flag.String("addr", ":8080", "the address to listen on")
	replace := flag.String("replace-fields", os.Getenv("CLOUD_FAKE_REPLACE_FIELDS"), "hosts whose writes replace each top-level field they send, separated by commas, such as api.scaleway.com")
	flag.Parse()

	files, err := filepath.Glob(filepath.Join(*tests, "*.yaml"))
	if err != nil {
		log.Fatal(err)
	}
	scenarios := []*replay.Scenario{}
	for _, file := range files {
		s, err := replay.Load(file)
		if err != nil {
			log.Printf("skipping %s: %v", file, err)
			continue
		}
		scenarios = append(scenarios, s)
	}
	log.Printf("serving %d test files from %s on %s", len(scenarios), *tests, *addr)
	fake := replay.NewServing(scenarios...)
	if *replace != "" {
		fake.ReplaceFields = strings.Split(*replace, ",")
	}
	for _, s := range scenarios {
		fake.Bind(s, s.CloudVars())
	}
	server := &http.Server{
		Addr:              *addr,
		ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fake.ServeHTTP(w, r)
			if r.URL.Path != "/healthz" && r.URL.Path != "/_fake/calls" {
				log.Printf("%s %s %s", r.Method, r.Header.Get("X-Radius-Cloud-Host"), r.URL.RequestURI())
			}
		}),
	}
	log.Fatal(server.ListenAndServe())
}
