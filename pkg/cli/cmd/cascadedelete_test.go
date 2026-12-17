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

package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/radius-project/radius/pkg/cli/clients"
	generated "github.com/radius-project/radius/pkg/cli/clients_new/generated"
	"github.com/radius-project/radius/pkg/cli/output"
)

const (
	testScope        = "/planes/radius/local/resourceGroups/test-group"
	testResourceType = "Applications.Datastores/redisCaches"
)

func testResource(name string) generated.GenericResource {
	return generated.GenericResource{
		ID:   new(testScope + "/providers/" + testResourceType + "/" + name),
		Type: new(testResourceType),
	}
}

func Test_ResourceIDs(t *testing.T) {
	require.Equal(t, testScope+"/providers/Radius.Core/applications/my-app", ApplicationID(testScope, "my-app"))
	require.Equal(t, testScope+"/providers/Radius.Core/environments/my-env", EnvironmentID(testScope, "my-env"))
}

func TestDelegationScopeDeleteDrainsMembersBeforeOwner(t *testing.T) {
	t.Parallel()
	for _, group := range []bool{false, true} {
		for _, reject := range []bool{false, true} {
			t.Run(fmt.Sprintf("group=%t/reject=%t", group, reject), func(t *testing.T) {
				target, a, b := testResource("owner"), testResource("first"), testResource("last")
				for _, member := range []*generated.GenericResource{&a, &b} {
					member.Properties = map[string]any{"status": map[string]any{"delegationTarget": *target.ID}}
				}
				selected := []generated.GenericResource{target, a, b}
				client := clients.NewMockApplicationsManagementClient(gomock.NewController(t))
				removed := clients.DeleteResourceResult{Deleted: true}
				first := client.EXPECT().DeleteResource(gomock.Any(), testResourceType, *a.ID, false).Return(removed, nil)
				last := client.EXPECT().DeleteResource(gomock.Any(), testResourceType, *b.ID, false).After(first.Call)
				if reject {
					last.Return(clients.DeleteResourceResult{}, errors.New("owner busy"))
				} else {
					last.Return(removed, nil)
					client.EXPECT().DeleteResource(gomock.Any(), testResourceType, *target.ID, false).After(last).Return(removed, nil)
				}
				out := &output.MockOutput{}
				var err error
				if group {
					err = DeleteResourcesInTiers(t.Context(), client, out, GroupResourcesByDeleteTier(selected), false)
				} else {
					err = DeleteResourcesInParallel(t.Context(), client, out, selected, false)
				}
				if reject {
					require.ErrorContains(t, err, "owner busy")
				} else {
					require.NoError(t, err)
				}
			})
		}
	}
}

func Test_DeleteResourcesInParallel(t *testing.T) {
	t.Run("deletes every resource and logs each one", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		first := testResource("a")
		second := testResource("b")

		mock := clients.NewMockApplicationsManagementClient(ctrl)
		mock.EXPECT().DeleteResource(gomock.Any(), testResourceType, *first.ID, false).Return(clients.DeleteResourceResult{Deleted: true}, nil).Times(1)
		mock.EXPECT().DeleteResource(gomock.Any(), testResourceType, *second.ID, false).Return(clients.DeleteResourceResult{Deleted: true}, nil).Times(1)

		sink := &output.MockOutput{}
		err := DeleteResourcesInParallel(t.Context(), mock, sink, []generated.GenericResource{first, second}, false)
		require.NoError(t, err)
		require.Len(t, sink.Writes, 2)
	})

	t.Run("warns about recipe deployments a forced delete skipped", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		first := testResource("a")
		second := testResource("b")

		// The failure waits for the successful delete, so it can't cancel that delete before it starts.
		firstDeleted := make(chan struct{})
		mock := clients.NewMockApplicationsManagementClient(ctrl)
		mock.EXPECT().DeleteResource(gomock.Any(), testResourceType, *first.ID, true).
			DoAndReturn(func(context.Context, string, string, bool) (clients.DeleteResourceResult, error) {
				close(firstDeleted)
				return clients.DeleteResourceResult{Deleted: true, SkippedRecipeDeployments: []string{"deployment-1", "deployment-2"}}, nil
			})
		mock.EXPECT().DeleteResource(gomock.Any(), testResourceType, *second.ID, true).
			DoAndReturn(func(context.Context, string, string, bool) (clients.DeleteResourceResult, error) {
				<-firstDeleted
				return clients.DeleteResourceResult{}, errors.New("simulated failure")
			})

		sink := &output.MockOutput{}
		err := DeleteResourcesInParallel(t.Context(), mock, sink, []generated.GenericResource{first, second}, true)
		// The warning is shown even when another delete fails.
		require.Error(t, err)
		require.Contains(t, sink.Writes, output.LogOutput{Format: MsgSkippedRecipeDeployments, Params: []any{*first.ID, "deployment-1, deployment-2"}})
	})

	t.Run("warns about resources without an ID or type instead of skipping them silently", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		valid := testResource("a")
		noID := generated.GenericResource{Type: new(testResourceType)}
		noType := generated.GenericResource{ID: new(testScope + "/providers/" + testResourceType + "/c")}

		mock := clients.NewMockApplicationsManagementClient(ctrl)
		mock.EXPECT().DeleteResource(gomock.Any(), testResourceType, *valid.ID, false).Return(clients.DeleteResourceResult{Deleted: true}, nil).Times(1)

		sink := &output.MockOutput{}
		err := DeleteResourcesInParallel(t.Context(), mock, sink, []generated.GenericResource{valid, noID, noType}, false)
		require.NoError(t, err)

		// The caller reports a count to the user before calling this function, so every resource
		// that is not deleted must produce a message rather than disappearing.
		require.Equal(t, []any{
			output.LogOutput{Format: MsgDeletingResource, Params: []any{*valid.ID}},
			output.LogOutput{Format: MsgSkippingResource, Params: []any{"an unnamed resource"}},
			output.LogOutput{Format: MsgSkippingResource, Params: []any{*noType.ID}},
		}, sink.Writes)
	})

	t.Run("identifies a skipped resource by name when it has no ID", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mock := clients.NewMockApplicationsManagementClient(ctrl)
		named := generated.GenericResource{Name: new("my-resource")}

		sink := &output.MockOutput{}
		err := DeleteResourcesInParallel(t.Context(), mock, sink, []generated.GenericResource{named}, false)
		require.NoError(t, err)

		require.Equal(t, []any{
			output.LogOutput{Format: MsgSkippingResource, Params: []any{"my-resource"}},
		}, sink.Writes)
	})

	t.Run("tolerates resources that are already deleted", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		resource := testResource("a")

		mock := clients.NewMockApplicationsManagementClient(ctrl)
		mock.EXPECT().
			DeleteResource(gomock.Any(), testResourceType, *resource.ID, false).
			Return(clients.DeleteResourceResult{}, &azcore.ResponseError{StatusCode: http.StatusNotFound}).
			Times(1)

		err := DeleteResourcesInParallel(t.Context(), mock, &output.MockOutput{}, []generated.GenericResource{resource}, false)
		require.NoError(t, err)
	})

	t.Run("surfaces deletion failures", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		resource := testResource("a")

		mock := clients.NewMockApplicationsManagementClient(ctrl)
		mock.EXPECT().
			DeleteResource(gomock.Any(), testResourceType, *resource.ID, false).
			Return(clients.DeleteResourceResult{}, fmt.Errorf("simulated failure")).
			Times(1)

		err := DeleteResourcesInParallel(t.Context(), mock, &output.MockOutput{}, []generated.GenericResource{resource}, false)
		require.Error(t, err)
		require.Contains(t, err.Error(), "simulated failure")
	})

	t.Run("passes force through to the client", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		resource := testResource("a")

		mock := clients.NewMockApplicationsManagementClient(ctrl)
		mock.EXPECT().DeleteResource(gomock.Any(), testResourceType, *resource.ID, true).Return(clients.DeleteResourceResult{Deleted: true}, nil).Times(1)

		err := DeleteResourcesInParallel(t.Context(), mock, &output.MockOutput{}, []generated.GenericResource{resource}, true)
		require.NoError(t, err)
	})
}

func managedSecretPair() (generated.GenericResource, generated.GenericResource) {
	owner := testResourceWithSecrets("producer", map[string]any{"name": "producer-secret"})
	child := generated.GenericResource{
		ID:   new(testScope + "/providers/Radius.Security/secrets/producer-secret"),
		Type: new("Radius.Security/secrets"),
	}
	return owner, child
}

func testResourceWithSecrets(name string, secrets any) generated.GenericResource {
	resource := testResource(name)
	resource.Properties = map[string]any{"secrets": secrets}
	return resource
}

func Test_SelectedManagedSecrets(t *testing.T) {
	owner, child := managedSecretPair()
	matched := map[string]string{deleteResourceKey(*child.ID): *owner.ID}
	for _, tt := range []struct {
		name     string
		selected []generated.GenericResource
		want     map[string]string
		err      string
	}{
		{name: "selected pair", selected: []generated.GenericResource{owner, child}, want: matched},
		{name: "child first", selected: []generated.GenericResource{child, owner}, want: matched},
		{name: "case insensitive IDs and type", selected: []generated.GenericResource{
			{ID: new(strings.ToUpper(*owner.ID)), Type: owner.Type, Properties: owner.Properties},
			{ID: new(strings.ToUpper(*child.ID)), Type: new(strings.ToUpper(*child.Type))},
		}, want: map[string]string{deleteResourceKey(*child.ID): strings.ToUpper(*owner.ID)}},
		{name: "trailing slash", selected: []generated.GenericResource{
			owner, {ID: new(*child.ID + "/"), Type: child.Type},
		}, want: matched},
		{name: "same name in another group", selected: []generated.GenericResource{
			owner, {ID: new(strings.Replace(*child.ID, "test-group", "other-group", 1)), Type: child.Type},
		}},
		{name: "producer absent", selected: []generated.GenericResource{child}},
		{name: "child absent", selected: []generated.GenericResource{owner}},
		{name: "standalone secret", selected: []generated.GenericResource{testResource("producer"), child}},
		{name: "no name", selected: []generated.GenericResource{testResourceWithSecrets("producer", map[string]any{}), child}},
		{name: "null secrets", selected: []generated.GenericResource{testResourceWithSecrets("producer", nil), child}},
		{name: "unaddressable producer", selected: []generated.GenericResource{
			{ID: owner.ID, Properties: owner.Properties}, child,
		}},
		{name: "invalid secrets object", selected: []generated.GenericResource{
			testResourceWithSecrets("producer", "invalid"), child,
		}, err: "invalid properties.secrets"},
		{name: "invalid producer ID", selected: []generated.GenericResource{
			{ID: new("not-a-resource-id"), Type: owner.Type, Properties: owner.Properties}, child,
		}, err: "cannot resolve managed secret"},
		{name: "wrong child type", selected: []generated.GenericResource{
			owner, {ID: child.ID, Type: owner.Type},
		}, err: "unexpected resource type"},
		{name: "multiple producers", selected: []generated.GenericResource{
			owner, testResourceWithSecrets("producer-second", map[string]any{"name": "producer-secret"}), child,
		}, err: "claimed by both"},
		{name: "self reference", selected: []generated.GenericResource{
			{ID: child.ID, Type: child.Type, Properties: owner.Properties},
		}, err: "ownership cycle"},
		{name: "cycle", selected: []generated.GenericResource{
			{ID: new(testScope + "/providers/Radius.Security/secrets/producer"), Type: child.Type, Properties: owner.Properties},
			{ID: child.ID, Type: child.Type, Properties: map[string]any{"secrets": map[string]any{"name": "producer"}}},
		}, err: "ownership cycle"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			owners, err := selectedManagedSecrets(tt.selected)
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)
				client := clients.NewMockApplicationsManagementClient(gomock.NewController(t))
				require.ErrorContains(t, DeleteResourcesInParallel(t.Context(), client, &output.MockOutput{}, tt.selected, false), tt.err)
				return
			}
			require.NoError(t, err)
			if len(tt.want) == 0 {
				require.Empty(t, owners)
			} else {
				require.Equal(t, tt.want, owners)
			}
		})
	}

	for _, name := range []any{nil, 12, "", "../secret", "secret/name", "secret?force=true", "secret#fragment", " secret"} {
		t.Run(fmt.Sprintf("invalid name %v", name), func(t *testing.T) {
			owner := testResourceWithSecrets("producer", map[string]any{"name": name})
			client := clients.NewMockApplicationsManagementClient(gomock.NewController(t))
			err := DeleteResourcesInParallel(t.Context(), client, &output.MockOutput{}, []generated.GenericResource{owner, child}, false)
			require.ErrorContains(t, err, "invalid properties.secrets.name")
		})
	}
}

func Test_WaitForManagedSecretDeletion(t *testing.T) {
	for _, tt := range []struct {
		name      string
		states    []any
		getError  error
		wantError string
	}{
		{name: "already absent"},
		{name: "accepted updating deleting then absent", states: []any{"Accepted", "Updating", "Deleting"}},
		{name: "succeeded is not absent", states: []any{"Succeeded"}},
		{name: "missing and unknown states", states: []any{nil, "Unknown"}},
		{name: "failed secret", states: []any{"Failed"}, wantError: `state "Failed"`},
		{name: "canceled secret", states: []any{"canceled"}, wantError: `state "canceled"`},
		{name: "invalid state", states: []any{42}, wantError: "invalid properties.provisioningState"},
		{name: "unauthorized", getError: &azcore.ResponseError{StatusCode: http.StatusUnauthorized}, wantError: "not confirmed deleted"},
		{name: "forbidden", getError: &azcore.ResponseError{StatusCode: http.StatusForbidden}, wantError: "not confirmed deleted"},
		{name: "GET conflict", getError: &azcore.ResponseError{StatusCode: http.StatusConflict}, wantError: "not confirmed deleted"},
		{name: "server error", getError: &azcore.ResponseError{StatusCode: http.StatusInternalServerError}, wantError: "not confirmed deleted"},
		{name: "transport error", getError: errors.New("connection closed"), wantError: "connection closed"},
		{name: "discovery not found", getError: errors.New(`resource provider "Radius.Security" not found in the configured scope`), wantError: "resource provider"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				owner, child := managedSecretPair()
				client := clients.NewMockApplicationsManagementClient(gomock.NewController(t))
				calls := 0
				client.EXPECT().GetResource(gomock.Any(), *child.Type, *child.ID).
					DoAndReturn(func(context.Context, string, string) (generated.GenericResource, error) {
						calls++
						if tt.getError != nil {
							return generated.GenericResource{}, tt.getError
						}
						if calls <= len(tt.states) {
							return generated.GenericResource{Properties: map[string]any{"provisioningState": tt.states[calls-1]}}, nil
						}
						return generated.GenericResource{}, &azcore.ResponseError{StatusCode: http.StatusNotFound}
					}).AnyTimes()
				_, err := waitForManagedSecretDeletion(t.Context(), client, *child.ID, *owner.ID, nil, false, false)
				if tt.wantError != "" {
					require.ErrorContains(t, err, tt.wantError)
					require.ErrorContains(t, err, *child.ID)
					require.ErrorContains(t, err, *owner.ID)
					if tt.getError != nil {
						require.ErrorIs(t, err, tt.getError)
					}
				} else {
					require.NoError(t, err)
					require.Equal(t, len(tt.states)+1, calls)
				}
			})
		})
	}
}

func Test_DeleteResourcesInParallel_MissingProducer(t *testing.T) {
	for _, tt := range []struct {
		name        string
		ownerError  error
		states      []string
		direct      bool
		force       bool
		deleteError error
	}{
		{name: "204 leaves inactive orphan", states: []string{"Succeeded"}, direct: true},
		{name: "404 leaves inactive orphan", ownerError: &azcore.ResponseError{StatusCode: http.StatusNotFound}, states: []string{"Succeeded"}, direct: true},
		{name: "both already absent"},
		{name: "earlier cascade completes", states: []string{"Accepted", "Updating", "Deleting"}},
		{name: "earlier cascade fails", states: []string{"Updating", "Failed"}, direct: true},
		{name: "canceled cleanup", states: []string{"Canceled"}, direct: true},
		{name: "empty terminal state", states: []string{""}, direct: true},
		{name: "force still waits for active operation", states: []string{"Updating", "Succeeded"}, direct: true, force: true},
		{name: "orphan delete fails", states: []string{"Succeeded"}, direct: true, deleteError: errors.New("orphan delete failed")},
		{name: "new concurrent operation conflicts", states: []string{"Succeeded"}, direct: true, deleteError: &azcore.ResponseError{StatusCode: http.StatusConflict}},
		{name: "orphan disappeared before delete", states: []string{"Succeeded"}, direct: true, deleteError: &azcore.ResponseError{StatusCode: http.StatusNotFound}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				owner, child := managedSecretPair()
				id := deleteResourceKey(*child.ID)
				client := clients.NewMockApplicationsManagementClient(gomock.NewController(t))
				client.EXPECT().DeleteResource(gomock.Any(), *owner.Type, *owner.ID, tt.force).Return(clients.DeleteResourceResult{}, tt.ownerError)
				var sequence []any
				for _, state := range tt.states {
					sequence = append(sequence, client.EXPECT().GetResource(gomock.Any(), *child.Type, id).
						Return(generated.GenericResource{Properties: map[string]any{"provisioningState": state}}, nil))
				}
				if tt.direct {
					sequence = append(sequence, client.EXPECT().DeleteResource(gomock.Any(), *child.Type, id, tt.force).Return(clients.DeleteResourceResult{Deleted: true}, tt.deleteError))
				}
				if tt.deleteError == nil || clients.Is404Error(tt.deleteError) {
					sequence = append(sequence, client.EXPECT().GetResource(gomock.Any(), *child.Type, id).
						Return(generated.GenericResource{}, &azcore.ResponseError{StatusCode: http.StatusNotFound}))
				}
				gomock.InOrder(sequence...)
				err := DeleteResourcesInParallel(t.Context(), client, &output.MockOutput{}, []generated.GenericResource{child, owner}, tt.force)
				if tt.deleteError != nil && !clients.Is404Error(tt.deleteError) {
					require.ErrorIs(t, err, tt.deleteError)
					require.ErrorContains(t, err, id)
				} else {
					require.NoError(t, err)
				}
			})
		})
	}
}

func Test_DeleteResourcesInParallel_ProducerErrors(t *testing.T) {
	for _, deleteErr := range []error{&azcore.ResponseError{StatusCode: http.StatusNotFound}, errors.New("producer delete failed")} {
		t.Run(deleteErr.Error(), func(t *testing.T) {
			owner, child := managedSecretPair()
			client := clients.NewMockApplicationsManagementClient(gomock.NewController(t))
			client.EXPECT().DeleteResource(gomock.Any(), *owner.Type, *owner.ID, false).Return(clients.DeleteResourceResult{}, deleteErr)
			if clients.Is404Error(deleteErr) {
				client.EXPECT().GetResource(gomock.Any(), *child.Type, deleteResourceKey(*child.ID)).
					Return(generated.GenericResource{}, &azcore.ResponseError{StatusCode: http.StatusNotFound})
			}
			err := DeleteResourcesInParallel(t.Context(), client, &output.MockOutput{}, []generated.GenericResource{owner, child}, false)
			if clients.Is404Error(deleteErr) {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, deleteErr)
			}
		})
	}
}

func Test_DeleteResourcesInParallel_StandaloneAndOrphanSecrets(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force=%v", force), func(t *testing.T) {
			owner, managed := managedSecretPair()
			standalone := generated.GenericResource{ID: new(testScope + "/providers/Radius.Security/secrets/standalone"), Type: managed.Type}
			orphan := generated.GenericResource{ID: new(testScope + "/providers/Radius.Security/secrets/orphan"), Type: managed.Type}
			client := clients.NewMockApplicationsManagementClient(gomock.NewController(t))
			for _, resource := range []generated.GenericResource{owner, standalone, orphan} {
				client.EXPECT().DeleteResource(gomock.Any(), *resource.Type, *resource.ID, force).Return(clients.DeleteResourceResult{Deleted: true}, nil)
			}
			client.EXPECT().GetResource(gomock.Any(), *managed.Type, deleteResourceKey(*managed.ID)).
				Return(generated.GenericResource{}, &azcore.ResponseError{StatusCode: http.StatusNotFound})
			require.NoError(t, DeleteResourcesInParallel(t.Context(), client, &output.MockOutput{}, []generated.GenericResource{owner, managed, managed, standalone, orphan}, force))

			// After a prior invocation removed the producer, a remaining secret must be deleted directly.
			client.EXPECT().DeleteResource(gomock.Any(), *managed.Type, *managed.ID, force).Return(clients.DeleteResourceResult{Deleted: true}, nil)
			require.NoError(t, DeleteResourcesInParallel(t.Context(), client, &output.MockOutput{}, []generated.GenericResource{managed}, force))
		})
	}
}

func Test_DeleteResourcesInParallel_ConcurrencyAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := clients.NewMockApplicationsManagementClient(gomock.NewController(t))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		releaseDeletes := make(chan struct{})
		var deleting, reading atomic.Int32
		var selected []generated.GenericResource
		for i := range maxParallelDeletes + 2 {
			owner := testResource(fmt.Sprintf("producer-%d", i))
			name := fmt.Sprintf("secret-%d", i)
			owner.Properties = map[string]any{"secrets": map[string]any{"name": name}}
			child := generated.GenericResource{ID: new(testScope + "/providers/Radius.Security/secrets/" + name), Type: new("Radius.Security/secrets")}
			selected = append(selected, owner, child)
			client.EXPECT().DeleteResource(gomock.Any(), *owner.Type, *owner.ID, false).
				DoAndReturn(func(context.Context, string, string, bool) (clients.DeleteResourceResult, error) {
					deleting.Add(1)
					defer deleting.Add(-1)
					<-releaseDeletes
					return clients.DeleteResourceResult{Deleted: true}, nil
				})
		}
		client.EXPECT().GetResource(gomock.Any(), "Radius.Security/secrets", gomock.Any()).
			DoAndReturn(func(ctx context.Context, _, _ string) (generated.GenericResource, error) {
				reading.Add(1)
				defer reading.Add(-1)
				<-ctx.Done()
				return generated.GenericResource{}, ctx.Err()
			}).AnyTimes()
		done := make(chan error, 1)
		go func() {
			done <- DeleteResourcesInParallel(ctx, client, &output.MockOutput{}, selected, false)
		}()
		synctest.Wait()
		require.EqualValues(t, maxParallelDeletes, deleting.Load())
		require.Zero(t, reading.Load())
		close(releaseDeletes)
		synctest.Wait()
		require.Zero(t, deleting.Load())
		require.EqualValues(t, maxParallelDeletes, reading.Load())
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		synctest.Wait()
		require.Zero(t, reading.Load())
	})

	t.Run("already canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		client := clients.NewMockApplicationsManagementClient(gomock.NewController(t))
		require.ErrorIs(t, DeleteResourcesInParallel(ctx, client, &output.MockOutput{}, []generated.GenericResource{testResource("a")}, false), context.Canceled)
	})
}

func Test_DeleteResourcesInParallel_ManagedSecretDeadline(t *testing.T) {
	for _, timeout := range []time.Duration{managedSecretDeleteTimeout, 2 * time.Second} {
		t.Run(timeout.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if timeout < managedSecretDeleteTimeout {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, timeout)
					defer cancel()
				}
				client := clients.NewMockApplicationsManagementClient(gomock.NewController(t))
				var selected []generated.GenericResource
				for i := range maxParallelDeletes + 1 {
					name := fmt.Sprintf("producer-%d", i)
					owner := testResource(name)
					owner.Properties = map[string]any{"secrets": map[string]any{"name": name}}
					child := generated.GenericResource{ID: new(testScope + "/providers/Radius.Security/secrets/" + name), Type: new("Radius.Security/secrets")}
					selected = append(selected, owner, child)
					client.EXPECT().DeleteResource(gomock.Any(), *owner.Type, *owner.ID, false).Return(clients.DeleteResourceResult{Deleted: true}, nil)
				}
				client.EXPECT().GetResource(gomock.Any(), "Radius.Security/secrets", gomock.Any()).
					Return(generated.GenericResource{Properties: map[string]any{"provisioningState": "Updating"}}, nil).AnyTimes()
				start := time.Now()
				err := DeleteResourcesInParallel(ctx, client, &output.MockOutput{}, selected, false)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Equal(t, timeout, time.Since(start), "queued secrets must share one deadline")
			})
		})
	}
}

func Test_DeleteResourcesInParallel_ManagedSecretOverlap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const secretType = "Radius.Security/secrets"
		owner, child := managedSecretPair()
		ctrl := gomock.NewController(t)
		client := clients.NewMockApplicationsManagementClient(ctrl)
		startCascade := make(chan struct{})
		finishCascade := make(chan struct{})
		var directDeletes atomic.Int32
		client.EXPECT().DeleteResource(gomock.Any(), secretType, *child.ID, false).
			DoAndReturn(func(ctx context.Context, _, _ string, _ bool) (clients.DeleteResourceResult, error) {
				directDeletes.Add(1)
				<-ctx.Done()
				return clients.DeleteResourceResult{}, ctx.Err()
			}).AnyTimes()
		client.EXPECT().DeleteResource(gomock.Any(), testResourceType, *owner.ID, false).
			DoAndReturn(func(context.Context, string, string, bool) (clients.DeleteResourceResult, error) {
				<-startCascade
				if directDeletes.Load() != 0 {
					return clients.DeleteResourceResult{}, fmt.Errorf("managed secret DELETE: 409 Conflict, state Updating")
				}
				return clients.DeleteResourceResult{Deleted: true}, nil
			})
		client.EXPECT().GetResource(gomock.Any(), secretType, deleteResourceKey(*child.ID)).
			DoAndReturn(func(ctx context.Context, _, _ string) (generated.GenericResource, error) {
				select {
				case <-finishCascade:
					return generated.GenericResource{}, &azcore.ResponseError{StatusCode: http.StatusNotFound}
				case <-ctx.Done():
					return generated.GenericResource{}, ctx.Err()
				}
			}).AnyTimes()

		done := make(chan error, 1)
		go func() {
			done <- DeleteResourcesInParallel(t.Context(), client, &output.MockOutput{}, []generated.GenericResource{child, owner}, false)
		}()
		synctest.Wait()
		close(startCascade)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("deletion completed before server-side secret cleanup: %v", err)
		default:
		}
		close(finishCascade)
		require.NoError(t, <-done)
		require.Zero(t, directDeletes.Load())
	})
}

func withPendingRecipeDeployments(resource generated.GenericResource, state string, pending ...string) generated.GenericResource {
	deployments := []any{}
	for _, id := range pending {
		deployments = append(deployments, id)
	}
	resource.Properties = map[string]any{"provisioningState": state, "status": map[string]any{"pendingRecipeDeployments": deployments}}
	return resource
}

func Test_DeleteResourcesInParallel_ManagedSecretSkippedRecipeDeployments(t *testing.T) {
	for _, tt := range []struct {
		name  string
		force bool
		// polls are the managed secret's GET responses before it disappears.
		polls []generated.GenericResource
		want  []string
	}{
		{name: "reports the last pending deployments seen", force: true, want: []string{"polled"},
			polls: []generated.GenericResource{{Properties: map[string]any{"provisioningState": "Deleting", "status": map[string]any{"pendingRecipeDeployments": []any{"polled"}}}}}},
		{name: "reports the listed pending deployments when the secret is gone before the first poll", force: true, want: []string{"listed"}},
		{name: "reports nothing once the secret has no pending deployments", force: true,
			polls: []generated.GenericResource{{Properties: map[string]any{"provisioningState": "Deleting", "status": map[string]any{}}}}},
		{name: "reports nothing without force"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				owner, child := managedSecretPair()
				child = withPendingRecipeDeployments(child, "Succeeded", "listed")
				id := deleteResourceKey(*child.ID)
				client := clients.NewMockApplicationsManagementClient(gomock.NewController(t))
				client.EXPECT().DeleteResource(gomock.Any(), *owner.Type, *owner.ID, tt.force).Return(clients.DeleteResourceResult{Deleted: true}, nil)
				var sequence []any
				for _, poll := range tt.polls {
					sequence = append(sequence, client.EXPECT().GetResource(gomock.Any(), *child.Type, id).Return(poll, nil))
				}
				sequence = append(sequence, client.EXPECT().GetResource(gomock.Any(), *child.Type, id).
					Return(generated.GenericResource{}, &azcore.ResponseError{StatusCode: http.StatusNotFound}))
				gomock.InOrder(sequence...)

				sink := &output.MockOutput{}
				require.NoError(t, DeleteResourcesInParallel(t.Context(), client, sink, []generated.GenericResource{owner, child}, tt.force))
				var warnings []any
				for _, write := range sink.Writes {
					if log, ok := write.(output.LogOutput); ok && log.Format == MsgManagedSecretSkippedRecipeDeployments {
						warnings = append(warnings, log.Params)
					}
				}
				if tt.want == nil {
					require.Empty(t, warnings)
				} else {
					require.Equal(t, []any{[]any{*child.ID, strings.Join(tt.want, ", ")}}, warnings)
				}
			})
		})
	}
}

func Test_DeleteResourcesInParallel_OrphanSecretSkippedRecipeDeploymentsWithAnotherFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner, child := managedSecretPair()
		failingOwner := testResourceWithSecrets("failing", map[string]any{"name": "failing-secret"})
		failingChild := generated.GenericResource{ID: new(testScope + "/providers/Radius.Security/secrets/failing-secret"), Type: child.Type}
		id, failingID := deleteResourceKey(*child.ID), deleteResourceKey(*failingChild.ID)
		client := clients.NewMockApplicationsManagementClient(gomock.NewController(t))
		// Both producers are already absent, so rad deletes each orphaned secret itself.
		client.EXPECT().DeleteResource(gomock.Any(), *owner.Type, *owner.ID, true).Return(clients.DeleteResourceResult{}, nil)
		client.EXPECT().DeleteResource(gomock.Any(), *failingOwner.Type, *failingOwner.ID, true).Return(clients.DeleteResourceResult{}, nil)
		orphanDeleted := make(chan struct{})
		gomock.InOrder(
			client.EXPECT().GetResource(gomock.Any(), *child.Type, id).Return(generated.GenericResource{Properties: map[string]any{"provisioningState": "Succeeded"}}, nil),
			client.EXPECT().DeleteResource(gomock.Any(), *child.Type, id, true).
				DoAndReturn(func(context.Context, string, string, bool) (clients.DeleteResourceResult, error) {
					return clients.DeleteResourceResult{Deleted: true, SkippedRecipeDeployments: []string{"exact"}}, nil
				}),
			client.EXPECT().GetResource(gomock.Any(), *child.Type, id).
				DoAndReturn(func(context.Context, string, string) (generated.GenericResource, error) {
					close(orphanDeleted)
					return generated.GenericResource{}, &azcore.ResponseError{StatusCode: http.StatusNotFound}
				}),
		)
		failure := errors.New("orphan delete failed")
		gomock.InOrder(
			client.EXPECT().GetResource(gomock.Any(), *child.Type, failingID).Return(generated.GenericResource{Properties: map[string]any{"provisioningState": "Succeeded"}}, nil),
			client.EXPECT().DeleteResource(gomock.Any(), *child.Type, failingID, true).
				DoAndReturn(func(context.Context, string, string, bool) (clients.DeleteResourceResult, error) {
					<-orphanDeleted
					return clients.DeleteResourceResult{}, failure
				}),
		)

		sink := &output.MockOutput{}
		err := DeleteResourcesInParallel(t.Context(), client, sink, []generated.GenericResource{owner, child, failingOwner, failingChild}, true)
		require.ErrorIs(t, err, failure)
		require.Contains(t, sink.Writes, output.LogOutput{Format: MsgManagedSecretSkippedRecipeDeployments, Params: []any{*child.ID, "exact"}})
	})
}

func Test_WaitForManagedSecretDeletion_OrphanSkippedRecipeDeployments(t *testing.T) {
	for _, tt := range []struct {
		name      string
		result    clients.DeleteResourceResult
		deleteErr error
		finalErr  error
		want      []string
	}{
		{name: "rad's own delete reports exactly what it skipped", result: clients.DeleteResourceResult{Deleted: true, SkippedRecipeDeployments: []string{"exact"}}, want: []string{"exact"}},
		{name: "secret already gone keeps the pending deployments seen", deleteErr: &azcore.ResponseError{StatusCode: http.StatusNotFound}, want: []string{"seen"}},
		{name: "secret already absent keeps the pending deployments seen", result: clients.DeleteResourceResult{}, want: []string{"seen"}},
		{name: "a failed confirmation keeps what rad's delete skipped", result: clients.DeleteResourceResult{Deleted: true, SkippedRecipeDeployments: []string{"exact"}},
			finalErr: &azcore.ResponseError{StatusCode: http.StatusInternalServerError}, want: []string{"exact"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				owner, child := managedSecretPair()
				client := clients.NewMockApplicationsManagementClient(gomock.NewController(t))
				var finalErr error = &azcore.ResponseError{StatusCode: http.StatusNotFound}
				if tt.finalErr != nil {
					finalErr = tt.finalErr
				}
				final := client.EXPECT().GetResource(gomock.Any(), *child.Type, *child.ID).Return(generated.GenericResource{}, finalErr)
				gomock.InOrder(
					client.EXPECT().GetResource(gomock.Any(), *child.Type, *child.ID).Return(withPendingRecipeDeployments(child, "Succeeded", "seen"), nil),
					client.EXPECT().DeleteResource(gomock.Any(), *child.Type, *child.ID, true).Return(tt.result, tt.deleteErr),
					final,
				)
				skipped, err := waitForManagedSecretDeletion(t.Context(), client, *child.ID, *owner.ID, nil, true, true)
				if tt.finalErr != nil {
					require.ErrorIs(t, err, tt.finalErr)
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, tt.want, skipped)
			})
		})
	}
}

// managedSecretOf returns a producer and its selected managed secret, whose status lists the given pending
// recipe deployments.
func managedSecretOf(name string, pending ...string) (generated.GenericResource, generated.GenericResource) {
	owner := testResourceWithSecrets(name, map[string]any{"name": name + "-secret"})
	child := generated.GenericResource{ID: new(testScope + "/providers/Radius.Security/secrets/" + name + "-secret"), Type: new("Radius.Security/secrets")}
	return owner, withPendingRecipeDeployments(child, "Succeeded", pending...)
}

func maySkipWarnings(writes []any) []any {
	warnings := []any{}
	for _, write := range writes {
		if log, ok := write.(output.LogOutput); ok && log.Format == MsgMaySkipRecipeDeployments {
			warnings = append(warnings, log.Params)
		}
	}
	return warnings
}

// Test_DeleteResourcesInParallel_ProducerFailureKeepsManagedSecretWarnings covers a producer failure that stops the
// command after other forced producer deletes, which also delete their managed secrets with force, completed.
func Test_DeleteResourcesInParallel_ProducerFailureKeepsManagedSecretWarnings(t *testing.T) {
	failure := errors.New("producer delete failed")
	for _, tt := range []struct {
		name string
		// ownerResults are the delete outcomes of the producers that own a managed secret, in order.
		ownerResults []clients.DeleteResourceResult
		ownerErrs    []error
		pending      [][]string
		force        bool
		want         []any
	}{
		{name: "a completed producer's secret pending deployments are reported", force: true,
			ownerResults: []clients.DeleteResourceResult{{Deleted: true}}, ownerErrs: []error{nil},
			pending: [][]string{{"p1"}}, want: []any{[]any{testScope + "/providers/Radius.Security/secrets/a-secret", "p1"}}},
		{name: "every completed producer is reported", force: true,
			ownerResults: []clients.DeleteResourceResult{{Deleted: true}, {Deleted: true}}, ownerErrs: []error{nil, nil},
			pending: [][]string{{"p1"}, {"p2", "p3"}}, want: []any{
				[]any{testScope + "/providers/Radius.Security/secrets/a-secret", "p1"},
				[]any{testScope + "/providers/Radius.Security/secrets/b-secret", "p2, p3"},
			}},
		{name: "a producer whose own delete failed may still have deleted its secret", force: true,
			ownerResults: []clients.DeleteResourceResult{{}}, ownerErrs: []error{errors.New("canceled while polling")},
			pending: [][]string{{"p1"}}, want: []any{[]any{testScope + "/providers/Radius.Security/secrets/a-secret", "p1"}}},
		{name: "an already absent producer left its secret alone", force: true,
			ownerResults: []clients.DeleteResourceResult{{}}, ownerErrs: []error{&azcore.ResponseError{StatusCode: http.StatusNotFound}},
			pending: [][]string{{"p1"}}, want: []any{}},
		{name: "a secret without pending deployments is not reported", force: true,
			ownerResults: []clients.DeleteResourceResult{{Deleted: true}}, ownerErrs: []error{nil},
			pending: [][]string{nil}, want: []any{}},
		{name: "nothing is skipped without force",
			ownerResults: []clients.DeleteResourceResult{{Deleted: true}}, ownerErrs: []error{nil},
			pending: [][]string{{"p1"}}, want: []any{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := clients.NewMockApplicationsManagementClient(gomock.NewController(t))
				// The failing producer waits until every other producer delete has finished, and they wait until it
				// has started, so a failure can't cancel it first.
				var finished sync.WaitGroup
				failingStarted := make(chan struct{})
				var selected []generated.GenericResource
				for i := range tt.ownerResults {
					owner, child := managedSecretOf(string(rune('a'+i)), tt.pending[i]...)
					selected = append(selected, owner, child)
					finished.Add(1)
					client.EXPECT().DeleteResource(gomock.Any(), *owner.Type, *owner.ID, tt.force).
						DoAndReturn(func(context.Context, string, string, bool) (clients.DeleteResourceResult, error) {
							defer finished.Done()
							<-failingStarted
							return tt.ownerResults[i], tt.ownerErrs[i]
						})
				}
				failing := testResource("failing")
				selected = append(selected, failing)
				client.EXPECT().DeleteResource(gomock.Any(), *failing.Type, *failing.ID, tt.force).
					DoAndReturn(func(context.Context, string, string, bool) (clients.DeleteResourceResult, error) {
						close(failingStarted)
						finished.Wait()
						return clients.DeleteResourceResult{}, failure
					})

				sink := &output.MockOutput{}
				err := DeleteResourcesInParallel(t.Context(), client, sink, selected, tt.force)
				require.Error(t, err)
				require.Equal(t, tt.want, maySkipWarnings(sink.Writes))
			})
		})
	}
}

// Test_DeleteResourcesInParallel_SecretWaitFailureKeepsWarnings covers a managed secret wait that fails after the
// server's forced delete may already have removed the secret.
func Test_DeleteResourcesInParallel_SecretWaitFailureKeepsWarnings(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force=%t", force), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				owner, child := managedSecretOf("a", "listed")
				id := deleteResourceKey(*child.ID)
				client := clients.NewMockApplicationsManagementClient(gomock.NewController(t))
				client.EXPECT().DeleteResource(gomock.Any(), *owner.Type, *owner.ID, force).Return(clients.DeleteResourceResult{Deleted: true}, nil)
				waitErr := &azcore.ResponseError{StatusCode: http.StatusInternalServerError}
				gomock.InOrder(
					client.EXPECT().GetResource(gomock.Any(), *child.Type, id).Return(withPendingRecipeDeployments(child, "Deleting", "seen"), nil),
					client.EXPECT().GetResource(gomock.Any(), *child.Type, id).Return(generated.GenericResource{}, waitErr),
				)

				sink := &output.MockOutput{}
				err := DeleteResourcesInParallel(t.Context(), client, sink, []generated.GenericResource{owner, child}, force)
				require.ErrorIs(t, err, waitErr)
				want := []any{}
				if force {
					want = []any{[]any{*child.ID, "seen"}}
				}
				require.Equal(t, want, maySkipWarnings(sink.Writes))
			})
		})
	}
}

// Test_DeleteResourcesInParallel_FailureKeepsOwnPendingDeploymentWarnings covers resources whose own forced delete
// ended in an error, for example a poll canceled by another failure, while the server may still finish it.
func Test_DeleteResourcesInParallel_FailureKeepsOwnPendingDeploymentWarnings(t *testing.T) {
	failure := errors.New("delete failed")
	for _, tt := range []struct {
		name   string
		result clients.DeleteResourceResult
		err    error
		force  bool
		want   []any
	}{
		{name: "an interrupted delete reports the resource's own pending deployments", err: context.Canceled, force: true,
			want: []any{[]any{testScope + "/providers/Radius.Security/secrets/orphan", "own"}}},
		{name: "a completed delete reports the exact list, not a guess", result: clients.DeleteResourceResult{Deleted: true}, force: true, want: []any{}},
		{name: "an already absent resource is not reported", err: &azcore.ResponseError{StatusCode: http.StatusNotFound}, force: true, want: []any{}},
		{name: "nothing is skipped without force", err: context.Canceled, want: []any{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// An orphaned secret, whose producer is already gone, is deleted directly like any other resource.
				orphan := withPendingRecipeDeployments(generated.GenericResource{
					ID: new(testScope + "/providers/Radius.Security/secrets/orphan"), Type: new("Radius.Security/secrets"),
				}, "Succeeded", "own")
				failing := testResource("failing")
				client := clients.NewMockApplicationsManagementClient(gomock.NewController(t))
				failingStarted, orphanDone := make(chan struct{}), make(chan struct{})
				client.EXPECT().DeleteResource(gomock.Any(), *orphan.Type, *orphan.ID, tt.force).
					DoAndReturn(func(context.Context, string, string, bool) (clients.DeleteResourceResult, error) {
						defer close(orphanDone)
						<-failingStarted
						return tt.result, tt.err
					})
				client.EXPECT().DeleteResource(gomock.Any(), *failing.Type, *failing.ID, tt.force).
					DoAndReturn(func(context.Context, string, string, bool) (clients.DeleteResourceResult, error) {
						close(failingStarted)
						<-orphanDone
						return clients.DeleteResourceResult{}, failure
					})

				sink := &output.MockOutput{}
				require.Error(t, DeleteResourcesInParallel(t.Context(), client, sink, []generated.GenericResource{orphan, failing}, tt.force))
				require.Equal(t, tt.want, maySkipWarnings(sink.Writes))
			})
		})
	}
}
