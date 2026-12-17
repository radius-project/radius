// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package clusteraccess

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
)

type fakeKubernetesIssuer struct {
	grants   []credentialbroker.Grant
	endpoint credentialbroker.KubernetesEndpoint
	err      error
}

func (f *fakeKubernetesIssuer) KubernetesToken(_ context.Context, grant credentialbroker.Grant) (*credentialbroker.KubernetesToken, error) {
	f.grants = append(f.grants, grant)
	if f.err != nil {
		return nil, f.err
	}
	return &credentialbroker.KubernetesToken{Token: "brokered-token", ExpirationTimestamp: time.Now().Add(time.Hour), Endpoint: f.endpoint}, nil
}

func heldOperation(ctx context.Context) (context.Context, credentialbroker.Grant) {
	op := dataaccess.Operation{
		Envelope: execution.Envelope{RecordID: "record", OperationID: "operation"},
		Attempt:  execution.Attempt{ID: "attempt", Generation: 1},
		Work:     execution.RoutedWork{ResourceID: "/planes/radius/local/resourceGroups/rg/providers/Applications.Core/extenders/e", Action: "write"},
	}
	return dataaccess.WithOperation(ctx, op), credentialbroker.NewGrant(op.Envelope, op.Attempt, op.Work)
}

func TestNewResolverForMode(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		r, err := NewResolverForMode(mode, nil)
		require.NoError(t, err, mode)
		require.IsType(t, &resolver{}, r, mode)
	}
	_, err := NewResolverForMode(authz.ModeEnforce, nil)
	require.Error(t, err)
}

func TestBrokeredResolverUsesOperationToken(t *testing.T) {
	// The mounted target kubeconfig is never read in enforce.
	t.Setenv(TargetKubeconfigEnvVar, filepath.Join(t.TempDir(), "kubeconfig"))

	var authorization string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	issuer := &fakeKubernetesIssuer{endpoint: credentialbroker.KubernetesEndpoint{Server: server.URL}}
	r := &brokeredResolver{mode: authz.ModeEnforce, issuer: issuer, inCluster: func() (*rest.Config, error) { return nil, rest.ErrNotInCluster }}
	ctx, grant := heldOperation(t.Context())

	config, err := r.Resolve(ctx, &recipes.Configuration{})
	require.NoError(t, err)
	require.Equal(t, server.URL, config.Host)
	require.Empty(t, config.BearerToken)
	require.Empty(t, config.TLSClientConfig.CertFile)

	config.TLSClientConfig.Insecure, config.TLSClientConfig.CAData = true, nil
	client, err := rest.HTTPClientFor(config)
	require.NoError(t, err)
	resp, err := client.Get(server.URL)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, "Bearer brokered-token", authorization)
	require.Equal(t, []credentialbroker.Grant{grant}, issuer.grants)
}

func TestBrokeredResolverFailsClosed(t *testing.T) {
	notInCluster := func() (*rest.Config, error) { return nil, rest.ErrNotInCluster }
	for name, tc := range map[string]struct {
		held   bool
		issuer *fakeKubernetesIssuer
	}{
		"no operation":       {issuer: &fakeKubernetesIssuer{endpoint: credentialbroker.KubernetesEndpoint{Server: "https://target.example"}}},
		"broker refuses":     {held: true, issuer: &fakeKubernetesIssuer{err: errors.New("denied")}},
		"in-cluster missing": {held: true, issuer: &fakeKubernetesIssuer{}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			if tc.held {
				ctx, _ = heldOperation(ctx)
			}
			r := &brokeredResolver{mode: authz.ModeEnforce, issuer: tc.issuer, inCluster: notInCluster}
			config, err := r.Resolve(ctx, &recipes.Configuration{})
			require.Error(t, err)
			require.Nil(t, config)
		})
	}
}

func TestBrokeredResolverHasNoKubeconfigSource(t *testing.T) {
	ctx, _ := heldOperation(t.Context())
	r := &brokeredResolver{mode: authz.ModeEnforce, issuer: &fakeKubernetesIssuer{}}
	_, err := r.ResolveKubeconfigSource(ctx, &recipes.Configuration{})
	require.Error(t, err)
}
