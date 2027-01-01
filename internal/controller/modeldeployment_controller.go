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
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
	"github.com/amphoralabs/amphora/internal/scheduler"
)

// schedulerFinalizer ensures a ModelDeployment's Packing Scheduler placement
// is released before the CR is deleted, freeing its VRAM/slice for reuse.
const schedulerFinalizer = "modeldeployment.amphora.amphora.sh/scheduler-release"

// pendingRequeueInterval bounds how soon a capacity-starved ModelDeployment
// is retried. Node events and the removal of another deployment's pod
// re-trigger Pending deployments directly (see nodewatch.go); this poll is a
// fallback.
const pendingRequeueInterval = 30 * time.Second

// requeueShortly re-runs a reconcile soon after a step that changed the
// object (the watch usually triggers it sooner anyway).
const requeueShortly = time.Second

// Phases recorded in ModelDeploymentStatus.Phase. The field's doc comment
// lists phases as non-exhaustive examples.
const (
	// PhaseScheduled means the Packing Scheduler assigned this deployment a
	// node and packing mode; pod assignment (hijack or cold-create) has not
	// been persisted to status yet. Transient in practice.
	PhaseScheduled = "Scheduled"
	// PhaseWarming means a pod was assigned (hijacked from a matching
	// PausePool, or cold-created if none had an idle pod) and
	// status.activePod is set. This does not yet mean traffic is flowing:
	// the pod still has to pass the eval gate before the deployment is
	// "Serving" and the proxy routes to it.
	PhaseWarming = "Warming"
	// PhaseServing means the pod passed the eval gate; traffic may flip.
	PhaseServing = "Serving"
	// PhaseRolledBack means the gate failed (or timed out): fail-closed, the
	// pod was removed and the deployment will be re-placed after a backoff.
	PhaseRolledBack = "RolledBack"
	// PhasePromotionPaused means consecutive gate failures hit
	// evalFailureThreshold; an operator must set ApprovePromotionAnnotation.
	PhasePromotionPaused = "PromotionPaused"
	// PhasePending means no node currently has capacity; the controller
	// retries on pendingRequeueInterval.
	PhasePending = "Pending"
	// PhaseRejected means the request violates the tenancy matrix or is
	// otherwise invalid; retrying without a spec change won't help, so the
	// controller does not requeue.
	PhaseRejected = "Rejected"
)

// ModelDeploymentReconciler reconciles a ModelDeployment object
type ModelDeploymentReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// Scheduler is the Packing Scheduler this reconciler places
	// ModelDeployments onto. Required.
	Scheduler *scheduler.Scheduler

	// EvalProber runs the eval gate's probe. Required: the gate
	// fails closed, so a missing prober is an error, never a silent pass.
	EvalProber EvalProber

	// CanaryRunner evaluates canary prompts when spec.evalGate names a
	// canaryConfigMapRef. Required only for such deployments; absent, they
	// fail closed rather than being promoted unverified.
	CanaryRunner CanaryRunner

	// Checkers are the checkers registered with the manager, by name;
	// spec.evalGate.checker selects one. Prompts sends their prompts to the
	// serving pod.
	Checkers map[string]Checker
	Prompts  PromptSender

	// APIReader reads the canary ConfigMap uncached (get-only RBAC). Use
	// mgr.GetAPIReader().
	APIReader client.Reader

	// ImageVerifier, when set, requires every model image to be pinned by
	// digest and signed by a trusted signer before any pod runs it (fails
	// closed; see ensureImageVerified). Nil turns the check off.
	ImageVerifier ImageVerifier

	// ModelVerify, when set, makes every serving pod of a deployment with
	// spec.modelFiles verify those files against their signature before the
	// model server starts. Nil rejects such deployments (fails closed).
	ModelVerify *ModelVerifyConfig

	// Audit, when set, receives the controller's decisions for the audit
	// record. A promotion to Serving is written to the store before traffic
	// may flow, and is withheld (the pod stays Warming) while it cannot be;
	// other decisions are queued and never wait. Nil turns the record off.
	Audit DecisionRecorder

	// Events, when set, receives each decision recorded above as a
	// Kubernetes Event on the ModelDeployment (informational only).
	Events record.EventRecorder

	// PodTLS, when enabled, adds the TLS sidecar to cold-created pods and
	// switches the endpoint and gate probes to https.
	PodTLS *PodTLSConfig

	// Traffic reads the Proxy's request counts, which a rollout
	// (spec.rollout) is judged on. Nil fails every rollout closed.
	Traffic TrafficReader

	// tallies holds each rollout's counts (tallyKey -> *trafficTally). Not
	// persisted: after a restart the current step starts over.
	tallies sync.Map

	// restoreMu/restored make the one-time scheduler rebuild (ensureRestored)
	// safe across concurrent reconciles. Zero values are ready to use.
	restoreMu sync.Mutex
	restored  bool
}

//+kubebuilder:rbac:groups=amphora.amphora.sh,resources=modeldeployments,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=amphora.amphora.sh,resources=modeldeployments/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=amphora.amphora.sh,resources=modeldeployments/finalizers,verbs=update
//+kubebuilder:rbac:groups=amphora.amphora.sh,resources=pausepools,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get
//+kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;update;patch;delete

// Reconcile drives a ModelDeployment towards a Packing Scheduler placement:
// it discovers GPU node capacity, asks the scheduler to place the
// model per its declared tenancy class, then hijacks an idle pod from
// a matching PausePool (same node/tenancyClass/packing mode) onto this
// deployment, recording the outcome on status. When no PausePool has an idle
// pod it falls back to cold-creating a pod (slower; counted by
// amphora_controller_cold_create_fallbacks_total). PausePool lookup is scoped to
// the ModelDeployment's own namespace (a pod
// cannot change namespace, so pools are never shared across tenants).
func (r *ModelDeploymentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var md amphorav1beta1.ModelDeployment
	if err := r.Get(ctx, req.NamespacedName, &md); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	model := req.String()

	if !md.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(&md, schedulerFinalizer) {
			r.releasePlacements(model)
			if err := r.patchMetadata(ctx, &md, func() { controllerutil.RemoveFinalizer(&md, schedulerFinalizer) }); err != nil {
				return ctrl.Result{}, err
			}
			r.recordDeletion(ctx, &md)
		}
		return ctrl.Result{}, nil
	}

	if !controllerutil.ContainsFinalizer(&md, schedulerFinalizer) {
		if err := r.patchMetadata(ctx, &md, func() { controllerutil.AddFinalizer(&md, schedulerFinalizer) }); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: requeueShortly}, nil
	}

	if err := r.syncSchedulerNodes(ctx); err != nil {
		logger.Error(err, "syncing GPU node inventory")
		return ctrl.Result{}, err
	}

	placementReq, err := validDeployment(&md, r.ModelVerify != nil && r.ModelVerify.AllowRemoteCode)
	if err != nil {
		return r.recordOutcome(ctx, &md, PhaseRejected, "", err)
	}

	// Rebuild the scheduler's whole view before the first placement decision
	// (see ensureRestored), so the order deployments reconcile in after a
	// restart cannot let a new one take a node a running one occupies.
	if err := r.ensureRestored(ctx); err != nil {
		return ctrl.Result{}, err
	}

	// No pod may run an image, or load model files, that cannot be verified.
	if res, stop, err := r.ensureVerifiable(ctx, &md, model); stop || err != nil {
		return res, err
	}

	if res, stop, err := r.settlePlacement(ctx, &md, model, placementReq); stop || err != nil {
		return res, err
	}

	// After a failed eval gate, the next pod waits out the backoff (the
	// rolled-back status write triggers this reconcile at once).
	if md.Status.ActivePod == "" {
		if wait := evalRetryWait(&md); wait > 0 {
			return ctrl.Result{RequeueAfter: wait}, nil
		}
		// Prefer a node where an idle pool pod can be taken over to one
		// where the pod would have to be cold-created.
		preferred, prefErr := r.nodesWithIdlePausePods(ctx, &md, placementReq)
		if prefErr != nil {
			return ctrl.Result{}, prefErr
		}
		placementReq.PreferredNodes = preferred
	}

	placement, err := r.Scheduler.Place(placementReq)
	if err != nil {
		if errors.Is(err, scheduler.ErrResidencyViolation) {
			return r.evictAndReplace(ctx, &md, model, err)
		}
		if errors.Is(err, scheduler.ErrNoCapacity) {
			if res, statusErr := r.recordOutcome(ctx, &md, PhasePending, "", err); statusErr != nil {
				return res, statusErr
			}
			return ctrl.Result{RequeueAfter: pendingRequeueInterval}, nil
		}
		return r.recordOutcome(ctx, &md, PhaseRejected, "", err)
	}

	logger.Info("model deployment scheduled", "model", model, "node", placement.NodeID, "mode", placement.Mode)

	podName, hijacked, err := r.hijackPausePod(ctx, &md, placement)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("hijacking pause pod: %w", err)
	}
	if !hijacked {
		// No idle pod in any matching PausePool: degrade to a cold-created
		// pod rather than leaving the deployment stuck (slower, but serves).
		podName, err = r.coldCreatePod(ctx, &md, placement)
		var backoff *podBackoffError
		if errors.As(err, &backoff) {
			// The previous pod failed (for example the kubelet could not
			// provide a requested GPU). Retry after the backoff window.
			if res, statusErr := r.recordOutcome(ctx, &md, PhasePending, string(placement.Mode), backoff); statusErr != nil {
				return res, statusErr
			}
			return ctrl.Result{RequeueAfter: backoff.after}, nil
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		logger.Info("pause pool empty, cold-created pod", "model", model, "pod", podName)
	}

	logger.Info("pod assigned", "model", model, "pod", podName)
	return r.reconcileAssigned(ctx, &md, model, podName, placement, placementReq)
}

// reconcileAssigned continues once md has a pod: a promoted, healthy pod
// is left serving (and a changed spec released beside it); otherwise the
// pod is gated.
func (r *ModelDeploymentReconciler) reconcileAssigned(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	model, podName string, placement scheduler.Placement, placementReq scheduler.PlacementRequest) (ctrl.Result,
	error) {
	logger := log.FromContext(ctx)
	if md.Status.Phase == PhaseServing && md.Status.ActivePod == podName {
		healthy, moved, err := r.servingPodHealthy(ctx, md)
		if err != nil {
			return ctrl.Result{}, err
		}
		if healthy {
			// Already promoted: don't re-gate it. A changed spec is released
			// beside it (reconcileRelease), never applied to it in place.
			// The serving label is re-checked, so it follows the status
			// after a manager restart or a failed patch.
			if err := r.syncServingLabel(ctx, md); err != nil {
				return ctrl.Result{}, err
			}
			return r.reconcileRelease(ctx, md, model, placementReq)
		}
		// The pod crashed, stopped passing readiness, finished, or is being
		// deleted. Fall through to the gate: it clears status.endpoint (the
		// proxy stops routing) and requires a fresh pass before traffic returns.
		logger.Info("serving pod is no longer ready at its published address; demoting", "model", model, "pod",
			podName, "endpoint", md.Status.Endpoint)
		md.Status.Rollout = nil // nothing is served while the gate runs again
		if moved {
			// The pod is ready, so the gate runs now. Withdraw the old address
			// before it does: another pod may already have it.
			if res, err := r.recordOutcome(ctx, md, PhaseWarming, string(placement.Mode), nil); err != nil {
				return res, err
			}
		}
	}
	if md.Status.Phase != PhaseServing {
		// Nothing is serving yet: a pod built for an earlier spec is
		// replaced rather than promoted.
		if res, stop, err := r.replaceStalePod(ctx, md, podName); stop || err != nil {
			return res, err
		}
	}
	md.Status.ActivePod = podName
	return r.runEvalGate(ctx, md, placement)
}

// servingPodHealthy reports whether md's promoted pod may keep receiving
// traffic: it still exists, is not finished or being deleted, is Ready, and is
// at the address that was published. moved is true when only the address is
// wrong: a machine that restarts keeps its pods, but gives them new addresses.
func (r *ModelDeploymentReconciler) servingPodHealthy(ctx context.Context,
	md *amphorav1beta1.ModelDeployment) (healthy, moved bool, err error) {
	var pod corev1.Pod
	if err := r.Get(ctx, client.ObjectKey{Namespace: md.Namespace, Name: md.Status.ActivePod}, &pod); err != nil {
		return false, false, client.IgnoreNotFound(err)
	}
	if !pod.DeletionTimestamp.IsZero() || isTerminal(&pod) || !podReady(&pod) {
		return false, false, nil
	}
	at := publishedAt(&pod, md.Status.Endpoint)
	return at, !at, nil
}

// publishedAt reports whether endpoint is an address of pod. Only the host is
// compared: the scheme and port depend on the manager's settings, and a manager
// upgrade must not take a running model out of service.
func publishedAt(pod *corev1.Pod, endpoint string) bool {
	_, hostPort, _ := strings.Cut(endpoint, "://")
	host := hostPort[:max(strings.LastIndex(hostPort, ":"), 0)]
	return host != "" && strings.Trim(host, "[]") == pod.Status.PodIP
}

// recordOutcome persists phase/effectivePackingMode/observedGeneration onto
// md's status subresource. placeErr, if non-nil, is logged for
// observability but doesn't itself make Reconcile return an error — a
// capacity miss or tenancy rejection is an expected, observable outcome,
// not a transient failure; only a failure to persist status is.
// A phase change other than a promotion (see recordPromotion) is added to the
// audit record once the status write succeeds.
func (r *ModelDeploymentReconciler) recordOutcome(ctx context.Context, md *amphorav1beta1.ModelDeployment, phase, packingMode string, placeErr error) (ctrl.Result, error) {
	if placeErr != nil {
		log.FromContext(ctx).Info("placement not scheduled", "phase", phase, "reason", placeErr)
	}
	from := md.Status.Phase
	md.Status.Phase = phase
	if phase != PhaseServing {
		md.Status.Endpoint = "" // only a gated, Serving pod may receive traffic
	}
	md.Status.EffectivePackingMode = packingMode
	md.Status.ObservedGeneration = md.Generation
	setReadyCondition(md, phase, placeErr)
	// Label-based routing (an inference gateway) stops before the status
	// says so. If the label cannot be removed the status is still written,
	// so the proxy stops routing, and the error retries the removal.
	var labelErr error
	if phase != PhaseServing {
		labelErr = r.syncServingLabel(ctx, md)
	}
	if err := r.Status().Update(ctx, md); err != nil {
		return ctrl.Result{}, err
	}
	if from != phase && phase != PhaseServing {
		r.recordPhaseChange(ctx, md, from, packingMode, placeErr)
	}
	if labelErr != nil {
		return ctrl.Result{}, labelErr
	}
	if phase == PhaseServing {
		// A missing label only withholds label-routed traffic; retry soon.
		if err := r.syncServingLabel(ctx, md); err != nil {
			log.FromContext(ctx).Error(err, "the serving pod could not be labelled; retrying", "pod", md.Status.ActivePod)
			return ctrl.Result{RequeueAfter: requeueShortly}, nil
		}
	}
	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ModelDeploymentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&amphorav1beta1.ModelDeployment{}).
		Owns(&corev1.Pod{}).
		// Node label (region, GPU capacity) or MIG slice changes must re-check the
		// deployments on that node promptly: residency is enforced on
		// reconcile, and nothing else triggers one for a healthy Serving
		// deployment.
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.deploymentsForNode),
			builder.WithPredicates(nodeCapacityChanged)).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.pendingDeployments),
			builder.WithPredicates(modelPodGone)).
		Complete(r)
}

// settlePlacement brings the scheduler's record of md in line with where its pod
// is, before md is placed. stop is true when md left its node; the next
// reconcile then places it again.
func (r *ModelDeploymentReconciler) settlePlacement(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	model string, req scheduler.PlacementRequest) (res ctrl.Result, stop bool, err error) {
	// A pod that a lost or drained node took with it is not waited for.
	if res, stop, err := r.moveOffUnavailableNode(ctx, md, model); stop || err != nil {
		return res, stop, err
	}

	// The scheduler is in memory: after a controller restart it has no record
	// of deployments whose pods are still running. Re-adopt them where they
	// actually are rather than re-placing, which could choose another node and
	// let a second workload share a node with a live SingleTenant pod.
	if _, placed := r.Scheduler.Placement(model); placed {
		return ctrl.Result{}, false, nil
	}
	observed, err := r.observedNode(ctx, md)
	if err != nil || observed == "" {
		return ctrl.Result{}, false, err
	}
	if _, restoreErr := r.Scheduler.Restore(req, observed); restoreErr != nil {
		res, err := r.evictAndReplace(ctx, md, model, restoreErr)
		return res, true, err
	}
	return ctrl.Result{}, false, nil
}

// observedNode returns the node of md's live pod (hijacked or cold-created),
// or "" if it has none. Pods are matched by the hijackedBy label the
// controller sets on every pod it assigns to a deployment.
func (r *ModelDeploymentReconciler) observedNode(ctx context.Context, md *amphorav1beta1.ModelDeployment) (string, error) {
	var owned corev1.PodList
	if err := r.List(ctx, &owned, client.InNamespace(md.Namespace), client.MatchingLabels{hijackedByLabel: md.Name}); err != nil {
		return "", fmt.Errorf("listing pods to find the observed node: %w", err)
	}
	for _, p := range servingPods(owned.Items) {
		if p.Spec.NodeName != "" {
			return p.Spec.NodeName, nil
		}
	}
	return "", nil
}

// observedCandidateNode returns the node of md's release candidate, if any.
func (r *ModelDeploymentReconciler) observedCandidateNode(ctx context.Context, md *amphorav1beta1.ModelDeployment) (string, error) {
	var owned corev1.PodList
	if err := r.List(ctx, &owned, client.InNamespace(md.Namespace),
		client.MatchingLabels{hijackedByLabel: md.Name, roleLabel: roleCandidate}); err != nil {
		return "", fmt.Errorf("listing release candidates: %w", err)
	}
	for _, p := range activePods(owned.Items) {
		if p.Spec.NodeName != "" {
			return p.Spec.NodeName, nil
		}
	}
	return "", nil
}

// evictAndReplace handles a deployment whose live placement can no longer be
// kept: it is outside its allowedRegions (the spec changed or the node
// was relabeled), or it cannot be re-adopted at the node its pod occupies
// after a restart. The placement is released and the pod deleted so nothing
// keeps running somewhere the rules forbid, then the deployment is re-placed
// from scratch on the next reconcile (Pending if no suitable node exists).
// Traffic stops because status.endpoint is cleared by the non-Serving phase.
func (r *ModelDeploymentReconciler) evictAndReplace(ctx context.Context, md *amphorav1beta1.ModelDeployment, model string, cause error) (ctrl.Result, error) {
	log.FromContext(ctx).Info("evicting: live placement violates current constraints", "model", model, "reason", cause.Error())
	if err := r.deleteOwnedPods(ctx, md); err != nil {
		return ctrl.Result{}, err
	}
	r.releasePlacements(model)
	md.Status.ActivePod = ""
	md.Status.CandidatePod = ""
	md.Status.Rollout = nil
	if res, err := r.recordOutcome(ctx, md, PhasePending, "", fmt.Errorf("%w: %w", errEvicted, cause)); err != nil {
		return res, err
	}
	return ctrl.Result{RequeueAfter: time.Second}, nil
}

// deleteOwnedPods force-deletes every pod assigned to md (no drain).
func (r *ModelDeploymentReconciler) deleteOwnedPods(ctx context.Context, md *amphorav1beta1.ModelDeployment) error {
	var owned corev1.PodList
	if err := r.List(ctx, &owned, client.InNamespace(md.Namespace), client.MatchingLabels{hijackedByLabel: md.Name}); err != nil {
		return fmt.Errorf("listing pods to evict: %w", err)
	}
	for i := range owned.Items {
		if err := r.Delete(ctx, &owned.Items[i], client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("evicting pod %s: %w", owned.Items[i].Name, err)
		}
	}
	return nil
}

// placementRequestFor derives the Packing Scheduler request from md's spec. An
// unparseable gpuFraction is an error (the webhook normally rejects it first).
func placementRequestFor(md *amphorav1beta1.ModelDeployment) (scheduler.PlacementRequest, error) {
	vramMB, err := ParseGPUFractionVRAMMB(md.Spec.GPUFraction)
	if err != nil {
		return scheduler.PlacementRequest{}, err
	}
	requestedMode, err := GPUFractionToPackingMode(md.Spec.GPUFraction)
	if err != nil {
		return scheduler.PlacementRequest{}, err
	}
	return scheduler.PlacementRequest{
		Model:              md.Namespace + "/" + md.Name,
		Group:              md.Namespace + "/" + md.Name,
		TenancyClass:       md.Spec.TenancyClass,
		VRAMMB:             vramMB,
		RequestedMode:      requestedMode,
		MaxColocatedModels: md.Spec.MaxColocatedModels,
		AllowedRegions:     md.Spec.AllowedRegions,
		MIGSlices:          migSlices(resourcesOrEmpty(md.Spec.Resources).Limits),
		GPUDevices:         gpuDevices(resourcesOrEmpty(md.Spec.Resources).Limits),
	}, nil
}

// ensureRestored rebuilds the scheduler's placements from the cluster, once.
// The scheduler is in memory, so after a controller restart (or a new leader
// taking over) it is empty while pods keep running. Restoring a deployment
// only when it itself reconciles left a window in which a NEW deployment,
// reconciled first, could be placed on a node a running SingleTenant one
// occupies. Doing the whole rebuild up front, before any placement
// decision, makes reconcile order irrelevant.
//
// A deployment that cannot be restored (its node no longer fits, or is not a
// GPU node) is skipped here: its own reconcile re-checks and evicts it. The
// rebuild is retried on the next reconcile if listing fails, so a failure
// never leaves placement running on a partial view.
func (r *ModelDeploymentReconciler) ensureRestored(ctx context.Context) error {
	r.restoreMu.Lock()
	defer r.restoreMu.Unlock()
	if r.restored {
		return nil
	}
	if err := r.syncSchedulerNodes(ctx); err != nil {
		return fmt.Errorf("syncing GPU nodes before restoring placements: %w", err)
	}
	var all amphorav1beta1.ModelDeploymentList
	if err := r.List(ctx, &all); err != nil {
		return fmt.Errorf("listing ModelDeployments to restore placements: %w", err)
	}
	logger := log.FromContext(ctx)
	restoredCount := 0
	for i := range all.Items {
		md := &all.Items[i]
		node, err := r.observedNode(ctx, md)
		if err != nil {
			return err
		}
		if node == "" {
			continue
		}
		req, err := placementRequestFor(md)
		if err != nil {
			continue // invalid spec: its own reconcile rejects it
		}
		if _, err := r.Scheduler.Restore(req, node); err != nil {
			logger.Info("could not restore placement; its reconcile will re-check", "model", req.Model, "node", node, "reason", err.Error())
			continue
		}
		restoredCount++
		// A release in progress holds room for its candidate too.
		cnode, err := r.observedCandidateNode(ctx, md)
		if err != nil {
			return err
		}
		if cnode != "" {
			if _, err := r.Scheduler.Restore(candidateRequest(req), cnode); err != nil {
				logger.Info("could not restore a release candidate; its release restarts", "model", req.Model,
					"node", cnode, "reason", err.Error())
			}
		}
	}
	r.restored = true
	logger.Info("scheduler placements rebuilt from cluster state", "restored", restoredCount, "deployments", len(all.Items))
	return nil
}
