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

package webhook

import (
	"context"
	"slices"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ramin-fazli/amphora/internal/controller"
	"github.com/ramin-fazli/amphora/internal/modelverify"
)

const (
	verifierImage = "registry.example/modelverify@sha256:3333333333333333333333333333333333333333333333333333333333333333"
	modelsVolume  = "models"
	modelsClaim   = "weights"
	modelDir      = "llama"
	modelSig      = "llama.sig"
	fetchInit     = "fetch"
	lateInit      = "late"
	argModel      = "--model"
	s3Model       = "s3://bucket/llama"

	remoteCodeFlag = "--trust-remote-code"
	modelsMount    = "/models"
	stepChanged    = "verification step was changed"
)

func withModelVerify(f gateFixture) gateFixture {
	f.gate.ModelVerify = &controller.ModelVerifyConfig{Image: verifierImage,
		Policy: modelverify.Policy{PublicKeys: []string{"public key"}}}
	return f
}

// modelPod is a server whose model directory is fetched onto a volume by an
// init container and mounted read-only by the server.
func modelPod() *corev1.Pod {
	p := gatePod(enforcedNS, signedImage)
	p.Annotations = map[string]string{
		ModelVolumeAnnotation: modelsVolume, ModelPathAnnotation: modelDir, ModelSignatureAnnotation: modelSig,
	}
	p.Spec.Volumes = []corev1.Volume{{Name: modelsVolume, VolumeSource: corev1.VolumeSource{
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: modelsClaim}}}}
	p.Spec.InitContainers = []corev1.Container{{Name: fetchInit, Image: signedImage,
		VolumeMounts: []corev1.VolumeMount{{Name: modelsVolume, MountPath: "/out"}}}}
	p.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{
		{Name: modelsVolume, MountPath: modelsMount, SubPath: modelDir, ReadOnly: true}}
	return p
}

func initNames(pod *corev1.Pod) []string {
	out := make([]string, 0, len(pod.Spec.InitContainers))
	for _, c := range pod.Spec.InitContainers {
		out = append(out, c.Name)
	}
	return out
}

func TestPodGateModelFilesAddsTheVerificationStep(t *testing.T) {
	f := withModelVerify(newGate(t, nil))
	ctx := reqCtx(enforcedNS, tenantUser, admissionv1.Create, false)
	pod := modelPod()
	if err := admit(t, f.gate, ctx, pod); err != nil {
		t.Fatalf("a pod declaring its model files was refused: %v", err)
	}
	if got, want := initNames(pod), []string{fetchInit, controller.ModelVerifyContainer}; !slices.Equal(got, want) {
		t.Fatalf("init containers %v, want %v: the step must run after the files are fetched", got, want)
	}
	step := pod.Spec.InitContainers[1]
	if step.Image != verifierImage || !slices.Contains(step.Args, "/amphora/model-volume/"+modelDir) ||
		!slices.Contains(step.Args, "/amphora/model-volume/"+modelSig) || !step.VolumeMounts[0].ReadOnly {
		t.Fatalf("verification step %+v does not check %s against %s read-only", step, modelDir, modelSig)
	}
	if f.verifier.calls[verifierImage] != 0 {
		t.Fatal("the configured verifier image was sent to image verification")
	}
	if ev := f.rec.events[0]; ev.Decision != decisionAllow || ev.Details["modelFiles"] != modelsVolume+":"+modelDir {
		t.Fatalf("recorded %+v, want an allow naming the model files", ev)
	}

	what := "another webhook appends an init container; the reinvoked gate moves the step back to the end"
	pod.Spec.InitContainers = append(pod.Spec.InitContainers, corev1.Container{Name: lateInit, Image: signedImage})
	if err := admit(t, f.gate, ctx, pod); err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if got, want := initNames(pod), []string{fetchInit, lateInit, controller.ModelVerifyContainer}; !slices.Equal(got, want) {
		t.Fatalf("%s: init containers %v, want %v", what, got, want)
	}
}

// TestPodGateModelFilesFailClosed: a pod whose declared files would not be
// verified before its server starts, or could be changed after, is refused.
func TestPodGateModelFilesFailClosed(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	for _, tc := range []struct {
		name string
		// before runs before the mutating webhook, after between it and
		// the validating one (another webhook changing the pod).
		before, after func(*corev1.Pod)
		off           bool
		reason, want  string
	}{
		{name: "verification not configured", off: true, reason: reasonModelVerifyOff, want: "trusts no model signer"},
		{name: "incomplete declaration", before: func(p *corev1.Pod) { delete(p.Annotations, ModelSignatureAnnotation) },
			reason: reasonModelFilesInvalid, want: ModelSignatureAnnotation},
		{name: "signature inside the model directory",
			before: func(p *corev1.Pod) { p.Annotations[ModelSignatureAnnotation] = modelDir + "/x.sig" },
			reason: reasonModelFilesInvalid, want: "outside the model directory"},
		{name: "no such volume", before: func(p *corev1.Pod) { p.Annotations[ModelVolumeAnnotation] = "other" },
			reason: reasonModelFilesInvalid, want: `no volume "other"`},
		{name: "server mounts the files writable",
			before: func(p *corev1.Pod) { p.Spec.Containers[0].VolumeMounts[0].ReadOnly = false },
			reason: reasonModelFilesUnprotected, want: "mounts the model volume writable"},
		{name: "server mounts unverified files",
			before: func(p *corev1.Pod) { p.Spec.Containers[0].VolumeMounts[0].SubPath = "" },
			reason: reasonModelFilesUnprotected, want: "outside the verified directory"},
		{name: "server mounts a sibling directory",
			before: func(p *corev1.Pod) { p.Spec.Containers[0].VolumeMounts[0].SubPath = modelDir + "-other" },
			reason: reasonModelFilesUnprotected, want: "outside the verified directory"},
		{name: "subPathExpr", before: func(p *corev1.Pod) {
			m := &p.Spec.Containers[0].VolumeMounts[0]
			m.SubPath, m.SubPathExpr = "", "$(MODEL)"
		}, reason: reasonModelFilesUnprotected, want: "subPathExpr"},
		{name: "sidecar writes the files while they are checked", before: func(p *corev1.Pod) {
			p.Spec.InitContainers[0].RestartPolicy = &always
		}, reason: reasonModelFilesUnprotected, want: "init container fetch mounts the model volume writable"},
		{name: "second volume on the same claim", before: func(p *corev1.Pod) {
			p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: "alias", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: modelsClaim}}})
		}, reason: reasonModelFilesUnprotected, want: "same claim"},
		{name: "block device", before: func(p *corev1.Pod) {
			p.Spec.Containers[0].VolumeDevices = []corev1.VolumeDevice{{Name: modelsVolume, DevicePath: "/dev/m"}}
		}, reason: reasonModelFilesUnprotected, want: "block device"},
		{name: "server streams weights from object storage", before: func(p *corev1.Pod) {
			p.Spec.Containers[0].Args = []string{"--load-format", "runai_streamer", argModel, s3Model}
		}, reason: reasonModelFilesUnprotected, want: "container c0 names object storage (s3://)"},
		{name: "object storage address in the server's env", before: func(p *corev1.Pod) {
			p.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "MODEL", Value: "gs://bucket/llama"}}
		}, reason: reasonModelFilesUnprotected, want: "container c0 names object storage (gs://)"},
		{name: "object storage address in the server's command", before: func(p *corev1.Pod) {
			p.Spec.Containers[0].Command = []string{"vllm", "serve", "--model=AZ://c/llama"}
		}, reason: reasonModelFilesUnprotected, want: "container c0 names object storage (az://)"},
		{name: "sidecar reads object storage", before: func(p *corev1.Pod) {
			p.Spec.InitContainers = append(p.Spec.InitContainers, corev1.Container{Name: "loader", Image: signedImage,
				RestartPolicy: &always, Args: []string{s3Model}})
		}, reason: reasonModelFilesUnprotected, want: "init container loader names object storage (s3://)"},
		{name: "server runs remote code", before: func(p *corev1.Pod) {
			p.Spec.Containers[0].Args = []string{argModel, modelsMount, remoteCodeFlag}
		}, reason: reasonModelFilesUnprotected, want: `container c0 turns on remote code ("--trust-remote-code")`},
		{name: "remote code turned on in the server's env", before: func(p *corev1.Pod) {
			p.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "TRUST_REMOTE_CODE", Value: "true"}}
		}, reason: reasonModelFilesUnprotected, want: "container c0 turns on remote code"},
		{name: "step told to allow code files", after: func(p *corev1.Pod) {
			p.Spec.InitContainers[1].Args = append(p.Spec.InitContainers[1].Args, "-allow-remote-code")
		}, reason: reasonModelFilesUnprotected, want: stepChanged},
		{name: "init container added after the step", after: func(p *corev1.Pod) {
			p.Spec.InitContainers = append(p.Spec.InitContainers, corev1.Container{Name: lateInit, Image: signedImage})
		}, reason: reasonModelFilesUnprotected, want: "init container late runs after the verification step"},
		{name: "step removed", after: func(p *corev1.Pod) { p.Spec.InitContainers = p.Spec.InitContainers[:1] },
			reason: reasonModelFilesUnprotected, want: "verification step is missing"},
		{name: "step changed", after: func(p *corev1.Pod) {
			p.Spec.InitContainers[1].Args = []string{"-model-dir", "/elsewhere"}
		}, reason: reasonModelFilesUnprotected, want: stepChanged},
		{name: "step given another key", after: func(p *corev1.Pod) {
			p.Spec.InitContainers[1].Env[0].Value = "attacker key"
		}, reason: reasonModelFilesUnprotected, want: stepChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGate(t, nil)
			if !tc.off {
				f = withModelVerify(f)
			}
			ctx := reqCtx(enforcedNS, tenantUser, admissionv1.Create, false)
			pod := modelPod()
			if tc.before != nil {
				tc.before(pod)
			}
			if err := f.gate.Default(ctx, pod); err != nil {
				t.Fatal(err)
			}
			if tc.after != nil {
				tc.after(pod)
			}
			_, err := f.gate.ValidateCreate(ctx, pod)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("admit = %v, want a refusal containing %q", err, tc.want)
			}
			if len(f.rec.events) != 1 || f.rec.events[0].Decision != decisionDeny || f.rec.events[0].Reason != tc.reason {
				t.Fatalf("recorded %+v, want one deny with reason %s", f.rec.events, tc.reason)
			}
		})
	}
}

// TestPodGateModelFilesFetchedFromObjectStorage: an init container that
// runs before the verification step may fetch the files from object
// storage; the step checks what it wrote.
func TestPodGateModelFilesFetchedFromObjectStorage(t *testing.T) {
	f := withModelVerify(newGate(t, nil))
	ctx := reqCtx(enforcedNS, tenantUser, admissionv1.Create, false)
	pod := modelPod()
	pod.Spec.InitContainers[0].Args = []string{"cp", "--recursive", s3Model, "/out/" + modelDir}
	pod.Spec.Containers[0].Args = []string{"--load-format", "runai_streamer", argModel, modelsMount}
	if err := admit(t, f.gate, ctx, pod); err != nil {
		t.Fatalf("a pod fetching its files before the check was refused: %v", err)
	}
}

func TestPodGateRequireModelFiles(t *testing.T) {
	f := withModelVerify(newGate(t, nil))
	ctx := reqCtx(enforcedNS, tenantUser, admissionv1.Create, false)
	if err := admit(t, f.gate, ctx, gatePod(enforcedNS, signedImage)); err != nil {
		t.Fatalf("without %s, a pod need not declare model files: %v", RequireModelFilesAnnotation, err)
	}

	var ns corev1.Namespace
	c := f.gate.Reader.(client.Client)
	if err := c.Get(context.Background(), client.ObjectKey{Name: enforcedNS}, &ns); err != nil {
		t.Fatal(err)
	}
	ns.Annotations = map[string]string{RequireModelFilesAnnotation: "true"}
	if err := c.Update(context.Background(), &ns); err != nil {
		t.Fatal(err)
	}
	err := admit(t, f.gate, ctx, gatePod(enforcedNS, signedImage))
	if err == nil || !strings.Contains(err.Error(), "requires every pod to declare its model files") {
		t.Fatalf("admit = %v, want a refusal of a pod without model files", err)
	}
	if ev := f.rec.events[len(f.rec.events)-1]; ev.Reason != reasonModelFilesNotDeclared {
		t.Fatalf("recorded reason %s, want %s", ev.Reason, reasonModelFilesNotDeclared)
	}
	if err := admit(t, f.gate, ctx, modelPod()); err != nil {
		t.Fatalf("a pod declaring its model files was refused: %v", err)
	}
}

func TestPodGateModelFilesUpdates(t *testing.T) {
	f := withModelVerify(newGate(t, nil))
	old := modelPod()
	if err := admit(t, f.gate, reqCtx(enforcedNS, tenantUser, admissionv1.Create, false), old); err != nil {
		t.Fatal(err)
	}
	ctx := reqCtx(enforcedNS, tenantUser, admissionv1.Update, false)
	debug := func(m corev1.VolumeMount) *corev1.Pod {
		p := old.DeepCopy()
		p.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
			Name: "debug", Image: signedImage, VolumeMounts: []corev1.VolumeMount{m}}}}
		return p
	}

	if _, err := f.gate.ValidateUpdate(ctx, old, debug(corev1.VolumeMount{
		Name: modelsVolume, MountPath: "/m", SubPath: modelDir, ReadOnly: true})); err != nil {
		t.Fatalf("a debug container reading the verified files was refused: %v", err)
	}
	_, err := f.gate.ValidateUpdate(ctx, old, debug(corev1.VolumeMount{Name: modelsVolume, MountPath: "/m"}))
	if err == nil || !strings.Contains(err.Error(), "ephemeral container debug mounts the model volume writable") {
		t.Fatalf("update = %v, want a refusal of a debug container (same image) writing the files", err)
	}
	moved := old.DeepCopy()
	moved.Annotations[ModelPathAnnotation] = "other"
	_, err = f.gate.ValidateUpdate(ctx, old, moved)
	if err == nil || !strings.Contains(err.Error(), "cannot change") {
		t.Fatalf("update = %v, want a refusal of a changed model declaration", err)
	}
}

// TestPodGateModelFilesRemoteCodeAllowedByOperator: with the manager allowing
// remote code, a server turning it on is admitted and its verification step
// is told to accept code files.
func TestPodGateModelFilesRemoteCodeAllowedByOperator(t *testing.T) {
	f := withModelVerify(newGate(t, nil))
	f.gate.ModelVerify.AllowRemoteCode = true
	ctx := reqCtx(enforcedNS, tenantUser, admissionv1.Create, false)
	pod := modelPod()
	pod.Spec.Containers[0].Args = []string{argModel, modelsMount, remoteCodeFlag}
	if err := admit(t, f.gate, ctx, pod); err != nil {
		t.Fatalf("refused although the operator allows remote code: %v", err)
	}
	step := pod.Spec.InitContainers[len(pod.Spec.InitContainers)-1]
	if step.Name != controller.ModelVerifyContainer || !slices.Contains(step.Args, "-allow-remote-code") {
		t.Fatalf("verification step %s args %v, want -allow-remote-code", step.Name, step.Args)
	}
}
