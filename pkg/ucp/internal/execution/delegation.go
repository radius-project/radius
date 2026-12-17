// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"slices"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/internal/delegation"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
)

// Deliberately not a DeploymentPlan: a single-resource lease cannot be used
// to publish member state, discover remaining members or reconcile an owner.
type groupAuthorizationRequired struct {
	groups []delegation.Group
}

func (*groupAuthorizationRequired) Error() string {
	return "grouped provisioning requires multi-resource authorization"
}

func (a *Authority) checkGroupWrites(ctx context.Context, req *http.Request, identity authorization.Identity, required *groupAuthorizationRequired) (UserCheck, error) {
	var checks []authorization.Check
	for _, group := range required.groups {
		for _, id := range append([]string{group.Owner}, group.Members...) {
			mapped, err := mapRoute(a.options.Catalog, Route{Method: http.MethodPut, Path: id})
			if err != nil {
				return UserCheck{}, denial(v1.CodeAuthorizationUnavailable, req, err)
			}
			for _, check := range mapped {
				if !slices.Contains(checks, check) {
					checks = append(checks, check)
				}
			}
		}
	}
	user, err := CheckUser(ctx, a.options.Policy, func() (authorization.Identity, error) {
		return identity, nil
	}, checks, req.Method, req.URL.Path)
	if err != nil {
		return user, err
	}
	return user, denial(v1.CodeAuthorizationUnavailable, req, required)
}

// PrepareUnboundDeployment plans non-enforcing deployments at the UCP boundary.
// It only transforms a fresh request before submission. A bound deployment
// always uses Expand and must never have its approved bytes replaced here.
func PrepareUnboundDeployment(req *http.Request, engineURL string, transport http.RoundTripper, registry delegation.Registry, policyEnabled bool) error {
	path := req.URL.Path
	match := deploymentPattern.FindStringSubmatch(path)
	if req.Method != http.MethodPut || match == nil {
		return nil
	}
	if _, bound := req.Context().Value(routedOperationKey{}).(routedOperation); bound {
		return denial(v1.CodeAuthorizationUnavailable, req, errors.New("cannot rewrite a bound deployment"))
	}
	if req.URL.EscapedPath() != path || !namePattern.MatchString(match[1]) || !namePattern.MatchString(match[2]) || !namePattern.MatchString(match[3]) {
		return badRequest(ErrMalformedDeployment)
	}
	body, err := readBody(req)
	if err != nil {
		return err
	}
	var request map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(&request); err != nil {
		return badRequest(ErrMalformedDeployment)
	}
	properties, _ := request["properties"].(map[string]any)
	template, _ := properties["template"].(map[string]any)
	parameters, _ := properties["parameters"].(map[string]any)
	resolver := delegation.NewResolver(registry)
	candidate, err := resolver.Candidate(req.Context(), template, parameters)
	if err != nil || !candidate {
		return err
	}
	if _, nested := properties["expressionEvaluationOptions"]; nested {
		// A Bicep module uses its own deployments API version. Normalize only
		// the preflight copy, just as record-bound nested deployments do.
		inner, err := nestedPreflightRequest(req)
		if err != nil {
			return badRequest(ErrMalformedDeployment)
		}
		body, err = readBody(inner)
		if err != nil {
			return err
		}
	} else if req.URL.RawQuery != preflightAPIVersion {
		return badRequest(ErrUnsupportedDeploymentVersion)
	}
	input, err := preflight.ParseInput(body)
	if err != nil {
		return badRequest(ErrMalformedDeployment)
	}
	client, err := preflight.NewClient(engineURL, transport, 0)
	if err != nil {
		return err
	}
	result, err := client.Preflight(req.Context(), path, body, nil)
	if err != nil {
		return expandError(req, err)
	}
	scope := path[:len(path)-len("/providers/microsoft.resources/deployments/")-len(match[3])]
	if err := validateExpansion(input, result, path, scope); err != nil {
		return expandError(req, err)
	}
	plan, err := resolver.Resolve(req.Context(), result.Deployment)
	if err != nil {
		return expandError(req, err)
	}
	if len(plan.Groups) == 0 {
		return nil
	}
	if policyEnabled {
		return denial(v1.CodeAuthorizationUnavailable, req, &groupAuthorizationRequired{groups: plan.Groups})
	}
	planned, err := plan.Template(template, scope)
	if err != nil {
		return badRequest(err)
	}
	if reflect.DeepEqual(planned, template) {
		return nil
	}
	properties["template"] = planned
	encoded, err := json.Marshal(request)
	if err != nil {
		return err
	}
	if int64(len(encoded)) > model.MaxRoutedBodyBytes {
		return badRequest(errors.New("grouped deployment is too large"))
	}
	req.Body = io.NopCloser(bytes.NewReader(encoded))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(encoded)), nil }
	req.ContentLength = int64(len(encoded))
	req.Header.Del("Content-Length")
	return nil
}
