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

package mtls

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-logr/logr"
	"golang.org/x/net/idna"
	runtimelog "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/radius-project/radius/pkg/authz"
)

const (
	// TokenFile is the file name of a projected ServiceAccount token under
	// <tokenDirectory>/<receiver>/.
	TokenFile = "token"

	// tokenMaxAge is how long a cached token is used before it is read again, even if the
	// file looks unchanged.
	tokenMaxAge = time.Minute
)

var (
	sharedMu      sync.Mutex
	sharedSources = map[string]*Source{}
)

// sharedTrustSource returns the process-wide trust-only Source for dir, creating it on first
// use. Clients live for the whole process, so the Source reloads the directory until the
// process exits.
func sharedTrustSource(dir string) (*Source, error) {
	sharedMu.Lock()
	defer sharedMu.Unlock()

	if s, ok := sharedSources[dir]; ok {
		return s, nil
	}

	s, err := NewTrustSource(dir)
	if err != nil {
		return nil, err
	}
	go s.Start(reloadContext(), DefaultPollInterval)
	sharedSources[dir] = s
	return s, nil
}

// reloadContext returns the context for a shared Source's reload loop. Transports are often
// built before the component creates its logger, so the context carries controller-runtime's
// process logger, which every Radius component sets at startup and which forwards to that
// logger once it is set.
func reloadContext() context.Context {
	return logr.NewContext(context.Background(), runtimelog.Log)
}

// NewClientTransport returns an HTTP transport for calls to the Radius component receiver,
// such as "ucp". It presents no client certificate. It accepts only a server whose
// certificate chains to the Radius CA bundle in options.EffectiveCADirectory() and carries the
// receiver's SPIFFE ID, and only then sends the projected ServiceAccount token read from
// <options.TokenDirectory>/<receiver>/token as "Authorization: Bearer". The external provider
// instead requires HTTP under operator encryption, without loading certificate material.
// Both providers replace any Authorization header on the request. External HTTP
// accepts only the configured authorities (host including effective HTTP port, compared without
// case or a trailing dot) and dials the matching configured authority; an empty list denies all.
func NewClientTransport(options authz.Options, receiver string, authorities ...string) (http.RoundTripper, error) {
	if err := options.ValidateTLSProvider(); err != nil {
		return nil, err
	}
	if options.EffectiveTLSProvider() == authz.TLSProviderExternal {
		if options.Namespace == "" || options.TokenDirectory == "" || receiver == "" {
			return nil, errors.New("external token transport requires namespace, tokenDirectory, and receiver")
		}
		token := newTokenFile(filepath.Join(options.TokenDirectory, receiver, TokenFile))
		if _, err := token.Token(); err != nil {
			return nil, err
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = nil
		return &externalTransport{Transport: transport, token: token, authorities: slices.Clone(authorities)}, nil
	}
	return newClientTransport(options, receiver)
}

type externalTransport struct {
	*http.Transport
	token       *tokenFile
	authorities []string
	// targets, when set, holds the authority to dial for each entry of authorities.
	targets []string
	// refused holds spellings that name more than one configured endpoint. An exact configured
	// authority still dials itself.
	refused []string
}

// rejectRequest releases the body when the request never reaches the underlying transport.
func rejectRequest(req *http.Request, err error) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return nil, err
}

// target returns the authority to dial for authorities[i].
func (t *externalTransport) target(i int) string {
	if t.targets != nil {
		return t.targets[i]
	}
	return t.authorities[i]
}

// match returns the index of the configured authority for host, or -1. A spelling configured
// without regard to ASCII case wins. Otherwise host may differ by a trailing dot only when every such
// authority dials one target and host is not an alias of several endpoints: a rooted name
// skips the resolver search list, so it and its relative form can name different hosts.
func (t *externalTransport) match(host string) int {
	if i := slices.IndexFunc(t.authorities, func(a string) bool { return foldAuthorityCase(a) == foldAuthorityCase(host) }); i >= 0 {
		return i
	}
	if slices.ContainsFunc(t.refused, func(a string) bool { return normalizeAuthority(a) == normalizeAuthority(host) }) {
		return -1
	}
	match := -1
	for i, a := range t.authorities {
		if normalizeAuthority(a) != normalizeAuthority(host) {
			continue
		}
		if match >= 0 && normalizeHTTPPort(t.target(match)) != normalizeHTTPPort(t.target(i)) {
			return -1
		}
		if match < 0 {
			match = i
		}
	}
	return match
}

func (t *externalTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "http" {
		return rejectRequest(req, fmt.Errorf("external token transport requires http, got %q", req.URL.Scheme))
	}
	match := t.match(req.URL.Host)
	if req.URL.Hostname() == "" || req.URL.Opaque != "" || req.URL.User != nil ||
		(req.Host != "" && normalizeAuthority(req.Host) != normalizeAuthority(req.URL.Host)) || match < 0 {
		return rejectRequest(req, errors.New("external token transport refuses unconfigured destination"))
	}
	value, err := t.token.Token()
	if err != nil {
		return rejectRequest(req, err)
	}
	req = req.WithContext(req.Context())
	// Dial the configured spelling: a rooted short name ("svc.") skips the resolver search
	// list that its configured relative form relies on, so it may name a different host.
	u := *req.URL
	u.Host = t.target(match)
	req.URL = &u
	req.Host = ""
	req.Header = bearerHeader(req.Header, value)
	return t.Transport.RoundTrip(req)
}

// clientTransport attaches the receiver's token and stops reusing connections outside the
// validity of any certificate in the server's verified chain.
//
// The embedded Transport is a template. Requests use current, a clone that is replaced when
// one of its connections expires. Replaced pools are retired; a later request forgets a
// retired pool once it has no unexpired tracked connections.
type clientTransport struct {
	*http.Transport
	source   *Source
	spiffeID string
	token    *tokenFile

	mu           sync.Mutex
	current      *http.Transport
	poolMaterial *material
	retired      map[*http.Transport]struct{}
	conns        map[*trackedConn]connectionValidity
}

type connectionValidity struct {
	notBefore time.Time
	notAfter  time.Time
	trust     [sha256.Size]byte
	epoch     uint64
}

// trackedConn is a connection that clientTransport stops tracking when it is closed.
type trackedConn struct {
	net.Conn
	transport *clientTransport
	// pool is the connection pool that dialed the connection, or nil for the template.
	pool *http.Transport
}

// Close implements net.Conn.
func (c *trackedConn) Close() error {
	c.transport.mu.Lock()
	delete(c.transport.conns, c)
	c.transport.mu.Unlock()
	return c.Conn.Close()
}

func newClientTransport(options authz.Options, receiver string) (*clientTransport, error) {
	mode := options.EffectiveMode()
	// A client verifies servers against the CA bundle; only receivers need a server certificate.
	if options.EffectiveCADirectory() == "" || options.TokenDirectory == "" || options.Namespace == "" {
		return nil, fmt.Errorf("authorization mode %q requires caDirectory or certificateDirectory, tokenDirectory, and namespace", mode)
	}
	if receiver == "" {
		return nil, errors.New("receiver is required")
	}

	source, err := sharedTrustSource(options.EffectiveCADirectory())
	if err != nil {
		return nil, fmt.Errorf("failed to load CA bundle: %w", err)
	}

	token := newTokenFile(filepath.Join(options.TokenDirectory, receiver, TokenFile))
	if _, err := token.Token(); err != nil {
		return nil, err
	}

	trustDomain := options.TrustDomain
	if trustDomain == "" {
		trustDomain = DefaultTrustDomain
	}
	spiffeID := SPIFFEID(trustDomain, options.Namespace, receiver)

	t := &clientTransport{
		Transport: http.DefaultTransport.(*http.Transport).Clone(),
		source:    source,
		spiffeID:  spiffeID,
		token:     token,
		retired:   map[*http.Transport]struct{}{},
		conns:     map[*trackedConn]connectionValidity{},
	}
	// A proxy would see the token's destination and could hold the connection open, and
	// internal calls never go through a proxy.
	t.Proxy = nil
	t.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return t.dialTLS(ctx, network, addr, nil)
	}
	return t, nil
}

// newPool returns a connection pool cloned from the template whose connections record it.
func (t *clientTransport) newPool() *http.Transport {
	pool := t.Transport.Clone()
	pool.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return t.dialTLS(ctx, network, addr, pool)
	}
	return pool
}

func (t *clientTransport) dialTLS(ctx context.Context, network, addr string, pool *http.Transport) (net.Conn, error) {
	var validity connectionValidity
	config, snapshot, err := t.source.clientSnapshot(t.spiffeID, func(chain []*x509.Certificate) {
		validity = chainValidity(chain)
	})
	if err != nil {
		return nil, err
	}
	config.ServerName = hostname(addr)
	config.NextProtos = []string{"h2", "http/1.1"}

	raw, err := t.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, t.TLSHandshakeTimeout)
	defer cancel()
	tracked := &trackedConn{Conn: raw, transport: t, pool: pool}
	conn := tls.Client(tracked, config)
	if err := conn.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, err
	}
	validity.trust, validity.epoch = snapshot.trust, snapshot.epoch
	if snapshot.notBefore.After(validity.notBefore) {
		validity.notBefore = snapshot.notBefore
	}
	if snapshot.notAfter.Before(validity.notAfter) {
		validity.notAfter = snapshot.notAfter
	}

	t.mu.Lock()
	// Verification used only snapshot. Before exposing the connection to
	// net/http, check that neither its trust nor its destination pool retired.
	live, err := t.source.loadCurrent()
	if err != nil || live != snapshot || pool != nil && (pool != t.current || snapshot != t.poolMaterial) {
		t.mu.Unlock()
		_ = raw.Close()
		return nil, errors.New("TLS trust generation retired during dial")
	}
	t.conns[tracked] = validity
	t.mu.Unlock()
	return conn, nil
}

// chainValidity returns the period in which every certificate in chain is valid.
func chainValidity(chain []*x509.Certificate) connectionValidity {
	var v connectionValidity
	for i, cert := range chain {
		if i == 0 || cert.NotBefore.After(v.notBefore) {
			v.notBefore = cert.NotBefore
		}
		if i == 0 || cert.NotAfter.Before(v.notAfter) {
			v.notAfter = cert.NotAfter
		}
	}
	return v
}

// RoundTrip sends req with the receiver's token. The token is written only to connections
// whose server passed verification in DialTLSContext, so it is never sent to a server that
// failed verification. If a connection's verified server chain is no longer valid, the
// connection is closed and the request uses a fresh pool, forcing a new handshake with the
// current CA bundle.
//
// Like any http.RoundTripper, RoundTrip closes the request body, even on errors: it closes
// it when it fails before handing the request on, and the underlying transport closes it
// otherwise.
func (t *clientTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" {
		closeBody(req)
		return nil, fmt.Errorf("refusing to send a ServiceAccount token over %q; the URL must use https", req.URL.Scheme)
	}
	token, err := t.token.Token()
	if err != nil {
		closeBody(req)
		return nil, err
	}
	current, err := t.source.load()
	pool := t.transportForRequest(current)
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}

	req = req.WithContext(req.Context())
	req.Header = bearerHeader(req.Header, token)
	return pool.RoundTrip(req)
}

func bearerHeader(original http.Header, token string) http.Header {
	header := original.Clone()
	if header == nil {
		header = make(http.Header)
	}
	// Header.Set touches only the canonical key, and the transport sends non-canonical keys
	// as written, so drop every case variant first.
	for k := range header {
		if strings.EqualFold(k, "Authorization") {
			delete(header, k)
		}
	}
	header.Set("Authorization", "Bearer "+token)
	return header
}

// closeBody closes req's body, if any, for a request that will not be sent.
func closeBody(req *http.Request) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
}

// CloseIdleConnections closes idle connections in the current and retired connection pools.
func (t *clientTransport) CloseIdleConnections() {
	t.mu.Lock()
	pools := t.poolsLocked()
	t.mu.Unlock()
	for _, pool := range pools {
		pool.CloseIdleConnections()
	}
}

func (t *clientTransport) poolsLocked() []*http.Transport {
	pools := make([]*http.Transport, 0, len(t.retired)+1)
	if t.current != nil {
		pools = append(pools, t.current)
	}
	for pool := range t.retired {
		pools = append(pools, pool)
	}
	return pools
}

func (t *clientTransport) transportForRequest(material *material) *http.Transport {
	var expired []*trackedConn
	t.mu.Lock()
	now := t.source.now()
	replace := t.current == nil || t.poolMaterial != material
	for conn, validity := range t.conns {
		if material == nil || validity.trust != material.trust || validity.epoch != material.epoch ||
			now.Before(validity.notBefore) || now.After(validity.notAfter) {
			expired = append(expired, conn)
			// An expired connection in a retired pool cannot serve this request, so closing
			// it is enough.
			replace = replace || conn.pool == t.current
		}
	}
	if replace {
		// An active HTTP/2 connection stays in its pool until its read loop observes
		// the close. Use a fresh pool so this request cannot select that connection.
		if t.current != nil {
			t.retired[t.current] = struct{}{}
		}
		t.current = t.newPool()
		t.poolMaterial = material
	}
	// Close idle connections in retired pools, including connections that finished their
	// requests since the pool was retired, and forget pools with no connections left.
	var retired []*http.Transport
	if len(t.retired) > 0 {
		retired = t.retiredInUseLocked(now)
	}
	current := t.current
	t.mu.Unlock()

	// Connections in use are closed too, which aborts their in-flight requests: an HTTP/2
	// connection in use would otherwise take new requests.
	for _, conn := range expired {
		_ = conn.Close()
	}
	for _, pool := range retired {
		pool.CloseIdleConnections()
	}
	return current
}

// retiredInUseLocked forgets retired pools without unexpired connections and returns the rest.
func (t *clientTransport) retiredInUseLocked(now time.Time) []*http.Transport {
	live := map[*http.Transport]bool{}
	for conn, validity := range t.conns {
		if !now.Before(validity.notBefore) && !now.After(validity.notAfter) {
			live[conn.pool] = true
		}
	}
	var retired []*http.Transport
	for pool := range t.retired {
		if live[pool] {
			retired = append(retired, pool)
		} else {
			delete(t.retired, pool)
		}
	}
	return retired
}

// tokenFile caches a projected ServiceAccount token. The kubelet rotates the token by
// replacing the file, so Token reads it again when its modification time or size changes,
// or when the cached copy is older than tokenMaxAge.
type tokenFile struct {
	path     string
	now      func() time.Time
	stat     func(string) (os.FileInfo, error)
	readFile func(string) ([]byte, error)

	mu       sync.Mutex
	token    string
	modTime  time.Time
	size     int64
	loadedAt time.Time
}

func newTokenFile(path string) *tokenFile {
	return &tokenFile{path: path, now: time.Now, stat: os.Stat, readFile: os.ReadFile}
}

// Token returns the current token.
func (f *tokenFile) Token() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	info, err := f.stat(f.path)
	if err != nil {
		return "", fmt.Errorf("failed to read ServiceAccount token: %w", err)
	}
	now := f.now()
	if f.token != "" && info.ModTime().Equal(f.modTime) && info.Size() == f.size && now.Sub(f.loadedAt) < tokenMaxAge {
		return f.token, nil
	}

	data, err := f.readFile(f.path)
	if err != nil {
		return "", fmt.Errorf("failed to read ServiceAccount token: %w", err)
	}
	token := string(bytes.TrimSpace(data))
	if token == "" {
		return "", fmt.Errorf("ServiceAccount token file %s is empty", f.path)
	}

	f.token = token
	f.modTime = info.ModTime()
	f.size = info.Size()
	f.loadedAt = now
	return token, nil
}

// NewUpgradeTransport returns plain when the authorization mode is off. Otherwise it returns
// a transport that sends requests for the given components with NewClientTransport, changing
// an http URL to https with the Radius provider, and sends all other requests through plain.
// The external provider requires HTTP and never silently downgrades HTTPS. A component matches by any
// of its DNS names: <component>, <component>.<namespace>, <component>.<namespace>.svc, or
// <component>.<namespace>.svc.<cluster domain>, compared after the ASCII conversion net/http applies
// before dialing, without case and without a trailing dot; a non-ASCII host that conversion rejects is
// refused. With the external provider, a request for a configured endpoint dials that endpoint, and a
// request for another of these names at the port of a configured endpoint dials that endpoint when it
// is the only one the name identifies; a name that identifies several endpoints is refused.
func NewUpgradeTransport(options authz.Options, plain http.RoundTripper, components []string, endpoints ...string) (http.RoundTripper, error) {
	if err := options.ValidateTLSProvider(); err != nil {
		return nil, err
	}
	if options.EffectiveMode() == authz.ModeOff {
		return plain, nil
	}

	secure := map[string]http.RoundTripper{}
	for _, c := range components {
		aliases := []string{c, c + "." + options.Namespace, c + "." + options.Namespace + ".svc"}
		var authorities, targets, refused []string
		if options.EffectiveTLSProvider() == authz.TLSProviderExternal {
			var configured []*url.URL
			for _, endpoint := range endpoints {
				u, err := url.Parse(endpoint)
				if err != nil || u.Scheme != "http" {
					continue
				}
				if _, owner, err := NormalizeComponentHost(u.Hostname(), options.Namespace, []string{c}); err != nil || owner == "" {
					continue
				}
				// NewRequest drops an empty port before the request reaches this transport.
				u.Host = strings.TrimSuffix(u.Host, ":")
				configured = append(configured, u)
				authorities = append(authorities, u.Host)
				targets = append(targets, u.Host)
			}
			// A configured authority always dials itself. An alias is usable only when every
			// matching spelling, including configured authorities, identifies one destination.
			isConfigured := func(host string) bool {
				return slices.ContainsFunc(authorities, func(a string) bool { return foldAuthorityCase(a) == foldAuthorityCase(host) })
			}
			var aliasHosts []string
			aliasTargets := map[string]map[string]bool{}
			addTarget := func(host, target string) {
				key := normalizeAuthority(host)
				if aliasTargets[key] == nil {
					aliasTargets[key] = map[string]bool{}
					aliasHosts = append(aliasHosts, host)
				}
				aliasTargets[key][normalizeHTTPPort(target)] = true
			}
			for _, u := range configured {
				addTarget(u.Host, u.Host)
			}
			for _, u := range configured {
				for _, alias := range aliases {
					host := alias
					if u.Port() != "" {
						host = net.JoinHostPort(alias, u.Port())
					}
					addTarget(host, u.Host)
				}
			}
			for _, host := range aliasHosts {
				if len(aliasTargets[normalizeAuthority(host)]) != 1 {
					refused = append(refused, host)
					continue
				}
				if isConfigured(host) {
					continue
				}
				target := configured[slices.IndexFunc(configured, func(u *url.URL) bool {
					return aliasTargets[normalizeAuthority(host)][normalizeHTTPPort(u.Host)]
				})].Host
				authorities = append(authorities, host)
				targets = append(targets, target)
			}
		}
		transport, err := NewClientTransport(options, c, authorities...)
		if err != nil {
			return nil, err
		}
		if external, ok := transport.(*externalTransport); ok {
			external.targets = targets
			external.refused = refused
		}

		secure[c] = transport
	}
	return &upgradeTransport{plain: plain, secure: secure, namespace: options.Namespace, components: slices.Clone(components), external: options.EffectiveTLSProvider() == authz.TLSProviderExternal}, nil
}

type upgradeTransport struct {
	plain http.RoundTripper
	// secure maps each component to its transport.
	secure     map[string]http.RoundTripper
	namespace  string
	components []string
	external   bool
}

// RoundTrip implements http.RoundTripper.
func (t *upgradeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Classify the host net/http dials, so no spelling of a component address reaches plain.
	host, component, err := NormalizeComponentHost(hostname(req.URL.Host), t.namespace, t.components)
	if err != nil {
		return rejectRequest(req, fmt.Errorf("upgrade transport refuses host %q: %w", req.URL.Hostname(), err))
	}
	secure, ok := t.secure[component]
	if !ok {
		return t.plain.RoundTrip(req)
	}

	if external, ok := secure.(*externalTransport); ok && external.match(req.URL.Host) < 0 {
		// Classify IDNA aliases once, but preserve exact configured dial destinations.
		alias := strings.TrimSuffix(strings.ToLower(host), ".")
		if svc := component + "." + t.namespace + ".svc"; strings.HasPrefix(alias, svc+".") {
			alias = svc
		}
		if port := req.URL.Port(); port != "" {
			alias = net.JoinHostPort(alias, port)
		}
		if slices.ContainsFunc(external.refused, func(a string) bool {
			return normalizeAuthority(a) == normalizeAuthority(req.URL.Host) ||
				normalizeAuthority(a) == normalizeAuthority(alias)
		}) {
			return rejectRequest(req, errors.New("external token transport refuses unconfigured destination"))
		}
		if req.Host != "" && normalizeAuthority(req.Host) != normalizeAuthority(req.URL.Host) {
			return rejectRequest(req, errors.New("external token transport refuses unconfigured destination"))
		}
		u := *req.URL
		u.Host = alias
		req = req.WithContext(req.Context())
		req.URL = &u
		req.Host = ""
	}

	if !t.external && req.URL.Scheme == "http" {
		// A shallow copy keeps the caller's live req.Trailer; only the URL is replaced.
		u := *req.URL
		u.Scheme = "https"
		req = req.WithContext(req.Context())
		req.URL = &u
	}
	return secure.RoundTrip(req)
}

// dialHost returns the ASCII form net/http dials for host, converting a non-ASCII host as
// net/http does. net/http dials a host it cannot convert as spelled, so that is an error.
func dialHost(host string) (string, error) {
	for i := 0; i < len(host); i++ {
		if host[i] >= utf8.RuneSelf {
			return idna.Lookup.ToASCII(host)
		}
	}
	return host, nil
}

// NormalizeComponentHost converts host to the ASCII form net/http dials and
// returns its configured component, or "" when it names none. Invalid IDNA is
// rejected before classification.
func NormalizeComponentHost(host, namespace string, components []string) (string, string, error) {
	host, err := dialHost(host)
	if err != nil {
		return "", "", err
	}
	return host, componentForHost(host, namespace, components), nil
}

// componentForHost returns the component whose Service DNS name host spells, or "" when host
// names none of them. host must be the ASCII form from dialHost. Matching ignores case and a
// trailing dot, and accepts any cluster domain after <component>.<namespace>.svc, so no spelling of
// a component address falls back to plain HTTP. The Radius provider still verifies the server's SPIFFE ID, and the external provider its
// configured authorities, before either sends a token.
func componentForHost(host, namespace string, components []string) string {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	for _, c := range components {
		if host == c || host == c+"."+namespace {
			return c
		}
		if svc := c + "." + namespace + ".svc"; host == svc || strings.HasPrefix(host, svc+".") {
			return c
		}
	}
	return ""
}

// normalizeAuthority also drops the host's trailing dot, matching the spellings
// componentForHost routes to the same component.
func normalizeAuthority(authority string) string {
	authority = normalizeHTTPPort(authority)
	if host, port, err := net.SplitHostPort(authority); err == nil {
		return net.JoinHostPort(strings.TrimSuffix(host, "."), port)
	}
	return strings.TrimSuffix(authority, ".")
}

// normalizeHTTPPort compares effective HTTP ports without merging rooted and relative names.
// Dial targets retain their configured spelling.
func normalizeHTTPPort(authority string) string {
	authority = foldAuthorityCase(authority)
	host, port, err := net.SplitHostPort(authority)
	if err != nil {
		return authority
	}
	if port == "" {
		return strings.TrimSuffix(net.JoinHostPort(host, ""), ":")
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return authority
	}
	if number == 80 {
		return strings.TrimSuffix(net.JoinHostPort(host, ""), ":")
	}
	return net.JoinHostPort(host, strconv.FormatUint(number, 10))
}

// foldAuthorityCase preserves non-ASCII labels: Unicode case folding can merge different
// IDNA destinations. The HTTP transport converts the selected configured spelling for the wire.
func foldAuthorityCase(authority string) string {
	folded := []byte(authority)
	for i, c := range folded {
		if c >= 'A' && c <= 'Z' {
			folded[i] = c + ('a' - 'A')
		}
	}
	return string(folded)
}

func hostname(hostport string) string {
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		return host
	}
	return hostport
}
