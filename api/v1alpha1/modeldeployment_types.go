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

// TenancyClass governs which GPU packing modes the Packing Scheduler and admission
// webhook are allowed to select for this deployment.
// +kubebuilder:validation:Enum=SingleTenant;TrustedMultiTenant;RegulatedMultiTenant
type TenancyClass string

const (
	// TenancySingleTenant shares its node with no other model that Amphora places; any packing mode is allowed.
	TenancySingleTenant TenancyClass = "SingleTenant"
	// TenancyTrustedMultiTenant allows MIG or time-slicing; co-tenants must share a trust boundary.
	TenancyTrustedMultiTenant TenancyClass = "TrustedMultiTenant"
	// TenancyRegulatedMultiTenant requires MIG-only placement (hard VRAM/fault isolation).
	TenancyRegulatedMultiTenant TenancyClass = "RegulatedMultiTenant"
)

// EvalGateSpec configures the pre-traffic-flip canary probe.
type EvalGateSpec struct {
	// Enabled turns on the eval gate. If false, only the default latency-only probe runs
	// and the audit trail records the deployment as "quality unverified".
	// +kubebuilder:default=false
	Enabled bool `json:"enabled,omitempty"`

	// TimeoutMillis is the deadline for the gate's health probe; on timeout the
	// controller fails closed (traffic is not flipped, the swap is rolled back).
	// Canary prompts have their own budget, CanaryTimeoutMillis.
	// +kubebuilder:default=150
	// +kubebuilder:validation:Minimum=1
	TimeoutMillis int32 `json:"timeoutMillis,omitempty"`

	// ProbePort is the port on the serving pod the gate's health probe
	// targets. Defaults to 8000 (vLLM's default server port).
	// +kubebuilder:default=8000
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	ProbePort int32 `json:"probePort,omitempty"`

	// CanaryConfigMapRef names a ConfigMap, in the deployment's own namespace,
	// whose "canaries.json" key is a JSON array of canaries (all must pass) or
	// {"min_passing": N, "canaries": [...]}. A canary is {prompt, max_tokens?,
	// match?, expected?, any_of?, expected_json?, tolerance?}; match is exact
	// (default), normalized, contains, regex, number or json. Honored only when
	// Enabled is true. Each prompt is sent to the serving pod's /v1/completions
	// (temperature 0, model = ServedModelName). All canaries together must
	// finish within CanaryTimeoutMillis.
	CanaryConfigMapRef string `json:"canaryConfigMapRef,omitempty"`

	// CanaryTimeoutMillis bounds all canary prompts together, after the health
	// probe passes. Generating text takes far longer than a health check, so
	// this is separate from TimeoutMillis. Exceeding it fails closed.
	// +kubebuilder:default=10000
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=120000
	CanaryTimeoutMillis int32 `json:"canaryTimeoutMillis,omitempty"`

	// ServedModelName is the "model" value sent with canary prompts. Defaults
	// to the ModelDeployment name. Set it when the serving image registers the
	// model under another name (for example vLLM's --served-model-name).
	// +kubebuilder:validation:MaxLength=253
	// +optional
	ServedModelName string `json:"servedModelName,omitempty"`

	// Checker names a checker registered with the manager (--checker
	// name=url). Honored only when Enabled is true. The controller asks the
	// checker for prompts, sends them to the serving pod, and promotes only
	// if the checker's verdict on the answers passes; it runs after the
	// canaries, if any. A checker that is not registered, unreachable or
	// malformed fails closed.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	Checker string `json:"checker,omitempty"`

	// CheckerTimeoutMillis bounds the whole checker run: fetching the
	// cases, sending them to the pod and fetching the verdict. Exceeding it
	// fails closed.
	// +kubebuilder:default=30000
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=120000
	CheckerTimeoutMillis int32 `json:"checkerTimeoutMillis,omitempty"`
}

// ModelFilesSpec names the model files (weights, configuration, tokenizer) a
// deployment serves and the OpenSSF Model Signing signature that covers them.
// The files are read from a PersistentVolumeClaim and checked against the
// signature, with the key the operator configured, before the model server
// starts; the server sees them read-only.
type ModelFilesSpec struct {
	// PersistentVolumeClaim names the claim, in the deployment's namespace,
	// that holds the files. Serving pods are bound to a node directly, so the
	// claim must already be bound and reachable from any node the deployment
	// may run on (for example a ReadOnlyMany or ReadWriteMany network volume).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	PersistentVolumeClaim string `json:"persistentVolumeClaim"`

	// Path is the model directory inside the volume, relative to its root.
	// Every file under it must be covered by the signature.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	Path string `json:"path"`

	// SignaturePath is the signature file inside the volume, relative to its
	// root, as written by `model_signing sign`. It must be outside Path.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	SignaturePath string `json:"signaturePath"`

	// MountPath is where the model server sees the model directory,
	// read-only. Point the server at it (for example vLLM's --model).
	// +kubebuilder:default="/models"
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	MountPath string `json:"mountPath,omitempty"`
}

// ModelDeploymentSpec defines the desired state of ModelDeployment
// +kubebuilder:validation:XValidation:rule="has(self.resources) == has(oldSelf.resources) && (!has(self.resources) || self.resources == oldSelf.resources)",message="resources are immutable; delete and recreate to change them"
// +kubebuilder:validation:XValidation:rule="has(self.modelFiles) == has(oldSelf.modelFiles) && (!has(self.modelFiles) || self.modelFiles == oldSelf.modelFiles)",message="modelFiles is immutable; delete and recreate to change it"
type ModelDeploymentSpec struct {
	// Image is the container image serving the model (e.g. a vLLM-based image).
	// +kubebuilder:validation:Required
	Image string `json:"image"`

	// TenancyClass is immutable post-creation: downgrading isolation guarantees on a
	// running workload requires deleting and recreating the ModelDeployment.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="tenancyClass is immutable; delete and recreate to change isolation guarantees"
	TenancyClass TenancyClass `json:"tenancyClass"`

	// GPUFraction is the share of a GPU requested: a MIG profile (e.g. "1g.10gb", or
	// "1g.24gb-me" on GPUs that only offer suffixed profiles) for a hardware-isolated
	// slice, or "timeslice" for a time-sliced share with no guaranteed VRAM or fault
	// isolation (TrustedMultiTenant only). Empty states no preference:
	// TrustedMultiTenant then gets a MIG slice. Required, and a MIG profile, when
	// TenancyClass is RegulatedMultiTenant (enforced by the admission webhook).
	GPUFraction string `json:"gpuFraction,omitempty"`

	// PriorityClass governs preemption order among co-located models on a shared GPU.
	PriorityClass string `json:"priorityClass,omitempty"`

	// MaxColocatedModels caps how many models the Packing Scheduler may place on the
	// same node alongside this one.
	// +kubebuilder:validation:Minimum=1
	MaxColocatedModels int32 `json:"maxColocatedModels,omitempty"`

	// AllowedRegions constrains scheduling/failover to these regions/clusters (data
	// residency enforcement). Required for RegulatedMultiTenant.
	AllowedRegions []string `json:"allowedRegions,omitempty"`

	// EvalGate configures the pre-traffic-flip canary probe.
	EvalGate EvalGateSpec `json:"evalGate,omitempty"`

	// Resources are the resource requests and limits of the model container,
	// used verbatim. This is what makes Kubernetes (and the NVIDIA device
	// plugin) actually allocate a GPU or MIG slice: the Packing Scheduler's
	// gpuFraction is placement policy, not a reservation. Name the extended
	// resource your cluster exposes, for example "nvidia.com/gpu" or, with
	// the mixed MIG strategy, "nvidia.com/mig-1g.10gb". Set limits equal to
	// requests for every resource (and set cpu and memory) for Guaranteed QoS.
	//
	// A deployment hijacks an idle PausePool pod only when the pool's
	// resources are identical, since a running pod's resources cannot change.
	// Immutable after creation.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// ModelFiles names model files the model server loads from a volume and
	// the signature that must cover them. When set, the files are verified
	// before the server starts and the deployment always runs in a newly
	// created pod, never one taken from a PausePool (a running pod cannot
	// gain the verification step). Requires the manager to be configured
	// with a model signing key. Immutable after creation.
	// +optional
	ModelFiles *ModelFilesSpec `json:"modelFiles,omitempty"`

	// Args are the model container's arguments, passed to its image's
	// entrypoint (for example vLLM's "--model", "--served-model-name" and
	// "--gpu-memory-utilization").
	// +kubebuilder:validation:MaxItems=200
	// +listType=atomic
	// +optional
	Args []string `json:"args,omitempty"`

	// Env are environment variables of the model container. A value is set
	// inline or read from a key of a ConfigMap or Secret in the deployment's
	// namespace. Names starting with AMPHORA_ are reserved.
	// +kubebuilder:validation:MaxItems=100
	// +listType=map
	// +listMapKey=name
	// +optional
	Env []ModelEnvVar `json:"env,omitempty"`

	// Volumes are mounted into the model container: a PersistentVolumeClaim,
	// ConfigMap, Secret or emptyDir (for example a memory-backed /dev/shm).
	// Host paths and other volume types are not allowed.
	// +kubebuilder:validation:MaxItems=20
	// +listType=map
	// +listMapKey=name
	// +optional
	Volumes []ModelVolume `json:"volumes,omitempty"`

	// Rollout moves traffic to a new version gradually. When a Serving
	// deployment's spec changes, the new version is first gated like any
	// release; with Rollout set it then receives a growing share of requests
	// (Steps) instead of all of them at once, and is rolled back if too many
	// of its requests fail. Without Rollout a new version that passes the
	// gate takes all traffic at once.
	// +optional
	Rollout *RolloutSpec `json:"rollout,omitempty"`
}

// ModelEnvVar is an environment variable of the model container: Value, or
// exactly one of ConfigMapKeyRef and SecretKeyRef.
// +kubebuilder:validation:XValidation:rule="(has(self.value) ? 1 : 0) + (has(self.configMapKeyRef) ? 1 : 0) + (has(self.secretKeyRef) ? 1 : 0) <= 1",message="set at most one of value, configMapKeyRef and secretKeyRef"
type ModelEnvVar struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Name string `json:"name"`
	// +optional
	Value string `json:"value,omitempty"`
	// ConfigMapKeyRef reads the value from a ConfigMap of the namespace.
	// +optional
	ConfigMapKeyRef *corev1.ConfigMapKeySelector `json:"configMapKeyRef,omitempty"`
	// SecretKeyRef reads the value from a Secret of the namespace.
	// +optional
	SecretKeyRef *corev1.SecretKeySelector `json:"secretKeyRef,omitempty"`
}

// ModelVolume is a volume mounted into the model container from exactly one
// source.
// +kubebuilder:validation:XValidation:rule="(has(self.persistentVolumeClaim) ? 1 : 0) + (has(self.configMap) ? 1 : 0) + (has(self.secret) ? 1 : 0) + (has(self.emptyDir) ? 1 : 0) == 1",message="set exactly one of persistentVolumeClaim, configMap, secret and emptyDir"
type ModelVolume struct {
	// Name is the volume's name in the pod. Names starting with amphora- are
	// reserved.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`
	// MountPath is where the model container sees it: a clean absolute path.
	// +kubebuilder:validation:MinLength=2
	MountPath string `json:"mountPath"`
	// ReadOnly mounts it read-only. ConfigMaps and Secrets are always
	// read-only.
	// +optional
	ReadOnly bool `json:"readOnly,omitempty"`

	// PersistentVolumeClaim names a claim of the namespace.
	// +optional
	PersistentVolumeClaim string `json:"persistentVolumeClaim,omitempty"`
	// ConfigMap names a ConfigMap of the namespace.
	// +optional
	ConfigMap string `json:"configMap,omitempty"`
	// Secret names a Secret of the namespace.
	// +optional
	Secret string `json:"secret,omitempty"`
	// EmptyDir is scratch space that lives as long as the pod.
	// +optional
	EmptyDir *ModelEmptyDir `json:"emptyDir,omitempty"`
}

// ModelEmptyDir is scratch space for the model container.
type ModelEmptyDir struct {
	// Medium is "" (node disk) or "Memory" (RAM, counted against the
	// container's memory).
	// +kubebuilder:validation:Enum="";Memory
	// +optional
	Medium corev1.StorageMedium `json:"medium,omitempty"`
	// SizeLimit caps its size.
	// +optional
	SizeLimit *resource.Quantity `json:"sizeLimit,omitempty"`
}

// RolloutSpec sets how traffic moves to a new version.
type RolloutSpec struct {
	// Steps are the percentages of requests sent to the new version, in
	// strictly increasing order; after the last step it takes all of them.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=10
	// +kubebuilder:validation:items:Minimum=1
	// +kubebuilder:validation:items:Maximum=99
	// +listType=atomic
	Steps []int32 `json:"steps"`

	// StepSeconds is how long each step lasts. Defaults to 60.
	// +kubebuilder:validation:Minimum=5
	// +kubebuilder:validation:Maximum=86400
	// +optional
	StepSeconds int32 `json:"stepSeconds,omitempty"`

	// MaxErrorPercent is the share of the new version's requests that may
	// fail (a 5xx answer, or no answer) before it is rolled back, measured
	// over the whole rollout. Defaults to 5; 0 rolls back on any failure.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	MaxErrorPercent *int32 `json:"maxErrorPercent,omitempty"`

	// MinRequests is how many requests the new version must answer during a
	// step before the rollout moves on; the step lasts longer until it has.
	// Defaults to 0 (time alone).
	// +kubebuilder:validation:Minimum=0
	// +optional
	MinRequests int64 `json:"minRequests,omitempty"`
}

// RolloutStatus is the state of a rollout in progress.
type RolloutStatus struct {
	// Pod is the new version's pod (status.candidatePod).
	Pod string `json:"pod"`

	// Endpoint is the new version's base URL. The Proxy sends Weight percent
	// of requests there and the rest to status.endpoint.
	Endpoint string `json:"endpoint"`

	// Weight is the percentage of requests sent to Endpoint.
	Weight int32 `json:"weight"`

	// Step is the index of the current step in spec.rollout.steps.
	Step int32 `json:"step"`

	// StepStartedAt is when the current step began.
	StepStartedAt metav1.Time `json:"stepStartedAt"`

	// StepStartRequests is Requests when the current step began.
	// +optional
	StepStartRequests int64 `json:"stepStartRequests,omitempty"`

	// Requests and Errors count the new version's requests, and those that
	// failed, since the rollout began (as the Proxy reports them).
	// +optional
	Requests int64 `json:"requests,omitempty"`
	// +optional
	Errors int64 `json:"errors,omitempty"`

	// ModelFilesDigest, QualityReason and QualityMessage are the new
	// version's gate results, applied when it takes all traffic.
	// +optional
	ModelFilesDigest string `json:"modelFilesDigest,omitempty"`
	// +optional
	QualityReason string `json:"qualityReason,omitempty"`
	// +optional
	QualityMessage string `json:"qualityMessage,omitempty"`
}

// ModelDeploymentStatus defines the observed state of ModelDeployment
type ModelDeploymentStatus struct {
	// ObservedGeneration is the most recent generation reconciled by the controller.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase is a coarse human-readable state (e.g. Pending, Warm, Serving, RolledBack).
	Phase string `json:"phase,omitempty"`

	// EffectivePackingMode records what the Packing Scheduler actually assigned (MIG/TimeSlice/None),
	// so drift from the requested TenancyClass guarantee is observable.
	EffectivePackingMode string `json:"effectivePackingMode,omitempty"`

	// ActivePod names the pod currently serving (or warming up for) this
	// ModelDeployment: hijacked from a matching PausePool, or cold-created
	// when none had an idle pod. Empty until a pod has been assigned.
	ActivePod string `json:"activePod,omitempty"`

	// CandidatePod names the pod of a release in progress: a Serving
	// deployment whose spec changed keeps serving from ActivePod while a
	// pod for the new spec is started beside it and gated. It replaces
	// ActivePod only if it passes; otherwise ActivePod keeps serving.
	// +optional
	CandidatePod string `json:"candidatePod,omitempty"`

	// Rollout is set while a new version that passed the gate receives part
	// of the traffic (spec.rollout).
	// +optional
	Rollout *RolloutStatus `json:"rollout,omitempty"`

	// Endpoint is the base URL (e.g. "http://10.0.0.5:8000") of the pod
	// serving this deployment. Set only while Phase is Serving; the Proxy
	// watches it to learn which models are warm.
	Endpoint string `json:"endpoint,omitempty"`

	// EvalFailures counts consecutive eval-gate failures for this
	// deployment. At the controller's threshold, auto-promotion pauses until
	// an operator approves (circuit breaker).
	EvalFailures int32 `json:"evalFailures,omitempty"`

	// LastEvalFailureTime is when the eval gate last failed for this
	// deployment. The next attempt waits a backoff that doubles with each
	// consecutive failure, so a short outage (for example a node whose pod
	// network is not routed yet) does not use up the attempts before
	// promotion pauses.
	// +optional
	LastEvalFailureTime *metav1.Time `json:"lastEvalFailureTime,omitempty"`

	// ModelFilesDigest is the root digest ("sha256:<hex>") of the model files
	// the active pod verified against spec.modelFiles' signature: a digest
	// over every file's digest, as the signature records it. Empty until
	// verification passes for the active pod.
	// +optional
	ModelFilesDigest string `json:"modelFilesDigest,omitempty"`

	// Conditions surfaces gate outcomes, e.g. QualityVerified=False with
	// reason LatencyOnly while only the default latency probe runs. Ready says
	// whether the deployment receives traffic and, if not, why (reasons such as
	// NoNodeFits, Evicted, PodFailed, ImageNotVerified, Warming; the message
	// gives the details).
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:deprecatedversion:warning="amphora.amphora.sh/v1alpha1 is deprecated; use amphora.amphora.sh/v1beta1 (same fields)"
//+kubebuilder:printcolumn:name="Tenancy",type=string,JSONPath=`.spec.tenancyClass`
//+kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
//+kubebuilder:printcolumn:name="Packing",type=string,JSONPath=`.status.effectivePackingMode`
//+kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`

// ModelDeployment is the Schema for the modeldeployments API
type ModelDeployment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ModelDeploymentSpec   `json:"spec,omitempty"`
	Status ModelDeploymentStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// ModelDeploymentList contains a list of ModelDeployment
type ModelDeploymentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ModelDeployment `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ModelDeployment{}, &ModelDeploymentList{})
}
