package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"github.com/radius-project/radius/pkg/gcp/fake"
)

func main() {
	addr := flag.String("listen", "127.0.0.1:8095", "HTTP listen address")
	flag.Parse()
	server := &http.Server{
		Addr:              *addr,
		Handler:           fake.New(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Fatal(server.ListenAndServe())
}
