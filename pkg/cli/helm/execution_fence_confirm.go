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

package helm

import (
	"context"
	"errors"
	"fmt"
	"time"

	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	clikubernetes "github.com/radius-project/radius/pkg/cli/kubernetes"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/apiserverstore"
	ucpv1alpha1 "github.com/radius-project/radius/pkg/components/database/apiserverstore/api/ucp.dev/v1alpha1"
)

const (
	// ucpDeploymentName is the name of the UCP Deployment in the Radius chart.
	ucpDeploymentName = "ucp"

	// ucpStoreNamespace is the namespace of the apiserver store that the Radius chart configures for UCP.
	ucpStoreNamespace = "radius-system"

	// deploymentRevisionAnnotation is the annotation in which the Deployment controller records the revision of a
	// Deployment and of each of its ReplicaSets.
	deploymentRevisionAnnotation = "deployment.kubernetes.io/revision"

	defaultFenceConfirmTimeout = 5 * time.Minute
	defaultFenceConfirmPoll    = 2 * time.Second
)

// executionModeFenceReader reads the UCP execution mode fence. It returns nil when no fence is stored.
type executionModeFenceReader func(ctx context.Context, kubeContext string) (*execution.ModeFence, error)

// readExecutionModeFence reads the fence from the apiserver store that the Radius chart configures for UCP.
func readExecutionModeFence(ctx context.Context, kubeContext string) (*execution.ModeFence, error) {
	scheme := runtime.NewScheme()
	if err := ucpv1alpha1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	rc, err := clikubernetes.NewRuntimeClient(kubeContext, scheme)
	if err != nil {
		return nil, fmt.Errorf("failed to create Kubernetes client: %w", err)
	}
	fence, _, err := execution.ReadModeFence(ctx, apiserverstore.NewAPIServerClient(rc, ucpStoreNamespace))
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return fence, nil
}

// confirmExecutionModeFence supplies ucp.executionModeFence.confirmNonEnforceStopped when rel puts UCP in enforce
// mode and a UCP that served in off or dry run mode left the non-enforce latch. It confirms only after the UCP
// rollout finished and no pod of an older UCP ReplicaSet remains, so no off or dry run UCP still serves. A value the
// user set in this invocation, in explicit, wins. reapply applies the release again with the token added to the
// values of this invocation. The token is never logged.
//
// Confirming trusts that work UCP dispatched before the old pods stopped, and writes to the store by the resource
// providers, also stopped. That is the same judgment an operator makes when confirming by hand.
func (i *Impl) confirmExecutionModeFence(ctx context.Context, kubeContext, namespace string, rel *releasev1.Release, explicit map[string]any, reapply func(ctx context.Context, values map[string]any) error) error {
	if rel == nil || rel.Chart == nil {
		return nil
	}
	if value, _ := nestedValue(explicit, "ucp", "executionModeFence", "confirmNonEnforceStopped").(string); value != "" {
		return nil
	}
	effective := resolveEffectiveChartValues(rel.Chart.Values, nil, rel.Config)
	mode, err := resolveAuthzMode(rel.Chart.Values, nil, rel.Config)
	if err != nil {
		return err
	}
	if mode != authz.ModeEnforce {
		return nil
	}
	if isTrue(nestedValue(effective, "database", "enabled")) {
		i.logInfo("UCP stores its data in PostgreSQL, so rad cannot confirm the execution mode fence. If deployments fail with ExecutionModeFenced, set ucp.executionModeFence.confirmNonEnforceStopped as described in the Radius chart README")
		return nil
	}

	kubeClient, err := i.ucpAPIServerTrustKubeClient(kubeContext)
	if err != nil {
		return err
	}
	timeout, poll := i.fenceConfirmTimeout, i.fenceConfirmPoll
	if timeout <= 0 {
		timeout = defaultFenceConfirmTimeout
	}
	if poll <= 0 {
		poll = defaultFenceConfirmPoll
	}
	if err := waitForUCPRollout(ctx, kubeClient, namespace, timeout, poll); err != nil {
		return fmt.Errorf("failed to confirm that no UCP serves in off or dry run mode: %w. If deployments fail with ExecutionModeFenced, set ucp.executionModeFence.confirmNonEnforceStopped as described in the Radius chart README", err)
	}

	readFence := i.readExecutionModeFence
	if readFence == nil {
		readFence = readExecutionModeFence
	}
	fence, err := readFence(ctx, kubeContext)
	if err != nil {
		return fmt.Errorf("failed to read the UCP execution mode fence: %w", err)
	}
	if fence == nil || fence.Mode != execution.FenceNonEnforce || fence.NonEnforceToken == "" {
		return nil
	}
	if current, _ := nestedValue(effective, "ucp", "executionModeFence", "confirmNonEnforceStopped").(string); current == fence.NonEnforceToken {
		return nil
	}

	i.logInfo("No UCP serves in off or dry run mode anymore. Confirming the execution mode fence so UCP can enforce...")
	values := copyValues(explicit)
	if values == nil {
		values = map[string]any{}
	}
	setNestedValue(values, fence.NonEnforceToken, "ucp", "executionModeFence", "confirmNonEnforceStopped")
	if err := reapply(ctx, values); err != nil {
		return fmt.Errorf("failed to confirm the UCP execution mode fence: %w", err)
	}
	return nil
}

func setNestedValue(values map[string]any, value any, path ...string) {
	table := values
	for _, key := range path[:len(path)-1] {
		next, ok := table[key].(map[string]any)
		if !ok {
			next = map[string]any{}
			table[key] = next
		}
		table = next
	}
	table[path[len(path)-1]] = value
}

// waitForUCPRollout waits until the UCP Deployment finished rolling out and every UCP pod, including a terminating
// one, belongs to its current ReplicaSet.
func waitForUCPRollout(ctx context.Context, client kubernetes.Interface, namespace string, timeout, poll time.Duration) error {
	var reason string
	err := wait.PollUntilContextTimeout(ctx, poll, timeout, true, func(ctx context.Context) (bool, error) {
		var err error
		reason, err = ucpRolloutPending(ctx, client, namespace)
		if err != nil {
			return false, err
		}
		return reason == "", nil
	})
	if err != nil && reason != "" {
		return fmt.Errorf("%s: %w", reason, err)
	}
	return err
}

// ucpRolloutPending returns why the UCP rollout is not finished, or "" when it is.
func ucpRolloutPending(ctx context.Context, client kubernetes.Interface, namespace string) (string, error) {
	deployment, err := client.AppsV1().Deployments(namespace).Get(ctx, ucpDeploymentName, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	replicas := int32(1)
	if deployment.Spec.Replicas != nil {
		replicas = *deployment.Spec.Replicas
	}
	status := deployment.Status
	if status.ObservedGeneration < deployment.Generation || status.UpdatedReplicas != replicas || status.ReadyReplicas < replicas || status.Replicas != replicas {
		return "the UCP Deployment is still rolling out", nil
	}

	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil {
		return "", err
	}
	replicaSets, err := client.AppsV1().ReplicaSets(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return "", err
	}
	current := currentReplicaSet(deployment, replicaSets.Items)
	if current == nil {
		return "the current UCP ReplicaSet was not found", nil
	}
	pods, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return "", err
	}
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp != nil {
			return fmt.Sprintf("UCP pod %s is terminating", pod.Name), nil
		}
		owner := metav1.GetControllerOf(&pod)
		if owner == nil || owner.UID != current.UID {
			return fmt.Sprintf("UCP pod %s belongs to an earlier rollout", pod.Name), nil
		}
	}
	return "", nil
}

func currentReplicaSet(deployment *appsv1.Deployment, replicaSets []appsv1.ReplicaSet) *appsv1.ReplicaSet {
	revision := deployment.Annotations[deploymentRevisionAnnotation]
	if revision == "" {
		return nil
	}
	for idx := range replicaSets {
		rs := &replicaSets[idx]
		owner := metav1.GetControllerOf(rs)
		if owner == nil || owner.UID != deployment.UID {
			continue
		}
		if rs.Annotations[deploymentRevisionAnnotation] == revision {
			return rs
		}
	}
	return nil
}
