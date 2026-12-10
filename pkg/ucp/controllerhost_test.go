// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package ucp

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/stretchr/testify/require"
	kube_rest "k8s.io/client-go/rest"
)

func TestNewControllerHost(t *testing.T) {
	enforce := authz.Options{Mode: authz.ModeEnforce, Namespace: "radius-system"}
	errUnreadable := errors.New("in-cluster config unreadable")
	for name, test := range map[string]struct {
		authorization authz.Options
		restConfig    *kube_rest.Config
		loadErr       error
		want          bool
	}{
		"off":     {authorization: authz.Options{Mode: authz.ModeOff, Namespace: "radius-system"}},
		"default": {authorization: authz.Options{Namespace: "radius-system"}},
		"dry run": {authorization: authz.Options{Mode: authz.ModeDryRun, Namespace: "radius-system"}, want: true},
		"enforce": {authorization: authz.Options{Mode: authz.ModeEnforce, Namespace: "radius-system",
			NamespaceMappings: authz.NamespaceMappings{"team-a": {Revision: 1, ResourceGroups: []string{"/planes/radius/local/resourceGroups/dev"}}}}, want: true},
		"invalid mapping fails closed": {authorization: authz.Options{Mode: authz.ModeEnforce, Namespace: "radius-system",
			NamespaceMappings: authz.NamespaceMappings{"radius-system": {Revision: 1, ResourceGroups: []string{"/planes/radius/local/resourceGroups/dev"}}}}},
		"unreadable in-cluster config fails closed": {authorization: enforce, loadErr: errUnreadable},
		"invalid client config fails closed": {authorization: enforce,
			restConfig: &kube_rest.Config{Host: "https://127.0.0.1:1", TLSClientConfig: kube_rest.TLSClientConfig{CAData: []byte("not a certificate")}}},
	} {
		t.Run(name, func(t *testing.T) {
			restConfig := test.restConfig
			if restConfig == nil {
				restConfig = &kube_rest.Config{Host: "https://127.0.0.1:1"}
			}
			loads := 0
			load := func() (*kube_rest.Config, error) { loads++; return restConfig, test.loadErr }
			host := newControllerHost(t.Context(), &Config{Authorization: test.authorization}, inmemory.NewClient(), load)
			require.Equal(t, test.want, host != nil)
			_, err := host.Authority()
			require.ErrorIs(t, err, execution.ErrControllerAuthorityUnavailable, "no authority before publication")
			if test.want {
				require.Equal(t, controllerReadTimeout, restConfig.Timeout, "live reads are bounded")
			}
			if test.authorization.EffectiveMode() == authz.ModeOff {
				require.Zero(t, loads, "Off reads no cluster config")
			}
		})
	}
}

// Outside a pod, the local kubeconfig may name an unrelated cluster, so its
// namespace UIDs must never revoke stored work.
func TestControllerHostIgnoresLocalKubeconfig(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	kubeconfig := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
current-context: unrelated
contexts: [{name: unrelated, context: {cluster: unrelated, user: unrelated}}]
clusters: [{name: unrelated, cluster: {server: `+server.URL+`}}]
users: [{name: unrelated, user: {token: unrelated}}]
`), 0o600))
	t.Setenv("KUBECONFIG", kubeconfig)
	t.Setenv("KUBERNETES_SERVICE_HOST", "")

	db := inmemory.NewClient()
	host := newControllerHost(t.Context(), &Config{Authorization: authz.Options{Mode: authz.ModeEnforce, Namespace: "radius-system",
		NamespaceMappings: authz.NamespaceMappings{"team-a": {Revision: 1, ResourceGroups: []string{"/planes/radius/local/resourceGroups/dev"}}}}},
		db, controlPlaneRESTConfig)
	require.Nil(t, host, "an out-of-cluster UCP has no controller authority")
	require.Zero(t, requests.Load())
	store := execution.NewStore(db, time.Now)
	generation, err := store.PolicyGeneration(t.Context())
	require.NoError(t, err)
	require.Zero(t, generation)
	_, _, err = store.ReadControllerMappingState(t.Context())
	require.Error(t, err, "the store is untouched")
}
