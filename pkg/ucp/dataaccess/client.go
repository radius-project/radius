// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/authz/records"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
)

// Client calls UCP using the receiver-bound projected token transport.
// It never retries writes, follows redirects or accepts a supplied bearer token.
type Client struct {
	baseURL   string
	http      *http.Client
	namespace string
}

// NewClient requires a UCP internal origin and actual configured credentials.
// External encryption mode pins the destination to this exact authority.
func NewClient(baseURL string, options authz.Options) (*Client, error) {
	endpoint, client, err := credentialbroker.NewOriginClient("data access", baseURL, options)
	if err != nil {
		return nil, err
	}
	return &Client{baseURL: endpoint, namespace: options.Namespace, http: client}, nil
}

// RemoteError preserves the HTTP status and shared error response without
// implying rollback or a safe automatic retry.
type RemoteError struct {
	Status  int
	Details v1.ErrorDetails
}

func (e *RemoteError) Error() string {
	return fmt.Sprintf("data access failed (%d, %s): %s", e.Status, e.Details.Code, e.Details.Message)
}

// Unwrap exposes the status and code, without the message, so callers report a denial or
// conflict from data access as one instead of as an internal error.
func (e *RemoteError) Unwrap() error {
	return &v1.DownstreamError{Service: "UCP data access", StatusCode: e.Status, Code: e.Details.Code}
}

func (e *RemoteError) Is(target error) bool {
	switch target.(type) {
	case *database.ErrConcurrency:
		return e.Details.Code == "Conflict"
	case *database.ErrNotFound:
		return e.Details.Code == v1.CodeNotFound
	case *database.ErrInvalid:
		return e.Details.Code == v1.CodeInvalidRequestContent
	}
	return false
}

func (c *Client) call(ctx context.Context, operation string, input, output any) error {
	body, err := json.Marshal(input)
	if err != nil {
		return fmt.Errorf("encode data access request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+Path+"/"+operation, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	if operation == "enqueue" {
		// PROTOTYPE: carry UCP's user-RBAC record and operation IDs so UCP puts them in the queue
		// message and the worker can forward them on recipe deployments.
		ids := records.IDsFromContext(ctx)
		if ids.RecordID != "" {
			request.Header.Set(records.HeaderRecord, ids.RecordID)
		}
		if ids.OperationID != "" {
			request.Header.Set(records.HeaderOperation, ids.OperationID)
		}
	}
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("data access transport failed; outcome may be unknown: %w", err)
	}
	defer response.Body.Close()
	body, err = io.ReadAll(io.LimitReader(response.Body, (8<<20)+1))
	if err != nil {
		return fmt.Errorf("read data access response; outcome may be unknown: %w", err)
	}
	if len(body) > 8<<20 {
		return errors.New("data access response exceeds limit")
	}
	if response.StatusCode != http.StatusOK {
		var failure v1.ErrorResponse
		if err := json.Unmarshal(body, &failure); err != nil || failure.Error == nil {
			return fmt.Errorf("data access returned invalid error response (HTTP %d); outcome may be unknown", response.StatusCode)
		}
		return &RemoteError{Status: response.StatusCode, Details: *failure.Error}
	}
	if output != nil {
		if err := json.Unmarshal(body, output); err != nil {
			return fmt.Errorf("decode data access response: %w", err)
		}
	}
	return nil
}

// Get reads one exact owned type or authorized dependency.
func (c *Client) Get(ctx context.Context, request Read) (*Object, error) {
	return c.get(ctx, "get", request.Target, request)
}

// get reads one object and requires UCP to return the requested identity.
func (c *Client) get(ctx context.Context, operation, target string, request any) (*Object, error) {
	var result Object
	if err := c.call(ctx, operation, request, &result); err != nil {
		return nil, err
	}
	if !execution.SameID(result.ID, target) {
		return nil, errors.New("data access returned a mismatched resource identity")
	}
	return &result, nil
}

// Save applies the explicit create-only or existing-target concurrency condition.
func (c *Client) Save(ctx context.Context, request Save) (*Object, error) {
	var result Object
	if err := c.call(ctx, "save", request, &result); err != nil {
		return nil, err
	}
	if !execution.SameID(result.ID, request.Object.ID) || result.ETag == "" {
		return nil, errors.New("data access save returned invalid resource metadata; outcome may be unknown")
	}
	return &result, nil
}

// Delete removes the operation's exact target.
func (c *Client) Delete(ctx context.Context, request Target) error {
	return c.call(ctx, "delete", request, nil)
}

// UpdateCleanupInventory changes only the target's recipe cleanup inventory.
func (c *Client) UpdateCleanupInventory(ctx context.Context, request CleanupInventory) (*Object, error) {
	var result Object
	if err := c.call(ctx, "cleanup", request, &result); err != nil {
		return nil, err
	}
	if !execution.SameID(result.ID, request.Target) || result.ETag == "" {
		return nil, errors.New("data access cleanup inventory update returned invalid resource metadata; outcome may be unknown")
	}
	return &result, nil
}

// SetState changes only provisioning state.
func (c *Client) SetState(ctx context.Context, request State) error {
	_, err := c.setState(ctx, request)
	return err
}

// setState returns the resource's ETag after the write.
func (c *Client) setState(ctx context.Context, request State) (string, error) {
	var result Object
	if err := c.call(ctx, "state", request, &result); err != nil {
		return "", err
	}
	return result.ETag, nil
}

// CreateStatus creates the server-derived operation status.
func (c *Client) CreateStatus(ctx context.Context, request Operation) error {
	return c.call(ctx, "status/create", request, nil)
}

// UpdateStatus changes only status lifecycle fields.
func (c *Client) UpdateStatus(ctx context.Context, request Status) error {
	return c.call(ctx, "status/update", request, nil)
}

// Claim obtains a current attempt through UCP, never by writing an execution record.
func (c *Client) Claim(ctx context.Context, request ClaimRequest) (*ClaimResult, error) {
	var result ClaimResult
	if err := c.call(ctx, "claim", request, &result); err != nil {
		return nil, err
	}
	if result.Outcome != "acquired" && result.Outcome != "completed" {
		return nil, errors.New("invalid UCP claim outcome")
	}
	return &result, nil
}

// Release hands held work back to the queue; stale attempts are rejected by UCP.
func (c *Client) Release(ctx context.Context, request Operation) error {
	return c.call(ctx, "release", request, nil)
}

// Enqueue publishes current held work through UCP's trusted component queue route.
func (c *Client) Enqueue(ctx context.Context, request Enqueue) error {
	return c.call(ctx, "enqueue", request, nil)
}

// Extend renews only the caller's still-current attempt.
func (c *Client) Extend(ctx context.Context, request Operation) error {
	return c.call(ctx, "extend", request, nil)
}

// Complete records the holder's terminal outcome. It does not delete state.
func (c *Client) Complete(ctx context.Context, request Complete) error {
	return c.call(ctx, "complete", request, nil)
}
