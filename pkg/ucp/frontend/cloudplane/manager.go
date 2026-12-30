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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/radius-project/radius/pkg/plugin/rest"

	"github.com/go-chi/chi/v5"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/secret"
	"github.com/radius-project/radius/pkg/plugin/auth"
	"github.com/radius-project/radius/pkg/plugin/client"
	"github.com/radius-project/radius/pkg/plugin/folder"
	"github.com/radius-project/radius/pkg/ucp"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/frontend/controller/credentials"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

const (
	// PluginResourceType is the type of an installed plugin.
	PluginResourceType = "System.Cloud/plugins"

	// pluginsScope is where installed plugins are stored.
	pluginsScope = "/planes/radius/local"

	// DefaultCredentialName is the credential UCP signs in to a plane's cloud with.
	DefaultCredentialName = "default"

	// credentialCacheTime is how long UCP reuses a credential it read, so a credential registered or changed takes
	// effect within it.
	credentialCacheTime = 5 * time.Second

	// reloadInterval is how often a lookup of a cloud UCP doesn't serve reads the installed plugins again, so a plugin
	// another UCP replica installed is served here too.
	reloadInterval = 10 * time.Second
)

// PluginID returns the ID of an installed plugin.
func PluginID(name string) string {
	return pluginsScope + "/providers/" + PluginResourceType + "/" + name
}

// CredentialID returns the UCP ID of a plane's credential.
func CredentialID(planeType, planeName, name string) resources.ID {
	return resources.MustParse("/planes/" + planeType + "/" + planeName + "/providers/System.Cloud/credentials/" + name)
}

// cloud is a cloud a plugin adds: what the plugin described, the plane UCP's core serves from it, its routes, and
// the connection to the plugin.
type cloud struct {
	def       *folder.Plugin
	installed *Installed
	raw       []byte
	Plane     *cloudresource.Plane
	handler   http.Handler
	conn      *client.Conn
}

// Manager serves the clouds installed plugins add. It implements ucp.Clouds.
type Manager struct {
	options *ucp.Options

	mu       sync.RWMutex
	clouds   map[string]*cloud
	loadedAt time.Time
}

var _ ucp.Clouds = (*Manager)(nil)

// Initialize creates the manager, unless options.Clouds is set already. The server calls it before the frontend and
// backend start. The manager reads the installed plugins when a call first needs one.
func Initialize(ctx context.Context, options *ucp.Options) error {
	if options.Clouds == nil {
		options.Clouds = &Manager{options: options, clouds: map[string]*cloud{}}
	}
	return nil
}

// PluginResource is an installed plugin, as UCP stores and returns it.
type PluginResource struct {
	ID         string           `json:"id"`
	Name       string           `json:"name"`
	Type       string           `json:"type"`
	Properties PluginProperties `json:"properties"`
}

// PluginProperties are an installed plugin's properties. A PUT sends the image and the endpoint; UCP asks the plugin
// for the rest.
type PluginProperties struct {
	// Image is the plugin's image, and Endpoint the address UCP calls it at, such as plugin-gcp.radius-system:50051.
	Image    string `json:"image"`
	Endpoint string `json:"endpoint"`

	// Installed is what the plugin described when it was installed. UCP stores it, so it serves the cloud's types
	// without asking the plugin again. Only UCP sets it.
	Installed *Installed `json:"installed,omitempty"`

	// Info summarizes the cloud on GET.
	Info              *folder.Info `json:"info,omitempty"`
	ProvisioningState string       `json:"provisioningState,omitempty"`
}

// Installed is what a plugin described: its settings, and its types' names and digests. Each type's schema and
// options are in a record of their own (TypeResource).
type Installed struct {
	// Plugin holds the plugin's settings. Its Types are empty.
	Plugin *folder.Plugin `json:"plugin"`

	// Types are the digests of the plugin's types, by type name.
	Types map[string]string `json:"types"`

	image string
}

// load reads the installed plugins and serves their clouds.
func (m *Manager) load(ctx context.Context) error {
	db, err := m.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return err
	}
	result, err := db.Query(ctx, database.Query{RootScope: pluginsScope, ResourceType: PluginResourceType})
	if err != nil {
		return err
	}
	logger := ucplog.FromContextOrDiscard(ctx)
	m.mu.RLock()
	previous := m.clouds
	m.mu.RUnlock()
	loaded := map[string]*cloud{}
	for _, item := range result.Items {
		resource := PluginResource{}
		if err := convert(item.Data, &resource); err != nil || resource.Properties.Installed == nil {
			logger.Error(err, "Skipping a stored plugin UCP can't read", "id", item.ID)
			continue
		}
		c, err := m.build(ctx, resource.Properties)
		if err != nil {
			logger.Error(err, "Skipping a stored plugin UCP can't serve", "id", item.ID)
			continue
		}
		c.installed.image = resource.Properties.Image
		if old := previous[c.def.Name]; old != nil && bytes.Equal(old.raw, c.raw) && old.installed != nil && old.conn.Target == c.conn.Target {
			// Unchanged: keep the connection already made.
			_ = c.conn.Close()
			c = old
		} else {
			logger.Info("Serving the cloud", "cloud", c.def.Name, "plugin", resource.Properties.Image, "types", len(c.installed.Types))
		}
		loaded[c.def.Name] = c
	}
	m.mu.Lock()
	for name, old := range m.clouds {
		if loaded[name] != old {
			_ = old.conn.Close()
		}
	}
	m.clouds = loaded
	m.loadedAt = time.Now()
	m.mu.Unlock()
	return nil
}

// get returns an installed cloud, reading the installed plugins again when it doesn't have it and hasn't lately.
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

// build makes the plane and routes of an installed plugin from what UCP stored. It doesn't call the plugin.
func (m *Manager) build(ctx context.Context, properties PluginProperties) (*cloud, error) {
	installed := properties.Installed
	def := installed.Plugin
	if err := def.Validate(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(installed)
	if err != nil {
		return nil, err
	}
	secretClient, err := m.options.SecretProvider.GetClient(ctx)
	if err != nil {
		return nil, err
	}
	conn, err := client.Dial(properties.Endpoint, def.DisplayName)
	if err != nil {
		return nil, err
	}
	tokens := &auth.Tokens{Credentials: def.Credentials, Ambient: m.options.Config.Plugins.StaticTokens[def.Name]}
	load := credentialLoader(def.Name, secretClient)
	signIn := func(ctx context.Context, scope cloudresource.Scope) (client.SignIn, error) {
		credential, err := load(ctx, scope.PlaneName)
		if err != nil {
			return client.SignIn{}, err
		}
		ctx = auth.WithCredential(ctx, credential)
		header, value, err := tokens.Header(ctx)
		if err != nil {
			return client.SignIn{}, err
		}
		fields, err := tokens.Sent(ctx)
		return client.SignIn{Header: header, Value: value, Fields: fields}, err
	}
	// Types are loaded when a call first needs them, from their stored records.
	registry := cloudresource.NewLazyRegistry(func(ctx context.Context, typeName string) (*cloudresource.Type, error) {
		name := canonicalName(installed.Types, typeName)
		if name == "" {
			return nil, nil
		}
		t, err := m.loadType(ctx, def.Name, name)
		if err != nil {
			return nil, err
		}
		if t == nil || t.Schema == nil {
			return nil, fmt.Errorf("UCP has no stored schema for %s: install the %s plugin again", name, def.Name)
		}
		options := cloudresource.Options{}
		if t.Options != nil {
			options = t.Options.ToOptions()
		}
		return &cloudresource.Type{Schema: &t.Schema.Schema, Handler: client.NewHandler(conn, &t.Schema.Schema, options, signIn)}, nil
	})
	c := &cloud{def: def, installed: installed, raw: raw, conn: conn, Plane: &cloudresource.Plane{
		Type:           def.Name,
		DisplayName:    def.DisplayName,
		ScopeSegments:  def.Scope,
		Registry:       registry,
		FingerprintKey: fingerprintKeyLoader(ctx, m.options),
	}}
	if c.handler, err = NewModule(m.options, c).Initialize(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return c, nil
}

// describe asks the plugin at endpoint what it serves: its settings, then each type.
func describe(ctx context.Context, endpoint string, name string) (*Installed, []*TypeProperties, error) {
	conn, err := client.Dial(endpoint, name)
	if err != nil {
		return nil, nil, err
	}
	defer conn.Close()
	response, err := conn.Describe(ctx)
	if err != nil {
		return nil, nil, err
	}
	settings := response.GetSettings()
	def := &folder.Plugin{
		Name: settings.GetName(), DisplayName: settings.GetDisplayName(), Namespace: settings.GetNamespace(),
		Scope: settings.GetScopeSegments(), ConsoleURL: settings.GetConsoleUrl(),
	}
	if len(settings.GetCredentialsJson()) > 0 {
		if err := json.Unmarshal(settings.GetCredentialsJson(), &def.Credentials); err != nil {
			return nil, nil, fmt.Errorf("the plugin described credentials UCP can't read: %w", err)
		}
	}
	if tf := settings.GetTerraform(); tf != nil && tf.GetSource() != "" {
		def.Terraform = &folder.Terraform{Source: tf.GetSource(), Version: tf.GetVersion(), Config: tf.GetConfig()}
	}
	types, err := fetchTypes(ctx, conn, def.Name, response.GetTypes())
	if err != nil {
		return nil, nil, err
	}
	installed := &Installed{Plugin: def, Types: map[string]string{}}
	for _, t := range types {
		installed.Types[t.TypeName] = t.Digest
		def.Types = append(def.Types, t.Schema)
	}
	// Check every type now, then keep only the settings: the types go in records of their own.
	err = def.Validate()
	def.Types = nil
	if err != nil {
		return nil, nil, err
	}
	return installed, types, nil
}

// Register registers GET, PUT, and DELETE of /planes/radius/{planeName}/providers/System.Cloud/plugins/{name}, and
// the list of installed plugins.
func (m *Manager) Register(ctx context.Context, router chi.Router) error {
	base := m.options.Config.Server.PathBase + "/planes/radius/{planeName}/providers/" + PluginResourceType
	router.Get(base, m.list)
	router.Get(base+"/{pluginName}", m.show)
	router.Get(base+"/{pluginName}/types/{typeKey}", m.showType)
	router.Put(base+"/{pluginName}", m.install)
	router.Delete(base+"/{pluginName}", m.remove)
	return nil
}

func (m *Manager) list(w http.ResponseWriter, r *http.Request) {
	_ = m.load(r.Context())
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []PluginResource{}
	for _, c := range m.clouds {
		out = append(out, resource(c))
	}
	write(w, http.StatusOK, map[string]any{"value": out})
}

func (m *Manager) show(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "pluginName")
	c := m.get(r.Context(), name)
	if c == nil {
		fail(w, http.StatusNotFound, v1.CodeNotFound, fmt.Sprintf("no plugin named %s is installed", name))
		return
	}
	write(w, http.StatusOK, resource(c))
}

// info returns what the plane shows about the cloud, with the names of its types.
func (c *cloud) info() folder.Info {
	info := c.def.Info()
	info.Types = sortedNames(c.installed.Types)
	return info
}

func resource(c *cloud) PluginResource {
	info := c.info()
	return PluginResource{ID: PluginID(c.def.Name), Name: c.def.Name, Type: PluginResourceType,
		Properties: PluginProperties{Image: c.installed.image, Endpoint: c.conn.Target, Info: &info, ProvisioningState: string(v1.ProvisioningStateSucceeded)}}
}

// install asks the plugin at the PUT's endpoint what it serves, stores that, and serves it. It refuses a plugin
// Radius can't serve, a name or namespace in use, and dropping a type or changing how its resources are identified
// while it has resources. Other changes, such as new rules or calls, are allowed.
func (m *Manager) install(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	name := chi.URLParam(r, "pluginName")
	data, err := io.ReadAll(r.Body)
	if err != nil {
		fail(w, http.StatusBadRequest, v1.CodeInvalid, err.Error())
		return
	}
	body := PluginResource{}
	if err := json.Unmarshal(data, &body); err != nil || body.Properties.Endpoint == "" {
		fail(w, http.StatusBadRequest, v1.CodeInvalid, fmt.Sprintf("the body must give the plugin's image and endpoint: %v", err))
		return
	}
	installed, types, err := describe(ctx, body.Properties.Endpoint, name)
	if err != nil {
		fail(w, http.StatusBadRequest, v1.CodeInvalid, err.Error())
		return
	}
	installed.image = body.Properties.Image
	def := installed.Plugin
	if def.Name != name {
		fail(w, http.StatusBadRequest, v1.CodeInvalid, fmt.Sprintf("the plugin at %s is for %s, not %s", body.Properties.Endpoint, def.Name, name))
		return
	}
	if err := m.load(ctx); err != nil {
		fail(w, http.StatusInternalServerError, v1.CodeInternal, err.Error())
		return
	}
	properties := PluginProperties{Image: body.Properties.Image, Endpoint: body.Properties.Endpoint, Installed: installed}
	c, err := m.build(ctx, properties)
	if err != nil {
		fail(w, http.StatusBadRequest, v1.CodeInvalid, err.Error())
		return
	}
	if code, err := m.checkNamespace(ctx, def); err != nil {
		_ = c.conn.Close()
		fail(w, code, v1.CodeConflict, err.Error())
		return
	}
	m.mu.RLock()
	current := m.clouds[name]
	m.mu.RUnlock()
	if current != nil && !bytes.Equal(current.raw, c.raw) {
		// A new image may add types and change rules and calls. It can't drop a type, or change how a type's resources
		// are identified, while the type has resources: Radius would lose track of them.
		breaking, err := m.breakingChanges(ctx, name, current.installed, installed, types)
		if err != nil {
			_ = c.conn.Close()
			fail(w, http.StatusInternalServerError, v1.CodeInternal, err.Error())
			return
		}
		refused := []string{}
		for _, typeName := range sortedNames(breaking) {
			count, err := m.countResources(ctx, []string{typeName})
			if err != nil {
				_ = c.conn.Close()
				fail(w, http.StatusInternalServerError, v1.CodeInternal, err.Error())
				return
			}
			if count > 0 {
				refused = append(refused, fmt.Sprintf("%s (%s, and %d resources exist)", typeName, breaking[typeName], count))
			}
		}
		if len(refused) > 0 {
			_ = c.conn.Close()
			fail(w, http.StatusConflict, v1.CodeConflict, fmt.Sprintf("the %s plugin can't install this image: %s. Delete those resources first, or install an image that keeps those types", name, strings.Join(refused, "; ")))
			return
		}
	}
	var previous map[string]string
	if current != nil {
		previous = current.installed.Types
	}
	if err := m.saveTypes(ctx, name, types, previous); err != nil {
		_ = c.conn.Close()
		fail(w, http.StatusInternalServerError, v1.CodeInternal, err.Error())
		return
	}
	if err := m.save(ctx, properties); err != nil {
		_ = c.conn.Close()
		fail(w, http.StatusInternalServerError, v1.CodeInternal, err.Error())
		return
	}
	m.mu.Lock()
	m.clouds[name] = c
	m.mu.Unlock()
	if current != nil {
		_ = current.conn.Close()
	}
	ucplog.FromContextOrDiscard(ctx).Info("Installed the plugin", "cloud", name, "image", body.Properties.Image, "endpoint", body.Properties.Endpoint, "types", len(installed.Types))
	status := http.StatusOK
	if current == nil {
		status = http.StatusCreated
	}
	response := resource(c)
	response.Properties.Installed = installed
	write(w, status, response)
}

func (m *Manager) remove(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	name := chi.URLParam(r, "pluginName")
	c := m.get(ctx, name)
	if c == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	count, err := m.countResources(ctx, sortedNames(c.installed.Types))
	if err != nil {
		fail(w, http.StatusInternalServerError, v1.CodeInternal, err.Error())
		return
	}
	if count > 0 {
		fail(w, http.StatusConflict, v1.CodeConflict, fmt.Sprintf("the %s plugin can't be removed while %d of its resources exist", name, count))
		return
	}
	if err := m.deleteTypes(ctx, name, c.installed.Types); err != nil {
		fail(w, http.StatusInternalServerError, v1.CodeInternal, err.Error())
		return
	}
	db, err := m.options.DatabaseProvider.GetClient(ctx)
	if err == nil {
		err = db.Delete(ctx, PluginID(name))
	}
	if err != nil && !errors.Is(err, &database.ErrNotFound{}) {
		fail(w, http.StatusInternalServerError, v1.CodeInternal, err.Error())
		return
	}
	m.mu.Lock()
	delete(m.clouds, name)
	m.mu.Unlock()
	_ = c.conn.Close()
	write(w, http.StatusOK, nil)
}

// checkNamespace refuses a namespace another plugin or a resource provider registered with UCP uses.
func (m *Manager) checkNamespace(ctx context.Context, def *folder.Plugin) (int, error) {
	overlaps := func(a, b string) bool {
		a, b = strings.ToLower(a), strings.ToLower(b)
		return a == b || strings.HasPrefix(a, b+".") || strings.HasPrefix(b, a+".")
	}
	m.mu.RLock()
	for name, other := range m.clouds {
		if name != def.Name && overlaps(other.def.Namespace, def.Namespace) {
			m.mu.RUnlock()
			return http.StatusConflict, fmt.Errorf("the namespace %s is in use by the %s plugin", def.Namespace, name)
		}
	}
	m.mu.RUnlock()
	db, err := m.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	result, err := db.Query(ctx, database.Query{RootScope: pluginsScope, ResourceType: "System.Resources/resourceProviders"})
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
func (m *Manager) countResources(ctx context.Context, typeNames []string) (int, error) {
	db, err := m.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, typeName := range typeNames {
		// A cloud's resources can be in any of its planes, such as /planes/gcp/gcp and /planes/gcp/dev, and the type
		// names the cloud, so the query covers every plane. /planes/gcp is no scope: it has no plane name.
		result, err := db.Query(ctx, database.Query{RootScope: "/planes", ScopeRecursive: true, ResourceType: typeName})
		if err != nil {
			return 0, err
		}
		count += len(result.Items)
	}
	return count, nil
}

func (m *Manager) save(ctx context.Context, properties PluginProperties) error {
	db, err := m.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return err
	}
	name := properties.Installed.Plugin.Name
	properties.ProvisioningState = string(v1.ProvisioningStateSucceeded)
	resource := PluginResource{ID: PluginID(name), Name: name, Type: PluginResourceType, Properties: properties}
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

// credentialLoader returns a function that reads the default credential of a plane name from the secret store,
// caching it for a short time. With no credential, UCP sends the plugin the static token, if any.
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

// breakingChanges returns the types of the installed plugin that the new one drops or identifies differently, each with
// the reason.
func (m *Manager) breakingChanges(ctx context.Context, plugin string, current *Installed, next *Installed, types []*TypeProperties) (map[string]string, error) {
	nextTypes := map[string]*TypeProperties{}
	for _, t := range types {
		nextTypes[t.TypeName] = t
	}
	out := map[string]string{}
	scopeChanged := !slices.Equal(current.Plugin.Scope, next.Plugin.Scope)
	for typeName, digest := range current.Types {
		n, ok := nextTypes[typeName]
		switch {
		case !ok:
			out[typeName] = "it is dropped"
		case scopeChanged:
			out[typeName] = "the plugin's scope changed"
		case n.Digest != digest:
			old, err := m.loadType(ctx, plugin, typeName)
			if err != nil {
				return nil, err
			}
			if old == nil || old.Schema == nil {
				out[typeName] = "Radius has no record of it"
			} else if reason := identityChange(old.Schema, n.Schema); reason != "" {
				out[typeName] = reason
			}
		}
	}
	return out, nil
}

// identityChange says how a new version of a type would identify existing resources differently, or "" when it
// wouldn't.
func identityChange(old *rest.Schema, next *rest.Schema) string {
	switch {
	case !slices.Equal(old.PrimaryIdentifier, next.PrimaryIdentifier):
		return "its primary identifier changes"
	case old.ServerAssignedName != next.ServerAssignedName:
		return "whether the cloud picks its identifier changes"
	case old.Metadata.IdentityScope != next.Metadata.IdentityScope:
		return "its identity scope changes"
	}
	return ""
}
