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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type fakeDeleter struct {
	released bool
	err      error
	deletes  int
	previews int
	source   model.ObjectKey
	activate bool
	// forced is reported as this step's forced output deletes.
	forced []string

	vanished, vanishedPreviews int
}

func (f *fakeDeleter) call(ctx context.Context, count *int, source model.ObjectKey, activate func(context.Context) error) error {
	*count++
	f.source = source
	if f.activate && activate != nil {
		if err := activate(ctx); err != nil {
			return err
		}
	}
	return f.err
}

func (f *fakeDeleter) DeleteSource(ctx context.Context, _ *http.Request, source model.ObjectKey, activate func(context.Context) error) (bool, error) {
	if err := f.call(ctx, &f.deletes, source, activate); err != nil {
		return false, err
	}
	if collector, ok := ctx.Value(forcedOutputsKey{}).(*forcedOutputs); ok {
		collector.ids = append(collector.ids, f.forced...)
	}
	return f.released, nil
}

func (f *fakeDeleter) PreviewSourceDeletion(ctx context.Context, _ *http.Request, source model.ObjectKey) error {
	return f.call(ctx, &f.previews, source, nil)
}

func (f *fakeDeleter) ReleaseVanishedSource(ctx context.Context, _ *http.Request, source model.ObjectKey, activate func(context.Context) error) error {
	return f.call(ctx, &f.vanished, source, activate)
}

func (f *fakeDeleter) PreviewVanishedSource(ctx context.Context, _ *http.Request, source model.ObjectKey) error {
	return f.call(ctx, &f.vanishedPreviews, source, nil)
}

func deleteBody(t *testing.T, request ControllerDeleteRequest) string {
	t.Helper()
	data, err := json.Marshal(request)
	require.NoError(t, err)
	return string(data)
}

var c8Source = ControllerIssueSource{Namespace: "team-a", Name: "web", UID: sourceUID}

func controllerDeleteRequest(ctx context.Context, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, issuePathBase+BasePath+ControllerDeletePath+"?api-version="+APIVersion, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req.WithContext(ctx)
}

func serveDelete(t *testing.T, runtime *Runtime, deleter controllerDeleter, req *http.Request) (*httptest.ResponseRecorder, ControllerDeleteResponse) {
	t.Helper()
	recorder := httptest.NewRecorder()
	controllerDeleteHandler(runtime, deleter).ServeHTTP(recorder, req)
	var out ControllerDeleteResponse
	if recorder.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &out))
	}
	return recorder, out
}

func TestControllerDeleteRoute(t *testing.T) {
	enforce := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce})
	t.Run("enforce reports one lifecycle step", func(t *testing.T) {
		for _, released := range []bool{false, true} {
			deleter := &fakeDeleter{released: released}
			recorder, out := serveDelete(t, enforce, deleter, controllerDeleteRequest(controllerCtx(t.Context()), deleteBody(t, ControllerDeleteRequest{Source: c8Source})))
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.Equal(t, ControllerDeleteResponse{Released: released}, out)
			require.Equal(t, model.ObjectKey{Group: "radapp.io", Kind: "DeploymentTemplate", Namespace: "team-a", Name: "web", UID: sourceUID}, deleter.source)
		}
	})
	t.Run("enforce reports the step's forced output deletes", func(t *testing.T) {
		deleter := &fakeDeleter{forced: []string{ownedResource}}
		recorder, out := serveDelete(t, enforce, deleter, controllerDeleteRequest(controllerCtx(t.Context()), deleteBody(t, ControllerDeleteRequest{Source: c8Source})))
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		require.Equal(t, ControllerDeleteResponse{ForcedOutputs: []string{ownedResource}}, out)
	})
	// A DryRun server, or a Preview request on any server, only previews.
	for _, tc := range []struct {
		mode              authz.Mode
		preview, vanished bool
	}{
		{mode: authz.ModeDryRun}, {mode: authz.ModeDryRun, vanished: true},
		{mode: authz.ModeEnforce, preview: true}, {mode: authz.ModeEnforce, preview: true, vanished: true},
	} {
		t.Run(fmt.Sprintf("%s preview=%t vanished=%t", tc.mode, tc.preview, tc.vanished), func(t *testing.T) {
			deleter := &fakeDeleter{released: true}
			recorder, out := serveDelete(t, NewRuntime(RuntimeOptions{ComponentMode: tc.mode}), deleter,
				controllerDeleteRequest(controllerCtx(t.Context()), deleteBody(t, ControllerDeleteRequest{Source: c8Source, Vanished: tc.vanished, Preview: tc.preview})))
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.Equal(t, ControllerDeleteResponse{DryRun: true}, out)
			require.Equal(t, map[bool][2]int{false: {1, 0}, true: {0, 1}}[tc.vanished], [2]int{deleter.previews, deleter.vanishedPreviews})
			require.Zero(t, deleter.deletes+deleter.vanished)
		})
	}
	wrongVersion := controllerDeleteRequest(controllerCtx(t.Context()), deleteBody(t, ControllerDeleteRequest{Source: c8Source}))
	wrongVersion.URL.RawQuery = "api-version=2023-10-01-preview"
	for name, req := range map[string]*http.Request{
		"missing uid":       controllerDeleteRequest(controllerCtx(t.Context()), deleteBody(t, ControllerDeleteRequest{Source: ControllerIssueSource{Namespace: "team-a", Name: "web"}})),
		"unknown field":     controllerDeleteRequest(controllerCtx(t.Context()), `{"source":{"namespace":"team-a","name":"web","uid":"`+sourceUID+`"},"outputs":["x"]}`),
		"not json":          controllerDeleteRequest(controllerCtx(t.Context()), `{`),
		"too large":         controllerDeleteRequest(controllerCtx(t.Context()), strings.Repeat(" ", int(maxRequestBytes)+1)),
		"wrong api version": wrongVersion,
	} {
		t.Run(name, func(t *testing.T) {
			deleter := &fakeDeleter{released: true}
			recorder, _ := serveDelete(t, enforce, deleter, req)
			require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
			require.Zero(t, deleter.deletes)
		})
	}
	for name, tt := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"source changed": {deny(v1.CodeExecutionRecordNotActive, http.MethodPost, ControllerDeletePath, model.ErrSourceChanged), http.StatusForbidden, v1.CodeExecutionRecordNotActive},
		"unavailable":    {ErrControllerAuthorityUnavailable, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable},
		"pending":        {deny(v1.CodeAuthorizationUnavailable, http.MethodPost, ControllerDeletePath, errSourceDeletionPending), http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable},
	} {
		// A DryRun server's preview reports the host's denial the same way.
		for _, runtime := range []*Runtime{enforce, NewRuntime(RuntimeOptions{ComponentMode: authz.ModeDryRun})} {
			t.Run(name+"/"+string(runtime.Mode()), func(t *testing.T) {
				recorder, _ := serveDelete(t, runtime, &fakeDeleter{err: tt.err, released: true}, controllerDeleteRequest(controllerCtx(t.Context()), deleteBody(t, ControllerDeleteRequest{Source: c8Source})))
				require.Equal(t, tt.status, recorder.Code, recorder.Body.String())
				require.Equal(t, tt.code, issueErrorCode(t, recorder))
			})
		}
	}
	t.Run("refusal cause is logged", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		ctx := logr.NewContext(controllerCtx(t.Context()), zapr.NewLogger(zap.New(core)))
		cause := fmt.Errorf("%w: record rec-1 is still active", errSourceDeletionPending)
		deleter := &fakeDeleter{err: deny(v1.CodeAuthorizationUnavailable, http.MethodPost, ControllerDeletePath, cause)}
		recorder, _ := serveDelete(t, enforce, deleter, controllerDeleteRequest(ctx, deleteBody(t, ControllerDeleteRequest{Source: c8Source})))
		require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
		require.NotContains(t, recorder.Body.String(), "rec-1", "the cause stays out of the response")
		refusals := logs.FilterMessage("Controller execution request refused").All()
		require.Len(t, refusals, 1)
		require.Contains(t, refusals[0].ContextMap()["reason"], "record rec-1 is still active")
	})
	t.Run("vanished source", func(t *testing.T) {
		vanished := func(t *testing.T) string {
			return deleteBody(t, ControllerDeleteRequest{Source: c8Source, Vanished: true})
		}
		deleter := &fakeDeleter{}
		recorder, out := serveDelete(t, enforce, deleter, controllerDeleteRequest(controllerCtx(t.Context()), vanished(t)))
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		require.Equal(t, ControllerDeleteResponse{Released: true}, out)
		require.Equal(t, 1, deleter.vanished)
		require.Zero(t, deleter.deletes+deleter.previews+deleter.vanishedPreviews, "a vanished source never starts deletion")

		deleter = &fakeDeleter{err: deny(v1.CodeAuthorizationUnavailable, http.MethodPost, ControllerDeletePath, errSourceDeletionPending)}
		recorder, _ = serveDelete(t, enforce, deleter, controllerDeleteRequest(controllerCtx(t.Context()), vanished(t)))
		require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
	})
	store, _ := fixture(t)
	for name, tc := range map[string]struct {
		runtime *Runtime
		deleter *fakeDeleter
		ctx     context.Context
		status  int
	}{
		"off":                   {nil, &fakeDeleter{}, controllerCtx(t.Context()), http.StatusServiceUnavailable},
		"unverified caller":     {enforce, &fakeDeleter{}, t.Context(), http.StatusUnauthorized},
		"no host":               {enforce, nil, controllerCtx(t.Context()), http.StatusServiceUnavailable},
		"no store":              {enforce, &fakeDeleter{activate: true, released: true}, controllerCtx(t.Context()), http.StatusServiceUnavailable},
		"isolation unavailable": {NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce, Store: store}), &fakeDeleter{activate: true, released: true}, controllerCtx(t.Context()), http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			var deleter controllerDeleter
			if tc.deleter != nil {
				deleter = tc.deleter
			}
			recorder, _ := serveDelete(t, tc.runtime, deleter, controllerDeleteRequest(tc.ctx, deleteBody(t, ControllerDeleteRequest{Source: c8Source})))
			require.Equal(t, tc.status, recorder.Code, recorder.Body.String())
			if tc.deleter != nil && !tc.deleter.activate {
				require.Zero(t, tc.deleter.deletes+tc.deleter.previews, "the host is never reached")
			}
		})
	}
}

func TestMountControllerDeletionBesideIssuance(t *testing.T) {
	router := chi.NewRouter()
	runtime := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce})
	MountControllerIssuance(router, issuePathBase, runtime, nil)
	MountControllerDeletion(router, issuePathBase, runtime, nil)

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, controllerDeleteRequest(controllerCtx(t.Context()), deleteBody(t, ControllerDeleteRequest{Source: c8Source})))
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code, "a missing host is unavailable, not unrouted")

	h, _ := newDeleteHost(t, authz.ModeDryRun)
	hosted := chi.NewRouter()
	MountControllerDeletion(hosted, issuePathBase, NewRuntime(RuntimeOptions{ComponentMode: authz.ModeDryRun}), h)
	recorder = httptest.NewRecorder()
	hosted.ServeHTTP(recorder, controllerDeleteRequest(controllerCtx(t.Context()), deleteBody(t, ControllerDeleteRequest{Source: c8Source})))
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.JSONEq(t, `{"dryRun":true}`, recorder.Body.String(), "the mounted host previews")

	recorder = httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodDelete, issuePathBase+BasePath+ControllerDeletePath, nil))
	require.Equal(t, http.StatusMethodNotAllowed, recorder.Code)
	require.Equal(t, BasePath+ControllerDeletePath, kubeauthz.SourceDeletePath)
}

// hostDeletingSources adds the trusted terminating-source read to the host
// fixture.
type hostDeletingSources struct {
	*hostSourceFixture
	terminating bool
	vanished    bool
	ref         *model.SourceRef
	err         error
}

func (s *hostDeletingSources) CaptureVanishedSource(_ context.Context, key model.ObjectKey) (model.SourceRef, error) {
	if s.err != nil {
		return model.SourceRef{}, s.err
	}
	if !s.vanished || key.Namespace != s.prov.Source.Namespace || key.Name != s.prov.Source.Name {
		return model.SourceRef{}, fmt.Errorf("%w: source still exists", model.ErrSourceChanged)
	}
	if s.ref != nil {
		return *s.ref, nil
	}
	// Any UID other than the live object's is gone.
	ref := s.prov.Ref()
	ref.Source = key
	return ref, nil
}

func (s *hostDeletingSources) CaptureDeletingSource(_ context.Context, key model.ObjectKey) (model.SourceRef, error) {
	if s.err != nil {
		return model.SourceRef{}, s.err
	}
	if !s.terminating || key != s.prov.Source {
		return model.SourceRef{}, fmt.Errorf("%w: source is not terminating", model.ErrSourceChanged)
	}
	if s.ref != nil {
		return *s.ref, nil
	}
	return s.prov.Ref(), nil
}

func newDeleteHost(t *testing.T, mode authz.Mode) (*ControllerHost, *hostDeletingSources) {
	t.Helper()
	store, _ := fixture(t)
	base := newHostSources()
	base.prov = sourceProvenance()
	base.prov.Source.Kind = "DeploymentTemplate"
	sources := &hostDeletingSources{hostSourceFixture: base, terminating: true}
	h := newTestHost(t, store, sources, mode, hostMappings(1))
	require.NoError(t, h.publishWith(t.Context(), store))
	return h, sources
}

func noActivate(context.Context) error { return nil }

func TestControllerHostDeleteSourceReleasesVerifiedEmpty(t *testing.T) {
	h, sources := newDeleteHost(t, authz.ModeEnforce)
	require.IsType(t, fencedStore{}, h.authority.authority.options.Store, "every controller source record passes the deletion fence")
	req := controllerDeleteRequest(controllerCtx(t.Context()), "")
	var released bool
	steps := 0
	for ; !released && steps < 5; steps++ {
		var err error
		released, err = h.DeleteSource(controllerCtx(t.Context()), req, sources.prov.Source, noActivate)
		require.NoError(t, err)
	}
	require.True(t, released)
	require.Equal(t, 3, steps, "revoke+freeze, complete, release")
	released, err := h.DeleteSource(controllerCtx(t.Context()), req, sources.prov.Source, noActivate)
	require.NoError(t, err)
	require.True(t, released, "release is repeatable while the source still exists")

	// The marker fences the exact source's new work.
	a := sourceApproval(sources.prov)
	_, _, err = h.authority.authority.options.Store.CreateSourceRecord(t.Context(), a, policyGeneration(t, h.store, a), time.Time{}, admitAll)
	require.ErrorIs(t, err, ErrSourceDeleting)
}

// Both lifecycle entry points verify the caller before activation and fail
// closed on the trusted read, writing no marker.
func TestControllerHostDeletionFailsClosed(t *testing.T) {
	req := controllerDeleteRequest(controllerCtx(t.Context()), "")
	for name, step := range map[string]func(*ControllerHost, context.Context, model.ObjectKey, func(context.Context) error) error{
		"delete": func(h *ControllerHost, ctx context.Context, source model.ObjectKey, activate func(context.Context) error) error {
			released, err := h.DeleteSource(ctx, req, source, activate)
			require.False(t, released && err != nil)
			return err
		},
		"vanished": func(h *ControllerHost, ctx context.Context, source model.ObjectKey, activate func(context.Context) error) error {
			return h.ReleaseVanishedSource(ctx, req, source, activate)
		},
	} {
		host := func(t *testing.T) (*ControllerHost, *hostDeletingSources) {
			h, sources := newDeleteHost(t, authz.ModeEnforce)
			sources.terminating, sources.vanished = name == "delete", name == "vanished"
			t.Cleanup(func() {
				_, found, err := h.deletions.LoadSourceDeletion(context.Background(), sources.prov.Ref()) //nolint:usetesting // t.Context() is cancelled before cleanup.
				require.NoError(t, err)
				require.False(t, found, "a refused step writes no marker")
			})
			return h, sources
		}
		t.Run(name+"/caller verified before activation", func(t *testing.T) {
			h, sources := host(t)
			activated := false
			requireAuthorityCode(t, step(h, t.Context(), sources.prov.Source, func(context.Context) error { activated = true; return nil }), v1.CodeInvalidAuthenticationInfo)
			require.False(t, activated)
			require.ErrorIs(t, step(h, controllerCtx(t.Context()), sources.prov.Source, func(context.Context) error { return ErrIsolationUnavailable }), ErrIsolationUnavailable)
		})
		t.Run(name+"/live source", func(t *testing.T) {
			h, sources := host(t)
			sources.terminating, sources.vanished = false, false
			requireAuthorityCode(t, step(h, controllerCtx(t.Context()), sources.prov.Source, noActivate), v1.CodeExecutionRecordNotActive)
		})
		t.Run(name+"/reader unavailable", func(t *testing.T) {
			h, sources := host(t)
			sources.err = errors.New("api server unavailable")
			requireAuthorityCode(t, step(h, controllerCtx(t.Context()), sources.prov.Source, noActivate), v1.CodeAuthorizationUnavailable)
		})
		t.Run(name+"/reader returns another source", func(t *testing.T) {
			h, sources := host(t)
			other := sources.prov.Ref()
			other.Source.UID = "12121212-1212-4121-8121-121212121212"
			sources.ref = &other
			requireAuthorityCode(t, step(h, controllerCtx(t.Context()), sources.prov.Source, noActivate), v1.CodeGrantScopeExceeded)
		})
	}
	t.Run("owned output without an executor", func(t *testing.T) {
		h, sources := newDeleteHost(t, authz.ModeEnforce)
		a := sourceApproval(sources.prov)
		a.Submitter = adapterControllerComponent
		c8Owned(t, h.store, a)
		for range 5 {
			released, err := h.DeleteSource(controllerCtx(t.Context()), req, sources.prov.Source, noActivate)
			require.False(t, released, "an owned output never releases without a receipt")
			if err != nil {
				requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
			}
		}
		st := c8Load(t, h.deletions, sources.prov.Ref())
		require.Equal(t, SourceDeletionCleanup, st.Phase)
	})
}

func TestControllerHostPreviewSourceDeletion(t *testing.T) {
	h, sources := newDeleteHost(t, authz.ModeDryRun)
	req := controllerDeleteRequest(controllerCtx(t.Context()), "")
	require.NoError(t, h.PreviewSourceDeletion(controllerCtx(t.Context()), req, sources.prov.Source))
	require.Empty(t, c8Load(t, h.deletions, sources.prov.Ref()).Phase, "a preview writes no marker")
	require.Equal(t, []previewEntry{{deleting: sources.prov.Source.UID, expires: h.Coverage().entries[0].expires}}, h.Coverage().entries)

	requireAuthorityCode(t, h.PreviewSourceDeletion(t.Context(), req, sources.prov.Source), v1.CodeInvalidAuthenticationInfo)
	resource := sources.prov.Source
	resource.Kind = "DeploymentResource"
	requireAuthorityCode(t, h.PreviewSourceDeletion(controllerCtx(t.Context()), req, resource), v1.CodeGrantScopeExceeded)
	h.ready.Store(false)
	require.ErrorIs(t, h.PreviewSourceDeletion(controllerCtx(t.Context()), req, sources.prov.Source), ErrControllerAuthorityUnavailable)
	h.ready.Store(true)
	sources.terminating = false
	requireAuthorityCode(t, h.PreviewSourceDeletion(controllerCtx(t.Context()), req, sources.prov.Source), v1.CodeExecutionRecordNotActive)
	require.Len(t, h.Coverage().entries, 1, "a failed deletion preview covers nothing")
	_, err := h.DeleteSource(controllerCtx(t.Context()), req, sources.prov.Source, noActivate)
	require.ErrorIs(t, err, ErrEnforcementDisabled, "DryRun never runs the lifecycle")
}

func TestControllerHostReleaseVanishedSource(t *testing.T) {
	req := controllerDeleteRequest(controllerCtx(t.Context()), "")
	vanishedHost := func(t *testing.T, mode authz.Mode) (*ControllerHost, *hostDeletingSources) {
		h, sources := newDeleteHost(t, mode)
		sources.terminating, sources.vanished = false, true
		return h, sources
	}
	t.Run("settled source releases", func(t *testing.T) {
		h, sources := vanishedHost(t, authz.ModeEnforce)
		require.NoError(t, h.ReleaseVanishedSource(controllerCtx(t.Context()), req, sources.prov.Source, noActivate))
		require.Empty(t, c8Load(t, h.deletions, sources.prov.Ref()).Phase)
	})
	t.Run("only a template controls trackers", func(t *testing.T) {
		h, sources := vanishedHost(t, authz.ModeEnforce)
		source := sources.prov.Source
		source.Kind = "DeploymentResource"
		requireAuthorityCode(t, h.ReleaseVanishedSource(controllerCtx(t.Context()), req, source, noActivate), v1.CodeGrantScopeExceeded)
	})
	t.Run("recorded output begins deletion and keeps the finalizer", func(t *testing.T) {
		h, sources := vanishedHost(t, authz.ModeEnforce)
		a := sourceApproval(sources.prov)
		a.Submitter = adapterControllerComponent
		c8Owned(t, h.store, a)
		require.NotEmpty(t, activeRecords(t, h.store))
		for range 2 {
			requireAuthorityCode(t, h.ReleaseVanishedSource(controllerCtx(t.Context()), req, sources.prov.Source, noActivate), v1.CodeAuthorizationUnavailable)
			state := c8Load(t, h.deletions, sources.prov.Ref())
			require.Equal(t, SourceDeletionCleanup, state.Phase, "without a delete executor the recorded output keeps it in Cleanup")
			require.Len(t, state.Outputs, 1)
			require.Empty(t, activeRecords(t, h.store), "the vanished source's work is revoked")
		}
	})
	t.Run("an unknown source UID writes no marker", func(t *testing.T) {
		h, sources := vanishedHost(t, authz.ModeEnforce)
		a := sourceApproval(sources.prov)
		a.Submitter = adapterControllerComponent
		recordOutput(t, h.store, a, ownedResource)
		forged := sources.prov.Source
		forged.UID = "34343434-3434-4343-8343-343434343434"
		require.NoError(t, h.ReleaseVanishedSource(controllerCtx(t.Context()), req, forged, noActivate),
			"UCP holds nothing for that UID, so its settled empty state releases")
		ref := sources.prov.Ref()
		ref.Source = forged
		require.Empty(t, c8Load(t, h.deletions, ref).Phase)
		require.Empty(t, c8Load(t, h.deletions, sources.prov.Ref()).Phase)
		require.NotEmpty(t, activeRecords(t, h.store), "an editable owner reference revokes nothing")
	})
	t.Run("an unattributable pending mutation keeps the finalizer", func(t *testing.T) {
		h, sources := vanishedHost(t, authz.ModeEnforce)
		a := sourceApproval(sources.prov)
		a.Submitter = adapterControllerComponent
		w := claimWrite(t, h.store, a, ownedWrite, ownedResource)
		w.prepare(t, h.store, ownedResource)
		// Retention removed the holder record, so B no longer attributes the
		// pending entry to any source; it may be this one, so it never proves
		// absence.
		dropStored(t, h.store, model.OperationType, model.RecordType)
		requireAuthorityCode(t, h.ReleaseVanishedSource(controllerCtx(t.Context()), req, sources.prov.Source, noActivate), v1.CodeAuthorizationUnavailable)
		require.Empty(t, c8Load(t, h.deletions, sources.prov.Ref()).Phase)
	})
	t.Run("dry run previews only", func(t *testing.T) {
		h, sources := vanishedHost(t, authz.ModeDryRun)
		require.NoError(t, h.PreviewVanishedSource(controllerCtx(t.Context()), req, sources.prov.Source))
		requireAuthorityCode(t, h.PreviewVanishedSource(t.Context(), req, sources.prov.Source), v1.CodeInvalidAuthenticationInfo)
		require.ErrorIs(t, h.ReleaseVanishedSource(controllerCtx(t.Context()), req, sources.prov.Source, noActivate), ErrEnforcementDisabled)
	})
}
