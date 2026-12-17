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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/authorization"
)

// ErrNoOwnedOutputs means a source has no inventoried outputs to delete.
var ErrNoOwnedOutputs = errors.New("execution source has no owned outputs")

// deriveAttempts bounds retries when the inventory changes during derivation.
const deriveAttempts = 3

// ControllerSources configures the one component allowed to submit
// source-bound records. Component and ClusterID come from trusted UCP
// configuration, never from a request. Verifier is the trusted live check of
// a record's source; this layer installs none.
type ControllerSources struct {
	Component string
	ClusterID string
	Verifier  model.SourceVerifier
}

// Validate reports whether c can enable source records for a runtime whose
// deployment engine is submitter. A nil c is valid and disables them.
func (c *ControllerSources) Validate(submitter string) error {
	return c.validate(submitter)
}

func (c *ControllerSources) validate(submitter string) error {
	if c == nil {
		return nil
	}
	if !model.ValidComponentName(c.Component) || c.Component == submitter || c.Verifier == nil {
		return fmt.Errorf("controller sources require a canonical component distinct from the submitter and a verifier")
	}
	if err := model.ValidateNamespace(c.ClusterID, model.NamespaceKey{Name: "default", UID: "00000000-0000-4000-8000-000000000000"}); err != nil {
		return fmt.Errorf("controller sources require a valid cluster ID: %w", err)
	}
	return nil
}

func (c *ControllerSources) names() (string, string) {
	if c == nil {
		return "", ""
	}
	return c.Component, c.ClusterID
}

// creationVerifier is the live check for creation work: it also refuses a
// terminating source or namespace, as LoadDeploymentInputs does at issuance.
type creationVerifier interface {
	VerifyCreationSource(context.Context, model.Provenance) error
}

// checkSource enforces provenance for a stored approval. A controller record
// must carry valid provenance for the configured cluster and its source and
// verified owners must be unchanged; any other record must carry none. It
// never writes. A changed source is ExecutionRecordNotActive (future work is
// invalid, never rebound), a binding violation is GrantScopeExceeded and a
// failed live read is AuthorizationUnavailable.
func checkSource(ctx context.Context, controller *ControllerSources, approval model.Approval, method, target string) error {
	component, clusterID := controller.names()
	if err := model.CheckSourceBinding(approval, component, clusterID); err != nil {
		return deny(v1.CodeGrantScopeExceeded, method, target, err)
	}
	if approval.Provenance == nil {
		return nil
	}
	verify := controller.Verifier.VerifySource
	if model.PolicyBound(approval) {
		// Creation work is admitted only while issuance would still accept the
		// source: a terminating template or namespace refuses it. Delete-only
		// work keeps the generic check, which cleanup needs.
		creation, ok := controller.Verifier.(creationVerifier)
		if !ok {
			return deny(v1.CodeAuthorizationUnavailable, method, target, errors.New("the source verifier cannot check creation state"))
		}
		verify = creation.VerifyCreationSource
	}
	if err := verify(ctx, *approval.Provenance); err != nil {
		if errors.Is(err, model.ErrSourceChanged) {
			return deny(v1.CodeExecutionRecordNotActive, method, target, err)
		}
		return deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	return nil
}

// checkDeleteOnly re-derives a delete-only record's authority from the
// current inventory at admission, using the evaluator every holder check
// shares: each check must delete a deletable owned output of the record's
// source.
func checkDeleteOnly(ctx context.Context, inventory model.OwnedOutputGetter, approval model.Approval, checks []authorization.Check, method, target string) error {
	if !approval.DeleteOnly {
		return nil
	}
	for _, check := range checks {
		err := model.CheckWorkScope(ctx, inventory, approval, check.Permission, check.Target)
		switch {
		case errors.Is(err, model.ErrOutsideBounds):
			return deny(v1.CodeGrantScopeExceeded, method, target, err)
		case err != nil:
			return deny(v1.CodeAuthorizationUnavailable, method, target, err)
		}
	}
	return nil
}

// DeleteOnlyDigest pins a delete-only record to its exact resource IDs.
func DeleteOnlyDigest(resourceIDs []string) string {
	ids := slices.Clone(resourceIDs)
	slices.Sort(ids)
	sum := sha256.Sum256([]byte(strings.Join(ids, "\n")))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// DeriveDeleteOnly returns active delete-only records for the outputs
// inventoried for prov's source. Its only bounds are the catalog's delete
// check on each inventoried resource ID; it has no recipe and approves no
// other action or target. It derives bounds without the namespace principal's
// role assignments, even after its effective permissions narrow, but prov must
// be valid for the configured cluster,
// the source and owners must be unchanged, and, when the user overlay is on,
// each recorded subject must still be permitted to delete its outputs. Outputs
// are partitioned by subject, application and environment, with one record per
// partition, so changes between reconciles do not prevent cleanup.
//
// Derivation is deterministic. A repeat while the record is active returns
// those records; concurrent calls can each create records, but all such records
// carry identical delete-only bounds, so a duplicate grants nothing more.
// A new record is created only if, after the write, the inventory still holds
// exactly the derived resources; otherwise it is revoked and derivation is
// retried.
func (a *Authority) DeriveDeleteOnly(ctx context.Context, prov model.Provenance) ([]*model.Record, error) {
	const method = http.MethodDelete
	target := prov.Source.Name
	if err := a.enabled(); err != nil {
		return nil, err
	}
	controller := a.options.Controller
	if controller == nil {
		return nil, deny(v1.CodeAuthorizationFailed, method, target, nil)
	}
	if err := prov.Validate(); err != nil {
		return nil, deny(v1.CodeGrantScopeExceeded, method, target, err)
	}
	for range deriveAttempts {
		records, err := a.deriveDeleteOnly(ctx, prov)
		if errors.Is(err, errInventoryChanged) {
			continue
		}
		return records, err
	}
	return nil, deny(v1.CodeAuthorizationUnavailable, method, target, errInventoryChanged)
}

func (a *Authority) deriveDeleteOnly(ctx context.Context, prov model.Provenance) ([]*model.Record, error) {
	const method = http.MethodDelete
	target := prov.Source.Name
	controller := a.options.Controller
	approvals, err := a.deleteOnlyApprovals(ctx, prov)
	if err != nil {
		return nil, err
	}
	var records []*model.Record
	for _, approval := range approvals {
		checks := make([]authorization.Check, len(approval.Bounds))
		for i, bound := range approval.Bounds {
			checks[i] = authorization.Check{Permission: bound.Action, Target: bound.Target}
		}
		if err := checkSource(ctx, controller, approval, method, target); err != nil {
			return nil, err
		}
		principal, err := decodeSubject(approval.Subject)
		if err != nil {
			return nil, deny(v1.CodeInvalidAuthenticationInfo, method, target, err)
		}
		if _, err := CheckUser(ctx, a.options.Policy, func() (authorization.Identity, error) {
			return resolveSubject(ctx, a.options.Subjects, principal, approval.Subject, method, target)
		}, userChecks(checks), method, target); err != nil {
			return nil, err
		}
		admit := func(ctx context.Context, _ model.Approval) error {
			if err := checkSource(ctx, controller, approval, method, target); err != nil {
				return err
			}
			current, err := a.deleteOnlyApprovals(ctx, prov)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(current, approvals) {
				return errInventoryChanged
			}
			return nil
		}
		// Revalidate the source and the whole inventory-derived approval after
		// policy evaluation, including when an existing cleanup record is reused.
		record, _, err := a.options.Store.FindActiveRecord(ctx, approval)
		switch {
		case err == nil:
			err = admit(ctx, approval)
		case errors.Is(err, &database.ErrNotFound{}):
			record, _, err = a.options.Store.CreateSourceRecord(ctx, approval, 0, a.options.Now().Add(DefaultLifetime), admit)
		}
		var denied *authz.DeniedError
		switch {
		case err == nil:
			records = append(records, record)
		case errors.Is(err, errInventoryChanged):
			return nil, err
		case errors.As(err, &denied):
			return nil, err
		case errors.Is(err, &database.ErrInvalid{}):
			return nil, deny(v1.CodeGrantScopeExceeded, method, target, err)
		default:
			return nil, deny(v1.CodeAuthorizationUnavailable, method, target, err)
		}
	}
	return records, nil
}

var errInventoryChanged = errors.New("owned-output inventory changed during derivation")

// deleteOnlyApprovals derives the delete-only approvals for prov from the
// current inventory. It does not check the source or policy.
func (a *Authority) deleteOnlyApprovals(ctx context.Context, prov model.Provenance) ([]model.Approval, error) {
	const method = http.MethodDelete
	target := prov.Source.Name
	outputs, err := a.options.Store.ListOwnedOutputs(ctx, prov.Ref())
	switch {
	// A fence fault wraps its cause, which may be ErrInvalid, but it is an
	// unavailable check rather than a lack of cleanup authority.
	case errors.Is(err, model.ErrFenceUnavailable):
		return nil, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	case errors.Is(err, &database.ErrInvalid{}):
		return nil, deny(v1.CodeGrantScopeExceeded, method, target, err)
	case err != nil:
		return nil, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	case len(outputs) == 0:
		return nil, deny(v1.CodeGrantScopeExceeded, method, target, ErrNoOwnedOutputs)
	}
	slices.SortFunc(outputs, func(x, y model.OwnedOutput) int { return strings.Compare(x.ResourceID, y.ResourceID) })
	type partition struct {
		subject, application, environment string
	}
	partitions := map[partition]int{}
	var approvals []model.Approval
	var deleted [][]string
	for _, out := range outputs {
		key := partition{out.Subject, strings.ToLower(out.Application), strings.ToLower(out.Environment)}
		index, ok := partitions[key]
		if !ok {
			index = len(approvals)
			partitions[key] = index
			approvals = append(approvals, model.Approval{
				Subject: out.Subject, Submitter: a.options.Controller.Component, Application: out.Application,
				Environment: out.Environment, Provenance: &prov, DeleteOnly: true,
			})
			deleted = append(deleted, nil)
		}
		approval := &approvals[index]
		// A cloud output is deleted by its inventory ID alone, even when its
		// environment no longer exists: the inventory, not the environment's
		// current cloud scope, is the cleanup authority.
		route := Route{Method: method, Path: out.ResourceID}
		mapped, err := planRoute(a.options.Catalog, route)
		if err != nil || len(mapped) != 1 || !model.IsDeleteAction(mapped[0].Permission) ||
			(mapped[0].Target != out.ResourceID && !(isCloudPath(out.ResourceID) && mapped[0].Target == strings.ToLower(out.ResourceID))) {
			return nil, deny(v1.CodeGrantScopeExceeded, method, target, err)
		}
		credentials, err := cloudUserChecks(a.options.Catalog, []Route{route})
		if err != nil {
			return nil, deny(v1.CodeGrantScopeExceeded, method, target, err)
		}
		check := mapped[0]
		planned := model.ActionTarget{Action: check.Permission, Target: check.Target}
		// Every delete-only route is a delete request the record plans; the
		// credential use a cloud delete needs is a bound, not a route.
		if !slices.Contains(approval.Routes, planned) {
			approval.Routes = append(approval.Routes, planned)
		}
		deleted[index] = append(deleted[index], check.Target)
		for _, check := range append([]authorization.Check{check}, credentials...) {
			bound := model.ActionTarget{Action: check.Permission, Target: check.Target}
			if slices.Contains(approval.Bounds, bound) {
				continue
			}
			approval.Bounds = append(approval.Bounds, bound)
			if !slices.Contains(approval.Targets, check.Target) {
				approval.Targets = append(approval.Targets, check.Target)
			}
			if !slices.Contains(approval.Actions, check.Permission) {
				approval.Actions = append(approval.Actions, check.Permission)
			}
		}
	}
	for i := range approvals {
		approvals[i].TemplateDigest = DeleteOnlyDigest(deleted[i])
	}
	return approvals, nil
}
