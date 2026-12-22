/*
Copyright 2023 The Radius Authors.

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

package api

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/loadedtrust"
	"github.com/radius-project/radius/pkg/authz/mtls"
)

func TestLoadedTrustOffCreatesNothing(t *testing.T) {
	service, handler := executionService(t, authz.ModeOff, false)
	require.Nil(t, service.loadedTrust)
	require.Nil(t, service.aggregationRecorder)
	// Off starts no observer even with a serving source.
	require.NoError(t, service.startLoadedTrustObserver(t.Context(), nil))

	internal := service.internalServer(&http.Server{Handler: handler})
	recorder := httptest.NewRecorder()
	internal.Handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, mtls.LoadedTrustReportPath, strings.NewReader("{}")))
	require.NotEqual(t, http.StatusNoContent, recorder.Code)
	require.NotContains(t, recorder.Body.String(), "pod-bound internal identity required")
}

func TestLoadedTrustReportRouteOnlyOnInternalListener(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			service, handler := executionService(t, mode, false)
			require.NotNil(t, service.loadedTrust)
			require.NotNil(t, service.aggregationRecorder)
			internal := service.internalServer(&http.Server{Handler: handler})

			// The internal listener routes reports to the receiver, which requires a pod-bound caller.
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, mtls.LoadedTrustReportPath, strings.NewReader("{}"))
			internal.Handler.ServeHTTP(recorder, request.WithContext(component(t.Context(), "dynamic-rp")))
			require.Equal(t, http.StatusUnauthorized, recorder.Code, recorder.Body.String())
			require.Contains(t, recorder.Body.String(), "pod-bound internal identity required")
			require.Equal(t, "no-store", recorder.Header().Get("Cache-Control"))

			// The aggregation listener never mounts the receiver.
			recorder = httptest.NewRecorder()
			request = httptest.NewRequest(http.MethodPost, mtls.LoadedTrustReportPath, strings.NewReader("{}"))
			handler.ServeHTTP(recorder, request.WithContext(component(t.Context(), "dynamic-rp")))
			require.NotEqual(t, http.StatusNoContent, recorder.Code)
			require.NotContains(t, recorder.Body.String(), "pod-bound internal identity required")
		})
	}
}

func TestLoadedTrustObserverStartsOnLoopback(t *testing.T) {
	dir := t.TempDir()
	leaf := writeServingCert(t, dir)
	service, _ := executionService(t, authz.ModeEnforce, false)
	service.options.Config.Authorization.CertificateDirectory = dir
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	service.observerAddress = listener.Addr().String()
	require.NoError(t, listener.Close())
	source, err := mtls.NewCertificateSource(dir)
	require.NoError(t, err)

	t.Setenv(mtls.PodUIDEnv, "")
	require.ErrorContains(t, service.startLoadedTrustObserver(t.Context(), source), mtls.PodUIDEnv)

	t.Setenv(mtls.PodUIDEnv, uuid.NewString())
	require.NoError(t, service.startLoadedTrustObserver(t.Context(), source))

	// writeServingCert does not return its CA, so the client pins the serving leaf instead.
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS12, InsecureSkipVerify: true, //nolint:gosec // the leaf is pinned below
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 || !bytes.Equal(raw[0], leaf.Raw) {
				return errors.New("unexpected observer serving certificate")
			}
			return nil
		},
	}}}
	require.Eventually(t, func() bool {
		response, err := client.Post("https://"+service.observerAddress+loadedtrust.EpochsPath+"?challenge="+uuid.NewString(), "", nil)
		if err != nil {
			return false
		}
		defer response.Body.Close()
		return response.StatusCode == http.StatusCreated
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(loadedtrust.ObserverPort)), NewService(service.options).observerAddress)
}
