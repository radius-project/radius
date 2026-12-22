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

package execution

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
)

// ControllerDeletePath is the controller source deletion route under BasePath.
const ControllerDeletePath = "/sources/delete"

// The deletion wire types are shared with the controller.
type (
	ControllerDeleteRequest  = kubeauthz.SourceDeleteRequest
	ControllerDeleteResponse = kubeauthz.SourceDeleteResponse
)

// controllerDeleter is the controller host's source deletion surface.
type controllerDeleter interface {
	DeleteSource(ctx context.Context, req *http.Request, source model.ObjectKey, activate func(context.Context) error) (bool, error)
	PreviewSourceDeletion(ctx context.Context, req *http.Request, source model.ObjectKey) error
	ReleaseVanishedSource(ctx context.Context, req *http.Request, source model.ObjectKey, activate func(context.Context) error) error
	PreviewVanishedSource(ctx context.Context, req *http.Request, source model.ObjectKey) error
}

// MountControllerDeletion installs the controller source deletion route beside
// issuance. Each call advances UCP's durable deletion lifecycle for the live
// terminating source by at most one step.
func MountControllerDeletion(router chi.Router, pathBase string, runtime *Runtime, host *ControllerHost) {
	var deleter controllerDeleter
	if host != nil {
		deleter = host
	}
	router.Post(pathBase+BasePath+ControllerDeletePath, controllerDeleteHandler(runtime, deleter))
}

func controllerDeleteHandler(runtime *Runtime, deleter controllerDeleter) http.HandlerFunc {
	return controllerRoute(runtime, func(ctx context.Context, req *http.Request, mode authz.Mode, body []byte, activate func(context.Context) error) (ControllerDeleteResponse, error) {
		var in ControllerDeleteRequest
		if err := decode(body, &in); err != nil {
			return ControllerDeleteResponse{}, err
		}
		source := model.ObjectKey{Group: "radapp.io", Kind: "DeploymentTemplate", Namespace: in.Source.Namespace, Name: in.Source.Name, UID: in.Source.UID}
		if source.Namespace == "" || source.Name == "" || source.UID == "" {
			return ControllerDeleteResponse{}, badRequest(errors.New("source namespace, name and uid are required"))
		}
		if deleter == nil {
			return ControllerDeleteResponse{}, ErrControllerAuthorityUnavailable
		}
		if in.Preview || mode != authz.ModeEnforce {
			preview := deleter.PreviewSourceDeletion
			if in.Vanished {
				preview = deleter.PreviewVanishedSource
			}
			if err := preview(ctx, req, source); err != nil {
				return ControllerDeleteResponse{}, err
			}
			return ControllerDeleteResponse{DryRun: true}, nil
		}
		if in.Vanished {
			if err := deleter.ReleaseVanishedSource(ctx, req, source, activate); err != nil {
				return ControllerDeleteResponse{}, err
			}
			return ControllerDeleteResponse{Released: true}, nil
		}
		forced := &forcedOutputs{}
		released, err := deleter.DeleteSource(withForcedOutputs(ctx, forced), req, source, activate)
		if err != nil {
			return ControllerDeleteResponse{}, err
		}
		return ControllerDeleteResponse{Released: released, ForcedOutputs: forced.ids}, nil
	})
}

// verifiedAuthority returns the controller authority once the caller is
// verified as the controller component.
func (h *ControllerHost) verifiedAuthority(ctx context.Context, req *http.Request) (*ControllerAuthority, error) {
	authority, err := h.Authority()
	if err != nil {
		return nil, err
	}
	if _, ok := (controllerIdentities{component: authority.component}).Component(ctx); !ok {
		return nil, denial(v1.CodeInvalidAuthenticationInfo, req, nil)
	}
	return authority, nil
}

// activatedAuthority runs activate only after the caller is verified as the
// controller.
func (h *ControllerHost) activatedAuthority(ctx context.Context, req *http.Request, activate func(context.Context) error) (*ControllerAuthority, error) {
	authority, err := h.verifiedAuthority(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := activate(ctx); err != nil {
		return nil, err
	}
	return authority, nil
}

// DeleteSource advances the durable deletion lifecycle of the verified
// controller's terminating source by one step. It reports true only when UCP
// holds FinalizerReady for that exact source UID. activate runs only after the
// caller is verified as the controller.
func (h *ControllerHost) DeleteSource(ctx context.Context, req *http.Request, source model.ObjectKey, activate func(context.Context) error) (bool, error) {
	authority, err := h.activatedAuthority(ctx, req, activate)
	if err != nil {
		return false, err
	}
	return authority.ReconcileSourceDeletion(ctx, req, source, h.deletions)
}

// PreviewSourceDeletion performs DryRun's caller and terminating-source checks
// without changing any record, inventory or marker. It grants nothing; a
// successful preview is recorded in the host's PreviewCoverage.
func (h *ControllerHost) PreviewSourceDeletion(ctx context.Context, req *http.Request, source model.ObjectKey) error {
	authority, err := h.verifiedAuthority(ctx, req)
	if err != nil {
		return err
	}
	if source.Group != "radapp.io" || source.Kind != "DeploymentTemplate" {
		return denial(v1.CodeGrantScopeExceeded, req, fmt.Errorf("unsupported controller source type"))
	}
	if _, err := authority.readDeletingSource(ctx, req, source); err != nil {
		return err
	}
	// The source's output DELETEs that follow are what enforce's deletion
	// lifecycle would delete; record that for dryRun (see PreviewCoverage).
	authority.coverage.add(previewEntry{deleting: source.UID})
	return nil
}

// ReleaseVanishedSource confirms that UCP holds no unsettled work or recorded
// outputs for the verified controller's source that no longer exists, so the
// controller may remove the finalizer of a tracker that source controlled.
// activate runs only after the caller is verified as the controller.
func (h *ControllerHost) ReleaseVanishedSource(ctx context.Context, req *http.Request, source model.ObjectKey, activate func(context.Context) error) error {
	authority, err := h.activatedAuthority(ctx, req, activate)
	if err != nil {
		return err
	}
	return authority.ConfirmVanishedSource(ctx, req, source, h.deletions)
}

// PreviewVanishedSource performs DryRun's caller and absence checks without
// reading or changing UCP's store. It grants nothing.
func (h *ControllerHost) PreviewVanishedSource(ctx context.Context, req *http.Request, source model.ObjectKey) error {
	authority, err := h.verifiedAuthority(ctx, req)
	if err != nil {
		return err
	}
	_, err = authority.readVanishedSource(ctx, req, source)
	return err
}
