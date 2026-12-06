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
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/ramin-fazli/amphora/internal/audit"
	"github.com/ramin-fazli/amphora/internal/imageverify"
)

const (
	enforcedNS   = "regulated"
	openNS       = "open"
	signedImage  = "registry.example/vllm@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	unsignedImg  = "registry.example/other@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	managerUser  = "system:serviceaccount:amphora-system:amphora-controller-manager"
	tenantUser   = "system:serviceaccount:kube-system:replicaset-controller"
	euWest       = "eu-west-1"
	usEast       = "us-east-1"
	nodeEU       = "node-eu"
	nodeUnlabled = "node-unlabeled"
)

type fakeVerifier struct {
	mu    sync.Mutex
	errs  map[string]error
	calls map[string]int
}

func (f *fakeVerifier) Verify(_ context.Context, image string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[image]++
	if err, ok := f.errs[image]; ok {
		return err
	}
	return nil
}

type fakeRecorder struct {
	events    []audit.Event
	recordErr error
	oldest    time.Time
}

func (f *fakeRecorder) Record(ev audit.Event) error {
	if f.recordErr != nil {
		return f.recordErr
	}
	f.events = append(f.events, ev)
	return nil
}

func (f *fakeRecorder) Unwritten() (int, time.Time) {
	if f.oldest.IsZero() {
		return 0, time.Time{}
	}
	return 1, f.oldest
}

type gateFixture struct {
	gate     *PodGate
	verifier *fakeVerifier
	rec      *fakeRecorder
}

func newGate(t *testing.T, regions *string) gateFixture {
	t.Helper()
	enforced := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: enforcedNS,
		Labels: map[string]string{GateLabel: GateEnforce}}}
	if regions != nil {
		enforced.Annotations = map[string]string{AllowedRegionsAnnotation: *regions}
	}
	c := fake.NewClientBuilder().WithObjects(
		enforced,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: openNS}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeEU, Labels: map[string]string{regionLabel: euWest}}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeUnlabled}},
	).Build()
	v := &fakeVerifier{errs: map[string]error{
		unsignedImg: fmt.Errorf("%w: wrong key", imageverify.ErrSignatureInvalid),
	}}
	rec := &fakeRecorder{}
	return gateFixture{gate: &PodGate{Reader: c, ImageVerifier: v, ExemptUser: managerUser, Audit: rec},
		verifier: v, rec: rec}
}

func reqCtx(ns, user string, op admissionv1.Operation, dryRun bool) context.Context {
	return admission.NewContextWithRequest(context.Background(), admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Namespace: ns, Operation: op, UserInfo: authnv1.UserInfo{Username: user}, DryRun: &dryRun,
		},
	})
}

func gatePod(ns string, images ...string) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{GenerateName: "server-", Namespace: ns}}
	for i, img := range images {
		p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: fmt.Sprint("c", i), Image: img})
	}
	return p
}

// admit runs the mutating then the validating webhook, as the API server does.
func admit(t *testing.T, g *PodGate, ctx context.Context, pod *corev1.Pod) error {
	t.Helper()
	if err := g.Default(ctx, pod); err != nil {
		return err
	}
	_, err := g.ValidateCreate(ctx, pod)
	return err
}

func strp(s string) *string { return &s }

func TestPodGateOnlyEnforcedNamespaces(t *testing.T) {
	f := newGate(t, strp(euWest))
	pod := gatePod(openNS, unsignedImg)
	if err := admit(t, f.gate, reqCtx(openNS, tenantUser, admissionv1.Create, false), pod); err != nil {
		t.Fatalf("pod in a namespace without %s admitted with error: %v", GateLabel, err)
	}
	if pod.Spec.Affinity != nil || len(f.rec.events) != 0 || len(f.verifier.calls) != 0 {
		t.Fatalf("a namespace that did not opt in was touched: affinity=%v events=%d calls=%v",
			pod.Spec.Affinity, len(f.rec.events), f.verifier.calls)
	}

	f = newGate(t, nil)
	if err := admit(t, f.gate, reqCtx(enforcedNS, managerUser, admissionv1.Create, false),
		gatePod(enforcedNS, unsignedImg)); err != nil {
		t.Fatalf("the manager's own pod was refused: %v", err)
	}
}

// TestPodGateImagesFailClosed: an image that is not signed by the trusted
// key, or cannot be checked, keeps the pod out; the decision is recorded.
func TestPodGateImagesFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		reason string
	}{
		{"invalid signature", fmt.Errorf("%w: wrong key", imageverify.ErrSignatureInvalid), reasonSignatureInvalid},
		{"no signature", imageverify.ErrNoSignature, reasonSignatureNotFound},
		{"not pinned", imageverify.ErrNotPinned, reasonImageNotPinned},
		{"registry unreachable", errors.New("dial tcp: refused"), reasonImageUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGate(t, nil)
			f.verifier.errs[unsignedImg] = tc.err
			err := admit(t, f.gate, reqCtx(enforcedNS, tenantUser, admissionv1.Create, false),
				gatePod(enforcedNS, signedImage, unsignedImg))
			if err == nil || !strings.Contains(err.Error(), unsignedImg) {
				t.Fatalf("admit = %v, want a refusal naming %s", err, unsignedImg)
			}
			if len(f.rec.events) != 1 || f.rec.events[0].Decision != decisionDeny || f.rec.events[0].Reason != tc.reason {
				t.Fatalf("recorded %+v, want one deny with reason %s", f.rec.events, tc.reason)
			}
		})
	}
}

func TestPodGateAllowsSignedImagesAndCachesTheCheck(t *testing.T) {
	f := newGate(t, nil)
	ctx := reqCtx(enforcedNS, tenantUser, admissionv1.Create, false)
	for range 2 {
		if err := admit(t, f.gate, ctx, gatePod(enforcedNS, signedImage)); err != nil {
			t.Fatalf("signed image refused: %v", err)
		}
	}
	if f.verifier.calls[signedImage] != 1 {
		t.Fatalf("verified %d times, want the pass reused", f.verifier.calls[signedImage])
	}
	if len(f.rec.events) != 2 || f.rec.events[0].Decision != decisionAllow ||
		f.rec.events[0].Subject != enforcedNS+"/server-*" || f.rec.events[0].Details["images"] != signedImage {
		t.Fatalf("recorded %+v, want two allow entries naming the image", f.rec.events)
	}

	f.gate.ImageVerifier = nil
	if err := admit(t, f.gate, ctx, gatePod(enforcedNS, unsignedImg)); err != nil {
		t.Fatalf("with image verification off, images are not checked: %v", err)
	}
}

func TestPodGateRegions(t *testing.T) {
	ctx := reqCtx(enforcedNS, tenantUser, admissionv1.Create, false)

	f := newGate(t, strp(" eu-west-1 , eu-central-1 "))
	pod := gatePod(enforcedNS, signedImage)
	pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
			{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "gpu", Operator: corev1.NodeSelectorOpExists}}},
			{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn,
				Values: []string{"n1"}}}},
		}},
	}}
	if err := admit(t, f.gate, ctx, pod); err != nil {
		t.Fatalf("admit: %v", err)
	}
	for i, term := range pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
		if !termRestrictsTo(term, []string{"eu-central-1", euWest}) {
			t.Fatalf("term %d not restricted to the allowed regions: %+v", i, term)
		}
	}
	if err := f.gate.Default(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if n := len(pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.
		NodeSelectorTerms[0].MatchExpressions); n != 2 {
		t.Fatalf("Default is not idempotent: %d expressions", n)
	}

	for _, tc := range []struct {
		name    string
		regions string
		setup   func(*corev1.Pod)
		ok      bool
	}{
		{"bound to a node in region", euWest, func(p *corev1.Pod) { p.Spec.NodeName = nodeEU }, true},
		{"bound to an unlabeled node", euWest, func(p *corev1.Pod) { p.Spec.NodeName = nodeUnlabled }, false},
		{"bound to an unknown node", euWest, func(p *corev1.Pod) { p.Spec.NodeName = "ghost" }, false},
		{"empty allow-list", " , ", func(*corev1.Pod) {}, false},
		{"affinity to another region left by a later mutation", euWest, func(p *corev1.Pod) {
			p.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
					{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: regionLabel,
						Operator: corev1.NodeSelectorOpIn, Values: []string{euWest, usEast}}}},
				}},
			}}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGate(t, strp(tc.regions))
			p := gatePod(enforcedNS, signedImage)
			tc.setup(p)
			// Validate only: these pods reach validation as given.
			_, err := f.gate.ValidateCreate(ctx, p)
			if (err == nil) != tc.ok {
				t.Fatalf("ValidateCreate = %v, want ok=%v", err, tc.ok)
			}
			if !tc.ok && f.rec.events[0].Reason != reasonRegionNotAllowed {
				t.Fatalf("recorded reason %s, want %s", f.rec.events[0].Reason, reasonRegionNotAllowed)
			}
		})
	}
}

func TestPodGateAudit(t *testing.T) {
	f := newGate(t, nil)
	if err := admit(t, f.gate, reqCtx(enforcedNS, tenantUser, admissionv1.Create, true),
		gatePod(enforcedNS, signedImage)); err != nil {
		t.Fatal(err)
	}
	if len(f.rec.events) != 0 {
		t.Fatalf("a dry run was recorded: %+v", f.rec.events)
	}

	ctx := reqCtx(enforcedNS, tenantUser, admissionv1.Create, false)
	f.rec.oldest = time.Now().Add(-podGateMaxUnwritten - time.Minute)
	if err := admit(t, f.gate, ctx, gatePod(enforcedNS, signedImage)); err == nil ||
		!strings.Contains(err.Error(), "audit record has fallen behind") {
		t.Fatalf("admitted while the audit record is behind (err=%v)", err)
	}

	f = newGate(t, nil)
	f.rec.recordErr = errors.New("queue full")
	if err := admit(t, f.gate, ctx, gatePod(enforcedNS, signedImage)); err == nil ||
		!strings.Contains(err.Error(), "could not be recorded") {
		t.Fatalf("admitted a pod whose decision could not be recorded (err=%v)", err)
	}
}

func TestPodGateUpdates(t *testing.T) {
	f := newGate(t, nil)
	ctx := reqCtx(enforcedNS, tenantUser, admissionv1.Update, false)
	old := gatePod(enforcedNS, signedImage)
	same := old.DeepCopy()
	same.Labels = map[string]string{"x": "y"}
	if _, err := f.gate.ValidateUpdate(ctx, old, same); err != nil || len(f.rec.events) != 0 {
		t.Fatalf("an update that keeps the images: err=%v events=%d, want nil and nothing recorded",
			err, len(f.rec.events))
	}
	swapped := old.DeepCopy()
	swapped.Spec.Containers[0].Image = unsignedImg
	if _, err := f.gate.ValidateUpdate(ctx, old, swapped); err == nil {
		t.Fatal("swapping in an unsigned image was admitted")
	}
	debug := old.DeepCopy()
	debug.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
		Name: "debug", Image: unsignedImg}}}
	if _, err := f.gate.ValidateUpdate(ctx, old, debug); err == nil {
		t.Fatal("an ephemeral container with an unsigned image was admitted")
	}
}
