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
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
	"github.com/amphoralabs/amphora/internal/imageverify"
)

// ImageVerifier checks that a model image may run: pinned by digest and
// signed by a trusted signer (see internal/imageverify). A nil ImageVerifier on
// the reconciler means image verification is off.
type ImageVerifier interface {
	Verify(ctx context.Context, image string) error
}

const (
	conditionImageVerified = "ImageVerified"

	reasonSignatureVerified       = "SignatureVerified"
	reasonImageNotPinned          = "ImageNotPinned"
	reasonSignatureNotFound       = "SignatureNotFound"
	reasonSignatureInvalid        = "SignatureInvalid"
	reasonVerificationUnavailable = "VerificationUnavailable"

	// imageVerifyTimeout bounds one verification, including registry calls,
	// so a slow registry cannot hold the reconcile worker indefinitely.
	imageVerifyTimeout = 30 * time.Second
)

// Prometheus namespace and subsystem of the controller's own metrics.
const (
	metricsNamespace = "amphora"
	metricsSubsystem = "controller"
)

var imageVerifications = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: metricsNamespace,
	Subsystem: metricsSubsystem,
	Name:      "image_verifications_total",
	Help:      "Model image signature checks, by result reason.",
}, []string{"reason"})

func init() {
	ctrlmetrics.Registry.MustRegister(imageVerifications)
}

// ensureImageVerified runs before any pod is created or hijacked for md. It
// returns stop=true when reconcile must not continue: the image is not (or
// not yet) verified for md's current generation. That fails closed: any pod
// the deployment already has is removed, its placement is released and its
// endpoint cleared, so an unverified image never serves. A successful check is
// recorded on the ImageVerified condition for this generation, so it is not
// repeated on every reconcile; a spec change triggers a new check.
func (r *ModelDeploymentReconciler) ensureImageVerified(ctx context.Context, md *amphorav1beta1.ModelDeployment, model string) (ctrl.Result, bool, error) {
	if r.ImageVerifier == nil {
		return ctrl.Result{}, false, nil
	}
	if c := meta.FindStatusCondition(md.Status.Conditions, conditionImageVerified); c != nil &&
		c.Status == metav1.ConditionTrue && c.ObservedGeneration == md.Generation {
		return ctrl.Result{}, false, nil
	}

	vctx, cancel := context.WithTimeout(ctx, imageVerifyTimeout)
	defer cancel()
	verifyErr := r.ImageVerifier.Verify(vctx, md.Spec.Image)
	if verifyErr == nil {
		imageVerifications.WithLabelValues(reasonSignatureVerified).Inc()
		meta.SetStatusCondition(&md.Status.Conditions, metav1.Condition{
			Type: conditionImageVerified, Status: metav1.ConditionTrue, Reason: reasonSignatureVerified,
			Message:            "image digest is signed by a trusted signer",
			ObservedGeneration: md.Generation,
		})
		// Persist now: the Serving fast path returns without writing status,
		// and an unrecorded pass would be re-checked on every reconcile.
		if err := r.Status().Update(ctx, md); err != nil {
			return ctrl.Result{}, true, err
		}
		r.recordDecision(ctx, md, auditEvent(md, auditKindImage, "pass", reasonSignatureVerified))
		return ctrl.Result{}, false, nil
	}

	reason, phase, retry := classifyImageVerifyError(verifyErr)
	imageVerifications.WithLabelValues(reason).Inc()
	log.FromContext(ctx).Info("model image not verified; it will not run", "model", model, "reason", reason,
		"error", verifyErr.Error())
	meta.SetStatusCondition(&md.Status.Conditions, metav1.Condition{
		Type: conditionImageVerified, Status: metav1.ConditionFalse, Reason: reason,
		Message: verifyErr.Error(), ObservedGeneration: md.Generation,
	})
	// A release of a new image: the version serving was verified when it was
	// promoted and keeps serving; only the new image is held back.
	if older, err := r.servingOlderGeneration(ctx, md); err != nil {
		return ctrl.Result{}, true, err
	} else if older {
		if err := r.removeCandidates(ctx, md, model, ""); err != nil {
			return ctrl.Result{}, true, err
		}
		res, err := r.holdRelease(ctx, md, model, reasonReleaseBlocked, "new image not verified: "+verifyErr.Error(),
			retry)
		return res, true, err
	}
	if err := r.deleteOwnedPods(ctx, md); err != nil {
		return ctrl.Result{}, true, err
	}
	r.releasePlacements(model)
	md.Status.ActivePod = ""
	md.Status.CandidatePod = ""
	md.Status.Rollout = nil
	if res, err := r.recordOutcome(ctx, md, phase, "", fmt.Errorf("image verification: %w", verifyErr)); err != nil {
		return res, true, err
	}
	return ctrl.Result{RequeueAfter: retry}, true, nil
}

// classifyImageVerifyError maps a verification failure to a condition reason,
// a phase and a retry interval. An unpinned image or an invalid signature
// needs a spec change (Rejected, no retry). A missing signature may still be
// on its way (signing often runs just after the push), and an unreachable
// registry is transient: both stay Pending and are retried.
func classifyImageVerifyError(err error) (reason, phase string, retry time.Duration) {
	switch {
	case errors.Is(err, imageverify.ErrNotPinned):
		return reasonImageNotPinned, PhaseRejected, 0
	case errors.Is(err, imageverify.ErrSignatureInvalid):
		return reasonSignatureInvalid, PhaseRejected, 0
	case errors.Is(err, imageverify.ErrNoSignature):
		return reasonSignatureNotFound, PhasePending, pendingRequeueInterval
	default:
		return reasonVerificationUnavailable, PhasePending, pendingRequeueInterval
	}
}
