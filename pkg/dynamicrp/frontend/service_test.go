// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package frontend

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/kubernetesclient/kubernetesclientprovider"
	"github.com/radius-project/radius/pkg/crypto/encryption"
	"github.com/radius-project/radius/pkg/dynamicrp"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// testOptions returns options that let initialize run without a cluster or a database server.
func testOptions(t *testing.T) *dynamicrp.Options {
	t.Helper()
	keys, err := json.Marshal(encryption.KeyStore{
		CurrentVersion: 1,
		Keys: map[string]encryption.KeyData{
			"1": {Key: base64.StdEncoding.EncodeToString(make([]byte, encryption.KeySize)), Version: 1},
		},
	})
	require.NoError(t, err)
	kube := kubernetesclientprovider.FromConfig(nil)
	kube.SetRuntimeClient(fake.NewClientBuilder().WithObjects(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: encryption.DefaultEncryptionKeySecretName, Namespace: encryption.RadiusNamespace},
		Data:       map[string][]byte{encryption.DefaultEncryptionKeySecretKey: keys},
	}).Build())
	ucp, err := sdk.NewDirectConnection("http://localhost:9000")
	require.NoError(t, err)
	config := &dynamicrp.Config{}
	config.Environment.RoleLocation = "local"
	return &dynamicrp.Options{
		Config: config, DatabaseProvider: databaseprovider.FromMemory(),
		KubernetesProvider: kube, UCP: ucp,
	}
}

func TestServiceReadHeaderTimeout(t *testing.T) {
	t.Parallel()
	service := NewService(testOptions(t))
	server, err := service.initialize(t.Context())
	require.NoError(t, err)
	listener := httptest.NewUnstartedServer(nil)
	listener.Config = server
	listener.Start()
	t.Cleanup(listener.Close)

	response, err := listener.Client().Get(listener.URL + "/not-found")
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusNotFound, response.StatusCode)

	conn, err := net.DialTimeout("tcp", listener.Listener.Addr().String(), 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(15*time.Second)))
	_, err = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: localhost\r\nX-Partial: ")
	require.NoError(t, err)
	var b [1]byte
	_, err = conn.Read(b[:])
	require.Error(t, err)
	require.False(t, os.IsTimeout(err), "the server must close before the client deadline")
}
