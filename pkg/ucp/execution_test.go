// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package ucp

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"

	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	authzapi "github.com/radius-project/radius/pkg/ucp/api/authorization/v20250801preview"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/stretchr/testify/require"
)

func TestNewExecutionRuntimeWithoutIsolationCheck(t *testing.T) {
	db := inmemory.NewClient()
	runtime, err := NewExecutionRuntime(&Config{Authorization: authz.Options{Mode: authz.ModeEnforce, Namespace: "radius-system"}}, db, nil, nil, ControllerSource{})
	require.NoError(t, err)
	router := chi.NewRouter()
	runtime.Mount(router, "")
	req := httptest.NewRequest(http.MethodPost, execution.BasePath+"/leases/claim?api-version="+execution.APIVersion, strings.NewReader("{}"))
	req = req.WithContext(authz.WithIdentity(t.Context(), authz.Identity{Component: "dynamic-rp", Namespace: "radius-system"}))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Contains(t, rec.Body.String(), "AuthorizationUnavailable")
	_, err = db.Get(t.Context(), model.FenceKey())
	require.ErrorIs(t, err, &database.ErrNotFound{})
}

func TestNewExecutionRuntimeHyphenatedOwnership(t *testing.T) {
	t.Parallel()
	for _, mode := range []authz.Mode{authz.ModeDryRun, authz.ModeEnforce} {
		for name, owner := range map[string]execution.ComponentOwnership{
			"namespace": {Component: "applications-rp.radius-system.svc", Namespaces: []string{"Team-One.Data"}},
			"exact type": {Component: "applications-rp.radius-system.svc",
				ResourceTypes: []string{"Team-One.Data/my-widgets"}},
		} {
			t.Run(string(mode)+"/"+name, func(t *testing.T) {
				t.Parallel()
				config := &Config{Authorization: authz.Options{Mode: mode, Namespace: "radius-system"},
					Routing: RoutingConfig{ComponentOwners: []execution.ComponentOwnership{owner}}}
				runtime, err := NewExecutionRuntime(config, inmemory.NewClient(), nil, nil, ControllerSource{})
				require.NoError(t, err)
				require.NotNil(t, runtime)
				status := runtime.Status()
				for _, api := range []string{execution.APICallback, execution.APIChildren} {
					require.Equal(t, []string{execution.AdapterWorkCallback}, status.Missing[api],
						"legal ownership must install routing; production callback work remains intentionally absent")
				}
				router, err := NewComponentRouter(config)
				require.NoError(t, err)
				component, err := router.ComponentFor(t.Context(), "Team-One.Data/my-widgets")
				require.NoError(t, err)
				require.Equal(t, owner.Component, component)
			})
		}
	}
}

// fenceWriteFailDB fails every mode fence write. With commit set, the write
// commits before it fails, as a lost acknowledgement would.
type fenceWriteFailDB struct {
	database.Client
	commit bool
}

func (d fenceWriteFailDB) Save(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
	if obj.ID == model.FenceKey() {
		if d.commit {
			if err := d.Client.Save(ctx, obj, opts...); err != nil {
				return err
			}
		}
		return errors.New("unavailable")
	}
	return d.Client.Save(ctx, obj, opts...)
}

// Every mode other than enforce latches before UCP serves, so a later
// enforce UCP cannot resume an epoch from before it and stays closed until
// the latch is confirmed; enforce publishes nothing and logs the latch.
func TestPublishExecutionModeFence(t *testing.T) {
	t.Parallel()
	for _, mode := range []authz.Mode{"", authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			db := inmemory.NewClient()
			_, err := model.ActivateEnforce(t.Context(), db, "")
			require.NoError(t, err)
			config := &Config{Authorization: authz.Options{Mode: mode}}
			require.NoError(t, PublishExecutionModeFence(t.Context(), config, db))
			fence, _, err := model.ReadModeFence(t.Context(), db)
			require.NoError(t, err)
			if mode == authz.ModeEnforce {
				require.Equal(t, model.ModeFence{ID: fence.ID, Epoch: 1, Mode: model.FenceEnforce}, *fence)
				return
			}
			require.Equal(t, model.FenceNonEnforce, fence.Mode)
			require.Equal(t, uint64(2), fence.Epoch)
			_, err = model.ActivateEnforce(t.Context(), db, "")
			require.ErrorIs(t, err, model.ErrNonEnforceActive)

			// Startup fails whether or not a failed publication committed,
			// and a committed one is a fresh latch.
			for _, commit := range []bool{false, true} {
				err = PublishExecutionModeFence(t.Context(), config, fenceWriteFailDB{Client: db, commit: commit})
				require.Error(t, err, "startup fails when it cannot publish")
				after, _, err := model.ReadModeFence(t.Context(), db)
				require.NoError(t, err)
				if commit {
					require.NotEqual(t, fence.NonEnforceToken, after.NonEnforceToken)
				} else {
					require.Equal(t, fence, after)
				}
				_, err = model.ActivateEnforce(t.Context(), db, fence.NonEnforceToken)
				if commit {
					require.ErrorIs(t, err, model.ErrNonEnforceActive, "the earlier token does not confirm the committed latch")
				}
			}
		})
	}
	require.NoError(t, PublishExecutionModeFence(t.Context(), &Config{}, nil))
}

// An enforce UCP logs an unconfirmed latch, so an operator can read its
// token after every non-enforce process stopped, and stays closed until the
// token is configured.
func TestPublishExecutionModeFenceEnforceLogsLatch(t *testing.T) {
	t.Parallel()
	db := inmemory.NewClient()
	latch, err := model.PublishNonEnforce(t.Context(), db)
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		confirmation string
		logged       bool
	}{
		"unconfirmed": {logged: true},
		"stale":       {confirmation: "11111111-1111-4111-8111-111111111111", logged: true},
		"confirmed":   {confirmation: latch.NonEnforceToken},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var logs []string
			ctx := logr.NewContext(t.Context(), funcr.New(func(prefix, args string) { logs = append(logs, args) }, funcr.Options{}))
			config := &Config{Authorization: authz.Options{Mode: authz.ModeEnforce}}
			config.ExecutionModeFence.ConfirmNonEnforceStopped = tc.confirmation
			require.NoError(t, PublishExecutionModeFence(ctx, config, db))
			joined := strings.Join(logs, "\n")
			if tc.logged {
				require.Contains(t, joined, latch.NonEnforceToken)
			} else {
				require.Empty(t, logs)
			}
			after, _, err := model.ReadModeFence(t.Context(), db)
			require.NoError(t, err)
			require.Equal(t, latch, after, "an enforce UCP never writes the fence at startup")
		})
	}
}

func TestExecutionRuntimeWorkAdapter(t *testing.T) {
	t.Parallel()
	config := &Config{Authorization: authz.Options{
		Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal,
		Namespace: "radius-test", TokenDirectory: t.TempDir(),
	}}
	for _, receiver := range append(authenticatedDownstreams, "bicep-de") {
		require.NoError(t, os.Mkdir(filepath.Join(config.Authorization.TokenDirectory, receiver), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(config.Authorization.TokenDirectory, receiver, mtls.TokenFile), []byte("test-token"), 0o600))
	}
	workMissing := func() bool {
		r, err := NewExecutionRuntime(config, nil, nil, nil, ControllerSource{})
		require.NoError(t, err)
		var missing *execution.MissingAdaptersError
		require.ErrorAs(t, r.Missing(execution.APIIssueNested), &missing)
		return slices.Contains(missing.Missing, execution.AdapterWork)
	}

	plane := Plane{ID: "/planes/radius/local", Properties: PlaneProperties{
		ResourceProviders: map[string]string{"Microsoft.Resources": "http://bicep-de.radius-test.svc:6443"},
	}}
	config.Initialization.Planes = []Plane{plane}
	require.True(t, workMissing(), "an unauthenticated engine is not trusted to authorize work")

	config.Routing.AuthenticateDeploymentEngine = true
	require.False(t, workMissing())
	r, err := NewExecutionRuntime(config, nil, nil, nil, ControllerSource{})
	require.NoError(t, err)
	var missing *execution.MissingAdaptersError
	require.ErrorAs(t, r.Missing(execution.APIIssueNested), &missing)
	require.Contains(t, missing.Missing, execution.AdapterWorkNested, "preflight cannot approve a nested deployment")

	for name, planes := range map[string][]Plane{
		"no planes":       nil,
		"no endpoint":     {{ID: "/planes/radius/local"}},
		"other plane":     {{ID: "/planes/aws/aws", Properties: plane.Properties}},
		"invalid address": {{ID: "/planes/radius/local", Properties: PlaneProperties{ResourceProviders: map[string]string{"Microsoft.Resources": "bicep-de"}}}},
		// Only a host the authenticated transport matches to bicep-de receives the engine's
		// token; any other host would be preflighted without authentication or with another
		// component's identity.
		"other namespace":       {{ID: "/planes/radius/local", Properties: PlaneProperties{ResourceProviders: map[string]string{"Microsoft.Resources": "http://bicep-de.other.svc:6443"}}}},
		"other namespace FQDN":  {{ID: "/planes/radius/local", Properties: PlaneProperties{ResourceProviders: map[string]string{"Microsoft.Resources": "http://bicep-de.other.svc.cluster.local:6443"}}}},
		"other component FQDN":  {{ID: "/planes/radius/local", Properties: PlaneProperties{ResourceProviders: map[string]string{"Microsoft.Resources": "http://Applications-RP.radius-test.svc.cluster.local.:5443"}}}},
		"svc label prefix":      {{ID: "/planes/radius/local", Properties: PlaneProperties{ResourceProviders: map[string]string{"Microsoft.Resources": "http://bicep-de.radius-test.svcx:6443"}}}},
		"component name suffix": {{ID: "/planes/radius/local", Properties: PlaneProperties{ResourceProviders: map[string]string{"Microsoft.Resources": "http://x-bicep-de.radius-test.svc:6443"}}}},
		"unrelated host":        {{ID: "/planes/radius/local", Properties: PlaneProperties{ResourceProviders: map[string]string{"Microsoft.Resources": "http://engine.example.com:6443"}}}},
		"other component":       {{ID: "/planes/radius/local", Properties: PlaneProperties{ResourceProviders: map[string]string{"Microsoft.Resources": "http://applications-rp.radius-test.svc:5443"}}}},
	} {
		config.Initialization.Planes = planes
		require.True(t, workMissing(), name)
	}

	// Every spelling the authenticated transport matches to bicep-de: the cluster domain, ASCII
	// case and a trailing dot.
	for _, endpoint := range []string{"http://bicep-de:6443", "http://bicep-de.radius-test:6443",
		"http://bicep-de.radius-test.svc.cluster.local:6443", "http://Bicep-DE.Radius-Test.SVC:6443",
		"http://bicep-de.radius-test.svc.:6443", "http://BICEP-DE.radius-test.svc.cluster.local.:6443",
		"http://bicep-de.radius-test.svc.cluster.local:", "http://bicep-de.radius-test.svc.cluster.local.:"} {
		config.Initialization.Planes = []Plane{{ID: "/planes/radius/local", Properties: PlaneProperties{
			ResourceProviders: map[string]string{"Microsoft.Resources": endpoint},
		}}}
		require.False(t, workMissing(), endpoint)
		// The external transport still admits only the configured authority's port.
		transport, err := newPreflightTransport(config)
		require.NoError(t, err)
		u, err := url.Parse(endpoint)
		require.NoError(t, err)
		require.True(t, preflightSendable(t, transport, u.Host), endpoint)
		require.False(t, preflightSendable(t, transport, u.Hostname()+":7443"), endpoint)
	}

	// The external transport refuses https without sending, and does not downgrade it, so an
	// https engine (such as the managed provider's URL kept after a switch) cannot do work.
	config.Initialization.Planes = []Plane{{ID: "/planes/radius/local", Properties: PlaneProperties{
		ResourceProviders: map[string]string{"Microsoft.Resources": "https://bicep-de.radius-test.svc:6443"},
	}}}
	require.True(t, workMissing(), "external provider with an https engine")
}

// TestExecutionRuntimeWorkAdapterInvalidPlaneEndpoint checks that an engine endpoint the preflight
// client rejects removes only its own plane, and that a deployment in that plane fails as an
// unavailable adapter without exposing the endpoint.
func TestExecutionRuntimeWorkAdapterInvalidPlaneEndpoint(t *testing.T) {
	t.Parallel()
	config := &Config{Authorization: authz.Options{
		Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal,
		Namespace: "radius-test", TokenDirectory: t.TempDir(),
	}}
	config.Routing.AuthenticateDeploymentEngine = true
	for _, receiver := range append(authenticatedDownstreams, "bicep-de") {
		require.NoError(t, os.Mkdir(filepath.Join(config.Authorization.TokenDirectory, receiver), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(config.Authorization.TokenDirectory, receiver, mtls.TokenFile), []byte("test-token"), 0o600))
	}
	local := Plane{ID: "/planes/radius/local", Properties: PlaneProperties{
		ResourceProviders: map[string]string{"Microsoft.Resources": "http://bicep-de.radius-test.svc:6443"},
	}}
	staging := Plane{ID: "/planes/radius/staging", Properties: PlaneProperties{
		ResourceProviders: map[string]string{"Microsoft.Resources": "http://bicep-de.radius-test.svc:6443?api-version=2020-10-01"},
	}}
	// Expand reaches body parsing only after it has selected the plane's client, so an empty body
	// shows which planes have a client without sending anything.
	expand := func(t *testing.T, resolver *execution.PreflightResolver, plane string) error {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut,
			"http://ucp/planes/radius/"+plane+"/resourcegroups/rg/providers/Microsoft.Resources/deployments/d?api-version=2020-10-01",
			strings.NewReader("{}"))
		require.NoError(t, err)
		_, err = resolver.Expand(t.Context(), req)
		return err
	}

	for name, planes := range map[string][]Plane{"good first": {local, staging}, "bad first": {staging, local}} {
		config.Initialization.Planes = planes
		r, err := NewExecutionRuntime(config, nil, nil, nil, ControllerSource{})
		require.NoError(t, err, name)
		var missing *execution.MissingAdaptersError
		require.ErrorAs(t, r.Missing(execution.APIIssueNested), &missing, name)
		require.NotContains(t, missing.Missing, execution.AdapterWork, name)

		resolver, err := newPreflightResolver(config, preflightCatalog(t))
		require.NoError(t, err, name)
		require.NotNil(t, resolver, name)
		require.ErrorIs(t, expand(t, resolver, "local"), execution.ErrMalformedDeployment, name)
		err = expand(t, resolver, "staging")
		require.ErrorIs(t, err, execution.ErrAdapterUnavailable, name)
		require.NotErrorIs(t, err, execution.ErrMalformedDeployment, name)
		require.Contains(t, err.Error(), `"staging"`, name)
		require.NotContains(t, err.Error(), "bicep-de", name)
	}

	config.Initialization.Planes = []Plane{staging}
	r, err := NewExecutionRuntime(config, nil, nil, nil, ControllerSource{})
	require.NoError(t, err)
	var missing *execution.MissingAdaptersError
	require.ErrorAs(t, r.Missing(execution.APIIssueNested), &missing)
	require.Contains(t, missing.Missing, execution.AdapterWork, "only an invalid endpoint")
}

// TestExecutionRuntimeWorkAdapterAmbiguousPlane checks that status and plane selection use one
// table. Plane names match without regard to ASCII case, so two declarations of one plane are
// ambiguous and leave it without a client whichever is valid and whichever comes first, and an
// endpoint refused for its host or scheme fails like one the client rejects. Another plane keeps
// its client, and work is missing when no plane has one.
func TestExecutionRuntimeWorkAdapterAmbiguousPlane(t *testing.T) {
	t.Parallel()
	config := &Config{Authorization: authz.Options{
		Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal,
		Namespace: "radius-test", TokenDirectory: t.TempDir(),
	}}
	config.Routing.AuthenticateDeploymentEngine = true
	for _, receiver := range append(authenticatedDownstreams, "bicep-de") {
		require.NoError(t, os.Mkdir(filepath.Join(config.Authorization.TokenDirectory, receiver), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(config.Authorization.TokenDirectory, receiver, mtls.TokenFile), []byte("test-token"), 0o600))
	}
	plane := func(name, endpoint string) Plane {
		p := Plane{ID: "/planes/radius/" + name}
		if endpoint != "" {
			p.Properties.ResourceProviders = map[string]string{"Microsoft.Resources": endpoint}
		}
		return p
	}
	const good = "http://bicep-de.radius-test.svc:6443"
	expand := func(t *testing.T, resolver *execution.PreflightResolver, plane string) error {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut,
			"http://ucp/planes/radius/"+plane+"/resourcegroups/rg/providers/Microsoft.Resources/deployments/d?api-version=2020-10-01",
			strings.NewReader("{}"))
		require.NoError(t, err)
		_, err = resolver.Expand(t.Context(), req)
		return err
	}
	workMissing := func(t *testing.T) bool {
		r, err := NewExecutionRuntime(config, nil, nil, nil, ControllerSource{})
		require.NoError(t, err)
		var missing *execution.MissingAdaptersError
		require.ErrorAs(t, r.Missing(execution.APIIssueNested), &missing)
		return slices.Contains(missing.Missing, execution.AdapterWork)
	}

	for name, other := range map[string]Plane{
		"client rejects":  plane("LOCAL", good+"?api-version=2020-10-01"),
		"external https":  plane("LOCAL", "https://bicep-de.radius-test.svc:6443"),
		"other host":      plane("LOCAL", "http://engine.example.com:6443"),
		"no endpoint":     plane("LOCAL", ""),
		"both valid":      plane("LOCAL", good),
		"same name twice": plane("local", good),
		"different port":  plane("Local", "http://bicep-de.radius-test.svc:7443"),
	} {
		for order, planes := range map[string][]Plane{
			"good first":  {plane("local", good), other},
			"other first": {other, plane("local", good)},
		} {
			t.Run(name+"/"+order, func(t *testing.T) {
				config := *config
				config.Initialization.Planes = planes
				resolver, err := newPreflightResolver(&config, preflightCatalog(t))
				require.NoError(t, err)
				require.Nil(t, resolver, "no plane has an unambiguous client")
				r, err := NewExecutionRuntime(&config, nil, nil, nil, ControllerSource{})
				require.NoError(t, err)
				var missing *execution.MissingAdaptersError
				require.ErrorAs(t, r.Missing(execution.APIIssueNested), &missing)
				require.Contains(t, missing.Missing, execution.AdapterWork)

				config.Initialization.Planes = append(slices.Clone(planes), plane("staging", good))
				resolver, err = newPreflightResolver(&config, preflightCatalog(t))
				require.NoError(t, err)
				require.NotNil(t, resolver)
				require.ErrorIs(t, expand(t, resolver, "staging"), execution.ErrMalformedDeployment, "another plane keeps its client")
				for _, spelling := range []string{"local", "LOCAL", "Local"} {
					err := expand(t, resolver, spelling)
					require.ErrorIs(t, err, execution.ErrAdapterUnavailable, spelling)
					require.NotContains(t, err.Error(), "bicep-de", spelling)
				}
			})
		}
	}

	// A single endpoint refused for its host or scheme leaves its plane without a client, as one
	// the client rejects does, and fails as an unavailable adapter.
	for _, endpoint := range []string{"https://bicep-de.radius-test.svc:6443", "http://engine.example.com:6443"} {
		config.Initialization.Planes = []Plane{plane("local", endpoint), plane("staging", good)}
		require.False(t, workMissing(t), endpoint)
		resolver, err := newPreflightResolver(config, preflightCatalog(t))
		require.NoError(t, err)
		require.ErrorIs(t, expand(t, resolver, "local"), execution.ErrAdapterUnavailable, endpoint)
		require.ErrorIs(t, expand(t, resolver, "staging"), execution.ErrMalformedDeployment, endpoint)
	}

	// A plane name no deployment path can match does not remove another plane's client.
	config.Initialization.Planes = []Plane{plane("bad name", good), plane("staging", good)}
	resolver, err := newPreflightResolver(config, preflightCatalog(t))
	require.NoError(t, err)
	require.NotNil(t, resolver)
	require.ErrorIs(t, expand(t, resolver, "staging"), execution.ErrMalformedDeployment)
}

// TestExecutionRuntimeWorkAdapterProviderNamespace checks that the client and its transport find
// the plane's Microsoft.Resources endpoint without regard to ASCII case, and that two spellings
// in one plane are ambiguous: that plane gets no client and its endpoints no transport authority.
func TestExecutionRuntimeWorkAdapterProviderNamespace(t *testing.T) {
	t.Parallel()
	config := &Config{Authorization: authz.Options{
		Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal,
		Namespace: "radius-test", TokenDirectory: t.TempDir(),
	}}
	config.Routing.AuthenticateDeploymentEngine = true
	for _, receiver := range append(authenticatedDownstreams, "bicep-de") {
		require.NoError(t, os.Mkdir(filepath.Join(config.Authorization.TokenDirectory, receiver), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(config.Authorization.TokenDirectory, receiver, mtls.TokenFile), []byte("test-token"), 0o600))
	}
	const engine = "http://bicep-de.radius-test.svc:6443"
	expand := func(t *testing.T, resolver *execution.PreflightResolver, plane string) error {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut,
			"http://ucp/planes/radius/"+plane+"/resourcegroups/rg/providers/Microsoft.Resources/deployments/d?api-version=2020-10-01",
			strings.NewReader("{}"))
		require.NoError(t, err)
		_, err = resolver.Expand(t.Context(), req)
		return err
	}
	// sendable reports whether the preflight transport would send to endpoint. A cancelled
	// request fails in the underlying transport only after the destination check has passed.
	sendable := func(t *testing.T, config *Config, endpoint string) bool {
		transport, err := newPreflightTransport(config)
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/preflight", strings.NewReader("{}"))
		require.NoError(t, err)
		resp, err := transport.RoundTrip(req)
		if resp != nil {
			require.NoError(t, resp.Body.Close())
		}
		require.Error(t, err)
		return !strings.Contains(err.Error(), "unconfigured destination")
	}

	for _, namespace := range []string{"Microsoft.Resources", "microsoft.resources", "MICROSOFT.RESOURCES", "microsoft.Resources", "M\u0130crosoft.Resources"} {
		config := *config
		config.Initialization.Planes = []Plane{{ID: "/planes/radius/local", Properties: PlaneProperties{
			ResourceProviders: map[string]string{namespace: engine},
		}}}
		resolver, err := newPreflightResolver(&config, preflightCatalog(t))
		require.NoError(t, err, namespace)
		require.NotNil(t, resolver, namespace)
		require.ErrorIs(t, expand(t, resolver, "local"), execution.ErrMalformedDeployment, namespace)
		require.True(t, sendable(t, &config, engine), namespace)
	}

	// U+017F folds to s under Unicode simple folding, but it has another canonical key.
	config.Initialization.Planes = []Plane{{ID: "/planes/radius/local", Properties: PlaneProperties{
		ResourceProviders: map[string]string{"Micro\u017foft.Resources": engine},
	}}}
	resolver, err := newPreflightResolver(config, preflightCatalog(t))
	require.NoError(t, err)
	require.Nil(t, resolver)
	require.False(t, sendable(t, config, engine))

	ambiguous := Plane{ID: "/planes/radius/local", Properties: PlaneProperties{ResourceProviders: map[string]string{
		"Microsoft.Resources": "http://bicep-de.radius-test.svc:7443",
		"microsoft.resources": "http://bicep-de.radius-test.svc:8443",
	}}}
	config.Initialization.Planes = []Plane{ambiguous}
	resolver, err = newPreflightResolver(config, preflightCatalog(t))
	require.NoError(t, err)
	require.Nil(t, resolver, "a plane with two engine endpoints has no client")

	config.Initialization.Planes = []Plane{ambiguous, {ID: "/planes/radius/staging", Properties: PlaneProperties{
		ResourceProviders: map[string]string{"Microsoft.Resources": engine},
	}}}
	resolver, err = newPreflightResolver(config, preflightCatalog(t))
	require.NoError(t, err)
	require.NotNil(t, resolver)
	require.ErrorIs(t, expand(t, resolver, "staging"), execution.ErrMalformedDeployment)
	require.ErrorIs(t, expand(t, resolver, "local"), execution.ErrAdapterUnavailable)
	require.True(t, sendable(t, config, engine))
	for _, endpoint := range ambiguous.Properties.ResourceProviders {
		require.False(t, sendable(t, config, endpoint), endpoint)
	}
}

// TestPreflightTransportAuthoritiesMatchClients checks that the external transport admits only
// the destinations of planes that get a client, through every bicep-de alias, so a port declared
// only by an ambiguous plane, another plane type, a plane name no path matches or an endpoint the
// client rejects is refused without being sent, while a port shared with a usable plane is kept.
func TestPreflightTransportAuthoritiesMatchClients(t *testing.T) {
	t.Parallel()
	config := &Config{Authorization: authz.Options{
		Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal,
		Namespace: "radius-test", TokenDirectory: t.TempDir(),
	}}
	config.Routing.AuthenticateDeploymentEngine = true
	for _, receiver := range append(authenticatedDownstreams, "bicep-de") {
		require.NoError(t, os.Mkdir(filepath.Join(config.Authorization.TokenDirectory, receiver), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(config.Authorization.TokenDirectory, receiver, mtls.TokenFile), []byte("test-token"), 0o600))
	}
	plane := func(id, endpoint string) Plane {
		return Plane{ID: id, Properties: PlaneProperties{ResourceProviders: map[string]string{"Microsoft.Resources": endpoint}}}
	}
	sendable := preflightSendable
	staging := plane("/planes/radius/staging", "http://bicep-de.radius-test.svc:6443")
	refused := []Plane{
		plane("/planes/aws/aws", "http://bicep-de.radius-test.svc:5443"),
		plane("/planes/radius/bad name", "http://bicep-de.radius-test.svc:5444"),
		plane("/planes/radius/query", "http://bicep-de.radius-test.svc:5445?api-version=2020-10-01"),
	}
	for name, duplicates := range map[string][]Plane{
		"distinct ports": {plane("/planes/radius/Local", "http://bicep-de.radius-test.svc:7443"), plane("/planes/radius/LOCAL", "http://bicep-de.radius-test.svc:8443")},
		"shared port":    {plane("/planes/radius/Local", "http://bicep-de.radius-test.svc:6443"), plane("/planes/radius/LOCAL", "http://bicep-de:8443")},
	} {
		for order, planes := range map[string][]Plane{
			"declared order": append(append(slices.Clone(duplicates), staging), refused...),
			"reversed order": append([]Plane{staging, duplicates[1], duplicates[0]}, refused...),
		} {
			t.Run(name+"/"+order, func(t *testing.T) {
				config := *config
				config.Initialization.Planes = planes
				transport, err := newPreflightTransport(&config)
				require.NoError(t, err)
				for _, authority := range []string{"bicep-de.radius-test.svc:6443", "bicep-de.radius-test:6443", "bicep-de:6443"} {
					require.True(t, sendable(t, transport, authority), "the usable plane's port through every alias: %s", authority)
				}
				for _, port := range []string{"7443", "8443", "5443", "5444", "5445", "9443"} {
					for _, alias := range []string{"bicep-de.radius-test.svc", "bicep-de.radius-test", "bicep-de"} {
						authority := alias + ":" + port
						require.False(t, sendable(t, transport, authority), "no client sends to %s", authority)
					}
				}

				resolver, err := newPreflightResolver(&config, preflightCatalog(t))
				require.NoError(t, err)
				require.NotNil(t, resolver)
			})
		}
	}
}

// preflightSendable reports whether transport would send to authority. A cancelled request fails
// in the underlying transport only after the destination check has passed.
func preflightSendable(t *testing.T, transport http.RoundTripper, authority string) bool {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+authority+"/preflight", strings.NewReader("{}"))
	require.NoError(t, err)
	resp, err := transport.RoundTrip(req)
	if resp != nil {
		require.NoError(t, resp.Body.Close())
	}
	require.Error(t, err)
	if strings.Contains(err.Error(), "unconfigured destination") {
		return false
	}
	require.ErrorIs(t, err, context.Canceled, authority)
	return true
}

// fixtureIdentities authenticates every request as one user and no component.
type fixtureIdentities struct{}

func (fixtureIdentities) Component(context.Context) (string, bool) { return "", false }

func (fixtureIdentities) Initiator(context.Context) (authorization.Identity, bool) {
	kind, issuer, subject := authzapi.PrincipalTypeUser, "kubernetes:local", "fixture"
	return authorization.Identity{Principal: authzapi.Principal{Type: &kind, Issuer: &issuer, Subject: &subject}}, true
}

// TestExecutionRuntimeWorkAdapterInvalidPort checks that an engine endpoint whose port no TCP
// connection can reach leaves only its plane without a client and without a transport
// destination, so work is not advertised for it and a deployment there gets the serialized
// unavailable-adapter response, without sending, instead of a retryable authorization failure.
func TestExecutionRuntimeWorkAdapterInvalidPort(t *testing.T) {
	t.Parallel()
	config := &Config{Authorization: authz.Options{
		Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal,
		Namespace: "radius-test", TokenDirectory: t.TempDir(),
	}}
	config.Routing.AuthenticateDeploymentEngine = true
	for _, receiver := range append(authenticatedDownstreams, "bicep-de") {
		require.NoError(t, os.Mkdir(filepath.Join(config.Authorization.TokenDirectory, receiver), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(config.Authorization.TokenDirectory, receiver, mtls.TokenFile), []byte("test-token"), 0o600))
	}
	plane := func(name, endpoint string) Plane {
		return Plane{ID: "/planes/radius/" + name, Properties: PlaneProperties{ResourceProviders: map[string]string{"Microsoft.Resources": endpoint}}}
	}
	workMissing := func(t *testing.T, config *Config) bool {
		r, err := NewExecutionRuntime(config, nil, nil, nil, ControllerSource{})
		require.NoError(t, err)
		var missing *execution.MissingAdaptersError
		require.ErrorAs(t, r.Missing(execution.APIIssueNested), &missing)
		return slices.Contains(missing.Missing, execution.AdapterWork)
	}
	const deployment = "/resourcegroups/rg/providers/Microsoft.Resources/deployments/d?api-version=2020-10-01"
	const body = `{"properties":{"mode":"Incremental","template":{}}}`

	for _, port := range []string{"66443", "65536", "0"} {
		bad := plane("local", "http://bicep-de.radius-test.svc:"+port)
		t.Run(port+"/only", func(t *testing.T) {
			config := *config
			config.Initialization.Planes = []Plane{bad}
			require.True(t, workMissing(t, &config))
			resolver, err := newPreflightResolver(&config, preflightCatalog(t))
			require.NoError(t, err)
			require.Nil(t, resolver)
		})
		for order, planes := range map[string][]Plane{
			"bad first":  {bad, plane("staging", "http://bicep-de.radius-test.svc:65535")},
			"good first": {plane("staging", "http://bicep-de.radius-test.svc:65535"), bad},
		} {
			t.Run(port+"/"+order, func(t *testing.T) {
				config := *config
				config.Initialization.Planes = planes
				require.False(t, workMissing(t, &config))
				resolver, err := newPreflightResolver(&config, preflightCatalog(t))
				require.NoError(t, err)
				require.NotNil(t, resolver)
				catalog, err := authorization.NewCatalog(nil)
				require.NoError(t, err)
				authority, err := execution.NewAuthority(execution.AuthorityOptions{
					Store: execution.NewStore(inmemory.NewClient(), time.Now), Catalog: catalog,
					Identities: fixtureIdentities{}, Work: resolver, Now: time.Now, ComponentMode: authz.ModeEnforce,
					Submitter: authz.Identity{Component: "bicep-de", Namespace: "radius-test"}.String(),
				})
				require.NoError(t, err)

				transport, err := newPreflightTransport(&config)
				require.NoError(t, err)
				for authority, want := range map[string]bool{"bicep-de.radius-test.svc:65535": true, "bicep-de.radius-test.svc:" + port: false} {
					ctx, cancel := context.WithCancel(t.Context())
					cancel()
					req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+authority+"/preflight", strings.NewReader("{}"))
					require.NoError(t, err)
					_, err = transport.RoundTrip(req)
					require.Error(t, err)
					require.Equal(t, want, !strings.Contains(err.Error(), "unconfigured destination"), "%s: %v", authority, err)
				}

				// The good plane's client is selected; the empty body fails before anything is sent.
				req := httptest.NewRequest(http.MethodPut, "/planes/radius/staging"+deployment, strings.NewReader("{}"))
				_, err = resolver.Expand(req.Context(), req)
				require.ErrorIs(t, err, execution.ErrMalformedDeployment)

				for _, spelling := range []string{"local", "LOCAL"} {
					req := httptest.NewRequest(http.MethodPut, "/planes/radius/"+spelling+deployment, strings.NewReader(body))
					record, err := authority.Issue(req.Context(), req)
					require.Nil(t, record)
					require.ErrorIs(t, err, execution.ErrAdapterUnavailable, spelling)
					w := httptest.NewRecorder()
					require.NoError(t, execution.ErrorResponse(req.Context(), err, req.Method, req.URL.Path).Apply(req.Context(), w, req))
					require.Equal(t, http.StatusServiceUnavailable, w.Code)
					require.Contains(t, w.Body.String(), execution.CodeExecutionAdapterUnavailable, spelling)
					for _, leak := range []string{"bicep-de", "invalid port", ":" + port} {
						require.NotContains(t, w.Body.String(), leak, spelling)
					}
				}
			})
		}
	}
}

func TestExecutionRuntimeWorkAdapterInternalModes(t *testing.T) {
	t.Parallel()
	certificates := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(certificates, "ca.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))

	tokens := t.TempDir()
	for _, receiver := range append(authenticatedDownstreams, "bicep-de") {
		require.NoError(t, os.Mkdir(filepath.Join(tokens, receiver), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(tokens, receiver, mtls.TokenFile), []byte("test-token"), 0o600))
	}
	for _, provider := range []authz.TLSProvider{authz.TLSProviderRadius, authz.TLSProviderExternal} {
		for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
			// Radius also accepts http and upgrades it to authenticated https.
			endpoints := []string{"http://bicep-de.radius-test.svc:6443"}
			if provider == authz.TLSProviderRadius {
				endpoints = append(endpoints, "https://bicep-de.radius-test.svc:6443")
			}
			for _, endpoint := range endpoints {
				t.Run(string(provider)+"/"+string(mode)+"/"+endpoint, func(t *testing.T) {
					config := &Config{Authorization: authz.Options{
						Mode: mode, TLSProvider: provider, Namespace: "radius-test",
						TokenDirectory: tokens, CADirectory: certificates,
					}}
					config.Routing.AuthenticateDeploymentEngine = mode != authz.ModeOff
					config.Initialization.Planes = []Plane{{ID: "/planes/radius/local", Properties: PlaneProperties{
						ResourceProviders: map[string]string{"Microsoft.Resources": endpoint},
					}}}
					db := inmemory.NewClient()
					r, err := NewExecutionRuntime(config, db, nil, nil, ControllerSource{})
					require.NoError(t, err)
					if mode == authz.ModeOff {
						require.Nil(t, r)
						return
					}
					require.NoError(t, r.Missing(execution.APIIssue), "internal work needs no user-policy runtime")
					require.NoError(t, r.Missing(execution.APICallback))
					var missing *execution.MissingAdaptersError
					require.ErrorAs(t, r.Missing(execution.APIIssueNested), &missing)
					require.NotContains(t, missing.Missing, execution.AdapterWork)
					require.Contains(t, missing.Missing, execution.AdapterWorkNested, "root preflight does not approve nested deployments")

					router := chi.NewRouter()
					r.Mount(router, "")
					req := httptest.NewRequest(http.MethodPost, execution.BasePath+"/leases/claim?api-version="+execution.APIVersion, strings.NewReader("{}"))
					req = req.WithContext(authz.WithIdentity(t.Context(), authz.Identity{Component: "bicep-de", Namespace: "radius-test"}))
					response := httptest.NewRecorder()
					router.ServeHTTP(response, req)
					require.Equal(t, http.StatusServiceUnavailable, response.Code)
					code := "ExecutionEnforcementRequired"
					if mode == authz.ModeEnforce {
						code = "AuthorizationUnavailable"
						require.Contains(t, response.Body.String(), "execution isolation readiness is unavailable")
					}
					require.Contains(t, response.Body.String(), code)
					require.NotContains(t, response.Body.String(), "ExecutionAdapterUnavailable")
					_, err = db.Get(t.Context(), model.FenceKey())
					require.ErrorIs(t, err, &database.ErrNotFound{})

					config.Routing.AuthenticateDeploymentEngine = false
					legacy, err := NewExecutionRuntime(config, db, nil, nil, ControllerSource{})
					require.NoError(t, err)
					require.ErrorAs(t, legacy.Missing(execution.APIIssue), &missing)
					require.Contains(t, missing.Missing, execution.AdapterWork, "never trust unauthenticated engine preflight")
				})
			}
		}
	}
}

// TestPreflightResolverTransportRefusesOtherHosts checks that the preflight transport sends
// nothing to a host that is not the authenticated deployment engine.
func TestPreflightResolverTransportRefusesOtherHosts(t *testing.T) {
	t.Parallel()
	received := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- struct{}{}
	}))
	t.Cleanup(server.Close)

	config := &Config{Authorization: authz.Options{
		Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal,
		Namespace: "radius-test", TokenDirectory: t.TempDir(),
	}}
	for _, receiver := range append(authenticatedDownstreams, "bicep-de") {
		require.NoError(t, os.Mkdir(filepath.Join(config.Authorization.TokenDirectory, receiver), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(config.Authorization.TokenDirectory, receiver, mtls.TokenFile), []byte("test-token"), 0o600))
	}
	transport, err := newPreflightTransport(config)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/preflight", strings.NewReader("{}"))
	require.NoError(t, err)
	resp, err := transport.RoundTrip(req)
	if resp != nil {
		require.NoError(t, resp.Body.Close())
	}
	require.Error(t, err)
	require.Empty(t, received)
}

func preflightCatalog(t *testing.T) *authorization.Catalog {
	t.Helper()
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	return catalog
}

// ExecutionRuntimeOrFallback is nil only when component authorization is off. Without a
// configured runtime it returns one that fails closed.
func TestExecutionRuntimeOrFallback(t *testing.T) {
	off := &Options{Config: &Config{Authorization: authz.Options{Mode: authz.ModeOff}}}
	require.Nil(t, ExecutionRuntimeOrFallback(off))

	configured := &Options{Config: &Config{Authorization: authz.Options{Mode: authz.ModeEnforce}}, Execution: execution.NewRuntime(execution.RuntimeOptions{})}
	require.Same(t, configured.Execution, ExecutionRuntimeOrFallback(configured))

	for _, mode := range []authz.Mode{authz.ModeDryRun, authz.ModeEnforce} {
		fallback := ExecutionRuntimeOrFallback(&Options{Config: &Config{Authorization: authz.Options{Mode: mode, Namespace: "radius-test"}}})
		require.NotNil(t, fallback)
		require.Equal(t, mode, fallback.Mode())
		require.Error(t, fallback.Missing(execution.APIAWSPlane))
		ctx := authz.WithIdentity(t.Context(), authz.Identity{Component: "bicep-de", Namespace: "radius-test"})
		req := httptest.NewRequest(http.MethodPut, "/planes/aws/aws/accounts/123456789012/regions/us-east-1/providers/AWS.S3/Bucket/b1", strings.NewReader("{}")).WithContext(ctx)
		bound, response := fallback.BindAWSPlaneRequest(req, "")
		if mode == authz.ModeEnforce {
			require.Nil(t, bound)
			require.NotNil(t, response)
			w := httptest.NewRecorder()
			require.NoError(t, response.Apply(ctx, w, req))
			require.Equal(t, http.StatusForbidden, w.Code)
			require.Contains(t, w.Body.String(), "ExecutionRecordNotActive")
		} else {
			require.Nil(t, response)
			require.Same(t, req, bound)
		}
	}
}

func TestLoadExecutionSlotKey(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	valid := filepath.Join(dir, "valid")
	require.NoError(t, os.WriteFile(valid, []byte(strings.Repeat("k", execution.MinSlotKeyBytes)), 0o600))
	short := filepath.Join(dir, "short")
	require.NoError(t, os.WriteFile(short, []byte("secret-short-key"), 0o600))

	key, err := LoadExecutionSlotKey(valid)
	require.NoError(t, err)
	require.Len(t, key, execution.MinSlotKeyBytes)

	_, err = LoadExecutionSlotKey(short)
	require.ErrorContains(t, err, ExecutionSlotKeySecretName)
	require.NotContains(t, err.Error(), "secret-short-key", "errors never name the key")

	_, err = LoadExecutionSlotKey(filepath.Join(dir, "missing"))
	require.ErrorContains(t, err, ExecutionSlotKeySecretName)
}

type acceptSources struct{}

func (acceptSources) VerifySource(context.Context, model.Provenance) error { return nil }

func (acceptSources) VerifyCreationSource(context.Context, model.Provenance) error { return nil }

// Controller source records' namespace principals resolve beside the
// installation's Kubernetes service accounts, whose checks are unchanged, and
// only when a controller is configured.
func TestExecutionSubjects(t *testing.T) {
	t.Parallel()
	principal := func(issuer, subject string) authzapi.Principal {
		typ := authzapi.PrincipalTypeWorkload
		return authzapi.Principal{Type: &typ, Issuer: &issuer, Subject: &subject}
	}
	namespace := principal("radius-controller", "team-a")
	account := principal("kubernetes:cluster-a", "system:serviceaccount:apps:deployer")
	withIssuer := &Config{KubernetesCallerAuthentication: &authorization.KubernetesRequestHeaderOptions{KubernetesIssuer: "kubernetes:cluster-a"}}
	for name, tt := range map[string]struct {
		config     *Config
		controller bool
		resolves   []authzapi.Principal
		rejects    []authzapi.Principal
	}{
		"kubernetes only": {config: withIssuer, resolves: []authzapi.Principal{account}, rejects: []authzapi.Principal{namespace}},
		"kubernetes and controller": {config: withIssuer, controller: true, resolves: []authzapi.Principal{account, namespace},
			rejects: []authzapi.Principal{principal("kubernetes:other", "system:serviceaccount:apps:deployer"), principal("radius-controller", "Not A Namespace")}},
		"controller only": {config: &Config{}, controller: true, resolves: []authzapi.Principal{namespace}, rejects: []authzapi.Principal{account}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			subjects, err := executionSubjects(tt.config, tt.controller)
			require.NoError(t, err)
			for _, p := range tt.resolves {
				identity, err := subjects.Resolve(t.Context(), p)
				require.NoError(t, err, *p.Subject)
				require.Equal(t, p, identity.Principal)
			}
			for _, p := range tt.rejects {
				_, err := subjects.Resolve(t.Context(), p)
				require.Error(t, err, *p.Subject)
			}
		})
	}
	subjects, err := executionSubjects(&Config{}, false)
	require.NoError(t, err)
	require.Nil(t, subjects, "without an issuer or a controller no principal resolves")

	invalid := &Config{Authorization: authz.Options{Mode: authz.ModeEnforce, Namespace: "radius-system"},
		KubernetesCallerAuthentication: &authorization.KubernetesRequestHeaderOptions{KubernetesIssuer: "oidc:cluster-a"}}
	_, err = NewExecutionRuntime(invalid, nil, nil, nil, ControllerSource{})
	require.ErrorContains(t, err, "create execution subject resolver")
}

// The user-policy overlay is either the configured runtime or an untyped nil,
// which the execution checks treat as no overlay.
func TestUserPolicy(t *testing.T) {
	t.Parallel()
	require.Nil(t, userPolicy(nil))
	policy := &authorization.PolicyRuntime{}
	require.Same(t, policy, userPolicy(policy))
}

func TestControllerSources(t *testing.T) {
	t.Parallel()
	config := &Config{Authorization: authz.Options{Mode: authz.ModeEnforce, Namespace: "radius-test"}}

	sources, err := controllerSources(config, ControllerSource{})
	require.NoError(t, err)
	require.Nil(t, sources, "an unconfigured controller leaves source records disabled")

	verifier := acceptSources{}
	sources, err = controllerSources(config, ControllerSource{ClusterID: "cluster-a", Verifier: verifier})
	require.NoError(t, err)
	require.Equal(t, &execution.ControllerSources{
		Component: "controller.radius-test.svc", ClusterID: "cluster-a", Verifier: verifier,
	}, sources)

	for name, source := range map[string]ControllerSource{
		"cluster ID only": {ClusterID: "cluster-a"},
		"verifier only":   {Verifier: verifier},
	} {
		_, err := controllerSources(config, source)
		require.Error(t, err, name)
	}

	// The runtime validates the sources it installs, so an unusable
	// configuration stops startup instead of failing every request.
	r, err := NewExecutionRuntime(config, nil, nil, nil, ControllerSource{ClusterID: "cluster-a", Verifier: verifier})
	require.NoError(t, err)
	require.NotNil(t, r)
	for name, source := range map[string]ControllerSource{
		"partial":            {Verifier: verifier},
		"invalid cluster ID": {ClusterID: "Not A Cluster!", Verifier: verifier},
	} {
		_, err := NewExecutionRuntime(config, nil, nil, nil, source)
		require.Error(t, err, name)
	}
}
