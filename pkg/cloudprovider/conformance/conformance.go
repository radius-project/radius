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

// Package conformance is the conformance suite of a cloud provider: the checks every type must pass, run through
// the same handler UCP calls, against a fake of the cloud or the cloud itself. It is what rad cloud test runs. The
// lifecycle comes from the AWS native handlers' suite (create, wait, read, update, delete, wait until gone), and the
// error checks from the GCP handler's tests: a missing resource is ErrNotFound, a duplicate create is a rejected
// conflict, and an invalid create a rejected client error, so UCP's engine answers 404, 409, and 400 and keeps its
// records right.
package conformance

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/wI2L/jsondiff"
	"sigs.k8s.io/yaml"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// Case is one type's conformance case, as conformance/*.yaml in a provider repository holds it.
type Case struct {
	// Name names the case. Default: the type.
	Name string `json:"name,omitempty"`

	// Type is the type to test, such as STACKIT.ObjectStorage/Bucket.
	Type string `json:"type"`

	// Scope are the scope's values by segment type, such as projects: p and regions: eu01.
	Scope map[string]string `json:"scope"`

	// Create is the template to create, and Want what Read must return for it, at least. Want defaults to Create.
	Create map[string]any `json:"create"`
	Want   map[string]any `json:"want,omitempty"`

	// Update, when set, is the template to update to, and WantUpdated what Read must return after it.
	Update      map[string]any `json:"update,omitempty"`
	WantUpdated map[string]any `json:"wantUpdated,omitempty"`

	// Invalid, when set, is a template the cloud rejects, which a create must fail as a client error that changed
	// nothing.
	Invalid map[string]any `json:"invalid,omitempty"`
}

// Suite is the file of cases.
type Suite struct {
	// Credential is the credential the provider gets on every call, such as a fake key the fake accepts. Without one,
	// the provider uses its ambient token.
	Credential *Credential `json:"credential,omitempty"`

	Cases []Case `json:"cases"`
}

// Credential is a credential of a suite: its kind and fields, each given as a value or a file relative to the suite.
type Credential struct {
	Kind  string            `json:"kind"`
	Data  map[string]string `json:"data,omitempty"`
	Files map[string]string `json:"files,omitempty"`
}

// ParseSuite reads a suite file.
func ParseSuite(data []byte) (*Suite, error) {
	s := &Suite{}
	if err := yaml.UnmarshalStrict(data, s); err != nil {
		return nil, err
	}
	return s, nil
}

// Result is the result of one check.
type Result struct {
	Case  string
	Check string
	Err   error
}

// Options configure a run.
type Options struct {
	// Poll is how long to wait between reads of an operation's progress. Default 100ms.
	Poll time.Duration

	// Timeout is how long to wait for an operation. Default two minutes.
	Timeout time.Duration
}

// Run runs every check of every case against the plane's handlers, and returns the results in order.
func Run(ctx context.Context, plane *cloudresource.Plane, cases []Case, options Options) []Result {
	if options.Poll == 0 {
		options.Poll = 100 * time.Millisecond
	}
	if options.Timeout == 0 {
		options.Timeout = 2 * time.Minute
	}
	results := []Result{}
	for _, c := range cases {
		name := c.Name
		if name == "" {
			name = c.Type
		}
		t := plane.Registry.Get(c.Type)
		if t == nil {
			results = append(results, Result{Case: name, Check: "type", Err: fmt.Errorf("the provider serves no type %s", c.Type)})
			continue
		}
		scope, err := scopeOf(plane, c.Scope)
		if err != nil {
			results = append(results, Result{Case: name, Check: "scope", Err: err})
			continue
		}
		r := &run{ctx: ctx, t: t, scope: scope, c: c, options: options}
		for _, check := range r.checks() {
			results = append(results, Result{Case: name, Check: check.name, Err: check.run()})
		}
	}
	return results
}

func scopeOf(plane *cloudresource.Plane, values map[string]string) (cloudresource.Scope, error) {
	scope := cloudresource.Scope{PlaneType: plane.Type, PlaneName: plane.Type}
	for _, segment := range plane.ScopeSegments {
		value := values[segment]
		if value == "" {
			return scope, fmt.Errorf("the case sets no scope value for %s", segment)
		}
		scope.Segments = append(scope.Segments, resources.ScopeSegment{Type: segment, Name: value})
	}
	return scope, nil
}

type run struct {
	ctx     context.Context
	t       *cloudresource.Type
	scope   cloudresource.Scope
	c       Case
	options Options
}

type check struct {
	name string
	run  func() error
}

func (r *run) checks() []check {
	checks := []check{
		{"schema", r.schema},
		{"read of a missing resource is not found", r.readMissing},
		{"delete of a missing resource is not found", r.deleteMissing},
		{"lifecycle: create, read, duplicate, list, update, delete", r.lifecycle},
	}
	if r.c.Invalid != nil {
		checks = append(checks, check{"invalid create is a rejected client error", r.invalid})
	}
	return checks
}

func (r *run) schema() error {
	if err := r.t.Schema.Validate(); err != nil {
		return err
	}
	identifier, err := r.t.Schema.Identifier(r.c.Create)
	if err != nil {
		return err
	}
	if identifier == "" && !r.t.Schema.ServerAssignedName {
		return fmt.Errorf("the create template sets no identifier, and the type's identifier isn't assigned by the cloud")
	}
	if r.t.Schema.ServerAssignedName && r.t.Handler.Options().Recovery == cloudresource.RecoverByIdentifier {
		return fmt.Errorf("the cloud assigns the identifier, so recovery can't be by identifier")
	}
	return nil
}

func missing() string { return "conformance-missing-" + uuid.NewString()[:8] }

func (r *run) readMissing() error {
	_, err := r.t.Handler.Read(r.ctx, r.scope, missing())
	if !errors.Is(err, cloudresource.ErrNotFound) {
		return fmt.Errorf("want ErrNotFound, got %v", err)
	}
	return nil
}

func (r *run) deleteMissing() error {
	_, err := r.t.Handler.Delete(r.ctx, r.scope, missing())
	if !errors.Is(err, cloudresource.ErrNotFound) {
		return fmt.Errorf("want ErrNotFound, got %v", err)
	}
	return nil
}

func (r *run) invalid() error {
	identifier, _ := r.t.Schema.Identifier(r.c.Invalid)
	_, err := r.t.Handler.Create(r.ctx, cloudresource.CreateRequest{Scope: r.scope, Identifier: identifier, Properties: r.c.Invalid, ClientToken: uuid.NewString()})
	var failure *cloudresource.Failure
	if !errors.As(err, &failure) || !failure.ClientError || failure.Outcome != cloudresource.OutcomeRejected {
		return fmt.Errorf("want a *Failure with ClientError and OutcomeRejected, got %#v", err)
	}
	return nil
}

func (r *run) lifecycle() (err error) {
	h := r.t.Handler
	identifier, err := r.t.Schema.Identifier(r.c.Create)
	if err != nil {
		return err
	}
	started, err := h.Create(r.ctx, cloudresource.CreateRequest{Scope: r.scope, Identifier: identifier, Properties: r.c.Create, ClientToken: uuid.NewString()})
	if err != nil {
		return fmt.Errorf("create: %w", err)
	}
	if identifier == "" {
		identifier = started.Identifier
	}
	since := time.Now()
	progress, err := r.wait(cloudresource.OperationCreate, identifier, started.Token, since)
	if err != nil {
		return fmt.Errorf("create: %w", err)
	}
	if identifier == "" {
		identifier = progress.Identifier
	}
	if identifier == "" {
		return fmt.Errorf("create: neither the create nor its progress returned the identifier the cloud assigned")
	}
	deleted := false
	defer func() {
		if !deleted {
			_, _ = h.Delete(context.WithoutCancel(r.ctx), r.scope, identifier)
		}
	}()

	want := r.c.Want
	if want == nil {
		want = r.c.Create
	}
	current, err := h.Read(r.ctx, r.scope, identifier)
	if err != nil {
		return fmt.Errorf("read after create: %w", err)
	}
	if err := Subset(want, current); err != nil {
		return fmt.Errorf("read after create: %w", err)
	}

	if !r.t.Schema.ServerAssignedName {
		_, err := h.Create(r.ctx, cloudresource.CreateRequest{Scope: r.scope, Identifier: identifier, Properties: r.c.Create, ClientToken: uuid.NewString()})
		var failure *cloudresource.Failure
		if !errors.As(err, &failure) || !failure.Conflict || failure.Outcome != cloudresource.OutcomeRejected {
			return fmt.Errorf("a second create of %s: want a *Failure with Conflict and OutcomeRejected, got %#v", identifier, err)
		}
	}

	if h.Options().List == cloudresource.ListScope {
		listed, err := h.List(r.ctx, r.scope)
		if err != nil {
			return fmt.Errorf("list: %w", err)
		}
		if !slices.ContainsFunc(listed, func(resource cloudresource.Resource) bool { return resource.Identifier == identifier }) {
			return fmt.Errorf("list: the resource %s is not in the list", identifier)
		}
	}

	if r.c.Update != nil {
		patch, err := jsondiff.Compare(r.c.Create, r.c.Update)
		if err != nil {
			return err
		}
		started, err := h.Update(r.ctx, cloudresource.UpdateRequest{Scope: r.scope, Identifier: identifier, Current: current, Desired: r.c.Update, Patch: patch, Token: uuid.NewString()})
		if err != nil {
			return fmt.Errorf("update: %w", err)
		}
		if _, err := r.wait(cloudresource.OperationUpdate, identifier, started.Token, time.Now()); err != nil {
			return fmt.Errorf("update: %w", err)
		}
		wantUpdated := r.c.WantUpdated
		if wantUpdated == nil {
			wantUpdated = r.c.Update
		}
		updated, err := h.Read(r.ctx, r.scope, identifier)
		if err != nil {
			return fmt.Errorf("read after update: %w", err)
		}
		if err := Subset(wantUpdated, updated); err != nil {
			return fmt.Errorf("read after update: %w", err)
		}
	}

	started, err = h.Delete(r.ctx, r.scope, identifier)
	if err != nil {
		return fmt.Errorf("delete: %w", err)
	}
	if _, err := r.wait(cloudresource.OperationDelete, identifier, started.Token, time.Now()); err != nil {
		return fmt.Errorf("delete: %w", err)
	}
	deleted = true
	if _, err := h.Read(r.ctx, r.scope, identifier); !errors.Is(err, cloudresource.ErrNotFound) {
		return fmt.Errorf("read after delete: want ErrNotFound, got %v", err)
	}
	return nil
}

// wait polls Progress until the operation finishes, as UCP's worker does. A delete finishes when Progress returns
// ErrNotFound.
func (r *run) wait(op cloudresource.Operation, identifier, token string, since time.Time) (cloudresource.Progress, error) {
	deadline := time.Now().Add(r.options.Timeout)
	for {
		progress, err := r.t.Handler.Progress(r.ctx, cloudresource.ProgressRequest{Scope: r.scope, Identifier: identifier, Operation: op, Token: token, Since: since})
		switch {
		case op == cloudresource.OperationDelete && errors.Is(err, cloudresource.ErrNotFound):
			return cloudresource.Progress{Done: true}, nil
		case errors.Is(err, cloudresource.ErrNotFound) && time.Since(since) < r.t.Handler.Options().CreateVisibility:
		case err != nil:
			return progress, err
		case progress.Done && progress.Failure != nil:
			return progress, progress.Failure
		case progress.Done:
			return progress, nil
		}
		if time.Now().After(deadline) {
			return progress, fmt.Errorf("the operation didn't finish in %s: the cloud reports %q, waiting for %q", r.options.Timeout, progress.State, progress.Waiting)
		}
		time.Sleep(r.options.Poll)
	}
}

// Subset returns an error unless every value in want is in got: maps key by key, and other values equal, with
// numbers compared as numbers.
func Subset(want, got map[string]any) error {
	return subset("", want, got)
}

func subset(path string, want any, got any) error {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: want an object, got %v", orRoot(path), got)
		}
		for k, v := range w {
			if err := subset(path+"/"+k, v, g[k]); err != nil {
				return err
			}
		}
		return nil
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return fmt.Errorf("%s: want %v, got %v", orRoot(path), want, got)
		}
		for i := range w {
			if err := subset(fmt.Sprintf("%s/%d", path, i), w[i], g[i]); err != nil {
				return err
			}
		}
		return nil
	}
	if number(want) != nil && number(got) != nil {
		if *number(want) == *number(got) {
			return nil
		}
	} else if reflect.DeepEqual(want, got) {
		return nil
	}
	return fmt.Errorf("%s: want %v, got %v", orRoot(path), want, got)
}

func number(v any) *float64 {
	var f float64
	switch n := v.(type) {
	case float64:
		f = n
	case int:
		f = float64(n)
	case int64:
		f = float64(n)
	default:
		return nil
	}
	return &f
}

func orRoot(path string) string {
	if path == "" {
		return "/"
	}
	return path
}
