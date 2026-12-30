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

package plugintest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/plugin/auth"
	"github.com/radius-project/radius/pkg/plugin/folder"
	"github.com/radius-project/radius/pkg/plugin/replay"
)

func Test_LiveHeader(t *testing.T) {
	apiKey := auth.Credential{Kind: "secretKey", Auth: "apiKey", APIKey: &auth.APIKey{Header: "X-Auth-Token", Field: "secretKey"}}
	jwt := auth.Credential{Kind: "serviceAccountKey", Auth: "jwtBearer"}
	tests := []struct {
		name        string
		credentials []auth.Credential
		want        string
	}{
		{"none", nil, auth.HeaderBearer},
		{"apiKey only", []auth.Credential{apiKey}, "X-Auth-Token"},
		{"mixed", []auth.Credential{apiKey, jwt}, auth.HeaderBearer},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &folder.Folder{Cloud: &folder.Cloud{Credentials: tt.credentials}}
			require.Equal(t, tt.want, liveHeader(f))
		})
	}
}

// A saved test can be read again, and holds no secret, no project, and no step without its deploy.
func Test_LiveSave(t *testing.T) {
	file := filepath.Join(t.TempDir(), "gcp-keys-key.yaml")
	l := &live{
		scenario: &replay.Scenario{
			Type:  "GCP.Keys/Key",
			File:  file,
			Setup: []replay.Setup{{Alias: "topic", Type: "GCP.PubSub/Topic", Deploy: map[string]any{"owner": "projects/987654/users/me"}}},
			Steps: []replay.Step{{Deploy: map[string]any{}}, {Delete: true}},
		},
		cloud:   &folder.Cloud{DisplayName: "GCP", Scope: []string{"projects"}},
		options: LiveOptions{Scope: map[string]string{"projects": "real-project"}, Hide: map[string]string{"987654": "123456"}},
		vars:    map[string]string{"run": "run1"},
	}
	call := replay.Call{
		Request: replay.Request{Method: "GET", URL: "https://keys.googleapis.com/v1/projects/real-project/keys/run1"},
		Reply:   replay.Reply{Status: 200, Body: map[string]any{"owner": "projects/987654", "keyString": "s3cret", "upload": "https://storage.googleapis.com/b/o?X-Goog-Date=1&X-Goog-Signature=f00d"}},
	}
	require.NoError(t, l.save([][]replay.Call{{call}, {call}}))

	data, err := os.ReadFile(file)
	require.NoError(t, err)
	for _, hidden := range []string{"987654", "real-project", "s3cret", "f00d"} {
		require.NotContains(t, string(data), hidden)
	}
	saved, err := replay.Load(file)
	require.NoError(t, err)
	require.NotNil(t, saved.Steps[0].Deploy)
}

// A deploy that drops a value the cloud keeps must fail its test, because the next deploy has nothing to change.
func Test_StillThere(t *testing.T) {
	last := map[string]any{"expiry": map[string]any{}, "trigger": map[string]any{"onDemand": map[string]any{}}, "tier": "small", "description": "old", "nats": []any{map[string]any{"name": "n"}}, "logging": map[string]any{"enable": true, "rate": 5}}
	shown := map[string]any{"expiry": map[string]any{"ttl": "31d"}, "trigger": map[string]any{"onDemand": map[string]any{}}, "tier": "small", "description": "old", "nats": []any{map[string]any{"name": "n", "type": "PUBLIC"}}, "logging": map[string]any{"enable": false, "rate": 5}}
	problems := stillThere(last, map[string]any{"tier": "small"}, shown, []string{"logging.rate"})
	require.Len(t, problems, 3)
	require.Contains(t, problems[0], "the template dropped trigger.onDemand")
	require.Contains(t, problems[1], "the template dropped description, but the cloud still has old")
	require.Contains(t, problems[2], "the template dropped nats")
}

func Test_RunLive_RefusesATestThatIsForTheFakeOnly(t *testing.T) {
	file := filepath.Join(t.TempDir(), "gcp-contacts-contact.yaml")
	require.NoError(t, os.WriteFile(file, []byte("type: GCP.Contacts/Contact\nfakeOnly: Google emails each contact.\nsteps: [{delete: true}]\n"), 0o600))
	_, err := RunLive(t.Context(), &folder.Folder{}, file, LiveOptions{})
	require.ErrorContains(t, err, "Google emails each contact.")
}

// A live run must not make something that nobody can undo unless the person says so, not even as another test's setup.
func Test_RunLive_RefusesWhatCannotBeUndone(t *testing.T) {
	const widget = "type: Widgets.Widgets/Widget\nsteps: [{deploy: {name: w}}]\n"
	for _, tt := range []struct{ name, fixes, test, want string }{
		{"a fix says so", "permanent: A widget lasts a year.\n", widget, "A widget lasts a year. Pass --allow-permanent"},
		{"the API has no delete", "metadata: {onDelete: nothing}\n", widget, "Radius can't delete it"},
		{"the setup of another type's test", "permanent: A widget lasts a year.\n", "type: Widgets.Widgets/Gadget\nsetup: [{alias: w, type: Widgets.Widgets/Widget, deploy: {name: w}}]\nsteps: [{deploy: {name: g}}]\n", "makes a Widgets.Widgets/Widget"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := widgetFolder(t, tt.fixes)
			gadget := strings.Replace(widgetCloud, "types:\n", "types:\n  - {type: Widgets.Widgets/Gadget, spec: spec/widgets.json, resource: projects.widgets}\n", 1)
			require.NoError(t, os.WriteFile(filepath.Join(dir, folder.FileName), []byte(gadget), 0o600))
			f, err := folder.Load(dir)
			require.NoError(t, err)
			file := filepath.Join(dir, "test.yaml")
			require.NoError(t, os.WriteFile(file, []byte(tt.test), 0o600))
			_, err = RunLive(t.Context(), f, file, LiveOptions{})
			require.ErrorContains(t, err, tt.want)
		})
	}
}
