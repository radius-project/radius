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

// Package authzcheck holds UCP's internal component authorization checks: who the
// caller is (A6), execution records on proxied writes (B2-B4), the namespace mapping
// for the controller (C2), and the data-access endpoint (D1).
package authzcheck

import (
	"context"
	"net/http"
	"strings"

	"github.com/go-logr/logr"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

const (
	// LogFieldPrototypeExemption marks a request allowed by a prototype shortcut. It is
	// not a would-deny: it is logged in both dryRun and enforce.
	LogFieldPrototypeExemption = "authzPrototypeExemption"

	// LogFieldCallerKind and LogFieldCallerName describe the resolved caller.
	LogFieldCallerKind = "authzCallerKind"
	LogFieldCallerName = "authzCallerName"

	// ComponentDeploymentEngine is the deployment engine's component name.
	ComponentDeploymentEngine = "bicep-de"

	// ComponentController is the Kubernetes controller's component name.
	ComponentController = "controller"
)

// CallerKind is how a caller was authenticated.
type CallerKind string

const (
	// CallerUser is a Kubernetes user forwarded by the verified aggregation proxy.
	CallerUser CallerKind = "user"

	// CallerComponent is a Radius component named by a verified projected ServiceAccount
	// token.
	CallerComponent CallerKind = "component"

	// CallerAnonymous is a caller that could not be authenticated. It is only seen in
	// dryRun mode, or for discovery requests.
	CallerAnonymous CallerKind = "anonymous"
)

// Caller is the authenticated caller of a UCP request.
type Caller struct {
	Kind CallerKind
	Name string
	// Groups are populated only after the aggregation proxy certificate is verified.
	Groups        []string
	VerifiedProxy bool
}

func (c Caller) String() string {
	return string(c.Kind) + ":" + c.Name
}

type callerKey struct{}

// WithCaller returns a context that carries c.
func WithCaller(ctx context.Context, c Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

// CallerFromContext returns the caller set by the middleware.
func CallerFromContext(ctx context.Context) (Caller, bool) {
	c, ok := ctx.Value(callerKey{}).(Caller)
	return c, ok
}

// Authenticator resolves the caller of every UCP request from the identities main's
// authenticators already verified. It performs no certificate or token checks itself.
type Authenticator struct {
	Mode authz.Mode
	// UserIdentity returns the verified aggregation-proxy user. Defaults to
	// authorization.IdentityFromContext.
	UserIdentity func(context.Context) (authorization.Identity, bool)
}

// Middleware resolves the caller and rejects requests that cannot be authenticated:
//
//   - A user is the identity the request-header authenticator established after it
//     verified the Kubernetes aggregation proxy (authorization.IdentityFromContext).
//   - A component is the name in its verified ServiceAccount token
//     (authz.IdentityFromContext). The name comes only from the token.
//   - Other unauthenticated requests are allowed only for API discovery.
func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	if a.Mode == authz.ModeOff || a.Mode == "" {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		userIdentity := a.UserIdentity
		if userIdentity == nil {
			userIdentity = authorization.IdentityFromContext
		}
		caller, code := resolve(r, userIdentity)
		logger := ucplog.FromContextOrDiscard(ctx).WithValues(LogFieldCallerKind, string(caller.Kind), LogFieldCallerName, caller.Name)
		ctx = logr.NewContext(ctx, logger)

		decision := authz.Decision{Allowed: code == "", Code: code, Action: r.Method, Target: r.URL.Path}
		if err := authz.Apply(ctx, a.Mode, decision); err != nil {
			authz.WriteDenied(ctx, w, r, err)
			return
		}

		next.ServeHTTP(w, r.WithContext(WithCaller(ctx, caller)))
	})
}

func resolve(r *http.Request, userIdentity func(context.Context) (authorization.Identity, bool)) (Caller, string) {
	ctx := r.Context()
	if user, ok := userIdentity(ctx); ok {
		caller := Caller{Kind: CallerUser, VerifiedProxy: true}
		if user.Principal.Subject != nil {
			caller.Name = *user.Principal.Subject
		}
		for _, group := range user.Groups {
			if group.Subject != nil {
				caller.Groups = append(caller.Groups, *group.Subject)
			}
		}
		return caller, ""
	}
	if id, ok := authz.IdentityFromContext(ctx); ok {
		return Caller{Kind: CallerComponent, Name: id.Component}, ""
	}
	if isDiscovery(r.URL.Path) {
		return Caller{Kind: CallerAnonymous}, ""
	}
	// dryRun reaches here with a missing or invalid token; the token verifier already logged it.
	return Caller{Kind: CallerAnonymous}, v1.CodeInvalidAuthenticationInfo
}

// isDiscovery is true for API discovery paths, which carry no Radius resource.
func isDiscovery(path string) bool {
	p := strings.ToLower(path)
	return !strings.Contains(p, "/planes") && !strings.Contains(p, "/authz/")
}
