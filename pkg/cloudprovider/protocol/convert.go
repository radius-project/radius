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

package protocol

import (
	"errors"
	"time"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// ErrorOf returns the protocol error of err, or nil when err is nil.
func ErrorOf(err error) *Error {
	if err == nil {
		return nil
	}
	var failure *cloudresource.Failure
	var notReady *cloudresource.NotReady
	switch {
	case errors.As(err, &failure):
		return FailureOf(failure)
	case errors.As(err, &notReady):
		return &Error{Kind: ErrorNotReady, Message: notReady.Reason}
	case errors.Is(err, cloudresource.ErrNotFound):
		return &Error{Kind: ErrorNotFound, Message: err.Error()}
	}
	return &Error{Kind: ErrorOther, Message: err.Error()}
}

// FailureOf returns the protocol error of a failure, or nil.
func FailureOf(f *cloudresource.Failure) *Error {
	if f == nil {
		return nil
	}
	return &Error{Kind: ErrorFailure, Message: f.Message, ClientError: f.ClientError, Conflict: f.Conflict, Throttled: f.Throttled, Outcome: int(f.Outcome)}
}

// Err returns the Go error of a protocol error, as cloudresource's callers expect it, or nil.
func (e *Error) Err() error {
	if e == nil {
		return nil
	}
	switch e.Kind {
	case ErrorNotFound:
		return cloudresource.ErrNotFound
	case ErrorNotReady:
		return &cloudresource.NotReady{Reason: e.Message}
	case ErrorFailure:
		return e.Failure()
	}
	return errors.New(e.Message)
}

// Failure returns the protocol error as a *cloudresource.Failure, or nil.
func (e *Error) Failure() *cloudresource.Failure {
	if e == nil {
		return nil
	}
	return &cloudresource.Failure{Message: e.Message, ClientError: e.ClientError, Conflict: e.Conflict, Throttled: e.Throttled, Outcome: cloudresource.Outcome(e.Outcome)}
}

// ScopeOf returns the protocol form of a scope.
func ScopeOf(s cloudresource.Scope) Scope {
	out := Scope{PlaneType: s.PlaneType, PlaneName: s.PlaneName}
	for _, segment := range s.Segments {
		out.Segments = append(out.Segments, Segment{Type: segment.Type, Name: segment.Name})
	}
	return out
}

// Scope returns the cloudresource form of the scope.
func (s Scope) Scope() cloudresource.Scope {
	out := cloudresource.Scope{PlaneType: s.PlaneType, PlaneName: s.PlaneName}
	for _, segment := range s.Segments {
		out.Segments = append(out.Segments, resources.ScopeSegment{Type: segment.Type, Name: segment.Name})
	}
	return out
}

// OptionsOf returns the protocol form of handler options.
func OptionsOf(o cloudresource.Options) Options {
	return Options{
		List:             int(o.List),
		Recovery:         int(o.Recovery),
		CreateTimeout:    duration(o.CreateTimeout),
		UpdateTimeout:    duration(o.UpdateTimeout),
		DeleteTimeout:    duration(o.DeleteTimeout),
		CreateVisibility: duration(o.CreateVisibility),
	}
}

// Options returns the cloudresource form of the options. An invalid duration is zero.
func (o Options) Options() cloudresource.Options {
	return cloudresource.Options{
		List:             cloudresource.ListSupport(o.List),
		Recovery:         cloudresource.Recovery(o.Recovery),
		CreateTimeout:    parseDuration(o.CreateTimeout),
		UpdateTimeout:    parseDuration(o.UpdateTimeout),
		DeleteTimeout:    parseDuration(o.DeleteTimeout),
		CreateVisibility: parseDuration(o.CreateVisibility),
	}
}

func duration(d time.Duration) string {
	if d == 0 {
		return ""
	}
	return d.String()
}

func parseDuration(s string) time.Duration {
	d, _ := time.ParseDuration(s)
	return d
}

// CredentialID returns the UCP ID of a plane's credential, such as
// /planes/stackit/stackit/providers/System.Cloud/credentials/default.
func CredentialID(planeType, planeName, name string) resources.ID {
	return resources.MustParse("/planes/" + planeType + "/" + planeName + "/providers/System.Cloud/credentials/" + name)
}
