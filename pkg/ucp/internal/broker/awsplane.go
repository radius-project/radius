// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"context"
	"errors"
	"fmt"
	"slices"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
)

// AWSPlaneToken issues a temporary AWS credential for one request to UCP's own
// AWS plane, which calls Cloud Control. It is the "UCP (AWS plane) →
// credential broker" hop and has no HTTP route: the broker runs in UCP, so the
// only caller is UCP itself, and no component identity is checked. UCP is not
// an operation's holder, so no lease is checked either.
//
// The broker re-reads the record by ID. It issues only when the record and its
// ancestors are active and not past expiresAt, the action and resource are an
// approved pair of the record's targets, and the resource's AWS account and
// region are the environment's AWS scope. The token is issued in that region
// with the registered identity's full permissions (the session policy allows
// everything), and its lifetime is capped at record expiry, but never below
// the STS minimum of 15 minutes.
func (b *Broker) AWSPlaneToken(ctx context.Context, work credentialbroker.AWSPlaneWork) (*credentialbroker.AWSToken, error) {
	denied := func(code string, err error) error { return denial(work.Action, work.ResourceID, code, err) }
	if work.RecordID == "" || work.ResourceID == "" || work.Action == "" {
		return nil, denied(v1.CodeCredentialIssuanceDenied, errors.New("AWS plane work requires a record, resource and action"))
	}
	if b.aws == nil {
		return nil, denied(v1.CodeAuthorizationUnavailable, errors.New("AWS credential issuance is not configured"))
	}

	record, _, err := b.reader.GetRecord(ctx, work.RecordID)
	switch {
	case errors.Is(err, &database.ErrNotFound{}):
		return nil, denied(v1.CodeExecutionRecordNotActive, err)
	case errors.Is(err, &database.ErrInvalid{}):
		return nil, denied(v1.CodeCredentialIssuanceDenied, err)
	case err != nil:
		return nil, denied(v1.CodeAuthorizationUnavailable, err)
	case record == nil:
		return nil, denied(v1.CodeAuthorizationUnavailable, errors.New("no execution record returned"))
	}
	now := b.now()
	if !record.Active(now) {
		return nil, denied(v1.CodeExecutionRecordNotActive, fmt.Errorf("execution record is %s or past expiry", record.Status))
	}
	if _, err := execution.CheckAncestors(ctx, b.reader, record, now); err != nil {
		return nil, denied(execution.AncestorDenialCode(err), err)
	}

	if _, ok := parseAWSTarget(work.ResourceID); !ok {
		return nil, denied(v1.CodeCredentialIssuanceDenied, errors.New("resource is not in the AWS plane"))
	}
	// A record without stored pairs predates them; CheckWorkScope still admits
	// it, so the target list is checked explicitly as well.
	if !slices.ContainsFunc(record.Approval.Targets, func(s string) bool { return execution.SameID(s, work.ResourceID) }) {
		return nil, denied(v1.CodeGrantScopeExceeded, execution.ErrOutsideBounds)
	}
	if err := execution.CheckWorkScope(ctx, b.inventory, record.Approval, work.Action, work.ResourceID); err != nil {
		if errors.Is(err, execution.ErrOutsideBounds) {
			return nil, denied(v1.CodeGrantScopeExceeded, err)
		}
		return nil, denied(v1.CodeAuthorizationUnavailable, err)
	}

	// A record that names several environments is issued for the one UCP
	// selected for cloud work, as a held operation's token is.
	approval, err := cloudApproval(record.Approval)
	if err != nil {
		return nil, denied(v1.CodeCredentialIssuanceDenied, err)
	}
	scope, err := b.awsScope(ctx, approval, work.ResourceID)
	if err != nil {
		return nil, denied(scopeCode(err), err)
	}
	return b.issueAWS(ctx, scope, record.ExpiresAt, record.ID, denied)
}
