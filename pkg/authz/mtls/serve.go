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
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/token"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

const (
	// LogFieldReason is the log key for why authentication failed.
	LogFieldReason = authz.LogFieldReason

	// ReasonCallerNotAllowed is the denial reason for a verified component that
	// is not one of the receiver's allowed callers. It is logged, never returned.
	ReasonCallerNotAllowed = "caller-not-allowed"

	// LogFieldPeerAddress is the log key for the remote address of the connection.
	LogFieldPeerAddress = "authzPeerAddress"

	// LogFieldCaller is the log key for the verified calling component.
	LogFieldCaller = authz.LogFieldCaller

	// handshakeTimeout bounds how long a connection may take to send its first byte
	// and complete the TLS handshake.
	handshakeTimeout = 10 * time.Second

	// tlsHandshakeRecord is the first byte of a TLS handshake record.
	tlsHandshakeRecord = 0x16
)

// Receiver describes the component a server runs as.
type Receiver struct {
	// Name is the receiving component, such as "ucp". Callers' tokens must have it as their
	// audience.
	Name string

	// AllowedCallers are the components that may call this receiver. Empty accepts any
	// Radius component.
	AllowedCallers []string

	// KeySource supplies the hosting cluster's token signing keys. Nil uses in-cluster
	// OIDC discovery. An explicit source allows embedded servers to supply their cluster client.
	KeySource token.KeySource

	// Pods looks up the pod each caller's token is bound to, so a token stops working once
	// its pod is gone. When both Pods and KeySource are nil, an informer on the Radius
	// namespace's pods is used. When KeySource is set and Pods is nil, pods are not checked.
	Pods token.PodLookup
}

// ListenAndServe serves srv according to the authorization mode in options.
//
// In off mode it calls srv.ListenAndServe, so behavior is unchanged.
//
// Otherwise both providers authenticate each request by its ServiceAccount token, whose
// audience must be receiver.Name. The Radius provider presents the certificate in
// options.CertificateDirectory and never requests a client certificate. The external
// provider serves plain HTTP under operator encryption without loading TLS material.
//
// With the Radius provider in dryRun mode the listener accepts both plain HTTP and TLS on the same port. Plain HTTP,
// missing or invalid tokens, callers that are not in receiver.AllowedCallers, and requests
// received while the server's loaded certificate is expired are logged as would-deny, and
// the request is still served. A request served over plain HTTP or with an expired server
// certificate never carries the caller's identity, even if its token is valid. Requests
// that cannot be checked because the signing keys are stale are logged as would-deny with
// AuthorizationUnavailable and served without an identity.
//
// With the Radius provider in enforce mode the listener only accepts TLS. Plain HTTP is closed and logged as denied.
// A missing or invalid token gets InvalidAuthenticationInfo, a token that cannot be checked
// because the signing keys are stale gets AuthorizationUnavailable, and a caller that is not
// in receiver.AllowedCallers gets AuthorizationFailed. A request received while the
// server's loaded certificate is expired, for example after a failed rotation, gets
// InvalidAuthenticationInfo and the connection is closed.
//
// The expiry check uses the certificate the server has loaded now, not the one presented
// when the connection was established. After a successful rotation, a connection made with
// the old certificate stays usable even once that certificate expires, because clients
// verify the server only during the handshake.
//
// ListenAndServe changes srv's Handler when the mode is not off.
func ListenAndServe(ctx context.Context, srv *http.Server, options authz.Options, receiver Receiver) error {
	if err := options.ValidateTLSProvider(); err != nil {
		return err
	}
	mode := options.EffectiveMode()
	if mode == authz.ModeOff {
		return srv.ListenAndServe()
	}

	addr := srv.Addr
	if addr == "" {
		addr = ":http"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return Serve(ctx, srv, ln, options, receiver)
}

// Serve is like ListenAndServe but serves on an existing listener. It closes ln when
// it returns. In off mode it calls srv.Serve(ln).
func Serve(ctx context.Context, srv *http.Server, ln net.Listener, options authz.Options, receiver Receiver) error {
	return serve(ctx, srv, ln, options, receiver, serveConfig{pollInterval: DefaultPollInterval})
}

// serveConfig holds dependencies that tests replace.
type serveConfig struct {
	// pollInterval is how often the certificate files are polled for changes.
	pollInterval time.Duration

	// tokenNow is the verifier's clock. Nil uses time.Now.
	tokenNow func() time.Time

	// certNow is the serving certificate's clock. Nil uses time.Now.
	certNow func() time.Time

	// inClusterConfig loads the config for the default key source. Nil uses
	// rest.InClusterConfig.
	inClusterConfig func() (*rest.Config, error)
}

func serve(ctx context.Context, srv *http.Server, ln net.Listener, options authz.Options, receiver Receiver, config serveConfig) error {
	if err := options.ValidateTLSProvider(); err != nil {
		_ = ln.Close()
		return err
	}
	mode := options.EffectiveMode()
	if mode == authz.ModeOff {
		return srv.Serve(ln)
	}

	verifier, source, err := newServerAuth(options, receiver, config)
	if err != nil {
		_ = ln.Close()
		return err
	}

	// Load the signing keys before serving so requests right after startup are not answered
	// with AuthorizationUnavailable. Run keeps retrying if this fails.
	if err := verifier.Refresh(ctx); err != nil {
		ucplog.FromContextOrDiscard(ctx).Error(err, "Failed to load ServiceAccount token signing keys; retrying in the background")
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if source != nil {
		go source.Start(runCtx, config.pollInterval)
	}
	go verifier.Run(runCtx)

	s := &server{verifier: verifier, source: source, mode: mode, allowedCallers: receiver.AllowedCallers}

	handler := srv.Handler
	if handler == nil {
		handler = http.DefaultServeMux
	}
	// Otherwise net/http answers "OPTIONS *" itself, before Handler checks the token.
	srv.DisableGeneralOptionsHandler = true

	if options.EffectiveTLSProvider() == authz.TLSProviderExternal {
		srv.Handler = s.authorizeCaller(handler)
		return srv.Serve(ln)
	}
	srv.Handler = handler
	source.GuardServingGeneration(srv)
	// Decide token availability first. Even a renewed local certificate
	// cannot authorize reuse of a connection with a retired handshake.
	srv.Handler = s.authorizeCaller(srv.Handler)
	return srv.Serve(newListener(ctx, ln, source.ServerConfig(), mode, func(conn net.Conn) {
		source.serving.Delete(conn)
	}))
}

// newServerAuth loads the server certificate and creates the token verifier.
func newServerAuth(options authz.Options, receiver Receiver, config serveConfig) (*token.Verifier, *Source, error) {
	mode := options.EffectiveMode()
	managed := options.EffectiveTLSProvider() == authz.TLSProviderRadius
	if managed && (options.CertificateDirectory == "" || options.Namespace == "") {
		return nil, nil, fmt.Errorf("authorization mode %q requires certificateDirectory and namespace", mode)
	}
	if options.Namespace == "" {
		return nil, nil, fmt.Errorf("authorization mode %q requires namespace", mode)
	}
	if receiver.Name == "" {
		return nil, nil, errors.New("receiver name is required")
	}

	var source *Source
	if managed {
		var err error
		source, err = NewSourceWithCA(options.CertificateDirectory, options.EffectiveCADirectory())
		if err != nil {
			return nil, nil, fmt.Errorf("failed to load server certificate: %w", err)
		}
	}
	if managed && config.certNow != nil {
		source.now = config.certNow
	}

	verifier, err := newTokenVerifier(options, receiver, config.inClusterConfig, config.tokenNow)
	if err != nil {
		return nil, nil, err
	}
	return verifier, source, nil
}

// NewTokenVerifier constructs the receiver's token verifier without component
// serving certificates. The caller owns Refresh and Run.
func NewTokenVerifier(options authz.Options, receiver Receiver) (*token.Verifier, error) {
	return newTokenVerifier(options, receiver, nil, nil)
}

func newTokenVerifier(options authz.Options, receiver Receiver, loadConfig func() (*rest.Config, error), now func() time.Time) (*token.Verifier, error) {
	keys := receiver.KeySource
	pods := receiver.Pods
	if keys == nil {
		// Tokens are issued by the cluster hosting Radius, which may differ from the
		// deployment target cluster.
		if loadConfig == nil {
			loadConfig = rest.InClusterConfig
		}
		restConfig, err := loadConfig()
		if err != nil {
			return nil, fmt.Errorf("failed to load in-cluster config for token verification: %w", err)
		}
		oidc, err := token.NewOIDCKeySource(restConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to create token key source: %w", err)
		}
		keys = oidc
		if pods == nil {
			client, err := kubernetes.NewForConfig(restConfig)
			if err != nil {
				return nil, fmt.Errorf("failed to create client for token pod checks: %w", err)
			}
			pods = token.NewPodInformer(client, options.Namespace)
		}
	}

	verifier, err := token.New(token.Config{
		Namespace: options.Namespace,
		Audience:  receiver.Name,
		Keys:      keys,
		Now:       now,
		Pods:      pods,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create token verifier: %w", err)
	}
	return verifier, nil
}

// TokenMiddleware applies the shared receiver allowlist, modes and token
// sanitization on a listener that owns its own serving TLS configuration.
// Internal identity receipts retain strict authentication even in DryRun.
func TokenMiddleware(verifier *token.Verifier, mode authz.Mode, allowedCallers []string) func(http.Handler) http.Handler {
	s := &server{verifier: verifier, mode: mode, allowedCallers: slices.Clone(allowedCallers)}
	return s.authorizeCaller
}

type server struct {
	verifier       *token.Verifier
	source         *Source
	mode           authz.Mode
	allowedCallers []string
}

// authorizeCaller verifies the request's ServiceAccount token and checks that the caller is
// one of the allowed components. It removes the Authorization header before calling next, so
// the caller's token is never forwarded, for example when UCP proxies a request.
//
// With Radius TLS, the caller's identity is attached only to requests that arrived over
// TLS while the receiver's own serving certificate is valid. A connection can outlive that certificate,
// so its validity is checked on every request, not only at the handshake. Stale signing
// keys take precedence: such requests get AuthorizationUnavailable whatever the state of
// the serving certificate.
func (s *server) authorizeCaller(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		decision := authz.Decision{Allowed: true, Action: r.Method, Target: r.URL.Path}

		logger := ucplog.FromContextOrDiscard(ctx).WithValues(LogFieldPeerAddress, r.RemoteAddr)

		reportPath := r.URL.Path == LoadedTrustReportPath
		var (
			id  authz.Identity
			pod token.PodBinding
			err error
		)
		if reportPath {
			// Reports bind to the caller's current pod, which only the token issuer asserts.
			id, pod, err = s.verifier.VerifyRequestPodBound(r)
		} else {
			id, err = s.verifier.VerifyRequest(r)
		}
		switch {
		case err != nil:
			decision.Allowed = false
			decision.Code = v1.CodeInvalidAuthenticationInfo
			var tokenErr *token.Error
			if errors.As(err, &tokenErr) {
				decision.Code = tokenErr.Code
			}
			logger = logger.WithValues(LogFieldReason, err.Error())
		case len(s.allowedCallers) > 0 && !slices.Contains(s.allowedCallers, id.Component):
			decision.Allowed = false
			decision.Code = authz.CodeAuthorizationFailed
			decision.Caller = id.String()
			decision.Reason = ReasonCallerNotAllowed
		}
		ctx = logr.NewContext(ctx, logger)

		mode := s.mode
		// A receipt is evidence of authentication, even on a dryRun listener.
		if r.URL.Path == InternalIdentityPath || reportPath {
			w.Header().Set("Cache-Control", "no-store")
			mode = authz.ModeEnforce
		}
		// Plain HTTP in dryRun is logged once per connection by the listener. A request whose
		// token cannot be checked because the signing keys are stale is not checked further.
		trusted := s.source == nil || r.TLS != nil
		if s.source != nil && trusted && decision.Code != v1.CodeAuthorizationUnavailable {
			if _, err := s.source.load(); err != nil {
				// The request context's logger has no token fields, so the log shows only
				// the certificate failure.
				logServingFailure(r.Context(), s.mode, r.RemoteAddr, err)
				if s.mode == authz.ModeEnforce {
					w.Header().Set("Connection", "close")
					writeDenied(r.Context(), w, r, &authz.DeniedError{Code: v1.CodeInvalidAuthenticationInfo, Action: decision.Action, Target: decision.Target})
					return
				}
				trusted = false
			}
		}

		if err := authz.Apply(ctx, mode, decision); err != nil {
			writeDenied(ctx, w, r, err)
			return
		}

		r = r.WithContext(r.Context())
		r.Header = r.Header.Clone()
		r.Header.Del("Authorization")
		r = r.WithContext(withoutLoadedTrustCaller(authz.WithoutIdentity(r.Context())))
		if decision.Allowed && trusted {
			r = r.WithContext(authz.WithIdentity(r.Context(), id))
			if reportPath {
				caller := LoadedTrustCaller{Pod: pod}
				if s.source != nil {
					caller.Served, _ = s.source.ServedConnection(r)
				}
				r = r.WithContext(WithLoadedTrustCaller(r.Context(), caller))
			}
		}
		next.ServeHTTP(w, r)
	})
}

func writeDenied(ctx context.Context, w http.ResponseWriter, r *http.Request, err error) {
	var denied *authz.DeniedError
	if errors.As(err, &denied) {
		resp, rerr := denied.Response()
		if rerr != nil {
			// The target is blank, for example in an authority-form CONNECT, so send the
			// denial's code and status with a message that names no target.
			code := denied.Code
			if code == "" {
				code = authz.CodeAuthorizationFailed
			}
			resp = &authz.DeniedResponse{
				StatusCode: authz.StatusForCode(code),
				Body: v1.ErrorResponse{Error: &v1.ErrorDetails{
					Code:    code,
					Message: authz.GenericMessageForCode(code),
				}},
			}
		}
		if aerr := resp.Apply(ctx, w, r); aerr == nil {
			return
		}
	}
	http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
}

// logServingFailure logs a request received while the receiver's own serving certificate
// cannot be used, with the authorization log fields.
func logServingFailure(ctx context.Context, mode authz.Mode, remote string, err error) {
	code := v1.CodeInvalidAuthenticationInfo
	var mErr *Error
	if errors.As(err, &mErr) {
		code = mErr.Code
	}
	logger := ucplog.FromContextOrDiscard(ctx).WithValues(LogFieldReason, err.Error(), LogFieldPeerAddress, remote)
	_ = authz.Apply(logr.NewContext(ctx, logger), mode, authz.Decision{Code: code})
}

// logPlainHTTP logs a plain HTTP connection, which cannot carry a token safely, with the
// authorization log fields.
func logPlainHTTP(ctx context.Context, mode authz.Mode, remote string) {
	logger := ucplog.FromContextOrDiscard(ctx).WithValues(LogFieldReason, "plain HTTP connection", LogFieldPeerAddress, remote)
	_ = authz.Apply(logr.NewContext(ctx, logger), mode, authz.Decision{Code: v1.CodeInvalidAuthenticationInfo})
}

// listener classifies each accepted connection as TLS or plain HTTP by its first byte,
// completes TLS handshakes, and logs failures. Classification runs in a goroutine per
// connection so a slow client cannot block Accept.
type listener struct {
	net.Listener
	ctx       context.Context
	tlsConfig *tls.Config
	mode      authz.Mode
	onClose   func(net.Conn)

	conns     chan net.Conn
	errs      chan error
	done      chan struct{}
	closeOnce sync.Once
}

func newListener(ctx context.Context, inner net.Listener, tlsConfig *tls.Config, mode authz.Mode, onClose func(net.Conn)) *listener {
	l := &listener{
		Listener:  inner,
		ctx:       ctx,
		tlsConfig: tlsConfig,
		mode:      mode,
		onClose:   onClose,
		conns:     make(chan net.Conn),
		errs:      make(chan error),
		done:      make(chan struct{}),
	}
	go l.acceptLoop()
	return l
}

func (l *listener) acceptLoop() {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			select {
			case l.errs <- err:
			case <-l.done:
				return
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		go l.handle(c)
	}
}

func (l *listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case err := <-l.errs:
		return nil, err
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *listener) Close() error {
	l.closeOnce.Do(func() { close(l.done) })
	return l.Listener.Close()
}

func (l *listener) handle(c net.Conn) {
	conn, err := l.classify(c)
	if err != nil {
		_ = c.Close()
		return
	}

	select {
	case l.conns <- conn:
	case <-l.done:
		_ = conn.Close()
	}
}

// classify returns the connection to serve, or an error if it must be closed.
func (l *listener) classify(c net.Conn) (net.Conn, error) {
	_ = c.SetDeadline(time.Now().Add(handshakeTimeout))
	br := bufio.NewReader(c)
	first, err := br.Peek(1)
	if err != nil {
		return nil, err
	}
	peeked := &peekedConn{Conn: c, r: br, onClose: l.onClose}

	if first[0] != tlsHandshakeRecord {
		logPlainHTTP(l.ctx, l.mode, c.RemoteAddr().String())
		if l.mode == authz.ModeEnforce {
			_, _ = io.WriteString(c, "HTTP/1.0 400 Bad Request\r\n\r\nClient sent an HTTP request to an HTTPS server.\n")
			return nil, errors.New("plain HTTP rejected")
		}
		_ = c.SetDeadline(time.Time{})
		return peeked, nil
	}

	tlsConn := tls.Server(peeked, l.tlsConfig)
	if err := tlsConn.HandshakeContext(l.ctx); err != nil {
		_ = tlsConn.Close()
		// Clients do not present certificates, so a failed handshake is not an authorization
		// decision. A failure of the receiver's own certificate, such as expiry, refuses every
		// new connection until it is fixed, so log it at normal verbosity.
		logger := ucplog.FromContextOrDiscard(l.ctx)
		var mErr *Error
		if errors.As(err, &mErr) {
			logger.Error(err, "TLS handshake failed", LogFieldPeerAddress, c.RemoteAddr().String(), authz.LogFieldCode, mErr.Code)
		} else {
			logger.V(ucplog.LevelDebug).Info("TLS handshake failed", LogFieldPeerAddress, c.RemoteAddr().String(), "error", err.Error())
		}
		return nil, err
	}
	_ = c.SetDeadline(time.Time{})
	return tlsConn, nil
}

// peekedConn replays bytes buffered while classifying the connection.
type peekedConn struct {
	net.Conn
	r       *bufio.Reader
	onClose func(net.Conn)
}

func (c *peekedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func (c *peekedConn) Close() error {
	if c.onClose != nil {
		c.onClose(c)
	}
	return c.Conn.Close()
}
