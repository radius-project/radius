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

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
)

// ErrStalePolicyGeneration is model.ErrStalePolicyGeneration.
var ErrStalePolicyGeneration = model.ErrStalePolicyGeneration

// policyGenerationAttempts bounds conditional retries; each failed attempt
// means a concurrent advance succeeded.
const policyGenerationAttempts = 32

// AdvancePolicyGenerationFrom atomically moves the persisted controller
// policy generation from expected to next and returns next. It succeeds only
// when the current generation is expected (0 if never advanced); otherwise it
// changes nothing and returns the current generation with an error wrapping
// ErrStalePolicyGeneration. Success is never a no-op, so of several publishers
// that read the same generation exactly one wins. next must be in
// [1, model.MaxPolicyGeneration] and greater than expected, or the call fails
// with database.ErrInvalid. The write is conditional on the read ETag, or
// create-only, so it is atomic on every backend.
//
// The controller host advances the generation before it publishes a changed
// namespace policy and calls RevokeNamespace. Every source-bound record
// issued under an older generation is then denied at its next operation or
// callback; delete-only records carry no generation and are not affected.
func (s *Store) AdvancePolicyGenerationFrom(ctx context.Context, expected, next uint64) (uint64, error) {
	if !model.ValidPolicyGeneration(next) || next <= expected {
		return 0, invalid(fmt.Sprintf("execution policy generation %d is not an increase from %d within [1, %d]",
			next, expected, model.MaxPolicyGeneration))
	}
	current, etag, err := model.ReadPolicyGeneration(ctx, s.db)
	var option database.SaveOptions = database.WithETag(etag)
	switch {
	case errors.Is(err, &database.ErrNotFound{}):
		current, option = 0, database.WithCreateOnly()
	case err != nil:
		return 0, err
	}
	if current != expected {
		return current, fmt.Errorf("%w: expected %d, current %d", ErrStalePolicyGeneration, expected, current)
	}
	stored := model.NewPolicyGeneration(next)
	_, err = s.save(ctx, model.PolicyGenerationKey(), &stored, option)
	if err == nil {
		return next, nil
	}
	if !errors.Is(err, &database.ErrConcurrency{}) && !errors.Is(err, &database.ErrNotFound{}) {
		return 0, err
	}
	// Another publisher changed the generation since it was read.
	current, readErr := s.PolicyGeneration(ctx)
	if readErr != nil {
		return 0, errors.Join(fmt.Errorf("%w: expected %d", ErrStalePolicyGeneration, expected), readErr)
	}
	return current, fmt.Errorf("%w: expected %d, current %d", ErrStalePolicyGeneration, expected, current)
}

// AdvancePolicyGeneration moves the persisted controller policy generation
// forward to generation, in [1, model.MaxPolicyGeneration], and returns the
// current generation. Advancing to the current value is a no-op; a lower value
// changes nothing and fails with ErrStalePolicyGeneration. Because the no-op
// succeeds, use it only with a single publisher; concurrent publishers must
// use AdvancePolicyGenerationFrom.
func (s *Store) AdvancePolicyGeneration(ctx context.Context, generation uint64) (uint64, error) {
	if !model.ValidPolicyGeneration(generation) {
		return 0, invalid("execution policy generation is out of range")
	}
	for range policyGenerationAttempts {
		current, err := s.PolicyGeneration(ctx)
		switch {
		case err != nil:
			return 0, err
		case generation == current:
			return current, nil
		case generation < current:
			return current, fmt.Errorf("%w: requested %d, current %d", ErrStalePolicyGeneration, generation, current)
		}
		current, err = s.AdvancePolicyGenerationFrom(ctx, current, generation)
		if !errors.Is(err, ErrStalePolicyGeneration) {
			return current, err
		}
	}
	return 0, fmt.Errorf("advance execution policy generation: %w", &database.ErrConcurrency{})
}

// PolicyGeneration returns the persisted controller policy generation, or 0
// if none was ever advanced. Generation 0 admits no policy-bound record.
func (s *Store) PolicyGeneration(ctx context.Context) (uint64, error) {
	current, _, err := model.ReadPolicyGeneration(ctx, s.db)
	if errors.Is(err, &database.ErrNotFound{}) {
		return 0, nil
	}
	return current, err
}

// checkPolicyGeneration denies r when it is policy-bound and not issued under
// the current generation. A stale record wraps both ErrStalePolicyGeneration
// and ErrNotActive, so callers end or cancel work as for an ended record. A
// failed read is returned unwrapped and denies as unavailable.
func (s *Store) checkPolicyGeneration(ctx context.Context, r *model.Record) error {
	if !model.PolicyBound(r.Approval) {
		return nil
	}
	current, err := s.PolicyGeneration(ctx)
	if err != nil {
		return err
	}
	if err := model.CheckPolicyGeneration(r, current); err != nil {
		return fmt.Errorf("%w: %w", ErrNotActive, err)
	}
	return nil
}
