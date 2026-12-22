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

// gcp-fake serves the in-memory GCP fake (pkg/ucp/gcp/gcpfake) over HTTP, so a UCP whose gcp.endpoint points at it
// deploys GCP resources without a GCP project.
package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"github.com/radius-project/radius/pkg/ucp/gcp/gcpfake"
)

func main() {
	addr := flag.String("addr", ":8080", "the address to listen on")
	consistency := flag.Duration("consistency-delay", 2*time.Second, "how long after a create Pub/Sub reads answer 404")
	polls := flag.Int("operation-polls", 2, "how many reads of a long-running operation answer done: false")
	flag.Parse()

	fake := gcpfake.New(gcpfake.Options{ConsistencyDelay: *consistency, OperationPolls: *polls})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		log.Printf("%s %s", r.Method, r.URL.String())
		fake.ServeHTTP(w, r)
	})
	server := &http.Server{Addr: *addr, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("GCP fake listening on %s", *addr)
	log.Fatal(server.ListenAndServe()) //nolint:forbidigo // main exits when the server stops.
}
