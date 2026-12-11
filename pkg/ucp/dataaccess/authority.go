// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"errors"
	"sync"

	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
)

// OperationAuthority returns the persisted authority for one envelope the caller is assigned. A
// provider without database credentials needs it to run the shared envelope verifier.
const OperationAuthority = "authority"

// AuthorityRequest names the envelope whose authority the caller reads.
type AuthorityRequest struct {
	Envelope execution.Envelope `json:"envelope"`
}

// Authority is the record, operation, ancestor chain and, for a delete-only record, the owned
// output that the envelope verifier reads. UCP never returns the operation's lease or result.
type Authority struct {
	Record      *execution.Record      `json:"record"`
	Operation   *execution.Operation   `json:"operation"`
	Ancestors   []execution.Record     `json:"ancestors,omitempty"`
	OwnedOutput *execution.OwnedOutput `json:"ownedOutput,omitempty"`
}

// Authority reads the authority of an envelope assigned to the caller.
func (c *Client) Authority(ctx context.Context, envelope execution.Envelope) (*Authority, error) {
	var result Authority
	if err := c.call(ctx, OperationAuthority, AuthorityRequest{Envelope: envelope}, &result); err != nil {
		return nil, err
	}
	if result.Record == nil || result.Operation == nil || result.Record.ID != envelope.RecordID ||
		result.Operation.ID != envelope.OperationID || result.Operation.RecordID != envelope.RecordID {
		return nil, errors.New("data access returned a mismatched execution authority")
	}
	return &result, nil
}

// NewAuthorityReader returns an execution.Reader for one request. It fetches the envelope's
// authority from UCP once and serves only that record, its operation, its ancestors and its owned
// output; every other read is ErrNotFound, so the verifier fails closed.
func NewAuthorityReader(client *Client) execution.Reader {
	return &authorityReader{client: client}
}

type authorityReader struct {
	client    *Client
	mu        sync.Mutex
	authority *Authority
}

func (r *authorityReader) GetOperation(ctx context.Context, recordID, operationID string) (*execution.OperationRead, error) {
	authority, err := r.load(ctx, execution.Envelope{RecordID: recordID, OperationID: operationID})
	if err != nil {
		return nil, err
	}
	record, operation := *authority.Record, *authority.Operation
	return &execution.OperationRead{Record: &record, Operation: &operation}, nil
}

func (r *authorityReader) GetRecord(_ context.Context, id string) (*execution.Record, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.authority != nil {
		if r.authority.Record.ID == id {
			record := *r.authority.Record
			return &record, "", nil
		}
		for _, ancestor := range r.authority.Ancestors {
			if ancestor.ID == id {
				return &ancestor, "", nil
			}
		}
	}
	return nil, "", &database.ErrNotFound{ID: id}
}

func (r *authorityReader) GetOwnedOutput(_ context.Context, target string) (*execution.OwnedOutput, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.authority == nil || r.authority.OwnedOutput == nil ||
		!execution.SameID(r.authority.Operation.Approval.ResourceID, target) {
		return nil, "", &database.ErrNotFound{ID: target}
	}
	output := *r.authority.OwnedOutput
	return &output, "", nil
}

func (r *authorityReader) load(ctx context.Context, envelope execution.Envelope) (*Authority, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.authority != nil {
		if r.authority.Record.ID != envelope.RecordID || r.authority.Operation.ID != envelope.OperationID {
			return nil, &database.ErrNotFound{ID: envelope.OperationID}
		}
		return r.authority, nil
	}
	authority, err := r.client.Authority(ctx, envelope)
	if err != nil {
		return nil, err
	}
	r.authority = authority
	return authority, nil
}
