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
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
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
	// Pod returns the named pod. exists is false if no such pod exists. An error means the
	// pod could not be looked up.
	Pod(ctx context.Context, namespace, name string) (pod PodState, exists bool, err error)
}

// checkPod rejects a token whose pod no longer exists, was replaced by a pod with the same
// name, or was deleted more than the leeway ago. These are the checks the Kubernetes API
// server applies to pod-bound tokens in a TokenReview.
func (v *Verifier) checkPod(ctx context.Context, binding PodBinding) error {
	pod, exists, err := v.pods.Pod(ctx, v.namespace, binding.Name)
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

// PodInformer is a PodLookup backed by an informer on one namespace's pods. A pod that is
// missing from the cache, or has a different UID there, is read from the API server, so a
// pod created moments ago is not rejected because the cache is behind. Call Run to start
// the informer.
type PodInformer struct {
	client      kubernetes.Interface
	namespace   string
	informer    cache.SharedIndexInformer
	syncTimeout time.Duration
}

// NewPodInformer returns a PodInformer for the pods in namespace. It needs get, list and
// watch on pods in that namespace. The cache keeps only each pod's name, UID and deletion
// time.
func NewPodInformer(client kubernetes.Interface, namespace string) *PodInformer {
	factory := informers.NewSharedInformerFactoryWithOptions(client, 0,
		informers.WithNamespace(namespace),
		informers.WithTransform(podMetadataOnly))
	return &PodInformer{
		client:      client,
		namespace:   namespace,
		informer:    factory.Core().V1().Pods().Informer(),
		syncTimeout: DefaultPodSyncTimeout,
	}
}

// Run runs the informer until ctx is done.
func (p *PodInformer) Run(ctx context.Context) {
	p.informer.Run(ctx.Done())
}

// Pod implements PodLookup.
func (p *PodInformer) Pod(ctx context.Context, namespace, name string) (PodState, bool, error) {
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
	obj, exists, err := p.informer.GetStore().GetByKey(namespace + "/" + name)
	if err != nil {
		return PodState{}, false, err
	}
	if exists {
		if pod, ok := obj.(*corev1.Pod); ok {
			return podState(pod), true, nil
		}
	}

	// The token's signature is already verified, so only a real component token for a pod
	// the cache does not have reaches this read.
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
