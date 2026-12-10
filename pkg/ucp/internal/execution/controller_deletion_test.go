// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	api "github.com/radius-project/radius/pkg/ucp/api/authorization/v20250801preview"
	"github.com/stretchr/testify/require"
)

type c4SourceFixture struct {
	*controllerSourceFixture
	terminating   bool
	deletingErr   error
	deletingRef   *model.SourceRef
	deletingCalls int
}

func (s *c4SourceFixture) CaptureDeletingSource(_ context.Context, key model.ObjectKey) (model.SourceRef, error) {
	s.deletingCalls++
	if s.deletingErr != nil {
		return model.SourceRef{}, s.deletingErr
	}
	if !s.terminating || key != s.prov.Source {
		return model.SourceRef{}, fmt.Errorf("%w: source is not terminating or identity changed", model.ErrSourceChanged)
	}
	if s.deletingRef != nil {
		return *s.deletingRef, nil
	}
	return s.prov.Ref(), nil
}

func c4Authority(t *testing.T) (*authorityFixture, *ControllerAuthority, *c4SourceFixture, context.Context) {
	t.Helper()
	f, _ := newAuthorityFixture(t)
	source := &c4SourceFixture{controllerSourceFixture: &controllerSourceFixture{prov: sourceProvenance()}, terminating: true}
	a, _ := newControllerAdapter(t, f, source.controllerSourceFixture, func(context.Context) (NamespacePolicySnapshot, error) {
		return NamespacePolicySnapshot{}, errors.New("mapping removed or unavailable")
	}, authz.Options{})
	a.sources = source
	ctx := authz.WithIdentity(t.Context(), authz.Identity{Component: "controller", Namespace: "radius-system"})
	return f, a, source, ctx
}

func c4Owned(t *testing.T, f *authorityFixture, source *c4SourceFixture) *model.OwnedOutput {
	t.Helper()
	approval := sourceApproval(source.prov)
	subject, err := encodeSubject(namespaceIdentity(source.prov.Namespace.Name).Principal)
	require.NoError(t, err)
	approval.Subject, approval.Application, approval.Environment = subject, f.bounds.Application, f.bounds.Environment
	approval.Submitter = adapterControllerComponent
	return recordOutput(t, f.store, approval, ownedResource)
}

func c4DeleteRequest() *http.Request {
	return httptest.NewRequest(http.MethodDelete, authorityTarget, nil)
}

func c4DeriveSingle(t *testing.T, a *ControllerAuthority, ctx context.Context, req *http.Request, source model.ObjectKey) (*model.Record, error) {
	t.Helper()
	records, err := a.DeriveSourceDeletion(ctx, req, source)
	if err != nil {
		require.Empty(t, records, "failed derivation must not return partial authority")
		return nil, err
	}
	require.Len(t, records, 1)
	return records[0], nil
}

func TestC4DeletionCallbackBindsCoordinatorSource(t *testing.T) {
	for _, suite := range []struct {
		name    string
		changes []string
	}{
		{"source", []string{"same", "another source", "another namespace", "source unavailable", "PUT", "broader target", "pending inventory"}},
		{"record", []string{"creation record", "missing record", "source changed", "source unavailable", "pending inventory", "unknown output", "policy denied", "revoked record", "unavailable expansion", "malformed subject", "foreign namespace"}},
		{"anchor", []string{"held", "missing", "stale attempt", "stale generation", "queued", "child", "wrong holder", "expired lease", "completed"}},
	} {
		for _, change := range suite.changes {
			t.Run(suite.name+"/"+change, func(t *testing.T) {
				f, a, source, ctx := c4Authority(t)
				out := c4Owned(t, f, source)
				record, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
				require.NoError(t, err)
				f.bounds = deleteOnlyBounds(f)
				anchor := rootAnchor(t, f.store, record.ID)
				req, code := c4DeleteRequest(), v1.CodeGrantScopeExceeded
				if suite.name == "anchor" {
					code = v1.CodeOperationNotAssigned
				}
				switch change {
				case "another source":
					source.prov.Source.Name, source.prov.Source.UID = "other", "77777777-7777-4777-8777-777777777777"
				case "another namespace":
					source.prov.Namespace.UID = ownerUID
				case "source changed":
					source.fail(model.ErrSourceChanged)
					code = v1.CodeExecutionRecordNotActive
				case "source unavailable":
					if suite.name == "record" {
						source.fail(errUnavailable)
					} else {
						source.err = errUnavailable
					}
					code = v1.CodeAuthorizationUnavailable
				case "PUT":
					req = authorityRequest()
				case "broader target":
					req = httptest.NewRequest(http.MethodDelete, nestedOther, nil)
				case "pending inventory":
					w := claimWrite(t, f.store, sourceApproval(source.prov), ownedWrite, ownedResource)
					w.prepare(t, f.store, ownedResource)
				case "creation record":
					anchor = rootAnchor(t, f.store, out.Evidence.RecordID)
				case "missing record":
					anchor.Envelope.RecordID, code = ownerUID, v1.CodeOperationNotAssigned
				case "unknown output":
					require.NoError(t, f.store.db.Delete(ctx, mustKey(t, ownedResource)))
				case "policy denied":
					f.denied, code = true, v1.CodeAuthorizationFailed
				case "revoked record":
					_, err := a.RevokeSource(ctx, c4DeleteRequest(), source.prov.Source)
					require.NoError(t, err)
					code = v1.CodeExecutionRecordNotActive
				case "unavailable expansion":
					f.workErr, code = errUnavailable, v1.CodeAuthorizationUnavailable
				case "malformed subject", "foreign namespace":
					record.Approval.Subject = "not-json"
					if change == "foreign namespace" {
						record.Approval.Subject, err = encodeSubject(namespaceIdentity("another-namespace").Principal)
						require.NoError(t, err)
					}
					storeRecord(t, f.store, *record)
					code = v1.CodeInvalidAuthenticationInfo
				case "missing":
					anchor = CallbackAnchor{}
				case "stale attempt":
					anchor.Attempt.ID = ownerUID
				case "stale generation":
					anchor.Attempt.Generation++
				case "queued":
					anchor.Envelope = queueAs(t, f.store, record.ID, adapterControllerComponent)
				case "child":
					anchor = claimAs(t, f.store, record.ID, adapterControllerComponent, anchor.Envelope.OperationID)
				case "wrong holder":
					anchor = claimAs(t, f.store, record.ID, worker, "")
				case "expired lease":
					*f.now = f.now.Add(DefaultLeaseDuration)
				case "completed":
					read := stored(t, f.store, anchor.Envelope)
					_, err := f.store.TransitionOperation(ctx, record.ID, read.Operation.ID, read.ETag, model.OperationSucceeded, nil)
					require.NoError(t, err)
				}
				if change == "another source" || change == "another namespace" {
					require.NoError(t, source.prov.Validate(), "the fixture must reach source-to-record binding")
					require.NoError(t, a.checkDeletionCallback(ctx, anchor, req),
						"record-scoped admission alone does not bind the requesting coordinator")
				}
				before := len(f.callbacks)
				if suite.name == "record" {
					err = a.checkDeletionCallback(ctx, anchor, req)
				} else {
					err = a.CheckSourceDeletionCallback(ctx, source.prov.Source, anchor, req)
				}
				if change == "same" || change == "held" {
					require.NoError(t, err)
				} else {
					requireAuthorityCode(t, err, code)
				}
				if suite.name == "anchor" {
					if change == "held" {
						require.Greater(t, len(f.callbacks), before, "positive admission uses real B callback checks")
					} else {
						require.Len(t, f.callbacks, before, "unheld anchors cannot reach trusted expansion")
					}
				}
			})
		}
	}
}

func TestC4InventoryDeletionAndRetry(t *testing.T) {
	f, a, source, ctx := c4Authority(t)
	out := c4Owned(t, f, source)
	ended, err := a.RevokeSource(ctx, c4DeleteRequest(), source.prov.Source)
	require.NoError(t, err)
	require.Equal(t, []string{out.Evidence.RecordID}, ended)

	record, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
	require.NoError(t, err, "cleanup needs no current mapping")
	require.True(t, record.Approval.DeleteOnly)
	require.Equal(t, []model.ActionTarget{{Action: ownedDelete, Target: ownedResource}}, record.Approval.Bounds)
	require.Equal(t, []string{ownedResource}, record.Approval.Targets)
	require.Nil(t, record.Approval.Recipe)
	again, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
	require.NoError(t, err)
	require.Equal(t, record.ID, again.ID, "derivation must not revoke fresh delete authority")

	f.bounds = deleteOnlyBounds(f)
	anchor := rootAnchor(t, f.store, record.ID)
	require.NoError(t, a.checkDeletionCallback(ctx, anchor, c4DeleteRequest()))
	requireAuthorityCode(t, a.CheckCallback(ctx, anchor, c4DeleteRequest()), v1.CodeAuthorizationUnavailable)
	a.mappings = func(context.Context) (NamespacePolicySnapshot, error) {
		return NamespacePolicySnapshot{Policy: &authz.NamespacePolicy{}, PolicyGeneration: 1}, nil
	}
	requireAuthorityCode(t, a.CheckCallback(ctx, anchor, c4DeleteRequest()), v1.CodeExecutionRecordNotActive)
	requireAuthorityCode(t, a.CheckNamespace(ctx, record.Approval), v1.CodeGrantScopeExceeded)
	requireAuthorityCode(t, a.checkDeletionCallback(ctx, anchor, authorityRequest()), v1.CodeGrantScopeExceeded)
	requireAuthorityCode(t, a.checkDeletionCallback(ctx, anchor, httptest.NewRequest(http.MethodDelete, nestedOther, nil)), v1.CodeGrantScopeExceeded)
}

func TestC4EditableSourceSnapshotCannotChooseDeletionTargets(t *testing.T) {
	for _, kind := range []string{"DeploymentTemplate", "DeploymentResource"} {
		t.Run(kind, func(t *testing.T) {
			f, a, source, ctx := c4Authority(t)
			source.prov.Source.Kind = kind
			c4Owned(t, f, source)
			// A spec edit changes the live snapshot but not the inventory origin.
			// Neither the new snapshot nor request JSON supplies deletion targets.
			source.prov.Snapshot.Generation++
			source.prov.Snapshot.SpecDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			f.workErr = errors.New("creation expansion must not be used for deletion")
			req := httptest.NewRequest(http.MethodDelete, authorityTarget, strings.NewReader(
				`{"spec":{"id":"/forged/spec"},"status":{"id":"/forged/status","outputResources":["/forged/output"]}}`))
			record, err := c4DeriveSingle(t, a, ctx, req, source.prov.Source)
			require.NoError(t, err)
			require.Equal(t, source.prov.Snapshot, record.Approval.Provenance.Snapshot)
			require.Equal(t, []string{ownedResource}, record.Approval.Targets)
			require.Equal(t, []model.ActionTarget{{Action: ownedDelete, Target: ownedResource}}, record.Approval.Bounds)
		})
	}
}

func TestC4DeletionPreservesInventoryPartitions(t *testing.T) {
	for _, field := range []string{"application", "environment"} {
		for _, mode := range []api.UserAuthorizationMode{api.UserAuthorizationModeDisabled, api.UserAuthorizationModeDryRun, api.UserAuthorizationModeEnforce} {
			t.Run(field+"/"+string(mode), func(t *testing.T) {
				f, a, source, ctx := c4Authority(t)
				first := c4Owned(t, f, source)
				approval := sourceApproval(source.prov)
				approval.Subject, approval.Application, approval.Environment = first.Subject, first.Application, first.Environment
				approval.Submitter = adapterControllerComponent
				if field == "application" {
					approval.Application += "2"
				} else {
					approval.Environment += "2"
				}
				second := recordOutput(t, f.store, approval, ownedResource+"2")
				f.mode = mode

				records, err := a.DeriveSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source)
				require.NoError(t, err)
				require.Len(t, records, 2, "return every historical approval partition")
				outputs := map[string]*model.OwnedOutput{first.ResourceID: first, second.ResourceID: second}
				ids := map[string]string{}
				for _, record := range records {
					require.Len(t, record.Approval.Targets, 1)
					target := record.Approval.Targets[0]
					output, ok := outputs[target]
					require.True(t, ok)
					require.Equal(t, output.Application, record.Approval.Application)
					require.Equal(t, output.Environment, record.Approval.Environment)
					require.Equal(t, source.prov.Ref(), record.Approval.Provenance.Ref())
					require.Equal(t, []model.ActionTarget{{Action: ownedDelete, Target: target}}, record.Approval.Bounds)
					require.Equal(t, record.Approval.Bounds, record.Approval.Routes)
					ids[target] = record.ID
					f.bounds = approvedBounds(record.Approval)
					anchor := rootAnchor(t, f.store, record.ID)
					require.NoError(t, a.CheckSourceDeletionCallback(ctx, source.prov.Source, anchor,
						httptest.NewRequest(http.MethodDelete, target, nil)))
					for other := range outputs {
						if other != target {
							requireAuthorityCode(t, a.CheckSourceDeletionCallback(ctx, source.prov.Source, anchor,
								httptest.NewRequest(http.MethodDelete, other, nil)), v1.CodeGrantScopeExceeded)
						}
					}
				}
				retried, err := a.DeriveSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source)
				require.NoError(t, err)
				require.Len(t, retried, 2)
				for _, record := range retried {
					require.Equal(t, ids[record.Approval.Targets[0]], record.ID)
				}
			})
		}
	}
}

func TestC4RevocationDoesNotTransferDescendantInventory(t *testing.T) {
	f, a, source, ctx := c4Authority(t)
	parent := c4Owned(t, f, source)
	child := withSource(source.prov, "child", "77777777-7777-4777-8777-777777777777")
	child.Owners = append([]model.ObjectKey{source.prov.Source}, child.Owners...)
	approval := sourceApproval(child)
	approval.Subject, approval.Application, approval.Environment = parent.Subject, parent.Application, parent.Environment
	approval.Submitter = adapterControllerComponent
	childOutput := recordOutput(t, f.store, approval, strings.ToLower(nestedOther))
	ended, err := a.RevokeSource(ctx, c4DeleteRequest(), source.prov.Source)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{parent.Evidence.RecordID, childOutput.Evidence.RecordID}, ended)
	record, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
	require.NoError(t, err)
	require.Equal(t, []string{ownedResource}, record.Approval.Targets, "owner revocation cannot adopt descendant inventory")
}

func TestC4InitialDeletionRequiresTerminatingSource(t *testing.T) {
	for _, path := range []string{"derive", "revoke", "callback", "begin"} {
		for _, change := range []string{"live", "unavailable", "no reader", "another source", "another namespace", "another cluster"} {
			t.Run(path+"/"+change, func(t *testing.T) {
				f, a, source, ctx := c4Authority(t)
				c4Owned(t, f, source)
				record, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
				require.NoError(t, err)
				f.bounds = approvedBounds(record.Approval)
				anchor := rootAnchor(t, f.store, record.ID)
				before := activeRecords(t, f.store)
				b := &c4DeletionBackend{store: f.store, finalizer: true}
				code := v1.CodeExecutionRecordNotActive
				switch change {
				case "live":
					source.terminating = false
				case "unavailable":
					source.deletingErr, code = errUnavailable, v1.CodeAuthorizationUnavailable
				case "no reader":
					a.sources = struct{ ControllerSourceReader }{source}
					code = v1.CodeAuthorizationUnavailable
				case "another source", "another namespace", "another cluster":
					ref := source.prov.Ref()
					switch change {
					case "another source":
						ref.Source.UID = "77777777-7777-4777-8777-777777777777"
					case "another namespace":
						ref.Namespace.UID = "77777777-7777-4777-8777-777777777777"
					case "another cluster":
						ref.ClusterID = "foreign"
					}
					source.deletingRef, code = &ref, v1.CodeGrantScopeExceeded
				}
				switch path {
				case "derive":
					_, err = a.DeriveSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source)
				case "revoke":
					_, err = a.RevokeSource(ctx, c4DeleteRequest(), source.prov.Source)
				case "callback":
					err = a.CheckSourceDeletionCallback(ctx, source.prov.Source, anchor, c4DeleteRequest())
				case "begin":
					_, err = a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, &c4DeletionLifecycle{backend: b})
				}
				requireAuthorityCode(t, err, code)
				require.ElementsMatch(t, before, activeRecords(t, f.store))
				require.Empty(t, b.state.Phase, "no durable deletion begins")
				require.True(t, b.finalizer)
			})
		}
	}
}

func TestC4DeletionIdentityAndInventoryFailures(t *testing.T) {
	for _, name := range []string{
		"no inventory", "source recreated", "namespace recreated", "wrong cluster", "wrong captured source",
		"source changed", "owner missing", "source unavailable", "capture unavailable",
		"pending create", "ambiguous create", "policy unavailable", "policy denied", "foreign subject", "non-namespace subject", "malformed subject",
	} {
		t.Run(name, func(t *testing.T) {
			f, a, source, ctx := c4Authority(t)
			c4Owned(t, f, source)
			requested := source.prov.Source
			code := v1.CodeGrantScopeExceeded
			switch name {
			case "no inventory":
				require.NoError(t, f.store.db.Delete(ctx, mustKey(t, ownedResource)))
			case "source recreated":
				source.prov.Source.UID = ownerUID
				requested = source.prov.Source
			case "namespace recreated":
				source.prov.Namespace.UID = ownerUID
			case "wrong cluster":
				source.prov.ClusterID = "another-cluster"
			case "wrong captured source":
				source.prov.Source.Name = "another"
			case "source changed", "owner missing":
				source.fail(model.ErrSourceChanged)
				code = v1.CodeExecutionRecordNotActive
			case "source unavailable":
				source.fail(errors.New("kubernetes unavailable"))
				code = v1.CodeAuthorizationUnavailable
			case "capture unavailable":
				source.err = errors.New("kubernetes unavailable")
				code = v1.CodeAuthorizationUnavailable
			case "pending create", "ambiguous create":
				entry := entryOf(t, f.store, ownedResource)
				entry.Pending = &model.PendingCreate{
					InventoryHolder: model.InventoryHolder{
						RecordID: sourceUID, OperationID: ownerUID, AttemptID: sourceUID,
						Generation: 1, Component: worker,
					},
					ID: sourceUID, PreparedAt: *f.now,
				}
				if name == "ambiguous create" {
					entry.Owned = nil
				}
				require.NoError(t, entry.Validate(), "exercise valid pending inventory, not malformed storage")
				require.NoError(t, f.store.db.Save(ctx, &database.Object{
					Metadata: database.Metadata{ID: mustKey(t, ownedResource)}, Data: entry,
				}))
			case "policy unavailable":
				f.policyErr = errors.New("policy unavailable")
				code = v1.CodeAuthorizationUnavailable
			case "policy denied":
				f.denied = true
				code = v1.CodeAuthorizationFailed
			case "foreign subject", "non-namespace subject", "malformed subject":
				entry := entryOf(t, f.store, ownedResource)
				principal := namespaceIdentity("another-namespace").Principal
				if name == "non-namespace subject" {
					principal = f.identity.Principal
				}
				subject, err := encodeSubject(principal)
				require.NoError(t, err)
				if name == "malformed subject" {
					subject = "not-a-subject"
				}
				entry.Owned.Subject = subject
				require.NoError(t, f.store.db.Save(ctx, &database.Object{
					Metadata: database.Metadata{ID: mustKey(t, ownedResource)}, Data: entry,
				}))
				code = v1.CodeGrantScopeExceeded
			}
			record, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), requested)
			require.Nil(t, record)
			requireAuthorityCode(t, err, code)
			for _, id := range activeRecords(t, f.store) {
				record, _, err := f.store.GetRecord(ctx, id)
				require.NoError(t, err)
				require.False(t, record.Approval.DeleteOnly)
			}
		})
	}
}

func TestC4DeletionRequiresAuthenticatedEnforcement(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			f, a, source, _ := c4Authority(t)
			out := c4Owned(t, f, source)
			a.authority.options.ComponentMode = mode
			for _, ctx := range []context.Context{
				t.Context(),
				authz.WithIdentity(t.Context(), authz.Identity{Component: "controller", Namespace: "other"}),
			} {
				_, deriveErr := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
				_, revokeErr := a.RevokeSource(ctx, c4DeleteRequest(), source.prov.Source)
				callbackErr := a.checkDeletionCallback(ctx, CallbackAnchor{}, c4DeleteRequest())
				for _, err := range []error{deriveErr, revokeErr, callbackErr} {
					if mode != authz.ModeEnforce {
						require.ErrorIs(t, err, ErrEnforcementDisabled)
					} else {
						requireAuthorityCode(t, err, v1.CodeInvalidAuthenticationInfo)
					}
				}
				require.Equal(t, model.RecordActive, recordStatus(t, f.store, out.Evidence.RecordID))
			}
		})
	}
}

func TestC4RevocationResumesFailures(t *testing.T) {
	for _, failure := range []string{"source cascade", "source record", "namespace cascade"} {
		t.Run(failure, func(t *testing.T) {
			f, a, source, ctx := c4Authority(t)
			if failure == "namespace cascade" {
				c4Owned(t, f, source)
			}
			w := claimWrite(t, f.store, sourceApproval(source.prov), ownedWrite, ownedResource)
			db := f.store.db
			fault := &revocationFailureDB{Client: db, operations: []string{w.envelope.OperationID}}
			status := model.RecordRevoked
			if failure == "source record" {
				fault.operations, fault.record, status = nil, w.record.ID, model.RecordActive
			}
			revoke := func() ([]string, error) {
				if failure == "namespace cascade" {
					return f.store.RevokeNamespace(ctx, source.prov.ClusterID, source.prov.Namespace, func(model.Approval) bool { return false })
				}
				return a.RevokeSource(ctx, c4DeleteRequest(), source.prov.Source)
			}
			// A repeated failure after reopening the store must remain retryable.
			for attempt := range 2 {
				f.store = NewStore(fault, f.store.now)
				a.authority.options.Store = f.store
				ended, err := revoke()
				require.ErrorIs(t, err, errUnavailable)
				if status == model.RecordRevoked && attempt == 0 {
					require.Contains(t, ended, w.record.ID)
				} else {
					require.Empty(t, ended)
				}
				require.Equal(t, status, recordStatus(t, f.store, w.record.ID))
				require.Equal(t, model.OperationRunning, stored(t, f.store, w.envelope).Operation.Status)
			}
			f.store.db = db
			ended, err := revoke()
			require.NoError(t, err)
			if status == model.RecordActive {
				require.Equal(t, []string{w.record.ID}, ended)
			} else {
				require.Empty(t, ended)
			}
			require.Equal(t, model.RecordRevoked, recordStatus(t, f.store, w.record.ID))
			require.Equal(t, model.OperationCancelled, stored(t, f.store, w.envelope).Operation.Status)
			if failure == "namespace cascade" {
				deletion, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
				require.NoError(t, err)
				defer func() { require.Equal(t, model.RecordActive, recordStatus(t, f.store, deletion.ID)) }()
			}
			for range 2 {
				ended, err = revoke()
				require.NoError(t, err)
				require.Empty(t, ended)
				require.Equal(t, model.OperationCancelled, stored(t, f.store, w.envelope).Operation.Status)
			}
		})
	}
}

type c4UnavailableStore struct{ authorityReadFailure }

func (s c4UnavailableStore) ListOwnedOutputs(context.Context, model.SourceRef) ([]model.OwnedOutput, error) {
	return nil, errors.New("inventory store unavailable")
}

func (s c4UnavailableStore) RevokeObject(context.Context, string, model.NamespaceKey, string) ([]string, error) {
	return nil, errors.New("revocation store unavailable")
}

func TestC4UnavailableStoreFailsClosed(t *testing.T) {
	f, a, source, ctx := c4Authority(t)
	out := c4Owned(t, f, source)
	a.authority.options.Store = c4UnavailableStore{authorityReadFailure{recordStore: f.store, err: errUnavailable}}
	record, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
	require.Nil(t, record)
	requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
	ended, err := a.RevokeSource(ctx, c4DeleteRequest(), source.prov.Source)
	require.Empty(t, ended)
	requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
	requireAuthorityCode(t, a.checkDeletionCallback(ctx, CallbackAnchor{}, c4DeleteRequest()), v1.CodeAuthorizationUnavailable)
	require.Equal(t, model.RecordActive, recordStatus(t, f.store, out.Evidence.RecordID))
}

func TestC4EmptyHeldOperationFailsClosed(t *testing.T) {
	f, a, _, ctx := c4Authority(t)
	a.authority.options.Store = authorityReadFailure{recordStore: f.store}
	requireAuthorityCode(t, a.checkDeletionCallback(ctx, CallbackAnchor{}, c4DeleteRequest()), v1.CodeAuthorizationUnavailable)
}

func TestC4RevocationChecksExactLiveSource(t *testing.T) {
	for _, name := range []string{"changed source", "missing owner", "another source", "another cluster", "unsupported kind", "no revoker"} {
		t.Run(name, func(t *testing.T) {
			f, a, source, ctx := c4Authority(t)
			out := c4Owned(t, f, source)
			requested, code := source.prov.Source, v1.CodeGrantScopeExceeded
			switch name {
			case "changed source", "missing owner":
				source.fail(model.ErrSourceChanged)
				code = v1.CodeExecutionRecordNotActive
			case "another source":
				source.prov.Source.UID = ownerUID
			case "another cluster":
				source.prov.ClusterID = "another-cluster"
			case "unsupported kind":
				requested.Kind = "Pod"
			case "no revoker":
				a.authority.options.Store = struct{ recordStore }{f.store}
				code = v1.CodeAuthorizationUnavailable
			}
			_, err := a.RevokeSource(ctx, c4DeleteRequest(), requested)
			requireAuthorityCode(t, err, code)
			require.Equal(t, model.RecordActive, recordStatus(t, f.store, out.Evidence.RecordID))
		})
	}
}

func TestC4DeletionNamespaceBindingIsNotUserOverlay(t *testing.T) {
	for _, mode := range []api.UserAuthorizationMode{api.UserAuthorizationModeDisabled, api.UserAuthorizationModeDryRun, api.UserAuthorizationModeEnforce} {
		for _, foreign := range []bool{false, true} {
			t.Run(string(mode)+"/"+map[bool]string{false: "own", true: "foreign"}[foreign], func(t *testing.T) {
				f, a, source, ctx := c4Authority(t)
				first := c4Owned(t, f, source)
				f.mode, f.denied = mode, true
				if foreign {
					approval := sourceApproval(source.prov)
					subject, err := encodeSubject(namespaceIdentity("foreign").Principal)
					require.NoError(t, err)
					approval.Subject, approval.Application, approval.Environment = subject, first.Application, first.Environment
					approval.Submitter = adapterControllerComponent
					recordOutput(t, f.store, approval, ownedResource+"2")
				}
				before := activeRecords(t, f.store)
				record, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
				if foreign {
					require.Nil(t, record)
					requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
					require.ElementsMatch(t, before, activeRecords(t, f.store), "reject before minting any partition")
				} else if mode == api.UserAuthorizationModeEnforce {
					require.Nil(t, record)
					requireAuthorityCode(t, err, v1.CodeAuthorizationFailed)
				} else {
					require.NoError(t, err)
					f.bounds = deleteOnlyBounds(f)
					require.NoError(t, a.CheckSourceDeletionCallback(ctx, source.prov.Source,
						rootAnchor(t, f.store, record.ID), c4DeleteRequest()))
				}
			})
		}
	}
}

func TestC4DeletionRechecksNamespaceInventoryBeforeIssuance(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		t.Run(map[bool]string{false: "new", true: "reuse"}[reuse], func(t *testing.T) {
			f, a, source, ctx := c4Authority(t)
			c4Owned(t, f, source)
			if reuse {
				_, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
				require.NoError(t, err)
			}
			before := activeRecords(t, f.store)
			f.onEvaluate = func() {
				entry := entryOf(t, f.store, ownedResource)
				var err error
				entry.Owned.Subject, err = encodeSubject(namespaceIdentity("foreign").Principal)
				require.NoError(t, err)
				require.NoError(t, f.store.db.Save(ctx, &database.Object{
					Metadata: database.Metadata{ID: mustKey(t, ownedResource)}, Data: entry,
				}))
			}
			record, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
			require.Nil(t, record)
			requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
			require.ElementsMatch(t, before, activeRecords(t, f.store), "do not mint a foreign-subject cleanup record")
		})
	}
}

type c4InventoryReadHook struct {
	recordStore
	reads int
	last  func()
}

func (s *c4InventoryReadHook) GetOwnedOutput(ctx context.Context, id string) (*model.OwnedOutput, string, error) {
	output, etag, err := s.recordStore.GetOwnedOutput(ctx, id)
	s.reads++
	if s.reads == 2 {
		s.last()
	}
	return output, etag, err
}

func TestC4DeletionCallbackRechecksAfterLastInventoryRead(t *testing.T) {
	for _, change := range []string{"lease expired", "record revoked"} {
		t.Run(change, func(t *testing.T) {
			f, a, source, ctx := c4Authority(t)
			c4Owned(t, f, source)
			record, err := c4DeriveSingle(t, a, ctx, c4DeleteRequest(), source.prov.Source)
			require.NoError(t, err)
			f.bounds = approvedBounds(record.Approval)
			anchor := rootAnchor(t, f.store, record.ID)
			code := v1.CodeOperationNotAssigned
			store := &c4InventoryReadHook{recordStore: f.store, last: func() {
				if change == "lease expired" {
					*f.now = f.now.Add(DefaultLeaseDuration)
				} else {
					_, err := f.store.revoke(ctx, record.ID)
					require.NoError(t, err)
				}
			}}
			if change == "record revoked" {
				code = v1.CodeExecutionRecordNotActive
			}
			a.authority.options.Store = store
			err = a.CheckSourceDeletionCallback(ctx, source.prov.Source, anchor, c4DeleteRequest())
			require.Equal(t, 2, store.reads, "mutate authority only after the final live inventory read")
			requireAuthorityCode(t, err, code)
		})
	}
}

func TestC4ReservedNamespaceCannotBeginDeletion(t *testing.T) {
	for _, namespace := range []string{"radius-system", "custom-control-plane"} {
		for _, path := range []string{"derive", "revoke", "callback", "begin"} {
			t.Run(namespace+"/"+path, func(t *testing.T) {
				f, a, source, ctx := c4Authority(t)
				source.prov.Namespace.Name, source.prov.Source.Namespace = namespace, namespace
				for i := range source.prov.Owners {
					source.prov.Owners[i].Namespace = namespace
				}
				a.sourceAdmission = authz.Options{Namespace: "custom-installation", ControlPlaneNamespace: "custom-control-plane", TargetClusterIsDistinct: true}
				out := c4Owned(t, f, source)
				source.err = errUnavailable
				before := activeRecords(t, f.store)
				b := &c4DeletionBackend{store: f.store, finalizer: true}
				var err error
				switch path {
				case "derive":
					_, err = a.DeriveSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source)
				case "revoke":
					_, err = a.RevokeSource(ctx, c4DeleteRequest(), source.prov.Source)
				case "callback":
					err = a.CheckSourceDeletionCallback(ctx, source.prov.Source, CallbackAnchor{}, c4DeleteRequest())
				case "begin":
					_, err = a.ReconcileSourceDeletion(ctx, c4DeleteRequest(), source.prov.Source, &c4DeletionLifecycle{backend: b})
				}
				requireAuthorityCode(t, err, v1.CodeAdmissionPolicyDenied)
				require.Zero(t, source.calls.Load(), "reserved namespaces fail before source verification")
				require.Zero(t, source.deletingCalls)
				require.ElementsMatch(t, before, activeRecords(t, f.store))
				require.Equal(t, model.RecordActive, recordStatus(t, f.store, out.Evidence.RecordID))
				require.Empty(t, b.state.Phase)
				require.True(t, b.finalizer)
			})
		}
	}
}
