// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	model "github.com/radius-project/radius/pkg/authz/execution"
	api "github.com/radius-project/radius/pkg/ucp/api/authorization/v20250801preview"
	"github.com/radius-project/radius/pkg/ucp/authorization"
)

// ErrGroupsUnavailable means the current groups of a recorded principal cannot
// be resolved, so its current permissions cannot be evaluated. It applies only
// when the user-policy overlay is on: CheckUser resolves no subject when user
// authorization is absent or Disabled.
var ErrGroupsUnavailable = errors.New("current groups of the recorded principal cannot be resolved")

// ContextIdentities is the production IdentitySource. It reads only identity
// that UCP's authenticating middleware placed in the request context:
// Initiator reads the user or workload from Kubernetes request-header
// authentication (authorization.IdentityFromContext), and Component reads the
// calling Radius component through model.ContextIdentity
// (authz.IdentityFromContext). A missing, masked, malformed or noncanonical
// identity returns false. Headers and bodies are never read.
type ContextIdentities struct{}

var _ IdentitySource = ContextIdentities{}

// Initiator implements IdentitySource. It returns the verified groups with the
// principal; the policy evaluator rejects groups from another issuer.
func (ContextIdentities) Initiator(ctx context.Context) (authorization.Identity, bool) {
	identity, ok := authorization.IdentityFromContext(ctx)
	if !ok {
		return authorization.Identity{}, false
	}
	if _, err := encodeSubject(identity.Principal); err != nil {
		return authorization.Identity{}, false
	}
	identity.Groups = slices.Clone(identity.Groups)
	return identity, true
}

// Component implements IdentitySource.
func (ContextIdentities) Component(ctx context.Context) (string, bool) {
	return model.ContextIdentity{}.VerifiedComponent(ctx)
}

// KubernetesSubjectResolver is the production SubjectResolver for principals
// that Kubernetes request-header authentication established. Kubernetes has
// no API that returns a user's current groups, so a user principal fails with
// ErrGroupsUnavailable rather than being evaluated without its groups. A
// service account's groups are fixed by Kubernetes, so a workload principal
// resolves to system:serviceaccounts, system:serviceaccounts:<namespace> and
// system:authenticated. Groups a request asserted at issuance, such as
// impersonated groups, are not carried forward.
type KubernetesSubjectResolver struct {
	issuer string
}

var _ SubjectResolver = (*KubernetesSubjectResolver)(nil)

// NewKubernetesSubjectResolver requires the installation's kubernetes:<trust-domain>
// issuer, the same value request-header authentication assigns.
func NewKubernetesSubjectResolver(issuer string) (*KubernetesSubjectResolver, error) {
	domain, ok := strings.CutPrefix(issuer, "kubernetes:")
	if !ok || strings.TrimSpace(domain) == "" || strings.ContainsAny(issuer, " \t\r\n") {
		return nil, fmt.Errorf("subject resolver requires a kubernetes:<trust-domain> issuer")
	}
	return &KubernetesSubjectResolver{issuer: issuer}, nil
}

// Resolve implements SubjectResolver. It returns the recorded principal
// unchanged except for display metadata, with its current Kubernetes groups.
func (r *KubernetesSubjectResolver) Resolve(_ context.Context, principal api.Principal) (authorization.Identity, error) {
	if _, err := encodeSubject(principal); err != nil {
		return authorization.Identity{}, err
	}
	if *principal.Issuer != r.issuer {
		return authorization.Identity{}, fmt.Errorf("recorded principal is not from the installation's Kubernetes issuer")
	}
	if *principal.Type != api.PrincipalTypeWorkload {
		return authorization.Identity{}, ErrGroupsUnavailable
	}
	parts := strings.Split(*principal.Subject, ":")
	if len(parts) != 4 || parts[0] != "system" || parts[1] != "serviceaccount" ||
		strings.TrimSpace(parts[2]) == "" || strings.TrimSpace(parts[3]) == "" {
		return authorization.Identity{}, fmt.Errorf("%w: workload is not a Kubernetes service account", ErrGroupsUnavailable)
	}
	resolved := api.Principal{Type: to.Ptr(*principal.Type), Issuer: to.Ptr(r.issuer), Subject: to.Ptr(*principal.Subject)}
	identity := authorization.Identity{Principal: resolved}
	for _, group := range []string{"system:serviceaccounts", "system:serviceaccounts:" + parts[2], "system:authenticated"} {
		identity.Groups = append(identity.Groups, api.Principal{
			Type: to.Ptr(api.PrincipalTypeGroup), Issuer: to.Ptr(r.issuer), Subject: to.Ptr(group),
		})
	}
	return identity, nil
}
