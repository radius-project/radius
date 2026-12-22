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

package execution

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/components/database"
)

// MaxNestingDepth is the most ancestors a nested record may have. UCP refuses
// to create a deeper record and readers reject a deeper chain.
const MaxNestingDepth = 8

// ErrParentNotActive means an ancestor of a nested record is closed, revoked,
// expired or no longer stored, so the nested record grants nothing.
var ErrParentNotActive = errors.New("execution record's parent authority is not active")

// ParentNotActiveError identifies the nearest ancestor that denies a nested
// record. Status is the ancestor's stored status, or empty when the ancestor no
// longer exists. It matches ErrParentNotActive with errors.Is.
type ParentNotActiveError struct {
	ParentRecordID string
	Status         RecordStatus
	cause          error
}

func (e *ParentNotActiveError) Error() string {
	if e.Status == "" {
		return fmt.Sprintf("%s: parent %s is missing", ErrParentNotActive, e.ParentRecordID)
	}
	return fmt.Sprintf("%s: parent %s is %s", ErrParentNotActive, e.ParentRecordID, e.Status)
}

// Is matches ErrParentNotActive.
func (e *ParentNotActiveError) Is(target error) bool { return target == ErrParentNotActive }

// Unwrap returns the read error for a missing ancestor.
func (e *ParentNotActiveError) Unwrap() error { return e.cause }

// RecordGetter reads one record. Reader and UCP's store satisfy it.
type RecordGetter interface {
	GetRecord(context.Context, string) (*Record, string, error)
}

// sameScope reports whether child keeps p's applications and environments.
func sameScope(p, child Approval) bool {
	return child.Application == p.Application && child.Environment == p.Environment &&
		slices.Equal(child.Applications, p.Applications) && slices.Equal(child.Environments, p.Environments)
}

// recipeOwnerScope reports whether child is a provider-requested recipe
// narrowed to one of p's environments and at most one of p's applications:
// its owner's, for which the credential broker issues.
func recipeOwnerScope(p, child Approval) bool {
	return providerRequestChild(p, child) && child.ProviderRequest.Kind == ProviderRequestRecipe &&
		len(child.Environments) == 0 && len(child.Applications) == 0 &&
		child.Environment != "" && ContainsID(p.EnvironmentIDs(), child.Environment) &&
		(child.Application == "" || ContainsID(p.ApplicationIDs(), child.Application))
}

// ValidateNarrowing reports whether child, expiring at expiresAt, is a narrowed
// copy of parent. The child must name parent, keep the parent's subject,
// submitter, application, environment, the parent's planned Azure environments
// within its own environments, Kubernetes namespaces, template and expansion digests, property
// references, bodies, recipe, provenance and delete-only restriction exactly, carry
// exact parent bounds whose actions and targets are exactly its summaries and
// routes that are parent routes, expire no later than the parent, and wait no longer in the queue. A
// provider-request child of a parent that is not one, or a recipe child of a
// managed-secret parent, instead keeps only the
// parent's subject, submitter, applications, environments and lifetime, and its
// own bounds and Kubernetes namespaces must pass validateProviderRequest. It does not
// check either record's status. A direct record is neither a parent nor a
// child. Violations return database.ErrInvalid.
func ValidateNarrowing(parent *Record, child Approval, expiresAt time.Time) error {
	if parent == nil || child.ParentRecordID == "" || child.ParentRecordID != parent.ID {
		return narrowing("nested record must name its parent")
	}
	p := parent.Approval
	if p.Direct || child.Direct {
		return narrowing("a direct record has no nested records")
	}
	if child.Subject != p.Subject || child.Submitter != p.Submitter || child.CloudEnvironment != p.CloudEnvironment ||
		!slices.Equal(child.PlannedAzureEnvironments, PlannedWithin(p.PlannedAzureEnvironments, child.EnvironmentIDs())) ||
		(!sameScope(p, child) && !recipeOwnerScope(p, child)) {
		return narrowing("nested record must keep its parent's subject, submitter, applications and environments")
	}
	// A provider request is the one nested record whose bounds, recipe and
	// digests are not its parent's: UCP resolved them from the provider's
	// request. It still keeps the parent's subject, lifetime and queue wait,
	// and the parent's scope or, for a recipe, its owner's part of it.
	if providerRequestChild(p, child) {
		if err := validateProviderRequest(p, child); err != nil {
			return err
		}
		return checkLifetime(parent, child, expiresAt)
	}
	if !slices.Equal(child.KubernetesNamespaces, p.KubernetesNamespaces) {
		return narrowing("nested record must keep its parent's Kubernetes namespaces")
	}
	if !reflect.DeepEqual(child.ProviderRequest, p.ProviderRequest) {
		return narrowing("nested record must keep its parent's provider request")
	}
	if !reflect.DeepEqual(child.Recipe, p.Recipe) {
		return narrowing("nested record must keep its parent's recipe")
	}
	if child.NestedDeployment == "" {
		if child.TemplateDigest != p.TemplateDigest || child.ExpansionDigest != p.ExpansionDigest ||
			!reflect.DeepEqual(child.PropertyReferences, p.PropertyReferences) || !reflect.DeepEqual(child.Bodies, p.Bodies) {
			return narrowing("nested record must keep its parent's digests, property references and bodies")
		}
	} else if err := validateNestedDeployment(p, child); err != nil {
		return err
	}
	if !sameProvenance(child.Provenance, p.Provenance) || child.DeleteOnly != p.DeleteOnly {
		return narrowing("nested record must keep its parent's provenance and delete-only restriction")
	}
	if child.RootInputHash != "" {
		return narrowing("nested record must not pin a root input")
	}
	if len(child.Bounds) == 0 || len(p.Bounds) == 0 {
		return narrowing("nested record and its parent require approved pairs")
	}
	for _, bound := range child.Bounds {
		if !slices.Contains(p.Bounds, bound) {
			return narrowing("nested record bounds must be parent bounds")
		}
	}
	for _, route := range child.Routes {
		if !slices.Contains(p.Routes, route) {
			return narrowing("nested record routes must be parent routes")
		}
	}
	if !summarizesBounds(child) {
		return narrowing("nested record actions and targets must summarize its bounds")
	}
	return checkLifetime(parent, child, expiresAt)
}

// PlannedWithin returns the planned Azure environments in environments, in
// order. A nested record keeps exactly its parent's planned environments that
// remain in its scope: all of them unless a recipe narrowed it to one.
func PlannedWithin(planned, environments []string) []string {
	var within []string
	for _, environment := range planned {
		if slices.Contains(environments, environment) {
			within = append(within, environment)
		}
	}
	return within
}

// checkLifetime requires child, expiring at expiresAt, to expire no later
// than parent and to wait no longer in the queue.
func checkLifetime(parent *Record, child Approval, expiresAt time.Time) error {
	p := parent.Approval
	if expiresAt.IsZero() || expiresAt.After(parent.ExpiresAt) {
		return narrowing("nested record must not outlive its parent")
	}
	if p.QueueWaitLimit != nil && (child.QueueWaitLimit == nil || *child.QueueWaitLimit > *p.QueueWaitLimit) {
		return narrowing("nested record must not extend its parent's queue-wait limit")
	}
	return nil
}

// CheckAncestors reads every ancestor of record and requires each to be
// active and unexpired at now, and each record in the chain to narrow its
// parent. It returns the number of ancestors, 0 for a root record. It does not
// check record's own status; callers check record.Active first.
//
// An inactive or missing ancestor returns a *ParentNotActiveError. A cycle, a
// chain deeper than MaxNestingDepth or a child that does not narrow its parent
// returns database.ErrInvalid. Other read errors are returned unchanged, so
// callers fail closed on every error. Ancestors are read after record, with
// the same admission semantics as every other check: a revocation after this
// read applies at the next request or step.
func CheckAncestors(ctx context.Context, records RecordGetter, record *Record, now time.Time) (int, error) {
	if record == nil {
		return 0, &database.ErrInvalid{Message: "execution record is required"}
	}
	seen := map[string]bool{record.ID: true}
	current := record
	depth := 0
	for current.Approval.ParentRecordID != "" {
		depth++
		parentID := current.Approval.ParentRecordID
		if depth > MaxNestingDepth {
			return 0, &database.ErrInvalid{Message: "execution record nesting is too deep"}
		}
		if seen[parentID] {
			return 0, &database.ErrInvalid{Message: "execution record ancestry has a cycle"}
		}
		seen[parentID] = true
		parent, _, err := records.GetRecord(ctx, parentID)
		if errors.Is(err, &database.ErrNotFound{}) {
			return 0, &ParentNotActiveError{ParentRecordID: parentID, cause: err}
		}
		if err != nil {
			return 0, err
		}
		if parent == nil {
			return 0, fmt.Errorf("read execution record %s: no record returned", parentID)
		}
		if err := ValidateNarrowing(parent, current.Approval, current.ExpiresAt); err != nil {
			return 0, err
		}
		if !parent.Active(now) {
			return 0, &ParentNotActiveError{ParentRecordID: parentID, Status: parent.Status}
		}
		current = parent
	}
	return depth, nil
}

// AncestorDenialCode maps a CheckAncestors error to a denial code: an inactive
// or missing ancestor is ExecutionRecordNotActive, an invalid chain is
// GrantScopeExceeded, and any other error is AuthorizationUnavailable.
func AncestorDenialCode(err error) string {
	switch {
	case errors.Is(err, ErrParentNotActive):
		return v1.CodeExecutionRecordNotActive
	case errors.Is(err, &database.ErrInvalid{}):
		return v1.CodeGrantScopeExceeded
	default:
		return v1.CodeAuthorizationUnavailable
	}
}

func narrowing(message string) error { return &database.ErrInvalid{Message: message} }

// NestedDeploymentAction is the permission a planned nested deployment PUT
// maps to.
const NestedDeploymentAction = "Microsoft.Resources/deployments/write"

var pinnedDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// validateNestedDeployment checks a nested deployment record against its
// parent p: the deployment must be a planned deployment write of p, the
// child's own template and expansion digests must be pinned, and its
// property references and bodies must be p's.
func validateNestedDeployment(p, child Approval) error {
	planned := slices.ContainsFunc(p.Routes, func(route ActionTarget) bool {
		return SameID(route.Action, NestedDeploymentAction) && SameID(route.Target, child.NestedDeployment)
	})
	if !planned {
		return narrowing("nested deployment record must name a planned deployment write of its parent")
	}
	if !pinnedDigestPattern.MatchString(child.TemplateDigest) || !pinnedDigestPattern.MatchString(child.ExpansionDigest) {
		return narrowing("nested deployment record requires pinned template and expansion digests")
	}
	for _, ref := range child.PropertyReferences {
		if !slices.Contains(p.PropertyReferences, ref) {
			return narrowing("nested deployment property references must be parent property references")
		}
	}
	for _, body := range child.Bodies {
		if !ContainsBody(p.Bodies, body) {
			return narrowing("nested deployment bodies must be parent bodies")
		}
	}
	return nil
}

// summarizesBounds reports whether a's actions and targets are exactly the
// distinct actions and targets of its bounds.
func summarizesBounds(a Approval) bool {
	var actions, targets []string
	for _, bound := range a.Bounds {
		if !slices.Contains(actions, bound.Action) {
			actions = append(actions, bound.Action)
		}
		if !slices.Contains(targets, bound.Target) {
			targets = append(targets, bound.Target)
		}
	}
	return sameSet(a.Actions, actions) && sameSet(a.Targets, targets)
}

func sameSet(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if !slices.Contains(want, got[i]) || !slices.Contains(got, want[i]) {
			return false
		}
	}
	return true
}
