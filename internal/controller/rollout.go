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
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
	"github.com/amphoralabs/amphora/internal/audit"
	"github.com/amphoralabs/amphora/internal/scheduler"
)

// Rollouts (spec.rollout). A candidate that passed the gate, and whose
// promotion is recorded, gets status.rollout: the Proxy sends it Weight
// percent of requests and counts how many fail. The controller reads those
// counts every rolloutCheckInterval from every Proxy replica; when the
// failed share over the whole rollout exceeds maxErrorPercent the candidate
// is rolled back like a failed gate (traffic leaves it before it is
// removed). Counts that cannot be read roll it back too: a step never
// advances on traffic nobody measured. After the last step the candidate
// takes all traffic.
const (
	reasonRolloutInProgress    = "RolloutInProgress"
	reasonRolloutErrors        = "RolloutErrors"
	reasonRolloutUnmeasured    = "RolloutUnmeasured"
	reasonRolloutPodNotReady   = "RolloutPodNotReady"
	reasonRolloutNotConfigured = "RolloutNotConfigured"

	defaultRolloutStepSeconds  = 60
	defaultRolloutMaxErrorRate = 5
	rolloutCheckInterval       = 5 * time.Second
	// rolloutSettle is how long the candidate carries ServingLabelNext before
	// it gets its first share of traffic: a fixed wait, not a check that a
	// gateway knows the pod. A gateway learns a pool's pods a
	// moment after the label is set, and refuses requests sent to a pool it
	// still believes empty.
	rolloutSettle = 5 * time.Second

	auditDecisionRolloutStep = "step"
	auditDetailWeight        = audit.DetailWeight
)

// tallyKey identifies one rollout: a candidate of model.
func tallyKey(model, pod string) string { return model + "|" + pod }

// startRollout publishes the candidate with no share of traffic yet;
// advanceRollout gives it the first step's after rolloutSettle.
func (r *ModelDeploymentReconciler) startRollout(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	model string, pod *corev1.Pod, res releaseResult) (ctrl.Result, error) {
	counts, err := r.Traffic.ReadNext(ctx, model, pod.Name)
	if err != nil {
		return r.failRelease(ctx, md, model, pod, reasonRolloutUnmeasured, err)
	}
	r.tallies.Store(tallyKey(model, pod.Name), newTrafficTally(counts))
	md.Status.Rollout = &amphorav1beta1.RolloutStatus{
		Pod: pod.Name, Endpoint: res.endpoint, StepStartedAt: metav1.Now(),
		ModelFilesDigest: res.digest, QualityReason: res.qualityReason, QualityMessage: res.qualityMessage,
	}
	log.FromContext(ctx).Info("rollout started", "model", model, "candidate", pod.Name)
	return r.holdRelease(ctx, md, model, reasonRolloutInProgress, rolloutMessage(md), rolloutSettle)
}

// advanceRollout judges the candidate on its traffic so far: rolls it back,
// keeps the step, moves to the next one, or, after the last, gives it all
// traffic.
func (r *ModelDeploymentReconciler) advanceRollout(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	model string, req scheduler.PlacementRequest, pod, serving *corev1.Pod) (ctrl.Result, error) {
	ro, spec := md.Status.Rollout, md.Spec.Rollout
	if !pod.DeletionTimestamp.IsZero() || !podReady(pod) {
		return r.failRelease(ctx, md, model, pod, reasonRolloutPodNotReady,
			errors.New("the new version stopped being ready during the rollout"))
	}
	if !publishedAt(pod, ro.Endpoint) {
		return r.failRelease(ctx, md, model, pod, reasonRolloutPodNotReady,
			errors.New("the new version restarted at another address during the rollout"))
	}
	if spec == nil || len(spec.Steps) == 0 {
		// The rollout belongs to this generation's spec, so this cannot
		// happen; never leave traffic split without a plan.
		return r.failRelease(ctx, md, model, pod, reasonRolloutNotConfigured,
			errors.New("status.rollout is set but spec.rollout is not"))
	}
	if r.Traffic == nil {
		return r.failRelease(ctx, md, model, pod, reasonRolloutNotConfigured,
			errors.New("the manager cannot read the proxy's request counts"))
	}
	counts, err := r.Traffic.ReadNext(ctx, model, pod.Name)
	if err != nil {
		return r.failRelease(ctx, md, model, pod, reasonRolloutUnmeasured, err)
	}
	key := tallyKey(model, pod.Name)
	v, ok := r.tallies.Load(key)
	if !ok {
		// The manager restarted: what was counted before is unknown, so the
		// current step starts over from now.
		r.tallies.Store(key, newTrafficTally(counts))
		ro.StepStartedAt, ro.Requests, ro.Errors, ro.StepStartRequests = metav1.Now(), 0, 0, 0
		return r.holdRelease(ctx, md, model, reasonRolloutInProgress, rolloutMessage(md), rolloutCheckInterval)
	}
	total := v.(*trafficTally).update(counts)
	ro.Requests, ro.Errors = total.Requests, total.Errors

	maxErrors := int64(defaultRolloutMaxErrorRate)
	if spec.MaxErrorPercent != nil {
		maxErrors = int64(*spec.MaxErrorPercent)
	}
	if total.Errors > 0 && total.Errors*100 > maxErrors*total.Requests {
		return r.failRelease(ctx, md, model, pod, reasonRolloutErrors, fmt.Errorf(
			"%d of %d requests to the new version failed (limit %d%%)", total.Errors, total.Requests, maxErrors))
	}

	if ro.Weight == 0 {
		if left := rolloutSettle - time.Since(ro.StepStartedAt.Time); left > 0 {
			return r.holdRelease(ctx, md, model, reasonRolloutInProgress, rolloutMessage(md), left)
		}
		ro.Weight, ro.StepStartedAt, ro.StepStartRequests = spec.Steps[0], metav1.Now(), total.Requests
		r.recordRolloutStep(ctx, md)
		log.FromContext(ctx).Info("rollout step", "model", model, "candidate", pod.Name, "weight", ro.Weight)
		return r.holdRelease(ctx, md, model, reasonRolloutInProgress, rolloutMessage(md), rolloutCheckInterval)
	}

	stepSeconds := spec.StepSeconds
	if stepSeconds <= 0 {
		stepSeconds = defaultRolloutStepSeconds
	}
	left := time.Duration(stepSeconds)*time.Second - time.Since(ro.StepStartedAt.Time)
	if left > 0 || total.Requests-ro.StepStartRequests < spec.MinRequests {
		wait := rolloutCheckInterval
		if left > 0 && left < wait {
			wait = left
		}
		return r.holdRelease(ctx, md, model, reasonRolloutInProgress, rolloutMessage(md), wait)
	}

	next := ro.Step + 1
	if int(next) >= len(spec.Steps) {
		log.FromContext(ctx).Info("rollout complete", "model", model, "candidate", pod.Name,
			"requests", total.Requests, "errors", total.Errors)
		return r.switchToCandidate(ctx, md, model, req, pod, serving, releaseResult{endpoint: ro.Endpoint,
			digest: ro.ModelFilesDigest, qualityReason: ro.QualityReason, qualityMessage: ro.QualityMessage})
	}
	ro.Step, ro.Weight, ro.StepStartedAt, ro.StepStartRequests = next, spec.Steps[next], metav1.Now(), total.Requests
	r.recordRolloutStep(ctx, md)
	log.FromContext(ctx).Info("rollout step", "model", model, "candidate", pod.Name, "weight", ro.Weight)
	return r.holdRelease(ctx, md, model, reasonRolloutInProgress, rolloutMessage(md), rolloutCheckInterval)
}

// stopRollout sends all traffic back to the current version, before the
// candidate is removed, so no request goes to a pod being deleted.
func (r *ModelDeploymentReconciler) stopRollout(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	model string) error {
	ro := md.Status.Rollout
	if ro == nil {
		return nil
	}
	r.tallies.Delete(tallyKey(model, ro.Pod))
	md.Status.Rollout = nil
	if err := r.Status().Update(ctx, md); err != nil {
		return fmt.Errorf("moving traffic back to the current version: %w", err)
	}
	// Only now, with no share of traffic sent to it, does the new version
	// leave a pool that selects it by label. Every caller then removes the
	// pod, which takes it out of any pool anyway, so a failure here must not
	// stop the rollback.
	if err := r.syncServingLabel(ctx, md); err != nil {
		log.FromContext(ctx).Error(err, "the new version's label could not be removed; it is being removed",
			"model", model, "pod", ro.Pod)
	}
	return nil
}

// recordRolloutStep records a change of the candidate's share of traffic.
func (r *ModelDeploymentReconciler) recordRolloutStep(ctx context.Context, md *amphorav1beta1.ModelDeployment) {
	ro := md.Status.Rollout
	ev := auditEvent(md, auditKindRelease, auditDecisionRolloutStep, reasonRolloutInProgress)
	ev.Details[auditDetailCandidate] = ro.Pod
	ev.Details[auditDetailPod] = md.Status.ActivePod
	ev.Details[auditDetailWeight] = strconv.Itoa(int(ro.Weight))
	r.recordDecision(ctx, md, ev)
}

func rolloutMessage(md *amphorav1beta1.ModelDeployment) string {
	ro := md.Status.Rollout
	return fmt.Sprintf("pod %s gets %d%% of requests (step %d of %d; %d failed of %d); pod %s serves the rest",
		ro.Pod, ro.Weight, ro.Step+1, len(md.Spec.Rollout.Steps), ro.Errors, ro.Requests, md.Status.ActivePod)
}
