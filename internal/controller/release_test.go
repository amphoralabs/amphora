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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	amphorav1alpha1 "github.com/ramin-fazli/amphora/api/v1alpha1"
	"github.com/ramin-fazli/amphora/internal/imageverify"
	"github.com/ramin-fazli/amphora/internal/scheduler"
)

const (
	releaseNode  = "gpu-node-release"
	newImage     = "example.com/models/demo:v2"
	candidateIP  = "10.0.0.8"
	servingURL   = "http://10.0.0.7:8000"
	candidateURL = "http://" + candidateIP + ":8000"
)

var _ = Describe("Releasing a changed spec of a Serving deployment", func() {
	ctx := context.Background()
	var (
		reconciler *ModelDeploymentReconciler
		prober     *fakeProber
		mdKey      types.NamespacedName
	)

	reconcileOnce := func() {
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mdKey})
		Expect(err).NotTo(HaveOccurred())
	}
	get := func() amphorav1alpha1.ModelDeployment {
		var md amphorav1alpha1.ModelDeployment
		Expect(k8sClient.Get(ctx, mdKey, &md)).To(Succeed())
		return md
	}
	podKey := func(name string) types.NamespacedName {
		return types.NamespacedName{Name: name, Namespace: testNamespace}
	}
	gone := func(name string) bool {
		var p corev1.Pod
		err := k8sClient.Get(ctx, podKey(name), &p)
		return apierrors.IsNotFound(err) || (err == nil && !p.DeletionTimestamp.IsZero())
	}
	released := func() *metav1.Condition {
		md := get()
		return meta.FindStatusCondition(md.Status.Conditions, conditionReleased)
	}
	// candidateReady marks the candidate Ready at its own address.
	candidateReady := func(name string) {
		var pod corev1.Pod
		Expect(k8sClient.Get(ctx, podKey(name), &pod)).To(Succeed())
		pod.Status.PodIP = candidateIP
		pod.Status.PodIPs = []corev1.PodIP{{IP: candidateIP}}
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, &pod)).To(Succeed())
	}
	changeSpec := func(edit func(*amphorav1alpha1.ModelDeployment)) int64 {
		md := get()
		edit(&md)
		Expect(k8sClient.Update(ctx, &md)).To(Succeed())
		return md.Generation
	}
	newImageSpec := func(md *amphorav1alpha1.ModelDeployment) { md.Spec.Image = newImage }

	// serve creates a deployment and promotes its first pod on a node with
	// vramMB of VRAM.
	serve := func(name string, vramMB int) {
		mdKey = types.NamespacedName{Name: name, Namespace: testNamespace}
		prober = &fakeProber{}
		reconciler = &ModelDeploymentReconciler{
			Client: k8sClient, Scheme: k8sClient.Scheme(), Scheduler: scheduler.NewScheduler(nil),
			EvalProber: prober, APIReader: k8sClient,
		}
		Expect(k8sClient.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: releaseNode,
			Labels: map[string]string{NodeVRAMLabel: fmt.Sprint(vramMB)}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &amphorav1alpha1.ModelDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: amphorav1alpha1.ModelDeploymentSpec{Image: testImage,
				TenancyClass: amphorav1alpha1.TenancySingleTenant,
				EvalGate:     amphorav1alpha1.EvalGateSpec{TimeoutMillis: 150}},
		})).To(Succeed())
		reconcileOnce()
		reconcileOnce()
		markPodReady(ctx, podKey(name+"-serve"))
		reconcileOnce()
		Expect(get().Status.Phase).To(Equal(PhaseServing))
	}

	// retryNow moves the last failure back past the retry interval, so the
	// next reconcile may start a new candidate.
	retryNow := func() {
		md := get()
		for i := range md.Status.Conditions {
			if md.Status.Conditions[i].Type == conditionReleased {
				md.Status.Conditions[i].LastTransitionTime = metav1.NewTime(
					time.Now().Add(-evalRetryInterval * time.Second))
			}
		}
		Expect(k8sClient.Status().Update(ctx, &md)).To(Succeed())
	}

	AfterEach(func() {
		deleteAndFinalize(ctx, reconciler, mdKey)
		_ = k8sClient.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: releaseNode}})
	})

	It("starts the new version beside the serving one and switches only once it passes", func() {
		serve("rel-switch", 80000)
		old := mdKey.Name + "-serve"
		gen := changeSpec(newImageSpec)
		candidate := fmt.Sprintf("%s-serve-%d", mdKey.Name, gen)

		reconcileOnce()
		md := get()
		Expect(md.Status.Phase).To(Equal(PhaseServing))
		Expect(md.Status.ActivePod).To(Equal(old))
		Expect(md.Status.Endpoint).To(Equal(servingURL), "traffic stays on the old version meanwhile")
		Expect(md.Status.CandidatePod).To(Equal(candidate))
		Expect(released().Reason).To(Equal(reasonReleaseInProgress))
		var pod corev1.Pod
		Expect(k8sClient.Get(ctx, podKey(candidate), &pod)).To(Succeed())
		Expect(pod.Spec.Containers[0].Image).To(Equal(newImage))
		Expect(pod.Spec.NodeName).To(Equal(releaseNode), "a SingleTenant deployment's candidate may share its own node")
		Expect(pod.Labels[roleLabel]).To(Equal(roleCandidate))
		Expect(pod.Annotations[generationAnnotation]).To(Equal(fmt.Sprint(gen)))

		By("the candidate passes the gate: traffic moves to it and the old pod goes")
		candidateReady(candidate)
		reconcileOnce()
		md = get()
		Expect(md.Status.Phase).To(Equal(PhaseServing))
		Expect(md.Status.ActivePod).To(Equal(candidate))
		Expect(md.Status.Endpoint).To(Equal(candidateURL))
		Expect(md.Status.CandidatePod).To(BeEmpty())
		Expect(md.Status.ObservedGeneration).To(Equal(gen))
		Expect(released().Status).To(Equal(metav1.ConditionTrue))
		Expect(gone(old)).To(BeTrue())
		Expect(k8sClient.Get(ctx, podKey(candidate), &pod)).To(Succeed())
		Expect(pod.Labels).NotTo(HaveKey(roleLabel))

		By("nothing more to release")
		reconcileOnce()
		Expect(get().Status.ActivePod).To(Equal(candidate))
	})

	It("keeps the old version serving when the new one fails, and pauses after three failures", func() {
		serve("rel-fail", 80000)
		old := mdKey.Name + "-serve"
		gen := changeSpec(newImageSpec)
		candidate := fmt.Sprintf("%s-serve-%d", mdKey.Name, gen)
		prober.err = errors.New("unhealthy")
		for i := 1; i <= evalFailureThreshold; i++ {
			reconcileOnce() // starts the candidate
			candidateReady(candidate)
			reconcileOnce() // gates it: fails
			md := get()
			Expect(md.Status.Phase).To(Equal(PhaseServing))
			Expect(md.Status.ActivePod).To(Equal(old))
			Expect(md.Status.Endpoint).To(Equal(servingURL))
			Expect(md.Status.EvalFailures).To(Equal(int32(i)))
			Expect(released().Reason).To(Equal(reasonReleaseFailed))
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, podKey(candidate), &corev1.Pod{}))).To(BeTrue())
			if i == 1 {
				reconcileOnce()
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, podKey(candidate), &corev1.Pod{}))).To(BeTrue(),
					"the next attempt waits for the retry interval")
			}
			retryNow()
		}

		reconcileOnce()
		Expect(released().Reason).To(Equal(reasonReleasePaused))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, podKey(candidate), &corev1.Pod{}))).To(BeTrue(),
			"a paused release starts no candidate")

		By("a newer spec gets fresh attempts")
		next := changeSpec(func(md *amphorav1alpha1.ModelDeployment) { md.Spec.Image = newImage + "-b" })
		reconcileOnce()
		Expect(get().Status.EvalFailures).To(BeZero())
		Expect(get().Status.CandidatePod).To(Equal(fmt.Sprintf("%s-serve-%d", mdKey.Name, next)))
		candidate = get().Status.CandidatePod
		for i := 1; i <= evalFailureThreshold; i++ {
			candidateReady(candidate)
			reconcileOnce()
			retryNow()
			reconcileOnce()
		}
		Expect(released().Reason).To(Equal(reasonReleasePaused))

		By("an operator's approval retries it")
		md := get()
		md.Annotations = map[string]string{approvePromotionAnnotation: labelValueTrue}
		Expect(k8sClient.Update(ctx, &md)).To(Succeed())
		prober.err = nil
		reconcileOnce()
		Expect(k8sClient.Get(ctx, podKey(candidate), &corev1.Pod{})).To(Succeed())
		Expect(get().Status.EvalFailures).To(BeZero())
		candidateReady(candidate)
		reconcileOnce()
		Expect(get().Status.ActivePod).To(Equal(candidate))
	})

	It("holds a release with no room beside the serving pod", func() {
		serve("rel-room", 12000) // room for one 8 GiB pod only
		gen := changeSpec(newImageSpec)
		reconcileOnce()
		md := get()
		Expect(md.Status.Endpoint).To(Equal(servingURL))
		Expect(released().Reason).To(Equal(reasonReleaseBlocked))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, podKey(fmt.Sprintf("%s-serve-%d", mdKey.Name, gen)),
			&corev1.Pod{}))).To(BeTrue())
	})

	It("holds a release whose new image is not verified, without stopping the serving one", func() {
		serve("rel-unsigned", 80000)
		verifier := &fakeImageVerifier{}
		reconciler.ImageVerifier = verifier
		gen := changeSpec(newImageSpec)
		verifier.err = fmt.Errorf("%w: wrong key", imageverify.ErrSignatureInvalid)
		reconcileOnce()
		md := get()
		Expect(md.Status.Phase).To(Equal(PhaseServing))
		Expect(md.Status.Endpoint).To(Equal(servingURL))
		Expect(k8sClient.Get(ctx, podKey(mdKey.Name+"-serve"), &corev1.Pod{})).To(Succeed())
		Expect(meta.FindStatusCondition(md.Status.Conditions, conditionImageVerified).Status).
			To(Equal(metav1.ConditionFalse))
		Expect(released().Reason).To(Equal(reasonReleaseBlocked))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, podKey(fmt.Sprintf("%s-serve-%d", mdKey.Name, gen)),
			&corev1.Pod{}))).To(BeTrue())
	})

	It("replaces an unfinished candidate when the spec changes again", func() {
		serve("rel-supersede", 80000)
		first := changeSpec(newImageSpec)
		reconcileOnce()
		second := changeSpec(func(md *amphorav1alpha1.ModelDeployment) { md.Spec.Image = testImage })
		reconcileOnce()
		Expect(gone(fmt.Sprintf("%s-serve-%d", mdKey.Name, first))).To(BeTrue())
		Expect(get().Status.CandidatePod).To(Equal(fmt.Sprintf("%s-serve-%d", mdKey.Name, second)))
	})

	It("adopts a serving pod from before generations were recorded without releasing it again", func() {
		serve("rel-adopt", 80000)
		var pod corev1.Pod
		Expect(k8sClient.Get(ctx, podKey(mdKey.Name+"-serve"), &pod)).To(Succeed())
		delete(pod.Annotations, generationAnnotation)
		Expect(k8sClient.Update(ctx, &pod)).To(Succeed())
		reconcileOnce()
		Expect(k8sClient.Get(ctx, podKey(mdKey.Name+"-serve"), &pod)).To(Succeed())
		Expect(pod.Annotations[generationAnnotation]).To(Equal(fmt.Sprint(get().Generation)))
		Expect(get().Status.CandidatePod).To(BeEmpty())
	})

	It("rebuilds a release in progress after a controller restart", func() {
		serve("rel-restart", 80000)
		gen := changeSpec(newImageSpec)
		reconcileOnce()
		candidate := fmt.Sprintf("%s-serve-%d", mdKey.Name, gen)

		By("a new controller instance (empty scheduler) restores both placements")
		reconciler = &ModelDeploymentReconciler{
			Client: k8sClient, Scheme: k8sClient.Scheme(), Scheduler: scheduler.NewScheduler(nil),
			EvalProber: prober, APIReader: k8sClient,
		}
		reconcileOnce()
		_, servingPlaced := reconciler.Scheduler.Placement(testNamespace + "/" + mdKey.Name)
		_, candidatePlaced := reconciler.Scheduler.Placement(candidateKey(testNamespace + "/" + mdKey.Name))
		Expect(servingPlaced && candidatePlaced).To(BeTrue())
		candidateReady(candidate)
		reconcileOnce()
		Expect(get().Status.ActivePod).To(Equal(candidate))
	})
})
