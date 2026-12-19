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
	"fmt"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/ramin-fazli/amphora/internal/audit"
)

// Names shared with the pod gate (internal/webhook), which adds the
// verification step to pods in enforced namespaces that declare model files.
const (
	// GateLabel on a namespace, set to GateEnforce, puts its pods under
	// the pod gate.
	GateLabel   = "amphora.amphora.sh/gate"
	GateEnforce = "enforce"
	// ModelVolumeAnnotation, ModelPathAnnotation and
	// ModelSignatureAnnotation declare a pod's model files: a volume of the
	// pod, the model directory and its signature (relative to the volume).
	ModelVolumeAnnotation    = "amphora.amphora.sh/model-volume"
	ModelPathAnnotation      = "amphora.amphora.sh/model-path"
	ModelSignatureAnnotation = "amphora.amphora.sh/model-signature"
	// ModelFilesRecordedAnnotation holds the container ID of the last run
	// of a gated pod's verification step that was added to the audit
	// record, so each run is recorded once, across manager restarts.
	ModelFilesRecordedAnnotation = "amphora.amphora.sh/model-files-recorded"

	auditDetailOwner      = "owner"
	auditDetailModelFiles = "modelFiles"
	auditDetailExitCode   = "exitCode"
	auditDecisionError    = "error"
)

//+kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch

// GatedModelFilesReconciler adds the outcome of every run of the model-file
// verification step in gated pods (pods in enforced namespaces that
// declare model files, see the pod gate) to the audit record: pass with the
// files' digest, refuse, or error. A run is recorded only when the step is
// exactly the one the gate adds for the declared files, so a pod cannot put
// a result of its own in the record.
type GatedModelFilesReconciler struct {
	client.Client
	ModelVerify *ModelVerifyConfig
	Audit       DecisionRecorder
}

// SetupWithManager watches pods that declare model files.
func (r *GatedModelFilesReconciler) SetupWithManager(mgr ctrl.Manager) error {
	declares := predicate.NewPredicateFuncs(func(o client.Object) bool {
		_, ok := o.GetAnnotations()[ModelVolumeAnnotation]
		return ok
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("gated-model-files").
		For(&corev1.Pod{}, builder.WithPredicates(declares, predicate.Funcs{
			DeleteFunc: func(event.DeleteEvent) bool { return false },
		})).
		Complete(r)
}

// Reconcile records the step's latest finished run, if not yet recorded.
func (r *GatedModelFilesReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var pod corev1.Pod
	if err := r.Get(ctx, req.NamespacedName, &pod); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	step, ok := r.gateStep(&pod)
	if !ok {
		return ctrl.Result{}, nil
	}
	term := lastVerifyTermination(&pod)
	if term == nil || term.ContainerID == "" || pod.Annotations[ModelFilesRecordedAnnotation] == term.ContainerID {
		return ctrl.Result{}, nil
	}
	var ns corev1.Namespace
	if err := r.Get(ctx, types.NamespacedName{Name: pod.Namespace}, &ns); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if ns.Labels[GateLabel] != GateEnforce {
		return ctrl.Result{}, nil // the gate did not add this step
	}

	ev := gatedModelFilesEvent(&pod, step, term)
	modelFileVerifications.WithLabelValues(ev.Reason).Inc()
	if err := r.Audit.Record(ev); err != nil {
		auditRecordFailures.WithLabelValues(ev.Kind).Inc()
		return ctrl.Result{}, fmt.Errorf("adding the model file check of pod %s to the audit record: %w", req, err)
	}
	log.FromContext(ctx).Info("model file check of a gated pod recorded", "pod", req.NamespacedName,
		"decision", ev.Decision, "digest", ev.Details[auditDetailModelDigest])

	patch := client.MergeFrom(pod.DeepCopy())
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[ModelFilesRecordedAnnotation] = term.ContainerID
	if err := r.Patch(ctx, &pod, patch); err != nil && !apierrors.IsNotFound(err) {
		// The entry is queued; recording it again after a retry is harmless.
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// gateStep returns the declared model files if pod's verification step is
// exactly the one the gate adds for them.
func (r *GatedModelFilesReconciler) gateStep(pod *corev1.Pod) (string, bool) {
	vol := pod.Annotations[ModelVolumeAnnotation]
	dir := pod.Annotations[ModelPathAnnotation]
	sig := pod.Annotations[ModelSignatureAnnotation]
	if vol == "" || dir == "" || sig == "" {
		return "", false
	}
	for _, c := range pod.Spec.InitContainers {
		if c.Name == modelVerifyContainer {
			return vol + ":" + dir, r.ModelVerify.MatchesInitContainer(c, vol, dir, sig)
		}
	}
	return "", false
}

func gatedModelFilesEvent(pod *corev1.Pod, files string, term *corev1.ContainerStateTerminated) audit.Event {
	rep := parseVerifyReport(term)
	ev := audit.Event{
		Kind:    auditKindModelFiles,
		Subject: pod.Namespace + "/" + pod.Name,
		Actor:   auditActorController,
		Details: map[string]string{
			auditDetailModelFiles: files,
			auditDetailExitCode:   strconv.Itoa(int(term.ExitCode)),
		},
	}
	if pod.Spec.NodeName != "" {
		ev.Details[auditDetailNode] = pod.Spec.NodeName
	}
	for _, o := range pod.OwnerReferences {
		if o.Controller != nil && *o.Controller {
			ev.Details[auditDetailOwner] = o.Kind + "/" + o.Name
		}
	}
	switch term.ExitCode {
	case 0:
		if rep.Digest == "" {
			ev.Decision, ev.Reason = auditDecisionError, reasonModelVerifyError
			ev.Details[auditDetailMessage] = "the check passed but reported no digest"
			break
		}
		ev.Decision, ev.Reason = auditDecisionPass, reasonModelFilesVerified
		ev.Details[auditDetailModelDigest] = "sha256:" + rep.Digest
		if rep.Signer != "" {
			ev.Details[auditDetailModelSigner] = rep.Signer
		}
		if rep.CodeFiles > 0 {
			ev.Details[auditDetailCodeFiles] = strconv.Itoa(rep.CodeFiles)
		}
	case exitModelRefused:
		ev.Decision, ev.Reason = auditDecisionRefuse, reasonModelFilesRefused
		ev.Details[auditDetailMessage] = truncate(rep.Error, auditMessageMax)
	default:
		ev.Decision, ev.Reason = auditDecisionError, reasonModelVerifyError
		ev.Details[auditDetailMessage] = truncate(rep.Error, auditMessageMax)
	}
	return ev
}
