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
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/radius-project/radius/pkg/components/database"
)

// InventoryType stores owned outputs. Retention cleanup of records and
// operations does not remove them.
const InventoryType = "UCP.Internal/executionInventory"

// ownedOutputNamespace scopes derived inventory entry IDs.
var ownedOutputNamespace = uuid.MustParse("0b6f3c2e-91d4-4a8e-b7f5-5d2c8e1a4f63")

// OwnedOutputID derives the single inventory entry ID for a resource. A
// resource has at most one owner at a time.
func OwnedOutputID(resourceID string) string {
	return uuid.NewSHA1(ownedOutputNamespace, []byte(resourceID)).String()
}

// OwnedOutputKey returns the storage key of resourceID's inventory entry.
func OwnedOutputKey(resourceID string) (string, error) {
	if err := validateResourceID(resourceID); err != nil {
		return "", err
	}
	return key(InventoryType, OwnedOutputID(resourceID))
}

// CreationEvidence records the create-only write that proved a resource was
// created, rather than adopted, under a source-bound record: the operation
// and lease attempt whose holder made it through UCP data access, and the
// exact PreparationID returned before that save.
type CreationEvidence struct {
	RecordID      string    `json:"recordId"`
	OperationID   string    `json:"operationId"`
	AttemptID     string    `json:"attemptId"`
	Generation    uint64    `json:"generation"`
	Component     string    `json:"component"`
	PreparationID string    `json:"preparationId"`
	CreatedAt     time.Time `json:"createdAt"`
}

// OwnedOutput is an authoritative inventory entry: ResourceID was created by a
// holder's create-only write under a record bound to Origin. Subject,
// Application and Environment are copied from that record. Provider-reported
// IDs, operation results and recipe outputs never create entries.
type OwnedOutput struct {
	ID          string           `json:"inventoryId"`
	ResourceID  string           `json:"resourceId"`
	Origin      SourceRef        `json:"origin"`
	Subject     string           `json:"subject"`
	Application string           `json:"application"`
	Environment string           `json:"environment"`
	Evidence    CreationEvidence `json:"evidence"`
	// FenceEpoch is the mode fence epoch read before the create was
	// prepared. The owner is deletable only while it is the active enforce
	// epoch. Entries written before the fence have epoch zero and never are.
	FenceEpoch uint64 `json:"fenceEpoch,omitempty"`
}

// OutputScope is the application and environment a created resource's own
// properties name.
type OutputScope struct {
	Application string
	Environment string
}

// Validate rejects entries UCP's store cannot have written.
func (o OwnedOutput) Validate() error {
	if err := validateResourceID(o.ResourceID); err != nil {
		return err
	}
	if o.ID != OwnedOutputID(o.ResourceID) {
		return inventory("entry ID does not match its resource")
	}
	if err := o.Origin.Validate(); err != nil {
		return err
	}
	// A source may deploy several applications and environments, or none, so
	// an entry names the ones its own resource does, when the record approved them.
	if strings.TrimSpace(o.Subject) == "" {
		return inventory("entry requires its record's subject")
	}
	e := o.Evidence
	if !canonicalUUID(e.RecordID) || !canonicalUUID(e.OperationID) || !canonicalUUID(e.AttemptID) || !canonicalUUID(e.PreparationID) ||
		e.Generation == 0 || !ValidComponentName(e.Component) || e.CreatedAt.IsZero() {
		return inventory("entry has no valid creation evidence")
	}
	return nil
}

// validateResourceID requires an unambiguous, lowercase resource path, the
// form UCP's catalog uses for check targets.
func validateResourceID(id string) error {
	if err := validatePath(id); err != nil {
		return inventory(err.Error())
	}
	if id != strings.ToLower(id) {
		return inventory("resource ID must be lowercase")
	}
	return nil
}

// InventoryHolder identifies the lease attempt authorized for an inventory
// mutation. It does not identify a particular create or delete preparation.
type InventoryHolder struct {
	RecordID    string `json:"recordId"`
	OperationID string `json:"operationId"`
	AttemptID   string `json:"attemptId"`
	Generation  uint64 `json:"generation"`
	Component   string `json:"component"`
}

// Validate rejects holder identities UCP's store cannot have written.
func (p InventoryHolder) Validate() error {
	if !canonicalUUID(p.RecordID) || !canonicalUUID(p.OperationID) || !canonicalUUID(p.AttemptID) ||
		p.Generation == 0 || !ValidComponentName(p.Component) {
		return inventory("inventory mutation has no valid holder attempt")
	}
	return nil
}

// SameAttempt reports whether p and q identify the same holder attempt.
func (p InventoryHolder) SameAttempt(q InventoryHolder) bool {
	return p.RecordID == q.RecordID && p.OperationID == q.OperationID && p.AttemptID == q.AttemptID &&
		p.Generation == q.Generation && p.Component == q.Component
}

// PendingCreate marks one create-only save that may be in flight at an entry's
// resource ID. ID is fresh for every preparation, even under the same holder.
// Completion must name both this preparation and its holder attempt.
type PendingCreate struct {
	InventoryHolder
	ID         string    `json:"id"`
	PreparedAt time.Time `json:"preparedAt"`
	// FenceEpoch is the mode fence epoch read before this preparation. A
	// confirmed owner inherits it.
	FenceEpoch uint64 `json:"fenceEpoch,omitempty"`
}

// Validate rejects create preparations UCP's store cannot have written.
func (p PendingCreate) Validate() error {
	if !canonicalUUID(p.ID) || p.PreparedAt.IsZero() {
		return inventory("pending create has no valid preparation")
	}
	return p.InventoryHolder.Validate()
}

// PendingDelete fences one conditional resource delete. ID is fresh for every
// prepare, including retries by the same holder. Holder is nil only for a
// trusted data-access delete outside an execution record.
type PendingDelete struct {
	ID         string           `json:"id"`
	PreparedAt time.Time        `json:"preparedAt"`
	Holder     *InventoryHolder `json:"holder,omitempty"`
}

// Validate rejects delete tokens UCP's store cannot have written.
func (p PendingDelete) Validate() error {
	if !canonicalUUID(p.ID) || p.PreparedAt.IsZero() {
		return inventory("pending delete has no valid token")
	}
	if p.Holder != nil {
		return p.Holder.Validate()
	}
	return nil
}

// InventoryEntry is the stored state of one resource ID. Owned is deletable
// through a delete-only record only while neither a create nor a delete is
// pending. Owned is kept only when a definitive failed mutation may restore it.
type InventoryEntry struct {
	ID            string         `json:"inventoryId"`
	ResourceID    string         `json:"resourceId"`
	Owned         *OwnedOutput   `json:"owned,omitempty"`
	Pending       *PendingCreate `json:"pending,omitempty"`
	PendingDelete *PendingDelete `json:"pendingDelete,omitempty"`
}

// Validate rejects entries UCP's store cannot have written.
func (e InventoryEntry) Validate() error {
	if err := validateResourceID(e.ResourceID); err != nil {
		return err
	}
	if e.ID != OwnedOutputID(e.ResourceID) {
		return inventory("entry ID does not match its resource")
	}
	if e.Owned == nil && e.Pending == nil && e.PendingDelete == nil {
		return inventory("entry has neither an owner nor a pending mutation")
	}
	if e.Pending != nil && e.PendingDelete != nil {
		return inventory("entry has both a pending create and delete")
	}
	if e.Owned != nil {
		if err := e.Owned.Validate(); err != nil {
			return err
		}
		if e.Owned.ResourceID != e.ResourceID {
			return inventory("entry owner names another resource")
		}
	}
	if e.Pending != nil {
		return e.Pending.Validate()
	}
	if e.PendingDelete != nil {
		return e.PendingDelete.Validate()
	}
	return nil
}

// Deletable reports whether e's owner may be deleted through a delete-only
// record: it has an owner and no mutation is pending.
func (e InventoryEntry) Deletable() bool {
	return e.Owned != nil && e.Pending == nil && e.PendingDelete == nil
}

// ErrOutputPending means a mutation may be in flight at the resource ID, so its
// earlier owner, if any, is not deletable.
var ErrOutputPending = errors.New("execution inventory: a create or delete is pending at the resource ID")

// OwnedOutputGetter reads one deletable owned output. Delete-only checks need
// only this.
type OwnedOutputGetter interface {
	GetOwnedOutput(context.Context, string) (*OwnedOutput, string, error)
}

// InventoryReader reads the inventory. It exposes no mutation.
type InventoryReader interface {
	OwnedOutputGetter
	GetInventoryEntry(context.Context, string) (*InventoryEntry, string, error)
	ListOwnedOutputs(context.Context, SourceRef) ([]OwnedOutput, error)
}

type inventoryReader struct{ db database.Client }

// NewInventoryReader reads owned outputs from db.
func NewInventoryReader(db database.Client) InventoryReader { return inventoryReader{db: db} }

// GetInventoryEntry returns resourceID's stored entry and ETag, pending or
// not. A malformed entry is database.ErrInvalid; a missing one is
// database.ErrNotFound.
func (r inventoryReader) GetInventoryEntry(ctx context.Context, resourceID string) (*InventoryEntry, string, error) {
	key, err := OwnedOutputKey(resourceID)
	if err != nil {
		return nil, "", err
	}
	obj, err := r.db.Get(ctx, key)
	if err != nil {
		return nil, "", fmt.Errorf("read owned output: %w", err)
	}
	entry, err := decodeEntry(obj)
	if err != nil {
		return nil, "", err
	}
	if entry.ResourceID != resourceID {
		return nil, "", inventory("entry does not match its resource")
	}
	return entry, obj.ETag, nil
}

// GetOwnedOutput returns resourceID's deletable owner and the entry's ETag. A
// pending entry is ErrOutputPending, an owner outside the active enforce epoch
// ErrInventoryFenced, a malformed entry database.ErrInvalid, an unreadable or
// malformed fence ErrFenceUnavailable and a missing entry database.ErrNotFound.
func (r inventoryReader) GetOwnedOutput(ctx context.Context, resourceID string) (*OwnedOutput, string, error) {
	entry, etag, err := r.GetInventoryEntry(ctx, resourceID)
	if err != nil {
		return nil, "", err
	}
	if !entry.Deletable() {
		return nil, "", ErrOutputPending
	}
	if err := CheckOwnerFence(ctx, r.db, entry.Owned); err != nil {
		return nil, "", err
	}
	return entry.Owned, etag, nil
}

// ListOwnedOutputs returns every deletable owner whose origin equals source
// exactly and that was prepared in the active enforce epoch. Pending and
// fenced entries are omitted. Without an active enforce epoch it returns
// ErrInventoryFenced. An owner, pending or not, for the same source UID under
// a different reference, or any malformed entry or fence, fails the whole
// read closed. A fence that cannot be read or is malformed is
// ErrFenceUnavailable, wrapping the cause.
func (r inventoryReader) ListOwnedOutputs(ctx context.Context, source SourceRef) ([]OwnedOutput, error) {
	if err := source.Validate(); err != nil {
		return nil, err
	}
	var outputs []OwnedOutput
	page, err := r.db.Query(ctx, database.Query{RootScope: RootScope, ResourceType: InventoryType})
	if err != nil {
		return nil, fmt.Errorf("query owned outputs: %w", err)
	}
	if page.PaginationToken != "" {
		return nil, inventory("query was unexpectedly paginated")
	}
	// The fence is read after the entries, as for a single owner, so a
	// transition after the query is seen here.
	epoch, enforcing, err := FenceEpoch(ctx, r.db)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrFenceUnavailable, err)
	}
	if !enforcing {
		return nil, fmt.Errorf("%w: no enforce epoch is active", ErrInventoryFenced)
	}
	for i := range page.Items {
		entry, err := decodeEntry(&page.Items[i])
		if err != nil {
			return nil, err
		}
		out := entry.Owned
		switch {
		case out == nil:
		case out.Origin == source:
			if entry.Deletable() && out.FenceEpoch == epoch {
				outputs = append(outputs, *out)
			}
		case out.Origin.ClusterID == source.ClusterID && out.Origin.Source.UID == source.Source.UID:
			return nil, inventory("entry binds the source UID to another reference")
		}
	}
	return outputs, nil
}

func decodeEntry(obj *database.Object) (*InventoryEntry, error) {
	var entry InventoryEntry
	if err := decode(obj.Data, &entry); err != nil {
		return nil, fmt.Errorf("decode owned output: %w", err)
	}
	if err := entry.Validate(); err != nil {
		return nil, err
	}
	if key, _ := OwnedOutputKey(entry.ResourceID); key != obj.ID || obj.ETag == "" {
		return nil, inventory("entry is stored under another key")
	}
	return &entry, nil
}

func inventory(message string) error {
	return &database.ErrInvalid{Message: "execution inventory: " + message}
}
