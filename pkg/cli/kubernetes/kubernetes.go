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

package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	contourv1 "github.com/projectcontour/contour/apis/projectcontour/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apiextensionsclientv1 "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/typed/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8s_runtime "k8s.io/apimachinery/pkg/runtime"
	schema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/dynamic"
	k8s "k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/radius-project/radius/pkg/cli/output"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	radiuskubernetes "github.com/radius-project/radius/pkg/kubernetes"
	"github.com/radius-project/radius/pkg/kubeutil"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	// Import kubernetes auth plugins
	_ "k8s.io/client-go/plugin/pkg/client/auth"
)

var (
	Scheme = k8s_runtime.NewScheme()
)

const radiusSystemNamespace = "radius-system"

func init() {
	// Adds all types to the client.Client scheme
	// Any time we add a new type to to radius,
	// we need to add it here.
	// TODO centralize these calls.
	_ = apiextv1.AddToScheme(Scheme)
	_ = clientgoscheme.AddToScheme(Scheme)
	_ = contourv1.AddToScheme(Scheme)
	_ = radappiov1alpha3.AddToScheme(Scheme)
	_ = sourcev1.AddToScheme(Scheme)
	_ = apiextensionsv1.AddToScheme(Scheme)
}

// NewDynamicClient creates a new dynamic client by context name, otherwise returns an error.
func NewDynamicClient(context string) (dynamic.Interface, error) {
	merged, err := NewCLIClientConfig(context)
	if err != nil {
		return nil, err
	}

	client, err := dynamic.NewForConfig(merged)
	if err != nil {
		return nil, err
	}

	return client, err
}

// NewClientset creates a new Kubernetes client and rest client config by context name.
func NewClientset(context string) (*k8s.Clientset, *rest.Config, error) {
	merged, err := NewCLIClientConfig(context)
	if err != nil {
		return nil, nil, err
	}

	client, err := k8s.NewForConfig(merged)
	if err != nil {
		return nil, nil, err
	}

	return client, merged, err
}

// NewRuntimeClient creates a kubernetes client using a given context and scheme.
func NewRuntimeClient(context string, scheme *k8s_runtime.Scheme) (client.WithWatch, error) {
	merged, err := NewCLIClientConfig(context)
	if err != nil {
		return nil, err
	}

	c, err := client.NewWithWatch(merged, client.Options{Scheme: scheme})
	if err != nil {
		output.LogInfo("failed to create runtime client due to error: %v", err)
		return nil, err
	}

	return c, nil
}

// EnsureNamespace creates or get Kubernetes namespace.
//

// EnsureNamespace checks if a namespace exists in a Kubernetes cluster and creates it if it doesn't, returning an error if it fails.
func EnsureNamespace(ctx context.Context, client k8s.Interface, namespace string) error {
	namespaceApply := applycorev1.Namespace(namespace)

	// Use Apply instead of Create to avoid failures on a namespace already existing.
	_, err := client.CoreV1().Namespaces().Apply(ctx, namespaceApply, metav1.ApplyOptions{FieldManager: "rad"})
	if err != nil {
		return err
	}
	return nil
}

// deleteNamespace delete the specified namespace.
func deleteNamespace(ctx context.Context, client k8s.Interface, namespace string) error {
	if err := client.CoreV1().Namespaces().
		Delete(ctx, namespace, metav1.DeleteOptions{}); err != nil {
		// Treat a missing namespace as success so repeated cleanup stays idempotent.
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	// Ensure the namespace is deleted. This will block until the namespace is no longer exist.
	return waitForNamespaceDeletion(ctx, client, namespace, "")
}

// deleteNamespaceUID deletes namespace only while its UID is uid, so it never deletes a namespace that replaced the
// one the caller checked, and waits until that namespace is gone.
func deleteNamespaceUID(ctx context.Context, client k8s.Interface, namespace string, uid types.UID) error {
	err := client.CoreV1().Namespaces().Delete(ctx, namespace, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if apierrors.IsConflict(err) {
		return &NamespaceReplacedError{Namespace: namespace, Err: err}
	}
	if err != nil {
		return err
	}
	return waitForNamespaceDeletion(ctx, client, namespace, uid)
}

// NamespaceReplacedError reports that rad kept Namespace because it no longer had the UID the user confirmed, so it is
// not the namespace the user confirmed for deletion.
type NamespaceReplacedError struct {
	Namespace string
	Err       error
}

func (e *NamespaceReplacedError) Error() string {
	return fmt.Sprintf("namespace %s was replaced after it was confirmed for deletion; rad kept it: %v", e.Namespace, e.Err)
}

func (e *NamespaceReplacedError) Unwrap() error { return e.Err }

// ReplacedNamespaces returns the namespace of each NamespaceReplacedError in the tree of err, including joined errors.
func ReplacedNamespaces(err error) []string {
	var namespaces []string
	switch e := err.(type) {
	case *NamespaceReplacedError:
		return []string{e.Namespace}
	case interface{ Unwrap() []error }:
		for _, inner := range e.Unwrap() {
			namespaces = append(namespaces, ReplacedNamespaces(inner)...)
		}
	case interface{ Unwrap() error }:
		namespaces = ReplacedNamespaces(e.Unwrap())
	}
	return namespaces
}

// waitForNamespaceDeletion waits until namespace no longer exists or, when uid is set, until the namespace with that
// UID no longer exists.
func waitForNamespaceDeletion(ctx context.Context, client k8s.Interface, namespace string, uid types.UID) error {
	err := wait.PollUntilContextCancel(ctx, 2*time.Second, true, func(ctx context.Context) (done bool, err error) {
		current, err := client.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		}
		return uid != "" && current.UID != uid, nil
	})
	if err != nil {
		return err
	}
	return nil
}

// GetContextFromConfigFileIfExists gets context name and its context from config if context exists.
//

// GetContextFromConfigFileIfExists attempts to load a Kubernetes context from a config file, and returns an error if the
// context is not found. If configFilePath is empty, it loads the kubeconfig files listed in KUBECONFIG, or
// ~/.kube/config when KUBECONFIG is not set.
func GetContextFromConfigFileIfExists(configFilePath, context string) (string, error) {
	var cfg *api.Config
	var err error
	if configFilePath == "" {
		cfg, err = loadCLIConfig()
	} else {
		cfg, err = kubeutil.LoadConfigFile(configFilePath)
	}
	if err != nil {
		return "", err
	}

	contextName := context
	if contextName == "" {
		contextName = cfg.CurrentContext
	}

	if contextName == "" {
		return "", errors.New("no kubernetes context is set")
	}

	if cfg.Contexts[contextName] == nil {
		return "", fmt.Errorf("kubernetes context '%s' could not be found", contextName)
	}

	return contextName, nil
}

//go:generate go tool mockgen -typed -destination=./mock_kubernetes.go -package=kubernetes -self_package github.com/radius-project/radius/pkg/cli/kubernetes github.com/radius-project/radius/pkg/cli/kubernetes Interface
type CleanupPlan struct {
	Namespaces []string
	// NamespaceUIDs, when set, holds the UID of each namespace in Namespaces that existed when the user confirmed the
	// plan. PerformRadiusCleanup deletes a namespace only while it has that UID and skips a namespace without one.
	NamespaceUIDs map[string]types.UID
	APIServices   []string
	CRDs          []string
}

type Interface interface {
	GetKubeContext() (*api.Config, error)
	DeleteNamespace(kubeContext string) error
	DeleteNamespaceWithName(kubeContext, namespace string) error
	DeleteCRDs(kubeContext string, crdNames []string) error
	DeleteAPIService(kubeContext, name string) error
	PerformRadiusCleanup(ctx context.Context, kubeContext string, plan CleanupPlan) error
	NamespaceUIDs(ctx context.Context, kubeContext string, namespaces []string) (map[string]types.UID, error)
	RadiusCreatedNamespaces(ctx context.Context, kubeContext string) (map[string]types.UID, error)
}

type Impl struct {
}

// Fetches the kubecontext from the system
//

// GetKubeContext loads the kubeconfig files listed in KUBECONFIG, or ~/.kube/config when KUBECONFIG is not set, and
// returns the merged Config object. It returns an error if no usable kubeconfig can be loaded.
func (i *Impl) GetKubeContext() (*api.Config, error) {
	return loadCLIConfig()
}

func (i *Impl) DeleteNamespace(kubeContext string) error {
	return i.DeleteNamespaceWithName(kubeContext, radiusSystemNamespace)
}

func (i *Impl) DeleteNamespaceWithName(kubeContext, namespace string) error {
	return deleteNamespaceWithName(context.Background(), kubeContext, namespace)
}

func deleteNamespaceWithName(ctx context.Context, kubeContext, namespace string) error {
	clientSet, _, err := NewClientset(kubeContext)
	if err != nil {
		return err
	}
	return deleteNamespace(ctx, clientSet, namespace)
}

func (i *Impl) DeleteCRDs(kubeContext string, crdNames []string) error {
	return deleteCRDs(context.Background(), kubeContext, crdNames)
}

func deleteCRDs(ctx context.Context, kubeContext string, crdNames []string) error {
	_, config, err := NewClientset(kubeContext)
	if err != nil {
		return err
	}
	client, err := apiextensionsclient.NewForConfig(config)
	if err != nil {
		return err
	}
	dynamicClient, err := dynamic.NewForConfig(config)
	if err != nil {
		return err
	}
	return deleteCRDsWith(ctx, client.ApiextensionsV1().CustomResourceDefinitions(), dynamicClient, crdNames)
}

// controllerFinalizer is the finalizer that the Radius controller adds to the custom resources of a CRD.
type controllerFinalizer struct {
	resource  schema.GroupVersionResource
	listKind  string
	finalizer string
}

// controllerFinalizers maps the CRDs whose custom resources the Radius controller finalizes to that finalizer. The
// finalizers match pkg/controller/reconciler, which this package does not import.
var controllerFinalizers = map[string]controllerFinalizer{
	"deploymenttemplates.radapp.io": {
		resource:  radappiov1alpha3.GroupVersion.WithResource("deploymenttemplates"),
		listKind:  "DeploymentTemplateList",
		finalizer: "radapp.io/deployment-template-finalizer",
	},
	"deploymentresources.radapp.io": {
		resource:  radappiov1alpha3.GroupVersion.WithResource("deploymentresources"),
		listKind:  "DeploymentResourceList",
		finalizer: "radapp.io/deployment-resource-finalizer",
	},
}

// crdDeletionPollInterval and crdDeletionTimeout bound the wait of deleteCRDsWith.
var (
	crdDeletionPollInterval = 2 * time.Second
	crdDeletionTimeout      = 5 * time.Minute
)

// deleteCRDsWith deletes the CRDs crdNames and waits until they are gone. The API server deletes the custom resources
// of a CRD, such as the Radius data in resources.ucp.dev, before it removes the CRD, so a purge that returned earlier
// could let a reinstall recreate the CRD while that data still exists and serve it again.
//
// A purge deletes the CRDs after Helm removed the Radius controller, which would otherwise remove its finalizers, so
// while it waits it removes those finalizers, and only those, from the custom resources that are being deleted.
func deleteCRDsWith(ctx context.Context, crdClient apiextensionsclientv1.CustomResourceDefinitionInterface, dynamicClient dynamic.Interface, crdNames []string) error {
	for _, name := range crdNames {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := crdClient.Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	waitCtx, cancel := context.WithTimeout(ctx, crdDeletionTimeout)
	defer cancel()
	for _, name := range crdNames {
		err := wait.PollUntilContextCancel(waitCtx, crdDeletionPollInterval, true, func(ctx context.Context) (bool, error) {
			if entry, ok := controllerFinalizers[name]; ok {
				if err := releaseControllerFinalizer(ctx, dynamicClient, entry); err != nil {
					return false, err
				}
			}
			_, err := crdClient.Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		})
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("CustomResourceDefinition %s was not removed within %s; the API server may still be deleting its custom resources, so check it with kubectl get crd %s: %w", name, crdDeletionTimeout, name, err)
		}
	}
	return nil
}

// releaseControllerFinalizer removes the finalizer of entry from each of its custom resources that is being deleted.
// It updates each object at the resourceVersion that it listed, so it leaves an object that changed meanwhile for the
// next poll.
func releaseControllerFinalizer(ctx context.Context, dynamicClient dynamic.Interface, entry controllerFinalizer) error {
	resources := dynamicClient.Resource(entry.resource)
	list, err := resources.Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("listing %s: %w", entry.resource.GroupResource(), err)
	}
	for i := range list.Items {
		item := &list.Items[i]
		finalizers := item.GetFinalizers()
		if item.GetDeletionTimestamp() == nil || !slices.Contains(finalizers, entry.finalizer) {
			continue
		}
		item.SetFinalizers(slices.DeleteFunc(slices.Clone(finalizers), func(f string) bool { return f == entry.finalizer }))
		_, err := resources.Namespace(item.GetNamespace()).Update(ctx, item, metav1.UpdateOptions{})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return fmt.Errorf("removing finalizer %s from %s %s/%s: %w", entry.finalizer, entry.resource.GroupResource(), item.GetNamespace(), item.GetName(), err)
		}
	}
	return nil
}

func (i *Impl) DeleteAPIService(kubeContext, name string) error {
	return deleteAPIService(context.Background(), kubeContext, name)
}

func deleteAPIService(ctx context.Context, kubeContext, name string) error {
	config, err := NewCLIClientConfig(kubeContext)
	if err != nil {
		return err
	}
	dynamicClient, err := dynamic.NewForConfig(config)
	if err != nil {
		return err
	}
	gvr := schema.GroupVersionResource{Group: "apiregistration.k8s.io", Version: "v1", Resource: "apiservices"}
	if err := dynamicClient.Resource(gvr).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// PerformRadiusCleanup deletes the APIServices, CRDs and namespaces of plan. It sends no further request once ctx is
// canceled and then returns the cancellation error.
func (i *Impl) PerformRadiusCleanup(ctx context.Context, kubeContext string, plan CleanupPlan) error {
	var errs []error
	for _, apiService := range plan.APIServices {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if err := deleteAPIService(ctx, kubeContext, apiService); err != nil {
			errs = append(errs, err)
		}
	}
	if len(plan.CRDs) > 0 {
		if err := deleteCRDs(ctx, kubeContext, plan.CRDs); err != nil {
			errs = append(errs, err)
		}
	}
	if plan.NamespaceUIDs == nil {
		for _, ns := range plan.Namespaces {
			if err := ctx.Err(); err != nil {
				return errors.Join(append(errs, err)...)
			}
			if err := deleteNamespaceWithName(ctx, kubeContext, ns); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(append(errs, ctx.Err())...)
	}
	clientSet, _, err := NewClientset(kubeContext)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, ns := range plan.Namespaces {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		uid, ok := plan.NamespaceUIDs[ns]
		if !ok {
			// The namespace did not exist when the user confirmed, so it is not the one they confirmed.
			continue
		}
		if err := deleteNamespaceUID(ctx, clientSet, ns, uid); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(append(errs, ctx.Err())...)
}

// NamespaceUIDs returns the UID of each namespace in namespaces that exists, keyed by name.
func (i *Impl) NamespaceUIDs(ctx context.Context, kubeContext string, namespaces []string) (map[string]types.UID, error) {
	clientSet, _, err := NewClientset(kubeContext)
	if err != nil {
		return nil, err
	}
	return namespaceUIDs(ctx, clientSet, namespaces)
}

// RadiusCreatedNamespaces returns the UIDs, by name, of the namespaces that Radius created for environments and
// applications, as recorded by the radapp.io/created-by marker. It omits terminating namespaces and the Kubernetes
// system namespaces. Namespaces created by a Radius version without the marker are not returned. A caller that pins
// these namespaces must compare its UIDs with these, because a namespace with the same name may replace one of them.
func (i *Impl) RadiusCreatedNamespaces(ctx context.Context, kubeContext string) (map[string]types.UID, error) {
	clientSet, _, err := NewClientset(kubeContext)
	if err != nil {
		return nil, err
	}
	return radiusCreatedNamespaces(ctx, clientSet)
}

func radiusCreatedNamespaces(ctx context.Context, client k8s.Interface) (map[string]types.UID, error) {
	selector := labels.SelectorFromSet(labels.Set{radiuskubernetes.LabelCreatedBy: radiuskubernetes.LabelCreatedByRadius})
	list, err := client.CoreV1().Namespaces().List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return nil, fmt.Errorf("listing namespaces created by Radius: %w", err)
	}
	namespaces := map[string]types.UID{}
	for _, ns := range list.Items {
		// The fake clientset ignores the label selector, so filter here as well.
		if !selector.Matches(labels.Set(ns.Labels)) || ns.DeletionTimestamp != nil {
			continue
		}
		if ns.Name == "default" || strings.HasPrefix(ns.Name, "kube-") {
			continue
		}
		namespaces[ns.Name] = ns.UID
	}
	return namespaces, nil
}

func namespaceUIDs(ctx context.Context, client k8s.Interface, namespaces []string) (map[string]types.UID, error) {
	uids := map[string]types.UID{}
	for _, name := range namespaces {
		ns, err := client.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if ns.DeletionTimestamp == nil {
			uids[name] = ns.UID
		}
	}
	return uids, nil
}
