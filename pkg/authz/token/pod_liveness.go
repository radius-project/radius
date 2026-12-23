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

package token

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
)

// DefaultPodSyncTimeout is how long a pod lookup waits for the pod cache's first sync.
const DefaultPodSyncTimeout = 10 * time.Second

// PodState is the part of a pod that token verification needs.
type PodState struct {
	// UID is the pod's UID.
	UID string

	// DeletionTime is when the pod was marked for deletion, or zero.
	DeletionTime time.Time
}

// PodLookup looks up the pod a token is bound to.
type PodLookup interface {
	// Pod returns the named pod. uid is the UID the token is bound to; a cached lookup
	// confirms a different UID with the API server before returning it. exists is false if
	// no such pod exists. An error means the pod could not be looked up.
	Pod(ctx context.Context, namespace, name, uid string) (pod PodState, exists bool, err error)
}

// checkPod rejects a token whose pod no longer exists, was replaced by a pod with the same
// name, or was deleted more than the leeway ago. These are the checks the Kubernetes API
// server applies to pod-bound tokens in a TokenReview.
func (v *Verifier) checkPod(ctx context.Context, binding PodBinding) error {
	pod, exists, err := v.pods.Pod(ctx, v.namespace, binding.Name, binding.UID)
	if err != nil {
		return unavailable("the token's pod could not be looked up", err)
	}
	if !exists {
		return invalid("the token's pod no longer exists", nil)
	}
	if pod.UID != binding.UID {
		return invalid("the token's pod has been replaced", nil)
	}
	if !pod.DeletionTime.IsZero() && pod.DeletionTime.Before(v.now().Add(-v.leeway)) {
		return invalid("the token's pod has been deleted", nil)
	}
	return nil
}

// PodInformer is a PodLookup backed by an informer on one namespace's pods. The cache only
// confirms a pod with the expected UID while its watch is healthy. A pod that is missing
// from the cache or has a different UID there is read from the API server, so a pod created
// moments ago is not rejected because the cache is behind. After a watch error the cache is
// stale until the informer lists or watches again, and every lookup reads from the API
// server, so a broken watch cannot keep a deleted pod's tokens valid. Call Run to start the
// informer.
type PodInformer struct {
	client      kubernetes.Interface
	namespace   string
	informer    cache.SharedIndexInformer
	syncTimeout time.Duration

	// stale is set by a watch error and cleared by the next successful list or watch.
	stale atomic.Bool
}

// NewPodInformer returns a PodInformer for the pods in namespace. It needs get, list and
// watch on pods in that namespace. The cache keeps only each pod's name, UID and deletion
// time.
func NewPodInformer(client kubernetes.Interface, namespace string) *PodInformer {
	p := &PodInformer{
		client:      client,
		namespace:   namespace,
		syncTimeout: DefaultPodSyncTimeout,
	}
	pods := client.CoreV1().Pods(namespace)
	lw := &cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
			list, err := pods.List(ctx, options)
			if err == nil {
				p.stale.Store(false)
			}
			return list, err
		},
		WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
			w, err := pods.Watch(ctx, options)
			if err != nil {
				p.stale.Store(true)
				return nil, err
			}
			p.stale.Store(false)
			return w, nil
		},
	}
	p.informer = cache.NewSharedIndexInformer(cache.ToListWatcherWithWatchListSemantics(lw, client), &corev1.Pod{}, 0, cache.Indexers{})
	// Neither call fails before the informer starts.
	_ = p.informer.SetTransform(podMetadataOnly)
	_ = p.informer.SetWatchErrorHandlerWithContext(func(ctx context.Context, r *cache.Reflector, err error) {
		p.stale.Store(true)
		cache.DefaultWatchErrorHandler(ctx, r, err)
	})
	return p
}

// Run runs the informer until ctx is done.
func (p *PodInformer) Run(ctx context.Context) {
	p.informer.RunWithContext(ctx)
}

// Pod implements PodLookup.
func (p *PodInformer) Pod(ctx context.Context, namespace, name, uid string) (PodState, bool, error) {
	if namespace != p.namespace {
		return PodState{}, false, errors.New("pod is not in the watched namespace")
	}
	if !p.informer.HasSynced() {
		syncCtx, cancel := context.WithTimeout(ctx, p.syncTimeout)
		defer cancel()
		if !cache.WaitForCacheSync(syncCtx.Done(), p.informer.HasSynced) {
			return PodState{}, false, errors.New("the pod cache has not synced")
		}
	}
	if !p.stale.Load() {
		obj, exists, err := p.informer.GetStore().GetByKey(namespace + "/" + name)
		if err != nil {
			return PodState{}, false, err
		}
		if pod, ok := obj.(*corev1.Pod); exists && ok && string(pod.UID) == uid {
			return podState(pod), true, nil
		}
	}

	// The token's signature is already verified, so only a real component token reaches
	// this read: one whose pod the cache lacks or has with another UID, or any token while
	// the cache is stale.
	pod, err := p.client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return PodState{}, false, nil
	}
	if err != nil {
		return PodState{}, false, err
	}
	return podState(pod), true, nil
}

func podState(pod *corev1.Pod) PodState {
	state := PodState{UID: string(pod.UID)}
	if pod.DeletionTimestamp != nil {
		state.DeletionTime = pod.DeletionTimestamp.Time
	}
	return state
}

// podMetadataOnly drops everything from a cached pod except what PodState needs.
func podMetadataOnly(obj any) (any, error) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return obj, nil
	}
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:              pod.Name,
		Namespace:         pod.Namespace,
		UID:               pod.UID,
		ResourceVersion:   pod.ResourceVersion,
		DeletionTimestamp: pod.DeletionTimestamp,
	}}, nil
}
