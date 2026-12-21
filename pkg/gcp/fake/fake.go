// Package fake serves a local subset of the GCP Storage and Pub/Sub APIs.
package fake

import (
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"sync"
)

type resource struct {
	project string
	body    map[string]any
}

type operation struct {
	body   map[string]any
	polled bool
}

type server struct {
	mu         sync.Mutex
	resources  map[string]resource
	operations map[string]operation
}

// New returns a handler for the fake API. POST /v1/projects/{project}/examples
// exercises the AIP-style id and asynchronous create flow.
func New() http.Handler {
	s := &server{resources: map[string]resource{}, operations: map[string]operation{}}
	r := http.NewServeMux()
	r.HandleFunc("/storage/v1/b", s.storage)
	r.HandleFunc("/storage/v1/b/{name}", s.storage)
	r.HandleFunc("/v1/projects/{project}/{collection}", s.project)
	r.HandleFunc("/v1/projects/{project}/{collection}/{name}", s.project)
	r.HandleFunc("GET /v1/operations/{name}", s.progress)
	return r
}

func (s *server) storage(w http.ResponseWriter, r *http.Request) {
	s.serve(w, r, "storage", r.URL.Query().Get("project"), r.PathValue("name"), false)
}

func (s *server) project(w http.ResponseWriter, r *http.Request) {
	collection := r.PathValue("collection")
	switch collection {
	case "topics", "subscriptions", "examples":
		s.serve(w, r, collection, r.PathValue("project"), r.PathValue("name"), collection == "examples")
	default:
		http.NotFound(w, r)
	}
}

func (s *server) serve(w http.ResponseWriter, r *http.Request, collection, project, name string, async bool) {
	storage := collection == "storage"
	prefix, listField := "projects/"+project+"/"+collection+"/", collection
	if storage {
		prefix, listField = "buckets/", "items"
	}
	var body map[string]any
	if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil || body == nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.Method {
	case http.MethodPost, http.MethodPut:
		if (storage || async) != (r.Method == http.MethodPost) || project == "" {
			http.Error(w, "wrong create method or missing project", http.StatusBadRequest)
			return
		}
		if storage {
			name, _ = body["name"].(string)
		} else if async {
			name = r.URL.Query().Get("exampleId")
		}
		if name == "" {
			http.Error(w, "missing name", http.StatusBadRequest)
			return
		}
		if collection == "subscriptions" {
			topic, ok := body["topic"].(string)
			if _, exists := s.resources[topic]; !ok || !exists || !strings.Contains(topic, "/topics/") {
				http.Error(w, "topic not found", http.StatusNotFound)
				return
			}
		}
		key := prefix + name
		if _, exists := s.resources[key]; exists {
			http.Error(w, "already exists", http.StatusConflict)
			return
		}
		body["name"] = key
		if storage {
			body["name"] = name
		}
		s.resources[key] = resource{project: project, body: body}
		if async {
			token := project + "-" + name
			s.operations[token] = operation{body: body}
			write(w, map[string]any{"name": "operations/" + token})
			return
		}
		write(w, body)
	case http.MethodGet:
		if name == "" {
			items := []map[string]any{}
			for key, item := range s.resources {
				if strings.HasPrefix(key, prefix) && item.project == project {
					items = append(items, item.body)
				}
			}
			write(w, map[string]any{listField: items})
			return
		}
		item, ok := s.resources[prefix+name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		write(w, item.body)
	case http.MethodPatch:
		item, ok := s.resources[prefix+name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		switch {
		case async:
			// AIP-134: the body is the resource and the mask is a query parameter.
			mask := r.URL.Query().Get("updateMask")
			if mask == "" || body["updateMask"] != nil {
				http.Error(w, "updateMask must be a query parameter", http.StatusBadRequest)
				return
			}
			entry := body
			body = map[string]any{}
			for field := range strings.SplitSeq(mask, ",") {
				body[field] = entry[field]
			}
		case !storage:
			// Pub/Sub v1 wraps the resource and carries the mask in the body.
			if r.URL.Query().Has("updateMask") {
				http.Error(w, "Pub/Sub expects updateMask in the request body", http.StatusBadRequest)
				return
			}
			mask, _ := body["updateMask"].(string)
			entry, _ := body[strings.TrimSuffix(collection, "s")].(map[string]any)
			if mask == "" || entry == nil || entry["name"] != prefix+name {
				http.Error(w, "invalid update wrapper or mask", http.StatusBadRequest)
				return
			}
			body = map[string]any{}
			for field := range strings.SplitSeq(mask, ",") {
				body[field] = entry[field]
			}
		}
		for key, value := range body {
			if value == nil {
				delete(item.body, key)
			} else {
				item.body[key] = value
			}
		}
		if async {
			token := project + "-" + name + "-update"
			s.operations[token] = operation{body: maps.Clone(item.body)}
			write(w, map[string]any{"name": "operations/" + token})
			return
		}
		write(w, item.body)
	case http.MethodDelete:
		key := prefix + name
		if _, exists := s.resources[key]; !exists {
			http.NotFound(w, r)
			return
		}
		delete(s.resources, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *server) progress(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := r.PathValue("name")
	op, ok := s.operations[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	body := map[string]any{"name": "operations/" + name}
	if op.polled {
		body["done"] = true
		body["response"] = maps.Clone(op.body)
	} else {
		op.polled = true
		s.operations[name] = op
	}
	write(w, body)
}

func write(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(data); err != nil {
		panic(http.ErrAbortHandler)
	}
}
