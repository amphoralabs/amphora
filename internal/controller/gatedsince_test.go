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
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const stampAt = "2026-12-20T10:00:01Z"

func gateNamespace(labels, annotations map[string]string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: gatedNamespace, Labels: labels,
		Annotations: annotations}}
}

func reconcileNamespace(t *testing.T, ns *corev1.Namespace) *corev1.Namespace {
	t.Helper()
	c := fake.NewClientBuilder().WithObjects(ns).Build()
	r := &GatedNamespaceReconciler{Client: c,
		Now: func() time.Time { return time.Date(2026, 12, 20, 10, 0, 0, 400e6, time.UTC) },
		// The stamp is written only once its time has come.
		Sleep: func(_ context.Context, d time.Duration) {
			if d != 600*time.Millisecond {
				t.Fatalf("waited %v before stamping, want 600ms", d)
			}
		}}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{
		Name: gatedNamespace}}); err != nil {
		t.Fatal(err)
	}
	var got corev1.Namespace
	if err := c.Get(context.Background(), types.NamespacedName{Name: gatedNamespace}, &got); err != nil {
		t.Fatal(err)
	}
	return &got
}

func TestGatedNamespaceStamp(t *testing.T) {
	enforce := map[string]string{GateLabel: GateEnforce}
	cases := []struct {
		name        string
		labels      map[string]string
		annotations map[string]string
		want        string // "" = no annotation
	}{
		// Rounded up to the next whole second after the time it was seen.
		{"newly enforced", enforce, nil, stampAt},
		{"already stamped keeps its time", enforce, map[string]string{GatedSinceAnnotation: "2026-01-01T00:00:00Z"},
			"2026-01-01T00:00:00Z"},
		{"an invalid stamp is replaced", enforce, map[string]string{GatedSinceAnnotation: "yesterday"}, stampAt},
		{"no longer enforced loses it", nil, map[string]string{GatedSinceAnnotation: stampAt}, ""},
		// AKS may not call the webhooks there: no stamp, and a new one once the label is gone.
		{"enforced with an AKS label is not stamped", map[string]string{GateLabel: GateEnforce,
			aksControlPlaneLabel: labelValueTrue}, nil, ""},
		{"an AKS label added later removes the stamp", map[string]string{GateLabel: GateEnforce,
			aksManagedByLabel: aksManagedByAKS}, map[string]string{GatedSinceAnnotation: stampAt}, ""},
		{"never enforced", map[string]string{GateLabel: "audit"}, nil, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := reconcileNamespace(t, gateNamespace(c.labels, c.annotations)).Annotations[GatedSinceAnnotation]
			if (c.want == "" && ok) || got != c.want {
				t.Fatalf("stamp %q (present %v), want %q", got, ok, c.want)
			}
		})
	}
}

func TestAdmittedByGate(t *testing.T) {
	since, _ := time.Parse(time.RFC3339, stampAt)
	enforced := gateNamespace(map[string]string{GateLabel: GateEnforce},
		map[string]string{GatedSinceAnnotation: stampAt})
	pod := func(ns string, created time.Time) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: gatedPodName, Namespace: ns,
			CreationTimestamp: metav1.NewTime(created)}}
	}
	cases := []struct {
		name string
		ns   *corev1.Namespace
		pod  *corev1.Pod
		want bool
	}{
		{"created after the stamp", enforced, pod(gatedNamespace, since.Add(time.Minute)), true},
		{"created at the stamp", enforced, pod(gatedNamespace, since), true},
		// Fails closed: anything the gate may not have seen.
		{"created before the stamp", enforced, pod(gatedNamespace, since.Add(-time.Second)), false},
		{"namespace not stamped yet", gateNamespace(map[string]string{GateLabel: GateEnforce}, nil),
			pod(gatedNamespace, since.Add(time.Hour)), false},
		{"stamped but no longer enforced", gateNamespace(nil, map[string]string{GatedSinceAnnotation: stampAt}),
			pod(gatedNamespace, since.Add(time.Hour)), false},
		{"invalid stamp", gateNamespace(map[string]string{GateLabel: GateEnforce},
			map[string]string{GatedSinceAnnotation: "x"}), pod(gatedNamespace, since.Add(time.Hour)), false},
		{"namespace with AKS's control-plane label", gateNamespace(map[string]string{GateLabel: GateEnforce,
			aksControlPlaneLabel: labelValueTrue}, map[string]string{GatedSinceAnnotation: stampAt}),
			pod(gatedNamespace, since.Add(time.Hour)), false},
		{"namespace with any control-plane label", gateNamespace(map[string]string{GateLabel: GateEnforce,
			aksControlPlaneLabel: ""}, map[string]string{GatedSinceAnnotation: stampAt}),
			pod(gatedNamespace, since.Add(time.Hour)), false},
		{"namespace managed by AKS", gateNamespace(map[string]string{GateLabel: GateEnforce,
			aksManagedByLabel: aksManagedByAKS}, map[string]string{GatedSinceAnnotation: stampAt}),
			pod(gatedNamespace, since.Add(time.Hour)), false},
		{"managed by something else", gateNamespace(map[string]string{GateLabel: GateEnforce,
			aksManagedByLabel: "team"}, map[string]string{GatedSinceAnnotation: stampAt}),
			pod(gatedNamespace, since.Add(time.Hour)), true},
		{"pod of another namespace", enforced, pod("other", since.Add(time.Hour)), false},
	}
	for _, c := range cases {
		if got := AdmittedByGate(c.ns, c.pod); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
