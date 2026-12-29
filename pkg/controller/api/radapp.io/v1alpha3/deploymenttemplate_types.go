/*
Copyright 2024 The Radius Authors.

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

package v1alpha3

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// DeploymentTemplateSpec defines the desired state of a DeploymentTemplate resource.
type DeploymentTemplateSpec struct {
	// Template is the ARM JSON manifest that defines the resources to deploy.
	Template string `json:"template,omitempty"`

	// Parameters is the ARM JSON parameters for the template.
	Parameters map[string]string `json:"parameters,omitempty"`

	// ParameterReferences binds secure strings to same-namespace Secret keys.
	// +kubebuilder:validation:MaxProperties=64
	ParameterReferences map[string]ParameterReference `json:"parameterReferences,omitempty"`

	// ProviderConfig specifies the scopes for resources.
	ProviderConfig string `json:"providerConfig,omitempty"`

	// Repository is the git repository that the Bicep manifests are stored in.
	Repository string `json:"repository,omitempty"`
}

// ParameterReference identifies a deployment-time input, never its value.
type ParameterReference struct {
	SecretKeyRef SecretKeyReference `json:"secretKeyRef"`
}

// SecretKeyReference selects a key in a Secret in the DeploymentTemplate namespace.
// +kubebuilder:validation:XValidation:rule="!has(self.__namespace__)",message="Secret references cannot specify a namespace"
type SecretKeyReference struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Key string `json:"key"`

	// Namespace is forbidden, including an explicit empty namespace.
	// It is modeled only so the API server rejects rather than prunes it.
	Namespace *string `json:"namespace,omitempty"`
}

// DeploymentTemplateStatus defines the observed state of a DeploymentTemplate resource.
type DeploymentTemplateStatus struct {
	// Conditions report authorization failures without discarding in-progress work.
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// ObservedGeneration is the most recent generation observed for this DeploymentTemplate.
	// +kubebuilder:validation:Format=""
	ObservedGeneration int64 `json:"observedGeneration,omitempty" protobuf:"varint,1,opt,name=observedGeneration"`

	// StatusHash is a hash of the DeploymentTemplate's state (template, parameters, and provider config).
	StatusHash string `json:"statusHash,omitempty"`

	// AttemptedInputRevision identifies the spec and Secret metadata submitted by the current attempt.
	AttemptedInputRevision string `json:"attemptedInputRevision,omitempty"`

	// AppliedInputRevision advances only after successful deployment and output tracking.
	AppliedInputRevision string `json:"appliedInputRevision,omitempty"`

	// PendingSubmission records a durable submission intent before sending credentials to the engine.
	// If submission acknowledgement is lost, recovery polls this deployment ID.
	PendingSubmission string `json:"pendingSubmission,omitempty"`

	// OutputResources is a list of the resourceIDs that were created by the template on the last deployment.
	OutputResources []string `json:"outputResources,omitempty"`

	// Operation tracks the status of an in-progress provisioning operation.
	Operation *ResourceOperation `json:"operation,omitempty"`

	// Coordinator persists dispatch intent and output inventory independently of the operation resume token.
	Coordinator *DeploymentCoordinatorStatus `json:"coordinator,omitempty"`

	// Phrase indicates the current status of the Deployment Template.
	Phrase DeploymentTemplatePhrase `json:"phrase,omitempty"`
}

// DeploymentCoordinatorStatus records durable deployment intent and output ownership.
type DeploymentCoordinatorStatus struct {
	// Phase is Idle, PutDispatching, PutRunning, PutInventoryPending, DeleteDispatching, DeleteRunning, RetryWaiting, or Blocked.
	Phase string `json:"phase,omitempty"`

	Outputs []DeploymentOutputStatus `json:"outputs,omitempty"`

	// ResourceID identifies the active delete target or stable deployment PUT ID.
	ResourceID string `json:"resourceID,omitempty"`

	// RecordID is the execution record an Enforce PUT presented. It is a
	// lookup key only: status is editable, so UCP verifies that it bound the
	// record to ResourceID for this template before outputs are adopted.
	RecordID string `json:"recordID,omitempty"`

	SubmittedHash string `json:"submittedHash,omitempty"`

	// Message explains a blocked or failed operation.
	Message string `json:"message,omitempty"`

	// RetryAfter prevents retry dispatch before the persisted deadline.
	RetryAfter *metav1.Time `json:"retryAfter,omitempty"`

	// Attempts counts the failures since the last success or spec change. Each one doubles the retry delay.
	Attempts int32 `json:"attempts,omitempty"`
}

// DeploymentOutputStatus tracks an output retained by the deployment coordinator.
type DeploymentOutputStatus struct {
	ID string `json:"id"`

	// State is Current or PendingDelete.
	State string `json:"state"`
}

// DeploymentTemplatePhrase is a string representation of the current status of a Deployment Template.
type DeploymentTemplatePhrase string

const (
	// DeploymentTemplatePhraseUpdating indicates that the Deployment Template is being updated.
	DeploymentTemplatePhraseUpdating DeploymentTemplatePhrase = "Updating"

	// DeploymentTemplatePhraseReady indicates that the Deployment Template is ready.
	DeploymentTemplatePhraseReady DeploymentTemplatePhrase = "Ready"

	// DeploymentTemplatePhraseReadyPendingCleanup indicates that the latest deployment
	// succeeded but residual DeploymentResources removed from the previous generation
	// are still draining. The reconciler transitions to Ready once they are gone.
	DeploymentTemplatePhraseReadyPendingCleanup DeploymentTemplatePhrase = "ReadyPendingCleanup"

	// DeploymentTemplatePhraseFailed indicates that the Deployment Template has failed.
	DeploymentTemplatePhraseFailed DeploymentTemplatePhrase = "Failed"

	// DeploymentTemplatePhraseDeleting indicates that the Deployment Template is being deleted.
	DeploymentTemplatePhraseDeleting DeploymentTemplatePhrase = "Deleting"

	// DeploymentTemplatePhraseDeleted indicates that the Deployment Template has been deleted.
	DeploymentTemplatePhraseDeleted DeploymentTemplatePhrase = "Deleted"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Status",type="string",JSONPath=".status.phrase",description="Status of the resource"
// +kubebuilder:resource:categories={"all","radius"}

// DeploymentTemplate is the Schema for the deploymenttemplates API
type DeploymentTemplate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DeploymentTemplateSpec   `json:"spec,omitempty"`
	Status DeploymentTemplateStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// DeploymentTemplateList contains a list of DeploymentTemplate
type DeploymentTemplateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DeploymentTemplate `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &DeploymentTemplate{}, &DeploymentTemplateList{})
		return nil
	})
}
