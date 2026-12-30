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
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
	"github.com/amphoralabs/amphora/internal/scheduler"
)

// hijackedByLabel records which ModelDeployment a formerly-idle pause pod
// now belongs to, for observability/audit (mirrors the Proxy's
// X-Amphora-Model/Tenant header-tagging convention).
const hijackedByLabel = "amphora.amphora.sh/hijacked-by"

// nvidiaRuntimeClassName is the RuntimeClass every pause pod is created
// with (internal/controller/pausepool_controller.go's newPausePod) so its
// container gets GPU access from the start.
// This is a placeholder convention — like NodeVRAMLabel/NodeMIGCapableLabel,
// it assumes a RuntimeClass named "nvidia" already exists in-cluster (e.g.
// via the NVIDIA GPU Operator) rather than provisioning one. It cannot be
// set at hijack time: Kubernetes rejects any post-creation change to
// spec.runtimeClassName on a running pod.
const nvidiaRuntimeClassName = "nvidia"

// modelAnnotation is the pod annotation hijackPausePod sets to the claiming
// ModelDeployment's name. The pause pod's AMPHORA_MODEL env var is wired at
// creation time as a downward-API reference to this annotation (see
// newPausePod) — pod metadata is mutable post-creation even though env
// entries themselves are not, so setting this annotation before the image
// swap is what lets the hijacked container start up already knowing which
// model it's serving.
const modelAnnotation = "amphora.amphora.sh/model"

// coldStartLabel marks a pod created by coldCreatePod (pool had no idle pod)
// rather than hijacked from a PausePool, so degraded cold-starts are
// distinguishable in audit/cost tooling.
const coldStartLabel = "amphora.amphora.sh/cold-start"

// coldCreateFallbacks counts how often a ModelDeployment had to be served by
// a freshly created pod because no matching PausePool had an idle one. A
// sustained non-zero rate means pools are undersized.
var coldCreateFallbacks = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: metricsNamespace,
	Subsystem: metricsSubsystem,
	Name:      "cold_create_fallbacks_total",
	Help:      "ModelDeployments served by a cold-created pod because no PausePool had an idle pod, by tenancy class.",
}, []string{"tenancy_class"})

func init() {
	ctrlmetrics.Registry.MustRegister(coldCreateFallbacks)
}

// hijackPausePod finds an idle pod from a PausePool matching placement
// (same namespace as md, same node, tenancyClass, and resolved packing
// mode) and patches it in place — container image plus the annotation its
// downward-API AMPHORA_MODEL env var reads from (RuntimeClass
// and the env var's shape are fixed earlier, at pool-fill time, since
// Kubernetes forbids changing those on a running pod — see newPausePod) —
// then re-parents its owner reference from the PausePool to md so the pool
// reconciler stops managing it and native GC ties its lifecycle to md
// instead.
//
// It is idempotent: if md.Status.ActivePod already names a pod that still
// exists, that pod is returned unchanged rather than hijacking a second one
// (Reconcile calls this on every reconcile once Scheduled, not just once).
//
// Returns hijacked=false, err=nil when no matching PausePool currently has
// an idle pod — this is an expected, retryable outcome (pool cold/
// exhausted), not an error; the caller then falls back to cold-creating a
// pod.
func (r *ModelDeploymentReconciler) hijackPausePod(ctx context.Context, md *amphorav1beta1.ModelDeployment, placement scheduler.Placement) (podName string, hijacked bool, err error) {
	if md.Status.ActivePod != "" {
		var existing corev1.Pod
		err := r.Get(ctx, client.ObjectKey{Namespace: md.Namespace, Name: md.Status.ActivePod}, &existing)
		if err == nil {
			return md.Status.ActivePod, true, nil
		}
		if !apierrors.IsNotFound(err) {
			return "", false, err
		}
		// Previously hijacked pod is gone (deleted/evicted externally):
		// fall through and attempt a fresh hijack below.
	}

	// Adopt a pod this deployment already hijacked (or cold-created) if
	// status.activePod was lost, e.g. the status write after a successful
	// hijack hit a conflict. Without this the next reconcile would hijack a
	// second pod and orphan the first.
	var mine corev1.PodList
	if err := r.List(ctx, &mine, client.InNamespace(md.Namespace), client.MatchingLabels{hijackedByLabel: md.Name}); err != nil {
		return "", false, fmt.Errorf("listing pods owned by %s: %w", md.Name, err)
	}
	if owned := servingPods(mine.Items); len(owned) > 0 {
		sort.Slice(owned, func(i, j int) bool { return owned[i].Name < owned[j].Name })
		return owned[0].Name, true, nil
	}

	if !canHijack(md) {
		return "", false, nil
	}
	pool, pod, err := r.findIdlePausePod(ctx, md, placement)
	if err != nil {
		return "", false, err
	}
	if pool == nil {
		return "", false, nil
	}

	if err := r.patchHijackedPod(ctx, md, pool, pod); err != nil {
		return "", false, err
	}
	return pod.Name, true, nil
}

// canHijack reports whether md may take a pool pod at all. A pool pod's
// readiness probe is fixed at the default port, so only a deployment probing
// that port can hijack one; others cold-create. A deployment with model files
// always cold-creates: its files must be verified by an init container, which
// a running pool pod cannot gain; nor can it gain the server's own args, env
// or volumes.
func canHijack(md *amphorav1beta1.ModelDeployment) bool {
	return probePortFor(md) == defaultProbePort && md.Spec.ModelFiles == nil && !hasServerConfig(md)
}

// findIdlePausePod locates the first (by pool name, then pod name, for
// determinism) idle pod from a PausePool in md.Namespace whose nodeName/
// tenancyClass/resolved packing mode match placement. Returns a nil pool
// when no matching pool currently has an idle pod.
func (r *ModelDeploymentReconciler) findIdlePausePod(ctx context.Context, md *amphorav1beta1.ModelDeployment, placement scheduler.Placement) (*amphorav1beta1.PausePool, *corev1.Pod, error) {
	pools, err := r.matchingPausePools(ctx, md, placement.Mode)
	if err != nil {
		return nil, nil, err
	}
	for i := range pools {
		pool := &pools[i]
		if pool.Spec.NodeName != placement.NodeID {
			continue
		}
		idle, err := r.idlePausePods(ctx, pool)
		if err != nil {
			return nil, nil, err
		}
		if len(idle) == 0 {
			continue
		}
		pod := idle[0]
		return pool, &pod, nil
	}
	return nil, nil, nil
}

// nodesWithIdlePausePods lists the nodes holding an idle pod that md could
// hijack if it were placed there, so placement can choose one of them before
// a node where it would have to cold-create. Empty when md cannot hijack at
// all or its request does not resolve to a packing mode (placement then
// refuses it with the reason).
func (r *ModelDeploymentReconciler) nodesWithIdlePausePods(ctx context.Context, md *amphorav1beta1.ModelDeployment, req scheduler.PlacementRequest) ([]string, error) {
	if !canHijack(md) {
		return nil, nil
	}
	mode, err := scheduler.ResolvePackingMode(req.TenancyClass, req.RequestedMode)
	if err != nil {
		return nil, nil
	}
	pools, err := r.matchingPausePools(ctx, md, mode)
	if err != nil {
		return nil, err
	}
	var nodes []string
	for i := range pools {
		idle, err := r.idlePausePods(ctx, &pools[i])
		if err != nil {
			return nil, err
		}
		if len(idle) > 0 && !slices.Contains(nodes, pools[i].Spec.NodeName) {
			nodes = append(nodes, pools[i].Spec.NodeName)
		}
	}
	return nodes, nil
}

// matchingPausePools returns md.Namespace's PausePools, sorted by name, whose
// pods md may take on whichever node they run: same tenancyClass, the same
// resolved packing mode and exactly md's resources.
func (r *ModelDeploymentReconciler) matchingPausePools(ctx context.Context, md *amphorav1beta1.ModelDeployment, mode scheduler.PackingMode) ([]amphorav1beta1.PausePool, error) {
	var pools amphorav1beta1.PausePoolList
	if err := r.List(ctx, &pools, client.InNamespace(md.Namespace)); err != nil {
		return nil, fmt.Errorf("listing PausePools: %w", err)
	}

	candidates := make([]amphorav1beta1.PausePool, 0, len(pools.Items))
	for _, pool := range pools.Items {
		if pool.Spec.TenancyClass != md.Spec.TenancyClass {
			continue
		}
		requestedMode, err := GPUSliceToPackingMode(pool.Spec.GPUSlice)
		if err != nil {
			continue // malformed pool spec; PausePoolReconciler already surfaces this on the pool's own status
		}
		resolvedMode, err := scheduler.ResolvePackingMode(pool.Spec.TenancyClass, requestedMode)
		if err != nil || resolvedMode != mode {
			continue
		}
		// A running pod's resources cannot change, so a deployment may only
		// take a pool pod that already holds exactly the GPU/CPU/memory it
		// asked for. Silently handing it different resources would be worse
		// than the slower cold-create path.
		if !apiequality.Semantic.DeepEqual(resourcesOrEmpty(pool.Spec.Resources), resourcesOrEmpty(md.Spec.Resources)) {
			log.FromContext(ctx).Info("skipping PausePool: its resources differ from the deployment's",
				"pool", pool.Name, "model", md.Name)
			continue
		}
		candidates = append(candidates, pool)
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Name < candidates[j].Name })
	return candidates, nil
}

// idlePausePods returns pool's live pods, sorted by name.
func (r *ModelDeploymentReconciler) idlePausePods(ctx context.Context, pool *amphorav1beta1.PausePool) ([]corev1.Pod, error) {
	var podList corev1.PodList
	if err := r.List(ctx, &podList, client.InNamespace(pool.Namespace), client.MatchingLabels{poolNameLabel: pool.Name}); err != nil {
		return nil, fmt.Errorf("listing pods for PausePool %s: %w", pool.Name, err)
	}
	idle := activePods(podList.Items)
	sort.Slice(idle, func(i, j int) bool { return idle[i].Name < idle[j].Name })
	return idle, nil
}

// patchHijackedPod mutates pod in place and re-parents its controller
// owner reference from pool to md, then persists both in a single Update.
// Only metadata (labels/annotations, always mutable) and
// spec.containers[*].image are touched — Kubernetes rejects any other
// spec.containers[*] or spec.runtimeClassName change on a running pod, so
// those are fixed at pool-fill time instead (see newPausePod).
func (r *ModelDeploymentReconciler) patchHijackedPod(ctx context.Context, md *amphorav1beta1.ModelDeployment, pool *amphorav1beta1.PausePool, pod *corev1.Pod) error {
	if len(pod.Spec.Containers) == 0 {
		return fmt.Errorf("pause pod %s/%s has no containers to hijack", pod.Namespace, pod.Name)
	}
	original := pod.DeepCopy()
	// Set before the image swap below: the kubelet resolves
	// newPausePod's AMPHORA_MODEL downward-API env var against the pod's
	// annotations at container (re)start, so this must already be in
	// place by the time the image change triggers that restart.
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[modelAnnotation] = md.Name
	pod.Annotations[generationAnnotation] = strconv.FormatInt(md.Generation, 10)

	pod.Spec.Containers[0].Image = md.Spec.Image

	delete(pod.Labels, pausePodLabel)
	delete(pod.Labels, poolNameLabel)
	delete(pod.Labels, pausePodTenancyLabel)
	delete(pod.Labels, pausePodGPUSliceLabel)
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	pod.Labels[hijackedByLabel] = md.Name

	if err := controllerutil.RemoveControllerReference(pool, pod, r.Scheme); err != nil {
		return fmt.Errorf("removing PausePool owner reference: %w", err)
	}
	if err := controllerutil.SetControllerReference(md, pod, r.Scheme); err != nil {
		return fmt.Errorf("setting ModelDeployment owner reference: %w", err)
	}

	// Merge-patch rather than Update: the kubelet writes to the pod
	// concurrently, so a whole-object Update with a stale resourceVersion
	// conflicts. A single controller worker per object makes the lost
	// optimistic lock safe.
	if err := r.Patch(ctx, pod, client.MergeFrom(original)); err != nil {
		return fmt.Errorf("patching hijacked pod: %w", err)
	}
	return nil
}

// coldCreatePod is the fallback when no PausePool has an idle pod: it
// creates a pod for md directly, pre-bound to placement.NodeID (skipping the
// kube-scheduler, same as pool pods) with the serving image, nvidia
// RuntimeClass, and model env set at creation. It is slower than a hijack —
// the node pays full pod-start latency — but never leaves a deployment stuck.
//
// Idempotent via a deterministic pod name: an AlreadyExists error (e.g. the
// status write after a previous create failed) adopts the existing pod
// instead of creating a duplicate.
func (r *ModelDeploymentReconciler) coldCreatePod(ctx context.Context, md *amphorav1beta1.ModelDeployment, placement scheduler.Placement) (string, error) {
	name, err := r.freePodName(ctx, md.Namespace, md.Name+"-serve")
	if err != nil {
		return "", err
	}
	return r.coldCreatePodAs(ctx, md, placement, name, false)
}

// coldCreatePodAs creates md's pod named name; a candidate is the pod of a
// release in progress (see reconcileRelease).
func (r *ModelDeploymentReconciler) coldCreatePodAs(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	placement scheduler.Placement, name string, candidate bool) (string, error) {
	runtimeClass := nvidiaRuntimeClassName
	labels := map[string]string{hijackedByLabel: md.Name, coldStartLabel: labelValueTrue}
	if candidate {
		labels[roleLabel] = roleCandidate
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: md.Namespace,
			Labels:    labels,
			Annotations: map[string]string{
				modelAnnotation:      md.Name,
				generationAnnotation: strconv.FormatInt(md.Generation, 10),
			},
		},
		Spec: corev1.PodSpec{
			NodeName:         placement.NodeID,
			RuntimeClassName: &runtimeClass,
			Containers: []corev1.Container{{
				Name:           "model",
				Image:          md.Spec.Image,
				Resources:      resourcesOrEmpty(md.Spec.Resources),
				ReadinessProbe: readinessProbe(probePortFor(md)),
				Lifecycle:      drainBeforeStop(),
				Env: []corev1.EnvVar{
					{Name: tenancyClassEnv, Value: string(md.Spec.TenancyClass)},
					{Name: "AMPHORA_MODEL", Value: md.Name},
				},
			}},
		},
	}
	applyServerConfig(pod, md)
	if r.PodTLS.Enabled() {
		pod.Spec.Containers = append(pod.Spec.Containers, r.PodTLS.sidecar(probePortFor(md)))
		pod.Spec.Volumes = append(pod.Spec.Volumes, r.PodTLS.volume())
	}
	if md.Spec.ModelFiles != nil {
		if r.ModelVerify == nil {
			return "", errors.New("modelFiles cannot be verified: model verification is not configured")
		}
		r.ModelVerify.addModelVerification(pod, md)
	}
	if err := controllerutil.SetControllerReference(md, pod, r.Scheme); err != nil {
		return "", fmt.Errorf("setting ModelDeployment owner reference: %w", err)
	}
	if err := r.Create(ctx, pod); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return "", fmt.Errorf("creating cold-start pod: %w", err)
		}
		var existing corev1.Pod
		if getErr := r.Get(ctx, client.ObjectKeyFromObject(pod), &existing); getErr != nil {
			return "", getErr
		}
		if !existing.DeletionTimestamp.IsZero() {
			return "", fmt.Errorf("cold-start pod %s still terminating; will retry", pod.Name)
		}
		if isTerminal(&existing) {
			// The previous attempt was rejected or finished. Keep it as
			// evidence for the backoff window; after that, remove it so the
			// next reconcile creates a fresh one.
			if rem := failedPodBackoffRemaining(&existing); rem > 0 {
				return "", &podBackoffError{after: rem, message: podFailureMessage(&existing)}
			}
			if delErr := r.Delete(ctx, &existing, client.GracePeriodSeconds(0)); delErr != nil && !apierrors.IsNotFound(delErr) {
				return "", delErr
			}
			return "", &podBackoffError{after: time.Second, message: podFailureMessage(&existing) + " (replacing)"}
		}
		return pod.Name, nil
	}
	if !candidate {
		coldCreateFallbacks.WithLabelValues(string(md.Spec.TenancyClass)).Inc()
	}
	return pod.Name, nil
}

// probePortFor returns the port the eval gate and readiness probe use for md.
func probePortFor(md *amphorav1beta1.ModelDeployment) int32 {
	if md.Spec.EvalGate.ProbePort != 0 {
		return md.Spec.EvalGate.ProbePort
	}
	return defaultProbePort
}
