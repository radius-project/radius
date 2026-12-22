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
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// controllerGroupAPIVersion is the UCP API version recorded on a resource
// group that issuance creates, matching the controller's own group PUT.
const controllerGroupAPIVersion = "2023-10-01-preview"

// groupEnsurer creates a source's mapped Radius resource group. Issuance calls
// it only after the namespace mapping admits that exact group. authorize runs
// only when the group is missing, before it is written.
type groupEnsurer interface {
	Ensure(ctx context.Context, scope string, authorize func(context.Context, string) error) error
	// Preview runs Ensure's checks, including authorize for a missing group,
	// without writing.
	Preview(ctx context.Context, scope string, authorize func(context.Context, string) error) error
}

// controllerGroups creates a missing Radius resource group the way UCP's
// resource group PUT does. The PUT has no update filters, so a create-only
// save of the same data model is equivalent. It never overwrites a group.
type controllerGroups struct {
	db database.Client
}

func (g controllerGroups) Ensure(ctx context.Context, scope string, authorize func(context.Context, string) error) error {
	id, missing, err := g.check(ctx, scope, authorize)
	if err != nil || !missing {
		return err
	}
	group := &datamodel.ResourceGroup{BaseResource: v1.BaseResource{
		TrackedResource: v1.TrackedResource{
			ID: id.String(), Name: id.Name(), Type: datamodel.ResourceGroupResourceType,
			Location: v1.LocationGlobal, Tags: map[string]string{},
		},
		InternalMetadata: v1.InternalMetadata{
			CreatedAPIVersion: controllerGroupAPIVersion, UpdatedAPIVersion: controllerGroupAPIVersion,
			AsyncProvisioningState: v1.ProvisioningStateSucceeded,
		},
	}}
	err = g.db.Save(ctx, &database.Object{Metadata: database.Metadata{ID: id.String()}, Data: group}, database.WithCreateOnly())
	if !errors.Is(err, &database.ErrConcurrency{}) {
		return err
	}
	// A concurrent PUT may have created it first; never overwrite that group,
	// but require that it exists.
	_, err = g.db.Get(ctx, id.String())
	return err
}

func (g controllerGroups) Preview(ctx context.Context, scope string, authorize func(context.Context, string) error) error {
	_, _, err := g.check(ctx, scope, authorize)
	return err
}

// check validates scope and, when its group is missing, runs authorize.
func (g controllerGroups) check(ctx context.Context, scope string, authorize func(context.Context, string) error) (resources.ID, bool, error) {
	id, err := resources.ParseScope(scope)
	segments := id.ScopeSegments()
	if err != nil || len(segments) != 2 || !strings.EqualFold(segments[0].Type, "radius") ||
		!strings.EqualFold(segments[1].Type, "resourceGroups") || segments[0].Name == "" || segments[1].Name == "" {
		return resources.ID{}, false, fmt.Errorf("controller source scope %q is not a Radius resource group", scope)
	}
	if _, err := g.db.Get(ctx, id.String()); err == nil {
		return id, false, nil
	} else if !errors.Is(err, &database.ErrNotFound{}) {
		return resources.ID{}, false, err
	}
	return id, true, authorize(ctx, id.String())
}
