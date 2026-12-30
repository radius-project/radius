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

package rest

import (
	"context"
	"fmt"
	"time"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

var _ cloudresource.Finder = (*Handler)(nil)

// FindClockSkew is how far the cloud's clock may be behind UCP's. A match made less than this before UCP saved its
// intent to create may be the lost create's or an older resource, so Find can't tell, and says so.
var FindClockSkew = 2 * time.Minute

// Find looks for the resource a create made when UCP lost its reply: it lists the scope and matches the api block's
// find field. One match made after UCP saved its intent to create is the create's; none means the create made
// nothing. Several matches, or one made around that time, are an error, so UCP never makes a second resource.
func (h *Handler) Find(ctx context.Context, request cloudresource.CreateRequest) (string, error) {
	find := h.api().Find
	if find == nil {
		return "", fmt.Errorf("the type %s has no find setting", h.schema.TypeName)
	}
	var want any
	if find.Field != "" {
		if want = request.Properties[find.Field]; want == nil {
			return "", fmt.Errorf("the template doesn't set %s, which finds the resource", find.Field)
		}
	}
	resources, err := h.listIn(ctx, h.valuesOf(request.Scope, "", request.Properties))
	if err != nil {
		return "", err
	}
	after, unsure := []string{}, 0
	for _, r := range resources {
		if find.Field != "" && fmt.Sprint(r.Properties[find.Field]) != fmt.Sprint(want) {
			continue
		}
		createdAt, _ := fieldAt(r.Properties, find.CreatedField)
		created, err := time.Parse(time.RFC3339Nano, fmt.Sprint(createdAt))
		switch {
		case err != nil || request.IntentAt.IsZero():
			unsure++
		case !created.Before(request.IntentAt):
			after = append(after, r.Identifier)
		case created.After(request.IntentAt.Add(-FindClockSkew)):
			unsure++
		default:
			// Made well before the create was intended, so it's another resource with the same value.
		}
	}
	switch {
	case len(after) == 0 && unsure == 0:
		return "", nil
	case len(after) == 1 && unsure == 0:
		return after[0], nil
	}
	if find.Field == "" {
		return "", fmt.Errorf("%d resources may be the create's", len(after)+unsure)
	}
	return "", fmt.Errorf("%d resources have %s %q and may be the create's", len(after)+unsure, find.Field, fmt.Sprint(want))
}
