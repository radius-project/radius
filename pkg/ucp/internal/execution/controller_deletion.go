// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"fmt"
	"net/http"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
)

// DeriveSourceDeletion captures the exact live source and delegates to B's
// inventory-derived delete-only authority. The request supplies no resource IDs,
// bounds, subject or provenance. Current namespace mappings are not consulted.
// Each result preserves B's subject/application/environment inventory partition;
// callers must retain all records rather than selecting one or merging bounds.
//
// The host must serialize the deletion transition with creation admission and
// call RevokeSource before cleanup begins. Derivation deliberately does not
// revoke: retries reuse active delete records. No route or durable lifecycle
// serialization is installed by this adapter.
func (a *ControllerAuthority) DeriveSourceDeletion(ctx context.Context, req *http.Request, source model.ObjectKey) ([]*model.Record, error) {
	prov, err := a.captureDeletionSource(ctx, req, source)
	if err != nil {
		return nil, err
	}
	// Guard every canonical inventory read, including B's post-policy and
	// post-write rechecks. Namespace binding is mandatory even when the
	// optional user overlay skips subject resolution.
	authority := *a.authority
	authority.options.Store = deletionInventory{
		recordStore: authority.options.Store,
		namespace:   prov.Namespace.Name,
	}
	return authority.DeriveDeleteOnly(ctx, prov)
}

// CheckSourceDeletionCallback binds a selected record to the exact live source
// whose coordinator is requesting cleanup. It rejects records for another
// source, even if the same controller may otherwise use that record. It
// requires the exact held root operation anchor; controller polling transport
// must still propagate that anchor rather than infer one from status.
func (a *ControllerAuthority) CheckSourceDeletionCallback(ctx context.Context, source model.ObjectKey, anchor CallbackAnchor, req *http.Request) error {
	prov, err := a.captureDeletionSource(ctx, req, source)
	if err != nil {
		return err
	}
	held, err := a.authority.anchor(ctx, a.component, anchor, req)
	if err != nil {
		return err
	}
	record := held.Record
	if record.Approval.Provenance == nil || record.Approval.Provenance.Ref() != prov.Ref() {
		return denial(v1.CodeGrantScopeExceeded, req, fmt.Errorf("delete record belongs to another source"))
	}
	return a.checkDeletionCallback(ctx, anchor, req)
}

// checkDeletionCallback admits only an inventory-derived delete record. It is
// record-scoped; coordinator adapters must use CheckSourceDeletionCallback to
// additionally bind the record to the source currently being reconciled.
// B rechecks the exact action/target, current inventory, live source, record
// lifetime, trusted callback expansion and current subject policy. A polling
// token alone cannot call this path; B requires the active root operation and
// the caller's exact current lease attempt. Unknown inventory is a denial,
// never successful deletion.
func (a *ControllerAuthority) checkDeletionCallback(ctx context.Context, anchor CallbackAnchor, req *http.Request) error {
	if err := a.authenticateDeletion(ctx, req); err != nil {
		return err
	}
	held, err := a.authority.anchor(ctx, a.component, anchor, req)
	if err != nil {
		return err
	}
	record := held.Record
	approval := record.Approval
	if err := model.CheckSourceBinding(approval, a.component, a.authority.options.Controller.ClusterID); err != nil ||
		approval.Provenance == nil || !approval.DeleteOnly {
		return denial(v1.CodeGrantScopeExceeded, req, err)
	}
	if err := checkDeletionSubject(approval.Subject, approval.Provenance.Namespace.Name); err != nil {
		return denial(v1.CodeInvalidAuthenticationInfo, req, err)
	}
	ctx = context.WithValue(ctx, controllerSourceKey{}, *approval.Provenance)
	if err := a.authority.CheckCallback(ctx, anchor, req); err != nil {
		return err
	}
	return a.authority.recheckAnchor(ctx, anchor, req)
}

// RevokeSource ends records for a live Radius source UID through the canonical
// Store.RevokeObject scan, including records that name that UID as an owner.
// It grants no cleanup authority for descendant sources: each inventory remains
// bound to its originating source UID and needs separate deletion derivation.
//
// This is an explicit host-observed lifecycle transition, not part of derive or
// polling retries. Repeating it revokes new delete-only records as well. A host
// must persist/serialize that transition across restarts and handle disappeared
// owners through trusted lifecycle observation; live capture fails closed when
// a source or owner has already disappeared. No such observer is installed here.
func (a *ControllerAuthority) RevokeSource(ctx context.Context, req *http.Request, source model.ObjectKey) ([]string, error) {
	prov, err := a.captureDeletionSource(ctx, req, source)
	if err != nil {
		return nil, err
	}
	revoker, ok := a.authority.options.Store.(interface {
		RevokeObject(context.Context, string, model.NamespaceKey, string) ([]string, error)
	})
	if !ok {
		return nil, denial(v1.CodeAuthorizationUnavailable, req, fmt.Errorf("source revocation store is unavailable"))
	}
	ended, err := revoker.RevokeObject(ctx, prov.ClusterID, prov.Namespace, prov.Source.UID)
	if err != nil {
		return ended, denial(v1.CodeAuthorizationUnavailable, req, err)
	}
	return ended, nil
}

func (a *ControllerAuthority) authenticateDeletion(ctx context.Context, req *http.Request) error {
	if err := a.authority.enabled(); err != nil {
		return err
	}
	if _, ok := (controllerIdentities{component: a.component}).Component(ctx); !ok {
		return denial(v1.CodeInvalidAuthenticationInfo, req, nil)
	}
	return nil
}

func (a *ControllerAuthority) captureDeletionSource(ctx context.Context, req *http.Request, source model.ObjectKey) (model.Provenance, error) {
	if err := a.authenticateDeletion(ctx, req); err != nil {
		return model.Provenance{}, err
	}
	if source.Group != "radapp.io" || (source.Kind != "DeploymentTemplate" && source.Kind != "DeploymentResource") {
		return model.Provenance{}, denial(v1.CodeGrantScopeExceeded, req, fmt.Errorf("unsupported controller source type"))
	}
	if a.sourceAdmission.IsControllerSourceNamespace(source.Namespace) {
		return model.Provenance{}, denial(v1.CodeAdmissionPolicyDenied, req, nil)
	}
	prov, err := a.sources.CaptureSource(ctx, source)
	if err != nil {
		return model.Provenance{}, denial(sourceErrorCode(err), req, err)
	}
	if err := prov.Validate(); err != nil {
		return model.Provenance{}, denial(v1.CodeGrantScopeExceeded, req, err)
	}
	if prov.Source != source || prov.ClusterID != a.authority.options.Controller.ClusterID {
		return model.Provenance{}, denial(v1.CodeGrantScopeExceeded, req, fmt.Errorf("live reader returned another source or cluster"))
	}
	if err := a.sources.VerifySource(ctx, prov); err != nil {
		return model.Provenance{}, denial(sourceErrorCode(err), req, err)
	}
	reader, ok := a.sources.(DeletingSourceReader)
	if !ok {
		return model.Provenance{}, denial(v1.CodeAuthorizationUnavailable, req, fmt.Errorf("trusted terminating-source reader is unavailable"))
	}
	ref, err := reader.CaptureDeletingSource(ctx, source)
	if err != nil {
		return model.Provenance{}, denial(sourceErrorCode(err), req, err)
	}
	if err := ref.Validate(); err != nil || ref != prov.Ref() {
		return model.Provenance{}, denial(v1.CodeGrantScopeExceeded, req, fmt.Errorf("terminating-source read differs from captured provenance"))
	}
	return prov, nil
}

// deletionInventory delegates all storage and fence behavior to B. It only
// enforces the controller's namespace-principal contract on returned outputs.
type deletionInventory struct {
	recordStore
	namespace string
}

func (s deletionInventory) ListOwnedOutputs(ctx context.Context, source model.SourceRef) ([]model.OwnedOutput, error) {
	outputs, err := s.recordStore.ListOwnedOutputs(ctx, source)
	if err != nil {
		return nil, err
	}
	for _, output := range outputs {
		if err := checkDeletionSubject(output.Subject, s.namespace); err != nil {
			return nil, &database.ErrInvalid{Message: err.Error()}
		}
	}
	return outputs, nil
}

func checkDeletionSubject(subject, namespace string) error {
	principal, err := decodeSubject(subject)
	if err != nil {
		return err
	}
	if !namespacePrincipal(principal) || *principal.Subject != namespace {
		return fmt.Errorf("inventory subject differs from the live source namespace")
	}
	return nil
}
