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

package fsx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/fsx"
	"github.com/aws/aws-sdk-go-v2/service/fsx/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
	"github.com/radius-project/radius/pkg/ucp/cloudresource/propertypatch"
)

const testRegion = "us-west-2"

func schema(t *testing.T) string {
	b, err := os.ReadFile("../../../../../aws/schemas/native/aws-fsx-filesystem.json")
	require.NoError(t, err)
	return string(b)
}

// fakes maps each handler the suite makes to its fake API.
type fakes struct {
	mu  sync.Mutex
	api map[native.Handler]*fakeAPI
}

func (f *fakes) add(h native.Handler, api *fakeAPI) native.Handler {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.api == nil {
		f.api = map[native.Handler]*fakeAPI{}
	}
	f.api[h] = api
	return h
}

func (f *fakes) of(h native.Handler) *fakeAPI {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.api[h]
}

// all returns every fake API the suite made.
func (f *fakes) all() []*fakeAPI {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Collect(maps.Values(f.api))
}

// with returns a copy of properties with changes applied, where a nil value removes the property.
func with(properties map[string]any, changes map[string]any) map[string]any {
	out := maps.Clone(properties)
	for k, v := range changes {
		if v == nil {
			delete(out, k)
		} else {
			out[k] = v
		}
	}
	return out
}

func tags(pairs ...string) []any {
	out := []any{}
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, map[string]any{"Key": pairs[i], "Value": pairs[i+1]})
	}
	return out
}

// jsonValue returns v as encoding/json reads it, as UCP passes properties to a handler.
func jsonValue(t *testing.T, v any) map[string]any {
	b, err := json.Marshal(v)
	require.NoError(t, err)
	out := map[string]any{}
	require.NoError(t, json.Unmarshal(b, &out))
	return out
}

func lustre(weeklyMaintenance string) map[string]any {
	return map[string]any{
		"FileSystemType":   "LUSTRE",
		"StorageCapacity":  1200,
		"SubnetIds":        []any{"subnet-0a1b2c3d4"},
		"SecurityGroupIds": []any{"sg-0a1b2c3d4"},
		"KmsKeyId":         "1234abcd-12ab-34cd-56ef-1234567890ab",
		"LustreConfiguration": map[string]any{
			"DeploymentType":             "PERSISTENT_2",
			"PerUnitStorageThroughput":   125,
			"WeeklyMaintenanceStartTime": weeklyMaintenance,
		},
		"Tags": tags("owner", "", "team", "a"),
	}
}

// cloudControlCreate returns a Suite.CloudControlCreate that gives each file system Cloud Control creates an ID in
// FSx's format, as FSx assigns it.
func cloudControlCreate() func(properties map[string]any) (string, map[string]any) {
	var n atomic.Int64
	return func(properties map[string]any) (string, map[string]any) {
		id := fmt.Sprintf("fs-c%016x", n.Add(1))
		return id, with(properties, map[string]any{"Id": id})
	}
}

// requireOneBackupEach requires every fake to have taken at most one final backup of each file system.
func requireOneBackupEach(t *testing.T, fs *fakes) int {
	total := 0
	for _, api := range fs.all() {
		seen := map[string]bool{}
		for _, b := range api.backups {
			require.False(t, seen[b.fileSystem], "a second final backup of %s", b.fileSystem)
			seen[b.fileSystem] = true
			total++
		}
	}
	return total
}

func Test_Suite_LustreFileSystem(t *testing.T) {
	var fs fakes
	properties := lustre("1:05:00")
	nativetest.Run(t, nativetest.Suite{
		TypeName: fileSystemType,
		Schema:   schema(t),
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			api := newFakeAPI(store)
			return fs.add(NewFileSystem(api), api)
		},
		IdentifierProperty: "Id",
		CloudControlCreate: cloudControlCreate(),
		API:                fileSystemAPI,
		WriteOnly:          []string{"SecurityGroupIds"},
		Properties:         properties,
		Changed:            with(properties, map[string]any{"LustreConfiguration": lustre("2:05:00")["LustreConfiguration"]}),
		Removable:          "Tags",
		CreateOnlyChange:   with(properties, map[string]any{"SubnetIds": []any{"subnet-0b2c3d4e5"}}),
		OtherForm:          map[string]any{"KmsKeyId": "arn:aws:kms:us-west-2:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"},
		RecordedForm: &nativetest.RecordedForm{
			Property: "KmsKeyId",
			Template: "alias/fsx-old",
			Other:    "alias/fsx-new",
			Stored:   "arn:aws:kms:us-west-2:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab",
		},
		MultiCall: with(properties, map[string]any{"StorageCapacity": 2400, "Tags": tags("env", "dev")}),
		Calls:     3,
		FailCall: nativetest.FailCall(3, func(h native.Handler) *nativetest.Failer {
			return &fs.of(h).failer
		}),
		EmptyRejected: []string{
			"BackupId", "FileSystemType", "StorageType", "LustreConfiguration/DeploymentType",
			"LustreConfiguration/DataCompressionType", "LustreConfiguration/AutoImportPolicy",
		},
	})
	require.Positive(t, requireOneBackupEach(t, &fs), "deleting a persistent Lustre file system takes a final backup")
}

// Test_Suite_OntapFileSystem runs the suite for an ONTAP file system, whose admin password is write-only and can
// change. FSx takes no final backup of it.
func Test_Suite_OntapFileSystem(t *testing.T) {
	var fs fakes
	ontap := func(throughput int, password string) map[string]any {
		return map[string]any{
			"FileSystemType":   "ONTAP",
			"StorageCapacity":  1024,
			"SubnetIds":        []any{"subnet-0a1b2c3d4"},
			"SecurityGroupIds": []any{"sg-0a1b2c3d4"},
			"OntapConfiguration": map[string]any{
				"DeploymentType":     "SINGLE_AZ_1",
				"ThroughputCapacity": throughput,
				"FsxAdminPassword":   password,
			},
			"Tags": tags("team", "a"),
		}
	}
	properties := ontap(128, "Fsx-admin-one")
	nativetest.Run(t, nativetest.Suite{
		TypeName: fileSystemType,
		Schema:   schema(t),
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			api := newFakeAPI(store)
			return fs.add(NewFileSystem(api), api)
		},
		IdentifierProperty: "Id",
		CloudControlCreate: cloudControlCreate(),
		API:                fileSystemAPI,
		WriteOnly:          []string{"SecurityGroupIds", "OntapConfiguration/FsxAdminPassword"},
		Properties:         properties,
		Changed:            ontap(256, "Fsx-admin-one"),
		ChangedWriteOnly:   ontap(128, "Fsx-admin-two"),
		Removable:          "Tags",
		CreateOnlyChange:   with(properties, map[string]any{"FileSystemType": "WINDOWS"}),
		EmptyRejected:      []string{"OntapConfiguration/DeploymentType"},
		MultiCall:          with(ontap(256, "Fsx-admin-three"), map[string]any{"Tags": tags("env", "dev")}),
		Calls:              3,
		FailCall: nativetest.FailCall(3, func(h native.Handler) *nativetest.Failer {
			return &fs.of(h).failer
		}),
	})
	require.Zero(t, requireOneBackupEach(t, &fs), "FSx takes no final backup of an ONTAP file system")
}

// Test_Suite_WindowsFileSystem runs the suite for a Windows file system joined to a self-managed Active Directory,
// whose password is write-only and can change. A change to its deployment type, a nested create-only property, is
// rejected. Deleting it takes a final backup.
func Test_Suite_WindowsFileSystem(t *testing.T) {
	var fs fakes
	windows := func(deployment string, throughput int, password string) map[string]any {
		return map[string]any{
			"FileSystemType":   "WINDOWS",
			"StorageCapacity":  32,
			"SubnetIds":        []any{"subnet-0a1b2c3d4"},
			"SecurityGroupIds": []any{"sg-0a1b2c3d4"},
			"WindowsConfiguration": map[string]any{
				"DeploymentType":     deployment,
				"ThroughputCapacity": throughput,
				"SelfManagedActiveDirectoryConfiguration": map[string]any{
					"DomainName": "corp.example.com",
					"UserName":   "fsx-joiner",
					"Password":   password,
					"DnsIps":     []any{"10.0.0.10", "10.0.0.11"},
				},
			},
			"Tags": tags("team", "a"),
		}
	}
	properties := windows("SINGLE_AZ_2", 32, "Ad-join-one")
	nativetest.Run(t, nativetest.Suite{
		TypeName: fileSystemType,
		Schema:   schema(t),
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			api := newFakeAPI(store)
			return fs.add(NewFileSystem(api), api)
		},
		IdentifierProperty: "Id",
		CloudControlCreate: cloudControlCreate(),
		API:                fileSystemAPI,
		WriteOnly:          []string{"SecurityGroupIds", "WindowsConfiguration/SelfManagedActiveDirectoryConfiguration/Password"},
		Properties:         properties,
		Changed:            windows("SINGLE_AZ_2", 64, "Ad-join-one"),
		ChangedWriteOnly:   windows("SINGLE_AZ_2", 32, "Ad-join-two"),
		Removable:          "Tags",
		CreateOnlyChange:   windows("MULTI_AZ_1", 32, "Ad-join-one"),
		EmptyRejected:      []string{"WindowsConfiguration/DeploymentType"},
	})
	require.Positive(t, requireOneBackupEach(t, &fs), "deleting a Windows file system takes a final backup")
}

// create creates a file system from properties through the handler and returns its ID, once it is available.
func create(t *testing.T, h *FileSystem, properties map[string]any) string {
	id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(testRegion), Properties: jsonValue(t, properties), ClientToken: uuid.New().String()})
	require.NoError(t, err)
	require.True(t, finish(t, h, id, native.OperationCreate).Done)
	return id
}

// updateStates maps a file system to the state UpdateState returned for its last update in a test, which finish
// passes to UpdateProgress, as UCP does.
var updateStates sync.Map

// finish reads the progress of an operation until it is done.
func finish(t *testing.T, h *FileSystem, id string, op native.Operation) native.Progress {
	for range 5 {
		var progress native.Progress
		var err error
		if op == native.OperationUpdate {
			state, _ := updateStates.Load(id)
			text, _ := state.(string)
			progress, err = h.UpdateProgress(t.Context(), native.RegionScope(testRegion), id, text)
		} else {
			progress, err = h.Progress(t.Context(), native.RegionScope(testRegion), id, op)
		}
		require.NoError(t, err)
		if progress.Done {
			return progress
		}
	}
	t.Fatal("the operation did not finish")
	return native.Progress{}
}

// update makes the handler update the file system to desired, as UCP does: with the state UpdateState returns, a new
// token, and the patch UCP computes. UCP leaves out the write-only values in unsent, whose fingerprints show they
// didn't change.
func update(t *testing.T, h *FileSystem, id string, base map[string]any, desired map[string]any, unsent ...string) error {
	state, err := h.UpdateState(t.Context(), native.RegionScope(testRegion), id, nil)
	require.NoError(t, err)
	updateStates.Store(id, state)
	current, err := h.Read(t.Context(), native.RegionScope(testRegion), id)
	require.NoError(t, err)
	desired = jsonValue(t, desired)
	compared := jsonValue(t, desired)
	for _, path := range append(unsent, "SecurityGroupIds", "BackupId") {
		segments := strings.Split(path, "/")
		parent := compared
		for _, s := range segments[:len(segments)-1] {
			parent = asMap(parent[s])
		}
		delete(parent, segments[len(segments)-1])
	}
	a, err := json.Marshal(current)
	require.NoError(t, err)
	b, err := json.Marshal(compared)
	require.NoError(t, err)
	removed := propertypatch.RemovedPaths(jsonValue(t, base), desired)
	patch, err := propertypatch.GeneratePatchWithOptions(a, b, []byte(schema(t)), propertypatch.PatchOptions{Removed: removed, Equivalent: equivalent})
	require.NoError(t, err)
	return h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(testRegion), Identifier: id, Current: current, Desired: desired, Patch: patch, Token: uuid.New().String(), State: state})
}

// requireDeleted reads the progress of a delete until FSx no longer has the file system.
func requireDeleted(t *testing.T, h *FileSystem, id string) {
	for range 5 {
		progress, err := h.Progress(t.Context(), native.RegionScope(testRegion), id, native.OperationDelete)
		if err != nil {
			require.ErrorIs(t, err, native.ErrNotFound)
			return
		}
		require.Equal(t, native.Progress{State: "DELETING", Waiting: "deleted"}, progress)
	}
	t.Fatal("the delete did not finish")
}

func Test_DeleteRetryTakesOneBackup(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewFileSystem(api)
	id := create(t, h, map[string]any{
		"FileSystemType": "OPENZFS", "StorageCapacity": 64, "SubnetIds": []any{"subnet-0a1b2c3d4"},
		"OpenZFSConfiguration": map[string]any{"DeploymentType": "SINGLE_AZ_1", "ThroughputCapacity": 64},
		"Tags":                 tags("team", "a"),
	})
	token, err := h.DeleteToken(t.Context(), native.RegionScope(testRegion), id)
	require.NoError(t, err)
	other, err := h.DeleteToken(t.Context(), native.RegionScope(testRegion), id)
	require.NoError(t, err)
	require.NotEqual(t, token, other, "each delete gets its own token")

	require.NoError(t, h.DeleteWithToken(t.Context(), native.RegionScope(testRegion), id, token))
	require.NoError(t, h.DeleteWithToken(t.Context(), native.RegionScope(testRegion), id, token), "a retry after a lost response is the same delete")
	require.Equal(t, 1, api.backupsOf(id))
	require.Equal(t, []types.Tag{{Key: aws.String("team"), Value: aws.String("a")}}, api.backups[0].tags, "the backup has the file system's tags, without the operation tag")

	progress, err := h.Progress(t.Context(), native.RegionScope(testRegion), id, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "DELETING", Waiting: "deleted"}, progress)
	_, err = h.Progress(t.Context(), native.RegionScope(testRegion), id, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	require.ErrorIs(t, h.DeleteWithToken(t.Context(), native.RegionScope(testRegion), id, token), native.ErrNotFound)
	require.Equal(t, 1, api.backupsOf(id), "Radius never deletes the backup")
}

func Test_FinalBackupByType(t *testing.T) {
	base := map[string]any{"StorageCapacity": 1200, "SubnetIds": []any{"subnet-0a1b2c3d4"}}
	lustre := func(deployment string, extra map[string]any) map[string]any {
		config := map[string]any{"DeploymentType": deployment}
		if throughput, ok := map[string]int{"PERSISTENT_1": 50, "PERSISTENT_2": 125}[deployment]; ok {
			config["PerUnitStorageThroughput"] = throughput
		}
		maps.Copy(config, extra)
		return with(base, map[string]any{"FileSystemType": "LUSTRE", "LustreConfiguration": config})
	}
	tests := []struct {
		name         string
		properties   map[string]any
		associations int
		backup       bool
	}{
		{"Windows", with(base, map[string]any{"FileSystemType": "WINDOWS", "WindowsConfiguration": map[string]any{"ThroughputCapacity": 32}}), 0, true},
		{"OpenZFS", with(base, map[string]any{"FileSystemType": "OPENZFS", "OpenZFSConfiguration": map[string]any{"DeploymentType": "SINGLE_AZ_1", "ThroughputCapacity": 64}}), 0, true},
		{"persistent Lustre", lustre("PERSISTENT_1", nil), 0, true},
		{"persistent Lustre with no association", lustre("PERSISTENT_2", nil), 0, true},
		{"persistent Lustre linked to S3 by an association", lustre("PERSISTENT_2", nil), 1, false},
		{"persistent Lustre linked to S3 by its import path", lustre("PERSISTENT_1", map[string]any{"ImportPath": "s3://bucket"}), 0, false},
		{"scratch Lustre", lustre("SCRATCH_2", nil), 0, false},
		{"ONTAP", with(base, map[string]any{"FileSystemType": "ONTAP", "OntapConfiguration": map[string]any{"DeploymentType": "SINGLE_AZ_1"}}), 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := newFakeAPI(awsfake.NewCloudControl())
			h := NewFileSystem(api)
			id := create(t, h, tt.properties)
			api.associations[id] = tt.associations
			require.NoError(t, h.Delete(t.Context(), native.RegionScope(testRegion), id))
			want := 0
			if tt.backup {
				want = 1
			}
			require.Equal(t, want, api.backupsOf(id))
			requireDeleted(t, h, id)
		})
	}

	t.Run("OpenZFS options the template set", func(t *testing.T) {
		api := newFakeAPI(awsfake.NewCloudControl())
		h := NewFileSystem(api)
		zfs := map[string]any{"DeploymentType": "SINGLE_AZ_1", "ThroughputCapacity": 64, "Options": []any{"DELETE_CHILD_VOLUMES_AND_SNAPSHOTS"}}
		withOptions := create(t, h, with(base, map[string]any{"FileSystemType": "OPENZFS", "OpenZFSConfiguration": zfs, "Tags": tags("team", "a")}))
		without := create(t, h, with(base, map[string]any{"FileSystemType": "OPENZFS", "OpenZFSConfiguration": map[string]any{"DeploymentType": "SINGLE_AZ_1", "ThroughputCapacity": 64}}))

		read, err := h.Read(t.Context(), native.RegionScope(testRegion), withOptions)
		require.NoError(t, err)
		require.Equal(t, tags("team", "a"), read["Tags"], "Read leaves the delete options tag out")

		require.NoError(t, h.Delete(t.Context(), native.RegionScope(testRegion), withOptions))
		require.NoError(t, h.Delete(t.Context(), native.RegionScope(testRegion), without))
		require.Equal(t, []types.DeleteFileSystemOpenZFSOption{types.DeleteFileSystemOpenZFSOptionDeleteChildVolumesAndSnapshots}, api.deleteOptions[withOptions])
		require.Nil(t, api.deleteOptions[without], "a template without Options sends none")
		for _, b := range api.backups {
			for _, tag := range b.tags {
				require.NotEqual(t, deleteOptionsTag, aws.ToString(tag.Key), "the final backup doesn't get the tag")
			}
		}
	})

	t.Run("associations can't be read", func(t *testing.T) {
		api := newFakeAPI(awsfake.NewCloudControl())
		h := NewFileSystem(api)
		id := create(t, h, lustre("PERSISTENT_2", nil))
		api.errs["DescribeDataRepositoryAssociations"] = fault("AccessDenied", "denied")
		require.ErrorContains(t, h.Delete(t.Context(), native.RegionScope(testRegion), id), "denied")
		require.NotContains(t, api.calls, "DeleteFileSystem")
	})
}

func Test_FinalBackupFails(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewFileSystem(api)
	id := create(t, h, lustre("1:05:00"))
	api.failBackup = true
	token, err := h.DeleteToken(t.Context(), native.RegionScope(testRegion), id)
	require.NoError(t, err)
	require.NoError(t, h.DeleteWithToken(t.Context(), native.RegionScope(testRegion), id, token))

	progress := finish(t, h, id, native.OperationDelete)
	require.Equal(t, "AVAILABLE", progress.State)
	require.Equal(t, "FSx stopped deleting the file system, which is AVAILABLE: The final backup failed.", progress.Failure.Message)
	_, err = h.Read(t.Context(), native.RegionScope(testRegion), id)
	require.NoError(t, err, "the file system stays")

	require.NoError(t, h.DeleteWithToken(t.Context(), native.RegionScope(testRegion), id, token), "FSx answers the same token with its first response")
	require.Equal(t, "FSx stopped deleting the file system, which is AVAILABLE: The final backup failed.", finish(t, h, id, native.OperationDelete).Failure.Message,
		"and doesn't delete again")
	require.Zero(t, api.backupsOf(id))

	// UCP clears the record's delete token after a failed delete, so the next DELETE sends a new one.
	retry, err := h.DeleteToken(t.Context(), native.RegionScope(testRegion), id)
	require.NoError(t, err)
	require.NotEqual(t, token, retry)
	require.NoError(t, h.DeleteWithToken(t.Context(), native.RegionScope(testRegion), id, retry))
	require.Equal(t, 1, api.backupsOf(id))
	requireDeleted(t, h, id)
}

// Test_Create_RestoreFileSystemType checks a restore whose template sets FileSystemType: "" is rejected before any call,
// while one that leaves it out or names the backup's type restores, and a create sent again from a lost create's
// record restores as it did before UCP rejected "".
func Test_Create_RestoreFileSystemType(t *testing.T) {
	restore := func(fileSystemType any) map[string]any {
		p := map[string]any{"BackupId": "backup-0a1b2c3d4", "SubnetIds": []any{"subnet-0a1b2c3d4"}}
		if fileSystemType != nil {
			p["FileSystemType"] = fileSystemType
		}
		return p
	}
	for name, tc := range map[string]struct {
		fileSystemType any
		fromRecord     bool
		rejected       bool
	}{
		"empty":                  {fileSystemType: "", rejected: true},
		"left out":               {},
		"the backup's type":      {fileSystemType: "OPENZFS"},
		"empty, from the record": {fileSystemType: "", fromRecord: true},
	} {
		t.Run(name, func(t *testing.T) {
			api := newFakeAPI(awsfake.NewCloudControl())
			api.sources["backup-0a1b2c3d4"] = openZFSBackup()
			_, err := NewFileSystem(api).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(testRegion), Properties: jsonValue(t, restore(tc.fileSystemType)), ClientToken: "token-a", FromRecord: tc.fromRecord})
			if !tc.rejected {
				require.NoError(t, err)
				require.Contains(t, api.calls, "CreateFileSystemFromBackup")
				return
			}
			var failure *native.Failure
			require.ErrorAs(t, err, &failure)
			require.Contains(t, failure.Message, "FileSystemType can't be empty")
			require.Equal(t, native.OutcomeRejected, failure.Outcome)
			require.Empty(t, api.calls, "nothing reaches AWS")
		})
	}
}

func Test_Create(t *testing.T) {
	ontap := map[string]any{
		"FileSystemType": "ONTAP", "StorageCapacity": 1024, "SubnetIds": []any{"subnet-0a1b2c3d4"},
		"OntapConfiguration": map[string]any{"DeploymentType": "SINGLE_AZ_1", "ThroughputCapacity": 128, "FsxAdminPassword": "Fsx-admin-one"},
	}
	request := native.CreateRequest{Scope: native.RegionScope(testRegion), Properties: jsonValue(t, ontap), ClientToken: "token-a"}

	t.Run("a resent create returns the first file system", func(t *testing.T) {
		api := newFakeAPI(awsfake.NewCloudControl())
		h := NewFileSystem(api)
		first, err := h.Create(t.Context(), request)
		require.NoError(t, err)
		again, err := h.Create(t.Context(), request)
		require.NoError(t, err)
		require.Equal(t, first, again)

		withoutPassword := request
		withoutPassword.Properties = jsonValue(t, with(ontap, map[string]any{"OntapConfiguration": map[string]any{"DeploymentType": "SINGLE_AZ_1", "ThroughputCapacity": 128}}))
		again, err = h.Create(t.Context(), withoutPassword)
		require.NoError(t, err, "FSx rejects the token with other properties, so the handler finds the file system by its tag")
		require.Equal(t, first, again)
		require.Equal(t, 1, api.store.Count(fileSystemType))
	})

	t.Run("a token FSx rejects with no tagged file system", func(t *testing.T) {
		api := newFakeAPI(awsfake.NewCloudControl())
		h := NewFileSystem(api)
		api.errs["CreateFileSystem"] = fault("IncompatibleParameterError", "other parameters")
		_, err := h.Create(t.Context(), request)
		require.ErrorContains(t, err, "other parameters")

		delete(api.errs, "CreateFileSystem")
		_, err = h.Create(t.Context(), request)
		require.NoError(t, err)
		other := request
		other.ClientToken = "token-b"
		id, err := h.Create(t.Context(), other)
		require.NoError(t, err)
		api.tokens[id] = "token-a"
		api.errs["CreateFileSystem"] = fault("IncompatibleParameterError", "other parameters")
		_, err = h.Create(t.Context(), request)
		var failure *native.Failure
		require.ErrorAs(t, err, &failure, "UCP can't tell which one it made")
		require.Equal(t, native.OutcomeUnknown, failure.Outcome)
		require.Contains(t, failure.Message, "2 FSx file systems")
		require.Contains(t, failure.Message, id)

		api.errs["DescribeFileSystems"] = fault("ThrottlingException", "slow down")
		_, err = h.Create(t.Context(), request)
		require.ErrorContains(t, err, "slow down")
	})

	t.Run("an ONTAP template with both agreeing throughput values, as a read gives them", func(t *testing.T) {
		api := &createInputs{fakeAPI: newFakeAPI(awsfake.NewCloudControl())}
		h := NewFileSystem(api)
		both := with(ontap, map[string]any{"OntapConfiguration": map[string]any{
			"DeploymentType": "SINGLE_AZ_1", "ThroughputCapacity": 256, "ThroughputCapacityPerHAPair": 256, "HAPairs": 1, "FsxAdminPassword": "Fsx-admin-one",
		}})
		id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(testRegion), Properties: jsonValue(t, both), ClientToken: "token-both"})
		require.NoError(t, err)
		// FSx takes ThroughputCapacity or ThroughputCapacityPerHAPair on create, not both.
		require.Len(t, api.inputs, 1)
		require.Nil(t, api.inputs[0].OntapConfiguration.ThroughputCapacity)
		require.Equal(t, int32(256), aws.ToInt32(api.inputs[0].OntapConfiguration.ThroughputCapacityPerHAPair))
		fs, ok := api.fileSystem(id)
		require.True(t, ok)
		require.Equal(t, int32(256), aws.ToInt32(fs.OntapConfiguration.ThroughputCapacity))
		require.Equal(t, int32(256), aws.ToInt32(fs.OntapConfiguration.ThroughputCapacityPerHAPair))
	})

	t.Run("restore from a backup", func(t *testing.T) {
		api := newFakeAPI(awsfake.NewCloudControl())
		h := NewFileSystem(api)
		api.addBackup("backup-0a1b2c3d4", jsonValue(t, lustre("1:05:00")))
		restore := map[string]any{"FileSystemType": "LUSTRE", "BackupId": "backup-0a1b2c3d4", "SubnetIds": []any{"subnet-0a1b2c3d4"}, "Tags": tags("team", "a")}
		id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(testRegion), Properties: jsonValue(t, restore), ClientToken: "token-r"})
		require.NoError(t, err)
		require.Contains(t, api.calls, "CreateFileSystemFromBackup")
		again, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(testRegion), Properties: jsonValue(t, restore), ClientToken: "token-r"})
		require.NoError(t, err)
		require.Equal(t, id, again)

		// A delete that finds a lost create sends it again with the last create's values, which leave out the
		// write-only BackupId, so the handler calls CreateFileSystem. FSx scopes the token to the file system, so it
		// rejects the token with other parameters, and the handler finds the restored file system by its tag.
		withoutBackup := maps.Clone(restore)
		delete(withoutBackup, "BackupId")
		api.calls = nil
		resent, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(testRegion), Properties: jsonValue(t, withoutBackup), ClientToken: "token-r"})
		require.NoError(t, err)
		require.Equal(t, id, resent, "the resend finds the restored file system")
		require.Contains(t, api.calls, "CreateFileSystem")
		require.Equal(t, 1, api.store.Count(fileSystemType), "no second file system")

		_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(testRegion), Properties: jsonValue(t, with(restore, map[string]any{"OntapConfiguration": map[string]any{}})), ClientToken: "t"})
		failure := &native.Failure{}
		require.ErrorAs(t, err, &failure)
		require.Equal(t, "An FSx file system restored from BackupId can't also set OntapConfiguration.", failure.Message)
		require.Equal(t, native.OutcomeRejected, failure.Outcome)

		api.errs["CreateFileSystemFromBackup"] = fault("BackupNotFound", "no backup")
		_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(testRegion), Properties: jsonValue(t, restore), ClientToken: "token-s"})
		require.ErrorContains(t, err, "no backup")
	})

	t.Run("errors", func(t *testing.T) {
		api := newFakeAPI(awsfake.NewCloudControl())
		h := NewFileSystem(api)
		_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(testRegion), Properties: map[string]any{"StorageCapacity": "big"}, ClientToken: "t"})
		require.Error(t, err)
		_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(testRegion), Properties: map[string]any{"BackupId": "b", "StorageCapacity": "big"}, ClientToken: "t"})
		require.Error(t, err)
		api.errs["CreateFileSystem"] = fault("BadRequest", "invalid subnet")
		_, err = h.Create(t.Context(), request)
		require.ErrorContains(t, err, "invalid subnet")

		_, err = NewFileSystem(noFileSystem{api}).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(testRegion), Properties: map[string]any{}, ClientToken: "t"})
		require.ErrorContains(t, err, "returned no file system ID")
	})
}

func Test_Read_Passwords(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewFileSystem(api)
	ids := []string{
		create(t, h, map[string]any{
			"FileSystemType": "ONTAP", "StorageCapacity": 1024, "SubnetIds": []any{"subnet-0a1b2c3d4"},
			"OntapConfiguration": map[string]any{"DeploymentType": "SINGLE_AZ_1", "ThroughputCapacity": 128, "FsxAdminPassword": "ontap-admin-secret"},
		}),
		create(t, h, map[string]any{
			"FileSystemType": "WINDOWS", "StorageCapacity": 32, "SubnetIds": []any{"subnet-0a1b2c3d4"},
			"WindowsConfiguration": map[string]any{
				"ThroughputCapacity": 32, "Aliases": []any{"files.example.com"},
				"SelfManagedActiveDirectoryConfiguration": map[string]any{
					"DomainName": "example.com", "UserName": "joiner", "Password": "ad-join-secret", "DnsIps": []any{"10.0.0.1"},
					"DomainJoinServiceAccountSecret": "arn:aws:secretsmanager:us-west-2:111122223333:secret:join",
				},
			},
		}),
	}
	fs, ok := api.fileSystem(ids[0])
	require.True(t, ok)
	require.Equal(t, "ontap-admin-secret", aws.ToString(fs.OntapConfiguration.FsxAdminPassword), "the fake returns the password, as if AWS did")

	listed, err := h.List(t.Context(), native.RegionScope(testRegion))
	require.NoError(t, err)
	require.Len(t, listed, 2)
	for _, id := range ids {
		read, err := h.Read(t.Context(), native.RegionScope(testRegion), id)
		require.NoError(t, err)
		for _, v := range []any{read, listed} {
			b, err := json.Marshal(v)
			require.NoError(t, err)
			require.NotContains(t, string(b), "ontap-admin-secret")
			require.NotContains(t, string(b), "ad-join-secret")
		}
	}
	windows, err := h.Read(t.Context(), native.RegionScope(testRegion), ids[1])
	require.NoError(t, err)
	ad := asMap(asMap(windows["WindowsConfiguration"])["SelfManagedActiveDirectoryConfiguration"])
	require.Equal(t, "arn:aws:secretsmanager:us-west-2:111122223333:secret:join", ad["DomainJoinServiceAccountSecret"], "a pointer to a secret is not a secret")
	require.Equal(t, []any{"files.example.com"}, asMap(windows["WindowsConfiguration"])["Aliases"])
}

func Test_Read_Configurations(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewFileSystem(api)
	properties := []map[string]any{
		{
			"FileSystemType": "LUSTRE", "StorageCapacity": 1200, "SubnetIds": []any{"subnet-0a1b2c3d4"},
			"LustreConfiguration": map[string]any{"DeploymentType": "PERSISTENT_1", "PerUnitStorageThroughput": 50, "ImportPath": "s3://bucket/data", "DataCompressionType": "LZ4"},
		},
		{
			"FileSystemType": "OPENZFS", "StorageCapacity": 64, "SubnetIds": []any{"subnet-0a1b2c3d4"},
			"OpenZFSConfiguration": map[string]any{
				"DeploymentType": "MULTI_AZ_1", "ThroughputCapacity": 160, "PreferredSubnetId": "subnet-0a1b2c3d4", "RouteTableIds": []any{"rtb-0a1b2c3d1"},
				"Options": []any{"DELETE_CHILD_VOLUMES_AND_SNAPSHOTS"},
			},
		},
	}
	for _, p := range properties {
		id := create(t, h, p)
		read, err := h.Read(t.Context(), native.RegionScope(testRegion), id)
		require.NoError(t, err)
		for k, v := range awsapi.Without(jsonValue(t, p), "OpenZFSConfiguration") {
			config, ok := v.(map[string]any)
			if !ok {
				require.Equal(t, v, read[k], k)
				continue
			}
			for name, value := range config {
				require.Equal(t, value, asMap(read[k])[name], k+"/"+name, "AWS adds the defaults of what the template leaves out")
			}
		}
		require.Equal(t, id, read["Id"])
		require.Equal(t, arnPrefix+id, read["ResourceARN"])
	}
	listed, err := h.List(t.Context(), native.RegionScope(testRegion))
	require.NoError(t, err)
	zfs := listed[1].Properties
	require.Equal(t, "fsvol-0123", zfs["RootVolumeId"])
	config := asMap(zfs["OpenZFSConfiguration"])
	require.NotContains(t, config, "Options", "Options is write-only")
	for name, value := range map[string]any{"DeploymentType": "MULTI_AZ_1", "ThroughputCapacity": 160.0, "PreferredSubnetId": "subnet-0a1b2c3d4", "RouteTableIds": []any{"rtb-0a1b2c3d1"}} {
		require.Equal(t, value, config[name], name)
	}
	require.Equal(t, "abcdef", listed[0].Properties["LustreMountName"])
}

func Test_Update(t *testing.T) {
	ontap := func(extra map[string]any) map[string]any {
		config := map[string]any{
			"DeploymentType": "MULTI_AZ_1", "PreferredSubnetId": "subnet-0a1b2c3d4", "ThroughputCapacity": 128, "FsxAdminPassword": "Fsx-admin-one",
			"RouteTableIds": []any{"rtb-0a1b2c3d1", "rtb-0a1b2c3d2"},
		}
		maps.Copy(config, extra)
		return map[string]any{"FileSystemType": "ONTAP", "StorageCapacity": 1024, "SubnetIds": []any{"subnet-0a1b2c3d4", "subnet-0b2c3d4e5"}, "OntapConfiguration": config}
	}
	windows := func(extra map[string]any) map[string]any {
		ad := map[string]any{"DomainName": "example.com", "UserName": "joiner", "Password": "ad-one", "DnsIps": []any{"10.0.0.1"}}
		maps.Copy(ad, extra)
		return map[string]any{"FileSystemType": "WINDOWS", "StorageCapacity": 32, "SubnetIds": []any{"subnet-0a1b2c3d4"},
			"WindowsConfiguration": map[string]any{"ThroughputCapacity": 32, "SelfManagedActiveDirectoryConfiguration": ad}}
	}
	tests := []struct {
		name    string
		base    map[string]any
		desired map[string]any
		unsent  []string
		want    *fsx.UpdateFileSystemInput
	}{
		{
			name:    "route tables and a changed admin password",
			base:    ontap(nil),
			desired: ontap(map[string]any{"RouteTableIds": []any{"rtb-0a1b2c3d2", "rtb-0a1b2c3d3"}, "FsxAdminPassword": "Fsx-admin-two"}),
			want: &fsx.UpdateFileSystemInput{OntapConfiguration: &types.UpdateFileSystemOntapConfiguration{
				AddRouteTableIds: []string{"rtb-0a1b2c3d3"}, RemoveRouteTableIds: []string{"rtb-0a1b2c3d1"}, FsxAdminPassword: aws.String("Fsx-admin-two"),
			}},
		},
		{
			name:    "an unchanged admin password isn't sent",
			base:    ontap(nil),
			desired: ontap(map[string]any{"ThroughputCapacity": 256}),
			unsent:  []string{"OntapConfiguration/FsxAdminPassword"},
			want:    &fsx.UpdateFileSystemInput{OntapConfiguration: &types.UpdateFileSystemOntapConfiguration{ThroughputCapacity: aws.Int32(256)}},
		},
		{
			name:    "a throughput capacity set both as a total and per HA pair is sent once",
			base:    ontap(nil),
			desired: ontap(map[string]any{"ThroughputCapacity": 256, "ThroughputCapacityPerHAPair": 256}),
			unsent:  []string{"OntapConfiguration/FsxAdminPassword"},
			want:    &fsx.UpdateFileSystemInput{OntapConfiguration: &types.UpdateFileSystemOntapConfiguration{ThroughputCapacityPerHAPair: aws.Int32(256)}},
		},
		{
			name:    "a removed property keeps AWS's value",
			base:    ontap(map[string]any{"WeeklyMaintenanceStartTime": "1:05:00"}),
			desired: ontap(nil),
			unsent:  []string{"OntapConfiguration/FsxAdminPassword"},
		},
		{
			name:    "a new Active Directory password sends the user name with it",
			base:    windows(nil),
			desired: windows(map[string]any{"Password": "ad-two"}),
			want: &fsx.UpdateFileSystemInput{WindowsConfiguration: &types.UpdateFileSystemWindowsConfiguration{
				SelfManagedActiveDirectoryConfiguration: &types.SelfManagedActiveDirectoryConfigurationUpdates{UserName: aws.String("joiner"), Password: aws.String("ad-two")},
			}},
		},
		{
			name:    "a new user name sends the password with it",
			base:    windows(nil),
			desired: windows(map[string]any{"UserName": "other", "DnsIps": []any{"10.0.0.2"}}),
			unsent:  []string{"WindowsConfiguration/SelfManagedActiveDirectoryConfiguration/Password"},
			want: &fsx.UpdateFileSystemInput{WindowsConfiguration: &types.UpdateFileSystemWindowsConfiguration{
				SelfManagedActiveDirectoryConfiguration: &types.SelfManagedActiveDirectoryConfigurationUpdates{UserName: aws.String("other"), Password: aws.String("ad-one"), DnsIps: []string{"10.0.0.2"}},
			}},
		},
		{
			name:    "top-level properties",
			base:    lustre("1:05:00"),
			desired: with(lustre("1:05:00"), map[string]any{"StorageCapacity": 2400, "FileSystemTypeVersion": "2.15"}),
			want:    &fsx.UpdateFileSystemInput{StorageCapacity: aws.Int32(2400), FileSystemTypeVersion: aws.String("2.15")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := newFakeAPI(awsfake.NewCloudControl())
			recorder := &updates{fakeAPI: api}
			h := NewFileSystem(recorder)
			id := create(t, h, tt.base)
			require.NoError(t, update(t, h, id, tt.base, tt.desired, tt.unsent...))
			if tt.want == nil {
				require.Empty(t, recorder.inputs)
				return
			}
			require.Len(t, recorder.inputs, 1)
			tt.want.FileSystemId = aws.String(id)
			tt.want.ClientRequestToken = recorder.inputs[0].ClientRequestToken
			require.NotEmpty(t, aws.ToString(tt.want.ClientRequestToken), "the update sends its token")
			require.Equal(t, tt.want, recorder.inputs[0])
			require.True(t, finish(t, h, id, native.OperationUpdate).Done)
		})
	}

	t.Run("a whole configuration the file system had none of", func(t *testing.T) {
		current := map[string]any{}
		desired := map[string]any{"OpenZFSConfiguration": map[string]any{"ThroughputCapacity": 128.0, "DeploymentType": "SINGLE_AZ_1"}}
		patch := jsondiff.Patch{{Type: jsondiff.OperationAdd, Path: "/OpenZFSConfiguration", Value: desired["OpenZFSConfiguration"]}}
		changes := configChanges("OpenZFSConfiguration", native.UpdateRequest{Current: current, Desired: desired, Patch: patch})
		require.Equal(t, map[string]any{"ThroughputCapacity": 128.0}, changes, "DeploymentType can't change, and UCP rejects a change to it")
	})

	t.Run("errors", func(t *testing.T) {
		api := newFakeAPI(awsfake.NewCloudControl())
		h := NewFileSystem(api)
		require.ErrorIs(t, h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(testRegion), Identifier: "fs-00000000deadbeef"}), native.ErrNotFound)
		id := create(t, h, lustre("1:05:00"))
		err := h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(testRegion), Identifier: id, Desired: map[string]any{"StorageCapacity": "big"},
			Patch: jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/StorageCapacity"}}})
		require.Error(t, err)
	})
}

func Test_Progress(t *testing.T) {
	t.Run("an update waits for its administrative action, but not for an optimization", func(t *testing.T) {
		api := newFakeAPI(awsfake.NewCloudControl())
		h := NewFileSystem(api)
		base := map[string]any{"FileSystemType": "WINDOWS", "StorageCapacity": 32, "SubnetIds": []any{"subnet-0a1b2c3d4"}, "WindowsConfiguration": map[string]any{"ThroughputCapacity": 32}}
		id := create(t, h, base)
		require.NoError(t, update(t, h, id, base, with(base, map[string]any{"StorageCapacity": 64})))
		progress, err := h.Progress(t.Context(), native.RegionScope(testRegion), id, native.OperationUpdate)
		require.NoError(t, err)
		require.Equal(t, native.Progress{State: "FILE_SYSTEM_UPDATE IN_PROGRESS", Waiting: "COMPLETED"}, progress)
		progress, err = h.Progress(t.Context(), native.RegionScope(testRegion), id, native.OperationUpdate)
		require.NoError(t, err)
		require.Equal(t, native.Progress{Done: true, State: "AVAILABLE"}, progress, "the storage optimization still runs")
	})

	t.Run("an update whose administrative action fails", func(t *testing.T) {
		api := newFakeAPI(awsfake.NewCloudControl())
		h := NewFileSystem(api)
		base := map[string]any{"FileSystemType": "WINDOWS", "StorageCapacity": 32, "SubnetIds": []any{"subnet-0a1b2c3d4"}, "WindowsConfiguration": map[string]any{"ThroughputCapacity": 32}}
		id := create(t, h, base)
		require.NoError(t, update(t, h, id, base, with(base, map[string]any{"StorageCapacity": 64})))
		require.Nil(t, finish(t, h, id, native.OperationUpdate).Failure)

		api.failUpdate = "The throughput capacity is not supported."
		desired := with(base, map[string]any{"StorageCapacity": 64, "WindowsConfiguration": map[string]any{"ThroughputCapacity": 4608}})
		require.NoError(t, update(t, h, id, base, desired))
		progress := finish(t, h, id, native.OperationUpdate)
		require.Equal(t, "FSx failed the FILE_SYSTEM_UPDATE: The throughput capacity is not supported.", progress.Failure.Message)

		require.NoError(t, update(t, h, id, base, with(base, map[string]any{"StorageCapacity": 64, "WindowsConfiguration": map[string]any{"ThroughputCapacity": 64}})))
		require.Nil(t, finish(t, h, id, native.OperationUpdate).Failure, "a later update that succeeds is done, though an earlier one failed")
	})

	t.Run("an update with no calls after one that failed", func(t *testing.T) {
		api := newFakeAPI(awsfake.NewCloudControl())
		h := NewFileSystem(api)
		base := map[string]any{"FileSystemType": "WINDOWS", "StorageCapacity": 32, "SubnetIds": []any{"subnet-0a1b2c3d4"}, "WindowsConfiguration": map[string]any{"ThroughputCapacity": 32}}
		id := create(t, h, base)
		api.failUpdate = "The throughput capacity is not supported."
		require.NoError(t, update(t, h, id, base, with(base, map[string]any{"WindowsConfiguration": map[string]any{"ThroughputCapacity": 4608}})))
		require.NotNil(t, finish(t, h, id, native.OperationUpdate).Failure)

		api.calls = nil
		removed := maps.Clone(base)
		delete(removed, "StorageCapacity")
		require.NoError(t, update(t, h, id, base, removed))
		require.NotContains(t, api.calls, "UpdateFileSystem", "FSx keeps a removed StorageCapacity")
		require.Nil(t, finish(t, h, id, native.OperationUpdate).Failure, "the update made no action, so the earlier failure isn't its")
	})

	t.Run("an update with no administrative action after one that failed", func(t *testing.T) {
		api := newFakeAPI(awsfake.NewCloudControl())
		h := NewFileSystem(api)
		base := map[string]any{"FileSystemType": "WINDOWS", "StorageCapacity": 32, "SubnetIds": []any{"subnet-0a1b2c3d4"}, "WindowsConfiguration": map[string]any{"ThroughputCapacity": 32}}
		id := create(t, h, base)
		api.failUpdate = "The throughput capacity is not supported."
		require.NoError(t, update(t, h, id, base, with(base, map[string]any{"WindowsConfiguration": map[string]any{"ThroughputCapacity": 4608}})))
		require.NotNil(t, finish(t, h, id, native.OperationUpdate).Failure)

		tagged := with(base, map[string]any{"Tags": tags("env", "dev")})
		api.calls = nil
		require.NoError(t, update(t, h, id, base, tagged))
		require.Equal(t, []string{"TagResource"}, slices.DeleteFunc(api.calls, func(c string) bool { return strings.HasPrefix(c, "Describe") }), "only the template's tags: the baseline is on UCP's record")
		require.Nil(t, finish(t, h, id, native.OperationUpdate).Failure, "a tag change makes no administrative action, so the earlier failure isn't its")
		fs, _ := api.fileSystem(id)
		require.Empty(t, presentTags(fs.Tags, []string{updateBaselineTag}), "the baseline is on UCP's record, not a tag")

		api.failUpdate = "The throughput capacity is not supported."
		api.calls = nil
		require.NoError(t, update(t, h, id, tagged, with(tagged, map[string]any{"WindowsConfiguration": map[string]any{"ThroughputCapacity": 2048}})))
		require.Equal(t, []string{"UpdateFileSystem"}, slices.DeleteFunc(api.calls, func(c string) bool { return strings.HasPrefix(c, "Describe") }))
		require.NotNil(t, finish(t, h, id, native.OperationUpdate).Failure, "a new failed action is the update's")
	})

	t.Run("a Lustre update waits while the file system is updating", func(t *testing.T) {
		api := newFakeAPI(awsfake.NewCloudControl())
		h := NewFileSystem(api)
		id := create(t, h, lustre("1:05:00"))
		require.NoError(t, update(t, h, id, lustre("1:05:00"), lustre("2:05:00")))
		progress, err := h.Progress(t.Context(), native.RegionScope(testRegion), id, native.OperationUpdate)
		require.NoError(t, err)
		require.Equal(t, native.Progress{State: "UPDATING", Waiting: "AVAILABLE"}, progress)
	})

	t.Run("failures", func(t *testing.T) {
		api := newFakeAPI(awsfake.NewCloudControl())
		h := NewFileSystem(api)
		id := create(t, h, lustre("1:05:00"))
		api.lifecycle[id] = types.FileSystemLifecycleFailed
		api.failures[id] = "The subnet has no free IP addresses."
		progress, err := h.Progress(t.Context(), native.RegionScope(testRegion), id, native.OperationCreate)
		require.NoError(t, err)
		require.Equal(t, `AWS reports the resource as "FAILED": The subnet has no free IP addresses.`, progress.Failure.Message)

		api.lifecycle[id] = types.FileSystemLifecycleMisconfigured
		delete(api.failures, id)
		progress, err = h.Progress(t.Context(), native.RegionScope(testRegion), id, native.OperationUpdate)
		require.NoError(t, err)
		require.Equal(t, `AWS reports the file system as "MISCONFIGURED"`, progress.Failure.Message)

		_, err = h.Progress(t.Context(), native.RegionScope(testRegion), "fs-00000000deadbeef", native.OperationCreate)
		require.ErrorIs(t, err, native.ErrNotFound)
	})
}

func Test_ReadErrors(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewFileSystem(api)
	create(t, h, lustre("1:05:00"))
	api.errs["DescribeFileSystems"] = fault("ThrottlingException", "slow down")
	_, err := h.Read(t.Context(), native.RegionScope(testRegion), "fs-00000000000000001")
	require.ErrorContains(t, err, "slow down")
	_, err = h.List(t.Context(), native.RegionScope(testRegion))
	require.ErrorContains(t, err, "slow down")
	_, err = NewFileSystem(noFileSystem{api}).Read(t.Context(), native.RegionScope(testRegion), "fs-00000000000000001")
	require.ErrorIs(t, err, native.ErrNotFound)
}

func Test_Equivalent(t *testing.T) {
	arn := "arn:aws:kms:us-west-2:111122223333:key/1234abcd"
	require.True(t, equivalent("KmsKeyId", "1234abcd", arn))
	require.True(t, equivalent("KmsKeyId", arn, arn))
	require.False(t, equivalent("KmsKeyId", "alias/fsx", arn), "an alias needs the record")
	require.True(t, sameAlias("KmsKeyId", "alias/fsx", arn))
	require.True(t, sameAlias("KmsKeyId", "arn:aws:kms:us-west-2:111122223333:alias/fsx", arn))
	require.False(t, sameAlias("KmsKeyId", "1234abcd", arn))
	require.False(t, sameAlias("Other", "alias/fsx", arn))
	require.False(t, sameAlias("KmsKeyId", 1, arn))
	require.False(t, equivalent("KmsKeyId", "5678efgh", arn))
	require.False(t, equivalent("StorageType", "ssd", "SSD"))
	require.False(t, equivalent("KmsKeyId", 1, arn))
}

func Test_Schema(t *testing.T) {
	parsed := struct {
		WriteOnly  []string `json:"writeOnlyProperties"`
		CreateOnly []string `json:"createOnlyProperties"`
	}{}
	require.NoError(t, json.Unmarshal([]byte(schema(t)), &parsed))
	require.Contains(t, parsed.WriteOnly, "/properties/OntapConfiguration/FsxAdminPassword")
	require.Contains(t, parsed.WriteOnly, "/properties/WindowsConfiguration/SelfManagedActiveDirectoryConfiguration/Password")
	require.NotContains(t, parsed.WriteOnly, "/properties/WindowsConfiguration/SelfManagedActiveDirectoryConfiguration/DomainJoinServiceAccountSecret", "it only points to a secret")
	for config, fields := range updatable {
		for _, field := range fields {
			require.NotContains(t, parsed.CreateOnly, "/properties/"+config+"/"+field, "UpdateFileSystem can change it")
		}
	}
}

func Test_Options(t *testing.T) {
	h := NewFileSystem(newFakeAPI(awsfake.NewCloudControl()))
	require.Equal(t, fileSystemType, h.TypeName())
	require.Equal(t, native.RecoverByResend, h.Options().Recovery)
	var options fsx.Options
	inRegion("eu-west-2")(&options)
	require.Equal(t, "eu-west-2", options.Region)
}

// Test_UpdatesEveryUpdatableProperty checks that Update applies every property the schema lets a deploy change,
// including those inside each configuration, so UCP never records a change AWS didn't get. Any other property must be
// create-only, which UCP rejects.
func Test_UpdatesEveryUpdatableProperty(t *testing.T) {
	configs := slices.Sorted(maps.Keys(updatable))
	require.ElementsMatch(t, nativetest.Updatable(t, schema(t)), append([]string{"FileSystemTypeVersion", "NetworkType", "StorageCapacity", "StorageType", "Tags"}, configs...))

	var doc struct {
		Properties map[string]struct {
			Ref string `json:"$ref"`
		} `json:"properties"`
		Definitions map[string]struct {
			Properties map[string]any `json:"properties"`
		} `json:"definitions"`
		CreateOnly []string `json:"createOnlyProperties"`
	}
	require.NoError(t, json.Unmarshal([]byte(schema(t)), &doc))
	for _, config := range configs {
		definition := doc.Definitions[strings.TrimPrefix(doc.Properties[config].Ref, "#/definitions/")]
		want := []string{}
		for name := range definition.Properties {
			if !slices.Contains(doc.CreateOnly, "/properties/"+config+"/"+name) {
				want = append(want, name)
			}
		}
		require.ElementsMatch(t, want, updatable[config], config)
	}
}

// Test_ReservedTags checks that a template can't set a tag the handler keeps its own state in: a create or an update
// with one is rejected before any change, so a template can't hide a failed update or choose how a delete removes
// child volumes.
func Test_ReservedTags(t *testing.T) {
	base := map[string]any{"FileSystemType": "OPENZFS", "StorageCapacity": 64, "SubnetIds": []any{"subnet-0a1b2c3d4"}, "OpenZFSConfiguration": map[string]any{"DeploymentType": "SINGLE_AZ_1", "ThroughputCapacity": 64}}
	requireRejected := func(t *testing.T, err error, key string) {
		t.Helper()
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.ClientError)
		require.Equal(t, native.OutcomeRejected, failure.Outcome)
		require.Contains(t, failure.Message, key)
	}

	for _, key := range []string{updateBaselineTag, deleteOptionsTag, awsapi.OperationTag} {
		t.Run("create with "+key, func(t *testing.T) {
			api := newFakeAPI(awsfake.NewCloudControl())
			h := NewFileSystem(api)
			_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(testRegion), Properties: jsonValue(t, with(base, map[string]any{"Tags": tags(key, "x")})), ClientToken: uuid.New().String()})
			requireRejected(t, err, key)
			require.Empty(t, api.calls, "nothing reached AWS")
		})
	}

	t.Run("an update can't hide its failure", func(t *testing.T) {
		api := newFakeAPI(awsfake.NewCloudControl())
		h := NewFileSystem(api)
		id := create(t, h, base)
		api.failUpdate = "The throughput capacity is not supported."
		api.calls = nil
		hidden := with(base, map[string]any{
			"Tags":                 tags(updateBaselineTag, "2099-01-01T00:00:00Z"),
			"OpenZFSConfiguration": map[string]any{"DeploymentType": "SINGLE_AZ_1", "ThroughputCapacity": 4096},
		})
		requireRejected(t, update(t, h, id, base, hidden), updateBaselineTag)
		require.NotContains(t, api.calls, "UpdateFileSystem")
		require.NotContains(t, api.calls, "TagResource")
	})

	t.Run("an update can't choose the delete's options", func(t *testing.T) {
		api := newFakeAPI(awsfake.NewCloudControl())
		h := NewFileSystem(api)
		id := create(t, h, base)
		api.calls = nil
		requireRejected(t, update(t, h, id, base, with(base, map[string]any{"Tags": tags(deleteOptionsTag, "DELETE_CHILD_VOLUMES_AND_SNAPSHOTS")})), deleteOptionsTag)
		require.NotContains(t, api.calls, "TagResource")
		require.NoError(t, h.Delete(t.Context(), native.RegionScope(testRegion), id))
		require.Nil(t, api.deleteOptions[id], "the delete sends no options the template didn't set as Options")
	})
}

// templateTags returns n template tags.
func templateTags(n int) []any {
	out := []any{}
	for i := range n {
		out = append(out, map[string]any{"Key": fmt.Sprintf("key-%02d", i), "Value": "v"})
	}
	return out
}

func zfsWithOptions(n int) map[string]any {
	return map[string]any{
		"FileSystemType": "OPENZFS", "StorageCapacity": 64, "SubnetIds": []any{"subnet-0a1b2c3d4"},
		"OpenZFSConfiguration": map[string]any{"DeploymentType": "SINGLE_AZ_1", "ThroughputCapacity": 64, "Options": []any{"DELETE_CHILD_VOLUMES_AND_SNAPSHOTS"}},
		"Tags":                 templateTags(n),
	}
}

// Test_TagLimit checks that a template whose tags, with the ones Radius adds, are more than FSx's 50 fails with 400
// before any AWS call, and says how many the template may set.
func Test_TagLimit(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		tests := []struct {
			name       string
			properties map[string]any
			message    string
		}{
			{"49 tags and the operation tag fit", with(lustre("1:05:00"), map[string]any{"Tags": templateTags(49)}), ""},
			{"50 tags and the operation tag don't", with(lustre("1:05:00"), map[string]any{"Tags": templateTags(50)}), "Radius needs 1 of them, so Tags can have at most 49. The template sets 50."},
			{"48 tags and the delete options tag fit", zfsWithOptions(48), ""},
			{"49 tags and the delete options tag don't", zfsWithOptions(49), "Radius needs 2 of them, so Tags can have at most 48. The template sets 49."},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				api := newFakeAPI(awsfake.NewCloudControl())
				h := NewFileSystem(api)
				_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(testRegion), Properties: jsonValue(t, tt.properties), ClientToken: uuid.New().String()})
				if tt.message == "" {
					require.NoError(t, err)
					return
				}
				var failure *native.Failure
				require.ErrorAs(t, err, &failure)
				require.True(t, failure.ClientError)
				require.Equal(t, native.OutcomeRejected, failure.Outcome)
				require.Contains(t, failure.Message, tt.message)
				require.Empty(t, api.calls, "no AWS call")
			})
		}
	})

	t.Run("update", func(t *testing.T) {
		api := newFakeAPI(awsfake.NewCloudControl())
		h := NewFileSystem(api)
		base := lustre("1:05:00")
		id := create(t, h, base)
		full := with(base, map[string]any{"Tags": templateTags(50)})

		api.calls = nil
		err := update(t, h, id, base, full)
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.Contains(t, failure.Message, "Radius needs 1 of them, so Tags can have at most 49. The template sets 50.", "the operation tag is still there")
		require.Empty(t, slices.DeleteFunc(api.calls, func(c string) bool { return c == "DescribeFileSystems" }), "no call changes AWS")

		require.NoError(t, h.Cleanup(t.Context(), native.RegionScope(testRegion), id, api.tokens[id]))
		require.NoError(t, update(t, h, id, base, full), "once the operation tag is gone, the template gets all 50")
		require.True(t, finish(t, h, id, native.OperationUpdate).Done)
		read, err := h.Read(t.Context(), native.RegionScope(testRegion), id)
		require.NoError(t, err)
		require.Len(t, read["Tags"], 50)
	})
}

// Test_Cleanup checks that Cleanup removes the operation tag of the file system's own create and the baseline tag of
// older versions, keeps the delete options tag and the operation tag of another alias's create, and makes no call when
// there is nothing to remove.
func Test_Cleanup(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewFileSystem(api)
	id := create(t, h, zfsWithOptions(1))
	token := api.tokens[id]
	fs, _ := api.fileSystem(id)
	_, err := api.TagResource(t.Context(), &fsx.TagResourceInput{ResourceARN: fs.ResourceARN, Tags: []types.Tag{{Key: aws.String(updateBaselineTag), Value: aws.String("2026-11-05T05:27:51Z")}}})
	require.NoError(t, err)
	before, err := h.Read(t.Context(), native.RegionScope(testRegion), id)
	require.NoError(t, err)

	require.NoError(t, h.Cleanup(t.Context(), native.RegionScope(testRegion), id, "another-create"))
	fs, _ = api.fileSystem(id)
	require.Equal(t, []string{awsapi.OperationTag, deleteOptionsTag}, presentTags(fs.Tags, reservedTags), "another alias's create still needs its tag")

	require.NoError(t, h.Cleanup(t.Context(), native.RegionScope(testRegion), id, token))
	fs, _ = api.fileSystem(id)
	require.Equal(t, []string{deleteOptionsTag}, presentTags(fs.Tags, reservedTags), "a delete still needs the options")
	after, err := h.Read(t.Context(), native.RegionScope(testRegion), id)
	require.NoError(t, err)
	require.Equal(t, before, after, "Read never showed the tags")

	api.calls = nil
	require.NoError(t, h.Cleanup(t.Context(), native.RegionScope(testRegion), id, token))
	require.Equal(t, []string{"DescribeFileSystems"}, api.calls, "nothing left to remove")

	require.ErrorIs(t, h.Cleanup(t.Context(), native.RegionScope(testRegion), unknownFileSystem, token), native.ErrNotFound)
}

// Test_UpdateToken checks that an update sent again with the same token and input is the same request to FSx, so FSx
// applies it once, and that the token FSx gets fits its rules and reveals nothing of the input.
func Test_UpdateToken(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	recorder := &updates{fakeAPI: api}
	h := NewFileSystem(recorder)
	base := lustre("1:05:00")
	id := create(t, h, base)
	desired := jsonValue(t, lustre("2:05:00"))
	current, err := h.Read(t.Context(), native.RegionScope(testRegion), id)
	require.NoError(t, err)
	patch, err := jsondiff.Compare(current, desired)
	require.NoError(t, err)
	request := native.UpdateRequest{Scope: native.RegionScope(testRegion), Identifier: id, Current: current, Desired: desired, Patch: patch, Token: uuid.New().String()}

	require.NoError(t, h.Update(t.Context(), request))
	require.NoError(t, h.Update(t.Context(), request), "a resent update")
	require.Len(t, recorder.inputs, 2)
	token := aws.ToString(recorder.inputs[0].ClientRequestToken)
	require.Equal(t, token, aws.ToString(recorder.inputs[1].ClientRequestToken))
	require.Regexp(t, tokenPattern, token)
	require.Len(t, api.actions[id], 1, "one update, not two")

	other := request
	other.Desired = jsonValue(t, lustre("3:05:00"))
	other.Patch, err = jsondiff.Compare(current, other.Desired)
	require.NoError(t, err)
	require.NoError(t, h.Update(t.Context(), other), "other values with the same update token are a new FSx request")
	require.NotEqual(t, token, aws.ToString(recorder.inputs[2].ClientRequestToken))

	again := request
	again.Token = uuid.New().String()
	require.NoError(t, h.Update(t.Context(), again))
	require.NotEqual(t, token, aws.ToString(recorder.inputs[3].ClientRequestToken), "a new update gets a new token")

	none := request
	none.Token = ""
	require.NoError(t, h.Update(t.Context(), none))
	require.Nil(t, recorder.inputs[4].ClientRequestToken, "without a token, the SDK makes one")
}

// Test_UpdateProgress_OlderBaselineTag finishes an update an older version started, which put the baseline in a tag
// instead of UCP's record.
func Test_UpdateProgress_OlderBaselineTag(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewFileSystem(api)
	base := map[string]any{"FileSystemType": "WINDOWS", "StorageCapacity": 32, "SubnetIds": []any{"subnet-0a1b2c3d4"}, "WindowsConfiguration": map[string]any{"ThroughputCapacity": 32}}
	id := create(t, h, base)
	api.failUpdate = "The throughput capacity is not supported."
	require.NoError(t, update(t, h, id, base, with(base, map[string]any{"WindowsConfiguration": map[string]any{"ThroughputCapacity": 64}})))
	require.NotNil(t, finish(t, h, id, native.OperationUpdate).Failure)

	baseline, err := h.UpdateState(t.Context(), native.RegionScope(testRegion), id, nil)
	require.NoError(t, err)
	require.NotEmpty(t, baseline)
	fs, _ := api.fileSystem(id)
	_, err = api.TagResource(t.Context(), &fsx.TagResourceInput{ResourceARN: fs.ResourceARN, Tags: []types.Tag{{Key: aws.String(updateBaselineTag), Value: aws.String(baseline)}}})
	require.NoError(t, err)

	progress, err := h.UpdateProgress(t.Context(), native.RegionScope(testRegion), id, "")
	require.NoError(t, err)
	require.Nil(t, progress.Failure, "the tag names the earlier failure")
	_, err = h.UpdateState(t.Context(), native.RegionScope(testRegion), unknownFileSystem, nil)
	require.ErrorIs(t, err, native.ErrNotFound)
	progress, err = h.Progress(t.Context(), native.RegionScope(testRegion), id, native.OperationUpdate)
	require.NoError(t, err)
	require.Nil(t, progress.Failure)
}

func Test_Fake_TagRules(t *testing.T) {
	ctx := t.Context()
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewFileSystem(api)
	id := create(t, h, with(lustre("1:05:00"), map[string]any{"Tags": templateTags(48)}))
	fs, _ := api.fileSystem(id)
	code := func(err error) string {
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) {
			return apiErr.ErrorCode()
		}
		return ""
	}

	_, err := api.TagResource(ctx, &fsx.TagResourceInput{ResourceARN: fs.ResourceARN, Tags: []types.Tag{{Key: aws.String("one-more"), Value: aws.String("v")}}})
	require.NoError(t, err, "48 tags, the operation tag, and one more are 50")
	_, err = api.TagResource(ctx, &fsx.TagResourceInput{ResourceARN: fs.ResourceARN, Tags: []types.Tag{{Key: aws.String("too-many"), Value: aws.String("v")}}})
	require.Equal(t, "BadRequest", code(err))
	_, err = api.TagResource(ctx, &fsx.TagResourceInput{ResourceARN: fs.ResourceARN, Tags: []types.Tag{{Key: aws.String("one-more"), Value: aws.String("w")}}})
	require.NoError(t, err, "a key the file system has doesn't add a tag")

	_, err = api.CreateFileSystem(ctx, &fsx.CreateFileSystemInput{ClientRequestToken: aws.String(uuid.New().String()), FileSystemType: types.FileSystemTypeLustre, Tags: manyTags(51)})
	require.Equal(t, "ValidationError", code(err), "Tags has 1 to 50 tags")
}

func Test_Fake_UpdateTokenRules(t *testing.T) {
	ctx := t.Context()
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewFileSystem(api)
	id := create(t, h, lustre("1:05:00"))
	code := func(err error) string {
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) {
			return apiErr.ErrorCode()
		}
		return ""
	}
	for _, token := range []string{"", strings.Repeat("a", 64), "has space"} {
		_, err := api.UpdateFileSystem(ctx, &fsx.UpdateFileSystemInput{FileSystemId: aws.String(id), ClientRequestToken: aws.String(token), StorageCapacity: aws.Int32(2400)})
		require.Equal(t, "ValidationError", code(err), token)
	}
	token := aws.String(strings.Repeat("a", 63))
	_, err := api.UpdateFileSystem(ctx, &fsx.UpdateFileSystemInput{FileSystemId: aws.String(id), ClientRequestToken: token, StorageCapacity: aws.Int32(2400)})
	require.NoError(t, err)
	_, err = api.UpdateFileSystem(ctx, &fsx.UpdateFileSystemInput{FileSystemId: aws.String(id), ClientRequestToken: token, StorageCapacity: aws.Int32(3600)})
	require.Equal(t, "IncompatibleParameterError", code(err))
}

// Test_UpdateToken_LeavesOutPasswords checks that the token FSx gets doesn't depend on a password, so it can't be used
// to test guesses of one, and still depends on every other value.
func Test_UpdateToken_LeavesOutPasswords(t *testing.T) {
	input := func(admin string, directory string, throughput int32) *fsx.UpdateFileSystemInput {
		return &fsx.UpdateFileSystemInput{
			FileSystemId:       aws.String("fs-1"),
			OntapConfiguration: &types.UpdateFileSystemOntapConfiguration{FsxAdminPassword: aws.String(admin), ThroughputCapacity: aws.Int32(throughput)},
			WindowsConfiguration: &types.UpdateFileSystemWindowsConfiguration{
				SelfManagedActiveDirectoryConfiguration: &types.SelfManagedActiveDirectoryConfigurationUpdates{UserName: aws.String("admin"), Password: aws.String(directory)},
			},
		}
	}
	token := "1b6f8f3e-7c2a-4d2e-9a51-0c6a7d1e2f3a"
	first := aws.ToString(updateToken(token, input("secret-1", "secret-2", 128)))
	require.Equal(t, first, aws.ToString(updateToken(token, input("other-1", "other-2", 128))), "the passwords aren't in the token")
	require.NotEqual(t, first, aws.ToString(updateToken(token, input("secret-1", "secret-2", 256))))
	require.NotEqual(t, first, aws.ToString(updateToken("other-token", input("secret-1", "secret-2", 128))))
	original := input("secret-1", "secret-2", 128)
	updateToken(token, original)
	require.Equal(t, "secret-1", aws.ToString(original.OntapConfiguration.FsxAdminPassword), "the call still sends the password")
}

func Test_OneThroughput(t *testing.T) {
	tests := []struct {
		name    string
		current map[string]any
		desired map[string]any
		want    map[string]any
	}{
		{
			name: "no HA pairs counts as one",
			want: map[string]any{"ThroughputCapacityPerHAPair": 512.0},
		},
		{
			name:    "the template's HA pairs",
			current: map[string]any{"HAPairs": 1.0},
			desired: map[string]any{"HAPairs": 2.0},
			want:    map[string]any{"ThroughputCapacity": 512.0, "ThroughputCapacityPerHAPair": 512.0},
		},
		{
			name:    "AWS's HA pairs when the template leaves them out",
			current: map[string]any{"HAPairs": 2.0},
			want:    map[string]any{"ThroughputCapacity": 512.0, "ThroughputCapacityPerHAPair": 512.0},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := map[string]any{"ThroughputCapacity": 512.0, "ThroughputCapacityPerHAPair": 512.0}
			oneThroughput(out, tt.current, tt.desired)
			require.Equal(t, tt.want, out)
		})
	}
}

// createInputs is the fake FSx API, recording the input of each CreateFileSystem call.
type createInputs struct {
	*fakeAPI
	inputs []*fsx.CreateFileSystemInput
}

func (c *createInputs) CreateFileSystem(ctx context.Context, in *fsx.CreateFileSystemInput, opts ...func(*fsx.Options)) (*fsx.CreateFileSystemOutput, error) {
	c.inputs = append(c.inputs, in)
	return c.fakeAPI.CreateFileSystem(ctx, in, opts...)
}
