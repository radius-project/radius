//go:build !windows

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

package apiserverstore

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/radius-project/radius/pkg/components/database"
	ucpv1alpha1 "github.com/radius-project/radius/pkg/components/database/apiserverstore/api/ucp.dev/v1alpha1"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/util/etag"
	"github.com/radius-project/radius/pkg/upgrade/hashmigration"
	"github.com/radius-project/radius/test/ucp/kubeenv"
	shared "github.com/radius-project/radius/test/ucp/storetest"
)

func Test_ResourceName_Normalize(t *testing.T) {
	resourceNameTests := []struct {
		desc       string
		resourceID string
		objectName string
	}{
		{
			"ucp_resourcegroup_with_valid_characters",
			"/planes/radius/local/resourceGroups/test-Group",
			"scope.test-group.67fbba5bd74b18ae00a6a91be9f43a55a48eee99",
		},
		{
			"ucp_resourcegroup_with_underscore",
			"/planes/radius/local/resourceGroups/test_group",
			"scope.testx5fgroup.ba43ebf75323cc0f3db85cd03612c29526944768",
		},
		{
			"ucp_resourcegroup_with_colon",
			"/planes/radius/local/resourceGroups/test:group",
			"scope.testx3agroup.34a1c433a894e07210075f068e81982855bb708a",
		},
		{
			"ucp_resourcegroup_with_undercore_char_code",
			"/planes/radius/local/resourceGroups/testx5fgroup",
			"scope.testx5fgroup.ed102966e22c47a92f3c3b2fb31cb535b127a6fb",
		},
		{
			"ucp_resourcegroup_with_long_resourcegroup_name",
			"/planes/radius/local/resourceGroups/" + strings.Repeat("longResourceGroupName", 50),
			"scope.longresourcegroupnamelongresourcegroupnamelongresourcegroupnamelongresourcegroupnamelongresourcegroupnamelongresourcegroupnamelongresourcegroupnamelongresourcegroupnamelongresourcegroupnamelongresourcegroup.7934e91c6c33eda65102b1b07847cbb38e1c808f",
		},
		{
			"ucp_id_with_underscore",
			"/planes/radius/local/resourceGroups/test_group/providers/Applications.Core/environments/cool_test",
			"resource.coolx5ftest.11c22a1c449df72a5983a3d59bd4f74dcade368f",
		},
		{
			"ucp_id_with_dot",
			"/planes/radius/local/resourceGroups/test_group/providers/Applications.Core/environments/cool.test",
			"resource.coolx2etest.b31698511fc6c1925886f805e5320fe22b797610",
		},
		{
			"ucp_id_with_hyphen",
			"/planes/radius/local/resourceGroups/test_group/providers/Applications.Core/environments/cool-test",
			"resource.cool-test.9fdd9424fe5520537d421b24ef5c9baa27d77af1",
		},
		{
			"ucp_id_with_long_resource_name",
			"/planes/radius/local/resourceGroups/test_group/providers/Applications.Core/environments/" + strings.Repeat("longResourceName", 50),
			"resource.longresourcenamelongresourcenamelongresourcenamelongresourcenamelongresourcenamelongresourcenamelongresourcenamelongresourcenamelongresourcenamelongresourcenamelongresourcenamelongresourcenamelongresourc.b8407bd19b9b40a6b5aadf286deea390389ea5b4",
		},
	}

	for _, tt := range resourceNameTests {
		t.Run(tt.desc, func(t *testing.T) {
			rid, err := resources.Parse(tt.resourceID)
			require.NoError(t, err)

			key := resourceName(rid)

			require.Equal(t, tt.objectName, key)
			require.LessOrEqual(t, len(key), 253)
		})
	}
}

func Test_APIServer_Client(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	// The APIServer tests require installation of the Kubernetes test environment binaries.
	// Our Makefile knows how to download the amd64 version of these on MacOS.
	rc, env, err := kubeenv.StartEnvironment([]string{filepath.Join("..", "..", "..", "..", "deploy", "Chart", "crds", "ucpd")})

	require.NoError(t, err, "If this step is failing for you, run `make test` inside the repository and try again. If you are still stuck then ask for help.")
	defer func() {
		_ = env.Stop()
	}()

	ns := "radius-test"
	err = kubeenv.EnsureNamespace(ctx, rc, ns)
	require.NoError(t, err)

	client := NewAPIServerClient(rc, ns)
	require.NotNil(t, client)

	clear := func(t *testing.T) {
		err := client.client.DeleteAllOf(ctx, &ucpv1alpha1.Resource{}, runtimeclient.InNamespace(ns))
		require.NoError(t, err)
	}

	// The actual test logic lives in a shared package, we're just doing the setup here.
	shared.RunTest(t, client, clear)

	// The APIServer implementation is complex enough that we have some of our tests in addition
	// to the standard suite.

	// The API server rejects each of these sizes with a different error: etcd's limit, the limit of the API server's
	// etcd client, and the API server's own limit.
	for _, size := range []int{1600, 2500, 3200} {
		t.Run(fmt.Sprintf("save_%d_kib_is_too_large", size), func(t *testing.T) {
			clear(t)

			obj := database.Object{ID: shared.Resource1ID.String(), Data: shared.Data1}
			require.NoError(t, client.Save(ctx, &obj))

			for _, id := range []string{shared.Resource1ID.String(), shared.Resource2ID.String()} {
				err := client.Save(ctx, &database.Object{ID: id, Data: map[string]any{"value": strings.Repeat("a", size*1024)}})
				require.ErrorIs(t, err, &database.ErrTooLarge{})
			}

			stored, err := client.Get(ctx, shared.Resource1ID.String())
			require.NoError(t, err)
			require.Equal(t, shared.Data1, stored.Data)
		})
	}

	t.Run("save_resource_and_validate_kubernetes_object", func(t *testing.T) {
		clear(t)

		obj1 := database.Object{
			ID:   shared.Resource1ID.String(),
			Data: shared.Data1,
		}
		err := client.Save(ctx, &obj1)
		require.NoError(t, err)

		// Now let's look at the kubernetes object.
		resourceName := resourceName(shared.Resource1ID)

		resource := ucpv1alpha1.Resource{}
		err = rc.Get(ctx, runtimeclient.ObjectKey{Namespace: ns, Name: resourceName}, &resource)
		require.NoError(t, err)

		expected := map[string]string{
			"ucp.dev/kind":                 "resource",
			"ucp.dev/resource-type":        "system.resources_resourcetype1",
			"ucp.dev/scope-radius":         "local",
			"ucp.dev/scope-resourcegroups": "group1",
		}

		require.Equal(t, expected, resource.Labels)
	})

	t.Run("legacy_named_resource_is_found_updated_and_deleted", func(t *testing.T) {
		clear(t)

		// Simulate a resource written by an older version of Radius: the Kubernetes object is stored
		// under the legacy (SHA-1) name. The SHA-256 migration must continue to find, update, and
		// delete it without orphaning the existing data.
		legacyName := legacyResourceName(shared.Resource1ID)
		legacyObject := ucpv1alpha1.Resource{
			Name:      legacyName,
			Namespace: ns,
			Entries: []ucpv1alpha1.ResourceEntry{
				{
					ID:   shared.Resource1ID.String(),
					ETag: etag.New(shared.MarshalOrPanic(shared.Data1)),
					Data: &runtime.RawExtension{Raw: shared.MarshalOrPanic(shared.Data1)},
				},
			},
		}
		err := rc.Create(ctx, &legacyObject)
		require.NoError(t, err)

		// Get must find the resource via the legacy-name fallback.
		got, err := client.Get(ctx, shared.Resource1ID.String())
		require.NoError(t, err)
		require.Equal(t, shared.Resource1ID.String(), got.ID)

		// Save must update the existing legacy object in place rather than creating a new object under
		// the current (SHA-256) name.
		obj := database.Object{
			ID:   shared.Resource1ID.String(),
			Data: shared.Data2,
		}
		err = client.Save(ctx, &obj)
		require.NoError(t, err)

		// The data stays under the legacy name. The save only records in the current (SHA-256) named object that it
		// wrote the legacy object, so a migrator that read the legacy object before cannot copy the replaced value.
		currentName := resourceName(shared.Resource1ID)
		fence := ucpv1alpha1.Resource{}
		require.NoError(t, rc.Get(ctx, runtimeclient.ObjectKey{Namespace: ns, Name: currentName}, &fence))
		require.Empty(t, fence.Entries, "save must not duplicate the resource under the current name")
		records, err := migrationRecords(&fence)
		require.NoError(t, err)
		require.Equal(t, map[string]migrationRecord{strings.ToLower(shared.Resource1ID.String()): {State: recordLegacy, Fence: 1}}, records)

		updated := ucpv1alpha1.Resource{}
		err = rc.Get(ctx, runtimeclient.ObjectKey{Namespace: ns, Name: legacyName}, &updated)
		require.NoError(t, err)
		require.Len(t, updated.Entries, 1)
		require.Equal(t, shared.Resource1ID.String(), updated.Entries[0].ID)

		// Delete must remove the resource via the legacy-name fallback.
		err = client.Delete(ctx, shared.Resource1ID.String())
		require.NoError(t, err)

		err = rc.Get(ctx, runtimeclient.ObjectKey{Namespace: ns, Name: legacyName}, &ucpv1alpha1.Resource{})
		require.True(t, apierrors.IsNotFound(err))

		// The current object keeps a tombstone, so a migrator that read the legacy object before the delete cannot
		// bring the resource back.
		requireTombstone(t, ctx, rc, ns, shared.Resource1ID)
		_, err = client.Get(ctx, shared.Resource1ID.String())
		require.ErrorIs(t, err, &database.ErrNotFound{})
	})

	t.Run("save_resource_and_validate_kubernetes_object_uppercase_name", func(t *testing.T) {
		clear(t)

		obj1 := database.Object{
			ID:   shared.Resource3ID.String(),
			Data: shared.Data1,
		}
		err := client.Save(ctx, &obj1)
		require.NoError(t, err)

		// Now let's look at the kubernetes object.
		resourceName := resourceName(shared.Resource3ID)

		resource := ucpv1alpha1.Resource{}
		err = rc.Get(ctx, runtimeclient.ObjectKey{Namespace: ns, Name: resourceName}, &resource)
		require.NoError(t, err)

		expected := map[string]string{
			"ucp.dev/kind":                 "resource",
			"ucp.dev/resource-type":        "system.resources_resourcetype2",
			"ucp.dev/scope-radius":         "local",
			"ucp.dev/scope-resourcegroups": "group2",
		}

		require.Equal(t, expected, resource.Labels)
	})

	t.Run("legacy_entry_in_current_bucket_collision", func(t *testing.T) {
		clear(t)

		id := shared.Resource1ID
		current := fallbackTestResource(t, ns, resourceName(id), "current", []resources.ID{shared.Resource2ID})
		legacy := fallbackTestResource(t, ns, legacyResourceName(id), "legacy", []resources.ID{id, shared.Resource3ID})
		require.NoError(t, rc.Create(ctx, current))
		require.NoError(t, rc.Create(ctx, legacy))

		got, err := client.Get(ctx, id.String())
		require.NoError(t, err)
		require.Equal(t, "legacy-etag", got.ETag)
		require.Equal(t, map[string]any{"format": "legacy"}, got.Data)

		obj := &database.Object{ID: id.String(), Data: shared.Data2}
		require.ErrorIs(t, client.Save(ctx, obj, database.WithETag("stale")), &database.ErrConcurrency{})
		require.NoError(t, client.Save(ctx, obj, database.WithETag(got.ETag)))

		updated := &ucpv1alpha1.Resource{}
		require.NoError(t, rc.Get(ctx, runtimeclient.ObjectKeyFromObject(legacy), updated))
		require.Equal(t, legacy.UID, updated.UID)
		require.NotEqual(t, legacy.ResourceVersion, updated.ResourceVersion)
		require.Len(t, updated.Entries, 2)
		require.Equal(t, legacy.Entries[1], updated.Entries[1])
		require.Equal(t, obj.ETag, updated.Entries[0].ETag)
		require.JSONEq(t, string(shared.MarshalOrPanic(shared.Data2)), string(updated.Entries[0].Data.Raw))

		// The current bucket keeps its entries; the save records its fence there.
		unchanged := &ucpv1alpha1.Resource{}
		require.NoError(t, rc.Get(ctx, runtimeclient.ObjectKeyFromObject(current), unchanged))
		require.Equal(t, current.UID, unchanged.UID)
		require.Equal(t, current.Entries, unchanged.Entries)
		records, err := migrationRecords(unchanged)
		require.NoError(t, err)
		require.Equal(t, map[string]migrationRecord{strings.ToLower(id.String()): {State: recordLegacy, Fence: 1}}, records)

		result, err := client.Query(ctx, database.Query{RootScope: shared.RadiusScope, ScopeRecursive: true, ResourceType: id.Type()})
		require.NoError(t, err)
		matches := 0
		for _, entry := range result.Items {
			if strings.EqualFold(entry.ID, id.String()) {
				matches++
			}
		}
		require.Equal(t, 1, matches)

		require.ErrorIs(t, client.Delete(ctx, id.String(), database.WithETag("stale")), &database.ErrConcurrency{})
		require.NoError(t, client.Delete(ctx, id.String(), database.WithETag(obj.ETag)))
		require.NoError(t, rc.Get(ctx, runtimeclient.ObjectKeyFromObject(legacy), updated))
		require.Equal(t, legacy.UID, updated.UID)
		require.Equal(t, legacy.Entries[1:], updated.Entries)
		require.Equal(t, map[string]string(assignLabels(updated)), updated.Labels)
		require.NoError(t, rc.Get(ctx, runtimeclient.ObjectKeyFromObject(current), unchanged))
		require.Equal(t, current.Entries, unchanged.Entries)
		records, err = migrationRecords(unchanged)
		require.NoError(t, err)
		require.Equal(t, map[string]migrationRecord{strings.ToLower(id.String()): {State: recordDeleted}}, records, "the delete of an entry with a legacy copy leaves a tombstone")
	})

	t.Run("migrate_legacy_names", func(t *testing.T) {
		clear(t)

		legacyResource := fallbackTestResource(t, ns, legacyResourceName(shared.Resource1ID), "legacy", []resources.ID{shared.Resource1ID})
		legacyScope := fallbackTestResource(t, ns, legacyResourceName(shared.ResourceGroup1ID), "scope", []resources.ID{shared.ResourceGroup1ID})
		unrelated := fallbackTestResource(t, ns, resourceName(shared.Resource2ID), "current", []resources.ID{shared.Resource2ID})
		for _, object := range []*ucpv1alpha1.Resource{legacyResource, legacyScope, unrelated} {
			require.NoError(t, rc.Create(ctx, object))
		}

		result, err := client.MigrateLegacyNames(ctx, nil)
		require.NoError(t, err)
		require.Equal(t, hashmigration.Result{Migrated: 2}, result)

		for _, legacy := range []*ucpv1alpha1.Resource{legacyResource, legacyScope} {
			err := rc.Get(ctx, runtimeclient.ObjectKeyFromObject(legacy), &ucpv1alpha1.Resource{})
			require.True(t, apierrors.IsNotFound(err), "legacy object %s must be removed", legacy.Name)
		}

		for _, id := range []resources.ID{shared.Resource1ID, shared.ResourceGroup1ID} {
			migrated := &ucpv1alpha1.Resource{}
			require.NoError(t, rc.Get(ctx, runtimeclient.ObjectKey{Namespace: ns, Name: resourceName(id)}, migrated))
			require.Len(t, migrated.Entries, 1)
			require.Equal(t, map[string]string(assignLabels(migrated)), migrated.Labels)
		}

		got, err := client.Get(ctx, shared.Resource1ID.String())
		require.NoError(t, err)
		require.Equal(t, "legacy-etag", got.ETag, "callers holding the old ETag must still succeed")
		require.Equal(t, map[string]any{"format": "legacy"}, got.Data)

		obj := &database.Object{ID: shared.Resource1ID.String(), Data: shared.Data2}
		require.NoError(t, client.Save(ctx, obj, database.WithETag(got.ETag)))

		queried, err := client.Query(ctx, database.Query{RootScope: shared.RadiusScope, ScopeRecursive: true, ResourceType: shared.Resource1ID.Type()})
		require.NoError(t, err)
		matches := 0
		for _, item := range queried.Items {
			if strings.EqualFold(item.ID, shared.Resource1ID.String()) {
				matches++
			}
		}
		require.Equal(t, 1, matches)

		unchanged := &ucpv1alpha1.Resource{}
		require.NoError(t, rc.Get(ctx, runtimeclient.ObjectKeyFromObject(unrelated), unchanged))
		require.Equal(t, unrelated.Entries, unchanged.Entries)

		again, err := client.MigrateLegacyNames(ctx, nil)
		require.NoError(t, err)
		require.Equal(t, hashmigration.Result{}, again)

		require.NoError(t, client.Delete(ctx, shared.Resource1ID.String(), database.WithETag(obj.ETag)))
		_, err = client.Get(ctx, shared.Resource1ID.String())
		require.ErrorIs(t, err, &database.ErrNotFound{})
		requireTombstone(t, ctx, rc, ns, shared.Resource1ID)

		// A copy written by a migrator that read the legacy object before the move and the delete fails.
		stale := fallbackTestResource(t, ns, resourceName(shared.Resource1ID), "legacy", []resources.ID{shared.Resource1ID})
		require.True(t, apierrors.IsAlreadyExists(rc.Create(ctx, stale)))
		require.NoError(t, client.Save(ctx, &database.Object{ID: shared.Resource1ID.String(), Data: shared.Data1}, database.WithCreateOnly()))
		got, err = client.Get(ctx, shared.Resource1ID.String())
		require.NoError(t, err)
		require.Equal(t, shared.Data1, got.Data)
		require.NotEqual(t, etag.New(shared.MarshalOrPanic(shared.Data1)), got.ETag, "every write gets a fresh storage version")
	})

	t.Run("save_scope_and_validate_kubernetes_object", func(t *testing.T) {
		clear(t)

		obj1 := database.Object{
			ID:   shared.ResourceGroup1ID.String(),
			Data: shared.ResourceGroup1Data,
		}
		err := client.Save(ctx, &obj1)
		require.NoError(t, err)

		// Now let's look at the kubernetes object.
		resourceName := resourceName(shared.ResourceGroup1ID)

		resource := ucpv1alpha1.Resource{}
		err = rc.Get(ctx, runtimeclient.ObjectKey{Namespace: ns, Name: resourceName}, &resource)
		require.NoError(t, err)

		expected := map[string]string{
			"ucp.dev/kind":          "scope",
			"ucp.dev/resource-type": "resourcegroups",
			"ucp.dev/scope-radius":  "local",
		}

		require.Equal(t, expected, resource.Labels)
	})

	t.Run("save_and_validate_kubernetes_object_with_collision", func(t *testing.T) {
		clear(t)

		// In this test we're going to **similuate** a hash collision and verify that it is saved correctly.
		//
		// Let's PRETEND that shared.BasicResource2ID and shared.BasicResource3ID result in the same
		// resource name. That's obviously not the case, but it's good enough for tests.
		resource := ucpv1alpha1.Resource{
			Name:      resourceName(shared.Resource2ID),
			Namespace: ns,
			Entries: []ucpv1alpha1.ResourceEntry{
				{
					ID:   shared.Resource3ID.String(),
					ETag: etag.New(shared.MarshalOrPanic(shared.Data3)),
					Data: &runtime.RawExtension{Raw: shared.MarshalOrPanic(shared.Data3)},
				},
			},
		}
		err := rc.Create(ctx, &resource)
		require.NoError(t, err)

		obj2 := database.Object{
			ID:   shared.Resource2ID.String(),
			Data: shared.Data2,
		}
		err = client.Save(ctx, &obj2)
		require.NoError(t, err)

		// Now let's look at the kubernetes object.
		resourceName := resourceName(shared.Resource2ID)

		err = rc.Get(ctx, runtimeclient.ObjectKey{Namespace: ns, Name: resourceName}, &resource)
		require.NoError(t, err)

		expectedLabels := map[string]string{
			"ucp.dev/kind":                 "resource",
			"ucp.dev/resource-type":        "system.resources_resourcetype2",
			"ucp.dev/scope-radius":         "local",
			"ucp.dev/scope-resourcegroups": "group2",
		}
		require.Equal(t, expectedLabels, resource.Labels)

		expectedEntries := []ucpv1alpha1.ResourceEntry{
			{
				ID:   shared.Resource3ID.String(),
				ETag: etag.New(shared.MarshalOrPanic(shared.Data3)),
				Data: &runtime.RawExtension{Raw: shared.MarshalOrPanic(shared.Data3)},
			},
			{
				ID: shared.Resource2ID.String(),
				// The store writes a fresh, never-reused version.
				Data: &runtime.RawExtension{Raw: shared.MarshalOrPanic(shared.Data2)},
			},
		}
		requireEntries(t, expectedEntries, resource.Entries)

		// Now we should be able to get resource 3 directly. We can't get resource 2 directly because we stored it
		// with the wrong name on purpose.
		obj, err := client.Get(ctx, shared.Resource2ID.String())
		require.NoError(t, err)
		require.Equal(t, shared.Resource2ID.String(), obj.ID)
		require.Equal(t, shared.Data2, obj.Data)

		// We can query it though...
		objs, err := client.Query(ctx, database.Query{RootScope: shared.RadiusScope, ScopeRecursive: true, ResourceType: shared.ResourceType2})
		require.NoError(t, err)
		expected := []database.Object{
			*obj,
			{
				ID:   shared.Resource3ID.String(),
				ETag: etag.New(shared.MarshalOrPanic(shared.Data3)),
				Data: shared.Data3,
			},
		}
		shared.CompareObjectLists(t, expected, objs.Items)
	})

	t.Run("save_with_create_conflict", func(t *testing.T) {
		clear(t)

		// Setup to control the client precisely.
		readyChan := make(chan struct{})
		waitChan := make(chan struct{})

		errChan := make(chan error)

		client := NewAPIServerClient(rc, ns)
		client.readyChan = readyChan
		client.waitChan = waitChan

		// In this test we're going to simulate a conflict caused by concurrent creation of a resource.
		//
		// We'll also pretend that we've encountered a hash collision to make this possible.

		// Start an operation to "save" resource 1
		go func() {
			obj1 := database.Object{
				ID:   shared.Resource1ID.String(),
				Data: shared.Data1,
			}
			err = client.Save(ctx, &obj1)
			errChan <- err
		}()

		// Wait until the client is "ready" to perform a save. Now we'll cause the conflict by the Kubernetes object
		// out of back from the call to Save().
		<-readyChan

		resource := ucpv1alpha1.Resource{
			Name:      resourceName(shared.Resource1ID),
			Namespace: ns,
			Entries: []ucpv1alpha1.ResourceEntry{
				{
					ID:   shared.Resource2ID.String(),
					ETag: etag.New(shared.MarshalOrPanic(shared.Data2)),
					Data: &runtime.RawExtension{Raw: shared.MarshalOrPanic(shared.Data2)},
				},
			},
		}
		err := rc.Create(ctx, &resource)
		require.NoError(t, err)

		// Now we've created the object, so we can let the "save" proceed and find out if it was successful.
		waitChan <- struct{}{}

		// NOTE: we need to cycle readyChan and waitChan again because of the retry logic.
		<-readyChan
		waitChan <- struct{}{}

		err = <-errChan
		require.NoError(t, err, "concurrent save of resource1 failed")

		// Now let's look at the kubernetes object to make sure it wasn't corrupted.
		resourceName := resourceName(shared.Resource1ID)

		err = rc.Get(ctx, runtimeclient.ObjectKey{Namespace: ns, Name: resourceName}, &resource)
		require.NoError(t, err)

		expectedLabels := map[string]string{
			"ucp.dev/kind":                 "resource",
			"ucp.dev/resource-type":        "m_u_l_t_i_p_l_e",
			"ucp.dev/scope-radius":         "local",
			"ucp.dev/scope-resourcegroups": "m_u_l_t_i_p_l_e",
		}
		require.Equal(t, expectedLabels, resource.Labels)

		expectedEntries := []ucpv1alpha1.ResourceEntry{
			{
				ID:   shared.Resource2ID.String(),
				ETag: etag.New(shared.MarshalOrPanic(shared.Data2)),
				Data: &runtime.RawExtension{Raw: shared.MarshalOrPanic(shared.Data2)},
			},
			{
				ID: shared.Resource1ID.String(),
				// The store writes a fresh, never-reused version.
				Data: &runtime.RawExtension{Raw: shared.MarshalOrPanic(shared.Data1)},
			},
		}
		requireEntries(t, expectedEntries, resource.Entries)
	})

	t.Run("save_with_update_conflict", func(t *testing.T) {
		clear(t)

		// Setup to control the client precisely.
		readyChan := make(chan struct{})
		waitChan := make(chan struct{})

		errChan := make(chan error)

		client := NewAPIServerClient(rc, ns)
		client.readyChan = readyChan
		client.waitChan = waitChan

		// In this test we're going to simulate a conflict caused by concurrent update of a resource.
		//
		// We'll also pretend that we've encountered a hash collision to make this possible.

		// First we create the resource
		resource := ucpv1alpha1.Resource{
			Name:      resourceName(shared.Resource1ID),
			Namespace: ns,
			Entries: []ucpv1alpha1.ResourceEntry{
				{
					ID:   shared.Resource2ID.String(),
					ETag: etag.New(shared.MarshalOrPanic(shared.Data2)),
					Data: &runtime.RawExtension{Raw: shared.MarshalOrPanic(shared.Data2)},
				},
			},
		}
		err := rc.Create(ctx, &resource)
		require.NoError(t, err)

		// Start an operation to "save" resource 1
		go func() {
			obj1 := database.Object{
				ID:   shared.Resource1ID.String(),
				Data: shared.Data1,
			}
			err = client.Save(ctx, &obj1)
			errChan <- err
		}()

		// Wait until the client is "ready" to perform a save. Now we'll cause the conflict by the Kubernetes object
		// out of back from the call to Save().
		<-readyChan

		resource.Entries[0].Data = &runtime.RawExtension{Raw: shared.MarshalOrPanic(shared.Data1)}
		resource.Entries[0].ETag = etag.New(shared.MarshalOrPanic(shared.Data1))
		err = rc.Update(ctx, &resource)
		require.NoError(t, err)

		// Now we've updated the object, so we can let the "save" proceed and find out if it was successful.
		waitChan <- struct{}{}

		// NOTE: we need to cycle readyChan and waitChan again because of the retry logic.
		<-readyChan
		waitChan <- struct{}{}

		err = <-errChan
		require.NoError(t, err, "concurrent save of resource1 failed")

		// Now let's look at the kubernetes object to make sure it wasn't corrupted.
		resourceName := resourceName(shared.Resource1ID)

		err = rc.Get(ctx, runtimeclient.ObjectKey{Namespace: ns, Name: resourceName}, &resource)
		require.NoError(t, err)

		expectedLabels := map[string]string{
			"ucp.dev/kind":                 "resource",
			"ucp.dev/resource-type":        "m_u_l_t_i_p_l_e",
			"ucp.dev/scope-radius":         "local",
			"ucp.dev/scope-resourcegroups": "m_u_l_t_i_p_l_e",
		}
		require.Equal(t, expectedLabels, resource.Labels)

		expectedEntries := []ucpv1alpha1.ResourceEntry{
			{
				ID:   shared.Resource2ID.String(),
				ETag: etag.New(shared.MarshalOrPanic(shared.Data1)),
				Data: &runtime.RawExtension{Raw: shared.MarshalOrPanic(shared.Data1)},
			},
			{
				ID: shared.Resource1ID.String(),
				// The store writes a fresh, never-reused version.
				Data: &runtime.RawExtension{Raw: shared.MarshalOrPanic(shared.Data1)},
			},
		}
		requireEntries(t, expectedEntries, resource.Entries)
	})

	t.Run("delete_with_update_conflict", func(t *testing.T) {
		clear(t)

		// Setup to control the client precisely.
		readyChan := make(chan struct{})
		waitChan := make(chan struct{})

		errChan := make(chan error)

		client := NewAPIServerClient(rc, ns)
		client.readyChan = readyChan
		client.waitChan = waitChan

		// In this test we're going to simulate a conflict caused by concurrent update of a resource.
		//
		// We'll also pretend that we've encountered a hash collision to make this possible.

		// First we create the resource
		resource := ucpv1alpha1.Resource{
			Name:      resourceName(shared.Resource1ID),
			Namespace: ns,
			Entries: []ucpv1alpha1.ResourceEntry{
				{
					ID:   shared.Resource1ID.String(),
					ETag: etag.New(shared.MarshalOrPanic(shared.Data1)),
					Data: &runtime.RawExtension{Raw: shared.MarshalOrPanic(shared.Data1)},
				},
				{
					ID:   shared.Resource2ID.String(),
					ETag: etag.New(shared.MarshalOrPanic(shared.Data1)),
					Data: &runtime.RawExtension{Raw: shared.MarshalOrPanic(shared.Data2)},
				},
			},
		}
		err := rc.Create(ctx, &resource)
		require.NoError(t, err)

		// Start an operation to "delete" resource 1
		go func() {
			err = client.Delete(ctx, shared.Resource1ID.String())
			errChan <- err
		}()

		// Wait until the client is "ready" to perform a delete. Now we'll cause the conflict by the Kubernetes object
		// out of back from the call to Delete().
		<-readyChan

		resource.Entries[1].Data = &runtime.RawExtension{Raw: shared.MarshalOrPanic(shared.Data1)}
		err = rc.Update(ctx, &resource)
		require.NoError(t, err)

		// Now we've created the object, so we can let the "delete" proceed and find out if it was successful.
		waitChan <- struct{}{}

		// NOTE: we need to cycle readyChan and waitChan again because of the retry logic.
		<-readyChan
		waitChan <- struct{}{}

		err = <-errChan
		require.NoError(t, err, "concurrent delete of resource1 failed")

		// Now let's look at the kubernetes object to make sure it wasn't corrupted.
		resourceName := resourceName(shared.Resource1ID)

		err = rc.Get(ctx, runtimeclient.ObjectKey{Namespace: ns, Name: resourceName}, &resource)
		require.NoError(t, err)

		expectedLabels := map[string]string{
			"ucp.dev/kind":                 "resource",
			"ucp.dev/resource-type":        "system.resources_resourcetype2",
			"ucp.dev/scope-radius":         "local",
			"ucp.dev/scope-resourcegroups": "group2",
		}
		require.Equal(t, expectedLabels, resource.Labels)

		expectedEntries := []ucpv1alpha1.ResourceEntry{
			{
				ID:   shared.Resource2ID.String(),
				ETag: etag.New(shared.MarshalOrPanic(shared.Data1)),
				Data: &runtime.RawExtension{Raw: shared.MarshalOrPanic(shared.Data1)},
			},
		}
		require.Equal(t, expectedEntries, resource.Entries)
	})

	t.Run("delete_with_delete_conflict", func(t *testing.T) {
		clear(t)

		// Setup to control the client precisely.
		readyChan := make(chan struct{})
		waitChan := make(chan struct{})

		errChan := make(chan error)

		client := NewAPIServerClient(rc, ns)
		client.readyChan = readyChan
		client.waitChan = waitChan

		// In this test we're going to simulate a conflict caused by concurrent delete of a resource.
		//
		// We'll also pretend that we've encountered a hash collision to make this possible.

		// First we create the resource
		resource := ucpv1alpha1.Resource{
			Name:      resourceName(shared.Resource1ID),
			Namespace: ns,
			Entries: []ucpv1alpha1.ResourceEntry{
				{
					ID:   shared.Resource1ID.String(),
					Data: &runtime.RawExtension{Raw: shared.MarshalOrPanic(shared.Data1)},
				},
				{
					ID:   shared.Resource2ID.String(),
					Data: &runtime.RawExtension{Raw: shared.MarshalOrPanic(shared.Data2)},
				},
			},
		}
		err := rc.Create(ctx, &resource)
		require.NoError(t, err)

		// Start an operation to "delete" resource 1
		go func() {
			err = client.Delete(ctx, shared.Resource1ID.String())
			errChan <- err
		}()

		// Wait until the client is "ready" to perform a delete. Now we'll cause the conflict by the Kubernetes object
		// out of back from the call to Delete().
		<-readyChan

		resource.Entries = resource.Entries[:1]
		err = rc.Update(ctx, &resource)
		require.NoError(t, err)

		// Now we've updated the object, so we can let the "delete" proceed and find out if it was successful.
		waitChan <- struct{}{}

		// NOTE: we need to cycle readyChan and waitChan again because of the retry logic.
		<-readyChan
		waitChan <- struct{}{}

		err = <-errChan
		require.NoError(t, err, "concurrent delete of resource1 failed")

		// Now let's look at the kubernetes object to make sure it was deleted.
		resourceName := resourceName(shared.Resource1ID)

		err = rc.Get(ctx, runtimeclient.ObjectKey{Namespace: ns, Name: resourceName}, &resource)
		require.True(t, apierrors.IsNotFound(err))
	})

	// The sweep tests read one Kubernetes object per page, so every legacy copy and its current copy are on different
	// pages, in both name orders.
	sweepQuery := database.Query{RootScope: "/planes/radius/local/resourceGroups/sweep", ResourceType: "Applications.Test/things"}
	seedSweep := func(t *testing.T) sweepIDs {
		clear(t)
		ids := newSweepIDs(t)
		for _, id := range []resources.ID{ids.legacyFirst, ids.currentFirst, ids.plain[0], ids.plain[1]} {
			require.NoError(t, rc.Create(ctx, fallbackTestResource(t, ns, resourceName(id), "current", []resources.ID{id})))
		}
		for _, id := range []resources.ID{ids.legacyFirst, ids.currentFirst, ids.legacyOnly} {
			require.NoError(t, rc.Create(ctx, fallbackTestResource(t, ns, legacyResourceName(id), "legacy", []resources.ID{id})))
		}
		return ids
	}
	sweep := func(t *testing.T, client *APIServerClient, betweenPages func()) map[string]string {
		visited := map[string]string{}
		token := ""
		for {
			page, err := client.Query(ctx, sweepQuery, database.WithSweepPaging(), database.WithMaxQueryItemCount(1), database.WithPaginationToken(token))
			require.NoError(t, err)
			for _, item := range page.Items {
				require.NotContains(t, visited, item.ID, "a sweep must visit each entry once")
				visited[item.ID] = item.ETag
			}
			if page.PaginationToken == "" {
				return visited
			}
			require.NotEqual(t, token, page.PaginationToken)
			token = page.PaginationToken
			betweenPages()
		}
	}

	t.Run("sweep_paging_reads_bounded_pages_and_selects_current_copies", func(t *testing.T) {
		ids := seedSweep(t)
		recorder := &listRecorder{Client: rc}
		client := NewAPIServerClient(recorder, ns)

		visited := sweep(t, client, func() {})
		expected := map[string]string{
			ids.legacyFirst.String():  "current-etag",
			ids.currentFirst.String(): "current-etag",
			ids.legacyOnly.String():   "legacy-etag",
			ids.plain[0].String():     "current-etag",
			ids.plain[1].String():     "current-etag",
		}
		require.Equal(t, expected, visited)

		pages, lookups := recorder.split()
		require.Len(t, pages, 7, "one page per Kubernetes object")
		for i, page := range pages {
			require.Equal(t, int64(1), page.options.Limit)
			if i == 0 {
				require.Empty(t, page.options.Continue)
			} else {
				require.NotEmpty(t, page.options.Continue)
				require.Equal(t, pages[i-1].result.Continue, page.options.Continue, "each page continues the previous one")
			}
			require.Equal(t, pages[0].result.ResourceVersion, page.result.ResourceVersion, "every page reads one snapshot")
		}
		require.Empty(t, pages[len(pages)-1].result.Continue)

		// Each legacy copy is checked against its current object in the snapshot of its page.
		looked := []string{}
		for _, lookup := range lookups {
			require.Equal(t, metav1.ResourceVersionMatchExact, lookup.options.ResourceVersionMatch)
			require.Equal(t, pages[0].result.ResourceVersion, lookup.options.ResourceVersion)
			require.Zero(t, lookup.options.Limit)
			looked = append(looked, lookup.options.FieldSelector)
		}
		require.ElementsMatch(t, []string{
			"metadata.name=" + resourceName(ids.legacyFirst),
			"metadata.name=" + resourceName(ids.currentFirst),
			"metadata.name=" + resourceName(ids.legacyOnly),
		}, looked)

		// The pages select the same copies as an unpaged query, which ignores the page size.
		recorder.reset()
		all, err := client.Query(ctx, sweepQuery, database.WithMaxQueryItemCount(1))
		require.NoError(t, err)
		require.Empty(t, all.PaginationToken)
		unpaged := map[string]string{}
		for _, item := range all.Items {
			unpaged[item.ID] = item.ETag
		}
		require.Equal(t, expected, unpaged)
		pages, lookups = recorder.split()
		require.Len(t, pages, 1)
		require.Zero(t, pages[0].options.Limit)
		require.Empty(t, lookups)
	})

	t.Run("sweep_paging_keeps_the_snapshot_of_its_first_page", func(t *testing.T) {
		ids := seedSweep(t)
		client := NewAPIServerClient(rc, ns)

		// Removing the current copies after the first page, as a delete in progress would, does not make the sweep
		// visit a legacy copy in place of, or in addition to, a current copy.
		removed := false
		visited := sweep(t, client, func() {
			if removed {
				return
			}
			removed = true
			for _, id := range []resources.ID{ids.legacyFirst, ids.currentFirst} {
				err := rc.Delete(ctx, &ucpv1alpha1.Resource{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: resourceName(id)}})
				require.NoError(t, runtimeclient.IgnoreNotFound(err))
			}
		})
		require.Equal(t, "current-etag", visited[ids.legacyFirst.String()])
		require.Equal(t, "current-etag", visited[ids.currentFirst.String()])
		require.Len(t, visited, 5)
	})
}

// sweepIDs are resource IDs whose current and legacy object names sort in each order.
type sweepIDs struct {
	legacyFirst  resources.ID
	currentFirst resources.ID
	legacyOnly   resources.ID
	plain        [2]resources.ID
}

func newSweepIDs(t *testing.T) sweepIDs {
	t.Helper()
	ids := sweepIDs{}
	others := []resources.ID{}
	for i := 0; ids.legacyFirst.IsEmpty() || ids.currentFirst.IsEmpty() || len(others) < 3; i++ {
		require.Less(t, i, 1000)
		id := resources.MustParse(fmt.Sprintf("/planes/radius/local/resourceGroups/sweep/providers/Applications.Test/things/r%d", i))
		switch {
		case ids.legacyFirst.IsEmpty() && legacyResourceName(id) < resourceName(id):
			ids.legacyFirst = id
		case ids.currentFirst.IsEmpty() && resourceName(id) < legacyResourceName(id):
			ids.currentFirst = id
		case len(others) < 3:
			others = append(others, id)
		}
	}
	ids.legacyOnly, ids.plain = others[0], [2]resources.ID{others[1], others[2]}
	return ids
}

// listCall is one List call: its options and the metadata of its result.
type listCall struct {
	options metav1.ListOptions
	result  metav1.ListMeta
}

// listRecorder records the List calls of a client.
type listRecorder struct {
	runtimeclient.Client
	mu    sync.Mutex
	calls []listCall
}

func (r *listRecorder) List(ctx context.Context, list runtimeclient.ObjectList, opts ...runtimeclient.ListOption) error {
	err := r.Client.List(ctx, list, opts...)
	call := listCall{options: *(&runtimeclient.ListOptions{}).ApplyOptions(opts).AsListOptions()}
	if err == nil {
		call.result = list.(*ucpv1alpha1.ResourceList).ListMeta
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, call)
	return err
}

func (r *listRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = nil
}

// split returns the list calls that read pages and those that look up an object by name.
func (r *listRecorder) split() (pages []listCall, lookups []listCall) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, call := range r.calls {
		if call.options.FieldSelector != "" {
			lookups = append(lookups, call)
		} else {
			pages = append(pages, call)
		}
	}
	return pages, lookups
}

// requireTombstone requires that the current object of id holds no entry for id and its tombstone.
func requireTombstone(t *testing.T, ctx context.Context, rc runtimeclient.Client, ns string, id resources.ID) {
	t.Helper()
	current := &ucpv1alpha1.Resource{}
	require.NoError(t, rc.Get(ctx, runtimeclient.ObjectKey{Namespace: ns, Name: resourceName(id)}, current))
	require.Nil(t, findIndex(current, id))
	records, err := migrationRecords(current)
	require.NoError(t, err)
	require.Equal(t, migrationRecord{State: recordDeleted}, records[strings.ToLower(id.String())])
}

func Test_AssignLabels_Resource_NoConflicts(t *testing.T) {
	resource := ucpv1alpha1.Resource{
		Entries: []ucpv1alpha1.ResourceEntry{
			{
				ID: "/planes/radius/local/resourceGroups/cool-group/providers/Applications.Core/applications/cool-app",
			},
		},
	}

	expected := labels.Set{
		"ucp.dev/kind":                 "resource",
		"ucp.dev/resource-type":        "applications.core_applications",
		"ucp.dev/scope-radius":         "local",
		"ucp.dev/scope-resourcegroups": "cool-group",
	}

	labels := assignLabels(&resource)
	require.Equal(t, expected, labels)
}

func Test_AssignLabels_Scope_NoConflicts(t *testing.T) {
	resource := ucpv1alpha1.Resource{
		Entries: []ucpv1alpha1.ResourceEntry{
			{
				ID: "/planes/radius/local/resourceGroups/cool-group",
			},
		},
	}

	expected := labels.Set{
		"ucp.dev/kind":          "scope",
		"ucp.dev/resource-type": "resourcegroups",
		"ucp.dev/scope-radius":  "local",
	}

	labels := assignLabels(&resource)
	require.Equal(t, expected, labels)
}

func Test_AssignLabels_PartialConflict(t *testing.T) {
	resource := ucpv1alpha1.Resource{
		Entries: []ucpv1alpha1.ResourceEntry{
			{
				ID: "/planes/radius/local/resourceGroups/cool-group/providers/Applications.Core/applications/cool-app",
			},
			{
				ID: "/planes/radius/local/resourceGroups/cool-group/providers/Applications.Core/containers/backend",
			},
		},
	}

	expected := labels.Set{
		"ucp.dev/kind":                 "resource",
		"ucp.dev/resource-type":        "m_u_l_t_i_p_l_e",
		"ucp.dev/scope-radius":         "local",
		"ucp.dev/scope-resourcegroups": "cool-group",
	}

	labels := assignLabels(&resource)
	require.Equal(t, expected, labels)
}

func Test_AssignLabels_AllConflict(t *testing.T) {
	resource := ucpv1alpha1.Resource{
		Entries: []ucpv1alpha1.ResourceEntry{
			{
				ID: "/planes/radius/local/resourceGroups/cool-group/providers/Applications.Core/applications/cool-app",
			},
			{
				ID: "/planes/azure/azurecloud/subscriptions/my-sub/resourceGroups/azure-group/providers/Applications.Core/containers/backend",
			},
		},
	}

	expected := labels.Set{
		"ucp.dev/kind":                 "resource",
		"ucp.dev/resource-type":        "m_u_l_t_i_p_l_e",
		"ucp.dev/scope-azure":          "azurecloud",
		"ucp.dev/scope-radius":         "local",
		"ucp.dev/scope-resourcegroups": "m_u_l_t_i_p_l_e",
		"ucp.dev/scope-subscriptions":  "my-sub",
	}

	set := assignLabels(&resource)
	require.Equal(t, expected, set)
}

func Test_CreateLabelSelector_UCPID(t *testing.T) {
	query := database.Query{
		RootScope:    "/planes/radius/local/resourceGroups/cool-group",
		ResourceType: "Applications.Core/containers",
	}

	selector, err := createLabelSelector(query)
	require.NoError(t, err)

	resource := ucpv1alpha1.Resource{
		Entries: []ucpv1alpha1.ResourceEntry{
			{
				// Wrong resource type
				ID: "/planes/radius/local/resourceGroups/cool-group/providers/Applications.Core/applications/cool-app",
			},
		},
	}
	set := assignLabels(&resource)
	require.False(t, selector.Matches(set))

	resource = ucpv1alpha1.Resource{
		Entries: []ucpv1alpha1.ResourceEntry{
			{
				// Different scope
				ID: "/planes/radius/local/resourceGroups/another-group/providers/Applications.Core/containers/backend",
			},
		},
	}
	set = assignLabels(&resource)
	require.False(t, selector.Matches(set))

	resource = ucpv1alpha1.Resource{
		Entries: []ucpv1alpha1.ResourceEntry{
			{
				// Match!
				ID: "/planes/radius/local/resourceGroups/cool-group/providers/Applications.Core/containers/backend",
			},
		},
	}
	set = assignLabels(&resource)
	require.True(t, selector.Matches(set))
}

func Test_CreateLabelSelector_ResourceQuery(t *testing.T) {
	query := database.Query{
		RootScope:    "/planes/radius/local/resourceGroups/cool-group",
		ResourceType: "Applications.Core/containers",
	}

	selector, err := createLabelSelector(query)
	require.NoError(t, err)

	resource := ucpv1alpha1.Resource{
		Entries: []ucpv1alpha1.ResourceEntry{
			{
				// Wrong resource type
				ID: "/planes/radius/local/resourceGroups/cool-group/providers/Applications.Core/applications/cool-app",
			},
		},
	}
	set := assignLabels(&resource)
	require.False(t, selector.Matches(set))

	resource = ucpv1alpha1.Resource{
		Entries: []ucpv1alpha1.ResourceEntry{
			{
				// Different scope
				ID: "/planes/radius/local/resourceGroups/another-group/providers/Applications.Core/containers/backend",
			},
		},
	}
	set = assignLabels(&resource)
	require.False(t, selector.Matches(set))

	resource = ucpv1alpha1.Resource{
		Entries: []ucpv1alpha1.ResourceEntry{
			{
				// Match!
				ID: "/planes/radius/local/resourceGroups/cool-group/providers/Applications.Core/containers/backend",
			},
		},
	}
	set = assignLabels(&resource)
	require.True(t, selector.Matches(set))
}

func Test_CreateLabelSelector_ScopeQuery(t *testing.T) {
	query := database.Query{
		RootScope:    "/planes/radius/local",
		ResourceType: "resourceGroups",
		IsScopeQuery: true,
	}

	selector, err := createLabelSelector(query)
	require.NoError(t, err)

	resource := ucpv1alpha1.Resource{
		Entries: []ucpv1alpha1.ResourceEntry{
			{
				// Wrong resource type
				ID: "/planes/radius/local/subscriptions/cool-subscription",
			},
		},
	}
	set := assignLabels(&resource)
	require.False(t, selector.Matches(set))

	resource = ucpv1alpha1.Resource{
		Entries: []ucpv1alpha1.ResourceEntry{
			{
				// Different scope
				ID: "/planes/radius/local/resourceGroups/another-group/anotherScope/cool-name",
			},
		},
	}
	set = assignLabels(&resource)
	require.False(t, selector.Matches(set))

	resource = ucpv1alpha1.Resource{
		Entries: []ucpv1alpha1.ResourceEntry{
			{
				// Match!
				ID: "/planes/radius/local/resourceGroups/cool-group",
			},
		},
	}
	set = assignLabels(&resource)
	require.True(t, selector.Matches(set))
}

// requireEntries compares entries exactly. An expected entry without an ETag was
// written by the store, so its ETag must be a nonempty storage version.
func requireEntries(t *testing.T, expected []ucpv1alpha1.ResourceEntry, actual []ucpv1alpha1.ResourceEntry) {
	t.Helper()
	require.Len(t, actual, len(expected))
	actual = slices.Clone(actual)
	for i := range expected {
		if expected[i].ETag == "" {
			require.Regexp(t, `^32-[0-9a-f]{64}$`, actual[i].ETag)
			actual[i].ETag = ""
		}
	}
	require.Equal(t, expected, actual)
}
