/*
Copyright 2023 The Radius Authors.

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

package awsproxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	"uuid"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudcontrol"
	cctypes "github.com/aws/aws-sdk-go-v2/service/cloudcontrol/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/wI2L/jsondiff"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	armrpc_rest "github.com/radius-project/radius/pkg/armrpc/rest"
	awsoperations "github.com/radius-project/radius/pkg/aws/operations"
	"github.com/radius-project/radius/pkg/aws/schemas"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/resources"
	resources_aws "github.com/radius-project/radius/pkg/ucp/resources/aws"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// nativeTimeoutMargin is how much longer UCP's async operation runs than the handler's timeout, so the worker stops
// waiting first and reports the state it waited for.
const nativeTimeoutMargin = 5 * time.Minute

// route is the handler that serves a request.
type route struct {
	// native is the type's native handler and schema, or nil when no native handler serves the type.
	native *native.Type

	// handler serves the request: native.Handler when it does, and nil for Cloud Control.
	handler native.Handler

	// routed is the handler routeType picked for the region, which serves every new operation. handler differs from
	// it while an unfinished operation continues with the handler that started it (see continueWith).
	routed native.Handler

	// typeInfo is the type's information, with the native schema in place of CloudFormation's. It is nil when no
	// native handler serves the type, because then routing reads nothing from AWS.
	typeInfo *cloudformation.DescribeTypeOutput

	// writeOnly are the paths of the type's write-only properties, which UCP removes from every resource AWS returns.
	// routeType sets them from the native schema, and put from the schema it uses. They are nil for a Cloud Control
	// type otherwise, because Cloud Control never returns write-only values.
	writeOnly []string
}

// routeType picks the handler for typeName in region:
//
//  1. A hand-written type, which has no CloudFormation type, always uses its native handler. UCP never asks
//     CloudFormation about it.
//  2. A type with a native handler uses it when CloudFormation's DescribeType reports it NON_PROVISIONABLE in the
//     region, meaning Cloud Control can't create it there. Otherwise, the handler's Options().Routing decides:
//     KeepNative keeps the native handler, for a handler that does what Cloud Control doesn't, such as a final
//     snapshot on delete, and SwitchToCloudControl makes Cloud Control serve it. DescribeType is called either way,
//     because the provisioning type also decides what an update may change. Its results are cached, so this adds no
//     AWS calls to a deploy, and a region that gains Cloud Control support switches a SwitchToCloudControl type
//     without a release. A failed DescribeType fails the request: UCP never guesses the handler.
//  3. Any other type uses Cloud Control, and routing calls nothing.
func routeType(ctx context.Context, clients ucp_aws.Clients, typeName string, region string) (route, error) {
	t := clients.Native.Lookup(typeName)
	if t == nil {
		return route{}, nil
	}
	if t.HandWritten {
		return route{native: t, handler: t.Handler, routed: t.Handler, writeOnly: t.WriteOnly, typeInfo: &cloudformation.DescribeTypeOutput{
			TypeName:         aws.String(typeName),
			Schema:           aws.String(t.Schema),
			ProvisioningType: cftypes.ProvisioningTypeFullyMutable,
		}}, nil
	}

	info, err := describeType(ctx, clients, typeName, region)
	if err != nil {
		return route{}, err
	}
	// The cache shares its output, so change a copy.
	withSchema := *info
	withSchema.Schema = aws.String(t.Schema)
	rt := route{native: t, typeInfo: &withSchema, writeOnly: t.WriteOnly}
	if info.ProvisioningType == cftypes.ProvisioningTypeNonProvisionable || t.Handler.Options().Routing == native.KeepNative {
		rt.handler, rt.routed = t.Handler, t.Handler
	}
	return rt, nil
}

func describeType(ctx context.Context, clients ucp_aws.Clients, typeName string, region string) (*cloudformation.DescribeTypeOutput, error) {
	return clients.CloudFormation.DescribeType(ctx, &cloudformation.DescribeTypeInput{
		Type:     cftypes.RegistryTypeResource,
		TypeName: aws.String(typeName),
	}, CloudFormationRegionOption(region))
}

// route picks the handler that serves r, as routeType does, and saves it on r.
func (e *engine) route(ctx context.Context, r *request) error {
	rt, err := routeType(ctx, e.clients, r.typeName, r.region)
	if err != nil {
		return err
	}
	r.route = rt
	return nil
}

// continueWith makes the handler that started the record's unfinished operation serve the request, when the record
// has one. An operation UCP reserved may have reached AWS even without a request token, such as when the save after
// AWS accepted it failed, so it keeps its handler too: another handler could change the resource while the first
// operation still runs. The handler routing picks serves the next operation. It fails when a native handler started
// the operation and UCP no longer has one for the type.
func continueWith(r *request, rec *datamodel.AWSResource) error {
	if rec.Properties.PendingOperation == "" && rec.Properties.RequestToken == "" && !records.IsFirstCreate(rec) {
		return nil
	}
	if rec.Properties.Handler != records.HandlerNative {
		r.handler = nil
		return nil
	}
	if r.native == nil {
		return fmt.Errorf("a native handler started the operation on the AWS resource %q, but UCP has no native handler for %s", r.id.Name(), r.typeName)
	}
	r.handler = r.native.Handler
	return nil
}

// useRoutedNative makes the native handler that routing picked for the region serve the delete that follows a first
// create Cloud Control started, once Cloud Control found and finished that create. The delete is a new operation, so a
// type that keeps its native handler (native.KeepNative) never deletes through Cloud Control, whose delete may do less,
// such as take no final snapshot. It saves the handler on the record before UCP calls AWS, so the worker waits with
// it, and returns the record's new ETag. It changes nothing when routing picked Cloud Control.
func (e *engine) useRoutedNative(ctx context.Context, r *request, rec *datamodel.AWSResource, etag string) (string, armrpc_rest.Response, error) {
	if r.handler != nil || r.routed == nil {
		return etag, nil, nil
	}
	r.handler = r.routed
	ucplog.FromContextOrDiscard(ctx).Info("Deleting with the native AWS handler after finishing a create Cloud Control started", "alias", r.id.Name())
	managed, refused, err := e.ownManaged(ctx, r, rec, rec.Properties.AWSIdentifier, nil)
	if refused != nil || err != nil {
		return etag, refused, err
	}
	r.managed = managed
	rec.Properties.Handler = handlerName(r)
	saved, err := e.store.Save(ctx, rec, etag)
	if err != nil {
		resp, err := saveError(r.id, err)
		return etag, resp, err
	}
	return saved, nil, nil
}

// handlerName returns the record's Handler for the handler that serves r.
func handlerName(r *request) string {
	if r.handler != nil {
		return records.HandlerNative
	}
	return ""
}

// operationType returns the async operation type UCP queues the operation of r under.
func operationType(r *request) string {
	if r.handler != nil {
		return records.NativeOperationType
	}
	return records.OperationType
}

// operationTimeout returns how long UCP's async operation for op on rec runs. An operation whose first call waits for
// AWS to take it (see waitToStart) also runs for the handler's ReadyTimeout, and for how long a worker waits for a call
// another worker claimed before it takes that worker for stopped: records.MaxSend, and then records.StaleAfter.
func operationTimeout(r *request, rec *datamodel.AWSResource, op string) time.Duration {
	if r.handler == nil {
		return ucp_aws.OperationTimeout
	}
	options := r.handler.Options()
	timeout := options.Timeout(native.Operation(op)) + nativeTimeoutMargin
	if rec.Properties.StartState != "" {
		timeout += options.ReadyTimeout + records.MaxSend + records.StaleAfter
	}
	return timeout
}

// canWait reports whether UCP waits for AWS to take a start call of r that failed with err, instead of failing the
// request: the handler reported that something the resource depends on is busy (native.NotReady), it sets
// Options.ReadyTimeout, and eligible is true. A caller sets eligible only for the first attempt of an operation whose
// call carries no write-only or secret value, because UCP never stores them. A handler marks a NotReady whose call
// carries one the patch doesn't show (native.NotReady.WriteOnly). A call that sends again an operation AWS may have
// never waits, because a new request could replace a waiting operation.
func canWait(r *request, err error, eligible bool) bool {
	var notReady *native.NotReady
	return eligible && errors.As(err, &notReady) && !notReady.WriteOnly && r.handler != nil && r.handler.Options().ReadyTimeout > 0
}

// waitToStart marks rec's operation as waiting for AWS to take its first call, which the worker sends (see
// awsresources), and returns the operation ID for track to save and queue. err is the native.NotReady the call
// returned. Nothing reached AWS, so the reservation keeps the operation's tokens, and a new request can replace it
// (see replaceWaiting).
func waitToStart(ctx context.Context, r *request, rec *datamodel.AWSResource, err error) string {
	var notReady *native.NotReady
	errors.As(err, &notReady)
	rec.Properties.StartState = records.StartWaiting
	rec.Properties.StartReason = notReady.Reason
	rec.Properties.StartChanged = notReady.Changed
	ucplog.FromContextOrDiscard(ctx).Info("AWS can't take the call yet; the worker sends it when it can", "alias", r.id.Name(), "reason", notReady.Reason)
	return uuid.New().String()
}

// setsSecret reports whether properties set a value at one of the secret paths, which UCP never stores.
func setsSecret(properties map[string]any, secrets []string) bool {
	return !reflect.DeepEqual(withoutSecrets(properties, secrets), properties)
}

// patchTouchesSecret reports whether an operation of patch is at, inside, or above one of the secret paths, so it may
// carry a secret value, which UCP never stores. A "*" segment of a secret path matches any segment.
func patchTouchesSecret(patch jsondiff.Patch, secrets []string) bool {
	for _, op := range patch {
		if strings.TrimPrefix(op.Path, "/") == "" {
			// The operation replaces every property.
			return len(secrets) > 0
		}
		path := strings.Split(strings.TrimPrefix(op.Path, "/"), "/")
		for _, secret := range secrets {
			pattern := strings.Split(secret, "/")
			if matchesPrefix(path, pattern[:min(len(path), len(pattern))]) {
				return true
			}
		}
	}
	return false
}

// resendable returns what the worker needs to send a Cloud Control call of r again (see datamodel.AWSResend), when
// Cloud Control serves r and the call carries nothing UCP doesn't store, which ok reports, and nil otherwise.
func resendable(r *request, ok bool) *datamodel.AWSResend {
	if r.handler != nil || !ok {
		return nil
	}
	since := records.Now().UTC()
	return &datamodel.AWSResend{Since: &since}
}

// patchMaps returns patch as the record stores it. A patch of JSON values always converts.
func patchMaps(patch jsondiff.Patch) []map[string]any {
	out := []map[string]any{}
	b, _ := json.Marshal(patch)
	_ = json.Unmarshal(b, &out)
	return out
}

// replaceWaiting ends the record's operation that waits for AWS to take its first call (see waitToStart), so a new
// PUT or DELETE replaces it: nothing of it reached AWS. It is dropped as if AWS rejected the call, with a save that
// checks the ETag, so either this request wins and the worker never sends the call, or the worker saved first that it
// sends it, and this request gets 409. The old operation ends canceled when the worker finds the record changed.
//
// A waiting first create removes the record: a DELETE then returns 204, and a PUT continues with no record. Otherwise
// the record continues without an operation in progress. The request is routed again, because the waiting operation
// no longer decides the handler.
func (e *engine) replaceWaiting(ctx context.Context, r *request, rec *datamodel.AWSResource, etag string, method v1.OperationMethod) (*datamodel.AWSResource, string, armrpc_rest.Response, error) {
	ucplog.FromContextOrDiscard(ctx).Info("Replacing an AWS operation that sent nothing to AWS", "alias", r.id.Name(), "operation", records.PendingOperation(rec))
	if records.DropWaiting(rec) {
		if err := e.store.DeleteIfUnchanged(ctx, r.id, etag); err != nil {
			resp, err := saveError(r.id, err)
			return nil, "", resp, err
		}
		if method == v1.OperationDelete {
			return nil, "", armrpc_rest.NewNoContentResponse(), nil
		}
		return nil, "", nil, e.route(ctx, r)
	}
	rec.Properties.RequestToken = ""
	rec.Properties.Execution = nil
	rec.SetProvisioningState(v1.ProvisioningStateCanceled)
	etag, err := e.store.Save(ctx, rec, etag)
	if err != nil {
		resp, err := saveError(r.id, err)
		return nil, "", resp, err
	}
	return rec, etag, nil, e.route(ctx, r)
}

// isNotFound reports whether err means AWS has no such resource, from either handler.
func isNotFound(err error) bool {
	return ucp_aws.IsAWSResourceNotFoundError(err) || errors.Is(err, native.ErrNotFound)
}

// isGoneForDelete reports whether err means a DELETE has nothing of its type to delete: AWS has no such resource, or
// the identifier now names a resource of another product (native.OtherProductError), so the resource the alias
// managed is gone. The DELETE removes only the record and never touches the other product's resource. A PUT or GET
// still fails with 409 for another product.
func isGoneForDelete(err error) bool {
	var other *native.OtherProductError
	return isNotFound(err) || errors.As(err, &other)
}

// identifierFor returns the identifier the properties give for a type: the native handler's encoding when t has one,
// and otherwise the primary identifier values joined with "|", as Cloud Control expects. t is nil for a type with no
// native handler. Every path uses it, so a resource is found by the same identifier whichever handler serves it.
func identifierFor(t *native.Type, properties map[string]any, schema string) (string, error) {
	if !hasEncoder(t) {
		return identifierFromProperties(properties, schema)
	}
	return t.Handler.(native.IdentifierEncoder).Identifier(properties)
}

// resolveIdentifier returns the one form of identifier that the native handler of t declares (native.IdentifierResolver),
// with either handler, as an identifier encoding applies with either handler. It returns identifier when the type has
// no native handler, or one form, or there is no identifier.
func resolveIdentifier(ctx context.Context, t *native.Type, region string, identifier string) (string, error) {
	if t == nil || identifier == "" {
		return identifier, nil
	}
	resolver, ok := t.Handler.(native.IdentifierResolver)
	if !ok {
		return identifier, nil
	}
	return resolver.ResolveIdentifier(ctx, region, identifier)
}

// segmentEscaper escapes the characters that would split a resource ID segment, and "%", so the escaping can be
// reversed.
var segmentEscaper = strings.NewReplacer("%", "%25", "/", "%2F")

// addressSegment returns the last segment of the resource ID UCP returns for an AWS identifier, in a list or
// `existing`, with either handler. An AWS identifier can contain "/", such as an S3 ARN, or be "..", so it is escaped
// into one segment, and identifierOfSegment reverses it. Only "%", "/", and a whole "." or ".." are escaped, so an
// identifier without them, such as "a|b", keeps the ID it had before.
func addressSegment(identifier string) string {
	switch identifier {
	case ".":
		return "%2E"
	case "..":
		return "%2E%2E"
	}
	return segmentEscaper.Replace(identifier)
}

// identifierOfID returns the AWS identifier in the last segment of id, an AWS resource ID UCP returned, for a POST
// /:get on collection. id must name a resource of the same type in the same account and region.
func identifierOfID(collection resources.ID, id string) (string, armrpc_rest.Response) {
	parsed, err := resources.ParseResource(id)
	if err != nil || !strings.EqualFold(parsed.RootScope(), collection.RootScope()) || !strings.EqualFold(parsed.Type(), collection.Type()) {
		return "", badRequest(fmt.Sprintf("The %s header must be the ID of an AWS resource of type %s in %s.", sdkclients.AWSResourceIDHeader, collection.Type(), collection.RootScope()))
	}
	return identifierOfSegment(parsed.Name()), nil
}

// identifierOfSegment returns the AWS identifier in a resource ID segment addressSegment made. A segment that isn't
// valid escaping is returned unchanged.
func identifierOfSegment(segment string) string {
	if identifier, err := url.PathUnescape(segment); err == nil {
		return identifier
	}
	return segment
}

// hasEncoder reports whether t's handler declares its own identifier encoding.
func hasEncoder(t *native.Type) bool {
	if t == nil {
		return false
	}
	_, ok := t.Handler.(native.IdentifierEncoder)
	return ok
}

// withGeneratedName returns properties with a generated name when a native handler serves r, declares a name property
// (native.Options.NameProperty), and the template leaves it out. The name comes from the record's client token, which
// identifies the create: every attempt of one create sends the same name. properties is not changed, so the
// last-applied properties stay the template's, without the name, and a later deploy that still leaves it out doesn't
// clear it.
func withGeneratedName(r *request, rec *datamodel.AWSResource, properties map[string]any) (map[string]any, error) {
	if r.handler == nil {
		return properties, nil
	}
	return r.native.WithName(properties, rec.Properties.ClientToken)
}

// identifierRequired returns the 400 for a create whose identifier the template doesn't give, of a type whose native
// handler finds a lost create by its identifier.
func identifierRequired(r *request, schema string) (armrpc_rest.Response, error) {
	paths, err := getPrimaryIdentifiersFromSchema(schema)
	if err != nil {
		return nil, err
	}
	return badRequest(fmt.Sprintf("Set %s of the AWS resource %q. UCP needs the identifier of an AWS resource of type %s before it creates one, so it can find the resource if the create is interrupted.", strings.Join(awsoperations.PropertyPaths(paths), ", "), r.id.Name(), r.typeName)), nil
}

// readNative reads a resource through the native handler. It returns the result in Cloud Control's shape, so the
// rest of the engine treats both handlers the same, and nil when AWS has no such resource. A handler that reads only
// the members it manages (native.ScopedReader) gets managed, and one that can't read some properties in some states
// (native.RecordReader) gets recorded.
func readNative(ctx context.Context, h native.Handler, region string, identifier string, managed []map[string]any, recorded map[string]any) (*cloudcontrol.GetResourceOutput, []string, error) {
	var properties map[string]any
	var unknown []string
	var err error
	if scoped, ok := h.(native.ScopedReader); ok {
		properties, err = scoped.ReadScoped(ctx, region, identifier, managed)
	} else if reader, ok := h.(native.RecordReader); ok {
		properties, unknown, err = reader.ReadRecorded(ctx, region, identifier, recorded)
	} else {
		properties, err = h.Read(ctx, region, identifier)
	}
	if errors.Is(err, native.ErrNotFound) {
		return nil, nil, nil
	} else if err != nil {
		return nil, nil, err
	}
	state, err := json.Marshal(properties)
	if err != nil {
		return nil, nil, err
	}
	return &cloudcontrol.GetResourceOutput{
		TypeName:            aws.String(h.TypeName()),
		ResourceDescription: &cctypes.ResourceDescription{Identifier: aws.String(identifier), Properties: aws.String(string(state))},
	}, unknown, nil
}

// droppedUnknown returns the unknown properties, which the handler couldn't read (see native.RecordReader), that the
// template no longer sets and the record's last-applied properties have, sorted. UCP may own their values in AWS, but
// can't tell what to remove.
func droppedUnknown(unknown []string, properties map[string]any, lastApplied map[string]any) []string {
	out := []string{}
	for _, name := range unknown {
		_, set := properties[name]
		_, owned := lastApplied[name]
		if !set && owned {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// cleanup asks a native handler that puts on a resource what it needs only for a while (native.Cleaner) to remove it,
// until it succeeds once for the record, which the deploy then saves. put calls it only for a record that has the
// identifier and no unfinished create, as saved. The handler gets the record's create token, so it never removes the
// mark of a create another alias lost, which that alias still needs to find it. A failure is only logged, and the
// next deploy asks again.
func cleanup(ctx context.Context, r *request, rec *datamodel.AWSResource, identifier string) {
	cleaner, ok := r.handler.(native.Cleaner)
	if !ok || rec.Properties.CleanedUpAt != nil {
		return
	}
	if err := cleaner.Cleanup(ctx, r.region, identifier, rec.Properties.CreateToken); err != nil {
		ucplog.FromContextOrDiscard(ctx).Error(err, "Failed to clean up the AWS resource; the next deploy tries again", "alias", r.id.Name(), "awsIdentifier", identifier)
		return
	}
	now := records.Now().UTC()
	rec.Properties.CleanedUpAt = &now
	rec.Properties.CreateToken = ""
}

// prepareUpdate saves on rec, in memory, the update token a native update sends on every attempt, and the state the
// handler keeps for it (native.UpdatePreparer), before the reservation saves them. A record that still has a token
// has an update that may have reached AWS. When this deploy applies the same values, intent, it is the same update,
// so its token and state are kept, and the update is sent again with them. Otherwise it is a new update, with a new
// token and state, so a token never covers two different updates.
func prepareUpdate(ctx context.Context, r *request, rec *datamodel.AWSResource, identifier string, desired map[string]any, intent string) error {
	if r.handler == nil {
		// Cloud Control serves this update, so a native update's token no longer names the latest update.
		records.ClearUpdateToken(rec)
		return nil
	}
	if rec.Properties.UpdateToken != "" && rec.Properties.UpdateIntent == intent {
		return nil
	}
	state := ""
	if preparer, ok := r.handler.(native.UpdatePreparer); ok {
		var err error
		if state, err = preparer.UpdateState(ctx, r.region, identifier, desired); err != nil {
			return err
		}
	}
	rec.Properties.UpdateToken = uuid.New().String()
	rec.Properties.UpdateState = state
	rec.Properties.UpdateIntent = intent
	return nil
}

// updateIntent returns a hash of the values an update applies: the last-applied properties, without write-only
// values, and the fingerprints of the write-only ones.
func updateIntent(a applied) string {
	digests := map[string]string{}
	if a.fingerprints != nil {
		digests = a.fingerprints.Digests
	}
	b, _ := json.Marshal(map[string]any{"properties": a.properties, "fingerprints": digests})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// startUpdate starts an update and returns the token the worker polls: Cloud Control's request token, or an operation
// ID UCP makes for a native handler. A native update gets the record's update token, which UCP keeps apart from the
// operation ID, so it is never returned to the caller, and owned and checkpoint, the members the alias owned before
// the update and how the handler saves the members it owns (see native.ScopedReader).
func (e *engine) startUpdate(ctx context.Context, r *request, rec *datamodel.AWSResource, identifier string, current map[string]any, desired map[string]any, patch jsondiff.Patch, owned []map[string]any, checkpoint func([]map[string]any) error) (string, error) {
	if r.handler != nil {
		err := r.handler.Update(ctx, native.UpdateRequest{
			Region: r.region, Identifier: identifier, Current: current, Desired: desired, Patch: patch,
			Token: rec.Properties.UpdateToken, State: rec.Properties.UpdateState, Owned: owned, Checkpoint: checkpoint,
		})
		if err != nil {
			return "", awsapi.StartError(err)
		}
		return uuid.New().String(), nil
	}

	marshaled, err := json.Marshal(&patch)
	if err != nil {
		return "", err
	}
	response, err := e.clients.CloudControl.UpdateResource(ctx, &cloudcontrol.UpdateResourceInput{
		TypeName:      aws.String(r.typeName),
		Identifier:    aws.String(identifier),
		PatchDocument: aws.String(string(marshaled)),
	}, CloudControlRegionOption(r.region))
	if err != nil {
		return "", err
	}
	return aws.ToString(response.ProgressEvent.RequestToken), nil
}

// unsentError is the error of a read before a create, which failed before the create was sent, so AWS has nothing of
// it, whatever the read's error says. It unwraps to that error, which decides the response.
type unsentError struct {
	err error
}

func (e *unsentError) Error() string { return e.err.Error() }
func (e *unsentError) Unwrap() error { return e.err }

// startCreate starts request, a create with the record's client token (see createRequest). It returns the identifier,
// when AWS gives it now, and the token the worker polls.
func (e *engine) startCreate(ctx context.Context, r *request, rec *datamodel.AWSResource, request native.CreateRequest) (string, string, error) {
	if r.handler != nil {
		identifier, err := r.handler.Create(ctx, request)
		if err != nil {
			// A create that failed partway can return the identifier of the resource it left.
			return identifier, "", awsapi.StartError(err)
		}
		return identifier, uuid.New().String(), nil
	}

	desiredState, err := json.Marshal(request.Properties)
	if err != nil {
		return "", "", err
	}
	response, err := e.clients.CloudControl.CreateResource(ctx, &cloudcontrol.CreateResourceInput{
		TypeName:     aws.String(r.typeName),
		DesiredState: aws.String(string(desiredState)),
		ClientToken:  aws.String(rec.Properties.ClientToken),
	}, CloudControlRegionOption(r.region))
	if err != nil {
		return "", "", err
	}
	return aws.ToString(response.ProgressEvent.Identifier), aws.ToString(response.ProgressEvent.RequestToken), nil
}

// createRequest returns the create of rec with properties, with the record's client token. For a native handler whose
// resource is some members of a parent (native.ScopedReader), it first reads which members of properties the parent
// has (native.CreateRequest.Current), under identifier, the record's or "" before AWS assigns one, so the create adds
// only the others, and sets owned, the members the alias owns before the create, and a checkpoint that saves the
// members it owns on rec with *etag (see memberCheckpoint). A failed read returns its error as an *unsentError, and
// nothing is sent.
func (e *engine) createRequest(ctx context.Context, r *request, rec *datamodel.AWSResource, etag *string, identifier string, properties map[string]any, owned []map[string]any, fromRecord bool) (native.CreateRequest, error) {
	request := native.CreateRequest{Region: r.region, Properties: properties, ClientToken: rec.Properties.ClientToken, FromRecord: fromRecord}
	scoped, ok := r.handler.(native.ScopedReader)
	if !ok {
		return request, nil
	}
	current, err := scoped.ReadScoped(ctx, r.region, identifier, []map[string]any{withoutKeys(properties, ownedKeysOf(r))})
	if errors.Is(err, native.ErrNotFound) {
		current = nil
	} else if err != nil {
		return request, &unsentError{err: err}
	}
	request.Current, request.Owned, request.Checkpoint = current, owned, e.memberCheckpoint(ctx, r, rec, etag)
	return request, nil
}

// prepareDelete saves on the record the value a native handler sends with every attempt to delete the resource
// (native.DeletePreparer), before the first delete call, so a retried delete sends the same value. It returns the new
// ETag, or etag when there is nothing to save.
func (e *engine) prepareDelete(ctx context.Context, r *request, rec *datamodel.AWSResource, etag string, identifier string) (string, error) {
	preparer, ok := r.handler.(native.DeletePreparer)
	_, scoped := r.handler.(native.ScopedDeleter)
	if !ok || scoped || rec.Properties.DeleteToken != "" || onDelete(r) == schemas.OnDeleteReset {
		return etag, nil
	}
	token, err := preparer.DeleteToken(ctx, r.region, identifier)
	if err != nil || token == "" {
		return etag, err
	}
	rec.Properties.DeleteToken = token
	saved, err := e.store.Save(ctx, rec, etag)
	if err != nil {
		rec.Properties.DeleteToken = ""
		return etag, fmt.Errorf("failed to save the delete token of %s: %w", r.id.String(), err)
	}
	return saved, nil
}

// startDeleteCall starts a delete and returns the token the worker polls. A native handler gets the call its type
// declares (see native.Type.StartDelete), with the record's managed values and deleteToken. Where Cloud Control serves
// the type, Cloud Control deletes it as CloudFormation defines.
func (e *engine) startDeleteCall(ctx context.Context, r *request, identifier string, deleteToken string) (string, error) {
	if r.handler != nil {
		if err := r.native.StartDelete(ctx, r.region, identifier, r.managed, deleteToken); err != nil {
			return "", awsapi.StartError(err)
		}
		return uuid.New().String(), nil
	}

	response, err := e.clients.CloudControl.DeleteResource(ctx, &cloudcontrol.DeleteResourceInput{
		TypeName:   aws.String(r.typeName),
		Identifier: aws.String(identifier),
	}, CloudControlRegionOption(r.region))
	if err != nil {
		return "", err
	}
	return aws.ToString(response.ProgressEvent.RequestToken), nil
}

// resumeNativeCreate resumes a native first create that may have reached AWS. A native handler has no request to look
// up, so UCP finds the resource as the handler declares (native.Recovery):
//
//   - The record has the identifier, saved before the create: UCP reads AWS by it.
//   - RecoverBySearch: the handler's Find looks for the resource with the lost create's values, the pending
//     properties, because the template may have changed since, while the record is reserved (see findReserved). If
//     AWS has none, the create is sent again with the template. If another alias manages the resource Find returns,
//     the request gets 409.
//   - RecoverByResend: the create is sent again with the template, while the record is reserved (see
//     resendReserved). AWS may return the first resource, with the lost create's values, so UCP treats the result
//     like a found resource rather than a new create. When the create fails but returns an identifier, the record
//     keeps it (see identifierToKeep), and the request fails.
//
// A Find can change AWS too, such as one that sends a create AWS answers with the existing resource. So every call
// that can change AWS, including Find and the resend, comes after a reservation with the record's ETag as this
// request last read or saved it, and a DELETE that changed the record since makes the PUT get 409 before it calls AWS.
// Only Progress and reads of AWS run without one.
//
// When UCP reads the resource, it continues by what AWS shows:
//
//   - not found: the create never reached AWS, so it is sent again.
//   - found by the identifier, but not as the create made it (native.CreateChecker): another writer may have made or
//     changed it, so the request gets 409 and UCP changes nothing.
//   - still creating: UCP waits for it, as for any create, and returns 409. The caller deploys again when it finishes.
//     Which attempt's write-only values AWS has is unknown, so the record keeps no fingerprints for them, and the next
//     deploy sends them.
//   - created: the create is finished, and the request continues as an update with the template, which sends every
//     write-only value, because the record has no fingerprints for them.
//   - failed, and AWS changed nothing (native.OutcomeRejected), such as a GraphQL schema AppSync couldn't create: the
//     create is sent again with this deploy's template.
//   - failed with every value applied (native.OutcomeApplied), such as a resource whose state needs a repair: the
//     create is finished and its values, with their write-only fingerprints, count as applied, as the worker records
//     them. The request continues as an update, which sends only what the template changes.
//   - failed otherwise: the request returns the failure, and the record stays, so a DELETE can remove the resource.
func (e *engine) resumeNativeCreate(ctx context.Context, r *request, rec *datamodel.AWSResource, etag string, properties map[string]any, deploy applied, typeInfo *cloudformation.DescribeTypeOutput, parsed *typeSchema, secrets []string) (armrpc_rest.Response, error) {
	identifier := rec.Properties.AWSIdentifier
	switch {
	case identifier == "" && r.handler.Options().Recovery == native.RecoverByResend:
		var resp armrpc_rest.Response
		var err error
		identifier, etag, resp, err = e.resendReserved(ctx, r, rec, etag, properties, deploy, parsed)
		if resp != nil || err != nil {
			return resp, err
		}
	case identifier == "":
		var resp armrpc_rest.Response
		var err error
		var unseen time.Duration
		identifier, unseen, etag, resp, err = e.findReserved(ctx, r, rec, etag)
		if resp != nil || err != nil {
			return resp, err
		}
		if identifier == "" && unseen > 0 {
			return notShownYet(r, "Deploy", unseen), nil
		}
		if identifier == "" {
			return e.create(ctx, r, rec, etag, "", properties, deploy, typeInfo, parsed, secrets)
		}
	}
	progress, found, unseen, err := createProgress(ctx, r, rec, identifier)
	if err == nil && found {
		var made bool
		made, found, err = madeByCreate(ctx, r, rec, identifier)
		if err == nil && found && !made {
			return notMadeByCreate(r, identifier), nil
		}
	}
	switch {
	case err != nil:
		return handleError(ctx, r.id, err)
	case !found && unseen > 0:
		return notShownYet(r, "Deploy", unseen), nil
	case !found:
		return e.create(ctx, r, rec, etag, "", properties, deploy, typeInfo, parsed, secrets)
	case !progress.Done:
		rec.Properties.PendingFingerprints = nil
		if _, err := e.track(ctx, r, rec, etag, v1.OperationPut, records.OperationCreate, uuid.New().String()); err != nil {
			return nil, err
		}
		return conflict("A create of the AWS resource %q is still running in AWS. Deploy again when it finishes.", r.id.Name()), nil
	case progress.Failure != nil && progress.Failure.Outcome == native.OutcomeRejected:
		return e.create(ctx, r, rec, etag, "", properties, deploy, typeInfo, parsed, secrets)
	case progress.Failure != nil && progress.Failure.Outcome != native.OutcomeApplied:
		return failureResponse(r.id, progress.Failure), nil
	}

	ucplog.FromContextOrDiscard(ctx).Info("Found the AWS resource of an interrupted create", "alias", r.id.Name(), "awsIdentifier", identifier)
	if progress.Failure != nil {
		// AWS applied every value of the create, so its write-only fingerprints count too, as the worker records them.
		records.Settle(rec, native.OutcomeApplied)
	} else {
		// The create may have applied some or all of its values, so Radius owns them, and the update below clears one
		// the template no longer sets.
		records.KeepPending(rec)
	}
	records.FinishCreate(rec)
	// The create's values, which a resend may have added to (see resendMembers), are now the alias's, so the members it
	// reads and owns are worked out again from the recovered record.
	var resp armrpc_rest.Response
	if r.managed, resp, err = e.ownManaged(ctx, r, rec, identifier, properties); resp != nil || err != nil {
		return resp, err
	}
	// A read can show a create later than Progress does, such as a describe that lags behind a list.
	current, unseen, err := e.readShown(ctx, r, rec, identifier)
	switch {
	case err != nil:
		return handleError(ctx, r.id, err)
	case current == nil && unseen > 0:
		// The record isn't saved, so it still holds the create the next request finds.
		return notShownYet(r, "Deploy", unseen), nil
	case current == nil:
		// Deleted outside Radius since the create: create it again.
		rec.Properties.AWSIdentifier = ""
		return e.create(ctx, r, rec, etag, "", properties, deploy, typeInfo, parsed, secrets)
	}
	return e.update(ctx, r, rec, etag, current, identifier, properties, deploy, typeInfo, parsed, secrets)
}

// readShown reads the resource with the identifier, as readResource does. A read that doesn't find it is read again
// while AWS may not show the record's last create yet (see lookUntilShown): unseen is then how much longer that can
// last, during which the caller must not take the resource as deleted outside Radius. A record of Cloud Control reads
// once.
func (e *engine) readShown(ctx context.Context, r *request, rec *datamodel.AWSResource, identifier string) (current *cloudcontrol.GetResourceOutput, unseen time.Duration, err error) {
	if r.handler == nil {
		current, err = e.readResource(ctx, r, identifier)
		return current, 0, err
	}
	_, unseen, err = lookUntilShown(ctx, r, rec.Properties.CreateSentAt, func(ctx context.Context) (bool, error) {
		var err error
		current, err = e.readResource(ctx, r, identifier)
		return current != nil, err
	})
	return current, unseen, err
}

// createProgress reads how far the record's first create of the resource with the identifier has got, with the
// handler's Progress. found is false when AWS has no such resource: unseen is then how much longer AWS may not show
// the create (see lookUntilShown), during which the caller must not take it as never made.
func createProgress(ctx context.Context, r *request, rec *datamodel.AWSResource, identifier string) (progress native.Progress, found bool, unseen time.Duration, err error) {
	found, unseen, err = lookUntilShown(ctx, r, rec.Properties.CreateSentAt, func(ctx context.Context) (bool, error) {
		var err error
		progress, err = r.handler.Progress(ctx, r.region, identifier, native.OperationCreate)
		if errors.Is(err, native.ErrNotFound) {
			return false, nil
		}
		return true, err
	})
	return progress, found, unseen, err
}

// madeByCreate reports whether the resource AWS has with the identifier is what the record's first create made, for
// a handler that can tell (native.CreateChecker), and true for any other. found is false when AWS no longer has it.
func madeByCreate(ctx context.Context, r *request, rec *datamodel.AWSResource, identifier string) (made bool, found bool, err error) {
	checker, ok := r.handler.(native.CreateChecker)
	if !ok || r.handler.Options().Recovery != native.RecoverByIdentifier {
		return true, true, nil
	}
	made, err = checker.MadeByCreate(ctx, r.region, identifier, rec.Properties.PendingLastApplied)
	if errors.Is(err, native.ErrNotFound) {
		return false, false, nil
	}
	return made, err == nil, err
}

// notMadeByCreate returns the 409 for a PUT that finds, by the identifier of a create that may have reached AWS, a
// resource that create didn't make (see native.CreateChecker). Another writer may have made or replaced it, so UCP
// takes nothing and changes nothing.
func notMadeByCreate(r *request, identifier string) armrpc_rest.Response {
	return conflict("AWS has the AWS resource %q of type %s, but not as the interrupted create of %q made it, so another writer may have made or changed it, and UCP took nothing. To manage it, delete %q (with rad resource delete, or by removing it from the template), which clears UCP's record without changing AWS, and deploy again, which takes the resource over. Or remove it in AWS and deploy again.", identifier, r.typeName, r.id.Name(), r.id.Name())
}

// findCreate finds the resource of the record's first create with the handler's Find, for a handler whose Recovery is
// RecoverBySearch. It returns "" when AWS has no such resource, and for a handler that finds a lost create another
// way.
func (e *engine) findCreate(ctx context.Context, r *request, rec *datamodel.AWSResource, properties map[string]any) (string, error) {
	if !searches(r) {
		return "", nil
	}
	finder := r.handler.(native.Finder)
	properties, err := withGeneratedName(r, rec, properties)
	if err != nil {
		return "", err
	}
	held := func(ctx context.Context, identifier string) (bool, error) {
		holder, err := e.holderOf(ctx, r, identifier)
		return holder != "", err
	}
	return finder.Find(ctx, native.CreateRequest{Region: r.region, Properties: properties, ClientToken: rec.Properties.ClientToken, FromRecord: true, Held: held})
}

// searches reports whether r's native handler finds a lost create with its Find.
func searches(r *request) bool {
	_, ok := r.handler.(native.Finder)
	return ok && r.handler.Options().Recovery == native.RecoverBySearch
}

// recoverNativeCreate finds the AWS resource of a native first create that may have reached AWS, before a DELETE,
// with the steps a PUT takes (see resumeNativeCreate). The template is not available, so a search or a create sent
// again uses the pending properties, which have no write-only values:
//
//   - The record has the identifier: UCP reads AWS by it.
//   - RecoverBySearch: the handler's Find looks for the resource.
//   - RecoverByResend: the create is sent again with the record's client token, which returns the first resource.
//     When AWS never had the create, this creates the resource, and the delete then removes it.
//
// Then, by what AWS shows:
//
//   - no such resource, or a resource of another product: nothing of the type exists, so only the record is removed.
//   - found by the identifier, but not as the create made it (native.CreateChecker), or found by a search that shows
//     the create didn't make it (native.Failure.NotMadeByCreate): another writer may have made or changed it, so only
//     the record is removed, and the resource stays in AWS.
//   - still creating: UCP waits for it, as for any create, and returns 409. The caller deletes again when it finishes.
//   - created, or failed with a resource left: the record gets the identifier, the pending values count as applied,
//     as for an interrupted update, and the delete continues.
//   - another alias manages the resource found: the record is kept, and the DELETE gets 409.
//   - the resent create fails but returns an identifier: the record keeps it (see identifierToKeep), and the DELETE
//     returns the error. The next DELETE reads AWS by the identifier and deletes the resource.
//   - a call fails: the record is kept, and the DELETE returns the error.
func (e *engine) recoverNativeCreate(ctx context.Context, r *request, rec *datamodel.AWSResource, etag string) (string, armrpc_rest.Response, error) {
	keepCreate := func() {
		e.release(ctx, r, rec, etag, func(rec *datamodel.AWSResource) {
			rec.Properties.PendingOperation = records.OperationCreate
			rec.SetProvisioningState(v1.ProvisioningStateAccepted)
		})
	}
	keep := func(err error) (string, armrpc_rest.Response, error) {
		keepCreate()
		resp, err := identifierError(ctx, r, err)
		return "", resp, err
	}
	removed := func() (string, armrpc_rest.Response, error) {
		resp, err := e.removeRecord(ctx, r, etag)
		return "", resp, err
	}

	identifier := rec.Properties.AWSIdentifier
	if identifier == "" {
		var err error
		var unseen time.Duration
		pending := rec.Properties.PendingLastApplied
		start := copySets(rec.Properties.OwnedMembers)
		if r.handler.Options().Recovery == native.RecoverByResend {
			identifier, err = e.resendCreate(ctx, r, rec, pending, true, &etag)
			records.MarkCreateSent(rec)
		} else {
			identifier, unseen, err = e.findShown(ctx, r, rec)
		}
		var other *native.OtherProductError
		var failure *native.Failure
		if errors.As(err, &other) {
			return removed()
		} else if errors.As(err, &failure) && failure.NotMadeByCreate {
			ucplog.FromContextOrDiscard(ctx).Info("Left the AWS resource an interrupted create didn't make", "alias", r.id.Name())
			return removed()
		} else if err != nil {
			rec.Properties.AWSIdentifier = e.identifierToKeep(ctx, r, identifier)
			settleMembers(r, rec, start, err)
			return keep(err)
		}
		if identifier == "" && unseen > 0 {
			keepCreate()
			return "", notShownYet(r, "Delete", unseen), nil
		}
		if identifier == "" {
			return removed()
		}
		// A search by values AWS keeps unique can find a resource another alias manages, which this DELETE must not
		// delete.
		held, err := e.checkIdentifier(ctx, r, identifier)
		if held != nil || err != nil {
			keepCreate()
			return "", held, err
		}
	}

	progress, found, unseen, err := createProgress(ctx, r, rec, identifier)
	switch {
	case isGoneForDelete(err):
		return removed()
	case err != nil:
		return keep(err)
	case !found && unseen == 0:
		return removed()
	case !found:
		rec.Properties.AWSIdentifier = identifier
		keepCreate()
		return "", notShownYet(r, "Delete", unseen), nil
	}
	made, found, err := madeByCreate(ctx, r, rec, identifier)
	switch {
	case err != nil:
		return keep(err)
	case !found:
		return removed()
	case !made:
		ucplog.FromContextOrDiscard(ctx).Info("Left the AWS resource an interrupted create didn't make", "alias", r.id.Name(), "awsIdentifier", identifier)
		return removed()
	}
	rec.Properties.AWSIdentifier = identifier
	if !progress.Done {
		// Which write-only values AWS has is unknown, so the record keeps no fingerprints for them.
		rec.Properties.PendingFingerprints = nil
		if _, err := e.track(ctx, r, rec, etag, v1.OperationPut, records.OperationCreate, uuid.New().String()); err != nil {
			return "", nil, err
		}
		return "", conflict("A create of the AWS resource %q is still running in AWS. Delete again when it finishes.", r.id.Name()), nil
	}

	ucplog.FromContextOrDiscard(ctx).Info("Found the AWS resource of an interrupted create", "alias", r.id.Name(), "awsIdentifier", identifier)
	// The create may have applied some or all of its values, so Radius owns them. If the delete then fails, a later
	// deploy clears one the template no longer sets.
	records.KeepPending(rec)
	records.FinishCreate(rec)
	etag, err = e.store.Save(ctx, rec, etag)
	if err != nil {
		resp, err := saveError(r.id, err)
		return "", resp, err
	}
	return etag, nil, nil
}

// resendReserved sends the record's first create again with the template, for a handler whose Recovery is
// RecoverByResend, while the record is reserved (see recoverReserved). It returns the identifier of the resource AWS
// has and the record's new ETag.
//
// For a handler whose resource is some members of a parent (native.ScopedReader), the reservation also saves the
// pending values as the template's, with the members of the lost create added: the resend may add the template's
// members and then fail, and a DELETE then removes the members of both. Which attempt's write-only values AWS has is
// unknown, so the record keeps no fingerprints for them. A template that changes a create-only property of the lost
// create, such as the parent, gets 400 and nothing is saved or sent: sending the create again would add members to
// another parent, and the record would lose the lost create's members.
func (e *engine) resendReserved(ctx context.Context, r *request, rec *datamodel.AWSResource, etag string, properties map[string]any, deploy applied, parsed *typeSchema) (string, string, armrpc_rest.Response, error) {
	previous := pendingOf(rec)
	if resp, err := resendMembers(r, rec, deploy, parsed); resp != nil || err != nil {
		return "", "", resp, err
	}
	records.MarkCreateSent(rec)
	return e.recoverReserved(ctx, r, rec, etag, func(etag *string) (string, error) {
		identifier, err := e.resendCreate(ctx, r, rec, properties, false, etag)
		records.MarkCreateSent(rec)
		return identifier, err
	}, func(rec *datamodel.AWSResource) {
		// AWS did nothing with a resend it rejected, so the template's members were never added: the pending values go
		// back to the lost create's, and a later DELETE sends only those again.
		restorePending(rec, previous)
	})
}

// findReserved finds the resource of the record's first create with the handler's Find, for a handler whose Recovery
// is RecoverBySearch, while the record is reserved (see recoverReserved). It returns the identifier, or "" when AWS has
// none, with how much longer AWS may not show the create (see findShown), and the record's new ETag. A handler that
// doesn't search calls nothing in AWS, so the record isn't reserved.
func (e *engine) findReserved(ctx context.Context, r *request, rec *datamodel.AWSResource, etag string) (string, time.Duration, string, armrpc_rest.Response, error) {
	if !searches(r) {
		return "", 0, etag, nil, nil
	}
	var unseen time.Duration
	identifier, etag, resp, err := e.recoverReserved(ctx, r, rec, etag, func(*string) (string, error) {
		var identifier string
		var err error
		identifier, unseen, err = e.findShown(ctx, r, rec)
		return identifier, err
	}, nil)
	return identifier, unseen, etag, resp, err
}

// findShown finds the resource of the record's first create with the handler's Find (see findCreate), with the
// record's pending values. When Find finds nothing, unseen is how much longer AWS may not show the create (see
// lookUntilShown), during which the caller must not take it as never made.
func (e *engine) findShown(ctx context.Context, r *request, rec *datamodel.AWSResource) (identifier string, unseen time.Duration, err error) {
	_, unseen, err = lookUntilShown(ctx, r, rec.Properties.CreateSentAt, func(ctx context.Context) (bool, error) {
		var err error
		identifier, err = e.findCreate(ctx, r, rec, rec.Properties.PendingLastApplied)
		return identifier != "", err
	})
	return identifier, unseen, err
}

// recoverReserved runs find, a call that finds the resource of the record's lost first create and can change AWS,
// such as a create sent again, and returns the identifier it found and the record's new ETag. UCP first reserves the
// record with the ETag this request read: a DELETE that changed the record since makes this request get 409 before it
// calls AWS, and one that comes later gets 409 until the record is released. Otherwise a DELETE could remove the
// record while find makes or keeps the resource, and AWS would keep a resource no record has.
//
// After find, the record gets the identifier and its state before the reservation, as a record whose identifier
// UCP saved before the create, and the request continues by what AWS shows. When find finds nothing, the record
// only gets its state back. When find fails, the record keeps an identifier it returned (see identifierToKeep), and
// the request fails, and when AWS applied none of it (native.OutcomeRejected, or a read before it failed, see
// unsentError) and returned no identifier, rejected, when set, undoes what the reservation saved for find. For a handler whose resource is some members of a parent, the record
// keeps the members the alias owns after find fails (see settleMembers). When another alias manages the resource, the
// request gets 409 and the record keeps no identifier. A failed save leaves the reservation, which goes stale, and the
// next request runs find again with the same client token. find gets the record's ETag, which it keeps current when it
// saves the record (see memberCheckpoint).
func (e *engine) recoverReserved(ctx context.Context, r *request, rec *datamodel.AWSResource, etag string, find func(etag *string) (string, error), rejected func(rec *datamodel.AWSResource)) (string, string, armrpc_rest.Response, error) {
	prior := rec.ProvisioningState()
	etag, resp, err := e.reserve(ctx, r, rec, etag, records.OperationCreate)
	if resp != nil || err != nil {
		return "", "", resp, err
	}

	start := copySets(rec.Properties.OwnedMembers)
	identifier, err := find(&etag)
	if err != nil {
		found := e.identifierToKeep(ctx, r, identifier)
		e.release(ctx, r, rec, etag, func(rec *datamodel.AWSResource) {
			rec.Properties.AWSIdentifier = found
			rec.SetProvisioningState(prior)
			settleMembers(r, rec, start, err)
			var unsent *unsentError
			if rejected != nil && found == "" && (records.OutcomeOf(err) == native.OutcomeRejected || errors.As(err, &unsent)) {
				rejected(rec)
			}
		})
		resp, err := identifierError(ctx, r, err)
		return "", "", resp, err
	}
	if identifier != "" {
		// A search by values AWS keeps unique can find a resource another alias manages.
		if held, err := e.checkIdentifier(ctx, r, identifier); held != nil || err != nil {
			e.release(ctx, r, rec, etag, func(rec *datamodel.AWSResource) {
				rec.SetProvisioningState(prior)
			})
			return "", "", held, err
		}
	}

	rec.Properties.AWSIdentifier = identifier
	rec.SetProvisioningState(prior)
	etag, err = e.store.Save(ctx, rec, etag)
	if err != nil {
		resp, err := saveError(r.id, err)
		return "", "", resp, err
	}
	return identifier, etag, nil, nil
}

// resendMembers sets the pending values a resend reserves for a handler whose resource is some members of a parent,
// or returns 400 when the template changes a create-only property of the lost create (see resendReserved).
func resendMembers(r *request, rec *datamodel.AWSResource, deploy applied, parsed *typeSchema) (armrpc_rest.Response, error) {
	if _, scoped := r.handler.(native.ScopedReader); !scoped {
		return nil, nil
	}
	patch, err := jsondiff.Compare(rec.Properties.PendingLastApplied, deploy.properties)
	if err != nil {
		return nil, err
	}
	// The pending values have no write-only values, so the template's aren't changes.
	patch = slices.DeleteFunc(patch, func(op jsondiff.Operation) bool {
		_, ok := parsed.writeOnlyPattern(op.Path)
		return ok
	})
	if resp := createOnlyChanged(r, parsed, patch); resp != nil {
		return resp, nil
	}
	pending := maps.Clone(deploy.properties)
	addMembers(pending, rec.Properties.PendingLastApplied)
	rec.Properties.PendingLastApplied = pending
	rec.Properties.PendingFingerprints = nil
	return nil, nil
}

// identifierToKeep returns the identifier a resent create returned along with an error, so the record can keep it:
// AWS may have made the resource before the error, such as when a later call of a create that takes more than one
// call failed. The next request then reads AWS by the identifier instead of sending the failing create again. It
// returns "" when there is no identifier, or when another alias manages it.
func (e *engine) identifierToKeep(ctx context.Context, r *request, identifier string) string {
	if identifier == "" {
		return ""
	}
	held, err := e.checkIdentifier(ctx, r, identifier)
	if err != nil {
		ucplog.FromContextOrDiscard(ctx).Error(err, "Failed to check the identifier a failed create returned", "alias", r.id.Name(), "awsIdentifier", identifier)
	}
	if held != nil || err != nil {
		return ""
	}
	return identifier
}

// resendCreate sends the record's first create again with its client token, for a handler whose Recovery is
// RecoverByResend, and returns the identifier of the resource AWS has. That resource may have the values of the first
// create, not properties, so the caller reads it and reconciles it as a found resource. fromRecord is true when
// properties are the record's pending values rather than a template (see native.CreateRequest.FromRecord). For a
// handler whose resource is some members of a parent, the resend starts from the members the alias owns, which the
// lost create may have added, not those properties list, and saves them on the reserved record with *etag (see
// createRequest).
func (e *engine) resendCreate(ctx context.Context, r *request, rec *datamodel.AWSResource, properties map[string]any, fromRecord bool, etag *string) (string, error) {
	properties, err := withGeneratedName(r, rec, properties)
	if err != nil {
		return "", err
	}
	request, err := e.createRequest(ctx, r, rec, etag, rec.Properties.AWSIdentifier, properties, copySets(r.owned), fromRecord)
	if err != nil {
		return "", err
	}
	identifier, err := r.handler.Create(ctx, request)
	err = awsapi.StartError(err)
	if err == nil && identifier == "" {
		return "", fmt.Errorf("the native handler for %s sent the create of the AWS resource %q again, but returned no identifier", r.typeName, r.id.Name())
	}
	return identifier, err
}

// identifierError returns the response for an error computing the identifier from a template's properties, including
// a generated name, or finding a lost create. A handler reports a property value it can't use as a client
// native.Failure, which gets 400 with its message, as AWS's own rejection would, and an identifier of another product
// gets 409 (see handleError).
func identifierError(ctx context.Context, r *request, err error) (armrpc_rest.Response, error) {
	return handleError(ctx, r.id, err)
}

// failureResponse returns the response for an operation on the resource id that AWS finished with failure: 409 for a
// resource that is busy with another change, 429 with the code Throttled when AWS limited the rate of calls, which
// isn't the request's fault, 400 when the request caused the failure, and 500 only when AWS itself failed.
func failureResponse(id resources.ID, failure interface {
	error
	IsClientError() bool
	IsThrottled() bool
}) armrpc_rest.Response {
	var handlerFailure *native.Failure
	if errors.As(failure, &handlerFailure) && handlerFailure.Conflict {
		return conflict("%s", failure.Error())
	}
	details := v1.ErrorResponse{Error: failureDetails(id, failure)}
	switch details.Error.Code {
	case v1.CodeThrottled:
		return armrpc_rest.NewTooManyRequestsARMResponse(details)
	case v1.CodeInvalid:
		return armrpc_rest.NewBadRequestARMResponse(details)
	}
	return armrpc_rest.NewInternalServerErrorARMResponse(details)
}

// failureDetails returns the error details of failure, as failureResponse answers them.
func failureDetails(id resources.ID, failure interface {
	error
	IsClientError() bool
	IsThrottled() bool
}) *v1.ErrorDetails {
	details := &v1.ErrorDetails{Code: v1.CodeInternal, Message: failure.Error(), Target: id.String()}
	switch {
	case failure.IsThrottled():
		details.Code = v1.CodeThrottled
	case failure.IsClientError():
		details.Code = v1.CodeInvalid
	}
	return details
}

// onDelete returns what deleting a resource of r's type does, from its metadata.
func onDelete(r *request) schemas.OnDelete {
	if r.native == nil {
		return schemas.OnDeleteDelete
	}
	return r.native.Metadata.OnDelete
}

// createRecoveryMayCreate reports whether finding a lost create can create a resource AWS never received.
func createRecoveryMayCreate(r *request) bool {
	if r.handler == nil {
		return true
	}
	opts := r.handler.Options()
	return opts.Recovery == native.RecoverByResend || opts.FindMayCreate
}

// rejected returns the 400 for a DELETE of a type whose onDelete metadata is reject.
func rejected(r *request) armrpc_rest.Response {
	return badRequest(fmt.Sprintf("Radius can't delete the AWS resource %q, because AWS doesn't let it delete a resource of type %s. Nothing was changed.", r.id.Name(), r.typeName))
}

// equivalentFor returns the native handler's rules for values AWS returns in another form, or nil when there are none.
// It applies with either handler, because both read the same resource. properties are the template's, which
// TemplateEquivalent gets. recorded is whether UCP has a record of the last deploy's values: only then does it add the
// handler's RecordedEquivalent, which GeneratePatchWithOptions then uses only where the last deploy set the template's
// value.
func equivalentFor(r *request, recorded bool, properties map[string]any) func(path string, template any, aws any) bool {
	if r.native == nil {
		return nil
	}
	options := r.native.Handler.Options()
	rules := []func(path string, template any, aws any) bool{}
	if options.Equivalent != nil {
		rules = append(rules, options.Equivalent)
	}
	if options.TemplateEquivalent != nil {
		rules = append(rules, func(path string, template any, aws any) bool {
			return options.TemplateEquivalent(properties, path, template, aws)
		})
	}
	if recorded && options.RecordedEquivalent != nil {
		rules = append(rules, options.RecordedEquivalent)
	}
	if len(rules) == 0 {
		return nil
	}
	return func(path string, template any, aws any) bool {
		return slices.ContainsFunc(rules, func(rule func(path string, template any, aws any) bool) bool {
			return rule(path, template, aws)
		})
	}
}

// handleError returns the response for an error from AWS or a native handler of the resource id: 409 for an
// identifier of another product, the failure a native handler reports, 429 for AWS's throttling, 409 for a call AWS
// can't take yet (native.NotReady) that UCP doesn't wait for, and otherwise as ucp_aws.HandleAWSError does.
func handleError(ctx context.Context, id resources.ID, err error) (armrpc_rest.Response, error) {
	var other *native.OtherProductError
	if errors.As(err, &other) {
		return conflict("The AWS identifier %q belongs to another product (%s), not to the AWS type %s, so UCP changed nothing. Use an identifier of that type.", other.Identifier, other.Product, resources_aws.ToAWSResourceType(id)), nil
	}
	var failure *native.Failure
	if errors.As(err, &failure) {
		return failureResponse(id, failure), nil
	}
	var notReady *native.NotReady
	if errors.As(err, &notReady) && notReady.Changed {
		return conflict("AWS can't finish changing the AWS resource %q yet: %s. AWS has applied part of the change. Retry later.", id.Name(), notReady.Reason), nil
	}
	if errors.As(err, &notReady) {
		return conflict("AWS can't change the AWS resource %q yet: %s. UCP changed nothing. Retry later.", id.Name(), notReady.Reason), nil
	}
	return ucp_aws.HandleAWSError(ctx, err)
}
