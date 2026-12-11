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
	"strings"
	"time"

	"github.com/google/uuid"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
)

// recipeOutputType indexes the Radius-plane resources recipes wrote by
// resource ID. Each entry names the resource whose recipe last wrote it, so
// that resource's provider may delete it while it holds that resource's
// direct delete (see Runtime.bindRecipeOutputDelete).
const recipeOutputType = "UCP.Internal/executionRecipeOutputs"

var recipeOutputNamespace = uuid.MustParse("3c8e51a7-94d2-4b6f-a0e3-7d15c29b84f6")

// recipeOutput records that the recipe of Owner wrote ResourceID under the
// recipe record RecordID. IDs are stored in lower case.
type recipeOutput struct {
	ResourceID string    `json:"resourceId"`
	Owner      string    `json:"owner"`
	RecordID   string    `json:"recordId"`
	RecordedAt time.Time `json:"recordedAt"`
}

func recipeOutputKey(resourceID string) string {
	return model.RootScope + "/providers/" + recipeOutputType + "/" +
		uuid.NewSHA1(recipeOutputNamespace, []byte(strings.ToLower(resourceID))).String()
}

// recordRecipeOutput records out before its write is forwarded, so a write
// whose outcome is unknown can still be cleaned up. The last recipe to write
// a resource owns its entry.
func (s *Store) recordRecipeOutput(ctx context.Context, out recipeOutput) error {
	out.ResourceID, out.Owner = strings.ToLower(out.ResourceID), strings.ToLower(out.Owner)
	key := recipeOutputKey(out.ResourceID)
	for range cancelAttempts {
		option := database.WithCreateOnly()
		obj, err := s.db.Get(ctx, key)
		switch {
		case errors.Is(err, &database.ErrNotFound{}):
		case err != nil:
			return err
		default:
			var current recipeOutput
			if err := obj.As(&current); err != nil {
				return err
			}
			if current.ResourceID == out.ResourceID && current.Owner == out.Owner {
				return nil
			}
			option = database.WithETag(obj.ETag)
		}
		_, err = s.save(ctx, key, &out, option)
		if err == nil || !retryable(err) {
			return err
		}
	}
	return &database.ErrConcurrency{}
}

// readRecipeOutput returns the entry of resourceID, or nil when no recipe
// output was recorded for it.
func (s *Store) readRecipeOutput(ctx context.Context, resourceID string) (*recipeOutput, error) {
	obj, err := s.db.Get(ctx, recipeOutputKey(resourceID))
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out recipeOutput
	if err := obj.As(&out); err != nil {
		return nil, err
	}
	if out.ResourceID != strings.ToLower(resourceID) {
		return nil, nil
	}
	return &out, nil
}

// removeRecipeOutput removes resourceID's entry while owner still owns it. An
// entry a later recipe rewrote is kept for that recipe's owner.
func (s *Store) removeRecipeOutput(ctx context.Context, resourceID, owner string) error {
	key := recipeOutputKey(resourceID)
	obj, err := s.db.Get(ctx, key)
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil
	}
	if err != nil {
		return err
	}
	var out recipeOutput
	if err := obj.As(&out); err != nil {
		return err
	}
	if out.Owner != strings.ToLower(owner) {
		return nil
	}
	err = s.db.Delete(ctx, key, database.WithETag(obj.ETag))
	if err != nil && !retryable(err) {
		return err
	}
	return nil
}
