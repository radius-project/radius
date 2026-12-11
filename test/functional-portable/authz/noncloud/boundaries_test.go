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

package authz

import "testing"

// The tests below are placeholders for the trust boundaries described in the internal
// component authorization design (eng/design-notes/security/2026-09-internal-component-authorization.md).
// Each is enabled by the pull request that implements the boundary. Expected results use the
// design's error codes; see pkg/authz for their HTTP status codes.

// Expected: a pod calling applications-rp directly without a ServiceAccount token is
// rejected with InvalidAuthenticationInfo (401), or logged as a would-deny in dryRun.
//
// The test calls applications-rp from a rogue pod rather than through UCP, which attaches
// its own token.
func Test_Boundary_UnauthenticatedCallToApplicationsRP(t *testing.T) {
	testUnauthenticatedCallToApplicationsRP(t)
}

// Expected: a valid token for a component that is not an allowed caller of applications-rp
// (dynamic-rp; only UCP is allowed) is rejected with AuthorizationFailed (403), or logged as
// a would-deny in dryRun.
func Test_Boundary_DisallowedCaller(t *testing.T) {
	testDisallowedCaller(t)
}

// Expected: a ServiceAccount token issued for one receiver and replayed to another component
// is rejected with InvalidAuthenticationInfo (401) because the audience does not match.
func Test_Boundary_TokenReplay(t *testing.T) {
	testTokenReplay(t)
}

// Expected: a Radius client calling a server whose certificate carries another component's
// SPIFFE ID fails the handshake with PeerCertificateInvalid and sends no token.
func Test_Boundary_WrongServerSPIFFEID(t *testing.T) {
	testWrongServerSPIFFEID(t)
}

// Expected: a request to UCP carrying a forged x-remote-user header, without a verified
// Kubernetes proxy certificate, is rejected with InvalidAuthenticationInfo (401).
func Test_Boundary_ForgedRemoteUserHeader(t *testing.T) {
	testForgedRemoteUserHeader(t)
}

// Expected: a deployment engine request for a resource outside the execution record's
// actions or targets is rejected by UCP with GrantScopeExceeded (403).
func Test_Boundary_RecordScopeExceeded(t *testing.T) {
	t.Skip("not yet runnable in Enforce: needs a live deployment engine execution grant to replay out of scope, and enforce deployments through the engine are blocked by radius-project/deployment-engine#764 (R12/R14); GrantScopeExceeded is covered by the UCP broker and ARM-RPC handler unit tests")
}

// Expected: a resource provider or worker receiving inputs that do not hash to the
// operation's inputHash rejects the work with OperationInputMismatch (409).
func Test_Boundary_OperationInputMismatch(t *testing.T) {
	t.Skip("not yet runnable in Enforce: needs a live operation assigned to a provider so the test can resend it with mismatched inputs, and enforce deployments through the engine are blocked by radius-project/deployment-engine#764 (R12/R14); OperationInputMismatch is covered by the data-access controller unit tests")
}

// Expected: a controller object in a namespace that is not mapped to the target resource
// group is rejected with AuthorizationFailed (403) before any operation starts, or logged as a
// would-deny in dryRun. Requires a global.rbac.namespaceMappings entry for mappedNamespace.
func Test_Boundary_ControllerNamespaceMapping(t *testing.T) {
	testControllerNamespaceMapping(t)
}

// Expected, in enforce with user RBAC off: deleting a DeploymentTemplate keeps its
// finalizer with DeletionAuthorized=True/CleanupInProgress while UCP revokes its work and
// deletes only the outputs UCP recorded for that template UID, then releases it. A
// recreated template or namespace, or a non-terminating template, is refused with
// ExecutionRecordNotActive (403) and keeps its finalizer and outputs. This skip is the
// Enforce activation gate: replace it with cluster-backed cases for exact-UID output
// deletion, held-lease and pending-create recovery, retry after a UCP failure, and
// finalizer release only after durable receipts.
func Test_Boundary_ControllerSourceDeletion(t *testing.T) {
	t.Skip("activation gate: requires Stack D isolation readiness, its owned-output delete executor and cluster-backed cases for exact-UID output deletion, held-lease and pending-create recovery, retry after a UCP failure, and finalizer release only after durable receipts; until then UCP reports every enforce source deletion as AuthorizationUnavailable (503)")
}

// Expected: a provider writing to the data-access service for an operation it is not
// assigned to is rejected with OperationNotAssigned (403).
func Test_Boundary_UnassignedDataAccessWrite(t *testing.T) {
	testUnassignedDataAccessWrite(t)
}

// Expected: a namespace-limited, broker-issued per-environment template identity cannot create a
// ClusterRole (Kubernetes Forbidden, 403), no ClusterRoleBinding grants the template ClusterRole
// or template service accounts, and the approved recipe identity can create one. The test acts as both
// identities directly; deploying a template through the engine with them needs the
// deployment engine to request broker tokens.
func Test_Boundary_TemplateClusterRoleDenied(t *testing.T) {
	testTemplateClusterRoleDenied(t)
}

// Expected: with --tls-provider external, a ServiceAccount token issued for one receiver
// and replayed to another component is rejected with InvalidAuthenticationInfo (401)
// because the audience does not match.
func Test_Boundary_ExternalModeTokenReplay(t *testing.T) {
	testExternalModeTokenReplay(t)
}
