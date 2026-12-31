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
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
	"github.com/amphoralabs/amphora/internal/audit"
	"github.com/amphoralabs/amphora/internal/scheduler"
)

// Releases. A Serving deployment whose spec changes keeps serving from its
// pod while a pod for the new spec (the candidate) is started beside it and
// put through every check a first promotion gets: image signature, model
// files, health probe, canaries and checker. Only a candidate that passes
// takes over status.endpoint; the old pod is then removed. A candidate that
// fails is removed and the old pod keeps serving, so a bad release never
// takes traffic. Three failures in a row pause the release until an
// operator sets ApprovePromotionAnnotation, as for a first promotion.
const (
	// generationAnnotation records the ModelDeployment generation a pod was
	// built for.
	generationAnnotation = "amphora.amphora.sh/generation"
	// roleLabel marks a release candidate (roleCandidate). Pods without it
	// serve or are being promoted.
	roleLabel     = "amphora.amphora.sh/role"
	roleCandidate = "candidate"

	conditionReleased       = "Released"
	reasonReleased          = "Released"
	reasonReleaseInProgress = "ReleaseInProgress"
	reasonReleaseBlocked    = "ReleaseBlocked"
	reasonReleaseFailed     = "ReleaseFailed"
	reasonReleasePaused     = "ReleasePaused"

	auditKindRelease     = audit.KindDeploymentRelease
	auditDetailCandidate = audit.DetailCandidate
	auditDetailReplaces  = audit.DetailReplaces
)

// candidateKey is the scheduler key of model's release candidate.
func candidateKey(model string) string { return model + "#next" }

// candidateRequest is req for the release candidate: the same deployment
// (group), its own placement.
func candidateRequest(req scheduler.PlacementRequest) scheduler.PlacementRequest {
	req.Group = req.Model
	req.Model = candidateKey(req.Model)
	return req
}

// releasePlacements frees model's placement and its candidate's.
func (r *ModelDeploymentReconciler) releasePlacements(model string) {
	r.Scheduler.Release(model)
	r.Scheduler.Release(candidateKey(model))
}

// drainSeconds is how long a pod being removed keeps running before its
// containers are told to stop. It must stay below the pod's termination grace
// period (30s, the default), which includes it.
const drainSeconds = 25

// drainBeforeStop lets requests in flight finish when a pod is removed: a model
// server may abandon them as soon as it is told to stop. Every container in the
// request's path needs it, since all are told at the same time. It is set when
// the pod is created (a running pod cannot gain it), and a forced deletion
// skips it. PausePool pods do not have it (see newPausePod).
func drainBeforeStop() *corev1.Lifecycle {
	return &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{Sleep: &corev1.SleepAction{Seconds: drainSeconds}}}
}

func isCandidate(p *corev1.Pod) bool { return p.Labels[roleLabel] == roleCandidate }

// servingPods are the active pods that are not release candidates.
func servingPods(pods []corev1.Pod) []corev1.Pod {
	var out []corev1.Pod
	for _, p := range activePods(pods) {
		if !isCandidate(&p) {
			out = append(out, p)
		}
	}
	return out
}

// podGeneration is the generation pod was built for; ok is false for pods
// created before generations were recorded.
func podGeneration(pod *corev1.Pod) (gen int64, ok bool) {
	gen, err := strconv.ParseInt(pod.Annotations[generationAnnotation], 10, 64)
	return gen, err == nil
}

// replaceStalePod deletes md's not-yet-promoted pod if it was built for an
// earlier spec, so the new spec is placed and gated instead.
func (r *ModelDeploymentReconciler) replaceStalePod(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	podName string) (ctrl.Result, bool, error) {
	var pod corev1.Pod
	if err := r.Get(ctx, client.ObjectKey{Namespace: md.Namespace, Name: podName}, &pod); err != nil {
		return ctrl.Result{}, false, client.IgnoreNotFound(err)
	}
	if gen, ok := podGeneration(&pod); !ok || gen == md.Generation || !pod.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, false, nil
	}
	if err := r.Delete(ctx, &pod, client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, true, err
	}
	md.Status.ActivePod = ""
	res, err := r.recordOutcome(ctx, md, PhasePending, md.Status.EffectivePackingMode,
		fmt.Errorf("the spec changed before pod %s was promoted; replacing it", podName))
	if err != nil {
		return res, true, err
	}
	return ctrl.Result{RequeueAfter: requeueShortly}, true, nil
}

// servingGeneration returns the generation md's serving pod runs. A pod
// from before generations were recorded is taken to run the generation
// last promoted (status.observedGeneration) and is annotated with it.
func (r *ModelDeploymentReconciler) servingGeneration(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	pod *corev1.Pod) (int64, error) {
	if gen, ok := podGeneration(pod); ok {
		return gen, nil
	}
	gen := md.Status.ObservedGeneration
	patch := client.MergeFrom(pod.DeepCopy())
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[generationAnnotation] = strconv.FormatInt(gen, 10)
	if err := r.Patch(ctx, pod, patch); err != nil && !apierrors.IsNotFound(err) {
		return 0, err
	}
	return gen, nil
}

// servingOlderGeneration reports whether md is Serving from a healthy pod
// built for an earlier spec: a failure of the new spec then holds the
// release instead of stopping what serves.
func (r *ModelDeploymentReconciler) servingOlderGeneration(ctx context.Context,
	md *amphorav1beta1.ModelDeployment) (bool, error) {
	if md.Status.Phase != PhaseServing || md.Status.ActivePod == "" {
		return false, nil
	}
	var pod corev1.Pod
	if err := r.Get(ctx, client.ObjectKey{Namespace: md.Namespace, Name: md.Status.ActivePod}, &pod); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if !pod.DeletionTimestamp.IsZero() || isTerminal(&pod) || !podReady(&pod) ||
		!publishedAt(&pod, md.Status.Endpoint) {
		return false, nil
	}
	gen, err := r.servingGeneration(ctx, md, &pod)
	return gen < md.Generation, err
}

func setReleased(md *amphorav1beta1.ModelDeployment, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&md.Status.Conditions, metav1.Condition{
		Type: conditionReleased, Status: status, Reason: reason, Message: truncate(msg, 512),
		ObservedGeneration: md.Generation,
	})
}

// holdRelease keeps md serving from its current pod and reports why the
// release cannot go ahead; requeue 0 waits for a spec change.
func (r *ModelDeploymentReconciler) holdRelease(ctx context.Context, md *amphorav1beta1.ModelDeployment, model,
	reason, msg string, requeue time.Duration) (ctrl.Result, error) {
	if reason != reasonReleaseInProgress && reason != reasonRolloutInProgress {
		log.FromContext(ctx).Info("release held; the current version keeps serving", "model", model,
			"reason", reason, "message", msg)
	}
	setReleased(md, metav1.ConditionFalse, reason, msg)
	if err := r.Status().Update(ctx, md); err != nil {
		return ctrl.Result{}, err
	}
	// A rollout that started or ended changes which pod is labelled "next".
	if err := r.syncServingLabel(ctx, md); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// removeCandidates deletes md's release candidates other than keep, and
// frees the candidate placement when none is kept.
func (r *ModelDeploymentReconciler) removeCandidates(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	model, keep string) error {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(md.Namespace),
		client.MatchingLabels{hijackedByLabel: md.Name, roleLabel: roleCandidate}); err != nil {
		return fmt.Errorf("listing release candidates: %w", err)
	}
	if ro := md.Status.Rollout; ro != nil && ro.Pod != keep {
		if err := r.stopRollout(ctx, md, model); err != nil {
			return err
		}
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Name == keep || !p.DeletionTimestamp.IsZero() {
			continue
		}
		if p.Name == md.Status.ActivePod {
			// Promoted, but its label was not removed yet.
			patch := client.MergeFrom(p.DeepCopy())
			delete(p.Labels, roleLabel)
			if err := r.Patch(ctx, p, patch); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			continue
		}
		if err := r.Delete(ctx, p, client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("removing release candidate %s: %w", p.Name, err)
		}
	}
	if keep == "" {
		r.Scheduler.Release(candidateKey(model))
		md.Status.CandidatePod = ""
	}
	return nil
}

// reconcileRelease runs for a Serving deployment with a healthy pod: it
// finishes, continues or starts the release of md's current spec.
func (r *ModelDeploymentReconciler) reconcileRelease(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	model string, req scheduler.PlacementRequest) (ctrl.Result, error) {
	var serving corev1.Pod
	if err := r.Get(ctx, client.ObjectKey{Namespace: md.Namespace, Name: md.Status.ActivePod}, &serving); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	gen, err := r.servingGeneration(ctx, md, &serving)
	if err != nil {
		return ctrl.Result{}, err
	}
	if gen >= md.Generation {
		return r.settleRelease(ctx, md, model)
	}

	// Failures of an earlier spec's release do not count against this one.
	if c := meta.FindStatusCondition(md.Status.Conditions, conditionReleased); c != nil &&
		c.ObservedGeneration != md.Generation {
		md.Status.EvalFailures = 0
	}
	if md.Status.EvalFailures >= evalFailureThreshold {
		if md.Annotations[ApprovePromotionAnnotation] != labelValueTrue {
			return r.holdRelease(ctx, md, model, reasonReleasePaused, fmt.Sprintf(
				"the new version failed %d times in a row; set %s=true to retry", md.Status.EvalFailures,
				ApprovePromotionAnnotation), 0)
		}
		if err := r.consumeApproval(ctx, md); err != nil {
			return ctrl.Result{}, err
		}
	} else if wait := releaseRetryWait(md); wait > 0 {
		// Removing a failed candidate triggers a reconcile at once; space
		// the attempts so three failures do not pause the release within
		// a second.
		return ctrl.Result{RequeueAfter: wait}, nil
	}

	placement, err := r.Scheduler.Place(candidateRequest(req))
	if err != nil {
		if errors.Is(err, scheduler.ErrNoCapacity) {
			return r.holdRelease(ctx, md, model, reasonReleaseBlocked,
				"no room to start the new version beside the serving one: "+err.Error(), pendingRequeueInterval)
		}
		return r.holdRelease(ctx, md, model, reasonReleaseFailed, err.Error(), 0)
	}
	name, err := r.candidatePodName(ctx, md)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.removeCandidates(ctx, md, model, name); err != nil {
		return ctrl.Result{}, err
	}
	podName, err := r.coldCreatePodAs(ctx, md, placement, name, true)
	var backoff *podBackoffError
	if errors.As(err, &backoff) {
		return r.holdRelease(ctx, md, model, reasonReleaseBlocked, backoff.Error(), backoff.after)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	md.Status.CandidatePod = podName
	var pod corev1.Pod
	if err := r.Get(ctx, client.ObjectKey{Namespace: md.Namespace, Name: podName}, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{RequeueAfter: requeueShortly}, nil
		}
		return ctrl.Result{}, err
	}
	return r.gateCandidate(ctx, md, model, req, &pod, &serving)
}

// settleRelease runs when the serving pod runs the current spec: leftover
// candidates (a release superseded by a spec reverted to what serves) are
// removed and Released is reported.
func (r *ModelDeploymentReconciler) settleRelease(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	model string) (ctrl.Result, error) {
	before := md.Status.DeepCopy()
	if err := r.removeCandidates(ctx, md, model, ""); err != nil {
		return ctrl.Result{}, err
	}
	if c := meta.FindStatusCondition(md.Status.Conditions, conditionReleased); c != nil &&
		(c.Status != metav1.ConditionTrue || c.ObservedGeneration != md.Generation) {
		setReleased(md, metav1.ConditionTrue, reasonReleased, fmt.Sprintf("pod %s serves generation %d",
			md.Status.ActivePod, md.Generation))
		md.Status.EvalFailures = 0
	}
	if md.Status.ObservedGeneration != md.Generation {
		md.Status.ObservedGeneration = md.Generation
	}
	if !apiequality.Semantic.DeepEqual(before, &md.Status) {
		if err := r.Status().Update(ctx, md); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

// gateCandidate checks the candidate like a first promotion and, if it
// passes, makes it the serving pod.
func (r *ModelDeploymentReconciler) gateCandidate(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	model string, req scheduler.PlacementRequest, pod, serving *corev1.Pod) (ctrl.Result, error) {
	if ro := md.Status.Rollout; ro != nil && ro.Pod == pod.Name {
		return r.advanceRollout(ctx, md, model, req, pod, serving)
	}
	digest := ""
	if md.Spec.ModelFiles != nil {
		term := lastVerifyTermination(pod)
		if term != nil && term.ExitCode == exitModelRefused {
			rep := parseVerifyReport(term)
			msg := truncate("model files refused: "+rep.Error, auditMessageMax)
			modelFileVerifications.WithLabelValues(reasonModelFilesRefused).Inc()
			ev := auditEvent(md, auditKindModelFiles, auditDecisionRefuse, reasonModelFilesRefused)
			ev.Details[auditDetailPod] = pod.Name
			ev.Details[auditDetailMessage] = msg
			r.recordDecision(ctx, md, ev)
			return r.failRelease(ctx, md, model, pod, reasonModelFilesRefused, errors.New(msg))
		}
		if term != nil && term.ExitCode == 0 {
			digest = "sha256:" + parseVerifyReport(term).Digest
		}
	}
	if !pod.DeletionTimestamp.IsZero() || !podReady(pod) {
		return r.holdRelease(ctx, md, model, reasonReleaseInProgress, fmt.Sprintf(
			"starting pod %s for generation %d; pod %s keeps serving", pod.Name, md.Generation, serving.Name),
			evalRetryInterval*time.Second)
	}
	if md.Spec.ModelFiles != nil && digest == "" {
		// Ready without a passed check cannot happen (the check is an init
		// container); never switch to files that were not verified.
		return r.failRelease(ctx, md, model, pod, reasonModelVerifyMissing,
			errors.New("the new version is ready but its model files were not verified"))
	}
	if r.EvalProber == nil {
		return ctrl.Result{}, errors.New("eval gate requires an EvalProber; refusing to promote without one")
	}
	if md.Spec.Rollout != nil && r.Traffic == nil {
		return r.failRelease(ctx, md, model, pod, reasonRolloutNotConfigured,
			errors.New("spec.rollout is set but the manager cannot read the proxy's request counts"))
	}
	base, q, gateErr := r.probeAndCheck(ctx, md, pod)
	if gateErr != nil {
		reason := q.failReason
		if reason == "" {
			reason = "HealthProbeFailed"
		}
		return r.failRelease(ctx, md, model, pod, reason, gateErr)
	}
	evalGateResults.WithLabelValues("pass", string(md.Spec.TenancyClass)).Inc()

	details := map[string]string{auditDetailReplaces: serving.Name}
	for k, v := range q.details {
		details[k] = v
	}
	details[auditDetailPod] = pod.Name
	if digest != "" {
		details[auditDetailModelDigest] = digest
	}
	if err := r.recordPromotion(ctx, md, pod.Spec.NodeName, md.Status.EffectivePackingMode, base.URL, q.reason,
		details); err != nil {
		log.FromContext(ctx).Error(err, "release withheld: it could not be written to the audit record", "model", model)
		return r.holdRelease(ctx, md, model, reasonAuditUnavailable, err.Error(), auditRetryInterval)
	}
	res := releaseResult{endpoint: base.URL, digest: digest, qualityReason: q.reason,
		qualityMessage: truncate(strings.Join(q.messages, "; "), 1024)}
	if md.Spec.Rollout != nil {
		return r.startRollout(ctx, md, model, pod, res)
	}
	return r.switchToCandidate(ctx, md, model, req, pod, serving, res)
}

// releaseResult is what the gate found for a candidate, applied when it
// takes all traffic.
type releaseResult struct {
	endpoint       string
	digest         string
	qualityReason  string
	qualityMessage string
}

// switchToCandidate makes the gated candidate the serving pod: traffic
// moves when status.endpoint changes, then the old pod is removed.
func (r *ModelDeploymentReconciler) switchToCandidate(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	model string, req scheduler.PlacementRequest, pod, serving *corev1.Pod, res releaseResult) (ctrl.Result, error) {
	mode := md.Status.EffectivePackingMode
	if p, ok := r.Scheduler.Placement(candidateKey(model)); ok {
		mode = string(p.Mode)
	}
	r.releasePlacements(model)
	if _, err := r.Scheduler.Restore(req, pod.Spec.NodeName); err != nil {
		// It was valid as a candidate a moment ago; the next reconcile
		// re-checks it like any restored placement.
		log.FromContext(ctx).Error(err, "recording the new version's placement", "model", model)
	}
	r.tallies.Delete(tallyKey(model, pod.Name))
	md.Status.ActivePod = pod.Name
	md.Status.CandidatePod = ""
	md.Status.Rollout = nil
	md.Status.Endpoint = res.endpoint
	md.Status.EvalFailures = 0
	if res.digest != "" {
		md.Status.ModelFilesDigest = res.digest
	}
	if res.qualityReason != reasonLatencyOnly {
		meta.SetStatusCondition(&md.Status.Conditions, metav1.Condition{
			Type: conditionQualityVerified, Status: metav1.ConditionTrue, Reason: res.qualityReason,
			Message: res.qualityMessage, ObservedGeneration: md.Generation,
		})
	} else {
		meta.SetStatusCondition(&md.Status.Conditions, metav1.Condition{
			Type: conditionQualityVerified, Status: metav1.ConditionFalse, Reason: reasonLatencyOnly,
			Message: "only the default latency probe ran; output quality unverified", ObservedGeneration: md.Generation,
		})
	}
	setReleased(md, metav1.ConditionTrue, reasonReleased, fmt.Sprintf("pod %s serves generation %d, replacing %s",
		pod.Name, md.Generation, serving.Name))
	if res, err := r.recordOutcome(ctx, md, PhaseServing, mode, nil); err != nil {
		return res, err
	}
	ev := auditEvent(md, auditKindRelease, audit.DecisionReleaseComplete, reasonReleased)
	ev.Details[auditDetailPod] = pod.Name
	ev.Details[auditDetailReplaces] = serving.Name
	r.recordDecision(ctx, md, ev)
	log.FromContext(ctx).Info("released", "model", model, "pod", pod.Name, "replaced", serving.Name,
		"generation", md.Generation)

	patch := client.MergeFrom(pod.DeepCopy())
	delete(pod.Labels, roleLabel)
	if err := r.Patch(ctx, pod, patch); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	// Graceful: requests in flight on the old version may finish (drainBeforeStop).
	if err := r.Delete(ctx, serving); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// failRelease removes a candidate that failed and keeps the current
// version serving.
func (r *ModelDeploymentReconciler) failRelease(ctx context.Context, md *amphorav1beta1.ModelDeployment, model string,
	pod *corev1.Pod, reason string, cause error) (ctrl.Result, error) {
	log.FromContext(ctx).Info("release failed; the current version keeps serving", "model", model,
		"candidate", pod.Name, "reason", reason, "error", cause.Error())
	evalGateResults.WithLabelValues("fail", string(md.Spec.TenancyClass)).Inc()
	if err := r.stopRollout(ctx, md, model); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Delete(ctx, pod, client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, fmt.Errorf("removing release candidate: %w", err)
	}
	r.Scheduler.Release(candidateKey(model))
	md.Status.CandidatePod = ""
	countEvalFailure(md)
	ev := auditEvent(md, auditKindRelease, auditDecisionFail, reason)
	ev.Details[auditDetailCandidate] = pod.Name
	ev.Details[auditDetailPod] = md.Status.ActivePod
	ev.Details[auditDetailMessage] = truncate(cause.Error(), auditMessageMax)
	r.recordDecision(ctx, md, ev)
	meta.RemoveStatusCondition(&md.Status.Conditions, conditionReleased)
	return r.holdRelease(ctx, md, model, reasonReleaseFailed, fmt.Sprintf("%s: %s; pod %s keeps serving", reason,
		cause.Error(), md.Status.ActivePod), evalRetryWait(md))
}

// releaseRetryWait is how long the next attempt at md's release must still
// wait after the last failed one (0 if it may start now).
func releaseRetryWait(md *amphorav1beta1.ModelDeployment) time.Duration {
	c := meta.FindStatusCondition(md.Status.Conditions, conditionReleased)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != reasonReleaseFailed ||
		c.ObservedGeneration != md.Generation {
		return 0
	}
	return evalRetryWait(md)
}
