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
	"time"

	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// GatedSinceAnnotation on an enforced namespace holds the time (RFC 3339,
// UTC) the manager first saw it enforced. The pod gate's webhooks fail
// closed, so every pod created in the namespace after that time went
// through the gate (or was created by the manager itself, which checks its
// own pods); a pod created earlier may never have been checked. A pod's
// creation time is set by the API server, so it cannot be backdated.
// Only cluster administrators can change namespace annotations; do not edit
// this one by hand.
const GatedSinceAnnotation = "amphora.amphora.sh/gated-since"

//+kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;update;patch

// GatedNamespaceReconciler stamps enforced namespaces with
// GatedSinceAnnotation, and removes the stamp when a namespace is no longer
// enforced or carries the cloud provider's own labels (cloudOwned), so a
// namespace enforced again gets a new time.
type GatedNamespaceReconciler struct {
	client.Client
	// Now returns the current time; time.Now when nil.
	Now func() time.Time
	// Sleep waits for d or until ctx ends; a timer when nil.
	Sleep func(ctx context.Context, d time.Duration)
}

// SetupWithManager watches namespaces.
func (r *GatedNamespaceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("gated-namespace").
		For(&corev1.Namespace{}).
		Complete(r)
}

// Reconcile adds or removes the stamp.
func (r *GatedNamespaceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var ns corev1.Namespace
	if err := r.Get(ctx, req.NamespacedName, &ns); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	enforced := ns.Labels[GateLabel] == GateEnforce && !cloudOwned(&ns)
	_, stamped := GatedSince(&ns)
	_, present := ns.Annotations[GatedSinceAnnotation]
	switch {
	case enforced && !stamped:
		now := time.Now
		if r.Now != nil {
			now = r.Now
		}
		patch := client.MergeFrom(ns.DeepCopy())
		if ns.Annotations == nil {
			ns.Annotations = map[string]string{}
		}
		// Rounded up to the next second: creation times have whole seconds,
		// so a pod created in the same second as the label is not trusted.
		// Written only once that second has come, so that every pod created
		// after the stamp appears has a creation time at or after it.
		at := now().UTC()
		stamp := at.Truncate(time.Second).Add(time.Second)
		r.sleep(ctx, stamp.Sub(at))
		if ctx.Err() != nil {
			return ctrl.Result{}, ctx.Err()
		}
		ns.Annotations[GatedSinceAnnotation] = stamp.Format(time.RFC3339)
		if err := r.Patch(ctx, &ns, patch); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		log.FromContext(ctx).Info("namespace enforced by the pod gate", "namespace", ns.Name,
			"gatedSince", ns.Annotations[GatedSinceAnnotation])
	case !enforced && present:
		patch := client.MergeFrom(ns.DeepCopy())
		delete(ns.Annotations, GatedSinceAnnotation)
		if err := r.Patch(ctx, &ns, patch); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}
	return ctrl.Result{}, nil
}

func (r *GatedNamespaceReconciler) sleep(ctx context.Context, d time.Duration) {
	if r.Sleep != nil {
		r.Sleep(ctx, d)
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// Labels Azure Kubernetes Service puts on its own namespaces.
const (
	aksControlPlaneLabel = "control-plane"
	aksManagedByLabel    = "kubernetes.azure.com/managedby"
	aksManagedByAKS      = "aks"
)

// cloudOwned reports whether ns carries the labels of a namespace AKS runs
// itself. AKS can keep the API server from calling webhooks there, so the
// pod gate proves nothing about its pods. Any value of control-plane counts:
// which values AKS excludes is its own choice.
func cloudOwned(ns *corev1.Namespace) bool {
	_, controlPlane := ns.Labels[aksControlPlaneLabel]
	return controlPlane || ns.Labels[aksManagedByLabel] == aksManagedByAKS
}

// GatedSince returns the time from which every pod created in ns went
// through the pod gate: false when ns is not enforced, when the webhooks may
// not be called there (cloudOwned) or when it has no valid stamp.
func GatedSince(ns *corev1.Namespace) (time.Time, bool) {
	if ns.Labels[GateLabel] != GateEnforce || cloudOwned(ns) {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, ns.Annotations[GatedSinceAnnotation])
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// AdmittedByGate reports whether pod, in namespace ns, was created after ns
// was enforced, so went through the pod gate. Fails closed: false for a
// namespace that is not enforced, not yet stamped or cloudOwned.
func AdmittedByGate(ns *corev1.Namespace, pod *corev1.Pod) bool {
	since, ok := GatedSince(ns)
	return ok && pod.Namespace == ns.Name && !pod.CreationTimestamp.Time.Before(since)
}
