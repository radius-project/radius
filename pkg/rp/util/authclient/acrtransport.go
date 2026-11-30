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
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/radius-project/radius/pkg/rp/util"
)

// acrRegistry restricts the public-Azure token audience to public-Azure ACR
// login servers. The environment's registry authentication entry selects the
// identity for this exact registry; a recipe path alone does not select it.
func acrRegistry(templatePath string) (string, error) {
	registry, err := util.RegistryName(templatePath)
	if err != nil {
		return "", err
	}

	const suffix = ".azurecr.io"
	name, ok := strings.CutSuffix(registry, suffix)
	if !ok || len(name) < 5 || len(name) > 50 {
		return "", fmt.Errorf("Azure workload identity requires a public Azure ACR login server")
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
			return "", fmt.Errorf("invalid ACR login server name")
		}
	}
	return registry, nil
}

func newACRHTTPClient(registry string) *http.Client {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	dial := acrDialer{
		registry: registry,
		resolve:  net.DefaultResolver.LookupNetIP,
		connect:  dialer.DialContext,
	}
	transport := &http.Transport{
		// Do not delegate destination resolution or filtering to an environment proxy.
		DialContext:           dial.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	return &http.Client{
		Transport: &acrTransport{registry: registry, inner: transport},
		Timeout:   time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// Token exchange bodies must never be replayed to a redirect target.
			if len(via) >= 10 || via[0].Method != http.MethodGet && via[0].Method != http.MethodHead {
				return fmt.Errorf("ACR token exchange or excessive redirects are not allowed")
			}
			// A blob URL can contain a signed query. Do not copy it into Referer.
			req.Header.Del("Referer")
			return nil
		},
	}
}

type acrTransport struct {
	registry string
	inner    http.RoundTripper
}

func (t *acrTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.User != nil || req.URL.Opaque != "" ||
		req.URL.Hostname() == "" || req.URL.Port() != "" && req.URL.Port() != "443" ||
		req.Host != "" && req.Host != req.URL.Host {
		return nil, fmt.Errorf("ACR requests require an HTTPS destination without user information or a custom port")
	}

	if !strings.EqualFold(req.URL.Hostname(), t.registry) {
		// ACR blob redirects may use a CDN. Only credential-free downloads may
		// leave the configured login server, never token POSTs or auth headers.
		if req.Method != http.MethodGet && req.Method != http.MethodHead ||
			req.Body != nil && req.Body != http.NoBody {
			return nil, fmt.Errorf("ACR credentials and request bodies must remain on the configured login server")
		}
		for header := range req.Header {
			switch http.CanonicalHeaderKey(header) {
			case "Accept", "Accept-Encoding", "User-Agent", "Range", "If-Range", "If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since":
			default:
				return nil, fmt.Errorf("ACR off-origin downloads cannot carry header %q", header)
			}
		}
	}
	return t.inner.RoundTrip(req)
}

type acrDialer struct {
	registry string
	resolve  func(context.Context, string, string) ([]netip.Addr, error)
	connect  func(context.Context, string, string) (net.Conn, error)
}

func (d acrDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addresses, err := d.resolve(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	if len(addresses) == 0 {
		return nil, fmt.Errorf("ACR destination has no addresses")
	}
	privateEndpoint := strings.EqualFold(host, d.registry)
	for _, addr := range addresses {
		if !acrAddressAllowed(addr, privateEndpoint) {
			return nil, fmt.Errorf("ACR destination resolved to a prohibited address")
		}
	}

	// Dial only the checked numeric address, not the hostname. TLS still uses
	// the original request hostname, including for private ACR endpoints.
	for _, addr := range addresses {
		var conn net.Conn
		conn, err = d.connect(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
	}
	return nil, err
}

var acrDeniedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("25.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("168.63.129.16/32"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

func acrAddressAllowed(addr netip.Addr, privateEndpoint bool) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.Zone() != "" || !addr.IsGlobalUnicast() {
		return false
	}
	for _, prefix := range acrDeniedPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	if addr.IsPrivate() {
		return privateEndpoint
	}
	return addr.Is4() || netip.MustParsePrefix("2000::/3").Contains(addr)
}
