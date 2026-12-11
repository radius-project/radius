/*
Copyright 2023 The Radius Authors.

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

package resourceproviders

import (
	"context"

	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
)

var (
	_ ctrl.Controller       = (*APIVersionDeleteController)(nil)
	_ ctrl.OwnershipChecker = (*APIVersionDeleteController)(nil)
)

// APIVersionDeleteController is the async operation controller to perform DELETE operations on API versions.
type APIVersionDeleteController struct {
	ctrl.BaseController
	deleteOwnership
}

// Run implements the controller interface.
func (c *APIVersionDeleteController) Run(ctx context.Context, request *ctrl.Request) (ctrl.Result, error) {
	return deleteSummaryChild(ctx, c.DatabaseClient(), &c.deleteOwnership, request, apiVersionSummaryEntry, nil)
}
