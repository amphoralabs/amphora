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

package audit

// Kinds of entry Amphora's components write. The components and the
// reports that read the record share these names.
const (
	// KindAccess is one proxy request decision (Subject: the model).
	KindAccess = "access"
	// KindPodAdmission is one pod gate decision (Subject: the pod).
	KindPodAdmission = "pod.admission"
	// KindDeploymentPhase is a phase change of a ModelDeployment; a change to
	// Serving with reason ReasonEvalGatePassed is a promotion.
	KindDeploymentPhase = "deployment.phase"
	// KindDeploymentRelease is a decision about a new version of a serving
	// deployment: a failed release or a change of its share of traffic.
	KindDeploymentRelease = "deployment.release"
	// KindDeploymentApproval is an operator's approval of a paused promotion.
	KindDeploymentApproval = "deployment.approval"
	// KindImageVerification is a passed image signature check.
	KindImageVerification = "image.verification"
	// KindModelFilesVerification is a model file check.
	KindModelFilesVerification = "model-files.verification"

	// ReasonEvalGatePassed marks a promotion to Serving.
	ReasonEvalGatePassed = "EvalGatePassed"

	// DecisionReleaseComplete, on a KindDeploymentRelease entry, marks the
	// moment a new version took all requests and the one it replaces
	// (DetailReplaces) stopped serving.
	DecisionReleaseComplete = "complete"
	// PhaseDeleted, as the Decision of a KindDeploymentPhase entry, marks the
	// deletion of a ModelDeployment: nothing of it serves after this entry.
	PhaseDeleted = "Deleted"
)

// Details of entries that reports read.
const (
	DetailGeneration       = "generation"
	DetailImage            = "image"
	DetailPod              = "pod"
	DetailFrom             = "from"
	DetailReplaces         = "replaces"
	DetailCandidate        = "candidate"
	DetailQuality          = "quality"
	DetailModelFilesDigest = "modelFilesDigest"
	DetailModelSigner      = "modelSigner"
	// DetailModelCodeFiles is how many Python files verified model files
	// held, set only when the operator allows model servers to run them.
	DetailModelCodeFiles = "modelCodeFiles"
	DetailChecker        = "checker"
	DetailCheckerSummary = "checkerSummary"
	DetailMessage        = "message"
	// DetailApprovedBy is the Kubernetes account that approved a paused
	// promotion.
	DetailApprovedBy   = "approvedBy"
	DetailWeight       = "weight"
	DetailStatus       = "status"
	DetailTenantSource = "tenantSource"
	// DetailGateway is the certificate name of the gateway that passed on
	// the tenant's certificate (tenant source TenantSourceGatewayCertificate).
	DetailGateway = "gateway"
	// DetailPools names the InferencePools of a model Amphora does not run
	// that an approved gateway request may reach.
	DetailPools = "pools"
	DetailNode  = "node"
	// DetailRegion is the topology.kubernetes.io/region label of the node a
	// promoted pod runs on ("" when the node has none).
	DetailRegion = "region"
	// DetailPackingMode is how a promoted pod shares its GPU.
	DetailPackingMode  = "packingMode"
	DetailTenancyClass = "tenancyClass"
)

// Values of DetailTenantSource on access entries.
const (
	// TenantSourceAsserted: the tenant is only the client's own header.
	TenantSourceAsserted = "asserted"
	// TenantSourceCertificate: the proxy verified the client certificate.
	TenantSourceCertificate = "certificate"
	// TenantSourceGatewayCertificate: a gateway verified the client
	// certificate and passed it on; the proxy verified the gateway's.
	TenantSourceGatewayCertificate = "gateway-certificate"
	// TenantSourceOIDC: the proxy verified the client's OpenID Connect
	// bearer token and took the tenant from one of its claims.
	TenantSourceOIDC = "oidc"
)
