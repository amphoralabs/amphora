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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
)

// When a node disappears without its Node object being deleted, Kubernetes
// marks it not ready and, some minutes later, marks its pods for deletion. The
// deletion never completes, because only the node itself can confirm that a pod
// has stopped. A deployment whose pod is in that state is therefore placed again
// without waiting. The old pod is left alone, not force-deleted: it may still be
// running on a node that only lost its network, so it keeps counting for the
// sharing rules there (podsOnNodes) until the node is back and has stopped it.
//
// Kubernetes decides when a pod is given up, not Amphora: it holds back when
// many nodes stop reporting at once, which usually means that the control plane
// is at fault and the models are still running.
//
// A cordoned node is treated the same way, so a drained model starts elsewhere
// instead of on the node that is being emptied.

// nodeUnavailable reports whether n takes nothing new: it is cordoned, or it is
// known not to be ready.
func nodeUnavailable(n *corev1.Node) bool {
	if n.Spec.Unschedulable {
		return true
	}
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status != corev1.ConditionTrue
		}
	}
	return false
}

// unavailable reports whether the node called name is unavailable or gone.
func unavailable(ctx context.Context, c client.Reader, name string) (bool, error) {
	var node corev1.Node
	if err := c.Get(ctx, client.ObjectKey{Name: name}, &node); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}
	return nodeUnavailable(&node), nil
}

// leaveUnavailableNodes frees md's placement, and its release candidate's, if
// it is on an unavailable node with no live pod there any more, so that the pod
// is placed again elsewhere. It returns the node when that node took the
// serving pod with it.
func (r *ModelDeploymentReconciler) leaveUnavailableNodes(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	model string) (string, error) {
	candidate, err := r.observedCandidateNode(ctx, md)
	if err != nil {
		return "", err
	}
	if p, placed := r.Scheduler.Placement(candidateKey(model)); placed && candidate == "" {
		gone, err := unavailable(ctx, r.Client, p.NodeID)
		if err != nil {
			return "", err
		}
		if gone {
			r.Scheduler.Release(candidateKey(model))
		}
	}

	serving, err := r.observedNode(ctx, md)
	if err != nil || serving != "" {
		return "", err
	}
	node, err := r.lastNode(ctx, md, model)
	if err != nil || node == "" {
		return "", err
	}
	gone, err := unavailable(ctx, r.Client, node)
	if err != nil || !gone {
		return "", err
	}
	r.Scheduler.Release(model)
	if md.Status.ActivePod == "" {
		return "", nil
	}
	return node, nil
}

// lastNode is where md is placed or, after a controller restart, where its pod
// that is being deleted runs; empty when there is neither.
func (r *ModelDeploymentReconciler) lastNode(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	model string) (string, error) {
	if p, placed := r.Scheduler.Placement(model); placed {
		return p.NodeID, nil
	}
	if md.Status.ActivePod == "" {
		return "", nil
	}
	var pod corev1.Pod
	err := r.Get(ctx, client.ObjectKey{Namespace: md.Namespace, Name: md.Status.ActivePod}, &pod)
	return pod.Spec.NodeName, client.IgnoreNotFound(err)
}

// moveOffUnavailableNode takes md out of traffic if a lost or drained node took
// its pod (stop is then true); the next reconcile places it again.
func (r *ModelDeploymentReconciler) moveOffUnavailableNode(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	model string) (res ctrl.Result, stop bool, err error) {
	node, err := r.leaveUnavailableNodes(ctx, md, model)
	if err != nil || node == "" {
		return ctrl.Result{}, false, err
	}
	log.FromContext(ctx).Info("the pod's node is lost or drained; placing the model again", "model", md.Name,
		"pod", md.Status.ActivePod, "node", node)
	md.Status.ActivePod = ""
	md.Status.Rollout = nil
	if res, err := r.recordOutcome(ctx, md, PhasePending, "", fmt.Errorf("%w: %w", errEvicted,
		errors.New("node "+node+" is not ready or cordoned"))); err != nil {
		return res, true, err
	}
	return ctrl.Result{RequeueAfter: time.Second}, true, nil
}

// freePodName returns name, or a variant of it while a pod of that name is
// being deleted on an unavailable node and so may never go away. The variant is
// derived from that pod, so asking again gives the same answer.
func (r *ModelDeploymentReconciler) freePodName(ctx context.Context, namespace, name string) (string, error) {
	free := name
	for {
		var pod corev1.Pod
		if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: free}, &pod); err != nil {
			return free, client.IgnoreNotFound(err)
		}
		if pod.DeletionTimestamp.IsZero() {
			return free, nil
		}
		gone, err := unavailable(ctx, r.Client, pod.Spec.NodeName)
		if err != nil {
			return "", err
		}
		if !gone {
			return free, nil
		}
		free = fmt.Sprintf("%s-%.8s", name, pod.UID)
	}
}

// candidatePodName is the name of the pod for the release of md's current
// spec: the one already started for it, or a free one.
func (r *ModelDeploymentReconciler) candidatePodName(ctx context.Context,
	md *amphorav1beta1.ModelDeployment) (string, error) {
	if name := md.Status.CandidatePod; name != "" {
		var pod corev1.Pod
		if err := r.Get(ctx, client.ObjectKey{Namespace: md.Namespace, Name: name}, &pod); err == nil {
			if gen, ok := podGeneration(&pod); ok && gen == md.Generation && pod.DeletionTimestamp.IsZero() {
				return name, nil
			}
		} else if !apierrors.IsNotFound(err) {
			return "", err
		}
	}
	return r.freePodName(ctx, md.Namespace, fmt.Sprintf("%s-serve-%d", md.Name, md.Generation))
}

// poolNodeUnavailable reports whether pool's node takes nothing new.
func (r *PausePoolReconciler) poolNodeUnavailable(ctx context.Context, pool *amphorav1beta1.PausePool) bool {
	gone, err := unavailable(ctx, r.Client, pool.Spec.NodeName)
	return err == nil && gone
}
