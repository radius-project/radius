// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package providers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
)

type kubernetesBroker struct {
	grants   []credentialbroker.Grant
	endpoint credentialbroker.KubernetesEndpoint
	err      error
}

func (b *kubernetesBroker) KubernetesToken(_ context.Context, grant credentialbroker.Grant) (*credentialbroker.KubernetesToken, error) {
	b.grants = append(b.grants, grant)
	if b.err != nil {
		return nil, b.err
	}
	return &credentialbroker.KubernetesToken{
		Token: "brokered-kube-token", ExpirationTimestamp: time.Now().Add(time.Hour),
		Endpoint: b.endpoint, Namespace: "app-ns", ServiceAccount: "system:serviceaccount:radius-system:radius-recipe",
	}, nil
}

const testCA = "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"

func notInCluster() (*rest.Config, error) { return nil, rest.ErrNotInCluster }

func TestBrokeredKubernetesProviderUsesOperationToken(t *testing.T) {
	op := providerOperation()
	ctx := dataaccess.WithOperation(t.Context(), op)
	want := credentialbroker.NewGrant(op.Envelope, op.Attempt, op.Work)

	t.Run("remote target endpoint", func(t *testing.T) {
		// The mounted target kubeconfig is never read in enforce.
		t.Setenv("RADIUS_TARGET_KUBECONFIG", filepath.Join(t.TempDir(), "kubeconfig"))
		broker := &kubernetesBroker{endpoint: credentialbroker.KubernetesEndpoint{
			Server: "https://target.example:6443", CertificateAuthorityData: []byte(testCA), TLSServerName: "kubernetes.default",
		}}
		config, err := (&brokeredKubernetesProvider{mode: authz.ModeEnforce, broker: broker, inCluster: notInCluster}).BuildConfig(ctx, &recipes.Configuration{})
		require.NoError(t, err)
		require.Equal(t, map[string]any{
			kubernetesHostParam:          "https://target.example:6443",
			kubernetesTokenParam:         "brokered-kube-token",
			kubernetesCAParam:            testCA,
			kubernetesTLSServerNameParam: "kubernetes.default",
		}, config)
		require.Equal(t, []credentialbroker.Grant{want}, broker.grants)
	})

	t.Run("in-cluster endpoint from CA file", func(t *testing.T) {
		caFile := filepath.Join(t.TempDir(), "ca.crt")
		require.NoError(t, os.WriteFile(caFile, []byte(testCA), 0o600))
		inCluster := func() (*rest.Config, error) {
			return &rest.Config{Host: "https://10.0.0.1:443", BearerToken: "dynamic-rp-own-token",
				TLSClientConfig: rest.TLSClientConfig{CAFile: caFile}}, nil
		}
		broker := &kubernetesBroker{}
		config, err := (&brokeredKubernetesProvider{mode: authz.ModeEnforce, broker: broker, inCluster: inCluster}).BuildConfig(ctx, &recipes.Configuration{})
		require.NoError(t, err)
		require.Equal(t, map[string]any{
			kubernetesHostParam:  "https://10.0.0.1:443",
			kubernetesTokenParam: "brokered-kube-token",
			kubernetesCAParam:    testCA,
		}, config)
	})
}

func TestBrokeredKubernetesProviderFailsClosed(t *testing.T) {
	op := providerOperation()
	for name, tc := range map[string]struct {
		held      bool
		broker    *kubernetesBroker
		inCluster func() (*rest.Config, error)
		calls     int
	}{
		"no operation":          {broker: &kubernetesBroker{}},
		"no broker":             {held: true},
		"broker refuses":        {held: true, broker: &kubernetesBroker{err: errors.New("denied")}, calls: 1},
		"in-cluster missing":    {held: true, broker: &kubernetesBroker{}, inCluster: notInCluster, calls: 1},
		"endpoint not https":    {held: true, broker: &kubernetesBroker{endpoint: credentialbroker.KubernetesEndpoint{Server: "http://target.example"}}, calls: 1},
		"in-cluster CA missing": {held: true, broker: &kubernetesBroker{}, inCluster: func() (*rest.Config, error) { return &rest.Config{Host: "https://10.0.0.1"}, nil }, calls: 1},
	} {
		t.Run(name, func(t *testing.T) {
			var issuer credentialbroker.KubernetesTokenIssuer
			if tc.broker != nil {
				issuer = tc.broker
			}
			ctx := t.Context()
			if tc.held {
				ctx = dataaccess.WithOperation(ctx, op)
			}
			inCluster := tc.inCluster
			if inCluster == nil {
				inCluster = notInCluster
			}
			config, err := (&brokeredKubernetesProvider{mode: authz.ModeEnforce, broker: issuer, inCluster: inCluster}).BuildConfig(ctx, &recipes.Configuration{})
			require.Error(t, err)
			require.Nil(t, config)
			if tc.broker != nil {
				require.Len(t, tc.broker.grants, tc.calls)
			}
		})
	}
}
