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

package awsproxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	cctypes "github.com/aws/aws-sdk-go-v2/service/cloudcontrol/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

const (
	db2Path     = providers + "AWS.Test/Database/other-db"
	newPassword = "n3w-p@ssw0rd-never-stored"
)

// keyOf returns a key source for a key made of b.
func keyOf(b byte) FingerprintKeyFunc {
	return func() (*ucp_aws.FingerprintKey, error) {
		return ucp_aws.NewFingerprintKey(bytes.Repeat([]byte{b}, ucp_aws.MinFingerprintKeyLength))
	}
}

// keyFile returns a key source that loads the key from path, like aws.Module does when UCP starts.
func keyFile(path string) FingerprintKeyFunc {
	return func() (*ucp_aws.FingerprintKey, error) {
		return ucp_aws.LoadFingerprintKey(path)
	}
}

func keyID(t *testing.T, key FingerprintKeyFunc) string {
	k, err := key()
	require.NoError(t, err)
	return k.ID()
}

// patchOps returns the operations of a JSON patch as "op path".
func patchOps(t *testing.T, document string) []string {
	t.Helper()
	patch := jsondiff.Patch{}
	require.NoError(t, json.Unmarshal([]byte(document), &patch))
	out := []string{}
	for _, op := range patch {
		out = append(out, op.Type+" "+op.Path)
	}
	slices.Sort(out)
	return out
}

// rawRecord returns the record of path as it is stored.
func (h *harness) rawRecord(path string) string {
	h.t.Helper()
	obj, err := h.db.Get(h.t.Context(), path)
	require.NoError(h.t, err)
	raw, err := json.Marshal(obj.Data)
	require.NoError(h.t, err)
	return string(raw)
}

// restart returns a harness for a UCP that restarted with key: it shares the data store, queue, and AWS.
func (h *harness) restart(key FingerprintKeyFunc) *harness {
	restarted := *h
	restarted.key = key
	return &restarted
}

// restore returns a harness for a new UCP with key, whose data store has the record of path, changed by change. AWS
// is the same.
func (h *harness) restore(path string, key FingerprintKeyFunc, change func(rec *datamodel.AWSResource)) *harness {
	h.t.Helper()
	restored := newHarness(h.t)
	restored.cc = h.cc
	restored.key = key
	rec := h.record(path)
	change(rec)
	_, err := records.NewStore(restored.db).Save(h.t.Context(), rec, "")
	require.NoError(h.t, err)
	return restored
}

func dbProperties(pw string) map[string]any {
	return map[string]any{
		"Name":     "db",
		"Password": pw,
		"Auth":     map[string]any{"Token": pw, "Mode": "token"},
		"Users":    []any{map[string]any{"Name": "u", "Secret": pw}},
	}
}

// Test_WriteOnly_UnchangedValueIsNotSent redeploys write-only values at the top level, inside an object, and inside
// array items, and checks the AWS calls: an unchanged value sends no update, and a changed one sends only itself.
func Test_WriteOnly_UnchangedValueIsNotSent(t *testing.T) {
	h := newHarness(t)
	require.Equal(t, http.StatusCreated, h.put(dbPath, dbProperties(password)).status)
	h.finish()

	rec := h.record(dbPath)
	require.Equal(t, keyID(t, testFingerprintKey), rec.Properties.Fingerprints.KeyID)
	require.ElementsMatch(t, []string{"Password", "Auth/Token", "Users"}, slices.Collect(maps.Keys(rec.Properties.Fingerprints.Digests)))
	require.Nil(t, rec.Properties.PendingFingerprints)
	h.requireNotStored()
	h.cc.Calls()

	resp := h.put(dbPath, dbProperties(password))
	require.Equal(t, http.StatusOK, resp.status, resp.raw)
	require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))

	changes := []struct {
		name       string
		properties map[string]any
		want       []string
	}{
		{"top-level", map[string]any{"Password": newPassword}, []string{"add /Password"}},
		{"inside an object", map[string]any{"Auth": map[string]any{"Token": newPassword, "Mode": "token"}}, []string{"add /Auth/Token"}},
		{"inside array items", map[string]any{"Users": []any{map[string]any{"Name": "u", "Secret": newPassword}}}, []string{"add /Users/0/Secret"}},
	}
	properties := dbProperties(password)
	for _, change := range changes {
		for k, v := range change.properties {
			properties[k] = v
		}
		resp := h.put(dbPath, properties)
		require.Equal(t, http.StatusCreated, resp.status, change.name+": "+resp.raw)
		calls := h.cc.Calls()
		require.Equal(t, []string{"GetResource", "UpdateResource"}, operations(calls), change.name)
		require.Equal(t, change.want, patchOps(t, calls[1].Document), change.name)
		require.Contains(t, calls[1].Document, newPassword, change.name)
		h.finish()
		require.NotContains(t, h.rawRecord(dbPath), newPassword)

		// The fingerprint of the new value is saved, so deploying it again sends nothing.
		resp = h.put(dbPath, properties)
		require.Equal(t, http.StatusOK, resp.status, change.name+": "+resp.raw)
		require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()), change.name)
	}
	require.Equal(t, newPassword, h.cc.Resource(dbType, "db")["Password"])
}

// Test_WriteOnly_DefaultInListItem redeploys write-only values inside array items after AWS filled a default into the
// same item. The unchanged value and AWS's default send nothing, and a changed value sends only itself.
func Test_WriteOnly_DefaultInListItem(t *testing.T) {
	h := newHarness(t)
	require.Equal(t, http.StatusCreated, h.put(dbPath, dbProperties(password)).status)
	h.finish()
	require.NoError(t, h.cc.Patch(dbType, "db", []map[string]any{{"op": "add", "path": "/Users/0/Role", "value": "reader"}}))
	h.cc.Calls()

	resp := h.put(dbPath, dbProperties(password))
	require.Equal(t, http.StatusOK, resp.status, resp.raw)
	require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))

	properties := dbProperties(password)
	properties["Users"] = []any{map[string]any{"Name": "u", "Secret": newPassword}}
	resp = h.put(dbPath, properties)
	require.Equal(t, http.StatusCreated, resp.status, resp.raw)
	calls := h.cc.Calls()
	require.Equal(t, []string{"GetResource", "UpdateResource"}, operations(calls))
	require.Equal(t, []string{"add /Users/0/Secret"}, patchOps(t, calls[1].Document))
}

// Test_WriteOnly_DefaultInAnotherListItem redeploys a list whose items hold write-only values, where the last deploy set
// a field in one item and AWS filled the same field into another. The record has no write-only values, so the list
// still counts as unchanged, and AWS's default stays.
func Test_WriteOnly_DefaultInAnotherListItem(t *testing.T) {
	h := newHarness(t)
	properties := map[string]any{"Name": "db", "Users": []any{
		map[string]any{"Name": "a", "Role": "admin", "Secret": password},
		map[string]any{"Name": "b", "Secret": password},
	}}
	require.Equal(t, http.StatusCreated, h.put(dbPath, properties).status)
	h.finish()
	require.NoError(t, h.cc.Patch(dbType, "db", []map[string]any{{"op": "add", "path": "/Users/1/Role", "value": "reader"}}))
	h.cc.Calls()

	resp := h.put(dbPath, properties)
	require.Equal(t, http.StatusOK, resp.status, resp.raw)
	require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
	h.requireNotStored()
}

// Test_WriteOnly_EncodingIsStable sends the same write-only value with its keys in another order and its numbers in
// another form. It is unchanged.
func Test_WriteOnly_EncodingIsStable(t *testing.T) {
	h := newHarness(t)
	resp := h.putBody(dbPath, testOwner, map[string]any{"properties": json.RawMessage(`{"Name": "db", "Auth": {"Token": {"b": 1, "a": [2.0, "x"]}}}`)})
	require.Equal(t, http.StatusCreated, resp.status, resp.raw)
	h.finish()
	h.cc.Calls()

	resp = h.putBody(dbPath, testOwner, map[string]any{"properties": json.RawMessage(`{"Auth": {"Token": {"a": [2, "x"], "b": 1e0}}, "Name": "db"}`)})
	require.Equal(t, http.StatusOK, resp.status, resp.raw)
	require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
}

// Test_WriteOnly_RecordedFingerprints checks what the record stores: the key ID apart from the digests, and digests
// bound to the resource and the property path.
func Test_WriteOnly_RecordedFingerprints(t *testing.T) {
	h := newHarness(t)
	require.Equal(t, http.StatusCreated, h.put(dbPath, dbProperties(password)).status)
	require.Equal(t, http.StatusCreated, h.put(db2Path, map[string]any{"Name": "db2", "Password": password}).status)
	h.finish()

	stored := map[string]any{}
	require.NoError(t, json.Unmarshal([]byte(h.rawRecord(dbPath)), &stored))
	fingerprints := stored["properties"].(map[string]any)["fingerprints"].(map[string]any)
	id := keyID(t, testFingerprintKey)
	require.Equal(t, id, fingerprints["keyId"])
	digests := fingerprints["digests"].(map[string]any)
	for path, digest := range digests {
		require.Regexp(t, `^[A-Za-z0-9+/]{43}$`, digest, path)
		require.NotContains(t, digest, id, path)
	}

	// The same password under another property or another resource has a different fingerprint.
	require.NotEqual(t, digests["Password"], digests["Auth/Token"])
	require.NotEqual(t, digests["Password"], h.record(db2Path).Properties.Fingerprints.Digests["Password"])
}

// Test_WriteOnly_CreateOnlyValue checks a write-only value AWS cannot change after create on a type that can be
// updated. Before fingerprints, every redeploy sent it, and AWS rejected the update.
func Test_WriteOnly_CreateOnlyValue(t *testing.T) {
	h := newHarness(t)
	properties := map[string]any{"Name": "c1", "MasterUserPassword": password, "SnapshotIdentifier": "snap-1"}
	require.Equal(t, http.StatusCreated, h.put(clusterPath, properties).status)
	h.finish()
	h.cc.Calls()

	resp := h.put(clusterPath, properties)
	require.Equal(t, http.StatusOK, resp.status, resp.raw)
	require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))

	// A changed updatable value is sent without the unchanged create-only one.
	properties["MasterUserPassword"] = newPassword
	resp = h.put(clusterPath, properties)
	require.Equal(t, http.StatusCreated, resp.status, resp.raw)
	calls := h.cc.Calls()
	require.Equal(t, []string{"add /MasterUserPassword"}, patchOps(t, calls[1].Document))
	h.finish()

	// A changed create-only value fails before AWS is called, so the record keeps its fingerprint, and setting it back
	// deploys without sending it.
	before := h.record(clusterPath).Properties.Fingerprints
	properties["SnapshotIdentifier"] = "snap-2"
	resp = h.put(clusterPath, properties)
	require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
	require.Equal(t, `These write-only properties of the AWS resource "app-cluster" can only be set when it is created, and the template changes them: SnapshotIdentifier. Set them back to the values the resource was created with, or delete the resource and deploy again.`, resp.message())
	require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
	require.Equal(t, before, h.record(clusterPath).Properties.Fingerprints)

	properties["SnapshotIdentifier"] = "snap-1"
	resp = h.put(clusterPath, properties)
	require.Equal(t, http.StatusOK, resp.status, resp.raw)
	require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
}

// Test_WriteOnly_ImmutableType checks a create-and-delete-only type: an unchanged write-only value succeeds without
// an update, and a changed one fails with 400 without calling AWS.
func Test_WriteOnly_ImmutableType(t *testing.T) {
	h := newHarness(t)
	properties := map[string]any{"Name": "i1", "Size": 1, "Password": password}
	require.Equal(t, http.StatusCreated, h.put(immutablePath, properties).status)
	h.finish()
	h.cc.Calls()

	resp := h.put(immutablePath, properties)
	require.Equal(t, http.StatusOK, resp.status, resp.raw)
	require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
	before := h.record(immutablePath).Properties.Fingerprints

	properties["Password"] = newPassword
	resp = h.put(immutablePath, properties)
	require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
	require.Equal(t, "The AWS resource type AWS::Test::Immutable can only be created and deleted, so these properties of the existing resource cannot change: Password. To change them, delete the resource and deploy again.", resp.message())
	require.NotContains(t, resp.raw, newPassword)
	require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
	rec := h.record(immutablePath)
	require.Equal(t, before, rec.Properties.Fingerprints)
	require.Nil(t, rec.Properties.PendingFingerprints)
}

// Test_WriteOnly_NoUsableFingerprint covers each way a record can lack a usable fingerprint. An updatable value is
// sent once, and its fingerprint is saved with the current key, so the next deploy sends nothing. A create-only value
// is not sent and does not fail the deploy, and UCP doesn't record the template's value as applied, since AWS may have
// another: a later deploy that sets a different one isn't rejected as a change, and sends nothing either. A
// create-and-delete-only type saves every fingerprint, as before.
func Test_WriteOnly_NoUsableFingerprint(t *testing.T) {
	cluster := map[string]any{"Name": "c1", "MasterUserPassword": password, "SnapshotIdentifier": "snap-1"}
	immutable := map[string]any{"Name": "i1", "Size": 1, "Password": password}

	// Each case deploys path and returns the harness to deploy it again with.
	tests := []struct {
		name string
		// sendsAgain is false when the record's fingerprints are still usable.
		sendsAgain bool
		setup      func(t *testing.T, path string, properties map[string]any) *harness
	}{
		{
			name:       "taken over",
			sendsAgain: true,
			setup: func(t *testing.T, path string, properties map[string]any) *harness {
				h := newHarness(t)
				typeName := map[string]string{clusterPath: clusterType, immutablePath: immutableType}[path]
				h.cc.Put(typeName, properties["Name"].(string), properties)
				return h
			},
		},
		{
			name:       "key replaced",
			sendsAgain: true,
			setup: func(t *testing.T, path string, properties map[string]any) *harness {
				h := deployed(t, path, properties)
				return h.restart(keyOf(7))
			},
		},
		{
			name:       "restored with a different key",
			sendsAgain: true,
			setup: func(t *testing.T, path string, properties map[string]any) *harness {
				return deployed(t, path, properties).restore(path, keyOf(7), func(*datamodel.AWSResource) {})
			},
		},
		{
			name:       "restored from before fingerprints",
			sendsAgain: true,
			setup: func(t *testing.T, path string, properties map[string]any) *harness {
				return deployed(t, path, properties).restore(path, testFingerprintKey, func(rec *datamodel.AWSResource) {
					rec.Properties.Fingerprints = nil
				})
			},
		},
		{
			name: "restored with the same key",
			setup: func(t *testing.T, path string, properties map[string]any) *harness {
				return deployed(t, path, properties).restore(path, testFingerprintKey, func(*datamodel.AWSResource) {})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name+" updatable", func(t *testing.T) {
			h := tt.setup(t, clusterPath, cluster)
			h.cc.Calls()
			resp := h.put(clusterPath, cluster)
			calls := h.cc.Calls()
			if !tt.sendsAgain {
				require.Equal(t, http.StatusOK, resp.status, resp.raw)
				require.Equal(t, []string{"GetResource"}, operations(calls))
				return
			}
			require.Equal(t, http.StatusCreated, resp.status, resp.raw)
			require.Equal(t, []string{"add /MasterUserPassword"}, patchOps(t, calls[len(calls)-1].Document))
			h.finish()
			rec := h.record(clusterPath)
			require.Equal(t, keyID(t, h.key), rec.Properties.Fingerprints.KeyID)
			require.ElementsMatch(t, []string{"MasterUserPassword", "SnapshotIdentifier"}, slices.Collect(maps.Keys(rec.Properties.Fingerprints.Digests)))
			require.Equal(t, []string{"SnapshotIdentifier"}, rec.Properties.Fingerprints.Unknown)

			resp = h.put(clusterPath, cluster)
			require.Equal(t, http.StatusOK, resp.status, resp.raw)
			require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))

			// AWS may have another snapshot identifier than the template's, so a different one isn't a change.
			other := maps.Clone(cluster)
			other["SnapshotIdentifier"] = "snap-2"
			resp = h.put(clusterPath, other)
			require.Equal(t, http.StatusOK, resp.status, resp.raw)
			require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))

			// An older UCP doesn't read Unknown. It finds the digest of the last template's value, so it doesn't send
			// it again.
			h = h.restore(clusterPath, h.key, func(rec *datamodel.AWSResource) { rec.Properties.Fingerprints.Unknown = nil })
			resp = h.put(clusterPath, other)
			require.Equal(t, http.StatusOK, resp.status, resp.raw)
			require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
		})

		t.Run(tt.name+" create-and-delete-only", func(t *testing.T) {
			h := tt.setup(t, immutablePath, immutable)
			h.cc.Calls()
			resp := h.put(immutablePath, immutable)
			require.Equal(t, http.StatusOK, resp.status, resp.raw)
			require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
			rec := h.record(immutablePath)
			require.Equal(t, keyID(t, h.key), rec.Properties.Fingerprints.KeyID)
			require.Contains(t, rec.Properties.Fingerprints.Digests, "Password")

			// The saved fingerprint now catches a change.
			changed := map[string]any{"Name": "i1", "Size": 1, "Password": newPassword}
			require.Equal(t, http.StatusBadRequest, h.put(immutablePath, changed).status)
			require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
		})
	}
}

// deployed returns a harness with path deployed with properties.
func deployed(t *testing.T, path string, properties map[string]any) *harness {
	h := newHarness(t)
	resp := h.put(path, properties)
	require.Equal(t, http.StatusCreated, resp.status, resp.raw)
	h.finish()
	return h
}

// Test_WriteOnly_UCPRestarts checks that fingerprints still work when UCP restarts and loads the same key again,
// including while an update is in progress.
func Test_WriteOnly_UCPRestarts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	require.NoError(t, os.WriteFile(path, bytes.Repeat([]byte{5}, ucp_aws.MinFingerprintKeyLength), 0o600))

	h := newHarness(t)
	h.key = keyFile(path)
	require.Equal(t, http.StatusCreated, h.put(dbPath, dbProperties(password)).status)
	h.finish()
	h.cc.Calls()

	h = h.restart(keyFile(path))
	resp := h.put(dbPath, dbProperties(password))
	require.Equal(t, http.StatusOK, resp.status, resp.raw)
	require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))

	// UCP restarts while an update is in progress. The worker of the new UCP finishes it and saves the fingerprints.
	properties := dbProperties(password)
	properties["Password"] = newPassword
	require.Equal(t, http.StatusCreated, h.put(dbPath, properties).status)
	h = h.restart(keyFile(path))
	h.finish()
	h.cc.Calls()
	resp = h.put(dbPath, properties)
	require.Equal(t, http.StatusOK, resp.status, resp.raw)
	require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
}

// Test_WriteOnly_PendingFingerprints checks that new fingerprints are saved as pending values before AWS is called,
// promoted when AWS succeeds, and dropped when AWS fails, so the previous ones stay.
func Test_WriteOnly_PendingFingerprints(t *testing.T) {
	setup := func(t *testing.T) (*harness, *datamodel.AWSFingerprints) {
		h := deployed(t, dbPath, dbProperties(password))
		h.cc.Calls()
		return h, h.record(dbPath).Properties.Fingerprints
	}
	changed := dbProperties(password)
	changed["Password"] = newPassword

	t.Run("saved before AWS is called and promoted on success", func(t *testing.T) {
		h, previous := setup(t)
		require.Equal(t, http.StatusCreated, h.put(dbPath, changed).status)
		rec := h.record(dbPath)
		require.Equal(t, previous, rec.Properties.Fingerprints)
		require.NotEqual(t, previous.Digests["Password"], rec.Properties.PendingFingerprints.Digests["Password"])
		pending := rec.Properties.PendingFingerprints

		h.finish()
		rec = h.record(dbPath)
		require.Equal(t, pending, rec.Properties.Fingerprints)
		require.Nil(t, rec.Properties.PendingFingerprints)
	})

	t.Run("AWS reports the update failed", func(t *testing.T) {
		h, previous := setup(t)
		h.cc.FailNext = cctypes.HandlerErrorCodeInvalidRequest
		require.Equal(t, http.StatusCreated, h.put(dbPath, changed).status)
		results := h.finish()
		require.NotNil(t, results[0].Error)
		// AWS may have applied the new password before the update failed, so neither fingerprint describes what AWS
		// has, and the password's is dropped. The others stay.
		rec := h.record(dbPath)
		require.NotContains(t, rec.Properties.Fingerprints.Digests, "Password")
		for path, digest := range previous.Digests {
			if path != "Password" {
				require.Equal(t, digest, rec.Properties.Fingerprints.Digests[path], path)
			}
		}
		require.Nil(t, rec.Properties.PendingFingerprints)
		h.cc.Calls()

		// UCP can't tell whether AWS has the new password, so the next deploy sends it again.
		resp := h.put(dbPath, changed)
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		require.Equal(t, []string{"add /Password"}, patchOps(t, h.cc.Calls()[1].Document))
	})

	t.Run("AWS rejects the update call", func(t *testing.T) {
		h, previous := setup(t)
		h.cc.Errors["UpdateResource"] = awsError(&smithy.GenericAPIError{Code: "ValidationException", Message: "bad", Fault: smithy.FaultClient})
		require.Equal(t, http.StatusBadRequest, h.put(dbPath, changed).status)
		rec := h.record(dbPath)
		require.Equal(t, previous, rec.Properties.Fingerprints)
		require.Nil(t, rec.Properties.PendingFingerprints)
	})
}

// Test_WriteOnly_FingerprintKeyUnavailable checks a missing, unreadable, or invalid key. A PUT that sets a write-only
// value fails with 500 naming the Secret before UCP saves anything or calls Cloud Control. Other requests still work.
func Test_WriteOnly_FingerprintKeyUnavailable(t *testing.T) {
	dir := t.TempDir()
	short := filepath.Join(dir, "short")
	require.NoError(t, os.WriteFile(short, []byte("too-short"), 0o600))
	unreadable := filepath.Join(dir, "unreadable")
	require.NoError(t, os.Mkdir(unreadable, 0o700))

	keys := []struct {
		name string
		key  FingerprintKeyFunc
		want string
	}{
		{"missing", keyFile(filepath.Join(dir, "missing")), "failed to read the AWS fingerprint key"},
		{"unreadable", keyFile(unreadable), "failed to read the AWS fingerprint key"},
		{"invalid", keyFile(short), "invalid AWS fingerprint key"},
		{"not loaded", func() (*ucp_aws.FingerprintKey, error) { return nil, nil }, "the AWS fingerprint key is not loaded"},
	}
	for _, tt := range keys {
		t.Run(tt.name, func(t *testing.T) {
			requireKeyError := func(t *testing.T, resp response) {
				t.Helper()
				require.Equal(t, http.StatusInternalServerError, resp.status, resp.raw)
				require.Contains(t, resp.message(), `UCP cannot deploy the AWS resource "app-db", because it needs the key in the Kubernetes Secret radius-aws-fingerprint-key to fingerprint these write-only properties: Auth/Token, Password, Users.`)
				require.Contains(t, resp.message(), tt.want)
				require.NotContains(t, resp.raw, password)
			}

			// A first deploy saves no record and calls nothing.
			h := newHarness(t)
			h.key = tt.key
			requireKeyError(t, h.put(dbPath, dbProperties(password)))
			require.Empty(t, h.cc.Calls())
			require.Nil(t, h.record(dbPath))

			// A redeploy changes nothing in the record and calls nothing.
			h = deployed(t, dbPath, dbProperties(password))
			h.cc.Calls()
			before := h.rawRecord(dbPath)
			h.key = tt.key
			requireKeyError(t, h.put(dbPath, dbProperties(password)))
			require.Empty(t, h.cc.Calls())
			require.Equal(t, before, h.rawRecord(dbPath))

			// An operation AWS accepted that UCP never queued is not resumed, because resuming it saves the record.
			h.saveRecord(dbPath, func(rec *datamodel.AWSResource) {
				rec.Properties.RequestToken = testAWSRequestToken
				rec.Properties.PendingOperation = records.OperationUpdate
			})
			before = h.rawRecord(dbPath)
			requireKeyError(t, h.put(dbPath, dbProperties(password)))
			require.Equal(t, before, h.rawRecord(dbPath))
			require.Empty(t, h.finish())
			h.saveRecord(dbPath, func(rec *datamodel.AWSResource) {
				rec.Properties.RequestToken = ""
				records.ClearPending(rec)
			})

			// A PUT that sets no write-only value works, and so do GET and DELETE.
			resp := h.put(dbPath, map[string]any{"Name": "db", "Engine": "x"})
			require.Equal(t, http.StatusCreated, resp.status, resp.raw)
			h.finish()
			require.Equal(t, &datamodel.AWSFingerprints{Digests: map[string]string{}}, h.record(dbPath).Properties.Fingerprints)
			require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
			require.Equal(t, http.StatusOK, h.get(dbPath).status)
			require.Equal(t, http.StatusAccepted, h.delete(dbPath, testOwner).status)
		})
	}
}

func Test_NewCreateOrUpdateAWSResource_NeedsAKeySource(t *testing.T) {
	_, err := NewCreateOrUpdateAWSResource(newHarness(t).options(), newHarness(t).clients(), nil)
	require.ErrorContains(t, err, "needs a source for the fingerprint key")
}

func Test_Fingerprints_ValueThatIsNotJSON(t *testing.T) {
	h := newHarness(t)
	id, err := resources.ParseResource(dbPath)
	require.NoError(t, err)
	e := newEngine(h.options(), h.clients(), testFingerprintKey)
	schema := &typeSchema{WriteOnlyProperties: []string{"/properties/Port"}}
	_, resp, err := e.fingerprints(&request{id: id}, schema, map[string]any{"Port": math.NaN()})
	require.Nil(t, resp)
	require.ErrorContains(t, err, "failed to encode the value of Port")
}

func Test_FingerprintPaths(t *testing.T) {
	require.Empty(t, fingerprintPaths(nil))
	require.Equal(t,
		[]string{"Auth", "Auth-Key", "Password", "Users"},
		fingerprintPaths([]string{"Users/*/Secret", "Password", "Auth/Token", "Users/*/Keys/*/Value", "Auth", "Auth-Key"}))
}

func Test_ValueAt(t *testing.T) {
	properties := map[string]any{"A": map[string]any{"B": "x", "N": nil}, "L": []any{"y"}}
	tests := []struct {
		path  string
		want  any
		found bool
	}{
		{"A/B", "x", true},
		{"A/N", nil, true},
		{"A", properties["A"], true},
		{"L", properties["L"], true},
		{"A/C", nil, false},
		{"L/0", nil, false},
		{"Missing/B", nil, false},
	}
	for _, tt := range tests {
		got, ok := valueAt(properties, tt.path)
		require.Equal(t, tt.found, ok, tt.path)
		require.Equal(t, tt.want, got, tt.path)
	}
}

func Test_CompareFingerprints(t *testing.T) {
	current := &datamodel.AWSFingerprints{KeyID: "k1", Digests: map[string]string{"Same": "a", "Changed": "b", "New": "c"}}
	fingerprints := func(keyID string, partial bool, digests map[string]string) *datamodel.AWSFingerprints {
		return &datamodel.AWSFingerprints{KeyID: keyID, Partial: partial, Digests: digests}
	}
	previous := map[string]string{"Same": "a", "Changed": "x", "Removed": "r"}
	tests := []struct {
		name     string
		previous *datamodel.AWSFingerprints
		want     map[string]fingerprintStatus
	}{
		{"same key", fingerprints("k1", false, previous), map[string]fingerprintStatus{"Same": fingerprintUnchanged, "Changed": fingerprintChanged, "New": fingerprintMissing}},
		// The record has no fingerprint for New, whichever key made the others.
		{"different key", fingerprints("k0", false, previous), map[string]fingerprintStatus{"Same": fingerprintUnknown, "Changed": fingerprintUnknown, "New": fingerprintMissing}},
		{"no write-only values", fingerprints("", false, map[string]string{}), map[string]fingerprintStatus{"Same": fingerprintMissing, "Changed": fingerprintMissing, "New": fingerprintMissing}},
		{"partial", fingerprints("k1", true, previous), map[string]fingerprintStatus{"Same": fingerprintUnchanged, "Changed": fingerprintChanged, "New": fingerprintUnknown}},
		{"none", nil, map[string]fingerprintStatus{"Same": fingerprintUnknown, "Changed": fingerprintUnknown, "New": fingerprintUnknown}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, compareFingerprints(tt.previous, current))
		})
	}
	require.Empty(t, compareFingerprints(fingerprints("k1", false, previous), nil))
}

func Test_WithoutUnsentWriteOnly(t *testing.T) {
	schema := &typeSchema{
		CreateOnlyProperties: []string{"/properties/Snapshot", "/properties/Settings"},
		WriteOnlyProperties:  []string{"/properties/Password", "/properties/Snapshot", "/properties/Auth/Token", "/properties/Auth/Key", "/properties/Settings/Key", "/properties/Users/*/Secret", "/properties/Deep/Inner/Token"},
	}
	status := map[string]fingerprintStatus{
		"Password":         fingerprintChanged,
		"Snapshot":         fingerprintChanged,
		"Auth/Token":       fingerprintUnchanged,
		"Auth/Key":         fingerprintChanged,
		"Settings/Key":     fingerprintUnknown,
		"Deep/Inner/Token": fingerprintUnchanged,
	}
	add := func(path string, value any) jsondiff.Operation {
		return jsondiff.Operation{Type: jsondiff.OperationAdd, Path: path, Value: value}
	}
	tests := []struct {
		name      string
		op        jsondiff.Operation
		immutable bool
		// want is the operation sent, or nil when it is dropped.
		want *jsondiff.Operation
	}{
		{"unchanged", add("/Auth/Token", "x"), false, nil},
		{"unchanged, in an object AWS omits", add("/Auth", map[string]any{"Token": "x"}), false, nil},
		{"unchanged, next to a readable property", add("/Auth", map[string]any{"Token": "x", "Mode": "m"}), false, new(add("/Auth", map[string]any{"Mode": "m"}))},
		{"unchanged, next to a changed one", add("/Auth", map[string]any{"Token": "x", "Key": "k"}), false, new(add("/Auth", map[string]any{"Key": "k"}))},
		{"unchanged, next to an empty object", add("/Auth", map[string]any{"Token": "x", "Options": map[string]any{}}), false, new(add("/Auth", map[string]any{"Options": map[string]any{}}))},
		{"unchanged, next to arrays", add("/Auth", map[string]any{"Token": "x", "Empty": []any{}, "List": []any{"a"}}), false, new(add("/Auth", map[string]any{"Empty": []any{}, "List": []any{"a"}}))},
		{"unchanged, in an object left empty", add("/Deep", map[string]any{"Inner": map[string]any{"Token": "x"}, "Mode": "m"}), false, new(add("/Deep", map[string]any{"Mode": "m"}))},
		{"changed", add("/Password", "x"), false, new(add("/Password", "x"))},
		{"changed create-only", add("/Snapshot", "x"), false, new(add("/Snapshot", "x"))},
		{"unknown create-only", add("/Settings/Key", "x"), false, nil},
		{"unknown updatable", add("/Users/0/Secret", "x"), false, new(add("/Users/0/Secret", "x"))},
		{"unknown on a create-and-delete-only type", add("/Users/0/Secret", "x"), true, nil},
		{"unknown in an array item AWS has", add("/Users/1/Secret", "x"), true, nil},
		// An operation that adds array items always sends their write-only values: AWS does not have those items.
		{"unknown in an array item the operation adds", add("/Users/-", map[string]any{"Name": "n", "Secret": "y"}), true, new(add("/Users/-", map[string]any{"Name": "n", "Secret": "y"}))},
		{"unknown in the array the operation adds", add("/Users", []any{map[string]any{"Secret": "x"}}), true, new(add("/Users", []any{map[string]any{"Secret": "x"}}))},
		{"readable", jsondiff.Operation{Type: jsondiff.OperationReplace, Path: "/Size", Value: 2}, false, new(jsondiff.Operation{Type: jsondiff.OperationReplace, Path: "/Size", Value: 2})},
		{"empty object", add("/Auth", map[string]any{}), false, new(add("/Auth", map[string]any{}))},
		{"remove", jsondiff.Operation{Type: jsondiff.OperationRemove, Path: "/Auth/Token"}, false, new(jsondiff.Operation{Type: jsondiff.OperationRemove, Path: "/Auth/Token"})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := withoutUnsentWriteOnly(jsondiff.Patch{tt.op}, schema, tt.immutable, status)
			if tt.want == nil {
				require.Empty(t, got)
				return
			}
			require.Equal(t, jsondiff.Patch{*tt.want}, got)
		})
	}
}

func Test_CoveringPath(t *testing.T) {
	paths := []string{"Auth", "Users"}
	require.Equal(t, "Auth", coveringPath(paths, "Auth"))
	require.Equal(t, "Auth", coveringPath(paths, "Auth/Token"))
	require.Equal(t, "AuthKey", coveringPath(paths, "AuthKey"))
}

func Test_HasValueAt(t *testing.T) {
	properties := map[string]any{
		"Auth":  map[string]any{"Token": nil},
		"Users": []any{map[string]any{"Name": "u"}, map[string]any{"Secret": "s"}},
		"Empty": []any{},
	}
	tests := []struct {
		path string
		want bool
	}{
		{"Auth", true},
		{"Auth/Token", true},
		{"Auth/Key", false},
		{"Users/*/Secret", true},
		{"Users/*/Missing", false},
		{"Users/0/Secret", false},
		{"Empty/*/Secret", false},
		{"Auth/Token/Value", false},
	}
	for _, tt := range tests {
		require.Equal(t, tt.want, hasValueAt(properties, strings.Split(tt.path, "/")), tt.path)
	}
}

func Test_IsCreateOnly(t *testing.T) {
	schema := &typeSchema{CreateOnlyProperties: []string{"/properties/Snapshot", "/properties/Settings", "/properties/Users/*/Name", "/properties/Deep/A/B"}}
	require.True(t, schema.isCreateOnly("Snapshot"))
	require.True(t, schema.isCreateOnly("Settings/Key"))
	require.True(t, schema.isCreateOnly("Users/*/Name/Secret"))
	require.True(t, schema.isCreateOnly("Deep/A"))
	require.False(t, schema.isCreateOnly("Password"))
	require.False(t, schema.isCreateOnly("SnapshotKey"))
	require.False(t, schema.isCreateOnly("Users/*/Secret"))
}

// Test_WriteOnly_FingerprintsAreReserved checks that the new fingerprints are on the record that UCP reserves before
// it calls AWS, for a create and an update.
func Test_WriteOnly_FingerprintsAreReserved(t *testing.T) {
	h := newHarness(t)
	var reserved *datamodel.AWSResource
	h.cc.Before["CreateResource"] = func() { reserved = h.record(dbPath) }
	require.Equal(t, http.StatusCreated, h.put(dbPath, dbProperties(password)).status)
	require.Equal(t, records.OperationCreate, reserved.Properties.PendingOperation)
	require.Contains(t, reserved.Properties.PendingFingerprints.Digests, "Password")
	created := reserved.Properties.PendingFingerprints
	h.finish()

	h.cc.Before["UpdateResource"] = func() { reserved = h.record(dbPath) }
	require.Equal(t, http.StatusCreated, h.put(dbPath, dbProperties(newPassword)).status)
	require.Equal(t, records.OperationUpdate, reserved.Properties.PendingOperation)
	require.Equal(t, created, reserved.Properties.Fingerprints)
	require.NotEqual(t, created.Digests["Password"], reserved.Properties.PendingFingerprints.Digests["Password"])
}

// Test_WriteOnly_InterruptedUpdate checks an update UCP reserved but never tracked. UCP cannot tell whether AWS has
// the values it sent, so their fingerprints are dropped and the next deploy sends them again. Values the update did
// not change are still not sent.
func Test_WriteOnly_InterruptedUpdate(t *testing.T) {
	stale := func(t *testing.T) {
		records.Now = func() time.Time { return time.Now().Add(records.StaleAfter + time.Minute) }
		t.Cleanup(func() { records.Now = time.Now })
	}
	// changed sets a new password at the top level only.
	changed := dbProperties(password)
	changed["Password"] = newPassword

	requireResent := func(t *testing.T, h *harness) {
		t.Helper()
		h.cc.Calls()
		resp := h.put(dbPath, changed)
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		calls := h.cc.Calls()
		require.Equal(t, []string{"add /Password"}, patchOps(t, calls[len(calls)-1].Document))
		records.Now = time.Now
		h.finish()
		require.Equal(t, newPassword, h.cc.Resource(dbType, "db")["Password"])

		resp = h.put(dbPath, changed)
		require.Equal(t, http.StatusOK, resp.status, resp.raw)
		require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
	}

	t.Run("AWS never got the update", func(t *testing.T) {
		h := deployed(t, dbPath, dbProperties(password))
		pending := h.restart(testFingerprintKey)
		var fingerprints *datamodel.AWSFingerprints
		pending.cc.Before["UpdateResource"] = func() {
			fingerprints = h.record(dbPath).Properties.PendingFingerprints
		}
		require.Equal(t, http.StatusCreated, pending.put(dbPath, changed).status)
		h.finish()
		// Put the record back as if UCP stopped after the reservation and before it called AWS.
		h.saveRecord(dbPath, func(rec *datamodel.AWSResource) {
			rec.Properties.Fingerprints.Digests["Password"] = "previous"
			rec.Properties.PendingFingerprints = fingerprints
			rec.Properties.PendingLastApplied = rec.Properties.LastApplied
			rec.Properties.PendingOperation = records.OperationUpdate
			rec.SetProvisioningState(v1.ProvisioningStateUpdating)
		})
		resource := h.cc.Resource(dbType, "db")
		resource["Password"] = password
		h.cc.Put(dbType, "db", resource)
		stale(t)
		requireResent(t, h)
	})

	t.Run("AWS applied the update and UCP failed to save it", func(t *testing.T) {
		h := deployed(t, dbPath, dbProperties(password))
		allow := 1
		inner := h.db
		h.db = saveFailingDB{Client: inner, allow: &allow, err: errors.New("database is down")}
		require.Equal(t, http.StatusInternalServerError, h.put(dbPath, changed).status)
		h.db = inner
		require.Empty(t, h.record(dbPath).Properties.RequestToken)
		require.NotNil(t, h.record(dbPath).Properties.PendingFingerprints)
		h.finish()
		stale(t)
		requireResent(t, h)
	})
}

// Test_WriteOnly_RecoverCreate checks the create a DELETE sends again to find an uncertain create. It never sends a
// write-only value, and the fingerprints of the original PUT are not kept, because that resend may be what created
// the resource.
func Test_WriteOnly_RecoverCreate(t *testing.T) {
	properties := map[string]any{"Description": "d", "SecretString": password}
	h := newHarness(t)
	h.cc.Errors["CreateResource"] = errors.New("connection reset")
	require.Equal(t, http.StatusInternalServerError, h.put(secretPath, properties).status)
	delete(h.cc.Errors, "CreateResource")
	rec := h.record(secretPath)
	require.Empty(t, rec.Properties.AWSIdentifier)
	require.NotNil(t, rec.Properties.PendingFingerprints)
	h.cc.Calls()

	h.cc.PendingReads = 1
	resp := h.delete(secretPath, testOwner)
	require.Equal(t, http.StatusConflict, resp.status, resp.raw)
	calls := h.cc.Calls()
	require.Equal(t, "CreateResource", calls[0].Operation)
	require.Equal(t, rec.Properties.ClientToken, calls[0].ClientToken)
	require.NotContains(t, calls[0].Document, password)
	require.Nil(t, h.record(secretPath).Properties.PendingFingerprints)
	h.finish()
	rec = h.record(secretPath)
	require.Equal(t, "id-1", rec.Properties.AWSIdentifier)
	require.Nil(t, rec.Properties.Fingerprints)

	// The next deploy has no usable fingerprint, so it sends the secret once and saves its fingerprint.
	h.cc.Calls()
	resp = h.put(secretPath, properties)
	require.Equal(t, http.StatusCreated, resp.status, resp.raw)
	calls = h.cc.Calls()
	require.Equal(t, []string{"add /SecretString"}, patchOps(t, calls[len(calls)-1].Document))
	h.finish()
	require.Contains(t, h.record(secretPath).Properties.Fingerprints.Digests, "SecretString")
	resp = h.put(secretPath, properties)
	require.Equal(t, http.StatusOK, resp.status, resp.raw)
}

// Test_WriteOnly_ContainerWithoutWriteOnlyValue checks a PUT whose template sets the array that holds a write-only
// property, but no write-only value in it. It needs no fingerprint, so it works without the key, and it saves none.
func Test_WriteOnly_ContainerWithoutWriteOnlyValue(t *testing.T) {
	for name, users := range map[string]any{"items without the value": []any{map[string]any{"Name": "u"}}, "no items": []any{}} {
		t.Run(name, func(t *testing.T) {
			properties := map[string]any{"Name": "db", "Users": users}

			h := newHarness(t)
			h.key = keyFile(filepath.Join(t.TempDir(), "missing"))
			resp := h.put(dbPath, properties)
			require.Equal(t, http.StatusCreated, resp.status, resp.raw)

			h = newHarness(t)
			require.Equal(t, http.StatusCreated, h.put(dbPath, properties).status)
			h.finish()
			// The record knows the deploy set no write-only value, without the key.
			require.Equal(t, &datamodel.AWSFingerprints{Digests: map[string]string{}}, h.record(dbPath).Properties.Fingerprints)
		})
	}
}

// Test_WriteOnly_ChangedAndUnchangedSiblings changes one write-only value in an object AWS omits, because all of its
// properties are write-only, so the patch adds the whole object. Only the changed value is sent: the unchanged token
// cannot change after create, and AWS would reject the update if it were sent.
func Test_WriteOnly_ChangedAndUnchangedSiblings(t *testing.T) {
	h := newHarness(t)
	properties := map[string]any{"Name": "m1", "Mode": "a", "Auth": map[string]any{"Password": password, "Token": "token-1"}}
	require.Equal(t, http.StatusCreated, h.put(mixedPath, properties).status)
	h.finish()
	// AWS omits Auth, because it holds only write-only values.
	h.cc.Put(mixedType, "m1", map[string]any{"Name": "m1", "Mode": "a"})
	h.cc.Calls()

	resp := h.put(mixedPath, properties)
	require.Equal(t, http.StatusOK, resp.status, resp.raw)
	require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))

	properties["Auth"] = map[string]any{"Password": newPassword, "Token": "token-1"}
	resp = h.put(mixedPath, properties)
	require.Equal(t, http.StatusCreated, resp.status, resp.raw)
	calls := h.cc.Calls()
	require.Equal(t, []string{"GetResource", "UpdateResource"}, operations(calls))
	patch := jsondiff.Patch{}
	require.NoError(t, json.Unmarshal([]byte(calls[1].Document), &patch))
	require.Len(t, patch, 1)
	require.Equal(t, "/Auth", patch[0].Path)
	require.Equal(t, map[string]any{"Password": newPassword}, patch[0].Value)
}

// Test_WriteOnly_OverlappingPaths checks a type whose write-only properties overlap, Auth/Token inside Auth. The
// fingerprint of Auth covers the token, so a changed token fails on a create-and-delete-only type, and an unchanged
// one succeeds.
func Test_WriteOnly_OverlappingPaths(t *testing.T) {
	h := newHarness(t)
	properties := map[string]any{"Name": "o1", "Auth": map[string]any{"Token": password}}
	require.Equal(t, http.StatusCreated, h.put(overlapPath, properties).status)
	h.finish()
	require.Equal(t, []string{"Auth"}, slices.Collect(maps.Keys(h.record(overlapPath).Properties.Fingerprints.Digests)))
	h.cc.Put(overlapType, "o1", map[string]any{"Name": "o1"})
	h.cc.Calls()

	resp := h.put(overlapPath, properties)
	require.Equal(t, http.StatusOK, resp.status, resp.raw)

	resp = h.put(overlapPath, map[string]any{"Name": "o1", "Auth": map[string]any{"Token": newPassword}})
	require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
	require.Contains(t, resp.message(), "cannot change: Auth.")
	require.Equal(t, []string{"GetResource", "GetResource"}, operations(h.cc.Calls()))
}

// Test_WriteOnly_RecoverCreateRejected covers a DELETE whose resend Cloud Control rejects, as it does for a type with
// write-only values, because the resend leaves them out and so does not match the original create. The resend sends no
// write-only value, the record is kept without pending fingerprints, and the next PUT resends the full template and
// saves the fingerprints.
func Test_WriteOnly_RecoverCreateRejected(t *testing.T) {
	properties := map[string]any{"Description": "d", "SecretString": password}
	h := newHarness(t)
	h.cc.Errors["CreateResource"] = errors.New("connection reset")
	require.Equal(t, http.StatusInternalServerError, h.put(secretPath, properties).status)
	clientToken := h.record(secretPath).Properties.ClientToken
	h.cc.Calls()

	h.cc.Errors["CreateResource"] = awsError(&smithy.GenericAPIError{Code: "ClientTokenConflictException", Message: "conflict", Fault: smithy.FaultClient})
	resp := h.delete(secretPath, testOwner)
	require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
	calls := h.cc.Calls()
	require.Equal(t, []string{"CreateResource"}, operations(calls))
	require.NotContains(t, calls[0].Document, password)
	rec := h.record(secretPath)
	require.Equal(t, clientToken, rec.Properties.ClientToken)
	require.Nil(t, rec.Properties.PendingFingerprints)
	require.NotContains(t, h.rawRecord(secretPath), password)
	delete(h.cc.Errors, "CreateResource")

	resp = h.put(secretPath, properties)
	require.Equal(t, http.StatusCreated, resp.status, resp.raw)
	calls = h.cc.Calls()
	require.Equal(t, clientToken, calls[len(calls)-1].ClientToken)
	require.Contains(t, calls[len(calls)-1].Document, password)
	h.finish()
	require.Contains(t, h.record(secretPath).Properties.Fingerprints.Digests, "SecretString")

	h.cc.Calls()
	resp = h.put(secretPath, properties)
	require.Equal(t, http.StatusOK, resp.status, resp.raw)
	require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
}

// Test_WriteOnly_UpdateOutcomeUnknown covers an UpdateResource call whose outcome UCP cannot know: AWS applied it and
// the response was lost, or a server error. The update keeps its pending properties as applied, like a stale
// interrupted update, so it follows the same rule for fingerprints: the ones it changed are dropped and those values are
// sent again, and the others stay.
func Test_WriteOnly_UpdateOutcomeUnknown(t *testing.T) {
	changed := dbProperties(password)
	changed["Password"] = newPassword

	tests := []struct {
		name  string
		setup func(cc *awsfake.CloudControl)
	}{
		{"AWS applied the update and the response was lost", func(cc *awsfake.CloudControl) {
			cc.LostResponses = map[string]error{"UpdateResource": errors.New("connection reset")}
		}},
		{"AWS returned a server error", func(cc *awsfake.CloudControl) {
			cc.Errors["UpdateResource"] = awsError(&smithy.GenericAPIError{Code: "ServiceInternalError", Message: "down", Fault: smithy.FaultServer})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := deployed(t, dbPath, dbProperties(password))
			previous := h.record(dbPath).Properties.Fingerprints
			tt.setup(h.cc)
			resp := h.put(dbPath, changed)
			require.NotEqual(t, http.StatusCreated, resp.status, resp.raw)
			delete(h.cc.Errors, "UpdateResource")

			rec := h.record(dbPath)
			require.Nil(t, rec.Properties.PendingFingerprints)
			require.Equal(t, previous.KeyID, rec.Properties.Fingerprints.KeyID)
			require.Equal(t, map[string]string{"Auth/Token": previous.Digests["Auth/Token"], "Users": previous.Digests["Users"]}, rec.Properties.Fingerprints.Digests)
			require.NotContains(t, h.rawRecord(dbPath), newPassword)

			// The next deploy sends only the password the update changed, and saves its fingerprint.
			h.cc.Calls()
			resp = h.put(dbPath, changed)
			require.Equal(t, http.StatusCreated, resp.status, resp.raw)
			calls := h.cc.Calls()
			require.Equal(t, []string{"add /Password"}, patchOps(t, calls[len(calls)-1].Document))
			h.finish()
			resp = h.put(dbPath, changed)
			require.Equal(t, http.StatusOK, resp.status, resp.raw)
			require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
		})
	}
}

// Test_WriteOnly_RemovedRecordStartsOver checks that a finished delete and a failed create remove the record, with its
// fingerprints, and that deploying the alias again starts over: the write-only values are sent with the create and
// fingerprinted again.
func Test_WriteOnly_RemovedRecordStartsOver(t *testing.T) {
	requireRemoved := func(t *testing.T, h *harness) {
		t.Helper()
		require.Nil(t, h.record(dbPath))
	}
	requireStartsOver := func(t *testing.T, h *harness) {
		t.Helper()
		h.cc.Calls()
		resp := h.put(dbPath, dbProperties(password))
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		calls := h.cc.Calls()
		require.Equal(t, "CreateResource", calls[len(calls)-1].Operation)
		require.Contains(t, calls[len(calls)-1].Document, password)
		h.finish()
		require.Contains(t, h.record(dbPath).Properties.Fingerprints.Digests, "Password")
	}

	t.Run("delete", func(t *testing.T) {
		h := deployed(t, dbPath, dbProperties(password))
		require.NotNil(t, h.record(dbPath).Properties.Fingerprints)
		require.Equal(t, http.StatusAccepted, h.delete(dbPath, testOwner).status)
		h.finish()
		requireRemoved(t, h)
		requireStartsOver(t, h)
	})

	t.Run("failed create", func(t *testing.T) {
		h := newHarness(t)
		h.cc.FailNext = cctypes.HandlerErrorCodeInvalidRequest
		require.Equal(t, http.StatusCreated, h.put(dbPath, dbProperties(password)).status)
		require.NotNil(t, h.record(dbPath).Properties.PendingFingerprints)
		h.finish()
		requireRemoved(t, h)
		requireStartsOver(t, h)
	})

	t.Run("create rejected", func(t *testing.T) {
		h := newHarness(t)
		h.cc.Errors["CreateResource"] = awsError(&smithy.GenericAPIError{Code: "ValidationException", Message: "bad", Fault: smithy.FaultClient})
		require.Equal(t, http.StatusBadRequest, h.put(dbPath, dbProperties(password)).status)
		delete(h.cc.Errors, "CreateResource")
		requireRemoved(t, h)
		requireStartsOver(t, h)
	})
}

// Test_WriteOnly_RestoresMissingArrayItem deletes an array item outside Radius and redeploys the unchanged template.
// The array's fingerprint matches, but the item is new to AWS, so its write-only value is sent with it. Values in
// items AWS still has are not sent.
func Test_WriteOnly_RestoresMissingArrayItem(t *testing.T) {
	properties := map[string]any{"Name": "db", "Users": []any{
		map[string]any{"Name": "u1", "Secret": password},
		map[string]any{"Name": "u2", "Secret": newPassword},
	}}
	h := deployed(t, dbPath, properties)
	h.cc.Put(dbType, "db", map[string]any{"Name": "db", "Users": []any{map[string]any{"Name": "u1", "Secret": password}}})
	h.cc.Calls()

	resp := h.put(dbPath, properties)
	require.Equal(t, http.StatusCreated, resp.status, resp.raw)
	calls := h.cc.Calls()
	require.Equal(t, []string{"GetResource", "UpdateResource"}, operations(calls))
	patch := jsondiff.Patch{}
	require.NoError(t, json.Unmarshal([]byte(calls[1].Document), &patch))
	require.Len(t, patch, 1, calls[1].Document)
	require.Equal(t, map[string]any{"Name": "u2", "Secret": newPassword}, patch[0].Value)
	require.NotContains(t, calls[1].Document, `"`+password+`"`)
	h.finish()
	require.Equal(t, properties["Users"], h.cc.Resource(dbType, "db")["Users"])
}

// Test_WriteOnly_FirstWriteOnlyValue creates a resource without write-only values and then adds one. UCP knows the
// last deploy set none, so the value is changed: it is sent, or fails with 400 on a create-and-delete-only type.
// A resource UCP took over has no such history, so there the value is unknown and handled as the design describes.
func Test_WriteOnly_FirstWriteOnlyValue(t *testing.T) {
	t.Run("create-and-delete-only", func(t *testing.T) {
		h := deployed(t, immutablePath, map[string]any{"Name": "i1", "Size": 1})
		h.cc.Calls()
		resp := h.put(immutablePath, map[string]any{"Name": "i1", "Size": 1, "Password": password})
		require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
		require.Contains(t, resp.message(), "cannot change: Password.")
		require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
	})

	t.Run("create-only on an updatable type", func(t *testing.T) {
		// AWS can't add it after create, so the deploy fails before AWS is called.
		h := deployed(t, clusterPath, map[string]any{"Name": "c1"})
		h.cc.Calls()
		resp := h.put(clusterPath, map[string]any{"Name": "c1", "SnapshotIdentifier": "snap-1"})
		require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
		require.Contains(t, resp.message(), "the template changes them: SnapshotIdentifier.")
		require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
	})

	t.Run("a key the history does not have", func(t *testing.T) {
		// The last deploy set only the password, with an earlier key. The snapshot is still known to be new.
		h := deployed(t, clusterPath, map[string]any{"Name": "c1", "MasterUserPassword": password})
		h = h.restart(keyOf(7))
		h.cc.Calls()
		resp := h.put(clusterPath, map[string]any{"Name": "c1", "MasterUserPassword": password, "SnapshotIdentifier": "snap-1"})
		require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
		require.Contains(t, resp.message(), "the template changes them: SnapshotIdentifier.")
		require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
	})

	t.Run("taken over", func(t *testing.T) {
		h := newHarness(t)
		h.cc.Put(immutableType, "i1", map[string]any{"Name": "i1", "Size": 1, "Password": password})
		resp := h.put(immutablePath, map[string]any{"Name": "i1", "Size": 1})
		require.Equal(t, http.StatusOK, resp.status, resp.raw)
		h.cc.Calls()

		resp = h.put(immutablePath, map[string]any{"Name": "i1", "Size": 1, "Password": password})
		require.Equal(t, http.StatusOK, resp.status, resp.raw)
		require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
		require.Contains(t, h.record(immutablePath).Properties.Fingerprints.Digests, "Password")
	})
}

// broker returns a RabbitMQ broker template, or an ActiveMQ one when engine says so, whose user has the password.
func broker(engine string, password string) map[string]any {
	return map[string]any{
		"BrokerName":    "b1",
		"EngineType":    engine,
		"Users":         []any{map[string]any{"Username": "admin", "Password": password}},
		"Tags":          []any{map[string]any{"Key": "team", "Value": "a"}},
		"EngineVersion": "3.13",
	}
}

// Test_WriteOnly_RabbitMQUsers checks the users of a RabbitMQ broker, which Amazon MQ takes only at create: Cloud Control
// rejects an update that sends Users. UCP never sends them after create, and a changed user fails the deploy before AWS
// is called, without leaving the record unable to deploy the original user.
func Test_WriteOnly_RabbitMQUsers(t *testing.T) {
	requireNoUsers := func(t *testing.T, h *harness) {
		t.Helper()
		for _, call := range h.cc.Calls() {
			if call.Operation == "UpdateResource" {
				require.NotContains(t, patchOps(t, call.Document), "add /Users")
				require.NotContains(t, patchOps(t, call.Document), "replace /Users")
			}
		}
	}

	t.Run("a changed user fails once, and the original deploys", func(t *testing.T) {
		h := deployed(t, brokerPath, broker("RABBITMQ", password))
		before := h.record(brokerPath).Properties.Fingerprints
		h.cc.Calls()

		resp := h.put(brokerPath, broker("RABBITMQ", newPassword))
		require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
		require.Equal(t, `These write-only properties of the AWS resource "app-broker" can only be set when it is created, and the template changes them: Users. Set them back to the values the resource was created with, or delete the resource and deploy again.`, resp.message())
		require.NotContains(t, resp.raw, newPassword)
		require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
		require.Equal(t, before, h.record(brokerPath).Properties.Fingerprints)

		resp = h.put(brokerPath, broker("RABBITMQ", password))
		require.Equal(t, http.StatusOK, resp.status, resp.raw)
		require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
	})

	t.Run("an unchanged user with another change isn't sent", func(t *testing.T) {
		h := deployed(t, brokerPath, broker("rabbitmq", password))
		h.cc.Calls()
		properties := broker("rabbitmq", password)
		properties["Tags"] = []any{map[string]any{"Key": "team", "Value": "b"}}
		resp := h.put(brokerPath, properties)
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		require.Equal(t, []string{"replace /Tags/0/Value"}, patchOps(t, h.cc.Calls()[1].Document))
		h.finish()
	})

	t.Run("a fingerprint an older UCP dropped after a failed update", func(t *testing.T) {
		// The broker was created with password. An older UCP sent newPassword, AWS rejected it, and UCP dropped the
		// fingerprint. Neither the template that still has newPassword nor the original sends Users or fails, and
		// UCP doesn't record newPassword as the broker's.
		h := deployed(t, brokerPath, broker("RABBITMQ", password))
		h = h.restore(brokerPath, testFingerprintKey, func(rec *datamodel.AWSResource) {
			delete(rec.Properties.Fingerprints.Digests, "Users")
		})
		for _, pw := range []string{newPassword, password, password} {
			resp := h.put(brokerPath, broker("RABBITMQ", pw))
			require.Equal(t, http.StatusOK, resp.status, resp.raw)
			requireNoUsers(t, h)
			require.Equal(t, []string{"Users"}, h.record(brokerPath).Properties.Fingerprints.Unknown)
		}
	})

	t.Run("taken over, then a new fingerprint key", func(t *testing.T) {
		h := newHarness(t)
		h.cc.Put(brokerType, "b1", broker("RABBITMQ", password))
		// The updatable EngineVersion is sent once, as for any value without a usable fingerprint.
		resp := h.put(brokerPath, broker("RABBITMQ", password))
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		require.Equal(t, []string{"add /EngineVersion"}, patchOps(t, h.cc.Calls()[1].Document))
		h.finish()

		h = h.restart(keyOf(7))
		h.cc.Calls()
		resp = h.put(brokerPath, broker("RABBITMQ", newPassword))
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		require.Equal(t, []string{"add /EngineVersion"}, patchOps(t, h.cc.Calls()[1].Document))
	})

	// UCP doesn't know the user a broker it takes over, or one whose fingerprint key changed, has. It sends no Users,
	// and doesn't record the template's as applied, so no later template's user is rejected as a change, including
	// the one AWS has.
	for _, tt := range []struct {
		name  string
		setup func(t *testing.T) *harness
		// takenOver is true when UCP doesn't know any write-only value the broker was created with.
		takenOver bool
	}{
		{"taken over", func(t *testing.T) *harness {
			h := newHarness(t)
			h.cc.Put(brokerType, "b1", broker("RABBITMQ", password))
			return h
		}, true},
		{"a new fingerprint key", func(t *testing.T) *harness {
			return deployed(t, brokerPath, broker("RABBITMQ", password)).restart(keyOf(7))
		}, false},
	} {
		t.Run(tt.name+", then the broker's own user", func(t *testing.T) {
			h := tt.setup(t)
			h.cc.Calls()
			for _, pw := range []string{newPassword, password, newPassword} {
				resp := h.put(brokerPath, broker("RABBITMQ", pw))
				require.Contains(t, []int{http.StatusOK, http.StatusCreated}, resp.status, resp.raw)
				h.finish()
				requireNoUsers(t, h)
				require.Equal(t, []string{"Users"}, h.record(brokerPath).Properties.Fingerprints.Unknown)
			}

			// Another value that can't change after create, which no deploy set. After a new key, only Users is
			// unknown, so it fails. A broker UCP took over may have been created with it, so it isn't sent.
			properties := broker("RABBITMQ", password)
			properties["DataReplicationPrimaryBrokerArn"] = "arn:aws:mq:us-east-1:111111111111:broker:primary:b-1"
			resp := h.put(brokerPath, properties)
			if tt.takenOver {
				require.Contains(t, []int{http.StatusOK, http.StatusCreated}, resp.status, resp.raw)
				h.finish()
				for _, call := range h.cc.Calls() {
					if call.Operation == "UpdateResource" {
						require.NotContains(t, patchOps(t, call.Document), "add /DataReplicationPrimaryBrokerArn")
					}
				}
				return
			}
			require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
			require.Contains(t, resp.message(), "the template changes them: DataReplicationPrimaryBrokerArn.")
		})
	}

	// A template that takes a broker over can leave out EngineType, which AWS has. The broker's engine decides.
	t.Run("taken over by a template without EngineType", func(t *testing.T) {
		for _, tt := range []struct {
			engine    string
			sendUsers bool
		}{{"RABBITMQ", false}, {"ACTIVEMQ", true}} {
			h := newHarness(t)
			h.cc.Put(brokerType, "b1", broker(tt.engine, password))
			properties := broker(tt.engine, password)
			delete(properties, "EngineType")
			resp := h.put(brokerPath, properties)
			require.Equal(t, http.StatusCreated, resp.status, resp.raw)
			ops := patchOps(t, h.cc.Calls()[1].Document)
			require.Equal(t, tt.sendUsers, slices.Contains(ops, "add /Users"), tt.engine)
			h.finish()
		}
	})

	// A broker that signs users in with OAuth 2.0 can be created without users, so a record without a Users
	// fingerprint may have none. A template that adds a user fails, rather than reporting a user AWS never got.
	t.Run("an OAuth 2.0 broker created without users", func(t *testing.T) {
		for _, strategy := range []string{"CONFIG_MANAGED", "config_managed"} {
			properties := broker("RABBITMQ", password)
			delete(properties, "Users")
			properties["AuthenticationStrategy"] = strategy
			h := deployed(t, brokerPath, properties)
			h.cc.Calls()

			properties["Users"] = broker("RABBITMQ", password)["Users"]
			resp := h.put(brokerPath, properties)
			require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
			require.Contains(t, resp.message(), "the template changes them: Users.")
			require.Equal(t, []string{"GetResource"}, operations(h.cc.Calls()))
		}
	})

	t.Run("ActiveMQ users can change", func(t *testing.T) {
		h := deployed(t, brokerPath, broker("ACTIVEMQ", password))
		h.cc.Calls()
		resp := h.put(brokerPath, broker("ACTIVEMQ", newPassword))
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		require.Equal(t, []string{"add /Users"}, patchOps(t, h.cc.Calls()[1].Document))
	})
}

func Test_AddCreateTimeOnly_AlwaysSet(t *testing.T) {
	for _, tt := range []struct {
		name  string
		calls []map[string]any
		want  []string
	}{
		{"simple", []map[string]any{{"EngineType": "RABBITMQ", "AuthenticationStrategy": "simple"}}, []string{"Users"}},
		{"no strategy", []map[string]any{{"EngineType": "RABBITMQ"}}, []string{"Users"}},
		{"OAuth 2.0", []map[string]any{{"EngineType": "RABBITMQ", "AuthenticationStrategy": "CONFIG_MANAGED"}}, nil},
		{"OAuth 2.0 in AWS only", []map[string]any{{"EngineType": "RABBITMQ"}, {"EngineType": "RABBITMQ", "AuthenticationStrategy": "config_managed"}}, nil},
		{"OAuth 2.0 in the template only", []map[string]any{{"EngineType": "RABBITMQ", "AuthenticationStrategy": "CONFIG_MANAGED"}, {"EngineType": "RABBITMQ"}}, nil},
	} {
		s := &typeSchema{}
		for _, properties := range tt.calls {
			s.addCreateTimeOnly("AWS::AmazonMQ::Broker", properties)
		}
		if tt.want == nil {
			require.Empty(t, s.alwaysSet, tt.name)
		} else {
			require.Equal(t, tt.want, s.alwaysSet, tt.name)
		}
		require.Contains(t, s.CreateOnlyProperties, "/properties/Users", tt.name)
	}
}

func Test_AddCreateTimeOnly(t *testing.T) {
	for _, tt := range []struct {
		typeName   string
		properties map[string]any
		want       []string
	}{
		{"AWS::AmazonMQ::Broker", map[string]any{"EngineType": "RabbitMQ"}, []string{"/properties/BrokerName", "/properties/Users", "/properties/DataReplicationPrimaryBrokerArn"}},
		{"AWS::AmazonMQ::Broker", map[string]any{"EngineType": "ACTIVEMQ"}, []string{"/properties/BrokerName", "/properties/DataReplicationPrimaryBrokerArn"}},
		{"AWS::AmazonMQ::Broker", map[string]any{"EngineType": 5}, []string{"/properties/BrokerName", "/properties/DataReplicationPrimaryBrokerArn"}},
		{"aws::transfer::server", nil, []string{"/properties/BrokerName", "/properties/CreateWithHostKey"}},
		{"AWS::S3::Bucket", nil, []string{"/properties/BrokerName"}},
	} {
		s := &typeSchema{CreateOnlyProperties: []string{"/properties/BrokerName"}}
		s.addCreateTimeOnly(tt.typeName, tt.properties)
		require.Equal(t, tt.want, s.CreateOnlyProperties, tt.typeName)
		// An update adds the rules again for the properties AWS has.
		s.addCreateTimeOnly(tt.typeName, tt.properties)
		require.Equal(t, tt.want, s.CreateOnlyProperties, tt.typeName)
	}
}
