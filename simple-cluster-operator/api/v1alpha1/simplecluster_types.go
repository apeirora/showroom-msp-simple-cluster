/*
Copyright 2026.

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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SimpleClusterSpec defines the desired state of SimpleCluster.
// +kubebuilder:validation:XValidation:rule="has(self.encryption) == has(oldSelf.encryption)",message="encryption cannot be added or removed after creation"
type SimpleClusterSpec struct {
	// ControlPlane describes the control-plane pool. Optional: providers like
	// Gardener manage the CP themselves and ignore this. When set, exposed as
	// .SC.controlPlane.{nodes,requested.{cpu,memory}} in templates.
	// +optional
	ControlPlane *ControlPlaneSpec `json:"controlPlane,omitempty"`

	// Workers describes the worker pool sizing and per-worker resources.
	// Exposed to templates as
	// .SC.workers.{nodes,min,max,autoscaling,requested.{cpu,memory}}.
	Workers WorkersSpec `json:"workers"`

	// ProviderConfigRefs is the ordered list of SCPC candidates by name. The
	// operator picks one and records the choice in status.providerConfigRef;
	// the locked choice is then immune to spec edits. v0.x picks the first
	// entry; future revisions will probe SCPC reachability/capacity.
	// +kubebuilder:validation:MinItems=1
	ProviderConfigRefs []string `json:"providerConfigRefs"`

	// Inputs are per-cluster overrides. Every key MUST be declared in
	// SCPC.spec.inputs; unknown keys are rejected. Keys left unset fall back
	// to the SCPC declaration's default.
	// +optional
	Inputs map[string]string `json:"inputs,omitempty"`

	// KubeconfigValidity overrides SCPC.kubeconfigSource.validity for this SC.
	// +optional
	KubeconfigValidity *metav1.Duration `json:"kubeconfigValidity,omitempty"`

	// KubeconfigRenewalBefore overrides SCPC.kubeconfigSource.renewalBefore for this SC.
	// +optional
	KubeconfigRenewalBefore *metav1.Duration `json:"kubeconfigRenewalBefore,omitempty"`

	// Resources are manifests applied to the provisioned cluster once it is
	// Ready, using the synced kubeconfig. Best-effort add-ons: each one's
	// outcome is reported in a status condition of type "Resource-<name>",
	// and a failure to apply never blocks Phase=Ready.
	// +optional
	// +listType=map
	// +listMapKey=name
	Resources []ClusterResource `json:"resources,omitempty"`

	// Encryption opts the cluster into encryption at rest of its Kubernetes
	// Secrets with an external key management provider, from the first write.
	// The chosen SCPC must list the provider in spec.encryptionProviders,
	// otherwise the request is refused before anything is created. Immutable:
	// it can be neither added, removed nor changed after creation. Surfaced as
	// .SC.encryption.{enabled,provider,keyRotationPeriod} in templates.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="encryption is immutable"
	Encryption *EncryptionSpec `json:"encryption,omitempty"`
}

// EncryptionSpec selects how the cluster's Secrets are encrypted in etcd.
// The shape follows Gardener's encryptionConfig.provider.
type EncryptionSpec struct {
	// Provider is the key management provider the kube-apiserver uses through
	// a KMS v2 plugin. Only Secrets are encrypted.
	Provider EncryptionProvider `json:"provider"`
}

// EncryptionProviderType names an external key management provider.
// +kubebuilder:validation:Enum=OpenBao
type EncryptionProviderType string

const (
	// EncryptionProviderOpenBao encrypts with a per-cluster OpenBao Transit
	// key through the vault-kubernetes-kms plugin.
	EncryptionProviderOpenBao EncryptionProviderType = "OpenBao"
)

// EncryptionProvider is the key management provider and its key settings.
type EncryptionProvider struct {
	// Type of the provider.
	Type EncryptionProviderType `json:"type"`

	// KeyRotationPeriod rotates the cluster's key automatically at this
	// interval (at least 1h). Unset means no automatic rotation. Data written
	// under older key versions stays readable; rewriting it under the new
	// version is a separate step.
	// +optional
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1h')",message="keyRotationPeriod must be at least 1h"
	KeyRotationPeriod *metav1.Duration `json:"keyRotationPeriod,omitempty"`

	// Namespace explicitly selects the OpenBao namespace to use for this
	// cluster, overriding automatic discovery of the account's OpenBaoNamespace.
	// In Account mode this must match an OpenBaoNamespace resource (by metadata.name
	// or resolved OpenBao path) in the same KCP account workspace; an override
	// cannot select another account's namespace or bypass OpenBao permissions.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9_./-]*$`
	// +kubebuilder:validation:XValidation:rule="!self.contains('..') && !self.startsWith('/') && !self.endsWith('/')",message="namespace must not contain '..' or leading/trailing '/'"
	Namespace string `json:"namespace,omitempty"`
}

// EncryptionNamespaceSource records how the OpenBao namespace was selected.
// +kubebuilder:validation:Enum=Discovered;Override;PlatformDefault
type EncryptionNamespaceSource string

const (
	// EncryptionNamespaceDiscovered means the operator automatically discovered
	// the account's OpenBaoNamespace resource.
	EncryptionNamespaceDiscovered EncryptionNamespaceSource = "Discovered"
	// EncryptionNamespaceOverride means spec.encryption.provider.namespace
	// explicitly selected the namespace, taking precedence over discovery.
	EncryptionNamespaceOverride EncryptionNamespaceSource = "Override"
	// EncryptionNamespacePlatformDefault means the SCPC uses the platform-level
	// OpenBao tenancy configured on the provider operator.
	EncryptionNamespacePlatformDefault EncryptionNamespaceSource = "PlatformDefault"
)

// SimpleClusterEncryptionStatus records the resolved encryption target locked
// before any cluster infrastructure is provisioned. It names objects only,
// never credential values.
type SimpleClusterEncryptionStatus struct {
	// Provider echoes spec.encryption.provider.type.
	Provider EncryptionProviderType `json:"provider"`
	// Namespace is the resolved OpenBao namespace path (X-Vault-Namespace).
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// NamespaceSource records whether Namespace was Discovered, Override, or PlatformDefault.
	// +optional
	NamespaceSource EncryptionNamespaceSource `json:"namespaceSource,omitempty"`
	// OpenBaoNamespaceRef is the metadata.name of the account's OpenBaoNamespace
	// CR when resolved from the KCP account workspace.
	// +optional
	OpenBaoNamespaceRef string `json:"openBaoNamespaceRef,omitempty"`
	// TransitMount is the OpenBao Transit mount path selected for this cluster.
	// +optional
	TransitMount string `json:"transitMount,omitempty"`
	// ApproleMount is the OpenBao AppRole mount path selected for this cluster.
	// +optional
	ApproleMount string `json:"approleMount,omitempty"`
	// CredentialsSecretName is the name of the account-workspace Secret holding
	// the namespace's AppRole credentials (in the SimpleCluster's namespace).
	// +optional
	CredentialsSecretName string `json:"credentialsSecretName,omitempty"`
}

// EncryptionEnabled reports whether the SC asked for encryption at rest.
func (s *SimpleClusterSpec) EncryptionEnabled() bool {
	return s.Encryption != nil
}

// ClusterResource is a raw manifest applied to the cluster a SimpleCluster
// provisions, after it becomes Ready.
type ClusterResource struct {
	// Name identifies this resource and is used as the suffix of its apply
	// condition ("Resource-<name>"). Must be DNS-label-safe.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Content is a single Kubernetes object manifest as YAML. apiVersion,
	// kind and metadata.name are required.
	// +kubebuilder:validation:MinLength=1
	Content string `json:"content"`
}

// ControlPlaneSpec describes the control-plane node pool.
type ControlPlaneSpec struct {
	// Nodes is the control-plane node count. Typical values: 1 (dev), 3 (HA).
	// Surfaced as .SC.controlPlane.nodes.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10
	Nodes int32 `json:"nodes"`

	// Requested is the per-node resource ask. Templates translate this to
	// a machine type / VM size / flavor.
	Requested NodeResources `json:"requested"`
}

// WorkersSpec describes the worker pool size and per-worker resource ask.
// Sizing is given either as a fixed count (Nodes) or as an autoscaled
// Min/Max range (Autoscaling). Exactly one of the two must be set.
// +kubebuilder:validation:XValidation:rule="has(self.nodes) || has(self.autoscaling)",message="either nodes or autoscaling must be set"
// +kubebuilder:validation:XValidation:rule="!(has(self.nodes) && has(self.autoscaling))",message="nodes and autoscaling are mutually exclusive"
type WorkersSpec struct {
	// Nodes is the fixed worker count. Surfaced as .SC.workers.nodes.
	// Mutually exclusive with Autoscaling.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	Nodes *int32 `json:"nodes,omitempty"`

	// Autoscaling sizes the worker pool as a Min/Max range the provider
	// scales within. Only providers with a native autoscaler honor the
	// range; others provision Min and the AutoscalingSupported condition
	// reports the limitation. Surfaced as .SC.workers.{min,max} plus the
	// boolean .SC.workers.autoscaling; .SC.workers.nodes mirrors Min for
	// templates that predate the range form. Mutually exclusive with Nodes.
	// +optional
	Autoscaling *AutoscalingSpec `json:"autoscaling,omitempty"`

	// Requested is the per-worker resource ask. Templates surface these as
	// the worker machine type / VM size / replica resources.
	Requested NodeResources `json:"requested"`
}

// AutoscalingSpec is the worker pool range the provider scales within.
// +kubebuilder:validation:XValidation:rule="self.max >= self.min",message="max must be >= min"
type AutoscalingSpec struct {
	// Min is the minimum worker count. Surfaced as .SC.workers.min.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	Min int32 `json:"min"`

	// Max is the maximum worker count. Surfaced as .SC.workers.max.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	Max int32 `json:"max"`
}

// MinNodes is the effective lower bound of the worker pool: Autoscaling.Min
// when autoscaling is requested, else the fixed count Nodes.
func (w *WorkersSpec) MinNodes() int32 {
	if w.Autoscaling != nil {
		return w.Autoscaling.Min
	}
	if w.Nodes != nil {
		return *w.Nodes
	}
	return 0
}

// MaxNodes is the effective upper bound of the worker pool: Autoscaling.Max
// when autoscaling is requested, else the fixed size MinNodes.
func (w *WorkersSpec) MaxNodes() int32 {
	if w.Autoscaling != nil {
		return w.Autoscaling.Max
	}
	return w.MinNodes()
}

// AutoscalingEnabled reports whether the SC asked for an autoscaled pool.
func (w *WorkersSpec) AutoscalingEnabled() bool {
	return w.Autoscaling != nil
}

// NodeResources is the per-node resource ask, shared by ControlPlaneSpec and
// WorkersSpec.
type NodeResources struct {
	// CPU is the requested CPU per node (e.g. "16", "500m").
	CPU resource.Quantity `json:"cpu"`
	// Memory is the requested memory per node (e.g. "32Gi", "32GB").
	Memory resource.Quantity `json:"memory"`
}

// ResourceReason narrows why a ResourceStatus has its current Phase. It is
// generated by the operator (not derived from R) and answers "what is
// stopping this resource from being Ready" or "what state is the operator
// driving toward".
// +kubebuilder:validation:Enum=WaitingForDependencies;Creating;Provisioning;Ready;Failed;Deleting
type ResourceReason string

const (
	// ReasonWaitingForDependencies — at least one dependsOn predecessor is
	// not yet Ready. Message names the blockers (e.g. "waiting on: cp").
	ReasonWaitingForDependencies ResourceReason = "WaitingForDependencies"
	// ReasonCreating — R exists on the target cluster but has not yet
	// surfaced a Ready signal.
	ReasonCreating ResourceReason = "Creating"
	// ReasonProvisioning — R reports an in-progress state (e.g. Gardener
	// lastOperation.state=Processing).
	ReasonProvisioning ResourceReason = "Provisioning"
	// ReasonReady — R reports Ready / Succeeded.
	ReasonReady ResourceReason = "Ready"
	// ReasonFailed — R reports a terminal failure.
	ReasonFailed ResourceReason = "Failed"
	// ReasonDeleting — SC has DeletionTimestamp set; cascade in flight.
	ReasonDeleting ResourceReason = "Deleting"
)

// ResourceStatus mirrors the live state of one node in the SCPC's DAG into SC.
// For repeated ResourceSpecs (ResourceSpec.Repeat set) the per-index detail
// lives in Instances and the top-level Phase/Reason/Message is the aggregate.
type ResourceStatus struct {
	// Name matches ResourceSpec.Name.
	Name string `json:"name"`
	// GVK is the resolved GroupVersionKind of R.
	// +optional
	GVK string `json:"gvk,omitempty"`
	// TargetName is the name of R on the target cluster. Empty when the
	// ResourceSpec is repeated; see Instances for per-index names.
	// +optional
	TargetName string `json:"targetName,omitempty"`
	// TargetNamespace is the namespace of R on the target cluster.
	// +optional
	TargetNamespace string `json:"targetNamespace,omitempty"`
	// Phase is this resource's coarse state. For repeated specs it is
	// aggregated across Instances (Ready iff all instances Ready; Failed
	// if any instance Failed; otherwise Provisioning/Pending).
	// +optional
	Phase Phase `json:"phase,omitempty"`
	// Reason is the operator's per-resource state code, narrowing Phase.
	// +optional
	Reason ResourceReason `json:"reason,omitempty"`
	// Message is the operator's human-readable detail for Reason
	// (e.g. "waiting on: cp, service").
	// +optional
	Message string `json:"message,omitempty"`
	// LastOperation mirrors a human-readable progress string from R itself.
	// +optional
	LastOperation string `json:"lastOperation,omitempty"`
	// LastError mirrors a human-readable error string from R itself.
	// +optional
	LastError string `json:"lastError,omitempty"`
	// Instances lists per-index state when the ResourceSpec is repeated.
	// Empty for non-repeated ResourceSpecs.
	// +listType=map
	// +listMapKey=index
	// +optional
	Instances []InstanceStatus `json:"instances,omitempty"`
}

// InstanceStatus is one R-object's state when its ResourceSpec is repeated.
type InstanceStatus struct {
	// Index is the 0-based iteration this entry tracks.
	Index int32 `json:"index"`
	// TargetName is the name of this R-object on the target cluster.
	TargetName string `json:"targetName"`
	// TargetNamespace is the namespace of this R-object.
	// +optional
	TargetNamespace string `json:"targetNamespace,omitempty"`
	// Phase is this instance's coarse state.
	// +optional
	Phase Phase `json:"phase,omitempty"`
	// LastOperation mirrors a human-readable progress string from R.
	// +optional
	LastOperation string `json:"lastOperation,omitempty"`
	// LastError mirrors a human-readable error string from R.
	// +optional
	LastError string `json:"lastError,omitempty"`
}

// NodeStatus is one node of the provisioned cluster (NC), read live over the
// synced kubeconfig. Surfaced so users can see the cluster's machines and how
// to reach them without fetching the kubeconfig themselves.
type NodeStatus struct {
	// Name is the Kubernetes node name.
	Name string `json:"name"`
	// Role is "control-plane" or "worker", derived from the node's role labels.
	// +optional
	Role string `json:"role,omitempty"`
	// ExternalIP is the node's ExternalIP address. Empty when the cluster does
	// not advertise one (e.g. nodes only reachable on a private network).
	// +optional
	ExternalIP string `json:"externalIP,omitempty"`
	// InternalIP is the node's InternalIP address.
	// +optional
	InternalIP string `json:"internalIP,omitempty"`
	// Ready reflects the node's Ready condition.
	Ready bool `json:"ready"`
}

// AccountTargetStatus records the account and route before a child is created.
type AccountTargetStatus struct {
	// ResourceTrackingVersion identifies the durable child receipt contract.
	ResourceTrackingVersion int32  `json:"resourceTrackingVersion,omitempty"`
	Cluster                 string `json:"cluster"`
	Namespace               string `json:"namespace"`
	Name                    string `json:"name"`
	UID                     string `json:"uid"`
	// Mode is Account or LegacyLocal. It remains fixed for this parent.
	// +kubebuilder:validation:Enum=Account;LegacyLocal
	Mode string `json:"mode"`
}

// AccountResourceStatus records one child before its first create request.
// Its destination and API identity remain fixed until confirmed deletion.
type AccountResourceStatus struct {
	ResourceName    string `json:"resourceName"`
	Index           int32  `json:"index"`
	Repeated        bool   `json:"repeated,omitempty"`
	APIVersion      string `json:"apiVersion"`
	Kind            string `json:"kind"`
	Resource        string `json:"resource"`
	Namespace       string `json:"namespace,omitempty"`
	Name            string `json:"name"`
	UID             string `json:"uid,omitempty"`
	APIIdentityHash string `json:"apiIdentityHash,omitempty"`
	CreationID      string `json:"creationID"`
	// +optional
	DependsOn []string `json:"dependsOn,omitempty"`
	// +optional
	DeletionAnnotations map[string]string `json:"deletionAnnotations,omitempty"`
	// Deleting prevents a removed instance from being recreated during cleanup.
	// +optional
	Deleting bool `json:"deleting,omitempty"`
}

// SimpleClusterStatus defines the observed state of SimpleCluster.
type SimpleClusterStatus struct {
	// AccountResources is the durable create and cleanup record for provider children.
	// +optional
	AccountResources []AccountResourceStatus `json:"accountResources,omitempty"`

	// AccountTarget pins account ownership and deletion routing.
	// +optional
	AccountTarget *AccountTargetStatus `json:"accountTarget,omitempty"`

	// ProviderConfigRef is locked at first reconcile so SCPC changes do not
	// migrate resources mid-flight.
	// +optional
	ProviderConfigRef *corev1.LocalObjectReference `json:"providerConfigRef,omitempty"`

	// Encryption records the resolved OpenBao namespace and mount details locked
	// before child resources are created. Present only when spec.encryption is set.
	// +optional
	Encryption *SimpleClusterEncryptionStatus `json:"encryption,omitempty"`

	// TargetCluster identifies where the resources live: SCPC name (for remote)
	// or "local".
	// +optional
	TargetCluster string `json:"targetCluster,omitempty"`

	// Resources is per-ResourceSpec status, keyed by Name. Populated as the
	// DAG progresses.
	// +listType=map
	// +listMapKey=name
	// +optional
	Resources []ResourceStatus `json:"resources,omitempty"`

	// Phase is the aggregate state machine across Resources:
	//   Ready        - every Resource is Ready.
	//   Failed       - at least one Resource is Failed.
	//   Provisioning - otherwise (at least one is not yet Ready).
	//   Deleting     - SC.deletionTimestamp set.
	// +optional
	Phase Phase `json:"phase,omitempty"`

	// KubeconfigSecretRef points at the Secret in SC.namespace holding NC's kubeconfig.
	// +optional
	KubeconfigSecretRef *corev1.LocalObjectReference `json:"kubeconfigSecretRef,omitempty"`
	// KubeconfigIssuedAt is the issuance time of the embedded credential.
	// +optional
	KubeconfigIssuedAt *metav1.Time `json:"kubeconfigIssuedAt,omitempty"`
	// KubeconfigExpiresAt is the expiry time of the embedded credential.
	// +optional
	KubeconfigExpiresAt *metav1.Time `json:"kubeconfigExpiresAt,omitempty"`

	// CP is "<readyControlPlanes>/<declaredControlPlanes>" — surfaced
	// as the CP printer column (e.g. "1/3"). "-/-" when the SCPC owns
	// the control plane (spec.controlPlane is omitted).
	// +optional
	CP string `json:"cp,omitempty"`

	// WKR is "<readyWorkers>/<declaredWorkers>" — surfaced as the
	// WKR printer column (e.g. "0/2").
	// +optional
	WKR string `json:"wkr,omitempty"`

	// Nodes lists the control-plane and worker nodes of the provisioned
	// cluster (NC) with their addresses, read live over the synced kubeconfig.
	// Populated best-effort once the kubeconfig is available; empty until then
	// and never affects Phase.
	// +listType=map
	// +listMapKey=name
	// +optional
	Nodes []NodeStatus `json:"nodes,omitempty"`

	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=simc
// +kubebuilder:printcolumn:name="SCPC",type=string,JSONPath=`.status.providerConfigRef.name`
// +kubebuilder:printcolumn:name="CP",type=string,JSONPath=`.status.cp`
// +kubebuilder:printcolumn:name="WKR",type=string,JSONPath=`.status.wkr`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Kubeconfig",type=string,JSONPath=`.status.kubeconfigSecretRef.name`
// +kubebuilder:printcolumn:name="Kubeconfig Expires",type=string,JSONPath=`.status.kubeconfigExpiresAt`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// SimpleCluster is the user-facing namespaced cluster request.
type SimpleCluster struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// +required
	Spec SimpleClusterSpec `json:"spec"`
	// +optional
	Status SimpleClusterStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true

// SimpleClusterList contains a list of SimpleCluster.
type SimpleClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SimpleCluster `json:"items"`
}
