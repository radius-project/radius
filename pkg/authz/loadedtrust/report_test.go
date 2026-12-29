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

package loadedtrust

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/authz/token"
	"github.com/stretchr/testify/require"
)

func TestDecodeReport(t *testing.T) {
	t.Parallel()
	_, cas := caFingerprints(t, newTestCA(t).pem)
	valid := validReport(t, ComponentController, cas)
	data, err := valid.Encode()
	require.NoError(t, err)
	require.NotContains(t, string(data), "BEGIN")

	decoded, err := DecodeReport(data)
	require.NoError(t, err)
	require.Equal(t, valid.Authorities[0].CASHA256, decoded.Authorities[0].CASHA256)

	mutate := func(edit func(*Report)) []byte { return encodeReport(t, cas, edit) }
	invalid := map[string][]byte{
		"unknown field":      bytes.Replace(data, []byte(`{"schemaVersion"`), []byte(`{"token":"x","schemaVersion"`), 1),
		"duplicate field":    bytes.Replace(data, []byte(`{"schemaVersion":3`), []byte(`{"schemaVersion":3,"schemaVersion":3`), 1),
		"case-variant field": bytes.Replace(data, []byte(`{"schemaVersion":3`), []byte(`{"SchemaVersion":3,"schemaVersion":3`), 1),
		"null field":         bytes.Replace(data, []byte(`"mode":"enforce"`), []byte(`"mode":null`), 1),
		"trailing data":      append(bytes.Clone(data), []byte(`{}`)...),
		"oversize":           bytes.Repeat([]byte(" "), MaxReportBytes+1),
		"schema 2":           mutate(func(r *Report) { r.SchemaVersion = 2 }),
		"mode off":           mutate(func(r *Report) { r.Mode = authz.ModeOff }),
		"nil boot":           mutate(func(r *Report) { r.BootID = "00000000-0000-0000-0000-000000000000" }),
		"uppercase pod":      mutate(func(r *Report) { r.PodUID = strings.ToUpper(testPodUID) }),
		"zero sequence":      mutate(func(r *Report) { r.Sequence = 0 }),
		"unknown component":  mutate(func(r *Report) { r.Component = "worker" }),
		"uppercase CA":       mutate(func(r *Report) { r.Authorities[0].CASHA256 = []string{strings.ToUpper(cas[0])} }),
		"unsorted CAs": mutate(func(r *Report) {
			r.Authorities[0].CASHA256 = []string{strings.Repeat("f", 64), strings.Repeat("0", 64)}
		}),
		"no generation":    mutate(func(r *Report) { r.Authorities[0].Generation = 0 }),
		"two authorities":  mutate(func(r *Report) { r.Authorities = append(r.Authorities, r.Authorities[0]) }),
		"external with CA": mutate(func(r *Report) { r.Provider = authz.TLSProviderExternal }),
		"non-SPIFFE receiver": mutate(func(r *Report) {
			r.Authorities[0].Receivers = []string{"https://ucp"}
		}),
	}
	for name, input := range invalid {
		_, err := DecodeReport(input)
		require.Error(t, err, name)
	}

	external := validReport(t, ComponentController, cas)
	external.Provider = authz.TLSProviderExternal
	external.Authorities = []Authority{{Name: AuthorityInternalComponent}}
	_, err = external.Encode()
	require.NoError(t, err)
}

func TestStore(t *testing.T) {
	t.Parallel()
	_, cas := caFingerprints(t, newTestCA(t).pem)
	now := time.Now().UTC()
	store := NewStore(func() time.Time { return now })
	report := validReport(t, ComponentController, cas)

	require.NoError(t, store.Put(report, "leaf"))
	require.ErrorIs(t, store.Put(report, "leaf"), errStaleReport)
	report.Sequence = 2
	require.NoError(t, store.Put(report, "leaf"))
	require.Len(t, store.Since(now), 1)
	require.Empty(t, store.Since(now.Add(time.Second)), "reports before the epoch are not returned")

	restarted := report
	restarted.BootID = "1f8d2c8e-6a7b-4b3c-8d9e-1a2b3c4d5e6f"
	restarted.Sequence = 1
	require.NoError(t, store.Put(restarted, "leaf"))
	entries := store.Since(now)
	require.Len(t, entries, 1)
	require.Equal(t, restarted.BootID, entries[0].Report.BootID, "a new boot replaces the pod's older boots")

	now = now.Add(ReportTTL + time.Second)
	require.Empty(t, store.Since(time.Time{}), "expired reports read as missing")

	full := NewStore(func() time.Time { return now })
	for i := range MaxStoredReports + 1 {
		other := report
		other.PodUID = uuid.NewString()
		err := full.Put(other, "")
		if i < MaxStoredReports {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, errStoreFull)
		}
	}
}

func TestReceiver(t *testing.T) {
	t.Parallel()
	_, cas := caFingerprints(t, newTestCA(t).pem)
	options := authz.Options{Namespace: testNamespace, TLSProvider: authz.TLSProviderRadius}
	served := mtls.LoadedTrustCaller{Pod: token.PodBinding{Name: "controller-0", UID: testPodUID},
		Served: mtls.ServedConnection{LeafSHA256: "leaf", RootSHA256: cas}}

	post := func(t *testing.T, store *Store, options authz.Options, identity *authz.Identity, caller *mtls.LoadedTrustCaller, method string, body []byte) int {
		t.Helper()
		request := httptest.NewRequest(method, mtls.LoadedTrustReportPath, bytes.NewReader(body))
		if identity != nil {
			request = request.WithContext(authz.WithIdentity(request.Context(), *identity))
		}
		if caller != nil {
			request = request.WithContext(mtls.WithLoadedTrustCaller(request.Context(), *caller))
		}
		recorder := httptest.NewRecorder()
		NewReceiver(store, options).ServeHTTP(recorder, request)
		return recorder.Code
	}
	encode := func(edit func(*Report)) []byte { return encodeReport(t, cas, edit) }
	controller := &authz.Identity{Component: ComponentController, Namespace: testNamespace}
	valid := encode(func(*Report) {})

	t.Run("accepts a bound report and records the served leaf", func(t *testing.T) {
		store := NewStore(nil)
		require.Equal(t, http.StatusNoContent, post(t, store, options, controller, &served, http.MethodPost, valid))
		entries := store.Since(time.Time{})
		require.Len(t, entries, 1)
		require.Equal(t, "leaf", entries[0].ServingLeafSHA256)
		require.Equal(t, http.StatusConflict, post(t, store, options, controller, &served, http.MethodPost, valid))
	})

	cases := map[string]struct {
		identity *authz.Identity
		caller   *mtls.LoadedTrustCaller
		method   string
		body     []byte
		status   int
	}{
		"no pod-bound caller":      {controller, nil, http.MethodPost, valid, http.StatusUnauthorized},
		"no identity":              {nil, &served, http.MethodPost, valid, http.StatusUnauthorized},
		"ucp may not report":       {&authz.Identity{Component: ComponentUCP, Namespace: testNamespace}, &served, http.MethodPost, valid, http.StatusForbidden},
		"GET":                      {controller, &served, http.MethodGet, nil, http.StatusMethodNotAllowed},
		"oversize":                 {controller, &served, http.MethodPost, bytes.Repeat([]byte("x"), MaxReportBytes+1), http.StatusRequestEntityTooLarge},
		"component mismatch":       {&authz.Identity{Component: ComponentDynamicRP, Namespace: testNamespace}, &served, http.MethodPost, valid, http.StatusBadRequest},
		"pod mismatch":             {controller, &mtls.LoadedTrustCaller{Pod: token.PodBinding{UID: "2c1f5b0e-2a4b-4d1e-9f3a-0b7e5c2d8a11"}, Served: served.Served}, http.MethodPost, valid, http.StatusBadRequest},
		"served root not reported": {controller, &mtls.LoadedTrustCaller{Pod: served.Pod, Served: mtls.ServedConnection{RootSHA256: []string{strings.Repeat("0", 64)}}}, http.MethodPost, valid, http.StatusBadRequest},
		"no TLS state":             {controller, &mtls.LoadedTrustCaller{Pod: served.Pod}, http.MethodPost, valid, http.StatusBadRequest},
		"wrong receivers": {controller, &served, http.MethodPost, encode(func(r *Report) {
			r.Authorities[0].Receivers = []string{"spiffe://radius.internal/ns/radius-system/sa/dynamic-rp"}
		}), http.StatusBadRequest},
		"external report to radius UCP": {controller, &served, http.MethodPost, encode(func(r *Report) {
			r.Provider = authz.TLSProviderExternal
			r.Authorities = []Authority{{Name: AuthorityInternalComponent}}
		}), http.StatusBadRequest},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			store := NewStore(nil)
			require.Equal(t, tc.status, post(t, store, options, tc.identity, tc.caller, tc.method, tc.body))
			require.Empty(t, store.Since(time.Time{}))
		})
	}

	t.Run("external provider needs no Radius TLS state", func(t *testing.T) {
		store := NewStore(nil)
		external := authz.Options{Namespace: testNamespace, TLSProvider: authz.TLSProviderExternal}
		body := encode(func(r *Report) {
			r.Provider = authz.TLSProviderExternal
			r.Authorities = []Authority{{Name: AuthorityInternalComponent}}
		})
		require.Equal(t, http.StatusNoContent, post(t, store, external, controller, &mtls.LoadedTrustCaller{Pod: served.Pod}, http.MethodPost, body))
	})
}
