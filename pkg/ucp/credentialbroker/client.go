// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package credentialbroker

import (
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/mtls"
)

// NewOriginClient validates origin as UCP's internal origin and returns it with
// a client whose transport presents the caller's projected token for receiver
// "ucp" and, with the external TLS provider, pins requests to origin's exact
// authority. Redirects are returned rather than followed, so the caller's
// identity is never forwarded to another host. name prefixes its errors.
func NewOriginClient(name, origin string, options authz.Options) (string, *http.Client, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.Path != "" || (u.Scheme != "http" && u.Scheme != "https") || u.Opaque != "" {
		return "", nil, fmt.Errorf("%s client requires an absolute UCP internal origin", name)
	}
	if options.EffectiveMode() == authz.ModeOff {
		return "", nil, fmt.Errorf("%s client requires component authentication", name)
	}
	if (options.EffectiveTLSProvider() == authz.TLSProviderExternal) != (u.Scheme == "http") {
		return "", nil, fmt.Errorf("%s origin scheme must match the configured TLS provider", name)
	}
	transport, err := mtls.NewClientTransport(options, "ucp", u.Host)
	if err != nil {
		return "", nil, fmt.Errorf("create %s token transport: %w", name, err)
	}
	return u.String(), &http.Client{
		Transport: transport, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}
