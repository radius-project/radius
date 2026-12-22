// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package credentialbroker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	"k8s.io/client-go/rest"
)

// KubernetesTokenPath issues a Kubernetes service account token for the presented grant.
const KubernetesTokenPath = "/internal/credentials/kubernetes/token"

// kubernetesRefreshWindow is how long before expiry a consumer requests a new
// token. The broker never issues a token shorter than ten minutes.
const kubernetesRefreshWindow = 2 * time.Minute

// KubernetesTokenRequest is the body of a request to KubernetesTokenPath.
type KubernetesTokenRequest struct {
	Grant Grant `json:"grant"`
}

// KubernetesEndpoint is the API server a brokered token is for. The zero value
// means the consumer's own cluster, reached through its in-cluster address and
// CA. It carries no credential.
type KubernetesEndpoint struct {
	Server                   string `json:"server,omitempty"`
	CertificateAuthorityData []byte `json:"certificateAuthorityData,omitempty"`
	TLSServerName            string `json:"tlsServerName,omitempty"`
}

// KubernetesToken is a service account token for one deployment identity,
// issued by the TokenRequest API for the API server's default audience. Its
// permissions are the RBAC bound to ServiceAccount. It remains valid until
// ExpirationTimestamp even if the grant is revoked after issuance.
type KubernetesToken struct {
	Token               string             `json:"token"`
	ExpirationTimestamp time.Time          `json:"expirationTimestamp"`
	Endpoint            KubernetesEndpoint `json:"endpoint"`
	// Namespace is the namespace the token is issued for: the environment's, or the
	// application's when UCP approved the deployment's Kubernetes resources only there.
	Namespace string `json:"namespace"`
	// ServiceAccount is the token's username, system:serviceaccount:<namespace>:<name>.
	ServiceAccount string `json:"serviceAccount"`
}

// KubernetesTokenIssuer issues Kubernetes tokens for a grant. The HTTP Client
// and UCP's in-process broker both implement it.
type KubernetesTokenIssuer interface {
	KubernetesToken(ctx context.Context, grant Grant) (*KubernetesToken, error)
}

var _ KubernetesTokenIssuer = (*Client)(nil)

// KubernetesToken requests a Kubernetes token for grant's operation attempt.
func (c *Client) KubernetesToken(ctx context.Context, grant Grant) (*KubernetesToken, error) {
	var token KubernetesToken
	if err := c.post(ctx, KubernetesTokenPath, KubernetesTokenRequest{Grant: grant}, &token); err != nil {
		return nil, err
	}
	if token.Token == "" || token.ExpirationTimestamp.IsZero() {
		return nil, errors.New("credential broker returned an incomplete Kubernetes token")
	}
	return &token, nil
}

// TargetRESTConfigForMode returns the client configuration for a deployment
// target. In Off and DryRun it returns the mounted target kubeconfig unchanged:
// DryRun binds no execution records, so a grant would never be held. In
// Enforce the consumer never reads that kubeconfig:
// it must hold grant and authenticates only with tokens the broker issues for
// it. There is no fallback to the mounted kubeconfig or to anonymous access.
func TargetRESTConfigForMode(ctx context.Context, mode authz.Mode, mounted func() (*rest.Config, error),
	issuer KubernetesTokenIssuer, grant *Grant, inCluster *rest.Config) (*rest.Config, error) {
	switch (authz.Options{Mode: mode}).EffectiveMode() {
	case authz.ModeOff, authz.ModeDryRun:
		return mounted()
	case authz.ModeEnforce:
		if grant == nil {
			return nil, fmt.Errorf("authorization mode %q requires an operation grant for Kubernetes target access", mode)
		}
		if issuer == nil {
			return nil, fmt.Errorf("authorization mode %q requires the credential broker for Kubernetes target access", mode)
		}
		return RESTConfig(ctx, issuer, *grant, inCluster)
	default:
		return nil, fmt.Errorf("unknown authorization mode %q", mode)
	}
}

// RESTConfig is a client configuration that authenticates only with brokered
// tokens for grant and refreshes them before they expire. A brokered endpoint
// replaces any host; an empty endpoint uses inCluster's address and CA with its
// own credentials removed. The token is sent only to that API server's origin,
// never on a redirect elsewhere. Each refresh re-runs the broker's holder check,
// so a request fails once the grant is no longer held.
func RESTConfig(ctx context.Context, issuer KubernetesTokenIssuer, grant Grant, inCluster *rest.Config) (*rest.Config, error) {
	if issuer == nil {
		return nil, errors.New("brokered Kubernetes access requires a token issuer")
	}
	source := &brokeredToken{issuer: issuer, grant: grant}
	token, err := source.fetch(ctx)
	if err != nil {
		return nil, err
	}
	source.current = *token

	var config *rest.Config
	if token.Endpoint.Server == "" {
		if inCluster == nil {
			return nil, errors.New("brokered token is for the in-cluster API server, but no in-cluster configuration was given")
		}
		config = rest.AnonymousClientConfig(inCluster)
	} else {
		server, err := url.Parse(token.Endpoint.Server)
		if err != nil || server.Scheme != "https" || server.Host == "" {
			return nil, errors.New("brokered Kubernetes endpoint must be an https URL")
		}
		config = &rest.Config{Host: token.Endpoint.Server, TLSClientConfig: rest.TLSClientConfig{
			CAData: token.Endpoint.CertificateAuthorityData, ServerName: token.Endpoint.TLSServerName,
		}}
	}
	origin, err := apiServerOrigin(config)
	if err != nil {
		return nil, err
	}
	config.WrapTransport = func(next http.RoundTripper) http.RoundTripper {
		return &bearerRoundTripper{source: source, origin: origin, next: next}
	}
	return config, nil
}

// apiServerOrigin is the scheme and host every request carrying the brokered
// token must target. It is fixed when the configuration is built.
func apiServerOrigin(config *rest.Config) (*url.URL, error) {
	server, _, err := rest.DefaultServerUrlFor(config)
	if err != nil {
		return nil, fmt.Errorf("invalid Kubernetes API server address: %w", err)
	}
	if server.Scheme != "https" || server.Host == "" {
		return nil, errors.New("brokered Kubernetes access requires an https API server")
	}
	return &url.URL{Scheme: server.Scheme, Host: canonicalHost(server)}, nil
}

// canonicalHost returns u's host with the scheme's default port made explicit.
func canonicalHost(u *url.URL) string {
	if u.Port() != "" {
		return u.Host
	}
	switch u.Scheme {
	case "https":
		return net.JoinHostPort(u.Hostname(), "443")
	case "http":
		return net.JoinHostPort(u.Hostname(), "80")
	}
	return u.Host
}

type brokeredToken struct {
	issuer  KubernetesTokenIssuer
	grant   Grant
	mu      sync.Mutex
	current KubernetesToken
}

func (b *brokeredToken) fetch(ctx context.Context) (*KubernetesToken, error) {
	token, err := b.issuer.KubernetesToken(ctx, b.grant)
	if err != nil {
		return nil, fmt.Errorf("request brokered Kubernetes token: %w", err)
	}
	if token == nil || token.Token == "" || token.ExpirationTimestamp.IsZero() {
		return nil, errors.New("credential broker returned an incomplete Kubernetes token")
	}
	return token, nil
}

func (b *brokeredToken) token(ctx context.Context) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if time.Until(b.current.ExpirationTimestamp) > kubernetesRefreshWindow {
		return b.current.Token, nil
	}
	token, err := b.fetch(ctx)
	if err != nil {
		return "", err
	}
	// The client's address and CA are fixed; a token for another API server
	// must not be sent to this one.
	if !sameEndpoint(token.Endpoint, b.current.Endpoint) {
		return "", errors.New("credential broker issued a token for a different Kubernetes endpoint")
	}
	b.current = *token
	return token.Token, nil
}

func sameEndpoint(a, b KubernetesEndpoint) bool {
	return a.Server == b.Server && a.TLSServerName == b.TLSServerName && bytes.Equal(a.CertificateAuthorityData, b.CertificateAuthorityData)
}

type bearerRoundTripper struct {
	source *brokeredToken
	origin *url.URL
	next   http.RoundTripper
}

func (r *bearerRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	// The HTTP client follows redirects through this transport, so a request
	// to any other origin must never carry the token.
	if !strings.EqualFold(request.URL.Scheme, r.origin.Scheme) ||
		!strings.EqualFold(canonicalHost(request.URL), r.origin.Host) {
		if request.Body != nil {
			_ = request.Body.Close()
		}
		return nil, fmt.Errorf("refusing to send a brokered Kubernetes token to %s://%s: not the API server %s",
			request.URL.Scheme, request.URL.Host, r.origin)
	}
	token, err := r.source.token(request.Context())
	if err != nil {
		if request.Body != nil {
			_ = request.Body.Close()
		}
		return nil, err
	}
	request = request.Clone(request.Context())
	request.Header.Set("Authorization", "Bearer "+token)
	return r.next.RoundTrip(request)
}

func (r *bearerRoundTripper) WrappedRoundTripper() http.RoundTripper { return r.next }
