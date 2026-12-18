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

// Expected, for calls made directly to applications-rp rather than through UCP, which
// attaches its own token: a call without a ServiceAccount token, or with a token issued for
// another receiver, is rejected with InvalidAuthenticationInfo (401); a valid token from a
// component that is not an allowed caller (dynamic-rp; only UCP is allowed) is rejected with
// AuthorizationFailed (403); dryRun logs each as a would-deny. A Radius client calling a server
// whose certificate carries another component's SPIFFE ID fails the handshake with
// PeerCertificateInvalid and sends no token.
func Test_Boundary_ApplicationsRPCallers(t *testing.T) {
	testApplicationsRPCallers(t)
}

// Expected: a request to UCP carrying a forged x-remote-user header, without a verified
// Kubernetes proxy certificate, is rejected with InvalidAuthenticationInfo (401).
func Test_Boundary_ForgedRemoteUserHeader(t *testing.T) {
	testForgedRemoteUserHeader(t)
}

// Expected: rad through the aggregation proxy, async operation polling, and health and metrics
// scrapes work in every mode, and the same paths reject callers without credentials in enforce.
func Test_Boundary_InternalCallers(t *testing.T) {
	testInternalCallers(t)
}

// Expected: a deployment engine request for a resource outside the execution record's
// actions or targets is rejected by UCP with GrantScopeExceeded (403).
func Test_Boundary_RecordScopeExceeded(t *testing.T) {
	t.Skip("not yet runnable in Enforce: needs a harness hook that captures a live deployment engine execution grant so the test can replay it out of scope (tracked in https://github.com/radius-project/radius/issues/14047); GrantScopeExceeded is covered by the UCP broker and ARM-RPC handler unit tests")
}

// Expected: a resource provider or worker receiving inputs that do not hash to the
// operation's inputHash rejects the work with OperationInputMismatch (409).
func Test_Boundary_OperationInputMismatch(t *testing.T) {
	t.Skip("not yet runnable in Enforce: needs a harness hook that captures a live operation assigned to a provider so the test can resend it with mismatched inputs (tracked in https://github.com/radius-project/radius/issues/14047); OperationInputMismatch is covered by the data-access controller unit tests")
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
// ExecutionRecordNotActive (403) and keeps its finalizer and outputs.
func Test_Boundary_ControllerSourceDeletion(t *testing.T) {
	t.Skip("not yet runnable in Enforce: the cluster-backed cases (exact-UID output deletion, held-lease and pending-create recovery, retry after a UCP failure, finalizer release only after durable receipts) need a UCP fault-injection hook the functional harness lacks (tracked in https://github.com/radius-project/radius/issues/14047); the lifecycle is covered by pkg/ucp/internal/execution controller deletion unit and envtest suites")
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
