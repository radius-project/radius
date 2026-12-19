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

package authclient

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/containers/azcontainerregistry"
	"github.com/stretchr/testify/require"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/retry"
)

func TestAzureWorkloadIdentityRejectsUntrustedRegistry(t *testing.T) {
	t.Parallel()
	for _, path := range []string{
		"attacker.example/recipe:v1",
		"myreg.azurecr.io.attacker.example/recipe:v1",
		"myreg.privatelink.azurecr.io/recipe:v1",
		"myreg.azurecr.cn/recipe:v1",
		"myreg.azurecr.us/recipe:v1",
		"myreg.azurecr.io:443/recipe:v1",
		"localhost:5000/recipe:v1",
		"169.254.169.254/recipe:v1",
		"bad-name.azurecr.io/recipe:v1",
	} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			// No identity setup is present. Validation must fail before reading
			// a projected token or making an Entra request.
			wi := &azureWorkloadIdentity{}
			_, err := wi.GetAuthClient(t.Context(), path)
			require.ErrorContains(t, err, "ACR")
			transport := &recordingTransport{}
			_, err = wi.exchangeForACRClient(t.Context(), path, "must-not-leak",
				&azcontainerregistry.AuthenticationClientOptions{ClientOptions: azcore.ClientOptions{Transport: transport}})
			require.Error(t, err)
			require.Empty(t, transport.requests)
		})
	}
}

func TestACRTransportCredentialIsolation(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		url    string
		method string
		header http.Header
		body   string
		deny   bool
	}{
		{name: "registry exchange", url: "https://myreg.azurecr.io/oauth2/exchange", method: "POST", body: "access_token=secret"},
		{name: "registry bearer", url: "https://myreg.azurecr.io/v2/repo", header: http.Header{"Authorization": {"Bearer secret"}}},
		{name: "CDN blob", url: "https://blob.example/layer?sig=blob-signature", header: http.Header{"Range": {"bytes=0-100"}}},
		{name: "HTTP downgrade", url: "http://myreg.azurecr.io/v2", deny: true},
		{name: "external token service", url: "https://attacker.example/token", method: "POST", body: "refresh_token=secret", deny: true},
		{name: "external bearer", url: "https://attacker.example/blob", header: http.Header{"Authorization": {"Bearer secret"}}, deny: true},
		{name: "subdomain bearer", url: "https://sub.myreg.azurecr.io/blob", header: http.Header{"Authorization": {"Bearer secret"}}, deny: true},
		{name: "external cookie", url: "https://blob.example/blob", header: http.Header{"Cookie": {"session=secret"}}, deny: true},
		{name: "external custom header", url: "https://blob.example/blob", header: http.Header{"X-Api-Key": {"secret"}}, deny: true},
		{name: "user information", url: "https://user:secret@myreg.azurecr.io/v2", deny: true},
		{name: "custom port", url: "https://myreg.azurecr.io:8443/v2", deny: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			transport := &acrTransport{registry: "myreg.azurecr.io", inner: acrRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: http.Header{}, Request: req}, nil
			})}
			method := tt.method
			if method == "" {
				method = http.MethodGet
			}
			var body io.Reader
			if tt.body != "" {
				body = strings.NewReader(tt.body)
			}
			req, err := http.NewRequestWithContext(t.Context(), method, tt.url, body)
			require.NoError(t, err)
			req.Header = tt.header
			response, err := transport.RoundTrip(req)
			if tt.deny {
				require.Error(t, err)
				require.Zero(t, calls)
				return
			}
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.Equal(t, 1, calls)
		})
	}
}

func TestAzureWorkloadIdentityRejectsEmptyRefreshToken(t *testing.T) {
	t.Parallel()
	for _, body := range []string{`{}`, `{"refresh_token":""}`} {
		t.Run(body, func(t *testing.T) {
			t.Parallel()
			wi := &azureWorkloadIdentity{clientID: clientID, tenantID: tenantID}
			transport := &recordingTransport{contentType: "application/json", body: body}
			_, err := wi.exchangeForACRClient(t.Context(), "myreg.azurecr.io/recipe:v1", "aad-token",
				&azcontainerregistry.AuthenticationClientOptions{ClientOptions: azcore.ClientOptions{Transport: transport}})
			require.ErrorContains(t, err, "no refresh token")
		})
	}
}

func TestACRTokenDiscovery(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		realm     string
		wantErr   bool
		wantCalls int
	}{
		{name: "foreign token service", realm: "https://8.8.8.8/token", wantErr: true, wantCalls: 1},
		{name: "registry token service", realm: "https://myreg.azurecr.io/oauth2/token", wantCalls: 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			wi := &azureWorkloadIdentity{clientID: clientID, tenantID: tenantID}
			exchange := &recordingTransport{contentType: "application/json", body: `{"refresh_token":"must-not-leak"}`}
			client, err := wi.exchangeForACRClient(t.Context(), "myreg.azurecr.io/recipe:v1", "aad-token",
				&azcontainerregistry.AuthenticationClientOptions{ClientOptions: azcore.ClientOptions{Transport: exchange}})
			require.NoError(t, err)
			authClient := client.(*auth.Client)
			guard := authClient.Client.Transport.(*retry.Transport).Base.(*acrTransport)
			calls := 0
			guard.inner = acrRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				require.Equal(t, "myreg.azurecr.io", req.URL.Host)
				response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: req}
				switch calls {
				case 1:
					require.Empty(t, req.Header.Get("Authorization"))
					response.StatusCode = http.StatusUnauthorized
					response.Header.Set("Www-Authenticate", fmt.Sprintf(`Bearer realm=%q,service="myreg.azurecr.io"`, tt.realm))
				case 2:
					require.Equal(t, http.MethodPost, req.Method)
					require.NoError(t, req.ParseForm())
					require.Equal(t, "must-not-leak", req.PostForm.Get("refresh_token"))
					response.Body = io.NopCloser(strings.NewReader(`{"access_token":"registry-access-token"}`))
				case 3:
					require.Equal(t, "Bearer registry-access-token", req.Header.Get("Authorization"))
				default:
					t.Fatal("unexpected request")
				}
				return response, nil
			})
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://myreg.azurecr.io/v2/recipe/manifests/v1", nil)
			require.NoError(t, err)
			response, err := client.Do(req)
			if response != nil {
				require.NoError(t, response.Body.Close())
			}
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.wantCalls, calls)
		})
	}
}

func TestACRRedirectPolicy(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		method   string
		target   string
		status   int
		wantErr  bool
		wantCall int
	}{
		{name: "exchange 307", method: "POST", target: "https://attacker.example/exchange", status: 307, wantErr: true, wantCall: 1},
		{name: "exchange 302", method: "POST", target: "https://attacker.example/exchange", status: 302, wantErr: true, wantCall: 1},
		{name: "blob CDN", method: "GET", target: "https://blob.example/layer", status: 307, wantCall: 2},
		{name: "blob downgrade", method: "GET", target: "http://myreg.azurecr.io/layer", status: 302, wantErr: true, wantCall: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := newACRHTTPClient("myreg.azurecr.io")
			calls := 0
			client.Transport.(*acrTransport).inner = acrRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				require.Empty(t, req.Header.Get("Referer"))
				response := &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: http.Header{}, Request: req}
				if calls == 1 {
					response.StatusCode = tt.status
					response.Header.Set("Location", tt.target)
				}
				return response, nil
			})
			req, err := http.NewRequestWithContext(t.Context(), tt.method, "https://myreg.azurecr.io/v2/repo", strings.NewReader(""))
			require.NoError(t, err)
			response, err := client.Do(req)
			if response != nil {
				require.NoError(t, response.Body.Close())
			}
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.wantCall, calls)
		})
	}
}

func TestACRDialDestinationPolicy(t *testing.T) {
	t.Parallel()
	blocked := []string{
		"168.63.129.16", "169.254.169.254", "0.0.0.0", "127.0.200.8",
		"172.16.0.99", "192.0.0.66", "192.0.2.77", "192.88.99.36",
		"192.168.0.101", "25.0.1.2", "100.64.0.123", "198.51.100.52",
		"203.0.113.189", "224.0.1.2", "240.0.1.2", "255.255.255.255",
		"::1", "fc00::", "::ffff:127.0.0.1", "::ffff:169.254.169.254",
		"64:ff9b::a9fe:a9fe", "2002:7f00:1::", "2001:db8::1",
	}
	for _, address := range blocked {
		t.Run(address, func(t *testing.T) {
			t.Parallel()
			require.False(t, acrAddressAllowed(netip.MustParseAddr(address), false))
		})
	}
	for _, address := range []string{"8.8.8.8", "2606:4700:4700::1111"} {
		require.True(t, acrAddressAllowed(netip.MustParseAddr(address), false))
	}

	for _, host := range []string{"0177.0.23.19", "2130706433", "0x7f.00331.0246.174", "localhost", "blob.example"} {
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			dial := acrDialer{
				registry: "myreg.azurecr.io",
				resolve: func(context.Context, string, string) ([]netip.Addr, error) {
					return []netip.Addr{netip.MustParseAddr("127.0.23.19")}, nil
				},
				connect: func(context.Context, string, string) (net.Conn, error) {
					t.Fatal("prohibited address reached the network dialer")
					return nil, nil
				},
			}
			_, err := dial.DialContext(t.Context(), "tcp", net.JoinHostPort(host, "443"))
			require.Error(t, err)
		})
	}
}

func TestACRDialPinsResolutionAndScopesPrivateEndpoints(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		host      string
		addresses []netip.Addr
		wantDial  string
	}{
		{name: "public", host: "blob.example", addresses: []netip.Addr{netip.MustParseAddr("8.8.8.8")}, wantDial: "8.8.8.8:443"},
		{name: "IPv6", host: "blob.example", addresses: []netip.Addr{netip.MustParseAddr("2606:4700:4700::1111")}, wantDial: "[2606:4700:4700::1111]:443"},
		{name: "private ACR", host: "myreg.azurecr.io", addresses: []netip.Addr{netip.MustParseAddr("10.1.2.3")}, wantDial: "10.1.2.3:443"},
		{name: "private CDN", host: "blob.example", addresses: []netip.Addr{netip.MustParseAddr("10.1.2.3")}},
		{name: "mixed answer", host: "blob.example", addresses: []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("127.0.0.1")}},
		{name: "metadata even on ACR", host: "myreg.azurecr.io", addresses: []netip.Addr{netip.MustParseAddr("169.254.169.254")}},
		{name: "empty answer", host: "blob.example"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lookups, connections := 0, 0
			stop := fmt.Errorf("test dial stopped")
			dial := acrDialer{
				registry: "myreg.azurecr.io",
				resolve: func(_ context.Context, network, host string) ([]netip.Addr, error) {
					lookups++
					require.Equal(t, "ip", network)
					require.Equal(t, tt.host, host)
					if lookups > 1 {
						return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
					}
					return tt.addresses, nil
				},
				connect: func(_ context.Context, network, address string) (net.Conn, error) {
					connections++
					require.Equal(t, "tcp", network)
					require.Equal(t, tt.wantDial, address)
					return nil, stop
				},
			}
			_, err := dial.DialContext(t.Context(), "tcp", net.JoinHostPort(tt.host, "443"))
			require.Error(t, err)
			require.Equal(t, 1, lookups)
			if tt.wantDial == "" {
				require.Zero(t, connections)
			} else {
				require.ErrorIs(t, err, stop)
				require.Equal(t, 1, connections)
			}
		})
	}
}

func TestACRDialRejectsRebinding(t *testing.T) {
	t.Parallel()
	connections, lookups := 0, 0
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	dial := acrDialer{
		registry: "myreg.azurecr.io",
		resolve: func(context.Context, string, string) ([]netip.Addr, error) {
			lookups++
			if lookups == 1 {
				return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		},
		connect: func(_ context.Context, _, address string) (net.Conn, error) {
			connections++
			require.Equal(t, "8.8.8.8:443", address)
			return client, nil
		},
	}
	_, err := dial.DialContext(t.Context(), "tcp", "blob.example:443")
	require.NoError(t, err)
	_, err = dial.DialContext(t.Context(), "tcp", "blob.example:443")
	require.ErrorContains(t, err, "prohibited address")
	require.Equal(t, 2, lookups)
	require.Equal(t, 1, connections)
}

type acrRoundTripFunc func(*http.Request) (*http.Response, error)

func (f acrRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
