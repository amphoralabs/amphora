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
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/amphoralabs/amphora/internal/audit"
	"github.com/amphoralabs/amphora/internal/modelverify"
)

const (
	gatedNamespace = "regulated"
	gatedPodName   = "server-0"
	gatedVolume    = "models"
	gatedDir       = "llama"
	gatedSig       = "llama.sig"
	firstRun       = "containerd://run-1"
)

type queueRecorder struct {
	events []audit.Event
	err    error
}

func (q *queueRecorder) Record(ev audit.Event) error {
	if q.err != nil {
		return q.err
	}
	q.events = append(q.events, ev)
	return nil
}

func (q *queueRecorder) Flush(context.Context) error { return nil }

var gatedVerify = &ModelVerifyConfig{Image: "registry.example/modelverify@sha256:33",
	Policy: modelverify.Policy{PublicKeys: []string{"public key"}}}

// gatedPod is a pod as the pod gate admits it, whose verification step
// finished as term.
func gatedPod(term *corev1.ContainerStateTerminated) *corev1.Pod {
	yes := true
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: gatedPodName, Namespace: gatedNamespace,
			Annotations: map[string]string{
				ModelVolumeAnnotation: gatedVolume, ModelPathAnnotation: gatedDir, ModelSignatureAnnotation: gatedSig,
			},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "server",
				UID: "u1", Controller: &yes}},
		},
		Spec: corev1.PodSpec{
			NodeName:       "node-eu",
			InitContainers: []corev1.Container{gatedVerify.InitContainer(gatedVolume, gatedDir, gatedSig)},
			Containers:     []corev1.Container{{Name: "server", Image: "vllm"}},
		},
	}
	p.Spec.InitContainers[0].ImagePullPolicy = corev1.PullIfNotPresent // set by the API server
	if term != nil {
		p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: modelVerifyContainer,
			State: corev1.ContainerState{Terminated: term}}}
	}
	return p
}

func gatedFixture(t *testing.T, nsLabels map[string]string, pod *corev1.Pod) (*GatedModelFilesReconciler,
	*queueRecorder, client.Client) {
	t.Helper()
	c := fake.NewClientBuilder().WithObjects(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: gatedNamespace, Labels: nsLabels}}, pod).
		WithStatusSubresource(&corev1.Pod{}).Build()
	rec := &queueRecorder{}
	return &GatedModelFilesReconciler{Client: c, ModelVerify: gatedVerify, Audit: rec}, rec, c
}

var enforcedLabels = map[string]string{GateLabel: GateEnforce}

func reconcileGated(t *testing.T, r *GatedModelFilesReconciler) error {
	t.Helper()
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{
		Namespace: gatedNamespace, Name: gatedPodName}})
	return err
}

func TestGatedModelFilesRecordsEachRunOnce(t *testing.T) {
	r, rec, c := gatedFixture(t, enforcedLabels, gatedPod(&corev1.ContainerStateTerminated{
		ExitCode: 0, ContainerID: firstRun, Message: `{"result":"verified","model":"llama","digest":"abc","files":3}`}))
	for range 2 {
		if err := reconcileGated(t, r); err != nil {
			t.Fatal(err)
		}
	}
	if len(rec.events) != 1 {
		t.Fatalf("recorded %d entries, want the run recorded once", len(rec.events))
	}
	ev := rec.events[0]
	if ev.Kind != auditKindModelFiles || ev.Subject != gatedNamespace+"/"+gatedPodName ||
		ev.Decision != auditDecisionPass || ev.Details[auditDetailModelDigest] != "sha256:abc" ||
		ev.Details[auditDetailModelFiles] != gatedVolume+":"+gatedDir || ev.Details[auditDetailOwner] != "ReplicaSet/server" {
		t.Fatalf("recorded %+v, want a pass for the declared files with their digest and owner", ev)
	}

	what := "a later run of the step (the kubelet restarted it) is recorded too"
	var pod corev1.Pod
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: gatedNamespace, Name: gatedPodName}, &pod); err != nil {
		t.Fatal(err)
	}
	if pod.Annotations[ModelFilesRecordedAnnotation] != firstRun {
		t.Fatalf("recorded-run annotation %q, want %q", pod.Annotations[ModelFilesRecordedAnnotation], firstRun)
	}
	pod.Status.InitContainerStatuses[0].State.Terminated = &corev1.ContainerStateTerminated{
		ExitCode: 1, ContainerID: "containerd://run-2", Message: `{"result":"refused","error":"changed: weights"}`}
	if err := c.Status().Update(context.Background(), &pod); err != nil {
		t.Fatal(err)
	}
	if err := reconcileGated(t, r); err != nil {
		t.Fatal(err)
	}
	if len(rec.events) != 2 || rec.events[1].Decision != auditDecisionRefuse ||
		rec.events[1].Details[auditDetailMessage] != "changed: weights" {
		t.Fatalf("%s: recorded %+v", what, rec.events)
	}
}

// TestGatedModelFilesRecordsOnlyTheGatesOwnStep: a result is recorded only
// from the exact step the gate adds, in an enforced namespace, so a pod
// cannot write a pass of its own into the record.
func TestGatedModelFilesRecordsOnlyTheGatesOwnStep(t *testing.T) {
	pass := &corev1.ContainerStateTerminated{ExitCode: 0, ContainerID: firstRun, Message: `{"digest":"abc"}`}
	for _, tc := range []struct {
		name   string
		labels map[string]string
		edit   func(*corev1.Pod)
	}{
		{"namespace not enforced", nil, nil},
		{"own image", enforcedLabels, func(p *corev1.Pod) { p.Spec.InitContainers[0].Image = "attacker/fake-pass" }},
		{"other files", enforcedLabels, func(p *corev1.Pod) { p.Annotations[ModelPathAnnotation] = "other" }},
		{"other key", enforcedLabels, func(p *corev1.Pod) { p.Spec.InitContainers[0].Env[0].Value = "attacker key" }},
		{"incomplete declaration", enforcedLabels, func(p *corev1.Pod) { delete(p.Annotations, ModelSignatureAnnotation) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := gatedPod(pass)
			if tc.edit != nil {
				tc.edit(pod)
			}
			r, rec, _ := gatedFixture(t, tc.labels, pod)
			if err := reconcileGated(t, r); err != nil {
				t.Fatal(err)
			}
			if len(rec.events) != 0 {
				t.Fatalf("recorded %+v from a step the gate did not add", rec.events)
			}
		})
	}
}

func TestGatedModelFilesOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		term     *corev1.ContainerStateTerminated
		decision string
		reason   string
	}{
		{"not finished", nil, "", ""},
		{"could not run", &corev1.ContainerStateTerminated{ExitCode: 2, ContainerID: firstRun, Message: "volume unreadable"},
			auditDecisionError, reasonModelVerifyError},
		{"pass without a digest", &corev1.ContainerStateTerminated{ExitCode: 0, ContainerID: firstRun, Message: "{}"},
			auditDecisionError, reasonModelVerifyError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, rec, _ := gatedFixture(t, enforcedLabels, gatedPod(tc.term))
			if err := reconcileGated(t, r); err != nil {
				t.Fatal(err)
			}
			if tc.decision == "" {
				if len(rec.events) != 0 {
					t.Fatalf("recorded %+v before the step finished", rec.events)
				}
				return
			}
			if len(rec.events) != 1 || rec.events[0].Decision != tc.decision || rec.events[0].Reason != tc.reason {
				t.Fatalf("recorded %+v, want %s/%s", rec.events, tc.decision, tc.reason)
			}
		})
	}
}

func TestGatedModelFilesRetriesWhenTheRecordIsFull(t *testing.T) {
	r, rec, c := gatedFixture(t, enforcedLabels, gatedPod(&corev1.ContainerStateTerminated{
		ExitCode: 0, ContainerID: firstRun, Message: `{"digest":"abc"}`}))
	rec.err = errors.New("queue full")
	if err := reconcileGated(t, r); err == nil {
		t.Fatal("an entry that could not be queued was not retried")
	}
	var pod corev1.Pod
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: gatedNamespace, Name: gatedPodName}, &pod); err != nil {
		t.Fatal(err)
	}
	if _, marked := pod.Annotations[ModelFilesRecordedAnnotation]; marked {
		t.Fatal("the run was marked recorded although its entry was not queued")
	}
	rec.err = nil
	if err := reconcileGated(t, r); err != nil || len(rec.events) != 1 {
		t.Fatalf("retry: err=%v entries=%d, want the run recorded", err, len(rec.events))
	}
}

func TestGatedModelFilesRecordsAllowedCodeFiles(t *testing.T) {
	term := &corev1.ContainerStateTerminated{ExitCode: 0, ContainerID: firstRun,
		Message: `{"result":"verified","digest":"abc","codeFiles":3}`}
	ev := gatedModelFilesEvent(gatedPod(term), "models:m", term)
	if ev.Decision != auditDecisionPass || ev.Details[auditDetailCodeFiles] != "3" {
		t.Fatalf("event %+v, want a pass recording 3 code files", ev)
	}
	term.Message = `{"result":"verified","digest":"abc"}`
	if ev := gatedModelFilesEvent(gatedPod(term), "models:m", term); ev.Details[auditDetailCodeFiles] != "" {
		t.Fatalf("event %+v records code files the step did not report", ev)
	}
}

func TestVerificationStepAllowsCodeFilesOnlyWhenConfigured(t *testing.T) {
	c := &ModelVerifyConfig{Image: "verifier", Policy: modelverify.Policy{PublicKeys: []string{"k"}}}
	if slices.Contains(c.InitContainer("v", "m", "m.sig").Args, "-allow-remote-code") {
		t.Fatal("step allows code files although the operator did not")
	}
	c.AllowRemoteCode = true
	step := c.InitContainer("v", "m", "m.sig")
	if !slices.Contains(step.Args, "-allow-remote-code") {
		t.Fatalf("step args %v lack -allow-remote-code", step.Args)
	}
	if !c.MatchesInitContainer(step, "v", "m", "m.sig") {
		t.Fatal("the step built with code files allowed does not match itself")
	}
}
