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

// The tests below cover the trust boundaries described in the internal component authorization
// design (eng/design-notes/security/2026-09-internal-component-authorization.md). Expected results
// use the design's error codes; see pkg/authz for their HTTP status codes.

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

// Expected: the deployment engine asking UCP for a nested execution record, under the live root
// record it was issued for a real deployment, for work the root record does not cover is refused
// with ExecutionAdapterUnavailable (503), because the installed UCP plans nested deployments only
// as callbacks, and UCP deploys nothing. The same request from another component is rejected with
// AuthorizationFailed (403). Callbacks and nested requests outside the record's scope are rejected
// with GrantScopeExceeded (403) in the pkg/ucp/internal/execution callback and authority unit
// tests; a live case would need the root operation's lease proof, which UCP never stores.
func Test_Boundary_RecordScopeExceeded(t *testing.T) {
	testRecordScopeExceeded(t)
}

// Expected: the provider assigned a live operation from a real deployment claiming it with inputs
// that do not hash to the operation's inputHash is rejected with OperationInputMismatch (409);
// another provider's claim of the same operation is rejected with OperationNotAssigned (403).
// Mismatched resource IDs and actions are covered by the pkg/ucp/internal/dataaccess unit tests.
func Test_Boundary_OperationInputMismatch(t *testing.T) {
	testOperationInputMismatch(t)
}

// Expected: a controller object in a namespace that is not mapped to the target resource
// group is rejected with AuthorizationFailed (403) before any operation starts, or logged as a
// would-deny in dryRun. Requires a global.rbac.namespaceMappings entry for mappedNamespace.
func Test_Boundary_ControllerNamespaceMapping(t *testing.T) {
	testControllerNamespaceMapping(t)
}

// Expected, in enforce: UCP's controller source deletion route refuses a live, non-terminating
// DeploymentTemplate, a live template claimed to have vanished, and a stale UID with
// ExecutionRecordNotActive (403), and another component's valid token with AuthorizationFailed
// (403); none of those release the finalizer, and deleting the template through Kubernetes then
// releases it. Requires a global.rbac.namespaceMappings entry for mappedNamespace. Exact-UID output
// deletion, held-lease and pending-create recovery, and retry after a UCP failure need UCP fault
// injection, so they are covered by the pkg/ucp/internal/execution controller_deletion_* unit and
// envtest suites.
func Test_Boundary_ControllerSourceDeletion(t *testing.T) {
	testControllerSourceDeletion(t)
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
