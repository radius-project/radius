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

package controller

import (
	"context"

	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/components/database"
)

// InertDeleteController is the async operation controller to perform DELETE processing on
// dynamic resources not deployed using recipes.
type InertDeleteController struct {
	ctrl.BaseController
}

// NewInertDeleteController creates a new InertDeleteController.
func NewInertDeleteController(opts ctrl.Options) (ctrl.Controller, error) {
	return &InertDeleteController{
		BaseController: ctrl.NewBaseAsyncController(opts),
	}, nil
}

// Run executes the deletion of a dynamic resource from the database. It implements
// the async controller interface and returns an error if the deletion fails.
func (c *InertDeleteController) Run(ctx context.Context, request *ctrl.Request) (ctrl.Result, error) {
	store, err := c.Store(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	obj, err := store.Get(ctx, request.ResourceID)
	if err != nil {
		return ctrl.Result{}, err
	}
	err = store.Delete(ctx, request.ResourceID, database.WithETag(obj.ETag))
	if err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}
