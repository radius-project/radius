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

// Package awsfake has in-memory fakes of the AWS Cloud Control and CloudFormation clients for UCP tests. The Cloud
// Control fake keeps resources, finishes every request when its status is read, and honors client tokens, so tests can
// run a whole deploy, including retries, without AWS.
package awsfake

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"uuid"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudcontrol"
	cctypes "github.com/aws/aws-sdk-go-v2/service/cloudcontrol/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
)

var _ ucp_aws.AWSCloudControlClient = (*CloudControl)(nil)
var _ ucp_aws.AWSCloudFormationClient = (*CloudFormation)(nil)

// Call is one call the Cloud Control fake received.
type Call struct {
	// Operation is GetResource, CreateResource, UpdateResource, DeleteResource, or GetResourceRequestStatus.
	Operation  string
	TypeName   string
	Identifier string
	// Document is the desired state of a create or the patch of an update.
	Document    string
	ClientToken string
}

// clientRequest is the create a client token was first sent with.
type clientRequest struct {
	requestToken string
	desiredState string
}

type request struct {
	operation  cctypes.Operation
	typeName   string
	identifier string
	failure    *cctypes.ProgressEvent
	made       bool
	// hidden is true when a failed create that made the resource reports no identifier.
	hidden bool
	// named is true when the create's properties give the identifier, so a failed create reports it.
	named bool
}

// CloudControl is an in-memory Cloud Control. Resources are keyed by type and identifier.
type CloudControl struct {
	mu        sync.Mutex
	resources map[string]map[string]any
	requests  map[string]*request
	tokens    map[string]clientRequest
	calls     []Call
	next      int

	// Identifiers maps a type to the property that is its primary identifier. A create with that property set uses
	// its value; otherwise the fake assigns an identifier, like AWS does for a VPC.
	Identifiers map[string]string

	// Assign maps a type to how the fake names a new resource of it, for a type whose identifier includes a value AWS
	// assigns, such as an association ID. It returns the identifier and the properties to store, or "" to fall back to
	// IdentifierOf and Identifiers.
	Assign map[string]func(properties map[string]any) (string, map[string]any)

	// IdentifierOf maps a type to the function that computes its identifier from its properties, for a type whose
	// identifier is more than one property. It takes the place of Identifiers for the type, and returns "" when the
	// properties don't give all of it.
	IdentifierOf map[string]func(properties map[string]any) string

	// WriteOnly maps a type to the paths of its write-only properties, which GetResource never returns, like AWS. "*"
	// matches every array item.
	WriteOnly map[string][]string

	// Errors maps an operation name to an error the fake returns instead of running it.
	Errors map[string]error

	// LostResponses maps an operation name to an error the fake returns after it runs the call, once, as when AWS
	// applies a request and the response is lost on the way back.
	LostResponses map[string]error

	// Before maps an operation name to a function the fake runs when it receives that call, before it handles it and
	// outside its lock. Tests use it to interleave another request while UCP waits on AWS.
	Before map[string]func()

	// PendingReads is how many status reads report a request as still in progress before it finishes.
	PendingReads int

	// FailNext, when set, makes the next accepted create, update, or delete fail with this error code when its status
	// is read. AWS changes nothing for a failed request. A failed create reports the identifier only when its
	// properties give it, as AWS does for a create that made nothing.
	FailNext cctypes.HandlerErrorCode

	// FailNextMade, with FailNext, makes the failed request apply its change, as a resource handler that fails after
	// it changed the resource does: a create makes the resource and reports its identifier, an update applies its
	// patch, and a delete deletes the resource.
	FailNextMade bool

	// FailNextHidesIdentifier, with FailNextMade, makes the failed create report no identifier, though it made the
	// resource. Cloud Control's ProgressEvent.Identifier is optional.
	FailNextHidesIdentifier bool
}

// NewCloudControl returns an empty CloudControl.
func NewCloudControl() *CloudControl {
	return &CloudControl{
		resources:    map[string]map[string]any{},
		requests:     map[string]*request{},
		tokens:       map[string]clientRequest{},
		Identifiers:  map[string]string{},
		IdentifierOf: map[string]func(map[string]any) string{},
		WriteOnly:    map[string][]string{},
		Assign:       map[string]func(map[string]any) (string, map[string]any){},
		Errors:       map[string]error{},
		Before:       map[string]func(){},
	}
}

func key(typeName string, identifier string) string {
	return strings.ToLower(typeName) + "|" + identifier
}

// Put stores a resource, as if it was created outside Radius.
func (c *CloudControl) Put(typeName string, identifier string, properties map[string]any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resources[key(typeName, identifier)] = clone(properties)
}

// Resource returns a resource, or nil.
func (c *CloudControl) Resource(typeName string, identifier string) map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return clone(c.resources[key(typeName, identifier)])
}

// Read returns a resource without its write-only values, as GetResource does, and whether it exists. It is not
// recorded as a call. A native handler fake uses it, so both handlers see the same resources.
func (c *CloudControl) Read(typeName string, identifier string) (map[string]any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	props, ok := c.resources[key(typeName, identifier)]
	if !ok {
		return nil, false
	}
	props = clone(props)
	for _, p := range c.WriteOnly[typeName] {
		removePath(props, strings.Split(p, "/"))
	}
	return props, true
}

// Create stores a new resource and returns its identifier: the value of the type's identifier property, or one the
// fake assigns, as CreateResource does. It is not recorded as a call.
func (c *CloudControl) Create(typeName string, properties map[string]any) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	identifier, properties := c.name(typeName, properties)
	c.resources[key(typeName, identifier)] = clone(properties)
	return identifier
}

// name returns the identifier of a new resource with properties, and the properties to store: as Assign says for the
// type, or the value of its identifier property, or one the fake assigns.
func (c *CloudControl) name(typeName string, properties map[string]any) (string, map[string]any) {
	if assign := c.Assign[typeName]; assign != nil {
		if identifier, assigned := assign(properties); identifier != "" {
			return identifier, assigned
		}
	}
	identifier := c.identifierOf(typeName, properties)
	if identifier == "" {
		c.next++
		identifier = "id-" + strconv.Itoa(c.next)
	}
	return identifier, properties
}

// identifierOf returns the identifier properties give for typeName, or "" when they don't give it.
func (c *CloudControl) identifierOf(typeName string, properties map[string]any) string {
	if f := c.IdentifierOf[typeName]; f != nil {
		return f(properties)
	}
	identifier, _ := properties[c.Identifiers[typeName]].(string)
	return identifier
}

// Patch applies JSON patch operations to a resource, as UpdateResource does. It is not recorded as a call.
func (c *CloudControl) Patch(typeName string, identifier string, patch []map[string]any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	props, ok := c.resources[key(typeName, identifier)]
	if !ok {
		return &cctypes.ResourceNotFoundException{Message: aws.String("not found")}
	}
	updated := clone(props)
	for _, op := range patch {
		if err := applyOperation(updated, op); err != nil {
			return err
		}
	}
	c.resources[key(typeName, identifier)] = updated
	return nil
}

// List returns the identifiers of the resources of a type.
func (c *CloudControl) List(typeName string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	prefix := strings.ToLower(typeName) + "|"
	out := []string{}
	for k := range c.resources {
		if identifier, ok := strings.CutPrefix(k, prefix); ok {
			out = append(out, identifier)
		}
	}
	sort.Strings(out)
	return out
}

// Remove deletes a resource, as if it was deleted outside Radius.
func (c *CloudControl) Remove(typeName string, identifier string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.resources, key(typeName, identifier))
}

// Count returns how many resources of a type exist.
func (c *CloudControl) Count(typeName string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for k := range c.resources {
		if strings.HasPrefix(k, strings.ToLower(typeName)+"|") {
			n++
		}
	}
	return n
}

// Calls returns the calls the fake received, except status reads, and clears them.
func (c *CloudControl) Calls() []Call {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []Call{}
	for _, call := range c.calls {
		if call.Operation != "GetResourceRequestStatus" {
			out = append(out, call)
		}
	}
	c.calls = nil
	return out
}

// before runs the Before hook for an operation once, outside the fake's lock.
func (c *CloudControl) before(operation string) {
	c.mu.Lock()
	hook := c.Before[operation]
	delete(c.Before, operation)
	c.mu.Unlock()
	if hook != nil {
		hook()
	}
}

func (c *CloudControl) record(call Call) error {
	c.calls = append(c.calls, call)
	return c.Errors[call.Operation]
}

// lostResponse returns, and forgets, the lost-response error set for an operation.
func (c *CloudControl) lostResponse(operation string) error {
	err := c.LostResponses[operation]
	delete(c.LostResponses, operation)
	return err
}

func (c *CloudControl) accept(op cctypes.Operation, typeName string, identifier string) string {
	token := uuid.New().String()
	req := &request{operation: op, typeName: typeName, identifier: identifier}
	if c.FailNext != "" {
		req.failure = &cctypes.ProgressEvent{ErrorCode: c.FailNext, StatusMessage: aws.String("the request failed")}
		req.made, req.hidden = c.FailNextMade, c.FailNextHidesIdentifier
		c.FailNext, c.FailNextMade, c.FailNextHidesIdentifier = "", false, false
	}
	c.requests[token] = req
	return token
}

// ExpireClientTokens forgets every client token, as AWS does 36 hours after a create, so a create sent again with one
// is a new create.
func (c *CloudControl) ExpireClientTokens() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tokens = map[string]clientRequest{}
}

// GetResource returns a resource, or ResourceNotFoundException.
func (c *CloudControl) GetResource(ctx context.Context, params *cloudcontrol.GetResourceInput, optFns ...func(*cloudcontrol.Options)) (*cloudcontrol.GetResourceOutput, error) {
	c.before("GetResource")
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.record(Call{Operation: "GetResource", TypeName: aws.ToString(params.TypeName), Identifier: aws.ToString(params.Identifier)}); err != nil {
		return nil, err
	}
	props, ok := c.resources[key(aws.ToString(params.TypeName), aws.ToString(params.Identifier))]
	if !ok {
		return nil, &cctypes.ResourceNotFoundException{Message: aws.String("not found")}
	}
	props = clone(props)
	for _, p := range c.WriteOnly[aws.ToString(params.TypeName)] {
		removePath(props, strings.Split(p, "/"))
	}
	b, _ := json.Marshal(props)
	return &cloudcontrol.GetResourceOutput{
		TypeName:            params.TypeName,
		ResourceDescription: &cctypes.ResourceDescription{Identifier: params.Identifier, Properties: aws.String(string(b))},
	}, nil
}

// CreateResource accepts a create. A client token it has seen returns the first request instead of creating again
// when the desired state is the same, and ClientTokenConflictException naming the first request otherwise, like AWS.
// The resource exists when the request's status is read and it succeeds.
func (c *CloudControl) CreateResource(ctx context.Context, params *cloudcontrol.CreateResourceInput, optFns ...func(*cloudcontrol.Options)) (*cloudcontrol.CreateResourceOutput, error) {
	c.before("CreateResource")
	c.mu.Lock()
	defer c.mu.Unlock()
	typeName := aws.ToString(params.TypeName)
	clientToken := aws.ToString(params.ClientToken)
	if err := c.record(Call{Operation: "CreateResource", TypeName: typeName, Document: aws.ToString(params.DesiredState), ClientToken: clientToken}); err != nil {
		return nil, err
	}
	if first, ok := c.tokens[clientToken]; ok && clientToken != "" {
		if first.desiredState != aws.ToString(params.DesiredState) {
			message := fmt.Sprintf("ClientToken %s is already associated with an existing operation with RequestToken %s", clientToken, first.requestToken)
			return nil, &smithy.OperationError{ServiceID: "CloudControl", OperationName: "CreateResource", Err: &smithyhttp.ResponseError{Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusBadRequest}}, Err: &cctypes.ClientTokenConflictException{Message: aws.String(message)}}}
		}
		return &cloudcontrol.CreateResourceOutput{ProgressEvent: &cctypes.ProgressEvent{RequestToken: aws.String(first.requestToken), OperationStatus: cctypes.OperationStatusInProgress}}, nil
	}

	props := map[string]any{}
	if err := json.Unmarshal([]byte(aws.ToString(params.DesiredState)), &props); err != nil {
		return nil, err
	}
	named := c.identifierOf(typeName, props) != ""
	identifier, props := c.name(typeName, props)
	token := c.accept(cctypes.OperationCreate, typeName, identifier)
	c.requests[token].named = named
	if _, exists := c.resources[key(typeName, identifier)]; exists && c.requests[token].failure == nil {
		// AWS accepts the create and fails it, as it does for a resource whose identifier is taken.
		c.requests[token].failure = &cctypes.ProgressEvent{ErrorCode: cctypes.HandlerErrorCodeAlreadyExists, StatusMessage: aws.String("the resource already exists")}
	}
	if c.requests[token].failure == nil || c.requests[token].made {
		c.resources[key(typeName, identifier)] = props
	}
	if clientToken != "" {
		c.tokens[clientToken] = clientRequest{requestToken: token, desiredState: aws.ToString(params.DesiredState)}
	}
	if err := c.lostResponse("CreateResource"); err != nil {
		return nil, err
	}
	return &cloudcontrol.CreateResourceOutput{ProgressEvent: &cctypes.ProgressEvent{RequestToken: aws.String(token), OperationStatus: cctypes.OperationStatusInProgress}}, nil
}

// UpdateResource applies a JSON patch to a resource.
func (c *CloudControl) UpdateResource(ctx context.Context, params *cloudcontrol.UpdateResourceInput, optFns ...func(*cloudcontrol.Options)) (*cloudcontrol.UpdateResourceOutput, error) {
	c.before("UpdateResource")
	c.mu.Lock()
	defer c.mu.Unlock()
	typeName, identifier := aws.ToString(params.TypeName), aws.ToString(params.Identifier)
	if err := c.record(Call{Operation: "UpdateResource", TypeName: typeName, Identifier: identifier, Document: aws.ToString(params.PatchDocument), ClientToken: aws.ToString(params.ClientToken)}); err != nil {
		return nil, err
	}
	props, ok := c.resources[key(typeName, identifier)]
	if !ok {
		return nil, &cctypes.ResourceNotFoundException{Message: aws.String("not found")}
	}
	token := c.accept(cctypes.OperationUpdate, typeName, identifier)
	if c.requests[token].failure == nil || c.requests[token].made {
		ops := []map[string]any{}
		if err := json.Unmarshal([]byte(aws.ToString(params.PatchDocument)), &ops); err != nil {
			return nil, err
		}
		updated := clone(props)
		for _, op := range ops {
			if err := applyOperation(updated, op); err != nil {
				return nil, err
			}
		}
		c.resources[key(typeName, identifier)] = updated
	}
	if err := c.lostResponse("UpdateResource"); err != nil {
		return nil, err
	}
	return &cloudcontrol.UpdateResourceOutput{ProgressEvent: &cctypes.ProgressEvent{RequestToken: aws.String(token), OperationStatus: cctypes.OperationStatusInProgress}}, nil
}

// DeleteResource deletes a resource.
func (c *CloudControl) DeleteResource(ctx context.Context, params *cloudcontrol.DeleteResourceInput, optFns ...func(*cloudcontrol.Options)) (*cloudcontrol.DeleteResourceOutput, error) {
	c.before("DeleteResource")
	c.mu.Lock()
	defer c.mu.Unlock()
	typeName, identifier := aws.ToString(params.TypeName), aws.ToString(params.Identifier)
	if err := c.record(Call{Operation: "DeleteResource", TypeName: typeName, Identifier: identifier, ClientToken: aws.ToString(params.ClientToken)}); err != nil {
		return nil, err
	}
	if _, ok := c.resources[key(typeName, identifier)]; !ok {
		return nil, &cctypes.ResourceNotFoundException{Message: aws.String("not found")}
	}
	token := c.accept(cctypes.OperationDelete, typeName, identifier)
	if c.requests[token].failure == nil || c.requests[token].made {
		delete(c.resources, key(typeName, identifier))
	}
	if err := c.lostResponse("DeleteResource"); err != nil {
		return nil, err
	}
	return &cloudcontrol.DeleteResourceOutput{ProgressEvent: &cctypes.ProgressEvent{RequestToken: aws.String(token), OperationStatus: cctypes.OperationStatusInProgress}}, nil
}

// GetResourceRequestStatus reports a request as finished.
func (c *CloudControl) GetResourceRequestStatus(ctx context.Context, params *cloudcontrol.GetResourceRequestStatusInput, optFns ...func(*cloudcontrol.Options)) (*cloudcontrol.GetResourceRequestStatusOutput, error) {
	c.before("GetResourceRequestStatus")
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.record(Call{Operation: "GetResourceRequestStatus"}); err != nil {
		return nil, err
	}
	req, ok := c.requests[aws.ToString(params.RequestToken)]
	if !ok {
		return nil, &cctypes.RequestTokenNotFoundException{Message: aws.String("unknown request token")}
	}
	if c.PendingReads > 0 {
		c.PendingReads--
		return &cloudcontrol.GetResourceRequestStatusOutput{ProgressEvent: &cctypes.ProgressEvent{
			Operation:       req.operation,
			OperationStatus: cctypes.OperationStatusInProgress,
			RequestToken:    params.RequestToken,
		}}, nil
	}
	event := &cctypes.ProgressEvent{
		Operation:       req.operation,
		OperationStatus: cctypes.OperationStatusSuccess,
		TypeName:        aws.String(req.typeName),
		Identifier:      aws.String(req.identifier),
		RequestToken:    params.RequestToken,
	}
	if req.failure != nil {
		event.OperationStatus = cctypes.OperationStatusFailed
		event.ErrorCode = req.failure.ErrorCode
		event.StatusMessage = req.failure.StatusMessage
		if req.operation == cctypes.OperationCreate && ((!req.made && !req.named) || req.hidden) {
			event.Identifier = nil
		}
	}
	return &cloudcontrol.GetResourceRequestStatusOutput{ProgressEvent: event}, nil
}

// ListResources returns every resource of the type, in one page.
func (c *CloudControl) ListResources(ctx context.Context, params *cloudcontrol.ListResourcesInput, optFns ...func(*cloudcontrol.Options)) (*cloudcontrol.ListResourcesOutput, error) {
	typeName := aws.ToString(params.TypeName)
	out := &cloudcontrol.ListResourcesOutput{TypeName: params.TypeName}
	for _, identifier := range c.List(typeName) {
		props, _ := c.Read(typeName, identifier)
		b, _ := json.Marshal(props)
		out.ResourceDescriptions = append(out.ResourceDescriptions, cctypes.ResourceDescription{Identifier: aws.String(identifier), Properties: aws.String(string(b))})
	}
	return out, nil
}

// CancelResourceRequest is not supported.
func (c *CloudControl) CancelResourceRequest(ctx context.Context, params *cloudcontrol.CancelResourceRequestInput, optFns ...func(*cloudcontrol.Options)) (*cloudcontrol.CancelResourceRequestOutput, error) {
	return nil, fmt.Errorf("CancelResourceRequest is not supported by the fake")
}

// ListResourceRequests is not supported.
func (c *CloudControl) ListResourceRequests(ctx context.Context, params *cloudcontrol.ListResourceRequestsInput, optFns ...func(*cloudcontrol.Options)) (*cloudcontrol.ListResourceRequestsOutput, error) {
	return nil, fmt.Errorf("ListResourceRequests is not supported by the fake")
}

// CloudFormation returns a fixed schema for each type.
type CloudFormation struct {
	// Schemas maps a type to its schema.
	Schemas map[string]string

	// ProvisioningTypes maps a type to its provisioning type. A type that is not in it is FULLY_MUTABLE.
	ProvisioningTypes map[string]cftypes.ProvisioningType

	describeTypeCalls atomic.Int64
}

// DescribeTypeCalls returns how many times DescribeType was called.
func (c *CloudFormation) DescribeTypeCalls() int {
	return int(c.describeTypeCalls.Load())
}

// DescribeType returns the schema and provisioning type of a type.
func (c *CloudFormation) DescribeType(ctx context.Context, params *cloudformation.DescribeTypeInput, optFns ...func(*cloudformation.Options)) (*cloudformation.DescribeTypeOutput, error) {
	c.describeTypeCalls.Add(1)
	schema, ok := c.Schemas[aws.ToString(params.TypeName)]
	if !ok {
		return nil, fmt.Errorf("no schema for %s", aws.ToString(params.TypeName))
	}
	provisioningType, ok := c.ProvisioningTypes[aws.ToString(params.TypeName)]
	if !ok {
		provisioningType = cftypes.ProvisioningTypeFullyMutable
	}
	return &cloudformation.DescribeTypeOutput{TypeName: params.TypeName, Schema: aws.String(schema), ProvisioningType: provisioningType}, nil
}

func clone(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	b, _ := json.Marshal(m)
	out := map[string]any{}
	_ = json.Unmarshal(b, &out)
	return out
}

// applyOperation applies one add, replace, or remove JSON patch operation to obj.
func applyOperation(obj map[string]any, op map[string]any) error {
	path, _ := op["path"].(string)
	segments := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for i, s := range segments {
		segments[i] = strings.NewReplacer("~1", "/", "~0", "~").Replace(s)
	}
	var parent any = obj
	for _, s := range segments[:len(segments)-1] {
		switch p := parent.(type) {
		case map[string]any:
			if _, ok := p[s]; !ok {
				p[s] = map[string]any{}
			}
			parent = p[s]
		case []any:
			i, err := strconv.Atoi(s)
			if err != nil || i >= len(p) {
				return fmt.Errorf("invalid patch path %q", path)
			}
			parent = p[i]
		}
	}
	last := segments[len(segments)-1]
	switch p := parent.(type) {
	case map[string]any:
		if op["op"] == "remove" {
			delete(p, last)
		} else {
			p[last] = op["value"]
		}
	case []any:
		if op["op"] == "add" && (last == "-" || last == strconv.Itoa(len(p))) {
			// Adding at the end of an array appends an item. The array is replaced in its parent.
			return setAt(obj, segments[:len(segments)-1], append(p, op["value"]))
		}
		i, err := strconv.Atoi(last)
		if err != nil || i >= len(p) {
			return fmt.Errorf("unsupported patch path %q", path)
		}
		if op["op"] == "remove" {
			// Removing an item shifts the ones after it. The array is replaced in its parent.
			return setAt(obj, segments[:len(segments)-1], append(slices.Clone(p[:i]), p[i+1:]...))
		}
		p[i] = op["value"]
	}
	return nil
}

// setAt sets the value at the object path segments of obj.
func setAt(obj map[string]any, segments []string, value any) error {
	for _, s := range segments[:len(segments)-1] {
		next, ok := obj[s].(map[string]any)
		if !ok {
			return fmt.Errorf("unsupported patch path into %q", s)
		}
		obj = next
	}
	obj[segments[len(segments)-1]] = value
	return nil
}

func removePath(obj map[string]any, segments []string) {
	if len(segments) == 1 {
		delete(obj, segments[0])
		return
	}
	if segments[1] == "*" {
		items, _ := obj[segments[0]].([]any)
		for _, item := range items {
			if m, ok := item.(map[string]any); ok && len(segments) > 2 {
				removePath(m, segments[2:])
			}
		}
		return
	}
	if m, ok := obj[segments[0]].(map[string]any); ok {
		removePath(m, segments[1:])
	}
}
