// Package gcp mounts UCP's opt-in, fake-only GCP prototype plane.
package gcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/gcp/schemas"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/frontend/modules"
	gcpapi "github.com/radius-project/radius/pkg/ucp/gcp"
	gcpresource "github.com/radius-project/radius/pkg/ucp/resources/gcp"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

const planeID = gcpresource.PlaneID

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,222}$`)

// Module initializes the GCP frontend with UCP's resource database.
type Module struct{ options *ucp.Options }

var _ modules.Initializer = (*Module)(nil)

// NewModule creates the GCP plane module.
func NewModule(options *ucp.Options) *Module { return &Module{options: options} }

// PlaneType returns the plane type selected by the UCP router.
func (m *Module) PlaneType() string { return "gcp" }

// Initialize mounts the prototype only when explicitly pointed at a fake.
func (m *Module) Initialize(ctx context.Context) (http.Handler, error) {
	config := m.options.Config
	if config.GCPFakeEndpoint == "" || config.Authorization.EffectiveMode() != authz.ModeOff {
		return nil, errors.New("the GCP fake plane requires an explicit fake endpoint and component authorization off")
	}
	endpoint, err := url.Parse(config.GCPFakeEndpoint)
	if err != nil || endpoint.Scheme != "http" {
		return nil, errors.New("the GCP fake plane requires an HTTP endpoint for the local fake")
	}
	db, err := m.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return nil, err
	}
	secrets, err := m.options.SecretProvider.GetClient(ctx)
	if err != nil {
		return nil, err
	}
	definitions, err := schemas.All()
	if err != nil {
		return nil, err
	}
	client := &http.Client{Transport: &http.Transport{}, Timeout: 15 * time.Second}
	router := chi.NewRouter()
	plane := map[string]any{"id": planeID, "name": "gcp", "type": "System.GCP/planes", "location": "global", "properties": map[string]any{}}
	router.Get(config.Server.PathBase+"/planes/gcp", func(w http.ResponseWriter, _ *http.Request) {
		write(w, http.StatusOK, map[string]any{"value": []any{plane}})
	})
	router.Get(config.Server.PathBase+planeID, func(w http.ResponseWriter, _ *http.Request) {
		write(w, http.StatusOK, plane)
	})
	credentialPath := config.Server.PathBase + planeID + "/providers/" + credentialType + "/{name}"
	credential := func(w http.ResponseWriter, r *http.Request) { serveCredential(secrets, w, r) }
	router.Get(credentialPath, credential)
	router.Put(credentialPath, credential)
	router.Delete(credentialPath, credential)

	services := make(map[string]*resourceService, len(definitions))
	for _, schema := range definitions {
		if len(schema.WriteOnlyProperties) != 0 {
			return nil, fmt.Errorf("fake GCP plane cannot store resources with write-only fields: %s", schema.TypeName)
		}
		handler, err := gcpapi.New(schema, client, config.GCPFakeEndpoint, gcpapi.ResourceOverrides(schema.TypeName))
		if err != nil {
			return nil, fmt.Errorf("creating GCP handler for %s: %w", schema.TypeName, err)
		}
		services[strings.ToLower(schema.TypeName)] = &resourceService{db: db, schema: schema, handler: handler}
	}
	serveResource := func(w http.ResponseWriter, r *http.Request) {
		resourceType := strings.ToLower(chi.URLParam(r, "namespace") + "/" + chi.URLParam(r, "kind"))
		service, ok := services[resourceType]
		if !ok {
			writeError(w, http.StatusNotFound, "ResourceTypeNotFound", "unsupported GCP resource type")
			return
		}
		service.serve(w, r)
	}
	path := config.Server.PathBase + planeID + "/projects/{project}/locations/global/providers/{namespace}/{kind}/{name}"
	router.Get(path, serveResource)
	router.Put(path, serveResource)
	router.Delete(path, serveResource)
	return router, nil
}

type resourceService struct {
	db      database.Client
	schema  cloudresource.Schema
	handler cloudresource.Handler
}

func (s *resourceService) serve(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	project, alias := chi.URLParam(r, "project"), chi.URLParam(r, "name")
	scopeID, err := gcpresource.Scope(project, gcpresource.Global)
	if err != nil || !namePattern.MatchString(alias) {
		writeError(w, http.StatusBadRequest, "InvalidName", "invalid project or resource name")
		return
	}
	scope := cloudresource.Scope{Plane: "gcp", Values: map[string]string{"project": project, "location": gcpresource.Global}}
	id := scopeID + "/providers/" + s.schema.TypeName + "/" + alias
	obj, err := s.db.Get(ctx, id)
	var missing *database.ErrNotFound
	exists := err == nil
	record := cloudresource.Record{Alias: alias}
	switch {
	case exists:
		err = obj.As(&record)
	case errors.As(err, &missing):
		obj = &database.Object{Metadata: database.Metadata{ID: id}}
		err = nil
	}
	if err != nil {
		respondError(ctx, w, err)
		return
	}
	if record.Pending != nil {
		writeError(w, http.StatusConflict, "OperationPending", "the resource has an unfinished operation")
		return
	}

	var properties map[string]any
	status := http.StatusOK
	switch r.Method {
	case http.MethodGet:
		if !exists {
			err = cloudresource.ErrNotFound
			break
		}
		properties, err = s.handler.Read(ctx, scope, record.Identity)
	case http.MethodPut:
		var request struct {
			Properties map[string]any `json:"properties"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		if err := decoder.Decode(&request); err != nil || decoder.Decode(new(any)) != io.EOF {
			writeError(w, http.StatusBadRequest, "InvalidBody", "expected a JSON resource body")
			return
		}
		if request.Properties == nil {
			request.Properties = map[string]any{}
		}
		properties, err = s.put(ctx, scope, obj, record, request.Properties, exists)
		if !exists {
			status = http.StatusCreated
		}
	case http.MethodDelete:
		if exists {
			err = s.delete(ctx, scope, obj, record)
		}
		status = http.StatusNoContent
	}
	if err != nil {
		respondError(ctx, w, err)
		return
	}
	if status == http.StatusNoContent {
		w.WriteHeader(status)
		return
	}
	write(w, status, map[string]any{"id": id, "name": alias, "type": s.schema.TypeName, "properties": properties})
}

func (s *resourceService) put(ctx context.Context, scope cloudresource.Scope, obj *database.Object, record cloudresource.Record, desired map[string]any, exists bool) (map[string]any, error) {
	for key := range desired {
		if _, known := s.schema.Properties[key]; !known {
			return nil, invalid("unknown property " + key)
		}
	}
	for _, path := range s.schema.ReadOnlyProperties {
		if _, set := desired[strings.TrimPrefix(path, "/properties/")]; set {
			return nil, invalid("cannot set read-only property " + path)
		}
	}
	for _, key := range s.schema.Required {
		if desired[key] == nil {
			return nil, invalid("missing required property " + key)
		}
	}
	identity := record.Alias
	if name, set := desired["name"]; set {
		var ok bool
		identity, ok = name.(string)
		if !ok || !namePattern.MatchString(identity) {
			return nil, invalid("invalid provider resource name")
		}
	}
	kind := cloudresource.Create
	mutate := func() (cloudresource.Progress, error) {
		return s.handler.Create(ctx, scope, cloudresource.CreateRequest{Identity: identity, Properties: desired})
	}
	if exists {
		if identity != record.Identity {
			return nil, invalid("cannot change the provider resource name")
		}
		observed, err := s.handler.Read(ctx, scope, identity)
		if err != nil {
			return nil, err
		}
		changes := cloudresource.Diff(record.LastApplied, observed, desired)
		for _, path := range s.schema.CreateOnlyProperties {
			key := strings.TrimPrefix(path, "/properties/")
			if _, changed := changes[key]; changed {
				return nil, invalid("cannot change create-only property " + path)
			}
		}
		if len(changes) == 0 {
			if !reflect.DeepEqual(record.LastApplied, desired) {
				record.LastApplied = desired
				if err := s.save(ctx, obj, record); err != nil {
					return nil, err
				}
			}
			return observed, nil
		}
		kind = cloudresource.Update
		mutate = func() (cloudresource.Progress, error) {
			return s.handler.Update(ctx, scope, cloudresource.UpdateRequest{Identity: identity, Properties: changes})
		}
	}
	record.Pending = &cloudresource.PendingOperation{Kind: kind, Identity: identity}
	if err := s.save(ctx, obj, record); err != nil {
		return nil, err
	}
	result, err := mutate()
	if err != nil {
		return nil, s.reject(ctx, obj, record, err)
	}
	result, err = s.wait(ctx, scope, obj, record, result)
	if err != nil {
		return nil, err
	}
	record.Identity, record.LastApplied, record.Pending = result.Identity, desired, nil
	if err := s.save(ctx, obj, record); err != nil {
		return nil, err
	}
	return result.Properties, nil
}

func (s *resourceService) delete(ctx context.Context, scope cloudresource.Scope, obj *database.Object, record cloudresource.Record) error {
	record.Pending = &cloudresource.PendingOperation{Kind: cloudresource.Delete, Identity: record.Identity}
	if err := s.save(ctx, obj, record); err != nil {
		return err
	}
	result, err := s.handler.Delete(ctx, scope, record.Identity)
	switch {
	case errors.Is(err, cloudresource.ErrNotFound):
	case err != nil:
		return s.reject(ctx, obj, record, err)
	default:
		if _, err := s.wait(ctx, scope, obj, record, result); err != nil {
			return err
		}
	}
	return s.db.Delete(ctx, obj.ID, database.WithETag(obj.ETag))
}

func (s *resourceService) wait(ctx context.Context, scope cloudresource.Scope, obj *database.Object, record cloudresource.Record, result cloudresource.Progress) (cloudresource.Progress, error) {
	if result.Done {
		return result, nil
	}
	record.Pending.Token = result.Token
	if err := s.save(ctx, obj, record); err != nil {
		return cloudresource.Progress{}, err
	}
	return cloudresource.Wait(ctx, s.handler, scope, *record.Pending)
}

func (s *resourceService) save(ctx context.Context, obj *database.Object, record cloudresource.Record) error {
	obj.Data = record
	if obj.ETag == "" {
		return s.db.Save(ctx, obj, database.WithCreateOnly())
	}
	return s.db.Save(ctx, obj, database.WithETag(obj.ETag))
}

func (s *resourceService) reject(ctx context.Context, obj *database.Object, record cloudresource.Record, err error) error {
	var failure *cloudresource.Failure
	var notReady *cloudresource.NotReady
	rejected := errors.Is(err, cloudresource.ErrConflict) || errors.Is(err, cloudresource.ErrNotFound) ||
		(errors.As(err, &failure) && failure.ClientError) || errors.As(err, &notReady)
	if !rejected {
		return err
	}
	if record.Pending.Kind == cloudresource.Create {
		if dbErr := s.db.Delete(ctx, obj.ID, database.WithETag(obj.ETag)); dbErr != nil {
			return dbErr
		}
	} else {
		record.Pending = nil
		if dbErr := s.save(ctx, obj, record); dbErr != nil {
			return dbErr
		}
	}
	return err
}

func invalid(message string) error {
	return &cloudresource.Failure{Reason: message, ClientError: true}
}

func respondError(ctx context.Context, w http.ResponseWriter, err error) {
	var failure *cloudresource.Failure
	var concurrent *database.ErrConcurrency
	var notReady *cloudresource.NotReady
	switch {
	case errors.Is(err, cloudresource.ErrNotFound):
		writeError(w, http.StatusNotFound, "ResourceNotFound", err.Error())
	case errors.As(err, &concurrent), errors.As(err, &notReady), errors.Is(err, cloudresource.ErrConflict):
		writeError(w, http.StatusConflict, "Conflict", err.Error())
	case errors.As(err, &failure) && failure.ClientError:
		writeError(w, http.StatusBadRequest, "InvalidRequest", failure.Reason)
	default:
		ucplog.FromContextOrDiscard(ctx).Error(err, "GCP operation failed")
		writeError(w, http.StatusBadGateway, "ProviderOperationFailed", "GCP operation did not complete")
	}
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	write(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func write(w http.ResponseWriter, status int, response any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(response); err != nil {
		panic(http.ErrAbortHandler)
	}
}
