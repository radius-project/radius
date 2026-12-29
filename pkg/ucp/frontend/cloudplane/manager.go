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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/cloud/auth"
	"github.com/radius-project/radius/pkg/cloud/definition"
	"github.com/radius-project/radius/pkg/cloud/rest"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/secret"
	"github.com/radius-project/radius/pkg/ucp"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/frontend/controller/credentials"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

const (
	// CloudResourceType is the type of an installed cloud definition.
	CloudResourceType = "System.Cloud/clouds"

	// cloudsScope is where installed cloud definitions are stored.
	cloudsScope = "/planes/radius/local"

	// DefaultCredentialName is the credential UCP sends on a plane's calls.
	DefaultCredentialName = "default"

	// credentialCacheTime is how long UCP reuses a credential it read, so a credential registered or changed takes
	// effect within it.
	credentialCacheTime = 5 * time.Second

	// reloadInterval is how often a lookup of a cloud UCP doesn't serve reads the stored definitions again, so a
	// cloud another UCP replica installed is served here too.
	reloadInterval = 10 * time.Second
)

// CloudID returns the ID of an installed cloud definition.
func CloudID(name string) string {
	return cloudsScope + "/providers/" + CloudResourceType + "/" + name
}

// CredentialID returns the UCP ID of a plane's credential.
func CredentialID(planeType, planeName, name string) resources.ID {
	return resources.MustParse("/planes/" + planeType + "/" + planeName + "/providers/System.Cloud/credentials/" + name)
}

// cloud is an installed cloud: its definition, the plane UCP's core serves from it, and its routes.
type cloud struct {
	def     *definition.Definition
	raw     []byte
	Plane   *cloudresource.Plane
	handler http.Handler
}

// Manager serves the clouds installed from cloud definitions. It implements ucp.Clouds.
type Manager struct {
	options *ucp.Options

	mu       sync.RWMutex
	clouds   map[string]*cloud
	loadedAt time.Time
}

var _ ucp.Clouds = (*Manager)(nil)

// Initialize creates the manager, unless options.Clouds is set already. The server calls it before the frontend and
// backend start. The manager reads the stored definitions when a call first needs one.
func Initialize(ctx context.Context, options *ucp.Options) error {
	if options.Clouds == nil {
		options.Clouds = &Manager{options: options, clouds: map[string]*cloud{}}
	}
	return nil
}

// CloudResource is an installed cloud definition, as UCP stores and returns it.
type CloudResource struct {
	ID         string          `json:"id"`
	Name       string          `json:"name"`
	Type       string          `json:"type"`
	Properties CloudProperties `json:"properties"`
}

// CloudProperties are an installed cloud's properties. A PUT sends the definition; a GET returns its summary.
type CloudProperties struct {
	Definition        *definition.Definition `json:"definition,omitempty"`
	Info              *definition.Info       `json:"info,omitempty"`
	ProvisioningState string                 `json:"provisioningState,omitempty"`
}

// load reads the stored definitions and serves them.
func (m *Manager) load(ctx context.Context) error {
	db, err := m.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return err
	}
	result, err := db.Query(ctx, database.Query{RootScope: cloudsScope, ResourceType: CloudResourceType})
	if err != nil {
		return err
	}
	logger := ucplog.FromContextOrDiscard(ctx)
	loaded := map[string]*cloud{}
	for _, item := range result.Items {
		resource := CloudResource{}
		if err := convert(item.Data, &resource); err != nil || resource.Properties.Definition == nil {
			logger.Error(err, "Skipping a stored cloud definition UCP can't read", "id", item.ID)
			continue
		}
		c, err := m.build(ctx, resource.Properties.Definition)
		if err != nil {
			logger.Error(err, "Skipping a stored cloud definition UCP can't serve", "id", item.ID)
			continue
		}
		loaded[c.def.Name] = c
		logger.Info("Serving the cloud", "cloud", c.def.Name, "types", len(c.def.Types))
	}
	m.mu.Lock()
	m.clouds = loaded
	m.loadedAt = time.Now()
	m.mu.Unlock()
	return nil
}

// get returns an installed cloud, reading the stored definitions again when it doesn't have it and hasn't lately.
func (m *Manager) get(ctx context.Context, name string) *cloud {
	m.mu.RLock()
	c, recent := m.clouds[name], time.Since(m.loadedAt) < reloadInterval
	m.mu.RUnlock()
	if c != nil || recent {
		return c
	}
	if err := m.load(ctx); err != nil {
		ucplog.FromContextOrDiscard(ctx).Error(err, "Failed to read the installed clouds")
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.clouds[name]
}

// Plane returns the plane of an installed cloud.
func (m *Manager) Plane(ctx context.Context, planeType string) *cloudresource.Plane {
	if c := m.get(ctx, strings.ToLower(planeType)); c != nil {
		return c.Plane
	}
	return nil
}

// Handler returns the routes of an installed cloud's plane.
func (m *Manager) Handler(ctx context.Context, planeType string) http.Handler {
	if c := m.get(ctx, strings.ToLower(planeType)); c != nil {
		return c.handler
	}
	return nil
}

// build makes the plane and routes of a definition.
func (m *Manager) build(ctx context.Context, def *definition.Definition) (*cloud, error) {
	if err := def.Validate(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(def)
	if err != nil {
		return nil, err
	}
	secretClient, err := m.options.SecretProvider.GetClient(ctx)
	if err != nil {
		return nil, err
	}
	endpoint := m.options.Config.Clouds.Endpoints[def.Name]
	client := &rest.Client{
		Endpoint:  endpoint.URL,
		CloudName: def.DisplayName,
		Tokens:    &auth.Tokens{Credentials: def.Credentials, Ambient: endpoint.StaticToken},
	}
	load := credentialLoader(def.Name, secretClient)
	types := []*cloudresource.Type{}
	for _, s := range def.Types {
		types = append(types, &cloudresource.Type{Schema: &s.Schema, Handler: &credentialed{Handler: rest.NewHandler(s, client), load: load}})
	}
	registry, err := cloudresource.NewRegistry(types...)
	if err != nil {
		return nil, err
	}
	c := &cloud{def: def, raw: raw, Plane: &cloudresource.Plane{
		Type:           def.Name,
		DisplayName:    def.DisplayName,
		ScopeSegments:  def.Scope,
		Registry:       registry,
		FingerprintKey: fingerprintKeyLoader(ctx, m.options),
	}}
	if c.handler, err = NewModule(m.options, c).Initialize(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

// Register registers GET, PUT, and DELETE of /planes/radius/{planeName}/providers/System.Cloud/clouds/{name}, and
// the list of installed clouds.
func (m *Manager) Register(ctx context.Context, router chi.Router) error {
	base := m.options.Config.Server.PathBase + "/planes/radius/{planeName}/providers/" + CloudResourceType
	router.Get(base, m.list)
	router.Get(base+"/{cloudName}", m.show)
	router.Put(base+"/{cloudName}", m.install)
	router.Delete(base+"/{cloudName}", m.remove)
	return nil
}

func (m *Manager) list(w http.ResponseWriter, r *http.Request) {
	_ = m.load(r.Context())
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []CloudResource{}
	for _, c := range m.clouds {
		out = append(out, resource(c))
	}
	write(w, http.StatusOK, map[string]any{"value": out})
}

func (m *Manager) show(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "cloudName")
	c := m.get(r.Context(), name)
	if c == nil {
		fail(w, http.StatusNotFound, v1.CodeNotFound, fmt.Sprintf("no cloud named %s is installed", name))
		return
	}
	write(w, http.StatusOK, resource(c))
}

func resource(c *cloud) CloudResource {
	info := c.def.Info()
	return CloudResource{ID: CloudID(c.def.Name), Name: c.def.Name, Type: CloudResourceType,
		Properties: CloudProperties{Info: &info, ProvisioningState: string(v1.ProvisioningStateSucceeded)}}
}

// install stores a definition and serves it. It refuses a definition Radius can't serve, a name or namespace in
// use, and a change to a cloud whose resources exist.
func (m *Manager) install(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	name := chi.URLParam(r, "cloudName")
	data, err := io.ReadAll(r.Body)
	if err != nil {
		fail(w, http.StatusBadRequest, v1.CodeInvalid, err.Error())
		return
	}
	body := CloudResource{}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil || body.Properties.Definition == nil {
		fail(w, http.StatusBadRequest, v1.CodeInvalid, fmt.Sprintf("the body must be a cloud definition: %v", err))
		return
	}
	def := body.Properties.Definition
	if def.Name != name {
		fail(w, http.StatusBadRequest, v1.CodeInvalid, fmt.Sprintf("the definition is for %s, not %s", def.Name, name))
		return
	}
	if err := m.load(ctx); err != nil {
		fail(w, http.StatusInternalServerError, v1.CodeInternal, err.Error())
		return
	}
	c, err := m.build(ctx, def)
	if err != nil {
		fail(w, http.StatusBadRequest, v1.CodeInvalid, err.Error())
		return
	}
	if code, err := m.checkNamespace(ctx, def); err != nil {
		fail(w, code, v1.CodeConflict, err.Error())
		return
	}
	m.mu.RLock()
	current := m.clouds[name]
	m.mu.RUnlock()
	if current != nil && bytes.Equal(current.raw, c.raw) {
		write(w, http.StatusOK, resource(current))
		return
	}
	if current != nil {
		count, err := m.countResources(ctx, current.def)
		if err != nil {
			fail(w, http.StatusInternalServerError, v1.CodeInternal, err.Error())
			return
		}
		if count > 0 {
			fail(w, http.StatusConflict, v1.CodeConflict, fmt.Sprintf("the %s cloud can't change while %d of its resources exist. Delete them first, or install the definition that is installed now", name, count))
			return
		}
	}
	if err := m.save(ctx, def); err != nil {
		fail(w, http.StatusInternalServerError, v1.CodeInternal, err.Error())
		return
	}
	m.mu.Lock()
	m.clouds[name] = c
	m.mu.Unlock()
	ucplog.FromContextOrDiscard(ctx).Info("Installed the cloud", "cloud", name, "types", len(def.Types))
	status := http.StatusOK
	if current == nil {
		status = http.StatusCreated
	}
	write(w, status, resource(c))
}

func (m *Manager) remove(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	name := chi.URLParam(r, "cloudName")
	c := m.get(ctx, name)
	if c == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	count, err := m.countResources(ctx, c.def)
	if err != nil {
		fail(w, http.StatusInternalServerError, v1.CodeInternal, err.Error())
		return
	}
	if count > 0 {
		fail(w, http.StatusConflict, v1.CodeConflict, fmt.Sprintf("the %s cloud can't be removed while %d of its resources exist", name, count))
		return
	}
	db, err := m.options.DatabaseProvider.GetClient(ctx)
	if err == nil {
		err = db.Delete(ctx, CloudID(name))
	}
	if err != nil && !errors.Is(err, &database.ErrNotFound{}) {
		fail(w, http.StatusInternalServerError, v1.CodeInternal, err.Error())
		return
	}
	m.mu.Lock()
	delete(m.clouds, name)
	m.mu.Unlock()
	write(w, http.StatusOK, nil)
}

// checkNamespace refuses a namespace another cloud or a resource provider registered with UCP uses.
func (m *Manager) checkNamespace(ctx context.Context, def *definition.Definition) (int, error) {
	overlaps := func(a, b string) bool {
		a, b = strings.ToLower(a), strings.ToLower(b)
		return a == b || strings.HasPrefix(a, b+".") || strings.HasPrefix(b, a+".")
	}
	m.mu.RLock()
	for name, other := range m.clouds {
		if name != def.Name && overlaps(other.def.Namespace, def.Namespace) {
			m.mu.RUnlock()
			return http.StatusConflict, fmt.Errorf("the namespace %s is in use by the %s cloud", def.Namespace, name)
		}
	}
	m.mu.RUnlock()
	db, err := m.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	result, err := db.Query(ctx, database.Query{RootScope: cloudsScope, ResourceType: "System.Resources/resourceProviders"})
	if err != nil {
		return http.StatusInternalServerError, err
	}
	for _, item := range result.Items {
		id, err := resources.Parse(item.ID)
		if err == nil && overlaps(id.Name(), def.Namespace) {
			return http.StatusConflict, fmt.Errorf("the namespace %s is in use by the resource provider %s", def.Namespace, id.Name())
		}
	}
	return 0, nil
}

// countResources returns how many records of the cloud's types exist, in any plane name and scope.
func (m *Manager) countResources(ctx context.Context, def *definition.Definition) (int, error) {
	db, err := m.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, t := range def.Types {
		// A cloud's resources can be in any of its planes, such as /planes/gcp/gcp and /planes/gcp/dev, and the type
		// names the cloud, so the query covers every plane. /planes/gcp is no scope: it has no plane name.
		result, err := db.Query(ctx, database.Query{RootScope: "/planes", ScopeRecursive: true, ResourceType: t.TypeName})
		if err != nil {
			return 0, err
		}
		count += len(result.Items)
	}
	return count, nil
}

func (m *Manager) save(ctx context.Context, def *definition.Definition) error {
	db, err := m.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return err
	}
	resource := CloudResource{ID: CloudID(def.Name), Name: def.Name, Type: CloudResourceType,
		Properties: CloudProperties{Definition: def, ProvisioningState: string(v1.ProvisioningStateSucceeded)}}
	return db.Save(ctx, &database.Object{Metadata: database.Metadata{ID: resource.ID}, Data: resource})
}

func convert(in any, out any) error {
	data, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func write(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if body != nil {
		_ = json.NewEncoder(w).Encode(body)
	}
}

func fail(w http.ResponseWriter, status int, code, message string) {
	write(w, status, v1.ErrorResponse{Error: &v1.ErrorDetails{Code: code, Message: message}})
}

// credentialed is a handler that sends the credential registered for the call's plane name.
type credentialed struct {
	cloudresource.Handler
	load func(ctx context.Context, planeName string) (*auth.Stored, error)
}

func (c *credentialed) with(ctx context.Context, scope cloudresource.Scope) (context.Context, error) {
	credential, err := c.load(ctx, scope.PlaneName)
	if err != nil {
		return ctx, err
	}
	return auth.WithCredential(ctx, credential), nil
}

func (c *credentialed) Read(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error) {
	ctx, err := c.with(ctx, scope)
	if err != nil {
		return nil, err
	}
	return c.Handler.Read(ctx, scope, identifier)
}

func (c *credentialed) Create(ctx context.Context, request cloudresource.CreateRequest) (cloudresource.Started, error) {
	ctx, err := c.with(ctx, request.Scope)
	if err != nil {
		return cloudresource.Started{}, err
	}
	return c.Handler.Create(ctx, request)
}

func (c *credentialed) Update(ctx context.Context, request cloudresource.UpdateRequest) (cloudresource.Started, error) {
	ctx, err := c.with(ctx, request.Scope)
	if err != nil {
		return cloudresource.Started{}, err
	}
	return c.Handler.Update(ctx, request)
}

func (c *credentialed) Delete(ctx context.Context, scope cloudresource.Scope, identifier string) (cloudresource.Started, error) {
	ctx, err := c.with(ctx, scope)
	if err != nil {
		return cloudresource.Started{}, err
	}
	return c.Handler.Delete(ctx, scope, identifier)
}

func (c *credentialed) List(ctx context.Context, scope cloudresource.Scope) ([]cloudresource.Resource, error) {
	ctx, err := c.with(ctx, scope)
	if err != nil {
		return nil, err
	}
	return c.Handler.List(ctx, scope)
}

func (c *credentialed) Progress(ctx context.Context, request cloudresource.ProgressRequest) (cloudresource.Progress, error) {
	ctx, err := c.with(ctx, request.Scope)
	if err != nil {
		return cloudresource.Progress{}, err
	}
	return c.Handler.Progress(ctx, request)
}

// credentialLoader returns a function that reads the default credential of a plane name from the secret store,
// caching it for a short time. A plane with no credential sends none, and the call uses the ambient token, if any.
func credentialLoader(planeType string, secretClient secret.Client) func(ctx context.Context, planeName string) (*auth.Stored, error) {
	type cached struct {
		credential *auth.Stored
		read       time.Time
	}
	var mu sync.Mutex
	cache := map[string]cached{}
	return func(ctx context.Context, planeName string) (*auth.Stored, error) {
		id := CredentialID(planeType, planeName, DefaultCredentialName)
		mu.Lock()
		c, ok := cache[id.String()]
		mu.Unlock()
		if ok && time.Since(c.read) < credentialCacheTime {
			return c.credential, nil
		}
		credential, err := secret.GetSecret[auth.Stored](ctx, secretClient, credentials.GetSecretName(id))
		var result *auth.Stored
		switch {
		case errors.Is(err, &secret.ErrNotFound{}):
		case err != nil:
			return nil, fmt.Errorf("failed to read the credential of %s: %w", planeName, err)
		default:
			result = &credential
		}
		mu.Lock()
		cache[id.String()] = cached{credential: result, read: time.Now()}
		mu.Unlock()
		return result, nil
	}
}

// fingerprintKeyLoader returns a function that loads the HMAC key for fingerprints of write-only values once. Every
// cloud plane reads the key the AWS plane reads; each plane's fingerprints use their own domain.
func fingerprintKeyLoader(ctx context.Context, options *ucp.Options) func() (*cloudresource.FingerprintKey, error) {
	var once sync.Once
	var key *cloudresource.FingerprintKey
	var keyErr error
	return func() (*cloudresource.FingerprintKey, error) {
		once.Do(func() {
			path := options.Config.AWS.FingerprintKeyFile
			if path == "" {
				path = ucp_aws.DefaultFingerprintKeyFile
			}
			key, keyErr = cloudresource.LoadFingerprintKey(path)
			if keyErr != nil {
				ucplog.FromContextOrDiscard(ctx).Error(keyErr, "The fingerprint key is not available; cloud resource PUTs that set a write-only value will fail")
			}
		})
		return key, keyErr
	}
}
