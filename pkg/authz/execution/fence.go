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

package execution

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/radius-project/radius/pkg/components/database"
)

// FenceType stores the single component-authorization mode fence.
const FenceType = "UCP.Internal/executionModeFence"

// fenceID is the fixed ID of the only mode fence.
const fenceID = "5c1f7a3e-2b8d-4e6f-9a0c-7d3e1b5f8a24"

// FenceMode is the last component-authorization mode published to the fence.
type FenceMode string

const (
	// FenceEnforce means the current epoch was activated under enforce mode.
	FenceEnforce FenceMode = "enforce"
	// FenceNonEnforce means a UCP published that it serves outside enforce
	// mode. It is a latch: it never expires, and only an operator confirmation
	// of its token ends it.
	FenceNonEnforce FenceMode = "nonEnforce"
)

// ModeFence is the durable mode fence. NonEnforceToken is set only in
// non-enforce mode; it is fresh and random for every publication.
type ModeFence struct {
	ID              string    `json:"id"`
	Epoch           uint64    `json:"epoch"`
	Mode            FenceMode `json:"mode"`
	NonEnforceToken string    `json:"nonEnforceToken,omitempty"`
}

var (
	// ErrInventoryFenced means an inventory owner is not deletable because UCP
	// served outside enforce mode after its create was prepared, or because no
	// enforce epoch is active now.
	ErrInventoryFenced = errors.New("execution inventory: the owner was fenced by a component-authorization mode change")

	// ErrNonEnforceActive means a UCP published non-enforce service and no
	// operator has confirmed, with its token, that every such UCP stopped.
	ErrNonEnforceActive = errors.New("execution mode fence: a process served outside enforce mode and its stop is not confirmed")

	// ErrFenceUnavailable means the mode fence could not be read or is
	// malformed, so an owner's fence epoch cannot be checked. It is an
	// unavailable check, never a scope decision.
	ErrFenceUnavailable = errors.New("execution mode fence is unavailable")
)

// NonEnforceActiveError is ErrNonEnforceActive with the latch an operator
// must confirm. The token is not a secret: it only proves that the operator
// observed this publication, so a confirmation cannot be staged for a later
// one.
type NonEnforceActiveError struct {
	Epoch uint64
	Token string
}

func (e *NonEnforceActiveError) Error() string {
	return fmt.Sprintf("%s (epoch %d, token %s)", ErrNonEnforceActive.Error(), e.Epoch, e.Token)
}

func (e *NonEnforceActiveError) Unwrap() error { return ErrNonEnforceActive }

// FenceKey returns the storage key of the mode fence.
func FenceKey() string {
	k, _ := key(FenceType, fenceID)
	return k
}

// fenceAttempts bounds conditional retries; each failed attempt means a
// concurrent transition succeeded.
const fenceAttempts = 32

// Validate checks the stored fence shape.
func (f ModeFence) Validate() error {
	switch {
	case f.ID != fenceID:
		return fenceInvalid("ID is not the mode fence ID")
	case f.Epoch == 0:
		return fenceInvalid("epoch is zero")
	case f.Mode == FenceEnforce && f.NonEnforceToken == "":
		return nil
	case f.Mode == FenceNonEnforce && validToken(f.NonEnforceToken):
		return nil
	}
	return fenceInvalid("mode or non-enforce token is invalid")
}

func validToken(token string) bool {
	parsed, err := uuid.Parse(token)
	return err == nil && parsed.String() == token
}

// ReadModeFence returns the stored fence and its ETag. A missing fence is
// database.ErrNotFound and a malformed one, including one without an ETag,
// database.ErrInvalid: an empty ETag would make a transition's conditional
// write unconditional.
func ReadModeFence(ctx context.Context, db database.Client) (*ModeFence, string, error) {
	obj, err := db.Get(ctx, FenceKey())
	if err != nil {
		return nil, "", fmt.Errorf("read execution mode fence: %w", err)
	}
	if obj.ETag == "" {
		return nil, "", fenceInvalid("the stored fence has no ETag")
	}
	var fence ModeFence
	if err := decode(obj.Data, &fence); err != nil {
		return nil, "", fenceInvalid("decode: " + err.Error())
	}
	if err := fence.Validate(); err != nil {
		return nil, "", err
	}
	return &fence, obj.ETag, nil
}

// FenceEpoch returns the stored epoch and whether it is an active enforce
// epoch. A missing fence is epoch zero and not enforcing.
func FenceEpoch(ctx context.Context, db database.Client) (uint64, bool, error) {
	fence, _, err := ReadModeFence(ctx, db)
	if errors.Is(err, &database.ErrNotFound{}) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return fence.Epoch, fence.Mode == FenceEnforce, nil
}

// CheckOwnerFence returns ErrInventoryFenced unless out was prepared in the
// active enforce epoch. Callers read the inventory entry before calling it, so
// a fence change after that read is seen here. A fence that cannot be read or
// is malformed is ErrFenceUnavailable, wrapping the cause.
func CheckOwnerFence(ctx context.Context, db database.Client, out *OwnedOutput) error {
	epoch, enforcing, err := FenceEpoch(ctx, db)
	switch {
	case err != nil:
		return fmt.Errorf("%w: %w", ErrFenceUnavailable, err)
	case !enforcing:
		return fmt.Errorf("%w: no enforce epoch is active", ErrInventoryFenced)
	case out == nil || out.FenceEpoch != epoch:
		return ErrInventoryFenced
	}
	return nil
}

// PublishNonEnforce latches, before UCP serves outside enforce mode, that it
// does so. UCP is its only caller: resource providers are fenced by credential
// revocation, not by publishing. It always advances the epoch, ending any
// enforce epoch, and stores a fresh token that replaces any earlier one, so no
// confirmation made before it can end it. The latch never expires, so it needs
// no renewal; republishing would only replace the token to confirm. It returns
// the published fence; on error the caller must not serve, and the latch may
// still have been committed, which only keeps enforce closed.
func PublishNonEnforce(ctx context.Context, db database.Client) (*ModeFence, error) {
	for range fenceAttempts {
		fence, etag, err := ReadModeFence(ctx, db)
		next := ModeFence{ID: fenceID, Epoch: 1, Mode: FenceNonEnforce, NonEnforceToken: uuid.NewString()}
		switch {
		case errors.Is(err, &database.ErrNotFound{}):
			err = saveFence(ctx, db, next, database.WithCreateOnly())
		case err != nil:
			return nil, err
		default:
			next.Epoch = fence.Epoch + 1
			err = saveFence(ctx, db, next, database.WithETag(etag))
		}
		if err == nil {
			return &next, nil
		}
		if !fenceRetryable(err) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("publish non-enforce mode: %w", &database.ErrConcurrency{})
}

// ActivateEnforce returns the active enforce epoch. It creates epoch 1 when no
// fence exists and reuses an enforce epoch. A non-enforce latch ends only when
// confirmation equals its token; the operator supplies it after every UCP that
// served outside enforce mode has stopped and the work it forwarded finished.
// Activation then starts a new epoch, which fences every owner prepared before
// it. Otherwise it returns a *NonEnforceActiveError. It writes only when it
// starts an epoch.
//
// It does not check resource provider credentials. Integration must call it
// only after every direct provider write path is revoked; the provider
// revocation gate wraps it and calls it only after its live checks pass.
func ActivateEnforce(ctx context.Context, db database.Client, confirmation string) (uint64, error) {
	for range fenceAttempts {
		fence, etag, err := ReadModeFence(ctx, db)
		next := ModeFence{ID: fenceID, Epoch: 1, Mode: FenceEnforce}
		switch {
		case errors.Is(err, &database.ErrNotFound{}):
			err = saveFence(ctx, db, next, database.WithCreateOnly())
		case err != nil:
			return 0, err
		case fence.Mode == FenceEnforce:
			return fence.Epoch, nil
		case confirmation == "" || confirmation != fence.NonEnforceToken:
			return 0, &NonEnforceActiveError{Epoch: fence.Epoch, Token: fence.NonEnforceToken}
		default:
			next.Epoch = fence.Epoch + 1
			err = saveFence(ctx, db, next, database.WithETag(etag))
		}
		if err == nil {
			return next.Epoch, nil
		}
		if !fenceRetryable(err) {
			return 0, err
		}
	}
	return 0, fmt.Errorf("activate enforce mode: %w", &database.ErrConcurrency{})
}

func saveFence(ctx context.Context, db database.Client, fence ModeFence, opt database.SaveOptions) error {
	err := db.Save(ctx, &database.Object{Metadata: database.Metadata{ID: FenceKey()}, Data: fence}, opt)
	if err != nil {
		return fmt.Errorf("save execution mode fence: %w", err)
	}
	return nil
}

// fenceRetryable is true for a lost conditional write. A nil error is not
// retryable, so callers stop.
func fenceRetryable(err error) bool {
	return errors.Is(err, &database.ErrConcurrency{}) || errors.Is(err, &database.ErrNotFound{})
}

func fenceInvalid(message string) error {
	return &database.ErrInvalid{Message: "execution mode fence: " + message}
}
