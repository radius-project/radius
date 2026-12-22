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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
)

// A resource ID a runtime slot fills in, such as a container taking its
// application from an earlier container's output, was not known when the
// work was approved. The callback checks it as a reference, so the caller
// requires its check to be in the approval's bounds, instead of denying the
// write as carrying an unapproved ID.
func TestPreflightResolverCallbackChecksSlotReferences(t *testing.T) {
	t.Parallel()
	r := pfResolver(t, pfEngine(t, pfOperations, nil), time.Now())
	source := pfScope + "/providers/Applications.Core/containers/db"
	other := pfScope + "/providers/Applications.Core/applications/other"
	refs := []model.PropertyReference{{Source: pfContainer, Path: "properties.environment", Target: pfEnvironment}}
	digest, secure, runtime, err := preflight.PinSlotBody([]byte(fmt.Sprintf(
		`{"properties":{"application":{"$runtime":true},"environment":%q,"image":"x"}}`, pfEnvironment)))
	require.NoError(t, err)
	require.Equal(t, []string{"/properties/application"}, runtime)
	pinned := model.ApprovedBody{Method: http.MethodPut, Target: pfContainer, Digest: digest, SecurePaths: secure,
		Slots: []model.BodySlot{{Path: "/properties/application", Source: source, Output: "/properties/application"}}}

	call := func(t *testing.T, value string) ([]authorization.Check, error) {
		t.Helper()
		canonical, err := preflight.Digest([]byte(fmt.Sprintf("%q", value)))
		require.NoError(t, err)
		w := callbackWork(http.MethodPut, pfContainer, "", refs)
		w.Record.Approval.Bodies = []model.ApprovedBody{pinned}
		w.Outputs = func(context.Context, model.SlotRef) (slotEvidence, bool, error) {
			return slotEvidence{digest: model.OutputDigest{Digest: canonical}, seal: publicDigest}, true, nil
		}
		w.Request = httptest.NewRequest(http.MethodPut, pfContainer, strings.NewReader(fmt.Sprintf(
			`{"properties":{"application":%q,"environment":%q,"image":"x"}}`, value, pfEnvironment)))
		_, extra, err := r.Callback(t.Context(), w)
		return extra, err
	}

	extra, err := call(t, pfApplication)
	require.NoError(t, err)
	envCheck := authorization.Check{Permission: "Applications.Core/environments/use/action", Target: strings.ToLower(pfEnvironment)}
	require.Contains(t, extra, envCheck)
	require.Len(t, extra, 2, "the slot's reference is checked as well as the approved one")
	appCheck := extra[0]
	if appCheck == envCheck {
		appCheck = extra[1]
	}
	require.Equal(t, strings.ToLower(pfApplication), appCheck.Target)

	extra, err = call(t, other)
	require.NoError(t, err)
	require.Contains(t, extra, authorization.Check{Permission: appCheck.Permission, Target: strings.ToLower(other)},
		"a slot naming another resource is checked against it, so the caller denies it unless the approval checked it")

	_, err = call(t, pfScope+"/providers/Applications.Core/secretStores/s")
	require.ErrorIs(t, err, ErrUnplannedBody, "a slot reference the type does not accept is not approved")

	// Outside a slot, an unapproved ID is still denied.
	w := callbackWork(http.MethodPut, pfContainer, "", refs)
	w.Record.Approval.Bodies = []model.ApprovedBody{approvedBody(t, http.MethodPut, pfContainer,
		fmt.Sprintf(`{"properties":{"application":%q,"environment":%q,"image":"x"}}`, pfApplication, pfEnvironment))}
	w.Request = httptest.NewRequest(http.MethodPut, pfContainer, strings.NewReader(
		fmt.Sprintf(`{"properties":{"application":%q,"environment":%q,"image":"x"}}`, pfApplication, pfEnvironment)))
	_, _, err = r.Callback(t.Context(), w)
	require.ErrorIs(t, err, ErrUnplannedBody)
}

func TestInSlot(t *testing.T) {
	t.Parallel()
	slots := []string{"/properties/application", "/properties/a~1b~0", "/properties/env/0"}
	for path, want := range map[string]bool{
		"properties.application":           true,
		"properties.application.id":        true,
		"properties.applicationX":          false,
		"properties.environment":           false,
		"properties['a/b~']":               true,
		"properties['a/b~'].x":             true,
		"properties.env[0].value":          true,
		"properties.env[1].value":          false,
		"properties.connections.db.source": false,
	} {
		require.Equal(t, want, inSlot(path, slots), path)
	}
	require.False(t, inSlot("properties.application", nil))
}
