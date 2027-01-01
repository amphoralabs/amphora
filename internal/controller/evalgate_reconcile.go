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
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
	"github.com/amphoralabs/amphora/internal/scheduler"
)

// runEvalGate gates promotion of md's active pod to Serving.
// A pod that is not Ready yet is waited on (Warming), not failed — the
// deadline applies to probing a live pod, not to pod startup. A failed or
// timed-out probe fails closed: the pod is deleted (rollback), the failure
// is counted, and at evalFailureThreshold promotion pauses for approval.
func (r *ModelDeploymentReconciler) runEvalGate(ctx context.Context, md *amphorav1beta1.ModelDeployment, placement scheduler.Placement) (ctrl.Result, error) {
	class := string(md.Spec.TenancyClass)

	if md.Status.EvalFailures >= evalFailureThreshold {
		if md.Annotations[ApprovePromotionAnnotation] != labelValueTrue {
			evalGateResults.WithLabelValues("paused", class).Inc()
			return r.recordOutcome(ctx, md, PhasePromotionPaused, string(placement.Mode), errors.New("eval gate failure threshold reached; awaiting approval"))
		}
		if err := r.consumeApproval(ctx, md); err != nil {
			return ctrl.Result{}, err
		}
	}

	var pod corev1.Pod
	if err := r.Get(ctx, client.ObjectKey{Namespace: md.Namespace, Name: md.Status.ActivePod}, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{RequeueAfter: requeueShortly}, nil
		}
		return ctrl.Result{}, err
	}
	if isTerminal(&pod) {
		// The pod finished instead of starting (typically the kubelet rejected
		// it because a requested resource was unavailable). This is a capacity
		// problem, not a quality failure, so it does not count towards the
		// circuit breaker. Keep it as evidence for the backoff window, then
		// remove it so the next reconcile creates a fresh one.
		if rem := failedPodBackoffRemaining(&pod); rem > 0 {
			res, err := r.recordOutcome(ctx, md, PhasePending, string(placement.Mode),
				&podBackoffError{message: podFailureMessage(&pod)})
			if err != nil {
				return res, err
			}
			return ctrl.Result{RequeueAfter: rem}, nil
		}
		if delErr := r.Delete(ctx, &pod, client.GracePeriodSeconds(0)); delErr != nil && !apierrors.IsNotFound(delErr) {
			return ctrl.Result{}, delErr
		}
		md.Status.ActivePod = ""
		res, err := r.recordOutcome(ctx, md, PhasePending, string(placement.Mode),
			&podBackoffError{message: podFailureMessage(&pod)})
		if err != nil {
			return res, err
		}
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	// Model files must have passed verification before anything else.
	if res, stop, err := r.checkModelFiles(ctx, md, md.Namespace+"/"+md.Name, &pod); stop || err != nil {
		return res, err
	}
	if !pod.DeletionTimestamp.IsZero() || !podReady(&pod) {
		res, err := r.recordOutcome(ctx, md, PhaseWarming, string(placement.Mode), nil)
		if err != nil {
			return res, err
		}
		return ctrl.Result{RequeueAfter: evalRetryInterval * time.Second}, nil
	}
	if r.EvalProber == nil {
		return ctrl.Result{}, errors.New("eval gate requires an EvalProber; refusing to promote without one")
	}

	base, q, gateErr := r.probeAndCheck(ctx, md, &pod)
	if gateErr != nil {
		return r.failGate(ctx, md, &pod, placement, gateErr, q.failReason)
	}

	evalGateResults.WithLabelValues("pass", class).Inc()
	if err := r.recordPromotion(ctx, md, placement.NodeID, string(placement.Mode), base.URL, q.reason,
		q.details); err != nil {
		return r.withholdPromotion(ctx, md, placement, err)
	}
	md.Status.EvalFailures = 0
	if q.reason != reasonLatencyOnly {
		meta.SetStatusCondition(&md.Status.Conditions, metav1.Condition{
			Type: conditionQualityVerified, Status: metav1.ConditionTrue, Reason: q.reason,
			Message: truncate(strings.Join(q.messages, "; "), 1024), ObservedGeneration: md.Generation,
		})
	} else {
		// Without a canary set only the latency probe ran: say so instead
		// of implying quality was checked.
		meta.SetStatusCondition(&md.Status.Conditions, metav1.Condition{
			Type: conditionQualityVerified, Status: metav1.ConditionFalse, Reason: reasonLatencyOnly,
			Message: "only the default latency probe ran; output quality unverified", ObservedGeneration: md.Generation,
		})
	}
	md.Status.Endpoint = base.URL
	return r.recordOutcome(ctx, md, PhaseServing, string(placement.Mode), nil)
}

// withholdPromotion keeps a pod that passed the eval gate out of traffic
// because its promotion could not be written to the audit record. The pod is
// kept (it is not at fault) and the gate is re-run shortly; models already
// Serving are not affected.
func (r *ModelDeploymentReconciler) withholdPromotion(ctx context.Context, md *amphorav1beta1.ModelDeployment, placement scheduler.Placement, auditErr error) (ctrl.Result, error) {
	log.FromContext(ctx).Error(auditErr, "promotion withheld: it could not be written to the audit record", "model", md.Name)
	meta.SetStatusCondition(&md.Status.Conditions, metav1.Condition{
		Type: conditionPromotionRecorded, Status: metav1.ConditionFalse, Reason: reasonAuditUnavailable,
		Message: truncate(auditErr.Error(), 256), ObservedGeneration: md.Generation,
	})
	res, err := r.recordOutcome(ctx, md, PhaseWarming, string(placement.Mode), auditErr)
	if err != nil {
		return res, err
	}
	// Queued, so the record shows the promotion above did not take effect.
	withheld := auditEvent(md, auditKindPhase, PhaseWarming, reasonAuditUnavailable)
	withheld.Details[auditDetailPod] = md.Status.ActivePod
	withheld.Details[auditDetailMessage] = truncate(auditErr.Error(), auditMessageMax)
	r.recordDecision(ctx, md, withheld)
	return ctrl.Result{RequeueAfter: auditRetryInterval}, nil
}

// patchMetadata sends only what change does to md's metadata, and fails if md
// changed meanwhile. Writing the whole object back would rewrite a resource
// count stored as a number (nvidia.com/gpu: 1) as the string "1", which the
// API server refuses as a change of the immutable spec.resources.
func (r *ModelDeploymentReconciler) patchMetadata(ctx context.Context, md *amphorav1beta1.ModelDeployment, change func()) error {
	patch := client.MergeFromWithOptions(md.DeepCopy(), client.MergeFromWithOptimisticLock{})
	change()
	return r.Patch(ctx, md, patch)
}

// consumeApproval removes an operator's approve-promotion annotation,
// records it with the account that set it, and resets the failure count.
func (r *ModelDeploymentReconciler) consumeApproval(ctx context.Context, md *amphorav1beta1.ModelDeployment) error {
	status := md.Status.DeepCopy()
	approvedBy := md.Annotations[ApprovedByAnnotation]
	if err := r.patchMetadata(ctx, md, func() {
		delete(md.Annotations, ApprovePromotionAnnotation)
		delete(md.Annotations, ApprovedByAnnotation)
	}); err != nil {
		return err
	}
	md.Status = *status // the patch returns the stored status, not the one being built
	approval := auditEvent(md, auditKindApproval, "allow", ApprovePromotionAnnotation)
	approval.Details[auditDetailEvalFailures] = fmt.Sprint(md.Status.EvalFailures)
	if approvedBy != "" {
		approval.Details[auditDetailApprovedBy] = truncate(approvedBy, auditMessageMax)
	}
	r.recordDecision(ctx, md, approval)
	md.Status.EvalFailures = 0
	return nil
}

// probeAndCheck runs the gate's health probe (within timeoutMillis) and
// then md's quality checks against pod, returning where the pod is reached.
func (r *ModelDeploymentReconciler) probeAndCheck(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	pod *corev1.Pod) (PodTarget, quality, error) {
	timeout := time.Duration(md.Spec.EvalGate.TimeoutMillis) * time.Millisecond
	if timeout <= 0 {
		timeout = 150 * time.Millisecond
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	base := r.podTarget(pod, md.Namespace, probePortFor(md))
	if err := r.EvalProber.Probe(probeCtx, PodTarget{URL: base.URL + probePath, ServerName: base.ServerName}); err != nil {
		return base, quality{}, err
	}
	q, err := r.runQualityChecks(ctx, md, base)
	return base, q, err
}

// quality is the outcome of md's quality checks: reason is the
// QualityVerified reason of a pass (reasonLatencyOnly when none ran),
// failReason that of a failure.
type quality struct {
	reason, failReason string
	messages           []string
	details            map[string]string
}

// runQualityChecks runs md's canaries and then its checker, each within its
// own budget.
func (r *ModelDeploymentReconciler) runQualityChecks(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	base PodTarget) (quality, error) {
	q := quality{reason: reasonLatencyOnly}
	gate := md.Spec.EvalGate
	if !gate.Enabled {
		return q, nil
	}
	if gate.CanaryConfigMapRef != "" {
		q.failReason = reasonCanaryFailed
		cctx, cancel := context.WithTimeout(ctx, canaryTimeoutFor(md))
		msg, err := r.runCanaries(cctx, md, base)
		cancel()
		if err != nil {
			return q, err
		}
		q.reason, q.messages = reasonCanaryPassed, append(q.messages, msg)
	}
	if gate.Checker != "" {
		q.failReason = reasonCheckerFailed
		cctx, cancel := context.WithTimeout(ctx, checkerTimeoutFor(md))
		out, err := r.runChecker(cctx, md, base)
		cancel()
		if err != nil {
			return q, err
		}
		q.reason, q.messages, q.details = reasonCheckerPassed, append(q.messages, out.message), out.details
	}
	return q, nil
}

// runCanaries loads and runs md's canary set against the serving pod and
// summarises a pass. A missing, unreadable, or malformed set fails closed: a
// pod whose quality cannot be verified is not promoted.
func (r *ModelDeploymentReconciler) runCanaries(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	base PodTarget) (string, error) {
	if r.CanaryRunner == nil {
		return "", errors.New("canary evaluation requires a CanaryRunner; refusing to promote without one")
	}
	set, err := r.loadCanaries(ctx, md)
	if err != nil {
		return "", err
	}
	passed, err := r.CanaryRunner.Run(ctx, base, servedModelName(md), set)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d of %d canary prompts passed (%d required)", passed, len(set.Canaries), set.MinPassing), nil
}

// defaultCanaryTimeout applies when spec.evalGate.canaryTimeoutMillis is unset
// (objects created before the field existed, or the CRD default not applied).
const defaultCanaryTimeout = 10 * time.Second

// canaryTimeoutFor returns the budget for all of md's canary prompts together.
func canaryTimeoutFor(md *amphorav1beta1.ModelDeployment) time.Duration {
	if ms := md.Spec.EvalGate.CanaryTimeoutMillis; ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return defaultCanaryTimeout
}

// failGate is the fail-closed rollback: delete the pod, count the failure,
// and re-place after a backoff. reason is the QualityVerified reason to record
// when the failure was a canary mismatch (empty for a plain health failure).
func (r *ModelDeploymentReconciler) failGate(ctx context.Context, md *amphorav1beta1.ModelDeployment, pod *corev1.Pod, placement scheduler.Placement, gateErr error, reason string) (ctrl.Result, error) {
	log.FromContext(ctx).Info("eval gate failed, rolling back", "model", md.Name, "pod", pod.Name, "reason", gateErr.Error())
	evalGateResults.WithLabelValues("fail", string(md.Spec.TenancyClass)).Inc()
	// Force-delete: a failed pod holds no state worth draining, and a
	// lingering Terminating pod would block re-creating <md>-serve.
	if delErr := r.Delete(ctx, pod, client.GracePeriodSeconds(0)); delErr != nil && !apierrors.IsNotFound(delErr) {
		return ctrl.Result{}, fmt.Errorf("rolling back pod: %w", delErr)
	}
	md.Status.ActivePod = ""
	countEvalFailure(md)
	if reason != "" {
		meta.SetStatusCondition(&md.Status.Conditions, metav1.Condition{
			Type: conditionQualityVerified, Status: metav1.ConditionFalse, Reason: reason,
			Message: truncate(gateErr.Error(), 256), ObservedGeneration: md.Generation,
		})
	}
	res, statusErr := r.recordOutcome(ctx, md, PhaseRolledBack, string(placement.Mode), gateErr)
	if statusErr != nil {
		return res, statusErr
	}
	return ctrl.Result{RequeueAfter: evalRetryWait(md)}, nil
}

// podTarget returns where to reach a serving pod: plaintext on the model's
// own port, or, when the TLS sidecar is enabled, https on the sidecar's port
// with the tenant's serving-certificate name to verify. The same URL is
// published as status.endpoint for the proxy.
func (r *ModelDeploymentReconciler) podTarget(pod *corev1.Pod, namespace string, modelPort int32) PodTarget {
	if r.PodTLS.Enabled() {
		return PodTarget{
			URL:        fmt.Sprintf("https://%s:%d", pod.Status.PodIP, PodTLSPort),
			ServerName: PodTLSServerName(namespace),
		}
	}
	return PodTarget{URL: fmt.Sprintf("http://%s:%d", pod.Status.PodIP, modelPort)}
}
