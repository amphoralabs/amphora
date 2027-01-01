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
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Model servers Amphora does not run (llm-d, KServe, ...) behind an inference
// gateway: the manager publishes which model names their InferencePools
// serve, and whether each may be approved, in one ConfigMap in its own
// namespace; the gateway's access check reads only that ConfigMap.
const (
	// ExternalModelsConfigMap is the ConfigMap's name; ExternalModelsKey its
	// data key, a JSON ExternalModels.
	ExternalModelsConfigMap = "amphora-external-models"
	ExternalModelsKey       = "models.json"
	// ModelsAnnotation on an InferencePool lists the model names it serves,
	// comma-separated, as clients send them in the request body's "model".
	ModelsAnnotation = "amphora.amphora.sh/models"

	reasonServable       = "Servable"
	reasonNotGated       = "NamespaceNotGated"
	reasonCloudOwned     = "NamespaceHasCloudLabels"
	reasonNotStamped     = "NamespaceNotStamped"
	reasonNoPods         = "NoReadyPods"
	reasonUncheckedPods  = "PodsNotThroughGate"
	reasonUnknownPool    = "UnsupportedSelector"
	externalModelsMaxLen = 253
	// externalModelsRecheck rewrites the ConfigMap if it was deleted or
	// edited, even when nothing it is computed from changed.
	externalModelsRecheck = 10 * time.Minute
)

// InferencePoolGVK and LLMInferenceServiceGroup name the kinds read without
// their Go types.
var InferencePoolGVK = schema.GroupVersionKind{Group: "inference.networking.k8s.io", Version: "v1",
	Kind: "InferencePool"}

const LLMInferenceServiceGroup = "serving.kserve.io"

// ExternalModels is what the manager publishes.
type ExternalModels struct {
	Declarations []ExternalModel `json:"declarations"`
}

// ExternalModel is one model name declared by one InferencePool.
type ExternalModel struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Pool      string `json:"pool"`
	// Servable: the pool's namespace is gated and stamped, every pod it
	// selects was created at or after the stamp, and one of them is ready.
	Servable bool   `json:"servable"`
	Reason   string `json:"reason"`
}

// ValidExternalModelName reports whether name may be used as a model name
// of a server Amphora does not run: 1-253 characters from [A-Za-z0-9._:/-],
// no "..", no empty path segment, not starting or ending with "/".
func ValidExternalModelName(name string) bool {
	if name == "" || len(name) > externalModelsMaxLen || strings.Contains(name, "..") ||
		strings.Contains(name, "//") || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") {
		return false
	}
	for _, c := range name {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("._:/-", c)
		if !ok {
			return false
		}
	}
	return true
}

//+kubebuilder:rbac:groups=inference.networking.k8s.io,resources=inferencepools,verbs=get;list;watch
//+kubebuilder:rbac:groups=serving.kserve.io,resources=llminferenceservices,verbs=get;list;watch
//+kubebuilder:rbac:groups="",namespace=system,resources=configmaps,verbs=get;create;update

// ExternalModelsReconciler keeps the ConfigMap in step with the cluster's
// InferencePools, their pods and the gated namespaces.
type ExternalModelsReconciler struct {
	client.Client
	// APIReader reads the ConfigMap uncached: the manager keeps no
	// ConfigMap informer (its RBAC allows only get outside its namespace).
	APIReader client.Reader
	// Namespace is where the ConfigMap is written (the manager's own).
	Namespace string
	// KServe is the served version of KServe's LLMInferenceService, when it
	// is installed: pools it owns get their names from its spec.model.name.
	KServe schema.GroupVersionKind
}

// SetupWithManager watches everything the answer depends on, all mapped to
// the one ConfigMap.
func (r *ExternalModelsReconciler) SetupWithManager(mgr ctrl.Manager) error {
	key := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: r.Namespace,
			Name: ExternalModelsConfigMap}}}
	})
	pool := &unstructured.Unstructured{}
	pool.SetGroupVersionKind(InferencePoolGVK)
	b := ctrl.NewControllerManagedBy(mgr).
		Named("external-models").
		Watches(pool, key).
		Watches(&corev1.Pod{}, key).
		Watches(&corev1.Namespace{}, key)
	if !r.KServe.Empty() {
		svc := &unstructured.Unstructured{}
		svc.SetGroupVersionKind(r.KServe)
		b = b.Watches(svc, key)
	}
	return b.Complete(r)
}

// Reconcile recomputes the declarations and writes them if they changed.
func (r *ExternalModelsReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	decls, err := r.declarations(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	data, err := json.Marshal(ExternalModels{Declarations: decls})
	if err != nil {
		return ctrl.Result{}, err
	}
	var cm corev1.ConfigMap
	err = r.APIReader.Get(ctx, types.NamespacedName{Namespace: r.Namespace, Name: ExternalModelsConfigMap}, &cm)
	switch {
	case apierrors.IsNotFound(err):
		cm = corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: r.Namespace, Name: ExternalModelsConfigMap},
			Data: map[string]string{ExternalModelsKey: string(data)}}
		if err := r.Create(ctx, &cm); err != nil {
			return ctrl.Result{}, err
		}
	case err != nil:
		return ctrl.Result{}, err
	case cm.Data[ExternalModelsKey] != string(data):
		cm.Data = map[string]string{ExternalModelsKey: string(data)}
		if err := r.Update(ctx, &cm); err != nil {
			return ctrl.Result{}, err
		}
	default:
		return ctrl.Result{RequeueAfter: externalModelsRecheck}, nil
	}
	log.FromContext(ctx).Info("models of servers Amphora does not run updated", "declarations", len(decls))
	return ctrl.Result{RequeueAfter: externalModelsRecheck}, nil
}

// declarations lists every model name declared by every InferencePool,
// sorted.
func (r *ExternalModelsReconciler) declarations(ctx context.Context) ([]ExternalModel, error) {
	pools := &unstructured.UnstructuredList{}
	pools.SetGroupVersionKind(InferencePoolGVK.GroupVersion().WithKind(InferencePoolGVK.Kind + "List"))
	if err := r.List(ctx, pools); err != nil {
		if meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("listing InferencePools: %w", err)
	}
	var out []ExternalModel
	namespaces := map[string]*corev1.Namespace{}
	for i := range pools.Items {
		pool := &pools.Items[i]
		names, err := r.poolNames(ctx, pool)
		if err != nil {
			return nil, err
		}
		if len(names) == 0 {
			continue
		}
		ns, ok := namespaces[pool.GetNamespace()]
		if !ok {
			ns = &corev1.Namespace{}
			if err := r.Get(ctx, types.NamespacedName{Name: pool.GetNamespace()}, ns); err != nil {
				return nil, client.IgnoreNotFound(err)
			}
			namespaces[pool.GetNamespace()] = ns
		}
		reason, err := r.servable(ctx, ns, pool)
		if err != nil {
			return nil, err
		}
		for _, n := range names {
			out = append(out, ExternalModel{Name: n, Namespace: pool.GetNamespace(), Pool: pool.GetName(),
				Servable: reason == reasonServable, Reason: reason})
		}
	}
	slices.SortFunc(out, func(a, b ExternalModel) int {
		return strings.Compare(a.Name+"\x00"+a.Namespace+"\x00"+a.Pool, b.Name+"\x00"+b.Namespace+"\x00"+b.Pool)
	})
	return out, nil
}

// poolNames returns the valid model names pool declares: its annotation,
// and, for a pool owned by a KServe LLMInferenceService, the service's
// spec.model.name and KServe's publisher form of it.
func (r *ExternalModelsReconciler) poolNames(ctx context.Context, pool *unstructured.Unstructured) ([]string, error) {
	var names []string
	add := func(n string) {
		if ValidExternalModelName(n) && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	for n := range strings.SplitSeq(pool.GetAnnotations()[ModelsAnnotation], ",") {
		add(strings.TrimSpace(n))
	}
	if r.KServe.Empty() {
		return names, nil
	}
	for _, o := range pool.GetOwnerReferences() {
		gv, err := schema.ParseGroupVersion(o.APIVersion)
		if err != nil || gv.Group != LLMInferenceServiceGroup || o.Kind != "LLMInferenceService" {
			continue
		}
		svc := &unstructured.Unstructured{}
		svc.SetGroupVersionKind(gv.WithKind(o.Kind))
		if err := r.Get(ctx, types.NamespacedName{Namespace: pool.GetNamespace(), Name: o.Name}, svc); err != nil {
			if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
				continue
			}
			return nil, fmt.Errorf("reading LLMInferenceService %s/%s: %w", pool.GetNamespace(), o.Name, err)
		}
		if svc.GetUID() != o.UID {
			continue
		}
		if m, _, _ := unstructured.NestedString(svc.Object, "spec", "model", "name"); m != "" {
			add(m)
			add("publishers/" + pool.GetNamespace() + "/models/" + m)
		}
	}
	return names, nil
}

// servable returns reasonServable or why pool's names may not be approved.
func (r *ExternalModelsReconciler) servable(ctx context.Context, ns *corev1.Namespace,
	pool *unstructured.Unstructured) (string, error) {
	if ns.Labels[GateLabel] != GateEnforce {
		return reasonNotGated, nil
	}
	if cloudOwned(ns) {
		return reasonCloudOwned, nil
	}
	if _, ok := GatedSince(ns); !ok {
		return reasonNotStamped, nil
	}
	// InferencePool v1 selects by labels only.
	sel, found, err := unstructured.NestedStringMap(pool.Object, "spec", "selector", "matchLabels")
	if err != nil || !found || len(sel) == 0 {
		return reasonUnknownPool, nil
	}
	if extra, _, _ := unstructured.NestedFieldNoCopy(pool.Object, "spec", "selector", "matchExpressions"); extra != nil {
		return reasonUnknownPool, nil
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(ns.Name),
		client.MatchingLabelsSelector{Selector: labels.SelectorFromSet(sel)}); err != nil {
		return "", fmt.Errorf("listing pods of InferencePool %s/%s: %w", ns.Name, pool.GetName(), err)
	}
	ready := false
	for i := range pods.Items {
		p := &pods.Items[i]
		if !AdmittedByGate(ns, p) {
			return reasonUncheckedPods, nil
		}
		ready = ready || (p.DeletionTimestamp.IsZero() && podReady(p))
	}
	if !ready {
		return reasonNoPods, nil
	}
	return reasonServable, nil
}

// serviceAccountNamespaceFile is where Kubernetes puts the pod's namespace.
const serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// OwnNamespace returns the namespace this pod runs in.
func OwnNamespace() (string, error) {
	b, err := os.ReadFile(serviceAccountNamespaceFile)
	if err != nil {
		return "", fmt.Errorf("reading the pod's namespace: %w", err)
	}
	ns := strings.TrimSpace(string(b))
	if ns == "" {
		return "", fmt.Errorf("%s is empty", serviceAccountNamespaceFile)
	}
	return ns, nil
}
