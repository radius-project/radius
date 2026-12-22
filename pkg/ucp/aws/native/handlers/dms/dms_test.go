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

package dms

import (
	"context"
	"errors"
	"maps"
	"os"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	dms "github.com/aws/aws-sdk-go-v2/service/databasemigrationservice"
	"github.com/aws/aws-sdk-go-v2/service/databasemigrationservice/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const region = "us-west-2"

func schema(t *testing.T) string {
	b, err := os.ReadFile("../../../../../aws/schemas/native/aws-dms-replicationinstance.json")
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

// instance sets no boolean to true, because the suite looks for the write-only AllowMajorVersionUpgrade, which
// ChangedWriteOnly sets to true, in every response.
var instance = map[string]any{
	"ReplicationInstanceIdentifier":    "app-dms",
	"ReplicationInstanceClass":         "dms.t3.micro",
	"AllocatedStorage":                 50,
	"AutoMinorVersionUpgrade":          false,
	"PubliclyAccessible":               false,
	"EngineVersion":                    "3.5.3",
	"KmsKeyId":                         "key-1234",
	"PreferredMaintenanceWindow":       "sun:06:00-sun:06:30",
	"ReplicationSubnetGroupIdentifier": "app-subnets",
	"VpcSecurityGroupIds":              []any{"sg-1"},
	"Tags":                             tags("owner", "", "team", "a"),
}

func Test_Suite_ReplicationInstance(t *testing.T) {
	var fs fakes
	nativetest.Run(t, nativetest.Suite{
		TypeName: instanceType,
		Schema:   schema(t),
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			api := newFakeAPI(store)
			return fs.add(NewReplicationInstance(api), api)
		},
		IdentifierProperty: "ReplicationInstanceIdentifier",
		WriteOnly:          []string{"AllowMajorVersionUpgrade", "KmsKeyId"},
		Properties:         instance,
		Identifier:         "app-dms",
		Changed:            with(instance, map[string]any{"ReplicationInstanceClass": "dms.t3.small"}),
		ChangedWriteOnly:   with(instance, map[string]any{"EngineVersion": "3.6.1", "AllowMajorVersionUpgrade": true}),
		Removable:          "Tags",
		CreateOnlyChange:   with(instance, map[string]any{"ReplicationSubnetGroupIdentifier": "other-subnets"}),
		OtherForm: map[string]any{
			"ReplicationInstanceIdentifier":    "APP-DMS",
			"ReplicationSubnetGroupIdentifier": "App-Subnets",
			"PreferredMaintenanceWindow":       "Sun:06:00-Sun:06:30",
		},
		MultiCall: with(instance, map[string]any{"ReplicationInstanceClass": "dms.t3.small", "Tags": tags("env", "dev")}),
		Calls:     3,
		FailCall: nativetest.FailCall(3, func(h native.Handler) *nativetest.Failer {
			return &fs.of(h).failer
		}),
		API: replicationInstanceAPI,
	})
}

// deploy creates the instance from properties with h and waits until it is available.
func deploy(t *testing.T, h *ReplicationInstance, properties map[string]any) string {
	identifier, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: properties})
	require.NoError(t, err)
	wait(t, h, identifier, native.OperationCreate)
	return identifier
}

func wait(t *testing.T, h *ReplicationInstance, identifier string, op native.Operation) {
	for range 5 {
		progress, err := h.Progress(t.Context(), native.RegionScope(region), identifier, op)
		require.NoError(t, err)
		if progress.Done {
			require.Nil(t, progress.Failure)
			return
		}
	}
	require.Fail(t, "the operation did not finish")
}

// update updates the instance from the template previous to desired with h.
func update(t *testing.T, h *ReplicationInstance, identifier string, previous map[string]any, desired map[string]any) error {
	current, err := h.Read(t.Context(), native.RegionScope(region), identifier)
	require.NoError(t, err)
	patch, err := jsondiff.Compare(previous, desired)
	require.NoError(t, err)
	return h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: identifier, Current: current, Desired: desired, Patch: patch})
}

func Test_Read(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewReplicationInstance(api)
	identifier := deploy(t, h, with(instance, map[string]any{
		"ReplicationInstanceIdentifier": "App-DMS",
		"ResourceIdentifier":            "App-Rep-1",
		"MultiAZ":                       true,
		"DnsNameServers":                "1.1.1.1,2.2.2.2",
	}))
	require.Equal(t, "app-dms", identifier)

	got, err := h.Read(t.Context(), native.RegionScope(region), identifier)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"Id":                                    "app-dms",
		"ReplicationInstanceIdentifier":         "app-dms",
		"ReplicationInstanceClass":              "dms.t3.micro",
		"AllocatedStorage":                      float64(50),
		"AutoMinorVersionUpgrade":               false,
		"AvailabilityZone":                      defaultZone,
		"EngineVersion":                         "3.5.3",
		"MultiAZ":                               true,
		"DnsNameServers":                        "1.1.1.1,2.2.2.2",
		"PreferredMaintenanceWindow":            "sun:06:00-sun:06:30",
		"PubliclyAccessible":                    false,
		"ResourceIdentifier":                    "App-Rep-1",
		"ReplicationSubnetGroupIdentifier":      "app-subnets",
		"VpcSecurityGroupIds":                   []any{"sg-1"},
		"ReplicationInstancePrivateIpAddresses": "10.0.0.1",
		"Tags":                                  tags("owner", "", "team", "a"),
	}, got, "the write-only KmsKeyId is left out")

	_, err = h.Read(t.Context(), native.RegionScope(region), "missing")
	require.ErrorIs(t, err, native.ErrNotFound)
}

func Test_ResourceIdentifier(t *testing.T) {
	require.Equal(t, "Example-App-ARN1", resourceIdentifier("arn:aws:dms:eu-west-1:012345678901:rep:Example-App-ARN1"))
}

func Test_Update_EngineVersion(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewReplicationInstance(api)
	identifier := deploy(t, h, instance)

	require.NoError(t, update(t, h, identifier, instance, with(instance, map[string]any{"EngineVersion": "3.6.1"})))
	require.False(t, api.lastModify.AllowMajorVersionUpgrade, "the template doesn't allow a major version upgrade")
	require.True(t, api.lastModify.ApplyImmediately)

	api.lastModify = nil
	require.NoError(t, update(t, h, identifier, with(instance, map[string]any{"EngineVersion": "3.6.1"}), with(instance, map[string]any{"EngineVersion": "3.6.1", "AllowMajorVersionUpgrade": true})))
	require.Nil(t, api.lastModify, "AllowMajorVersionUpgrade alone changes nothing in AWS")

	require.NoError(t, update(t, h, identifier, with(instance, map[string]any{"EngineVersion": "3.6.1", "AllowMajorVersionUpgrade": true}), with(instance, map[string]any{"EngineVersion": "3.7.0", "AllowMajorVersionUpgrade": true})))
	require.True(t, api.lastModify.AllowMajorVersionUpgrade)
	require.Equal(t, "3.7.0", aws.ToString(api.lastModify.EngineVersion))
}

func Test_Update_RemovedProperties(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewReplicationInstance(api)
	created := with(instance, map[string]any{"MultiAZ": true})
	identifier := deploy(t, h, created)

	require.NoError(t, update(t, h, identifier, created, with(instance, map[string]any{"AutoMinorVersionUpgrade": nil, "PreferredMaintenanceWindow": nil})))
	require.True(t, aws.ToBool(api.lastModify.AutoMinorVersionUpgrade), "a removed AutoMinorVersionUpgrade goes back to true")
	require.False(t, aws.ToBool(api.lastModify.MultiAZ), "a removed MultiAZ goes back to false")
	require.Nil(t, api.lastModify.PreferredMaintenanceWindow, "DMS keeps a removed maintenance window")
}

func Test_Update_Errors(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewReplicationInstance(api)
	identifier := deploy(t, h, instance)

	require.Error(t, update(t, h, identifier, instance, with(instance, map[string]any{"ReplicationInstanceClass": 5})))
	err := h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "missing"})
	require.ErrorIs(t, err, native.ErrNotFound)
}

func Test_Progress_Pending(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewReplicationInstance(api)
	identifier := deploy(t, h, instance)

	api.pendingReads = 1
	progress, err := h.Progress(t.Context(), native.RegionScope(region), identifier, native.OperationUpdate)
	require.NoError(t, err)
	require.False(t, progress.Done, "an available instance with a pending modification is still updating")
	require.Equal(t, "available", progress.Waiting)

	progress, err = h.Progress(t.Context(), native.RegionScope(region), identifier, native.OperationUpdate)
	require.NoError(t, err)
	require.True(t, progress.Done)
}

func Test_Progress_Failed(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewReplicationInstance(api)
	identifier := deploy(t, h, instance)

	api.status[identifier] = "incompatible-network"
	api.pendingReads = 1
	progress, err := h.Progress(t.Context(), native.RegionScope(region), identifier, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.NotNil(t, progress.Failure)
}

func Test_Create_Errors(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewReplicationInstance(api)
	_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: with(instance, map[string]any{"AllocatedStorage": "big"})})
	require.Error(t, err)

	api.errs["CreateReplicationInstance"] = fault("InsufficientResourceCapacityFault")
	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: instance})
	require.ErrorContains(t, err, "InsufficientResourceCapacityFault")
}

func Test_ReadErrors(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewReplicationInstance(api)
	identifier := deploy(t, h, instance)

	api.errs["ListTagsForResource"] = errors.New("throttled")
	_, err := h.Read(t.Context(), native.RegionScope(region), identifier)
	require.ErrorContains(t, err, "throttled")
	_, err = h.List(t.Context(), native.RegionScope(region))
	require.ErrorContains(t, err, "throttled")

	api.errs["DescribeReplicationInstances"] = errors.New("throttled")
	_, err = h.List(t.Context(), native.RegionScope(region))
	require.ErrorContains(t, err, "throttled")
	_, err = h.Progress(t.Context(), native.RegionScope(region), identifier, native.OperationCreate)
	require.ErrorContains(t, err, "throttled")
}

// staticAPI is a DMS API whose DescribeReplicationInstances returns instances, one page each, and whose
// ListTagsForResource returns no tags.
type staticAPI struct {
	API
	instances []types.ReplicationInstance
}

func (a staticAPI) DescribeReplicationInstances(ctx context.Context, in *dms.DescribeReplicationInstancesInput, _ ...func(*dms.Options)) (*dms.DescribeReplicationInstancesOutput, error) {
	return &dms.DescribeReplicationInstancesOutput{ReplicationInstances: a.instances}, nil
}

func (a staticAPI) ListTagsForResource(ctx context.Context, in *dms.ListTagsForResourceInput, _ ...func(*dms.Options)) (*dms.ListTagsForResourceOutput, error) {
	return &dms.ListTagsForResourceOutput{}, nil
}

func Test_Deleted(t *testing.T) {
	gone := types.ReplicationInstance{ReplicationInstanceIdentifier: aws.String("app-dms"), ReplicationInstanceStatus: aws.String("deleted")}
	h := NewReplicationInstance(staticAPI{instances: []types.ReplicationInstance{gone}})

	_, err := h.Read(t.Context(), native.RegionScope(region), "app-dms")
	require.ErrorIs(t, err, native.ErrNotFound, "an instance AWS reports as deleted is gone")
	resources, err := h.List(t.Context(), native.RegionScope(region))
	require.NoError(t, err)
	require.Empty(t, resources)
}

func Test_List_Pages(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewReplicationInstance(api)
	deploy(t, h, instance)
	deploy(t, h, with(instance, map[string]any{"ReplicationInstanceIdentifier": "other"}))
	api.pageSize = 1

	resources, err := h.List(t.Context(), native.RegionScope(region))
	require.NoError(t, err)
	require.Len(t, resources, 2)
	require.Equal(t, "app-dms", resources[0].Identifier)
	require.Equal(t, "other", resources[1].Identifier)
}

func Test_Delete(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewReplicationInstance(api)
	identifier := deploy(t, h, instance)

	api.holdDeleting = true
	require.NoError(t, h.Delete(t.Context(), native.RegionScope(region), identifier))
	require.NoError(t, h.Delete(t.Context(), native.RegionScope(region), identifier), "an instance AWS is already deleting counts as deleted")
	api.holdDeleting = false
	progress, err := h.Progress(t.Context(), native.RegionScope(region), identifier, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "deleting", Waiting: "deleted"}, progress)
	_, err = h.Progress(t.Context(), native.RegionScope(region), identifier, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	require.ErrorIs(t, h.Delete(t.Context(), native.RegionScope(region), identifier), native.ErrNotFound)
}

func Test_Delete_InvalidState(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewReplicationInstance(api)
	identifier := deploy(t, h, instance)

	api.errs["DeleteReplicationInstance"] = fault("InvalidResourceStateFault")
	require.ErrorContains(t, h.Delete(t.Context(), native.RegionScope(region), identifier), "InvalidResourceStateFault", "an instance that isn't being deleted fails, such as one with tasks")

	h = NewReplicationInstance(&describeFailsAfterFirst{fakeAPI: api})
	require.ErrorContains(t, h.Delete(t.Context(), native.RegionScope(region), identifier), "throttled")
}

// describeFailsAfterFirst is a fake whose DescribeReplicationInstances fails after its first call.
type describeFailsAfterFirst struct {
	*fakeAPI
	described bool
}

func (a *describeFailsAfterFirst) DescribeReplicationInstances(ctx context.Context, in *dms.DescribeReplicationInstancesInput, optFns ...func(*dms.Options)) (*dms.DescribeReplicationInstancesOutput, error) {
	if a.described {
		return nil, errors.New("throttled")
	}
	a.described = true
	return a.fakeAPI.DescribeReplicationInstances(ctx, in, optFns...)
}

func Test_Equivalent(t *testing.T) {
	tests := []struct {
		path     string
		template any
		aws      any
		want     bool
	}{
		{"ReplicationInstanceIdentifier", "App-DMS", "app-dms", true},
		{"ReplicationSubnetGroupIdentifier", "Subnets", "subnets", true},
		{"PreferredMaintenanceWindow", "Sun:06:00-Sun:06:30", "sun:06:00-sun:06:30", true},
		{"ResourceIdentifier", "App-Rep-1", "app-rep-1", false},
		{"ResourceIdentifier", "App-Rep-1", "App-Rep-1", false},
		{"EngineVersion", "3.5.3", "3.5.4", false},
		{"ReplicationInstanceClass", "DMS.T3.MICRO", "dms.t3.micro", false},
		{"AllocatedStorage", 50, 50, false},
	}
	for _, tt := range tests {
		require.Equal(t, tt.want, NewReplicationInstance(nil).Options().Equivalent(tt.path, tt.template, tt.aws), "%s %v %v", tt.path, tt.template, tt.aws)
	}
}

func Test_UpgradedVersion(t *testing.T) {
	on := map[string]any{"EngineVersion": "3.5.3"}
	off := map[string]any{"EngineVersion": "3.5.3", "AutoMinorVersionUpgrade": false}
	tests := []struct {
		name       string
		properties map[string]any
		path       string
		template   any
		aws        any
		want       bool
	}{
		{"a later minor version", on, "EngineVersion", "3.5.3", "3.5.4", true},
		{"a later version in another series", on, "EngineVersion", "3.5.3", "3.6.1", false},
		{"3.4 to 3.5, which the docs disagree on", on, "EngineVersion", "3.4.7", "3.5.4", false},
		{"a template version with one number", on, "EngineVersion", "3", "3.0.1", false},
		{"AutoMinorVersionUpgrade set to true", with(on, map[string]any{"AutoMinorVersionUpgrade": true}), "EngineVersion", "3.5.3", "3.5.4", true},
		{"a version with fewer numbers", on, "EngineVersion", "3.5", "3.5.1", true},
		{"the same version with more numbers", on, "EngineVersion", "3.5.1", "3.5.1.0", true},
		{"AutoMinorVersionUpgrade off", off, "EngineVersion", "3.5.3", "3.5.4", false},
		{"an older version", on, "EngineVersion", "3.5.3", "3.5.2", false},
		{"an older version with fewer numbers", on, "EngineVersion", "3.5.3", "3.5", false},
		{"another major version", on, "EngineVersion", "3.5.3", "4.0.0", false},
		{"a version that isn't numbers", on, "EngineVersion", "3.5.3", "3.5.beta", false},
		{"another property", on, "AllocatedStorage", "3.5.3", "3.5.4", false},
		{"a value that isn't a string", on, "EngineVersion", 3, "3.5.4", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, NewReplicationInstance(nil).Options().TemplateEquivalent(tt.properties, tt.path, tt.template, tt.aws))
		})
	}
}

// Test_Create_EngineVersion checks the version DMS gives an instance whose template sets an older one than DMS's
// default, and whether the next deploy of the same template counts it as the template's: only within the template's
// series, such as 3.6.1 for 3.6.0.
func Test_Create_EngineVersion(t *testing.T) {
	tests := []struct {
		name    string
		changes map[string]any
		want    string
		same    bool
	}{
		{"AutoMinorVersionUpgrade left out", map[string]any{"AutoMinorVersionUpgrade": nil, "EngineVersion": "3.6.0"}, defaultEngineVersion, true},
		{"AutoMinorVersionUpgrade on", map[string]any{"AutoMinorVersionUpgrade": true, "EngineVersion": "3.6.0"}, defaultEngineVersion, true},
		{"AutoMinorVersionUpgrade off", map[string]any{"AutoMinorVersionUpgrade": false}, "3.5.3", true},
		{"an older series", map[string]any{"AutoMinorVersionUpgrade": nil}, defaultEngineVersion, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := NewReplicationInstance(newFakeAPI(awsfake.NewCloudControl()))
			template := with(instance, tt.changes)
			identifier := deploy(t, h, template)
			props, err := h.Read(t.Context(), native.RegionScope(region), identifier)
			require.NoError(t, err)
			require.Equal(t, tt.want, props["EngineVersion"])
			same := props["EngineVersion"] == template["EngineVersion"] || h.Options().TemplateEquivalent(template, "EngineVersion", template["EngineVersion"], props["EngineVersion"])
			require.Equal(t, tt.same, same)
		})
	}
}

func Test_Modify_EngineVersionRules(t *testing.T) {
	tests := []struct {
		name    string
		version string
		major   bool
		code    string
	}{
		{"a later version", "3.5.4", false, ""},
		{"a later version of the same major version", "3.6.1", false, ""},
		{"an older version", "3.5.2", true, "ValidationError"},
		{"another major version", "4.0.0", false, "ValidationError"},
		{"another major version with AllowMajorVersionUpgrade", "4.0.0", true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := newFakeAPI(awsfake.NewCloudControl())
			h := NewReplicationInstance(api)
			identifier := deploy(t, h, instance)
			created, err := h.describe(t.Context(), region, identifier)
			require.NoError(t, err)
			_, err = api.ModifyReplicationInstance(t.Context(), &dms.ModifyReplicationInstanceInput{
				ReplicationInstanceArn:   created.ReplicationInstanceArn,
				EngineVersion:            aws.String(tt.version),
				AllowMajorVersionUpgrade: tt.major,
			})
			if tt.code == "" {
				require.NoError(t, err)
				return
			}
			var apiErr smithy.APIError
			require.ErrorAs(t, err, &apiErr)
			require.Equal(t, tt.code, apiErr.ErrorCode())
		})
	}
}

func Test_InRegion(t *testing.T) {
	o := &dms.Options{}
	inRegion("eu-west-2")(o)
	require.Equal(t, "eu-west-2", o.Region)
}
