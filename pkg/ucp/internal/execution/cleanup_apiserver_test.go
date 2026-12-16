//go:build !windows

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
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/apiserverstore"
	"github.com/radius-project/radius/test/ucp/kubeenv"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// page is one List call: its page size and continue token, and the continue token of its result.
type page struct {
	limit         int64
	continueToken string
	next          string
}

// pageRecorder records the List calls of a client by label selector.
type pageRecorder struct {
	runtimeclient.Client
	mu    sync.Mutex
	pages map[string][]page
}

func (r *pageRecorder) List(ctx context.Context, list runtimeclient.ObjectList, opts ...runtimeclient.ListOption) error {
	err := r.Client.List(ctx, list, opts...)
	options := (&runtimeclient.ListOptions{}).ApplyOptions(opts).AsListOptions()
	next := ""
	if meta, ok := list.(metav1.ListInterface); ok && err == nil {
		next = meta.GetContinue()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pages[options.LabelSelector] = append(r.pages[options.LabelSelector], page{limit: options.Limit, continueToken: options.Continue, next: next})
	return err
}

// replayClient expires the continue token of the operation inventory's second pass, the retention sweep, once. The replacement token restarts the
// list, as when an expired sweep continues in a newer snapshot that returns entries it already read, for example an
// entry that migration moved from its legacy name to a later current name without changing its ETag.
type replayClient struct {
	runtimeclient.Client
	mu        sync.Mutex
	armed     bool
	continues int
	expired   bool
	restarts  int
}

const restartToken = "restart"

func (c *replayClient) List(ctx context.Context, list runtimeclient.ObjectList, opts ...runtimeclient.ListOption) error {
	options := (&runtimeclient.ListOptions{}).ApplyOptions(opts)
	c.mu.Lock()
	operations := strings.Contains(options.LabelSelector.String(), "executionoperations")
	if c.armed && operations && options.Continue != "" && options.Continue != restartToken {
		c.continues++
	}
	// The first pass over operations recovers cascades; the second deletes them.
	expire := operations && c.continues == 2 && !c.expired
	if expire {
		c.expired = true
	}
	restart := options.Continue == restartToken
	if restart {
		c.restarts++
		options.Continue = ""
	}
	c.mu.Unlock()
	if restart {
		// The replacement token reads a newer snapshot than the expired one.
		marker := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{GenerateName: "snapshot-", Namespace: options.Namespace}}
		if err := c.Client.Create(ctx, marker); err != nil {
			return err
		}
	}
	if expire {
		err := apierrors.NewResourceExpired("the provided continue parameter is too old")
		err.ErrStatus.ListMeta.Continue = restartToken
		return err
	}
	return c.Client.List(ctx, list, options)
}

func TestCleanupAPIServerToleratesReplayedEntries(t *testing.T) {
	if testing.Short() {
		t.Skip("real Kubernetes API server integration; omit -short to run")
	}
	kube, env, err := kubeenv.StartEnvironment([]string{filepath.Join("..", "..", "..", "..", "deploy", "Chart", "crds", "ucpd")})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	const namespace = "execution-cleanup-replay"
	require.NoError(t, kubeenv.EnsureNamespace(t.Context(), kube, namespace))

	replay := &replayClient{Client: kube}
	db := apiserverstore.NewAPIServerClient(replay, namespace)
	now := time.Now().UTC()
	s := NewStore(db, func() time.Time { return now })
	const count = 101
	for range count {
		r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
		require.NoError(t, err)
		_, _, err = s.CreateOperation(t.Context(), r.ID, etag, operation())
		require.NoError(t, err)
		_, err = s.EndRecord(t.Context(), r.ID, etag, model.RecordClosed)
		require.NoError(t, err)
	}
	now = now.Add(Retention)

	// The replayed first page queues the same operations twice; each is deleted once and the pass finishes.
	replay.armed = true
	require.NoError(t, s.Cleanup(t.Context()))
	require.True(t, replay.expired)
	require.Equal(t, 1, replay.restarts)
	for _, kind := range []string{model.OperationType, model.RecordType} {
		left, err := db.Query(t.Context(), database.Query{RootScope: model.RootScope, ResourceType: kind})
		require.NoError(t, err)
		require.Empty(t, left.Items, kind)
	}
}

func TestCleanupAPIServerReadsBoundedPages(t *testing.T) {
	if testing.Short() {
		t.Skip("real Kubernetes API server integration; omit -short to run")
	}
	kube, env, err := kubeenv.StartEnvironment([]string{filepath.Join("..", "..", "..", "..", "deploy", "Chart", "crds", "ucpd")})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	const namespace = "execution-cleanup"
	require.NoError(t, kubeenv.EnsureNamespace(t.Context(), kube, namespace))

	recorder := &pageRecorder{Client: kube, pages: map[string][]page{}}
	db := apiserverstore.NewAPIServerClient(recorder, namespace)
	now := time.Now().UTC()
	s := NewStore(db, func() time.Time { return now })

	// One more record and operation than a cleanup page holds.
	const count = 101
	for range count {
		r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
		require.NoError(t, err)
		_, _, err = s.CreateOperation(t.Context(), r.ID, etag, operation())
		require.NoError(t, err)
		_, err = s.EndRecord(t.Context(), r.ID, etag, model.RecordClosed)
		require.NoError(t, err)
	}
	now = now.Add(Retention)

	recorder.pages = map[string][]page{}
	require.NoError(t, s.Cleanup(t.Context()))

	// Every pass reads pages of at most 100 objects, each continuing the previous one until the last. The 101
	// records and operations take more than one page.
	multiPage := map[string]bool{}
	for selector, pages := range recorder.pages {
		for i, p := range pages {
			require.Equal(t, int64(100), p.limit, selector)
			if i > 0 && pages[i-1].next != "" {
				require.Equal(t, pages[i-1].next, p.continueToken, selector)
				multiPage[selector] = true
			} else {
				require.Empty(t, p.continueToken, selector)
			}
		}
		require.Empty(t, pages[len(pages)-1].next, selector)
	}
	for _, kind := range []string{model.OperationType, model.RecordType} {
		found := false
		for selector := range multiPage {
			found = found || strings.Contains(selector, strings.ToLower(strings.ReplaceAll(kind, "/", "_")))
		}
		require.True(t, found, kind)
	}

	for _, kind := range []string{model.OperationType, model.RecordType} {
		left, err := db.Query(t.Context(), database.Query{RootScope: model.RootScope, ResourceType: kind})
		require.NoError(t, err)
		require.Empty(t, left.Items, kind)
	}
}
