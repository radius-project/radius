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

// Package protocol is the protocol between Radius and a plugin: the Go code generated from plugin.proto, and
// conversions between its messages and pkg/ucp/cloudresource, which both sides use.
package protocol

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// Version is the protocol version this code speaks.
const Version = "v1"

// ScopeOf returns the message of a scope.
func ScopeOf(scope cloudresource.Scope) *Scope {
	out := &Scope{PlaneType: scope.PlaneType, PlaneName: scope.PlaneName}
	for _, s := range scope.Segments {
		out.Segments = append(out.Segments, &Segment{Type: s.Type, Name: s.Name})
	}
	return out
}

// ToScope returns the scope of a message.
func (s *Scope) ToScope() cloudresource.Scope {
	out := cloudresource.Scope{PlaneType: s.GetPlaneType(), PlaneName: s.GetPlaneName()}
	for _, segment := range s.GetSegments() {
		out.Segments = append(out.Segments, resources.ScopeSegment{Type: segment.GetType(), Name: segment.GetName()})
	}
	return out
}

// OptionsOf returns the message of a handler's options.
func OptionsOf(o cloudresource.Options) *Options {
	return &Options{
		List:                    o.List == cloudresource.ListScope,
		Recovery:                Recovery(o.Recovery),
		CreateTimeoutSeconds:    int64(o.CreateTimeout / time.Second),
		UpdateTimeoutSeconds:    int64(o.UpdateTimeout / time.Second),
		DeleteTimeoutSeconds:    int64(o.DeleteTimeout / time.Second),
		CreateVisibilitySeconds: int64(o.CreateVisibility / time.Second),
	}
}

// ToOptions returns the options of a message.
func (o *Options) ToOptions() cloudresource.Options {
	out := cloudresource.Options{
		Recovery:         cloudresource.Recovery(o.GetRecovery()),
		CreateTimeout:    time.Duration(o.GetCreateTimeoutSeconds()) * time.Second,
		UpdateTimeout:    time.Duration(o.GetUpdateTimeoutSeconds()) * time.Second,
		DeleteTimeout:    time.Duration(o.GetDeleteTimeoutSeconds()) * time.Second,
		CreateVisibility: time.Duration(o.GetCreateVisibilitySeconds()) * time.Second,
	}
	if o.GetList() {
		out.List = cloudresource.ListScope
	}
	return out
}

// OperationOf returns the message of an operation.
func OperationOf(op cloudresource.Operation) Operation {
	switch op {
	case cloudresource.OperationCreate:
		return Operation_OPERATION_CREATE
	case cloudresource.OperationUpdate:
		return Operation_OPERATION_UPDATE
	case cloudresource.OperationDelete:
		return Operation_OPERATION_DELETE
	}
	return Operation_OPERATION_UNSPECIFIED
}

// ToOperation returns the operation of a message.
func (o Operation) ToOperation() cloudresource.Operation {
	switch o {
	case Operation_OPERATION_CREATE:
		return cloudresource.OperationCreate
	case Operation_OPERATION_UPDATE:
		return cloudresource.OperationUpdate
	case Operation_OPERATION_DELETE:
		return cloudresource.OperationDelete
	}
	return ""
}

// ErrorOf returns the message of an error, or nil.
func ErrorOf(err error) *Error {
	if err == nil {
		return nil
	}
	var failure *cloudresource.Failure
	var notReady *cloudresource.NotReady
	var credential *cloudresource.CredentialError
	switch {
	case errors.As(err, &credential):
		return &Error{Kind: ErrorKind_ERROR_KIND_CREDENTIAL, Message: err.Error()}
	case errors.As(err, &failure):
		return &Error{Kind: ErrorKind_ERROR_KIND_FAILURE, Message: failure.Message, ClientError: failure.ClientError, Conflict: failure.Conflict, Throttled: failure.Throttled, Outcome: Outcome(failure.Outcome)}
	case errors.As(err, &notReady):
		return &Error{Kind: ErrorKind_ERROR_KIND_NOT_READY, Message: notReady.Reason}
	case errors.Is(err, cloudresource.ErrNotFound):
		return &Error{Kind: ErrorKind_ERROR_KIND_NOT_FOUND, Message: err.Error()}
	}
	return &Error{Kind: ErrorKind_ERROR_KIND_UNSPECIFIED, Message: err.Error()}
}

// Err returns the error of a message, or nil: a *cloudresource.Failure, a *cloudresource.NotReady,
// cloudresource.ErrNotFound, a *cloudresource.CredentialError, or another error.
func (e *Error) Err() error {
	if e == nil {
		return nil
	}
	switch e.GetKind() {
	case ErrorKind_ERROR_KIND_FAILURE:
		return &cloudresource.Failure{Message: e.GetMessage(), ClientError: e.GetClientError(), Conflict: e.GetConflict(), Throttled: e.GetThrottled(), Outcome: cloudresource.Outcome(e.GetOutcome())}
	case ErrorKind_ERROR_KIND_NOT_READY:
		return &cloudresource.NotReady{Reason: e.GetMessage()}
	case ErrorKind_ERROR_KIND_NOT_FOUND:
		return cloudresource.ErrNotFound
	case ErrorKind_ERROR_KIND_CREDENTIAL:
		return &cloudresource.CredentialError{Err: errors.New(e.GetMessage())}
	}
	return errors.New(e.GetMessage())
}

// Marshal returns JSON of properties. nil properties are {}, never null.
func Marshal(properties map[string]any) ([]byte, error) {
	if properties == nil {
		return []byte("{}"), nil
	}
	return json.Marshal(properties)
}

// Unmarshal reads properties from JSON. Empty data is an empty map, never nil.
func Unmarshal(data []byte) (map[string]any, error) {
	out := map[string]any{}
	if len(data) == 0 {
		return out, nil
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}
