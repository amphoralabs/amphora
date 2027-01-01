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
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	extSystemNS = "amphora-system"
	extLLMD     = "team-b"
	extKServe   = "team-c"
	extOpen     = "team-open"
	qwen        = "Qwen/Qwen2.5-0.5B-Instruct"
	optModel    = "facebook/opt-125m"
	poolLabel   = "app"
)

var kserveGVK = schema.GroupVersionKind{Group: LLMInferenceServiceGroup, Version: "v1alpha2",
	Kind: "LLMInferenceService"}

func extNamespace(name string, gated bool) *corev1.Namespace {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if gated {
		ns.Labels = map[string]string{GateLabel: GateEnforce}
		ns.Annotations = map[string]string{GatedSinceAnnotation: stampAt}
	}
	return ns
}

func extPool(ns, name, models string, owner *metav1.OwnerReference) *unstructured.Unstructured {
	p := &unstructured.Unstructured{}
	p.SetGroupVersionKind(InferencePoolGVK)
	p.SetNamespace(ns)
	p.SetName(name)
	if models != "" {
		p.SetAnnotations(map[string]string{ModelsAnnotation: models})
	}
	if owner != nil {
		p.SetOwnerReferences([]metav1.OwnerReference{*owner})
	}
	_ = unstructured.SetNestedStringMap(p.Object, map[string]string{poolLabel: name}, "spec", "selector", "matchLabels")
	return p
}

// extPod is a pod of pool app in ns, created offset after the stamp.
func extPod(ns, app, name string, offset time.Duration, ready bool) *corev1.Pod {
	since, _ := time.Parse(time.RFC3339, stampAt)
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: map[string]string{poolLabel: app},
			CreationTimestamp: metav1.NewTime(since.Add(offset))},
		Status: corev1.PodStatus{PodIP: "10.0.0.9",
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}},
	}
}

func extClient(objs ...client.Object) client.Client {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(InferencePoolGVK, meta.RESTScopeNamespace)
	mapper.Add(kserveGVK, meta.RESTScopeNamespace)
	for _, gv := range []schema.GroupVersion{corev1.SchemeGroupVersion} {
		for kind := range scheme.KnownTypes(gv) {
			scope := meta.RESTScopeNamespace
			if kind == "Namespace" {
				scope = meta.RESTScopeRoot
			}
			mapper.Add(gv.WithKind(kind), scope)
		}
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).WithObjects(objs...).Build()
}

func publish(t *testing.T, c client.Client) []ExternalModel {
	t.Helper()
	r := &ExternalModelsReconciler{Client: c, APIReader: c, Namespace: extSystemNS, KServe: kserveGVK}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	var cm corev1.ConfigMap
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: extSystemNS,
		Name: ExternalModelsConfigMap}, &cm); err != nil {
		t.Fatal(err)
	}
	var pub ExternalModels
	if err := json.Unmarshal([]byte(cm.Data[ExternalModelsKey]), &pub); err != nil {
		t.Fatal(err)
	}
	return pub.Declarations
}

func TestExternalModelsPublishesWhatEachPoolServes(t *testing.T) {
	svc := &unstructured.Unstructured{}
	svc.SetGroupVersionKind(kserveGVK)
	svc.SetNamespace(extKServe)
	svc.SetName("opt")
	svc.SetUID("uid-opt")
	_ = unstructured.SetNestedField(svc.Object, optModel, "spec", "model", "name")
	owner := &metav1.OwnerReference{APIVersion: kserveGVK.GroupVersion().String(), Kind: kserveGVK.Kind,
		Name: "opt", UID: "uid-opt"}
	stale := *owner
	stale.UID = "uid-old"

	c := extClient(
		extNamespace(extLLMD, true), extNamespace(extKServe, true), extNamespace(extOpen, false),
		extNamespace("team-new", true), extNamespace("team-wait", true), extNamespace("team-old", true),
		// llm-d: names from the annotation; invalid ones are dropped.
		extPool(extLLMD, "qwen", qwen+", bad name,../x", nil),
		extPod(extLLMD, "qwen", "qwen-1", time.Minute, true), extPod(extLLMD, "qwen", "qwen-2", time.Minute, false),
		// KServe: names from the owning service, not from a stale owner.
		svc, extPool(extKServe, "opt-inference-pool", "", owner), extPod(extKServe, "opt-inference-pool", "opt-1",
			time.Minute, true),
		extPool(extKServe, "gone-pool", "", &stale),
		// Declared, but may not be approved.
		extPool(extOpen, "open", "open-model", nil), extPod(extOpen, "open", "open-1", time.Minute, true),
		extPool("team-new", "new", "new-model", nil),
		extPool("team-wait", "wait", "wait-model", nil), extPod("team-wait", "wait", "wait-1", time.Minute, false),
		extPool("team-old", "old", "old-model", nil), extPod("team-old", "old", "old-1", -time.Second, true),
		extPod("team-old", "old", "old-2", time.Minute, true),
		// No names: not published.
		extPool(extLLMD, "unnamed", "", nil),
	)
	got := map[string]string{}
	for _, d := range publish(t, c) {
		got[d.Namespace+"|"+d.Name+"|"+d.Pool] = d.Reason
		if d.Servable != (d.Reason == reasonServable) {
			t.Errorf("%+v: servable does not match the reason", d)
		}
	}
	want := map[string]string{
		extLLMD + "|" + qwen + "|qwen":                                                         reasonServable,
		extKServe + "|" + optModel + "|opt-inference-pool":                                     reasonServable,
		extKServe + "|publishers/" + extKServe + "/models/" + optModel + "|opt-inference-pool": reasonServable,
		extOpen + "|open-model|open":                                                           reasonNotGated,
		"team-new|new-model|new":                                                               reasonNoPods,
		"team-wait|wait-model|wait":                                                            reasonNoPods,
		"team-old|old-model|old":                                                               reasonUncheckedPods,
	}
	if len(got) != len(want) {
		t.Fatalf("published %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %q, want %q", k, got[k], v)
		}
	}
}

func TestExternalModelsNeedsAStampedNamespace(t *testing.T) {
	ns := extNamespace(extLLMD, true)
	ns.Annotations = nil
	c := extClient(ns, extPool(extLLMD, "qwen", qwen, nil), extPod(extLLMD, "qwen", "qwen-1", time.Hour, true))
	decls := publish(t, c)
	if len(decls) != 1 || decls[0].Servable || decls[0].Reason != reasonNotStamped {
		t.Fatalf("%+v", decls)
	}
}

// Even with a stamp: AKS may not have called the pod gate for these pods.
func TestExternalModelsRefusesANamespaceWithAKSLabels(t *testing.T) {
	for label, value := range map[string]string{aksControlPlaneLabel: labelValueTrue, aksManagedByLabel: aksManagedByAKS} {
		ns := extNamespace(extLLMD, true)
		ns.Labels[label] = value
		c := extClient(ns, extPool(extLLMD, "qwen", qwen, nil), extPod(extLLMD, "qwen", "qwen-1", time.Hour, true))
		decls := publish(t, c)
		if len(decls) != 1 || decls[0].Servable || decls[0].Reason != reasonCloudOwned {
			t.Errorf("%s=%s: %+v", label, value, decls)
		}
	}
}

func TestExternalModelsRewritesAnEditedConfigMap(t *testing.T) {
	c := extClient(extNamespace(extLLMD, true), extPool(extLLMD, "qwen", qwen, nil),
		extPod(extLLMD, "qwen", "qwen-1", time.Minute, true),
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: extSystemNS, Name: ExternalModelsConfigMap},
			Data: map[string]string{ExternalModelsKey: `{"declarations":[{"name":"x","namespace":"` + extLLMD +
				`","pool":"p","servable":true}]}`}})
	decls := publish(t, c)
	if len(decls) != 1 || decls[0].Name != qwen {
		t.Fatalf("%+v", decls)
	}
}

func TestValidExternalModelName(t *testing.T) {
	for name, want := range map[string]bool{
		qwen: true, "gemma": true, "publishers/team-c/models/facebook/opt-125m": true, "model:v1.2": true,
		"": false, "/abs": false, "trailing/": false, "a//b": false, "a/../b": false, "..": false,
		"with space": false, "semi;colon": false, "comma,x": false, "pct%2f": false, "back\\slash": false,
		strings.Repeat("a", 253): true, strings.Repeat("a", 254): false,
	} {
		if got := ValidExternalModelName(name); got != want {
			t.Errorf("%q: %v, want %v", name, got, want)
		}
	}
}

func FuzzValidExternalModelName(f *testing.F) {
	for _, s := range []string{qwen, "gemma", "a/../b", "a//b", "/x", "x/", "p%2f", "a b"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, name string) {
		if !ValidExternalModelName(name) {
			return
		}
		if strings.ContainsAny(name, " ,%\\\"';\n\t") || strings.Contains(name, "..") ||
			strings.Contains(name, "//") || strings.HasPrefix(name, "/") || len(name) > 253 {
			t.Fatalf("%q accepted", name)
		}
	})
}
