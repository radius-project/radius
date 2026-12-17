// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

// Package kubernetes verifies execution provenance through live Kubernetes reads.
package kubernetes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"

	model "github.com/radius-project/radius/pkg/authz/execution"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// SourceVerifier uses an uncached client for the configured control-plane cluster.
// Owner references are continuity checks, never permission to act for the owner.
type SourceVerifier struct {
	clusterID string
	reader    client.Reader
	mapper    meta.RESTMapper
}

var _ model.SourceVerifier = (*SourceVerifier)(nil)

// NewSourceVerifier uses live reads; clusterID/config must identify UCP's trusted cluster.
func NewSourceVerifier(clusterID string, config *rest.Config) (*SourceVerifier, error) {
	if err := model.ValidateNamespace(clusterID, model.NamespaceKey{
		Name: "default", UID: "00000000-0000-4000-8000-000000000000",
	}); err != nil {
		return nil, err
	}
	if config == nil {
		return nil, fmt.Errorf("source verification requires a trusted Kubernetes configuration")
	}
	c, err := client.New(rest.CopyConfig(config), client.Options{})
	if err != nil {
		return nil, fmt.Errorf("create live source reader: %w", err)
	}
	return &SourceVerifier{clusterID: clusterID, reader: c, mapper: c.RESTMapper()}, nil
}

// NamespaceKey reads a namespace's live identity. A missing namespace returns
// an errors.IsNotFound error.
func (v *SourceVerifier) NamespaceKey(ctx context.Context, name string) (model.NamespaceKey, error) {
	namespace := &corev1.Namespace{}
	if err := v.reader.Get(ctx, client.ObjectKey{Name: name}, namespace); err != nil {
		return model.NamespaceKey{}, fmt.Errorf("read live namespace %q: %w", name, err)
	}
	key := model.NamespaceKey{Name: namespace.Name, UID: string(namespace.UID)}
	if err := model.ValidateNamespace(v.clusterID, key); err != nil || key.Name != name {
		return model.NamespaceKey{}, fmt.Errorf("live namespace %q has no valid identity: %w", name, err)
	}
	return key, nil
}

// CaptureSource captures exact namespace/source UIDs and the full live owner chain.
// Object selection grants no authority; ambiguous, cyclic or unresolved chains deny.
func (v *SourceVerifier) CaptureSource(ctx context.Context, source model.ObjectKey) (model.Provenance, error) {
	return v.captureSource(ctx, source, nil, false)
}

func (v *SourceVerifier) captureSource(ctx context.Context, source model.ObjectKey, expected *model.Provenance, creation bool) (model.Provenance, error) {
	prov := model.Provenance{ClusterID: v.clusterID, Source: source}
	namespace := &corev1.Namespace{}
	if err := v.reader.Get(ctx, client.ObjectKey{Name: source.Namespace}, namespace); err != nil {
		return prov, sourceReadError(err)
	}
	if creation {
		if err := checkCreationState(namespace); err != nil {
			return prov, err
		}
	}
	prov.Namespace = model.NamespaceKey{Name: namespace.Name, UID: string(namespace.UID)}
	if expected != nil && prov.Namespace != expected.Namespace {
		return prov, fmt.Errorf("%w: namespace identity differs", model.ErrSourceChanged)
	}
	if err := prov.Validate(); err != nil {
		return prov, fmt.Errorf("%w: %w", model.ErrSourceChanged, err)
	}
	object, err := v.readObject(ctx, source)
	if err != nil {
		return prov, err
	}
	if creation {
		if err := checkCreationState(object); err != nil {
			return prov, err
		}
	}
	missingSpec := model.ErrSourceChanged
	if expected == nil {
		missingSpec = ErrInvalidDeploymentInputs
	}
	_, snapshot, err := sourceSpec(object, missingSpec)
	if err != nil {
		return prov, err
	}
	prov.Snapshot = snapshot
	seen := map[string]bool{source.UID: true}
	for {
		refs := object.GetOwnerReferences()
		if expected != nil {
			var owner *model.ObjectKey
			if len(prov.Owners) < len(expected.Owners) {
				owner = &expected.Owners[len(prov.Owners)]
			}
			if err := checkOwnerReference(object, owner); err != nil {
				return prov, err
			}
		}
		if len(refs) == 0 {
			break
		}
		if len(refs) != 1 || len(prov.Owners) == model.MaxOwnerChain {
			return prov, fmt.Errorf("%w: source requires a single bounded owner chain", model.ErrSourceChanged)
		}
		ref := refs[0]
		gv, err := schema.ParseGroupVersion(ref.APIVersion)
		if err != nil {
			return prov, fmt.Errorf("%w: malformed owner API version", model.ErrSourceChanged)
		}
		mapping, err := v.mapper.RESTMapping(schema.GroupKind{Group: gv.Group, Kind: ref.Kind})
		if err != nil {
			return prov, fmt.Errorf("resolve live owner type: %w", err)
		}
		owner := model.ObjectKey{Group: gv.Group, Kind: ref.Kind, Name: ref.Name, UID: string(ref.UID)}
		if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
			owner.Namespace = object.GetNamespace()
			if owner.Namespace == "" {
				return prov, fmt.Errorf("%w: cluster-scoped object has a namespaced owner", model.ErrSourceChanged)
			}
		}
		if seen[owner.UID] {
			return prov, fmt.Errorf("%w: owner chain repeats an object", model.ErrSourceChanged)
		}
		seen[owner.UID] = true
		object, err = v.readObject(ctx, owner)
		if err != nil {
			return prov, err
		}
		prov.Owners = append(prov.Owners, owner)
	}
	if err := prov.Validate(); err != nil {
		return prov, fmt.Errorf("%w: %w", model.ErrSourceChanged, err)
	}
	return prov, nil
}

// CaptureDeletingSource implements UCP's trusted terminating-source read. It
// reads, uncached, the live namespace and the exact source object, requires the
// source's UID to equal source.UID and its deletionTimestamp to be set, and
// returns the live namespace identity. Owners are deliberately not read. Only
// API server metadata is consulted: editable status and annotations never
// establish termination or identity.
func (v *SourceVerifier) CaptureDeletingSource(ctx context.Context, source model.ObjectKey) (model.SourceRef, error) {
	ref, err := v.liveSourceRef(ctx, source)
	if err != nil {
		return model.SourceRef{}, err
	}
	object, err := v.readObject(ctx, source)
	if err != nil {
		return model.SourceRef{}, err
	}
	if object.GetDeletionTimestamp() == nil {
		return model.SourceRef{}, fmt.Errorf("%w: source is not terminating", model.ErrSourceChanged)
	}
	return ref, nil
}

// CaptureVanishedSource implements UCP's trusted read for a source that no
// longer exists. It returns the source's reference in the live namespace
// incarnation only when the API server reports no object named by key, or an
// object under that name with another UID; Kubernetes never reuses a UID or
// renames an object, so that incarnation is gone. Any other read failure, or
// the same live UID, is an error.
func (v *SourceVerifier) CaptureVanishedSource(ctx context.Context, source model.ObjectKey) (model.SourceRef, error) {
	ref, err := v.liveSourceRef(ctx, source)
	if err != nil {
		return model.SourceRef{}, err
	}
	mapping, err := v.mapper.RESTMapping(schema.GroupKind{Group: source.Group, Kind: source.Kind})
	if err != nil {
		return model.SourceRef{}, fmt.Errorf("resolve live source type: %w", err)
	}
	if mapping.Scope.Name() != meta.RESTScopeNameNamespace {
		return model.SourceRef{}, fmt.Errorf("%w: source scope differs", model.ErrSourceChanged)
	}
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(mapping.GroupVersionKind)
	err = v.reader.Get(ctx, client.ObjectKey{Namespace: source.Namespace, Name: source.Name}, object)
	switch {
	case errors.IsNotFound(err):
		return ref, nil
	case err != nil:
		return model.SourceRef{}, fmt.Errorf("read live execution source: %w", err)
	case object.GetUID() == "":
		return model.SourceRef{}, fmt.Errorf("%w: live source has no UID", model.ErrSourceChanged)
	case string(object.GetUID()) == source.UID:
		return model.SourceRef{}, fmt.Errorf("%w: source still exists", model.ErrSourceChanged)
	}
	return ref, nil
}

// liveSourceRef reads the live namespace, uncached, and returns source's
// reference in that namespace incarnation.
func (v *SourceVerifier) liveSourceRef(ctx context.Context, source model.ObjectKey) (model.SourceRef, error) {
	namespace := &corev1.Namespace{}
	if err := v.reader.Get(ctx, client.ObjectKey{Name: source.Namespace}, namespace); err != nil {
		return model.SourceRef{}, sourceReadError(err)
	}
	ref := model.SourceRef{
		ClusterID: v.clusterID,
		Namespace: model.NamespaceKey{Name: namespace.Name, UID: string(namespace.UID)},
		Source:    source,
	}
	if ref.Namespace.Name != source.Namespace {
		return model.SourceRef{}, fmt.Errorf("%w: namespace identity differs", model.ErrSourceChanged)
	}
	if err := ref.Validate(); err != nil {
		return model.SourceRef{}, fmt.Errorf("%w: %w", model.ErrSourceChanged, err)
	}
	return ref, nil
}

// VerifySource re-reads the chain, ignoring audit/status changes. Explicit snapshot
// resource versions must match, in addition to the captured generation/spec.
func (v *SourceVerifier) VerifySource(ctx context.Context, prov model.Provenance) error {
	return v.verifySource(ctx, prov, false)
}

func (v *SourceVerifier) verifySource(ctx context.Context, prov model.Provenance, creation bool) error {
	if err := prov.Validate(); err != nil {
		return fmt.Errorf("%w: %w", model.ErrSourceChanged, err)
	}
	if prov.ClusterID != v.clusterID {
		return fmt.Errorf("%w: source cluster differs", model.ErrSourceChanged)
	}
	current, err := v.captureSource(ctx, prov.Source, &prov, creation)
	if err != nil {
		return err
	}
	if current.Namespace != prov.Namespace || !slices.Equal(current.Owners, prov.Owners) {
		return fmt.Errorf("%w: namespace or ownership differs", model.ErrSourceChanged)
	}
	if snapshot := prov.Snapshot; snapshot != nil {
		if snapshot.Generation != 0 && snapshot.Generation != current.Snapshot.Generation ||
			snapshot.SpecDigest != "" && snapshot.SpecDigest != current.Snapshot.SpecDigest {
			return fmt.Errorf("%w: source spec differs", model.ErrSourceChanged)
		}
		if snapshot.ResourceVersion != "" {
			object, err := v.readObject(ctx, prov.Source)
			if err != nil {
				return err
			}
			if snapshot.ResourceVersion != object.GetResourceVersion() {
				return fmt.Errorf("%w: source resource version differs", model.ErrSourceChanged)
			}
		}
	}
	return nil
}

func checkOwnerReference(object *unstructured.Unstructured, expected *model.ObjectKey) error {
	refs := object.GetOwnerReferences()
	if expected == nil && len(refs) == 0 {
		return nil
	}
	if expected == nil || len(refs) != 1 {
		return fmt.Errorf("%w: ownership differs", model.ErrSourceChanged)
	}
	ref := refs[0]
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	if err != nil || gv.Group != expected.Group || ref.Kind != expected.Kind ||
		ref.Name != expected.Name || string(ref.UID) != expected.UID ||
		expected.Namespace != "" && expected.Namespace != object.GetNamespace() {
		return fmt.Errorf("%w: owner reference differs", model.ErrSourceChanged)
	}
	return nil
}

func (v *SourceVerifier) readObject(ctx context.Context, key model.ObjectKey) (*unstructured.Unstructured, error) {
	mapping, err := v.mapper.RESTMapping(schema.GroupKind{Group: key.Group, Kind: key.Kind})
	if err != nil {
		return nil, fmt.Errorf("resolve live source type: %w", err)
	}
	if (mapping.Scope.Name() == meta.RESTScopeNameNamespace) != (key.Namespace != "") {
		return nil, fmt.Errorf("%w: source scope differs", model.ErrSourceChanged)
	}
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(mapping.GroupVersionKind)
	if err := v.reader.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: key.Name}, object); err != nil {
		return nil, sourceReadError(err)
	}
	if string(object.GetUID()) != key.UID || object.GetName() != key.Name ||
		object.GetNamespace() != key.Namespace || object.GroupVersionKind().GroupKind() != mapping.GroupVersionKind.GroupKind() {
		return nil, fmt.Errorf("%w: object identity differs", model.ErrSourceChanged)
	}
	return object, nil
}

func sourceReadError(err error) error {
	if errors.IsNotFound(err) {
		return fmt.Errorf("%w: %w", model.ErrSourceChanged, err)
	}

	return fmt.Errorf("read live execution source: %w", err)
}

func checkCreationState(object client.Object) error {
	if object.GetDeletionTimestamp() != nil {
		return fmt.Errorf("%w: creation source %s is terminating", model.ErrSourceChanged, object.GetName())
	}
	return nil
}

func sourceSpec(object *unstructured.Unstructured, missingSpec error) ([]byte, *model.SourceSnapshot, error) {
	spec, found, err := unstructured.NestedFieldNoCopy(object.Object, "spec")
	if err != nil || !found {
		return nil, nil, fmt.Errorf("%w: source has no readable spec", missingSpec)
	}
	data, err := json.Marshal(spec)
	if err != nil {
		return nil, nil, fmt.Errorf("hash source spec: %w", err)
	}
	digest := sha256.Sum256(data)
	return data, &model.SourceSnapshot{
		Generation: object.GetGeneration(), SpecDigest: "sha256:" + hex.EncodeToString(digest[:]),
	}, nil
}
