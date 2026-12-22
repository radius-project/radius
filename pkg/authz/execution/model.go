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

// Package execution defines persisted approvals, not authentication or policy decisions.
package execution

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// SameID compares case-insensitive identifiers using strings.ToLower, matching
// UCP and policy canonical keys rather than Unicode simple case folding.
func SameID(a, b string) bool {
	return strings.ToLower(a) == strings.ToLower(b) //nolint:staticcheck // SA6005: EqualFold folds more than the canonical ToLower keys.
}

// RecordStatus is an approval's lifecycle state.
type RecordStatus string

const (
	RecordActive  RecordStatus = "active"
	RecordClosed  RecordStatus = "closed"
	RecordRevoked RecordStatus = "revoked"
	RecordExpired RecordStatus = "expired"
)

// OperationStatus is a unit of work's lifecycle state.
type OperationStatus string

const (
	OperationQueued    OperationStatus = "queued"
	OperationRunning   OperationStatus = "running"
	OperationSucceeded OperationStatus = "succeeded"
	OperationFailed    OperationStatus = "failed"
	OperationCancelled OperationStatus = "cancelled"
)

// RecipeReference pins recipe content: Reference is an OCI digest reference, or
// Reference/Version/Checksum identify a pinned Terraform module.
type RecipeReference struct {
	Reference string `json:"reference"`
	Version   string `json:"version,omitempty"`
	Checksum  string `json:"checksum,omitempty"`
}

// Approval is immutable after UCP creates a record. Component names must come
// from trusted routing/identity configuration, never a caller's asserted identity.
// The identity layer maps verified audience-bound ServiceAccount tokens to those
// names; neither tokens nor client certificates are persisted approval authority.
type Approval struct {
	Subject   string `json:"subject"`
	Submitter string `json:"submitter"`
	// Application and Environment are set only when the approved work names
	// exactly one application and one environment. Applications and
	// Environments list every application and environment a deployment record's
	// expansion names, which may be none or several; a record written before
	// they existed has only the single values. See ApplicationIDs.
	Application  string   `json:"application"`
	Environment  string   `json:"environment"`
	Applications []string `json:"applications,omitempty"`
	Environments []string `json:"environments,omitempty"`
	// CloudEnvironment is set only on a deployment record that names several
	// environments and plans cloud work. It is the one environment whose
	// cloud providers match the deployment's providerConfig, chosen by UCP at
	// issuance. The broker uses its cloud credential for a work item, such as
	// a raw AWS or Azure resource, that names no environment of its own.
	CloudEnvironment string `json:"cloudEnvironment,omitempty"`
	// PlannedAzureEnvironments are the environments, sorted, whose own write
	// in the deployment's approved expansion declares an Azure provider. UCP
	// sets them at issuance and a nested record keeps its parent's within its own
	// environments, so a recipe narrowed to one keeps at most that one. The broker
	// issues the Azure credential for one of them before that write is saved,
	// as when the deployment creates its environment; a saved environment's
	// stored providers always decide.
	PlannedAzureEnvironments []string       `json:"plannedAzureEnvironments,omitempty"`
	Actions                  []string       `json:"actions"`
	Targets                  []string       `json:"targets"`
	Bounds                   []ActionTarget `json:"bounds,omitempty"`
	// Routes are the Bounds the approved plan's own resource requests map
	// to. A callback or child request must map to one of them; other Bounds
	// are semantic checks, such as using the environment, that authorize no
	// request. A record without routes plans no callbacks or children.
	Routes         []ActionTarget `json:"routes,omitempty"`
	TemplateDigest string         `json:"templateDigest"`
	// ExpansionDigest pins the deployment engine's complete preflight
	// expansion of the approved input. Callbacks must resolve the same value.
	ExpansionDigest string `json:"expansionDigest,omitempty"`
	// PropertyReferences are the resource IDs the approved expansion's write
	// bodies contain. They authorize nothing; callbacks must resolve the same
	// list so semantic reference checks bind to approved values.
	PropertyReferences []PropertyReference `json:"propertyReferences,omitempty"`
	// Bodies pin the canonical request body the deployment engine reported,
	// when UCP approved the work, for each planned write and for each action
	// that carries a body. A callback with a body must match one of them for
	// its method and target.
	Bodies         []ApprovedBody   `json:"bodies,omitempty"`
	Recipe         *RecipeReference `json:"recipe,omitempty"`
	ParentRecordID string           `json:"parentRecordId,omitempty"`
	QueueWaitLimit *time.Duration   `json:"queueWaitLimit,omitempty"`
	// Provenance is set only on controller records, only by UCP at issuance,
	// and copied unchanged to nested records.
	Provenance *Provenance `json:"provenance,omitempty"`
	// DeleteOnly marks a record UCP derived from a source's owned-output
	// inventory. It approves only deletes of inventoried resources.
	DeleteOnly bool `json:"deleteOnly,omitempty"`
	// NestedDeployment is set only on a nested record UCP issues for a
	// planned nested deployment PUT. It is that deployment's resource ID,
	// a planned deployment write of the parent. The record keeps its own
	// template, expansion digest and property references, each pinned or a
	// subset of the parent's; its bounds and routes are still parent pairs.
	NestedDeployment string `json:"nestedDeployment,omitempty"`
	// RootInputHash is set only on a root controller record UCP issues for a
	// deployment PUT. It is the canonical input hash (see Input.Hash) of that
	// PUT, so the controller's later PUT under the record must send the same
	// method, path, api-version, bound headers and canonical JSON body.
	RootInputHash string `json:"rootInputHash,omitempty"`
	// Direct marks a root record UCP issues for one user write that a client
	// sends straight to a resource provider rather than through a deployment.
	// It approves exactly that write: one bound that is also its one route,
	// and no deployment bounds, bodies, recipe, provenance or parent. The
	// submitter is the provider that owns the target. See ValidateDirect.
	Direct bool `json:"direct,omitempty"`
	// KubernetesNamespaces are the namespaces of the Kubernetes extension
	// resources a deployment record's expansion reads or writes, sorted.
	// UCP approved each only as the Kubernetes namespace of an environment
	// the deployment binds, and a nested record keeps its parent's. The
	// broker issues the template identity's token for a held deployment only
	// for one of them.
	KubernetesNamespaces []string `json:"kubernetesNamespaces,omitempty"`
	// ProviderRequest is set only on a nested record UCP issues for work the
	// provider that holds one of the parent's operations requested under that
	// operation: a Bicep recipe deployment or a managed secret. See
	// ProviderRequest and ValidateNarrowing.
	ProviderRequest *ProviderRequest `json:"providerRequest,omitempty"`
}

// ApplicationIDs returns every application the approved work names.
func (a Approval) ApplicationIDs() []string {
	return scopeIDs(a.Applications, a.Application)
}

// EnvironmentIDs returns every environment the approved work names.
func (a Approval) EnvironmentIDs() []string {
	return scopeIDs(a.Environments, a.Environment)
}

func scopeIDs(set []string, single string) []string {
	if len(set) > 0 || single == "" {
		return set
	}
	return []string{single}
}

// ContainsID reports whether ids contains id under canonical ID casing.
func ContainsID(ids []string, id string) bool {
	return slices.ContainsFunc(ids, func(candidate string) bool { return SameID(candidate, id) })
}

// ContainsPair reports exact action/target membership under canonical ID casing.
func ContainsPair(pairs []ActionTarget, action, target string) bool {
	for _, pair := range pairs {
		if SameID(pair.Action, action) && SameID(pair.Target, target) {
			return true
		}
	}
	return false
}

// MaxPropertyReferences bounds the property references one approval records.
const MaxPropertyReferences = 1024

// MaxApprovedBodies bounds the request bodies one approval pins.
const MaxApprovedBodies = 4096

// ApprovedBody is the digest of the canonical body of a planned request:
// Method and Target name its route, as the approved expansion spells it.
type ApprovedBody struct {
	Method string `json:"method"`
	Target string `json:"target"`
	// Digest is "sha256:<hex>" over the canonical body with each value at
	// SecurePaths replaced by {"$secure":true}, the masking inputDigest uses.
	Digest string `json:"digest"`
	// SecurePaths are the sorted JSON Pointers (RFC 6901) of the secure
	// values in the body. UCP keeps no secure value and no body content.
	SecurePaths []string `json:"securePaths,omitempty"`
	// Slots are the values the engine resolves only while it runs, sorted by
	// Path. Digest masks each as {"$runtime":true}. UCP admits a body only
	// when each slot's value is one UCP observed as the slot's output.
	Slots []BodySlot `json:"slots,omitempty"`
}

// BodySlot is the value at Path, a JSON Pointer in an approved body, that the
// engine fills while it runs. A whole-value slot is filled from the output
// Source, Action and Output name (see SlotRef). A combined slot instead has
// Parts and is filled with the string the engine renders from them, the way
// Render names (see RenderFormat, RenderConcat and RenderString). UCP
// checks the value against the output evidence it recorded on the callback
// operations of the outputs' sources.
type BodySlot struct {
	Path       string     `json:"path"`
	Source     string     `json:"source,omitempty"`
	SourceKind string     `json:"sourceKind,omitempty"`
	Action     string     `json:"action,omitempty"`
	Output     string     `json:"output,omitempty"`
	Parts      []SlotPart `json:"parts,omitempty"`
	Render     string     `json:"render,omitempty"`
}

// How the deployment engine renders the outputs of a combined slot.
const (
	// RenderFormat renders as format() does: any value, a string as it is,
	// a number in decimal, a boolean as True or False, null as nothing, and
	// an object or array as its compact JSON in response key order with
	// each double quote replaced by a single quote.
	RenderFormat = "format"
	// RenderConcat renders as concat() and interpolation do: only a string,
	// an integer or a boolean. A slot with no text parts whose first output
	// is an array is instead the arrays of its outputs joined in order, and
	// each of its outputs must be an array.
	RenderConcat = "concat"
	// RenderString renders as string() does an object or array: its compact
	// JSON in key order, as Newtonsoft.Json writes it. Any other value has
	// no rendering. A slot in this mode has exactly one part, an output.
	RenderString = "string"
)

// ValidRender reports whether render is a combined slot's render mode.
func ValidRender(render string) bool {
	return render == RenderFormat || render == RenderConcat || render == RenderString
}

// SlotPart is literal Text, or the output Source, Action and Output name (see
// SlotRef), rendered as the deployment engine renders a value into a string.
type SlotPart struct {
	Text       string `json:"text,omitempty"`
	Source     string `json:"source,omitempty"`
	SourceKind string `json:"sourceKind,omitempty"`
	Action     string `json:"action,omitempty"`
	Output     string `json:"output,omitempty"`
}

// SlotRef names the value at Output, a JSON Pointer. With no Action and no
// SourceKind it is in the resource representation of Source, the target of a
// PUT body of the same approval that the body's work depends on. With
// SourceKind SlotSourceRead it is in the response of a planned GET of Source,
// an existing resource the work depends on and the approval never writes.
// With an Action it is in the response of POST Source/Action, a list action
// the work depends on, and is secret: UCP keeps only keyed digests of it.
type SlotRef struct {
	Source     string
	SourceKind string
	Action     string
	Output     string
}

// SlotSourceRead is the SourceKind of an output read from the first 200
// response to a planned GET of an existing resource.
const SlotSourceRead = "read"

// ValidSlotSourceKind reports whether kind is a SlotRef's SourceKind.
func ValidSlotSourceKind(kind string) bool { return kind == "" || kind == SlotSourceRead }

// ListOutputsWithSecureValues is the action of a nested deployment that
// returns its outputs, secure ones included.
const ListOutputsWithSecureValues = "listOutputsWithSecureValues"

// Secret reports whether r reads a list action's response.
func (r SlotRef) Secret() bool { return r.Action != "" }

// Read reports whether r reads the response to a planned GET of Source.
func (r SlotRef) Read() bool { return r.SourceKind == SlotSourceRead }

// Ref reports whether p reads an output rather than literal text.
func (p SlotPart) Ref() bool { return p.Source != "" }

// SlotRef returns the output p reads.
func (p SlotPart) SlotRef() SlotRef {
	return SlotRef{Source: p.Source, SourceKind: p.SourceKind, Action: p.Action, Output: p.Output}
}

// Refs returns the outputs s reads, in order.
func (s BodySlot) Refs() []SlotRef {
	if s.Parts == nil {
		return []SlotRef{{Source: s.Source, SourceKind: s.SourceKind, Action: s.Action, Output: s.Output}}
	}
	var refs []SlotRef
	for _, part := range s.Parts {
		if part.Ref() {
			refs = append(refs, part.SlotRef())
		}
	}
	return refs
}

// Equal reports whether s and other are the same slot.
func (s BodySlot) Equal(other BodySlot) bool {
	return s.Path == other.Path && s.Source == other.Source && s.SourceKind == other.SourceKind && s.Action == other.Action &&
		s.Output == other.Output && s.Render == other.Render && slices.Equal(s.Parts, other.Parts)
}

// MaxSecurePaths bounds the secure values one approved body masks.
const MaxSecurePaths = 256

// MaxBodySlots bounds the runtime values of one approved body, and the
// outputs its slots read.
const MaxBodySlots = 256

// MaxSlotParts bounds the parts of one combined runtime slot.
const MaxSlotParts = 32

// Equal reports whether b and other pin the same body for the same route.
func (b ApprovedBody) Equal(other ApprovedBody) bool {
	return b.Method == other.Method && b.Target == other.Target && b.Digest == other.Digest &&
		slices.Equal(b.SecurePaths, other.SecurePaths) && slices.EqualFunc(b.Slots, other.Slots, BodySlot.Equal)
}

// ContainsBody reports whether bodies has a body equal to body.
func ContainsBody(bodies []ApprovedBody, body ApprovedBody) bool {
	return slices.ContainsFunc(bodies, body.Equal)
}

// PropertyReference is a resource ID at Path in the body of the write to
// Source. It is evidence for semantic checks, not an approved action.
type PropertyReference struct {
	Source string `json:"source"`
	Path   string `json:"path"`
	Target string `json:"target"`
}

// ActionTarget preserves an approved permission/target pair. Actions and Targets
// alone must never be interpreted as their Cartesian product. Older records
// without Bounds are not accepted by UCP's callback authority.
type ActionTarget struct {
	Action string `json:"action"`
	Target string `json:"target"`
}

// Record holds UCP's approval and its non-renewable hard expiry.
type Record struct {
	ID        string       `json:"recordId"`
	Approval  Approval     `json:"approval"`
	CreatedAt time.Time    `json:"createdAt"`
	ExpiresAt time.Time    `json:"expiresAt"`
	Status    RecordStatus `json:"status"`
	EndedAt   *time.Time   `json:"endedAt,omitempty"`
	// PolicyGeneration is the controller policy generation the record was
	// issued under, set only for policy-bound records (see PolicyBound).
	PolicyGeneration uint64 `json:"policyGeneration,omitempty"`
}

// Active checks only this record's status and hard expiry. It is not an
// authorization decision: callers must also check parent authority and identity.
func (r Record) Active(now time.Time) bool {
	return r.Status == RecordActive && now.Before(r.ExpiresAt)
}

// OperationApproval binds immutable work to UCP's selected component.
// InputHash is the versioned canonical hash from Input.Hash; see BindInput.
type OperationApproval struct {
	ResourceID        string `json:"resourceId"`
	Action            string `json:"action"`
	AssignedComponent string `json:"assignedComponent"`
	InputHash         string `json:"inputHash"`
}

// OriginKind says what kind of deployment content an operation executes.
type OriginKind string

const (
	// OriginTemplate is work from a user-submitted template: the owning
	// record's approval has no recipe.
	OriginTemplate OriginKind = "template"
	// OriginRecipe is work from the pinned recipe in the owning record's
	// Approval.Recipe. A provider-requested recipe is not: see OriginFor.
	OriginRecipe OriginKind = "recipe"
)

// OperationOrigin is UCP-written provenance: whether an operation executes a
// user-submitted template or a recipe, and for a recipe which pinned recipe.
// UCP derives it from the owning record with OriginFor when it creates the
// operation; it is never taken from a caller. Child operations and operations
// under nested records therefore carry the same origin as their parent, since
// nested records keep the parent's recipe. Recipe is set exactly when Kind is
// OriginRecipe and is a copy of Approval.Recipe.
//
// The origin is not part of the canonical input hash or the Envelope: the
// input hash covers only routed request content, and receivers re-derive it
// from the request they received. Readers instead reject a stored operation
// whose origin differs from its record's, so the origin is bound to the
// record's immutable approval.
type OperationOrigin struct {
	Kind   OriginKind       `json:"kind"`
	Recipe *RecipeReference `json:"recipe,omitempty"`
}

// OriginFor derives the only origin UCP stores for operations under approval.
// A recipe a provider requested (see ProviderRequest), and the work nested
// under it, is template work: it runs as its environment's template identity,
// the identity its provider later deletes the recipe's outputs with, rather
// than the recipe identity. Approval.Recipe still pins the recipe.
func OriginFor(a Approval) OperationOrigin {
	if a.Recipe == nil || a.ProviderRequest != nil {
		return OperationOrigin{Kind: OriginTemplate}
	}
	recipe := *a.Recipe
	return OperationOrigin{Kind: OriginRecipe, Recipe: &recipe}
}

// Equal compares origins by value.
func (o OperationOrigin) Equal(other OperationOrigin) bool {
	if o.Kind != other.Kind || (o.Recipe == nil) != (other.Recipe == nil) {
		return false
	}
	return o.Recipe == nil || *o.Recipe == *other.Recipe
}

// Valid reports whether o is a complete origin: a template without a recipe,
// or a recipe with a reference. A zero origin, from an operation stored before
// origins existed, is invalid and fails closed.
func (o OperationOrigin) Valid() bool {
	switch o.Kind {
	case OriginTemplate:
		return o.Recipe == nil
	case OriginRecipe:
		return o.Recipe != nil && o.Recipe.Reference != ""
	}
	return false
}

// Attempt identifies and proves possession of one claim. Proof is returned only
// to the winner and must not be persisted or logged.
type Attempt struct {
	ID         string `json:"attemptId"`
	Generation uint64 `json:"generation"`
	Proof      string `json:"proof,omitempty"`
}

// ProofDigest returns the digest of a canonical 256-bit base64url proof, or
// empty for an invalid proof. The digest is safe to persist, but is not proof.
func (a Attempt) ProofDigest() string {
	if !validProofEncoding(a.Proof) {
		return ""
	}
	digest := sha256.Sum256([]byte(a.Proof))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

func validProofEncoding(value string) bool {
	if len(value) != base64.RawURLEncoding.EncodedLen(sha256.Size) {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}

// Lease records the assigned component's current claim of a running operation.
// Only UCP writes it, through a conditional write. Holder always equals the
// operation's AssignedComponent; AttemptID is a canonical UUID; Generation
// starts at 1 and increases on every reclaim. A lease never extends past the
// owning record's expiry. ProofDigest cannot be used as the winner's proof.
type Lease struct {
	Holder      string    `json:"holder"`
	AttemptID   string    `json:"attemptId"`
	Generation  uint64    `json:"generation"`
	ExpiresAt   time.Time `json:"expiresAt"`
	ProofDigest string    `json:"proofDigest"`
}

// Matches verifies the component, claim coordinates and winner-only proof.
// It does not check operation state or expiry.
func (l Lease) Matches(component string, attempt Attempt) bool {
	digest := attempt.ProofDigest()
	return l.Holder != "" && l.AttemptID != "" && l.Generation != 0 &&
		l.Holder == component && l.AttemptID == attempt.ID && l.Generation == attempt.Generation &&
		digest != "" && subtle.ConstantTimeCompare([]byte(l.ProofDigest), []byte(digest)) == 1
}

// HeldBy reports whether component holds this lease for attempt at now. The
// lease is lost at ExpiresAt. HeldBy does not check the operation or record.
func (l Lease) HeldBy(component string, attempt Attempt, now time.Time) bool {
	return l.Matches(component, attempt) && now.Before(l.ExpiresAt)
}

// Operation identifies one unit of work. Final results survive duplicate reads.
// AsyncOperationID is assigned once by UCP when the operation is created. The
// RP uses it as its async (statusmanager) operation ID. It is never supplied by
// a caller, is not part of the Envelope, and is not equal to ID.
// ParentOperationID names the operation whose lease holder asked UCP for this
// child work. It is lineage only and grants nothing; authority comes from the
// shared record. Origin is UCP-written template-or-recipe provenance; it is
// immutable and always equals OriginFor of the owning record's approval.
type Operation struct {
	ID                string            `json:"operationId"`
	RecordID          string            `json:"recordId"`
	ParentOperationID string            `json:"parentOperationId,omitempty"`
	AsyncOperationID  string            `json:"asyncOperationId"`
	Approval          OperationApproval `json:"approval"`
	Origin            OperationOrigin   `json:"origin"`
	CreatedAt         time.Time         `json:"createdAt"`
	Status            OperationStatus   `json:"status"`
	Lease             *Lease            `json:"lease,omitempty"`
	Result            json.RawMessage   `json:"result,omitempty"`
	// FinishedDelete is durable evidence of the holder's successful conditional
	// delete, saved before removing inventory. It permits completion replay,
	// never another executable attempt, even if the resource ID is recreated.
	FinishedDelete *PendingDelete `json:"finishedDelete,omitempty"`
	// StatusPaths are the status paths a provider returned for a callback
	// operation's asynchronous completion. UCP records them from the
	// provider's response; a submitter's status read must name one of them.
	StatusPaths []string `json:"statusPaths,omitempty"`
	// NestedRecordID is the nested record a parent's callback operation on a
	// nested deployment issued. UCP ends it when the operation fails or is
	// cancelled.
	NestedRecordID string `json:"nestedRecordId,omitempty"`
	// BodyDigest identifies a callback operation's step on its route: the
	// approved body digest UCP matched the request to, or the canonical
	// digest of an unpinned body. UCP derives it; an empty body has none.
	BodyDigest string `json:"bodyDigest,omitempty"`
	// InputFields are truncated digests of each field of the input UCP bound
	// the operation to (see Input.FieldDigests); the body and recipe
	// parameters record only their presence. They are diagnostic: a
	// mismatched claim or receipt names the fields that differ. The force
	// field also gates the deletes a provider cascades (see BoundForce).
	// Operations stored before they were recorded have none.
	InputFields InputFieldDigests `json:"inputFields,omitempty"`
	// Outputs are digests of the values a succeeded callback operation's
	// resource returned at the outputs its record's body slots read, sorted
	// by Output. UCP pins them once, from the response the engine consumed:
	// the provider's synchronous response for the operation, or the first
	// read of its resource after the operation succeeded. It keeps no value.
	Outputs []OutputDigest `json:"outputs,omitempty"`
	// SecretOutputs are keyed digests of the values the first 200 response
	// of a list action returned at the outputs its record's body slots read,
	// sorted by Output: on the action's own callback operation for a Radius
	// list action, or on the nested deployment's latest callback operation
	// for listOutputsWithSecureValues. UCP pins them once, keeps no value
	// and no unkeyed digest, and keys them with a per-installation key it
	// never stores here.
	SecretOutputs []OutputDigest `json:"secretOutputs,omitempty"`
}

// OutputDigest is the digest of the canonical JSON value at Output, a JSON
// Pointer in a response. Digest is empty when the pinned response had no
// value there, so no slot value matches it. Renderings has one entry for
// each render mode the record's combined slots read the output with and the
// engine renders the value in. In SecretOutputs, every digest is keyed.
//
// ArrayLength is the length of the value when it is an array a slot reads in
// render mode RenderConcat, which may join it with other arrays.
type OutputDigest struct {
	Output      string           `json:"output"`
	Digest      string           `json:"digest"`
	Renderings  []RenderedDigest `json:"renderings,omitempty"`
	ArrayLength *int             `json:"arrayLength,omitempty"`
}

// RenderedDigest is the digest of the string the deployment engine renders a
// value as in Render mode, and that string's length in UTF-8 bytes.
type RenderedDigest struct {
	Render string `json:"render"`
	Digest string `json:"digest"`
	Length int    `json:"length"`
}

// Rendering returns d's rendering in render mode, if it has one.
func (d OutputDigest) Rendering(render string) (RenderedDigest, bool) {
	for _, r := range d.Renderings {
		if r.Render == render {
			return r, true
		}
	}
	return RenderedDigest{}, false
}

// StoredOperation keeps result JSON opaque to database adapters that decode
// object data through float64. The reader restores Operation.Result.
type StoredOperation struct {
	Operation
	Result string `json:"result,omitempty"`
}

// Final reports the three irreversible operation states.
func (o Operation) Final() bool {
	return o.Status == OperationSucceeded || o.Status == OperationFailed || o.Status == OperationCancelled
}

// OperationRead binds an operation to its owning record, read after the operation.
// The reads are nontransactional and do not prove effective parent authority, so
// they must not be used alone as an authorization decision. A later revocation
// applies at the next request or step that reads again.
type OperationRead struct {
	Record    *Record
	Operation *Operation
	ETag      string
}

// Reader exposes persisted authority without approval mutation methods.
// Missing IDs and backend failures are distinct errors, never empty approvals.
type Reader interface {
	GetRecord(context.Context, string) (*Record, string, error)
	GetOperation(context.Context, string, string) (*OperationRead, error)
}
