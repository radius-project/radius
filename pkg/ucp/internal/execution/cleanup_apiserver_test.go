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
	"sync"
	"testing"
	"time"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/apiserverstore"
	"github.com/radius-project/radius/test/ucp/kubeenv"
	"github.com/stretchr/testify/require"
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

	// Each kind is read in two pages of at most 100 objects, the second continuing the first.
	require.Len(t, recorder.pages, 2)
	for selector, pages := range recorder.pages {
		require.Len(t, pages, 2, selector)
		require.Equal(t, page{limit: 100, next: pages[0].next}, pages[0], selector)
		require.NotEmpty(t, pages[0].next, selector)
		require.Equal(t, page{limit: 100, continueToken: pages[0].next}, pages[1], selector)
	}

	for _, kind := range []string{model.OperationType, model.RecordType} {
		left, err := db.Query(t.Context(), database.Query{RootScope: model.RootScope, ResourceType: kind})
		require.NoError(t, err)
		require.Empty(t, left.Items, kind)
	}
}
