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

package secretstores

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/kubernetes"
	"github.com/radius-project/radius/pkg/kubeutil"
	rpv1 "github.com/radius-project/radius/pkg/rp/v1"
	"github.com/radius-project/radius/pkg/to"
	"github.com/radius-project/radius/pkg/ucp/resources"
	resources_kubernetes "github.com/radius-project/radius/pkg/ucp/resources/kubernetes"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const secretUIDProperty = "secretUID"

func getOrDefaultType(t datamodel.SecretType) (datamodel.SecretType, error) {
	var err error
	switch t {
	case datamodel.SecretTypeNone:
		t = datamodel.SecretTypeGeneric
	case datamodel.SecretTypeCert:
	case datamodel.SecretTypeGeneric:
	case datamodel.SecretTypeBasicAuthentication:
	case datamodel.SecretTypeAzureWorkloadIdentity:
	case datamodel.SecretTypeAWSIRSA:
	default:
		err = fmt.Errorf("'%s' is invalid secret type", t)
	}
	return t, err
}

func getOrDefaultEncoding(t datamodel.SecretType, e datamodel.SecretValueEncoding) (datamodel.SecretValueEncoding, error) {
	var err error
	switch e {
	case datamodel.SecretValueEncodingBase64:
		// no-op
	case datamodel.SecretValueEncodingNone:
		// certificate value must be base64-encoded.
		if t == datamodel.SecretTypeCert {
			e = datamodel.SecretValueEncodingBase64
		} else {
			e = datamodel.SecretValueEncodingRaw
		}
	case datamodel.SecretValueEncodingRaw:
		if t == datamodel.SecretTypeCert {
			err = fmt.Errorf("%s type doesn't support %s", datamodel.SecretTypeCert, datamodel.SecretValueEncodingRaw)
		}
	default:
		err = fmt.Errorf("%s is the invalid encoding type", e)
	}

	return e, err
}

// ValidateAndMutateRequest checks the type and encoding of the secret store, and ensures that the secret store data is
// valid and required keys are present for the secret type. If any of these checks fail, a BadRequestResponse is returned.
func ValidateAndMutateRequest(ctx context.Context, newResource *datamodel.SecretStore, oldResource *datamodel.SecretStore, options *controller.Options) (rest.Response, error) {
	// Define a map of required keys for each SecretType
	var requiredKeys = map[datamodel.SecretType][]string{
		datamodel.SecretTypeBasicAuthentication:   {UsernameKey, PasswordKey},
		datamodel.SecretTypeAzureWorkloadIdentity: {ClientIdKey, TenantIdKey},
		datamodel.SecretTypeAWSIRSA:               {RoleARNKey},
	}
	var err error

	newResource.Properties.Type, err = getOrDefaultType(newResource.Properties.Type)
	if err != nil {
		return rest.NewBadRequestResponse(err.Error()), nil
	}

	if oldResource != nil {
		if oldResource.Properties.Type != newResource.Properties.Type {
			return rest.NewBadRequestResponse(fmt.Sprintf("$.properties.type cannot change from '%s' to '%s'.", oldResource.Properties.Type, newResource.Properties.Type)), nil
		}

		if newResource.Properties.Resource == "" {
			newResource.Properties.Resource = oldResource.Properties.Resource
		}
	}

	refResourceID := newResource.Properties.Resource
	if _, _, err := fromResourceID(refResourceID); err != nil {
		return rest.NewBadRequestResponse(err.Error()), nil
	}

	for k, secret := range newResource.Properties.Data {
		// Kubernetes secret does not support valueFrom. Note that this property is reserved to
		// reference the secret in the external secret stores, such as Azure KeyVault and AWS secrets manager.
		if secret.ValueFrom != nil && secret.ValueFrom.Name != "" {
			return rest.NewBadRequestResponse(fmt.Sprintf("$.properties.data[%s].valueFrom.Name is specified. Kubernetes secret resource doesn't support secret reference. ", k)), nil
		}

		secret.Encoding, err = getOrDefaultEncoding(newResource.Properties.Type, secret.Encoding)
		if err != nil {
			return rest.NewBadRequestResponse(fmt.Sprintf("'%s' encoding is not valid: %q", k, err)), nil
		}

		if refResourceID == "" && secret.Value == nil {
			return rest.NewBadRequestResponse(fmt.Sprintf("$.properties.data[%s].Value must be given to create the secret.", k)), nil
		}
	}

	// Validate that required keys for the secret type are present in the secret data
	if keys, ok := requiredKeys[newResource.Properties.Type]; ok {
		for _, key := range keys {
			if _, ok := newResource.Properties.Data[key]; !ok {
				return rest.NewBadRequestResponse(fmt.Sprintf("$.properties.data must contain '%s' key for %s type.", key, newResource.Properties.Type)), nil
			}
		}
	}

	return nil, nil
}

func getNamespace(ctx context.Context, res *datamodel.SecretStore, options *controller.Options) (string, error) {
	prop := res.Properties
	if prop.Application != "" {
		app, err := database.GetResource[datamodel.Application](ctx, options.DatabaseClient, prop.Application)
		if err != nil {
			return "", err
		}
		compute := app.Properties.Status.Compute
		if compute != nil && compute.KubernetesCompute.Namespace != "" {
			return compute.KubernetesCompute.Namespace, nil
		}
	}

	if prop.Environment != "" {
		env, err := database.GetResource[datamodel.Environment](ctx, options.DatabaseClient, prop.Environment)
		if err != nil {
			return "", err
		}
		namespace := env.Properties.Compute.KubernetesCompute.Namespace
		if namespace != "" {
			return namespace, nil
		}
	}

	return "", errors.New("no Kubernetes namespace")
}

func toResourceID(ns, name string) string {
	if ns == "" {
		return name
	}
	return fmt.Sprintf("%s/%s", ns, name)
}

func fromResourceID(id string) (ns string, name string, err error) {
	res := strings.Split(id, "/")
	if len(res) == 2 {
		ns, name = res[0], res[1]
	} else if len(res) == 1 {
		ns, name = "", res[0]
	} else {
		err = fmt.Errorf("'%s' is the invalid resource id", id)
		return
	}

	if name != "" {
		if valid, msg := kubernetes.IsValidObjectName(name); !valid {
			err = fmt.Errorf("'%s' is the invalid resource name. %s", name, msg)
			return
		}
	}

	if ns != "" {
		if valid, msg := kubernetes.IsValidObjectName(ns); !valid {
			err = fmt.Errorf("'%s' is the invalid namespace. %s", ns, msg)
			return
		}
	}

	return
}

// UpsertSecret creates or updates a Kubernetes secret based on the incoming request and returns the secret's location in
// the output resource.
func UpsertSecret(ctx context.Context, newResource, old *datamodel.SecretStore, options *controller.Options) (rest.Response, error) {
	ref := newResource.Properties.Resource
	if ref == "" && old != nil {
		ref = old.Properties.Resource
	}

	// resource property cannot be empty for global scoped resource.
	if rpv1.IsGlobalScopedResource(&newResource.Properties.BasicResourceProperties) && ref == "" {
		return rest.NewBadRequestResponse("$.properties.resource cannot be empty for global scoped resource."), nil
	}

	ns, name, err := fromResourceID(ref)
	if err != nil {
		return rest.NewBadRequestResponse(err.Error()), nil
	}

	if ns == "" {
		if ns, err = getNamespace(ctx, newResource, options); err != nil {
			return nil, err
		}
	}

	if name == "" {
		name = newResource.Name
	}

	if err := admitSecretReference(ctx, options.Authorization, ResourceTypeName+"/write", ns, name); err != nil {
		return nil, err
	}

	// Create namespace if not exists.
	err = kubeutil.PatchNamespace(ctx, options.KubeClient, ns)
	if err != nil {
		return nil, err
	}

	newResource.Properties.Resource = toResourceID(ns, name)

	if old != nil && old.Properties.Resource != newResource.Properties.Resource {
		return rest.NewBadRequestResponse(fmt.Sprintf("'%s' of $.properties.resource must be same as '%s'.", newResource.Properties.Resource, old.Properties.Resource)), nil
	}

	ksecret := &corev1.Secret{}
	err = options.KubeClient.Get(ctx, runtimeclient.ObjectKey{Namespace: ns, Name: name}, ksecret)
	created := false
	if apierrors.IsNotFound(err) {
		// If resource in incoming request references resource, then the resource must exist for a application/environment scoped resource.
		// For global scoped resource create the kubernetes resource if not exists.
		if ref != "" && !rpv1.IsGlobalScopedResource(&newResource.Properties.BasicResourceProperties) {
			return rest.NewBadRequestResponse(fmt.Sprintf("'%s' referenced resource does not exist.", ref)), nil
		}

		app, _ := resources.ParseResource(newResource.Properties.Application)
		ksecret = &corev1.Secret{
			Name:      name,
			Namespace: ns,
			Labels:    kubernetes.MakeDescriptiveLabels(app.Name(), name, ResourceTypeName),
			Data:      map[string][]byte{},
		}
		created = true
	} else if err != nil {
		return nil, err
	}

	updateRequired := false
	for k, secret := range newResource.Properties.Data {
		val := to.String(secret.Value)
		if val != "" {
			// Kubernetes secret data expects base64 encoded value.
			if secret.Encoding == datamodel.SecretValueEncodingRaw {
				encoded := base64.StdEncoding.EncodeToString([]byte(val))
				ksecret.Data[k] = []byte(encoded)
			} else {
				ksecret.Data[k] = []byte(val)
			}
			updateRequired = true
			// Remove secret from metadata before storing it to data store.
			secret.Value = nil
		} else {
			if _, ok := ksecret.Data[k]; !ok {
				return rest.NewBadRequestResponse(fmt.Sprintf("'%s' resource does not have key, '%s'.", newResource.Properties.Resource, k)), nil
			}
		}
	}

	if created {
		switch newResource.Properties.Type {
		case datamodel.SecretTypeCert:
			ksecret.Type = corev1.SecretTypeTLS
		case datamodel.SecretTypeGeneric:
			ksecret.Type = corev1.SecretTypeOpaque
		}
		err = options.KubeClient.Create(ctx, ksecret)
	} else if updateRequired {
		err = options.KubeClient.Update(ctx, ksecret)
	}

	if err != nil {
		return nil, err
	}

	ownedUID := ownedSecretUID(old, ns, name)
	managed := ownedUID != "" && ownedUID == ksecret.UID
	if created {
		if ksecret.UID == "" {
			return nil, fmt.Errorf("created Kubernetes Secret %s/%s has no UID", ns, name)
		}
		managed = true
	}
	var ownership map[string]string
	if managed {
		ownership = map[string]string{secretUIDProperty: string(ksecret.UID)}
	}

	// In order to get the secret data, we need to get the actual secret location from output resource.
	newResource.Properties.Status.OutputResources = []rpv1.OutputResource{
		{
			LocalID: rpv1.LocalIDSecret,
			ID: resources_kubernetes.IDFromParts(
				resources_kubernetes.PlaneNameTODO,
				"",
				resources_kubernetes.KindSecret,
				ns,
				name),
			RadiusManaged:        new(managed),
			AdditionalProperties: ownership,
		},
	}

	return nil, nil
}

// DeleteRadiusSecret applies admission before deleting a Secret created by this store.
// Legacy, adopted, and replacement Secrets are retained when ownership cannot be proven.
func DeleteRadiusSecret(ctx context.Context, oldResource *datamodel.SecretStore, options *controller.Options) (rest.Response, error) {
	ns, name := secretRefFromOutputResources(oldResource.Properties.Status.OutputResources)
	if err := admitSecretReference(ctx, options.Authorization, ResourceTypeName+"/delete", ns, name); err != nil {
		return nil, err
	}

	uid := ownedSecretUID(oldResource, ns, name)
	if uid == "" {
		logr.FromContextOrDiscard(ctx).Info("Retaining referenced Secret without verified ownership", "namespace", ns, "name", name)
		return nil, nil
	}

	ksecret, err := getSecretFromOutputResources(ctx, oldResource.Properties.Status.OutputResources, options)
	if err != nil {
		return nil, err
	}

	if ksecret == nil {
		return nil, nil
	}
	if ksecret.UID != uid {
		logr.FromContextOrDiscard(ctx).Info("Retaining replacement Secret", "namespace", ns, "name", name)
		return nil, nil
	}
	if err := options.KubeClient.Delete(ctx, ksecret, runtimeclient.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}

	return nil, nil
}

// admitSecretReference applies the control-plane admission rules to the Kubernetes Secret ns/name
// that a secret store reads, writes, or deletes. Secret store controllers use the control-plane Kubernetes
// client even when RADIUS_TARGET_KUBECONFIG names a separate deployment target, so the Secret is
// always on the control-plane cluster: no target-cluster identity is consulted and a distinct
// target never exempts the reference. The request's resource ID is read only when the reference
// is in the control-plane namespace or a Kubernetes system namespace, the only cases that can be
// denied.
func admitSecretReference(ctx context.Context, opts authz.Options, action, ns, name string) error {
	opts.TargetClusterIsDistinct = false
	target := ""
	if opts.EffectiveMode() != authz.ModeOff && opts.IsReservedNamespace(ns) {
		target = v1.ARMRequestContextFromContext(ctx).ResourceID.String()
	}

	return opts.AdmitSecretReference(ctx, action, target, ns, name)
}

func secretRefFromOutputResources(resources []rpv1.OutputResource) (ns string, name string) {
	if resource := secretOutputResource(resources); resource != nil {
		_, _, ns, name = resources_kubernetes.ToParts(resource.ID)
	}

	return ns, name
}

func secretOutputResource(outputs []rpv1.OutputResource) *rpv1.OutputResource {
	for i := range outputs {
		if strings.EqualFold(outputs[i].ID.Type(), "core/Secret") {
			return &outputs[i]
		}
	}
	return nil
}

func ownedSecretUID(store *datamodel.SecretStore, ns, name string) types.UID {
	if store == nil {
		return ""
	}
	output := secretOutputResource(store.Properties.Status.OutputResources)
	if output == nil || output.RadiusManaged == nil || !*output.RadiusManaged {
		return ""
	}
	_, _, storedNS, storedName := resources_kubernetes.ToParts(output.ID)
	if storedNS != ns || storedName != name {
		return ""
	}
	return types.UID(output.AdditionalProperties[secretUIDProperty])
}

func getSecretFromOutputResources(ctx context.Context, resources []rpv1.OutputResource, options *controller.Options) (*corev1.Secret, error) {
	ns, name := secretRefFromOutputResources(resources)

	ksecret := &corev1.Secret{}
	err := options.KubeClient.Get(ctx, runtimeclient.ObjectKey{Namespace: ns, Name: name}, ksecret)
	if apierrors.IsNotFound(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}

	return ksecret, nil
}
