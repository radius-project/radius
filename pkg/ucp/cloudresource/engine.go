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

package cloudresource

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"uuid"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	armrpc_rest "github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/components/database"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"github.com/wI2L/jsondiff"
)

// Engine holds the logic of a plane's resource routes: PUT, GET, and DELETE by alias, POST /:get, and list. Every
// resource UCP deploys has a Record under the resource ID that ends in the template's alias.
//
// The contract is the AWS plane's (pkg/ucp/frontend/controller/awsproxy): PUT and DELETE need the owner header
// (sdkclients.AWSResourceOwnerHeader, which is cloud-neutral), a record of another owner gets 409, a GET of an alias
// with no record gets 404 with the code sdkclients.AWSResourceNoRecordCode, and POST /:get reads the cloud by name or
// properties without saving anything.
type Engine struct {
	plane    *Plane
	store    *Store
	sm       statusmanager.StatusManager
	pathBase string
}

// NewEngine creates an Engine for plane.
func NewEngine(plane *Plane, db database.Client, sm statusmanager.StatusManager, pathBase string) *Engine {
	return &Engine{plane: plane, store: NewStore(db), sm: sm, pathBase: pathBase}
}

// request is a resource request after the common checks.
type request struct {
	id    resources.ID
	scope Scope
	typ   *Type
}

func (r *request) schema() *Schema  { return r.typ.Schema }
func (r *request) handler() Handler { return r.typ.Handler }
func (r *request) alias() string    { return r.id.Name() }
func (r *request) options() Options { return r.typ.Handler.Options() }
func (e *Engine) cloud() string     { return e.plane.DisplayName }
func (e *Engine) badRequest(format string, args ...any) armrpc_rest.Response {
	return armrpc_rest.NewBadRequestResponse(fmt.Sprintf(format, args...))
}

// begin reads the resource ID, its scope, and its type. A non-nil response ends the request.
func (e *Engine) begin(ctx context.Context, httpReq *http.Request) (*request, armrpc_rest.Response) {
	var id resources.ID
	if armCtx := v1.ARMRequestContextFromContext(ctx); armCtx != nil && armCtx.ResourceID.String() != "" {
		id = armCtx.ResourceID
	} else {
		parsed, err := resources.Parse(strings.TrimPrefix(httpReq.URL.Path, e.pathBase))
		if err != nil {
			return nil, e.badRequest("Invalid resource ID: %s", err.Error())
		}
		id = parsed
	}
	scope, err := ScopeOf(id, e.plane.Type, e.plane.ScopeSegments)
	if err != nil {
		return nil, e.badRequest("%s", err.Error())
	}
	typ, err := e.plane.Registry.Lookup(ctx, id.Type())
	if err != nil {
		return nil, armrpc_rest.NewInternalServerErrorARMResponse(v1.ErrorResponse{Error: &v1.ErrorDetails{Code: v1.CodeInternal, Message: fmt.Sprintf("UCP failed to load the %s resource type %s: %s", e.cloud(), id.Type(), err.Error())}})
	}
	if typ == nil {
		return nil, e.badRequest("UCP doesn't support the %s resource type %s.", e.cloud(), id.Type())
	}
	return &request{id: id, scope: scope, typ: typ}, nil
}

// ownerFromRequest returns the owner the caller sent. PUT and DELETE require it.
func (e *Engine) ownerFromRequest(req *http.Request) (string, armrpc_rest.Response) {
	owner := strings.TrimSpace(req.Header.Get(sdkclients.AWSResourceOwnerHeader))
	if owner == "" {
		return "", e.badRequest("The %s header is required to create, update, or delete a %s resource.", sdkclients.AWSResourceOwnerHeader, e.cloud())
	}
	return owner, nil
}

// validateAlias rejects an alias that contains "/", because the alias is the last segment of the resource ID.
func (e *Engine) validateAlias(req *http.Request) armrpc_rest.Response {
	path := req.URL.EscapedPath()
	last := path[strings.LastIndex(path, "/")+1:]
	if strings.Contains(strings.ToLower(last), "%2f") {
		return e.badRequest("The alias of a %s resource must not contain '/', because it is the last segment of the resource ID.", e.cloud())
	}
	return nil
}

// checkOwner returns 409 when the record belongs to another owner. Owners are Radius IDs, which are not
// case-sensitive.
func (e *Engine) checkOwner(rec *Record, owner string) armrpc_rest.Response {
	if strings.EqualFold(rec.Properties.Owner, owner) {
		return nil
	}
	return conflict("The alias %q is already used by %s. Choose another alias, or reference the resource with existing.", rec.Name, rec.Properties.Owner)
}

func conflict(format string, args ...any) armrpc_rest.Response {
	return armrpc_rest.NewConflictResponse(fmt.Sprintf(format, args...))
}

// mustResume reports whether the request must resume the record's operation first: a running operation that is
// stale, or one the cloud accepted that nothing polls.
func mustResume(rec *Record) bool {
	if rec.IsRunning() {
		return rec.IsStale()
	}
	return rec.Properties.OperationID != ""
}

// saveError turns a failed record save into a response: 409 when another request changed the record.
func (e *Engine) saveError(id resources.ID, err error) (armrpc_rest.Response, error) {
	if errors.Is(err, &database.ErrConcurrency{}) {
		return conflict("Another request changed the %s resource %q at the same time. Retry.", e.cloud(), id.Name()), nil
	}
	return nil, fmt.Errorf("failed to save the record of %s: %w", id.String(), err)
}

// requestBody is a request body of the form {"name": ..., "properties": {...}}, and for POST /:get also {"alias": ...}.
type requestBody struct {
	Alias      string          `json:"alias,omitempty"`
	Name       json.RawMessage `json:"name"`
	Properties map[string]any  `json:"properties"`
}

func readRequestBody(req *http.Request) (*requestBody, error) {
	defer req.Body.Close()
	body := &requestBody{}
	if err := json.NewDecoder(req.Body).Decode(body); err != nil {
		return nil, err
	}
	if body.Properties == nil {
		body.Properties = map[string]any{}
	}
	return body, nil
}

// nameString returns the top-level name, which names a cloud resource that already exists: a PUT takes it over, and
// POST /:get reads it.
func (b *requestBody) nameString() (string, error) {
	if len(b.Name) == 0 || string(b.Name) == "null" {
		return "", nil
	}
	var name string
	if err := json.Unmarshal(b.Name, &name); err != nil {
		return "", errors.New("name must be a string")
	}
	return strings.TrimSpace(name), nil
}

// applied is what a successful deploy records: the properties without write-only values, and the fingerprints of the
// write-only values.
type applied struct {
	properties   map[string]any
	fingerprints *Fingerprints
}

// Put creates or updates the cloud resource under the alias in the URL.
//
//  1. Read the record. A running operation gets 409, unless it is stale or nothing polls it, and then the request
//     resumes it (see resume). A record whose first create hasn't finished sends it again, after it checks whether
//     the cloud already has the resource by the identifier.
//  2. With no resource in the record, look the resource up by the top-level name, or by the identifier the properties
//     give. If the cloud has it and no other alias holds it, take it over. Otherwise save the record with a client
//     token and the identifier, and create.
//  3. With a resource, compute the update from the template, the last deploy, and the cloud. When nothing differs,
//     save the deploy's properties and return 200 without calling the cloud.
//  4. Save the deploy's properties as pending before calling the cloud, start the operation, save it on the record,
//     queue it, and return 201. The worker waits for the cloud and updates the record.
func (e *Engine) Put(ctx context.Context, httpReq *http.Request) (armrpc_rest.Response, error) {
	logger := ucplog.FromContextOrDiscard(ctx)
	r, resp := e.begin(ctx, httpReq)
	if resp != nil {
		return resp, nil
	}
	if resp := e.validateAlias(httpReq); resp != nil {
		return resp, nil
	}
	owner, resp := e.ownerFromRequest(httpReq)
	if resp != nil {
		return resp, nil
	}
	body, err := readRequestBody(httpReq)
	if err != nil {
		return e.badRequest("failed to read request body: %s", err.Error()), nil
	}
	name, err := body.nameString()
	if err != nil {
		return e.badRequest("%s", err.Error()), nil
	}

	// Read-only values are the cloud's: a template that sets one, such as an id it copied, doesn't change it.
	properties := r.schema().WithDefaults(withoutPaths(body.Properties, r.schema().ReadOnlyPaths()), r.scope)
	if missing := missingRequired(r.schema(), properties); len(missing) > 0 && name == "" {
		return e.badRequest("The %s resource %q must set the properties %s.", e.cloud(), r.alias(), strings.Join(missing, ", ")), nil
	}
	if validator, ok := r.handler().(Validator); ok {
		if err := validator.Validate(properties); err != nil {
			return e.handleError(ctx, r, err)
		}
	}
	var key *FingerprintKey
	if len(r.schema().WriteOnlyProperties) > 0 && e.plane.FingerprintKey != nil {
		key, _ = e.plane.FingerprintKey()
	}
	fingerprints, err := fingerprintsOf(key, r.id.String(), r.schema(), properties)
	if err != nil {
		return nil, err
	}
	deploy := applied{properties: withoutPaths(properties, r.schema().WriteOnlyPaths()), fingerprints: fingerprints}
	// From here on the properties are the cloud's. The record keeps the Radius-only ones, and the handler gets them apart.
	ctx = WithRadiusOnly(ctx, r.schema().radiusOnly(properties))
	properties = withoutPaths(properties, r.schema().RadiusOnlyPaths())

	rec, etag, err := e.store.Get(ctx, r.id)
	if err != nil {
		return nil, err
	}
	if rec != nil {
		if resp := e.checkOwner(rec, owner); resp != nil {
			return resp, nil
		}
		if rec.IsRunning() && !rec.IsStale() {
			return conflict("Another operation on the %s resource %q is still running. Retry when it finishes.", e.cloud(), r.alias()), nil
		}
		if mustResume(rec) {
			rec, etag, resp, err = e.resume(ctx, r, rec, etag, v1.OperationPut)
			if resp != nil || err != nil {
				return resp, err
			}
		}
		if name != "" && rec.Properties.Identifier != "" && name != rec.Properties.Identifier {
			return conflict("The alias %q already refers to the %s resource %q, so it can't take over %q.", r.alias(), e.cloud(), rec.Properties.Identifier, name), nil
		}
	}
	if rec == nil {
		rec = NewRecord(r.id, owner)
	}

	identifier := rec.Properties.Identifier
	if identifier == "" {
		identifier = name
	}
	if identifier == "" {
		if identifier, err = r.schema().Identifier(properties); err != nil {
			return e.badRequest("%s", err.Error()), nil
		}
	}
	if rec.Properties.Identifier != "" {
		if fromProperties, _ := r.schema().Identifier(properties); fromProperties != "" && fromProperties != rec.Properties.Identifier {
			return e.badRequest("The alias %q refers to the %s resource %q, and its identifier can't change. Delete it and deploy again, or use another alias.", r.alias(), e.cloud(), rec.Properties.Identifier), nil
		}
	}

	if identifier != "" {
		current, err := e.read(ctx, r, identifier)
		if err != nil {
			return e.handleError(ctx, r, err)
		}
		if current != nil {
			if rec.Properties.Identifier == "" && !rec.IsFirstCreate() {
				if resp, err := e.checkIdentifier(ctx, r, identifier); resp != nil || err != nil {
					return resp, err
				}
				logger.Info("Taking over an existing cloud resource", "alias", r.alias(), "identifier", identifier)
			}
			return e.update(ctx, r, rec, etag, identifier, current, properties, deploy)
		}
		if rec.Properties.Identifier != "" && !rec.IsFirstCreate() {
			logger.Info("The cloud resource of an alias no longer exists; creating it again", "alias", r.alias(), "identifier", identifier)
		}
	}
	if name != "" {
		if fromProperties, _ := r.schema().Identifier(properties); fromProperties != name {
			return e.badRequest("name %q doesn't match a %s resource of type %s. Set name only to take over an existing resource, or remove it and set the identifier properties to create one.", name, e.cloud(), r.id.Type()), nil
		}
	}
	return e.create(ctx, r, rec, etag, identifier, properties, deploy)
}

// missingRequired returns the schema's required properties the template doesn't set.
func missingRequired(schema *Schema, properties map[string]any) []string {
	missing := []string{}
	for _, name := range schema.Required {
		if v, ok := properties[name]; !ok || v == nil {
			missing = append(missing, name)
		}
	}
	return missing
}

// read reads the cloud resource by its identifier, without write-only values. It returns nil when the cloud has none.
func (e *Engine) read(ctx context.Context, r *request, identifier string) (map[string]any, error) {
	properties, err := r.handler().Read(ctx, r.scope, identifier)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return withoutPaths(properties, r.schema().WriteOnlyPaths()), nil
}

// checkIdentifier returns 409 when another alias's record has the identifier in the type's identity scope, so two
// aliases never manage the same cloud resource. With an identity scope of project, that includes an alias in another
// location of the project.
func (e *Engine) checkIdentifier(ctx context.Context, r *request, identifier string) (armrpc_rest.Response, error) {
	holder, err := e.store.FindByIdentifier(ctx, r.id, r.scope, identifier, r.schema().Metadata.IdentityScope)
	if err != nil {
		return nil, err
	}
	if holder != "" {
		return conflict("The %s resource %q is already managed under the alias %q (%s). Reference it with existing instead, or delete it from the other alias first.", e.cloud(), identifier, AliasOf(holder), holder), nil
	}
	return nil, nil
}

// update updates the cloud resource current, which the cloud has under identifier.
func (e *Engine) update(ctx context.Context, r *request, rec *Record, etag string, identifier string, current map[string]any, properties map[string]any, deploy applied) (armrpc_rest.Response, error) {
	logger := ucplog.FromContextOrDiscard(ctx)
	rec.Properties.Identifier = identifier
	if deploy.fingerprints != nil && (rec.Properties.Fingerprints == nil || rec.Properties.Fingerprints.Partial) && rec.Properties.LastApplied == nil {
		// UCP took the resource over, so it doesn't know every write-only value the resource has.
		deploy.fingerprints.Partial = true
	}

	cmp, err := compare(rec, r.scope, r.schema(), current, properties, deploy.fingerprints)
	if err != nil {
		return nil, err
	}
	if len(cmp.createOnly) > 0 {
		return e.badRequest("The %s resource %q can't change these properties after it is created: %s. Set them back, or delete the resource and deploy again.", e.cloud(), r.alias(), strings.Join(cmp.createOnly, ", ")), nil
	}

	responseProperties := responseProperties(current, deploy.properties)
	responseBody := map[string]any{"id": r.id.String(), "name": r.alias(), "type": r.id.Type(), "properties": responseProperties}

	if len(cmp.patch) == 0 {
		// Nothing to change in the cloud, but the record takes this deploy's properties, so a property the template
		// sets now and removes later is cleared then.
		rec.Properties.PendingLastApplied = deploy.properties
		rec.Properties.PendingFingerprints = deploy.fingerprints
		rec.applyPending()
		if _, err := e.store.Save(ctx, rec, etag); err != nil {
			return e.saveError(r.id, err)
		}
		responseProperties["provisioningState"] = v1.ProvisioningStateSucceeded
		return armrpc_rest.NewOKResponse(responseBody), nil
	}

	prior := rec.ProvisioningState()
	// The same change sent again after an unknown outcome keeps its key, so a cloud that takes idempotency keys
	// applies it once. A different change gets a new key.
	digest := patchDigest(cmp.patch)
	if rec.Properties.UpdateToken == "" || rec.Properties.UpdateDigest != digest {
		rec.Properties.UpdateToken = uuid.New().String()
		rec.Properties.UpdateDigest = digest
	}
	rec.Properties.PendingLastApplied = deploy.properties
	rec.Properties.PendingFingerprints = deploy.fingerprints
	etag, resp, err := e.reserve(ctx, r, rec, etag, OperationUpdate)
	if resp != nil || err != nil {
		return resp, err
	}

	logger.Info("Updating cloud resource", "alias", r.alias(), "identifier", identifier, "patch", len(cmp.patch))
	started, err := r.handler().Update(ctx, UpdateRequest{
		Scope:      r.scope,
		Identifier: identifier,
		Current:    current,
		Desired:    properties,
		Patch:      cmp.patch,
		Token:      rec.Properties.UpdateToken,
	})
	if err != nil {
		e.release(ctx, r, rec, etag, func(rec *Record) {
			rec.settle(outcomeOf(err), errorDetails(err, r.id))
			if prior != "" && outcomeOf(err) == OutcomeRejected {
				rec.SetProvisioningState(prior)
			}
		})
		return e.handleError(ctx, r, err)
	}

	operationID, err := e.track(ctx, r, rec, etag, v1.OperationPut, OperationUpdate, started.Token)
	if err != nil {
		return nil, err
	}
	responseProperties["provisioningState"] = v1.ProvisioningStateUpdating
	return e.asyncResponse(r.id, responseBody, http.StatusCreated, operationID), nil
}

// patchDigest returns a digest of a patch, which tells two attempts of the same change from different changes.
func patchDigest(patch jsondiff.Patch) string {
	data, _ := json.Marshal(patch)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// create creates the cloud resource. The record is saved with a client token and the identifier before the cloud is
// called, so a retry finds the create instead of making a second resource.
func (e *Engine) create(ctx context.Context, r *request, rec *Record, etag string, identifier string, properties map[string]any, deploy applied) (armrpc_rest.Response, error) {
	logger := ucplog.FromContextOrDiscard(ctx)
	replay := rec.IsFirstCreate()
	if identifier == "" && !r.schema().ServerAssignedName {
		return e.badRequest("Set the identifier properties of the %s resource %q (%s) to create it.", e.cloud(), r.alias(), strings.Join(r.schema().PrimaryIdentifier, ", ")), nil
	}
	if identifier == "" && replay && r.options().Recovery != RecoverByResend {
		// The cloud assigns the identifier, and UCP lost the reply of a create. It looks for what the create made.
		finder, ok := r.handler().(Finder)
		if !ok || r.options().Recovery != RecoverBySearch {
			return conflict("A create of the %s resource %q may have made a resource UCP can't find. Check %s for it, then delete the alias and deploy again.", e.cloud(), r.alias(), e.cloud()), nil
		}
		found, err := finder.Find(ctx, CreateRequest{Scope: r.scope, Properties: properties, ClientToken: rec.Properties.ClientToken, FromRecord: true, IntentAt: rec.intentAt()})
		if err != nil {
			return conflict("A create of the %s resource %q may have made a resource, and UCP can't tell which: %s. Check %s, then delete the alias and deploy again.", e.cloud(), r.alias(), err.Error(), e.cloud()), nil
		}
		if found != "" {
			logger.Info("Found the resource a lost create made", "alias", r.alias(), "identifier", found)
			current, err := e.read(ctx, r, found)
			if err != nil {
				return e.handleError(ctx, r, err)
			}
			if current != nil {
				return e.update(ctx, r, rec, etag, found, current, properties, deploy)
			}
		}
		logger.Info("The lost create made no resource; creating it again", "alias", r.alias())
	}
	if !replay {
		rec.Properties.ClientToken = uuid.New().String()
		now := Now().UTC()
		rec.Properties.CreateIntentAt = &now
	}
	if resp, err := e.checkIdentifier(ctx, r, identifier); resp != nil || err != nil {
		return resp, err
	}

	rec.Properties.Identifier = identifier
	rec.Properties.PendingLastApplied = deploy.properties
	rec.Properties.PendingFingerprints = deploy.fingerprints
	rec.Properties.LastApplied = nil
	rec.Properties.Fingerprints = nil
	etag, resp, err := e.reserve(ctx, r, rec, etag, OperationCreate)
	if resp != nil || err != nil {
		return resp, err
	}

	logger.Info("Creating cloud resource", "alias", r.alias(), "identifier", identifier, "replay", replay)
	started, err := r.handler().Create(ctx, CreateRequest{
		Scope:       r.scope,
		Identifier:  identifier,
		Properties:  properties,
		ClientToken: rec.Properties.ClientToken,
	})
	if err != nil {
		if outcomeOf(err) == OutcomeRejected && !replay {
			// The cloud rejected the first attempt, so nothing exists: remove the record, and the next deploy starts
			// over.
			if delErr := e.store.DeleteIfUnchanged(ctx, r.id, etag); delErr != nil {
				logger.Error(delErr, "Failed to remove the record after the cloud rejected a create", "alias", r.alias())
			}
			return e.handleError(ctx, r, err)
		}
		// The cloud may have the create. The record keeps its client token and identifier, so the next deploy looks
		// for the resource first. An identifier the cloud assigned is kept too, though the call failed.
		e.release(ctx, r, rec, etag, func(rec *Record) {
			if started.Identifier != "" {
				rec.Properties.Identifier = started.Identifier
			}
			rec.Properties.PendingOperation = ""
			rec.Properties.LastError = errorDetails(err, r.id)
			rec.SetProvisioningState(v1.ProvisioningStateAccepted)
		})
		return e.handleError(ctx, r, err)
	}
	if started.Identifier != "" {
		rec.Properties.Identifier = started.Identifier
	}

	operationID, err := e.track(ctx, r, rec, etag, v1.OperationPut, OperationCreate, started.Token)
	if err != nil {
		return nil, err
	}
	responseProperties := responseProperties(nil, deploy.properties)
	responseProperties["provisioningState"] = v1.ProvisioningStateProvisioning
	responseBody := map[string]any{"id": r.id.String(), "name": r.alias(), "type": r.id.Type(), "properties": responseProperties}
	return e.asyncResponse(r.id, responseBody, http.StatusCreated, operationID), nil
}

// responseProperties returns the cloud's properties with the template's over them, without write-only values.
func responseProperties(current map[string]any, desired map[string]any) map[string]any {
	out := map[string]any{}
	_ = convert(current, &out)
	if out == nil {
		out = map[string]any{}
	}
	for k, v := range desired {
		out[k] = v
	}
	return out
}

// reserve saves the record with op in progress before UCP calls the cloud, so a competing PUT or DELETE gets 409
// until the operation finishes, or goes stale and the next request resumes it. It returns the new ETag.
func (e *Engine) reserve(ctx context.Context, r *request, rec *Record, etag string, op Operation) (string, armrpc_rest.Response, error) {
	now := Now().UTC()
	rec.Properties.PendingOperation = op
	rec.Properties.OperationID = ""
	rec.Properties.OperationToken = ""
	rec.Properties.OperationStartedAt = &now
	if op != OperationUpdate {
		rec.Properties.UpdateToken, rec.Properties.UpdateDigest = "", ""
	}
	rec.SetProvisioningState(stateOf(op))
	etag, err := e.store.Save(ctx, rec, etag)
	if err != nil {
		resp, err := e.saveError(r.id, err)
		return "", resp, err
	}
	return etag, nil, nil
}

// release undoes a reservation after the cloud didn't take the call, so the next request doesn't wait for it to go
// stale. A failed save is logged: the reservation then goes stale and is resumed.
func (e *Engine) release(ctx context.Context, r *request, rec *Record, etag string, change func(rec *Record)) {
	change(rec)
	if _, err := e.store.Save(ctx, rec, etag); err != nil {
		ucplog.FromContextOrDiscard(ctx).Error(err, "Failed to release an operation the cloud didn't take", "alias", r.alias())
	}
}

// track saves the operation the cloud accepted on the record, still in progress, and queues it.
func (e *Engine) track(ctx context.Context, r *request, rec *Record, etag string, method v1.OperationMethod, op Operation, token string) (uuid.UUID, error) {
	operationID := uuid.New()
	rec.Properties.OperationID = operationID.String()
	rec.Properties.OperationToken = token
	rec.Properties.PendingOperation = op
	rec.SetProvisioningState(stateOf(op))
	etag, err := e.store.Save(ctx, rec, etag)
	if err != nil {
		return uuid.UUID{}, fmt.Errorf("%s accepted the request for the alias %q, but UCP failed to save it. Deploy again to continue it: %w", e.cloud(), r.alias(), err)
	}
	if err := e.queue(ctx, r, method, operationID, r.options().Timeout(op)); err != nil {
		// Nothing polls the operation, so the next request queues it again (see resume).
		e.release(ctx, r, rec, etag, func(rec *Record) {
			rec.SetProvisioningState(v1.ProvisioningStateAccepted)
		})
		return uuid.UUID{}, err
	}
	return operationID, nil
}

// queue queues the operation on UCP's async backend, which runs it for at most timeout.
func (e *Engine) queue(ctx context.Context, r *request, method v1.OperationMethod, operationID uuid.UUID, timeout time.Duration) error {
	if e.sm == nil {
		return errors.New("async operations are not available: the status manager is not configured")
	}
	sCtx := &v1.ARMRequestContext{}
	if armCtx := v1.ARMRequestContextFromContext(ctx); armCtx != nil {
		copied := *armCtx
		sCtx = &copied
	}
	sCtx.ResourceID = r.id
	sCtx.OperationID = operationID
	sCtx.OperationType = v1.OperationType{Type: e.plane.OperationType(), Method: method}
	return e.sm.QueueAsyncOperation(ctx, sCtx, statusmanager.QueueOperationOptions{
		OperationTimeout: timeout,
		RetryAfter:       RetryAfter,
	})
}

// RetryAfter is how long a caller waits between polls of an operation's status. Most cloud operations take seconds,
// so it is much shorter than ARM's default of 60 seconds.
var RetryAfter = 5 * time.Second

func (e *Engine) asyncResponse(id resources.ID, body any, code int, operationID uuid.UUID) armrpc_rest.Response {
	resp := armrpc_rest.NewAsyncOperationResponse(body, v1.LocationGlobal, code, id, operationID, "", id.RootScope(), e.pathBase)
	resp.RetryAfter = RetryAfter
	return resp
}

// resume handles a stale operation, or one nothing polls. When the cloud accepted it (an operation ID on the record),
// resume queues it again so a worker polls it, and the request gets its response, or 409 when it is of another kind.
// Otherwise UCP reserved the record and may or may not have reached the cloud:
//
//   - create: the record keeps its client token, identifier, and pending values, and the request continues: a PUT
//     looks for the resource and sends the create again, and a DELETE deletes what the cloud has.
//   - update: the pending values count as possibly applied, and the request continues.
//   - delete: a DELETE continues and deletes again. A PUT gets 409 after it sends the delete again.
//
// It returns the record to continue with, or a response that ends the request.
func (e *Engine) resume(ctx context.Context, r *request, rec *Record, etag string, method v1.OperationMethod) (*Record, string, armrpc_rest.Response, error) {
	logger := ucplog.FromContextOrDiscard(ctx)
	op := rec.Properties.PendingOperation

	if rec.Properties.OperationID != "" {
		logger.Info("Resuming an operation nothing is polling", "alias", r.alias(), "operation", op)
		operationID, err := uuid.Parse(rec.Properties.OperationID)
		if err != nil {
			return nil, "", nil, fmt.Errorf("the record of %s has the invalid operation ID %q", r.id.String(), rec.Properties.OperationID)
		}
		queueMethod := v1.OperationPut
		if op == OperationDelete {
			queueMethod = v1.OperationDelete
		}
		rec.SetProvisioningState(stateOf(op))
		if _, err := e.store.Save(ctx, rec, etag); err != nil {
			resp, err := e.saveError(r.id, err)
			return nil, "", resp, err
		}
		if err := e.queue(ctx, r, queueMethod, operationID, r.options().Timeout(op)); err != nil {
			return nil, "", nil, err
		}
		if queueMethod != method {
			return nil, "", conflict("An interrupted %s of the %s resource %q was resumed. Retry when it finishes.", strings.ToLower(string(op)), e.cloud(), r.alias()), nil
		}
		if method == v1.OperationDelete {
			return nil, "", e.asyncResponse(r.id, map[string]any{}, http.StatusAccepted, operationID), nil
		}
		body := map[string]any{"id": r.id.String(), "name": r.alias(), "type": r.id.Type(), "properties": map[string]any{"provisioningState": stateOf(op)}}
		return nil, "", e.asyncResponse(r.id, body, http.StatusCreated, operationID), nil
	}

	logger.Info("Recovering an operation UCP reserved but didn't track", "alias", r.alias(), "operation", op)
	switch op {
	case OperationDelete:
		if method == v1.OperationDelete {
			return rec, etag, nil, nil
		}
		resp, err := e.startDelete(ctx, r, rec, etag)
		if err != nil {
			return nil, "", nil, err
		}
		if _, ok := resp.(*armrpc_rest.NoContentResponse); ok || isAsync(resp) {
			return nil, "", conflict("An interrupted delete of the %s resource %q was resumed. Retry when it finishes.", e.cloud(), r.alias()), nil
		}
		return nil, "", resp, nil
	case OperationCreate:
		rec.Properties.PendingOperation = ""
		rec.SetProvisioningState(v1.ProvisioningStateAccepted)
	default:
		rec.settle(OutcomeUnknown, nil)
	}
	etag, err := e.store.Save(ctx, rec, etag)
	if err != nil {
		resp, err := e.saveError(r.id, err)
		return nil, "", resp, err
	}
	return rec, etag, nil, nil
}

func isAsync(resp armrpc_rest.Response) bool {
	_, ok := resp.(*armrpc_rest.AsyncOperationResponse)
	return ok
}

// Delete deletes the cloud resource under the alias in the URL. An alias with no record returns 204 without calling
// the cloud, so a retried DELETE never deletes a different resource that happens to have the alias as its name.
func (e *Engine) Delete(ctx context.Context, httpReq *http.Request) (armrpc_rest.Response, error) {
	r, resp := e.begin(ctx, httpReq)
	if resp != nil {
		return resp, nil
	}
	owner, resp := e.ownerFromRequest(httpReq)
	if resp != nil {
		return resp, nil
	}
	rec, etag, err := e.store.Get(ctx, r.id)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return armrpc_rest.NewNoContentResponse(), nil
	}
	if resp := e.checkOwner(rec, owner); resp != nil {
		return resp, nil
	}
	if rec.IsRunning() && !rec.IsStale() {
		return conflict("Another operation on the %s resource %q is still running. Retry when it finishes.", e.cloud(), r.alias()), nil
	}
	if mustResume(rec) {
		rec, etag, resp, err = e.resume(ctx, r, rec, etag, v1.OperationDelete)
		if resp != nil || err != nil {
			return resp, err
		}
	}
	return e.startDelete(ctx, r, rec, etag)
}

// startDelete reserves the record and deletes its cloud resource, and the worker removes the record when the cloud
// finishes. The type's onDelete metadata can change that: nothing removes only the record, leave keeps the record,
// reject returns 400 while the resource exists, and reset has the handler's Resetter reset the resource.
func (e *Engine) startDelete(ctx context.Context, r *request, rec *Record, etag string) (armrpc_rest.Response, error) {
	logger := ucplog.FromContextOrDiscard(ctx)
	identifier := rec.Properties.Identifier
	if identifier == "" {
		// The record holds no resource, such as after a create the cloud never took.
		return e.removeRecord(ctx, r, etag)
	}
	onDelete := r.schema().OnDeleteAction()
	switch onDelete {
	case OnDeleteNothing:
		return e.removeRecord(ctx, r, etag)
	case OnDeleteLeave:
		return armrpc_rest.NewNoContentResponse(), nil
	case OnDeleteReject:
		current, err := e.read(ctx, r, identifier)
		if err != nil {
			return e.handleError(ctx, r, err)
		}
		if current == nil {
			return e.removeRecord(ctx, r, etag)
		}
		return e.badRequest("Resources of type %s can't be deleted through Radius. Remove %q from the template only after you delete it in %s.", r.id.Type(), r.alias(), e.cloud()), nil
	}

	prior := rec.ProvisioningState()
	etag, resp, err := e.reserve(ctx, r, rec, etag, OperationDelete)
	if resp != nil || err != nil {
		return resp, err
	}
	logger.Info("Deleting cloud resource", "alias", r.alias(), "identifier", identifier)
	ctx = WithRadiusOnly(ctx, r.schema().radiusOnly(rec.Properties.LastApplied))
	var started Started
	if onDelete == OnDeleteReset {
		resetter, ok := r.handler().(Resetter)
		if !ok {
			// A type that resets on delete must never delete: the resource is a setting the cloud always has.
			err = &Failure{Message: fmt.Sprintf("The type %s resets on delete, but UCP has no way to reset it, so %q was left unchanged.", r.id.Type(), r.alias()), ClientError: true, Outcome: OutcomeRejected}
		} else {
			started, err = resetter.Reset(ctx, r.scope, identifier)
		}
	} else {
		started, err = r.handler().Delete(ctx, r.scope, identifier)
	}
	if errors.Is(err, ErrNotFound) {
		return e.removeRecord(ctx, r, etag)
	}
	if err != nil {
		e.release(ctx, r, rec, etag, func(rec *Record) {
			rec.Properties.PendingOperation = ""
			rec.Properties.OperationStartedAt = nil
			rec.Properties.LastError = errorDetails(err, r.id)
			rec.SetProvisioningState(prior)
			if prior == "" || rec.IsRunning() {
				rec.SetProvisioningState(v1.ProvisioningStateFailed)
			}
		})
		return e.handleError(ctx, r, err)
	}
	operationID, err := e.track(ctx, r, rec, etag, v1.OperationDelete, OperationDelete, started.Token)
	if err != nil {
		return nil, err
	}
	return e.asyncResponse(r.id, map[string]any{}, http.StatusAccepted, operationID), nil
}

// removeRecord removes the record when the cloud has nothing to delete, if it is unchanged since etag.
func (e *Engine) removeRecord(ctx context.Context, r *request, etag string) (armrpc_rest.Response, error) {
	if err := e.store.DeleteIfUnchanged(ctx, r.id, etag); errors.Is(err, &database.ErrConcurrency{}) {
		return e.saveError(r.id, err)
	} else if err != nil {
		return nil, fmt.Errorf("the %s resource for the alias %q is deleted, but UCP failed to remove its record. Delete again: %w", e.cloud(), r.alias(), err)
	}
	return armrpc_rest.NewNoContentResponse(), nil
}

// Get reads the cloud resource under the alias in the URL: the record, then the cloud by the record's identifier. It
// always reads the cloud, so the result shows changes made outside Radius. It doesn't check the owner.
func (e *Engine) Get(ctx context.Context, httpReq *http.Request) (armrpc_rest.Response, error) {
	r, resp := e.begin(ctx, httpReq)
	if resp != nil {
		return resp, nil
	}
	return e.getByAlias(ctx, r)
}

func (e *Engine) getByAlias(ctx context.Context, r *request) (armrpc_rest.Response, error) {
	rec, _, err := e.store.Get(ctx, r.id)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return e.noRecordResponse(r.id), nil
	}
	if rec.Properties.Identifier == "" {
		return armrpc_rest.NewNotFoundResponse(r.id), nil
	}
	current, err := e.read(ctx, r, rec.Properties.Identifier)
	if err != nil {
		return e.handleError(ctx, r, err)
	}
	if current == nil {
		return armrpc_rest.NewNotFoundResponse(r.id), nil
	}
	return armrpc_rest.NewOKResponse(map[string]any{"id": r.id.String(), "name": r.alias(), "type": r.id.Type(), "properties": current}), nil
}

// noRecordResponse returns the 404 for a resource ID with no record. Its code, shared with the AWS plane, tells it
// apart from a record whose cloud resource is gone, so a caller can read a resource Radius didn't deploy with
// POST /:get instead.
func (e *Engine) noRecordResponse(id resources.ID) armrpc_rest.Response {
	return &armrpc_rest.NotFoundResponse{Body: v1.ErrorResponse{Error: &v1.ErrorDetails{
		Code:    sdkclients.AWSResourceNoRecordCode,
		Message: fmt.Sprintf("UCP has no record of the %s resource %q. Deploy it by alias, or reference it with existing and name or properties.", e.cloud(), id.String()),
		Target:  id.String(),
	}}}
}

// GetWithPost reads a cloud resource for a Bicep existing block, without saving anything: by the top-level name, or
// else by the identifier the properties give, or else, when the body has only an alias, through the alias's record
// as GET does.
func (e *Engine) GetWithPost(ctx context.Context, httpReq *http.Request) (armrpc_rest.Response, error) {
	r, resp := e.begin(ctx, httpReq)
	if resp != nil {
		return resp, nil
	}
	collection := strings.TrimSuffix(strings.TrimSuffix(r.id.String(), "/"+r.id.Name()), "/")
	body, err := readRequestBody(httpReq)
	if err != nil {
		return e.badRequest("failed to read request body: %s", err.Error()), nil
	}
	identifier, err := body.nameString()
	if err != nil {
		return e.badRequest("%s", err.Error()), nil
	}
	if identifier == "" {
		if identifier, err = r.schema().Identifier(r.schema().WithDefaults(body.Properties, r.scope)); err != nil {
			return e.badRequest("%s", err.Error()), nil
		}
	}
	// A Bicep existing block always sends its alias, which the types require, so the name and properties come first.
	// Only an alias alone reads through the alias's record.
	if alias := strings.TrimSpace(body.Alias); identifier == "" && alias != "" {
		if strings.Contains(alias, "/") {
			return e.badRequest("The alias of a %s resource must not contain '/'.", e.cloud()), nil
		}
		id, err := resources.ParseResource(collection + "/" + alias)
		if err != nil {
			return e.badRequest("%s", err.Error()), nil
		}
		return e.getByAlias(ctx, &request{id: id, scope: r.scope, typ: r.typ})
	}
	if identifier == "" {
		return e.badRequest("Set alias, name, or the identifier properties (%s) to reference a %s resource of type %s with existing.", strings.Join(r.schema().PrimaryIdentifier, ", "), e.cloud(), r.id.Type()), nil
	}
	current, err := e.read(ctx, r, identifier)
	if err != nil {
		return e.handleError(ctx, r, err)
	}
	if current == nil {
		return armrpc_rest.NewNotFoundMessageResponse(fmt.Sprintf("The %s resource %q of type %s doesn't exist.", e.cloud(), identifier, r.id.Type())), nil
	}
	return armrpc_rest.NewOKResponse(map[string]any{
		"id":         collection + "/" + url.PathEscape(identifier),
		"name":       identifier,
		"type":       r.id.Type(),
		"properties": current,
	}), nil
}

// List returns the records of the type in the scope, with the properties of their last deploy. It doesn't call the
// cloud.
func (e *Engine) List(ctx context.Context, httpReq *http.Request) (armrpc_rest.Response, error) {
	var id resources.ID
	if armCtx := v1.ARMRequestContextFromContext(ctx); armCtx != nil {
		id = armCtx.ResourceID
	}
	scope, err := ScopeOf(id, e.plane.Type, e.plane.ScopeSegments)
	if err != nil {
		return e.badRequest("%s", err.Error()), nil
	}
	recs, err := e.store.List(ctx, scope, id.Type())
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, rec := range recs {
		properties := map[string]any{}
		_ = convert(rec.Properties.LastApplied, &properties)
		if properties == nil {
			properties = map[string]any{}
		}
		properties["provisioningState"] = rec.ProvisioningState()
		items = append(items, map[string]any{"id": rec.ID, "name": rec.Name, "type": rec.Type, "properties": properties})
	}
	slices.SortFunc(items, func(a, b any) int {
		return strings.Compare(a.(map[string]any)["id"].(string), b.(map[string]any)["id"].(string))
	})
	return armrpc_rest.NewOKResponse(map[string]any{"value": items}), nil
}

// outcomeOf returns how much of a failed start call the cloud applied: a Failure says, NotReady and a client failure
// changed nothing, and any other error is unknown.
func outcomeOf(err error) Outcome {
	var failure *Failure
	if errors.As(err, &failure) {
		if failure.Outcome == OutcomeUnknown && failure.ClientError {
			return OutcomeRejected
		}
		return failure.Outcome
	}
	var notReady *NotReady
	if errors.As(err, &notReady) {
		return OutcomeRejected
	}
	return OutcomeUnknown
}

// errorDetails returns the error details of a failed call.
func errorDetails(err error, id resources.ID) *v1.ErrorDetails {
	code := v1.CodeInternal
	var failure *Failure
	if errors.As(err, &failure) && failure.ClientError {
		code = v1.CodeInvalid
	}
	return &v1.ErrorDetails{Code: code, Message: err.Error(), Target: id.String()}
}

// handleError turns a handler's error into a response: 400 for a client failure, 409 for a conflict or NotReady, 429
// for throttling, 404 for ErrNotFound, and 500 otherwise, with the handler's message.
func (e *Engine) handleError(ctx context.Context, r *request, err error) (armrpc_rest.Response, error) {
	ucplog.FromContextOrDiscard(ctx).Info("A cloud call failed", "alias", r.alias(), "error", err.Error())
	var failure *Failure
	var notReady *NotReady
	switch {
	case errors.Is(err, ErrNotFound):
		return armrpc_rest.NewNotFoundResponse(r.id), nil
	case errors.As(err, &notReady):
		return conflict("%s", notReady.Reason), nil
	case errors.As(err, &failure) && failure.Throttled:
		return armrpc_rest.NewTooManyRequestsARMResponse(v1.ErrorResponse{Error: &v1.ErrorDetails{Code: "Throttled", Message: failure.Message, Target: r.id.String()}}), nil
	case errors.As(err, &failure) && failure.Conflict:
		return conflict("%s", failure.Message), nil
	case errors.As(err, &failure) && failure.ClientError:
		return e.badRequest("%s", failure.Message), nil
	}
	return armrpc_rest.NewInternalServerErrorARMResponse(v1.ErrorResponse{Error: &v1.ErrorDetails{Code: v1.CodeInternal, Message: err.Error(), Target: r.id.String()}}), nil
}
