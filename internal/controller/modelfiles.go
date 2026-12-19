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

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	amphorav1alpha1 "github.com/ramin-fazli/amphora/api/v1alpha1"
	"github.com/ramin-fazli/amphora/internal/modelverify"
)

// ModelVerifyConfig turns on verification of spec.modelFiles: every serving
// pod for such a deployment gets an init container that checks the files
// against their OpenSSF Model Signing signature (cmd/modelverify) before
// the model server starts. Without it, a deployment that names model files
// is rejected rather than run unverified.
type ModelVerifyConfig struct {
	// Image is the modelverify image the init container runs.
	Image string
	// Policy names the signers model signatures may be made by.
	Policy modelverify.Policy
	// AllowRemoteCode lets model servers run code shipped with verified
	// model files: settings that turn on remote code are accepted and the
	// verification step accepts Python files in the model folder (and
	// reports how many, for the audit record). Off, both are refused.
	AllowRemoteCode bool
}

const (
	conditionModelFilesVerified = "ModelFilesVerified"

	reasonModelFilesVerified       = "SignatureVerified"
	reasonModelFilesRefused        = "ModelFilesRefused"
	reasonModelFilesInvalid        = "InvalidModelFiles"
	reasonModelVerifyNotConfigured = "ModelVerificationNotConfigured"
	reasonModelVerifyError         = "VerificationError"
	reasonModelVerifyMissing       = "VerificationStepMissing"

	modelVerifyContainer = "amphora-modelverify"
	modelFilesVolume     = "amphora-model-files"
	// modelVolumeRoot is where the init container mounts the whole volume.
	modelVolumeRoot     = "/amphora/model-volume"
	modelSigningKeyEnv  = "AMPHORA_MODEL_SIGNING_KEY"
	modelSigningPolicy  = "AMPHORA_MODEL_SIGNING_POLICY"
	defaultModelMount   = "/models"
	terminationLogPath  = "/dev/termination-log"
	exitModelRefused    = 1
	auditDecisionPass   = "pass"
	auditDecisionRefuse = "refuse"
)

// modelRefusedRetry is how long a deployment whose files were refused waits
// before a new pod verifies them again (they may have been repaired or
// re-signed). A variable so tests can shorten it.
var modelRefusedRetry = 5 * time.Minute

var modelFileVerifications = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: metricsNamespace,
	Subsystem: metricsSubsystem,
	Name:      "model_file_verifications_total",
	Help:      "Results of model-file signature checks run by serving pods, by reason.",
}, []string{"reason"})

func init() {
	ctrlmetrics.Registry.MustRegister(modelFileVerifications)
}

// ValidateModelFiles checks spec.modelFiles' paths: clean, relative to the
// volume root, and the signature outside the model directory (otherwise it
// would be an unsigned file in it).
func ValidateModelFiles(mf *amphorav1alpha1.ModelFilesSpec) error {
	if mf == nil {
		return nil
	}
	var errs []error
	if mf.PersistentVolumeClaim == "" {
		errs = append(errs, errors.New("spec.modelFiles.persistentVolumeClaim is required"))
	}
	if !cleanRelPath(mf.Path) {
		errs = append(errs, fmt.Errorf("spec.modelFiles.path %q must be a clean path relative to the volume root", mf.Path))
	}
	if !cleanRelPath(mf.SignaturePath) {
		errs = append(errs, fmt.Errorf("spec.modelFiles.signaturePath %q must be a clean path relative to the volume root",
			mf.SignaturePath))
	} else if mf.SignaturePath == mf.Path || strings.HasPrefix(mf.SignaturePath, mf.Path+"/") {
		errs = append(errs, errors.New("spec.modelFiles.signaturePath must be outside spec.modelFiles.path"))
	}
	if mp := mf.MountPath; mp != "" && (!path.IsAbs(mp) || path.Clean(mp) != mp || mp == "/") {
		errs = append(errs, fmt.Errorf("spec.modelFiles.mountPath %q must be a clean absolute path other than /", mp))
	}
	return errors.Join(errs...)
}

func cleanRelPath(p string) bool {
	return p != "" && p != "." && !path.IsAbs(p) && path.Clean(p) == p && p != ".." &&
		!strings.HasPrefix(p, "../")
}

func modelMountPath(mf *amphorav1alpha1.ModelFilesSpec) string {
	if mf.MountPath != "" {
		return mf.MountPath
	}
	return defaultModelMount
}

// addModelVerification adds the volume, the verifying init container and
// the model container's read-only mount for md.Spec.ModelFiles to pod. The
// model container sees only the model directory (not the signature) and
// cannot start until the init container has verified it.
func (c *ModelVerifyConfig) addModelVerification(pod *corev1.Pod, md *amphorav1alpha1.ModelDeployment) {
	mf := md.Spec.ModelFiles
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
		Name: modelFilesVolume,
		VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
			ClaimName: mf.PersistentVolumeClaim, ReadOnly: true,
		}},
	})
	pod.Spec.InitContainers = append(pod.Spec.InitContainers, c.InitContainer(modelFilesVolume, mf.Path, mf.SignaturePath))
	model := &pod.Spec.Containers[0]
	model.VolumeMounts = append(model.VolumeMounts, corev1.VolumeMount{
		Name: modelFilesVolume, MountPath: modelMountPath(mf), SubPath: mf.Path, ReadOnly: true,
	})
}

// ModelVerifyContainer is the name of the init container that verifies a
// pod's model files.
const ModelVerifyContainer = modelVerifyContainer

// InitContainer is the init container that verifies the model directory
// modelPath of the pod volume volume against the signature signaturePath
// (both relative to the volume root). It mounts the whole volume read-only
// and exits 0 when the files match, 1 when they do not.
func (c *ModelVerifyConfig) InitContainer(volume, modelPath, signaturePath string) corev1.Container {
	// Requests equal limits so the init container does not lower the pod's
	// QoS class below Guaranteed.
	yes, no := true, false
	verifierResources := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("1"),
		corev1.ResourceMemory: resource.MustParse("256Mi"),
	}
	trustFlag, trust := c.trustEnv()
	args := []string{
		"-model-dir", path.Join(modelVolumeRoot, modelPath),
		"-signature", path.Join(modelVolumeRoot, signaturePath),
		trustFlag, trust.Name,
		"-termination-log", terminationLogPath,
	}
	if c.AllowRemoteCode {
		// Only added when allowed, so the step is unchanged (and an earlier
		// verifier image still runs it) otherwise.
		args = append(args, "-allow-remote-code")
	}
	return corev1.Container{
		Name:                     modelVerifyContainer,
		Image:                    c.Image,
		Args:                     args,
		Env:                      []corev1.EnvVar{trust},
		VolumeMounts:             []corev1.VolumeMount{{Name: volume, MountPath: modelVolumeRoot, ReadOnly: true}},
		Resources:                corev1.ResourceRequirements{Requests: verifierResources, Limits: verifierResources},
		TerminationMessagePath:   terminationLogPath,
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot:             &yes,
			AllowPrivilegeEscalation: &no,
			ReadOnlyRootFilesystem:   &yes,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}
}

// trustEnv returns the verification step's flag and environment variable
// naming the trusted signers. A single key is passed as before signer
// policies existed, so pods gated by an earlier version still match the step
// and an earlier verifier image still runs it.
func (c *ModelVerifyConfig) trustEnv() (string, corev1.EnvVar) {
	p := c.Policy
	if len(p.PublicKeys) == 1 && p.CertificateRoots == "" && p.Keyless == nil {
		return "-public-key-env", corev1.EnvVar{Name: modelSigningKeyEnv, Value: p.PublicKeys[0]}
	}
	// A struct of strings and a JSON message always marshals.
	b, _ := json.Marshal(p)
	return "-policy-env", corev1.EnvVar{Name: modelSigningPolicy, Value: string(b)}
}

// MatchesInitContainer reports whether got is exactly the verification step
// InitContainer builds for the same files, apart from the image pull policy
// and resources (which cluster defaulting may set).
func (c *ModelVerifyConfig) MatchesInitContainer(got corev1.Container, volume, modelPath, signaturePath string) bool {
	want := c.InitContainer(volume, modelPath, signaturePath)
	got.ImagePullPolicy, got.Resources = want.ImagePullPolicy, want.Resources
	return equality.Semantic.DeepEqual(got, want)
}

// CheckModelPaths checks a model directory and its signature, both relative
// to a volume root: clean, inside the volume, and the signature outside the
// model directory (otherwise it would be an unsigned file in it).
func CheckModelPaths(modelPath, signaturePath string) error {
	var errs []error
	if !cleanRelPath(modelPath) {
		errs = append(errs, fmt.Errorf("model path %q must be a clean path relative to the volume root", modelPath))
	}
	if !cleanRelPath(signaturePath) {
		errs = append(errs, fmt.Errorf("signature path %q must be a clean path relative to the volume root",
			signaturePath))
	} else if signaturePath == modelPath || strings.HasPrefix(signaturePath, modelPath+"/") {
		errs = append(errs, errors.New("the signature must be outside the model directory"))
	}
	return errors.Join(errs...)
}

// ensureVerifiable runs before md is placed: its image must have passed
// verification (when on) and its model files, if any, must be verifiable.
func (r *ModelDeploymentReconciler) ensureVerifiable(ctx context.Context, md *amphorav1alpha1.ModelDeployment,
	model string) (ctrl.Result, bool, error) {
	if res, stop, err := r.ensureImageVerified(ctx, md, model); stop || err != nil {
		return res, stop, err
	}
	return r.ensureModelFilesAllowed(ctx, md, model)
}

// ensureModelFilesAllowed runs before md is placed. It stops reconcile when
// md names model files that cannot be verified (invalid paths, verification
// not configured) or whose files were refused recently.
func (r *ModelDeploymentReconciler) ensureModelFilesAllowed(ctx context.Context, md *amphorav1alpha1.ModelDeployment,
	model string) (ctrl.Result, bool, error) {
	mf := md.Spec.ModelFiles
	if mf == nil {
		return ctrl.Result{}, false, nil
	}
	var reason string
	var cause error
	switch {
	case ValidateModelFiles(mf) != nil:
		reason, cause = reasonModelFilesInvalid, ValidateModelFiles(mf)
	case r.ModelVerify == nil:
		reason = reasonModelVerifyNotConfigured
		cause = errors.New("modelFiles is set but the manager trusts no model signer, so the files cannot be verified")
	default:
		c := meta.FindStatusCondition(md.Status.Conditions, conditionModelFilesVerified)
		if c == nil || c.Status != metav1.ConditionFalse || c.Reason != reasonModelFilesRefused ||
			c.ObservedGeneration != md.Generation {
			return ctrl.Result{}, false, nil
		}
		wait := modelRefusedRetry - time.Since(c.LastTransitionTime.Time)
		if wait <= 0 {
			return ctrl.Result{}, false, nil // retry with a fresh pod
		}
		return ctrl.Result{RequeueAfter: wait}, true, nil
	}
	if err := r.deleteOwnedPods(ctx, md); err != nil {
		return ctrl.Result{}, true, err
	}
	r.releasePlacements(model)
	md.Status.ActivePod = ""
	md.Status.ModelFilesDigest = ""
	meta.SetStatusCondition(&md.Status.Conditions, metav1.Condition{
		Type: conditionModelFilesVerified, Status: metav1.ConditionFalse, Reason: reason,
		Message: cause.Error(), ObservedGeneration: md.Generation,
	})
	res, err := r.recordOutcome(ctx, md, PhaseRejected, "", cause)
	return res, true, err
}

// verifyReport is the JSON line cmd/modelverify writes.
type verifyReport struct {
	Result string `json:"result"`
	Model  string `json:"model"`
	Digest string `json:"digest"`
	Files  int    `json:"files"`
	Signer string `json:"signer"`
	Error  string `json:"error"`
	// CodeFiles is how many Python files the folder held (only when the
	// operator allows them; otherwise the step refuses such a folder).
	CodeFiles int `json:"codeFiles"`
}

// checkModelFiles reads the result of pod's verification step, before the
// eval gate. Until the step has passed the model container cannot start, so
// the pod is not Ready and the gate keeps md Warming. A refusal removes the
// pod and rejects md until modelRefusedRetry has passed.
func (r *ModelDeploymentReconciler) checkModelFiles(ctx context.Context, md *amphorav1alpha1.ModelDeployment,
	model string, pod *corev1.Pod) (ctrl.Result, bool, error) {
	if md.Spec.ModelFiles == nil {
		return ctrl.Result{}, false, nil
	}
	if !hasInitContainer(pod, modelVerifyContainer) {
		// Never let a pod without the verification step serve these files.
		modelFileVerifications.WithLabelValues(reasonModelVerifyMissing).Inc()
		if err := r.Delete(ctx, pod, client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, true, err
		}
		md.Status.ActivePod = ""
		res, err := r.recordOutcome(ctx, md, PhasePending, "",
			fmt.Errorf("pod %s has no model verification step; replacing it", pod.Name))
		if err != nil {
			return res, true, err
		}
		return ctrl.Result{RequeueAfter: requeueShortly}, true, nil
	}

	term := lastVerifyTermination(pod)
	if term == nil {
		return ctrl.Result{}, false, nil // still verifying
	}
	rep := parseVerifyReport(term)
	switch term.ExitCode {
	case 0:
		digest := "sha256:" + rep.Digest
		if md.Status.ModelFilesDigest == digest && isModelFilesVerified(md) {
			return ctrl.Result{}, false, nil
		}
		modelFileVerifications.WithLabelValues(reasonModelFilesVerified).Inc()
		md.Status.ModelFilesDigest = digest
		meta.SetStatusCondition(&md.Status.Conditions, metav1.Condition{
			Type: conditionModelFilesVerified, Status: metav1.ConditionTrue, Reason: reasonModelFilesVerified,
			Message:            verifiedMessage(rep, digest),
			ObservedGeneration: md.Generation,
		})
		ev := auditEvent(md, auditKindModelFiles, auditDecisionPass, reasonModelFilesVerified)
		ev.Details[auditDetailPod] = pod.Name
		ev.Details[auditDetailModelDigest] = digest
		if rep.Signer != "" {
			ev.Details[auditDetailModelSigner] = rep.Signer
		}
		if rep.CodeFiles > 0 {
			ev.Details[auditDetailCodeFiles] = strconv.Itoa(rep.CodeFiles)
		}
		r.recordDecision(ctx, md, ev)
		// Persisted with the phase the eval gate records next.
		return ctrl.Result{}, false, nil

	case exitModelRefused:
		modelFileVerifications.WithLabelValues(reasonModelFilesRefused).Inc()
		msg := truncate("model files refused: "+rep.Error, auditMessageMax)
		log.FromContext(ctx).Info("model files do not match their signature; the model will not run",
			"model", model, "pod", pod.Name, "error", rep.Error)
		ev := auditEvent(md, auditKindModelFiles, auditDecisionRefuse, reasonModelFilesRefused)
		ev.Details[auditDetailPod] = pod.Name
		ev.Details[auditDetailMessage] = msg
		r.recordDecision(ctx, md, ev)
		if err := r.deleteOwnedPods(ctx, md); err != nil {
			return ctrl.Result{}, true, err
		}
		r.releasePlacements(model)
		md.Status.ActivePod = ""
		md.Status.ModelFilesDigest = ""
		// Remove first so LastTransitionTime marks this refusal, not an
		// earlier one: it times the retry.
		meta.RemoveStatusCondition(&md.Status.Conditions, conditionModelFilesVerified)
		meta.SetStatusCondition(&md.Status.Conditions, metav1.Condition{
			Type: conditionModelFilesVerified, Status: metav1.ConditionFalse, Reason: reasonModelFilesRefused,
			Message: msg, ObservedGeneration: md.Generation,
		})
		if res, err := r.recordOutcome(ctx, md, PhaseRejected, "", errors.New(msg)); err != nil {
			return res, true, err
		}
		return ctrl.Result{RequeueAfter: modelRefusedRetry}, true, nil

	default:
		// The check could not run (unreadable volume, killed): the kubelet
		// retries the init container; nothing starts meanwhile.
		meta.SetStatusCondition(&md.Status.Conditions, metav1.Condition{
			Type: conditionModelFilesVerified, Status: metav1.ConditionFalse, Reason: reasonModelVerifyError,
			Message:            truncate(fmt.Sprintf("verification exited %d: %s", term.ExitCode, rep.Error), auditMessageMax),
			ObservedGeneration: md.Generation,
		})
		return ctrl.Result{}, false, nil
	}
}

// verifiedMessage is the ModelFilesVerified message for a passed check.
func verifiedMessage(rep verifyReport, digest string) string {
	msg := fmt.Sprintf("%d files of model %q match the signature (%s)", rep.Files, rep.Model, digest)
	if rep.Signer != "" {
		msg += ", signed by " + rep.Signer
	}
	return msg
}

// parseVerifyReport reads the verification step's report from its
// termination message; an unparsable message becomes the error text.
func parseVerifyReport(term *corev1.ContainerStateTerminated) verifyReport {
	var rep verifyReport
	if json.Unmarshal([]byte(term.Message), &rep) != nil {
		rep.Error = strings.TrimSpace(term.Message)
	}
	return rep
}

func isModelFilesVerified(md *amphorav1alpha1.ModelDeployment) bool {
	c := meta.FindStatusCondition(md.Status.Conditions, conditionModelFilesVerified)
	return c != nil && c.Status == metav1.ConditionTrue && c.ObservedGeneration == md.Generation
}

func hasInitContainer(pod *corev1.Pod, name string) bool {
	for _, c := range pod.Spec.InitContainers {
		if c.Name == name {
			return true
		}
	}
	return false
}

// lastVerifyTermination returns how the verification step last finished:
// its current state if it has terminated, else its previous run's (it is
// being restarted after a failure). Nil means it has not finished yet.
func lastVerifyTermination(pod *corev1.Pod) *corev1.ContainerStateTerminated {
	for _, s := range pod.Status.InitContainerStatuses {
		if s.Name != modelVerifyContainer {
			continue
		}
		if s.State.Terminated != nil {
			return s.State.Terminated
		}
		return s.LastTerminationState.Terminated
	}
	return nil
}
