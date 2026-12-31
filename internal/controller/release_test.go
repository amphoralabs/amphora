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
	"crypto/ed25519"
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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
	"github.com/amphoralabs/amphora/internal/audit"
	"github.com/amphoralabs/amphora/internal/imageverify"
	"github.com/amphoralabs/amphora/internal/scheduler"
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
	get := func() amphorav1beta1.ModelDeployment {
		var md amphorav1beta1.ModelDeployment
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
	changeSpec := func(edit func(*amphorav1beta1.ModelDeployment)) int64 {
		md := get()
		edit(&md)
		Expect(k8sClient.Update(ctx, &md)).To(Succeed())
		return md.Generation
	}
	newImageSpec := func(md *amphorav1beta1.ModelDeployment) { md.Spec.Image = newImage }
	// servingLabelOf is pod name's serving label ("" if none).
	servingLabelOf := func(name string) string {
		var pod corev1.Pod
		Expect(k8sClient.Get(ctx, podKey(name), &pod)).To(Succeed())
		return pod.Labels[ServingLabel]
	}
	// labelled reports whether pod name carries the serving label for the
	// version that serves.
	labelled := func(name string) bool { return servingLabelOf(name) == servingLabelValue }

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
		Expect(k8sClient.Create(ctx, &amphorav1beta1.ModelDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: amphorav1beta1.ModelDeploymentSpec{Image: testImage,
				TenancyClass: amphorav1beta1.TenancySingleTenant,
				EvalGate:     amphorav1beta1.EvalGateSpec{TimeoutMillis: 150}},
		})).To(Succeed())
		reconcileOnce()
		reconcileOnce()
		var pod corev1.Pod
		Expect(k8sClient.Get(ctx, podKey(name+"-serve"), &pod)).To(Succeed())
		Expect(pod.Spec.Containers[0].Lifecycle).To(Equal(drainBeforeStop()), "its requests can finish when it is replaced")
		markPodReady(ctx, podKey(name+"-serve"))
		reconcileOnce()
		Expect(get().Status.Phase).To(Equal(PhaseServing))
	}

	// retryNow moves the last failure back past the longest backoff, so the
	// next reconcile may start a new candidate.
	retryNow := func() {
		md := get()
		past := metav1.NewTime(time.Now().Add(-evalRetryMax))
		md.Status.LastEvalFailureTime = &past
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
		Expect(labelled(old)).To(BeTrue(), "the serving pod carries the serving label")
		Expect(labelled(candidate)).To(BeFalse(), "an unchecked candidate never does")

		By("the candidate passes the gate: traffic moves to it and the old pod goes")
		candidateReady(candidate)
		reconcileOnce()
		Expect(labelled(candidate)).To(BeTrue())
		Expect(gone(old) || !labelled(old)).To(BeTrue(), "the replaced pod loses the label")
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
			Expect(labelled(old)).To(BeTrue(), "the old version keeps the serving label")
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
		next := changeSpec(func(md *amphorav1beta1.ModelDeployment) { md.Spec.Image = newImage + "-b" })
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
		md.Annotations = map[string]string{ApprovePromotionAnnotation: labelValueTrue}
		Expect(k8sClient.Update(ctx, &md)).To(Succeed())
		prober.err = nil
		reconcileOnce()
		Expect(k8sClient.Get(ctx, podKey(candidate), &corev1.Pod{})).To(Succeed())
		Expect(get().Status.EvalFailures).To(BeZero())
		candidateReady(candidate)
		reconcileOnce()
		Expect(get().Status.ActivePod).To(Equal(candidate))
	})

	It("keeps the serving label on the serving pod only, and removes it when that pod stops being ready", func() {
		serve("rel-label", 80000)
		name := mdKey.Name + "-serve"
		Expect(labelled(name)).To(BeTrue())

		By("a label removed by hand comes back on the next reconcile")
		var pod corev1.Pod
		Expect(k8sClient.Get(ctx, podKey(name), &pod)).To(Succeed())
		delete(pod.Labels, ServingLabel)
		Expect(k8sClient.Update(ctx, &pod)).To(Succeed())
		reconcileOnce()
		Expect(labelled(name)).To(BeTrue())

		By("the serving pod stops being ready: the label goes with the endpoint")
		setPodReady(ctx, podKey(name), corev1.ConditionFalse)
		reconcileOnce()
		md := get()
		Expect(md.Status.Phase).NotTo(Equal(PhaseServing))
		Expect(md.Status.Endpoint).To(BeEmpty())
		Expect(labelled(name)).To(BeFalse())

		By("it passes the gate again: the label returns")
		markPodReady(ctx, podKey(name))
		reconcileOnce()
		Expect(get().Status.Phase).To(Equal(PhaseServing))
		Expect(labelled(name)).To(BeTrue())
	})

	It("clears the endpoint even when the serving label cannot be removed, and retries the removal", func() {
		serve("rel-label-fail", 80000)
		name := mdKey.Name + "-serve"
		reconciler.Client = patchFailingClient{k8sClient}
		setPodReady(ctx, podKey(name), corev1.ConditionFalse)
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mdKey})
		Expect(err).To(HaveOccurred(), "a label that could not be removed is retried")
		Expect(get().Status.Endpoint).To(BeEmpty(), "the proxy stops routing all the same")
		Expect(labelled(name)).To(BeTrue())

		reconciler.Client = k8sClient
		reconcileOnce()
		Expect(labelled(name)).To(BeFalse())
	})

	It("never leaves the serving label without a pod while a new version takes over", func() {
		serve("rel-label-gap", 80000)
		old := mdKey.Name + "-serve"
		candidate := fmt.Sprintf("%s-serve-%d", mdKey.Name, changeSpec(newImageSpec))
		reconcileOnce()
		candidateReady(candidate)

		var seen [][2]bool // old, new: after each change of a pod
		reconciler.Client = patchHookClient{Client: k8sClient, after: func() {
			seen = append(seen, [2]bool{labelled(old), labelled(candidate)})
		}}
		reconcileOnce()
		reconciler.Client = k8sClient
		Expect(get().Status.ActivePod).To(Equal(candidate))
		Expect(seen).To(ContainElement([2]bool{true, true}), "both passed the checks")
		Expect(seen).NotTo(ContainElement([2]bool{false, false}), "a gateway would have nowhere to send requests")
		Expect(labelled(candidate)).To(BeTrue())
	})

	It("takes the serving label from the old version even when the new one cannot be labelled", func() {
		serve("rel-label-stuck", 80000)
		old := mdKey.Name + "-serve"
		candidate := fmt.Sprintf("%s-serve-%d", mdKey.Name, changeSpec(newImageSpec))
		reconcileOnce()
		candidateReady(candidate)

		md := get()
		md.Status.ActivePod = candidate
		reconciler.Client = patchHookClient{Client: k8sClient, refuse: candidate}
		Expect(reconciler.syncServingLabel(ctx, &md)).NotTo(Succeed())
		reconciler.Client = k8sClient
		Expect(labelled(old)).To(BeFalse())
	})

	It("takes the serving label from an unchecked pod before anything else", func() {
		serve("rel-label-forged", 80000)
		old := mdKey.Name + "-serve"
		candidate := fmt.Sprintf("%s-serve-%d", mdKey.Name, changeSpec(newImageSpec))
		reconcileOnce()
		candidateReady(candidate)
		for name, value := range map[string]string{candidate: servingLabelValue, old: ""} {
			var pod corev1.Pod
			Expect(k8sClient.Get(ctx, podKey(name), &pod)).To(Succeed())
			Expect(reconciler.patchServingLabel(ctx, &pod, value)).To(Succeed())
		}

		md := get()
		var seen [][2]bool
		reconciler.Client = patchHookClient{Client: k8sClient, after: func() {
			seen = append(seen, [2]bool{labelled(old), labelled(candidate)})
		}}
		Expect(reconciler.syncServingLabel(ctx, &md)).To(Succeed())
		reconciler.Client = k8sClient
		Expect(seen).To(Equal([][2]bool{{false, false}, {true, false}}))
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

	It("replaces an old version that restarted at another address by the current spec, never passing it off as it",
		func() {
			serve("rel-moved", 80000)
			old := mdKey.Name + "-serve"
			var before, after corev1.Pod
			Expect(k8sClient.Get(ctx, podKey(old), &before)).To(Succeed())
			gen := changeSpec(newImageSpec)
			reconcileOnce() // starts the candidate
			movePod(ctx, podKey(old), "10.0.0.8")
			prober.lastURL = ""
			reconcileOnce()
			Expect(get().Status.Endpoint).To(BeEmpty())
			Expect(prober.lastURL).To(BeEmpty(), "the old version is not gated as if it were the new one")
			reconcileOnce()
			reconcileOnce()
			err := k8sClient.Get(ctx, podKey(get().Status.ActivePod), &after)
			Expect(err).NotTo(HaveOccurred())
			Expect(after.UID).NotTo(Equal(before.UID))
			Expect(after.Spec.Containers[0].Image).To(Equal(newImage))
			Expect(after.Annotations[generationAnnotation]).To(Equal(fmt.Sprint(gen)))
			Expect(get().Status.Phase).NotTo(Equal(PhaseServing), "the new version has not passed the gate yet")
		})

	It("replaces an unfinished candidate when the spec changes again", func() {
		serve("rel-supersede", 80000)
		first := changeSpec(newImageSpec)
		reconcileOnce()
		second := changeSpec(func(md *amphorav1beta1.ModelDeployment) { md.Spec.Image = testImage })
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
	It("is reported from the controller's own audit record", func() {
		pub, priv := mustAuditKey()
		store := audit.DirStore{Root: GinkgoT().TempDir()}
		rec, err := audit.NewRecorder(audit.Config{Chain: "controller.report-test", Key: priv, Store: store})
		Expect(err).NotTo(HaveOccurred())
		serve("rel-report", 80000)
		reconciler.Audit = rec

		By("a new version that fails, then one that passes")
		gen := changeSpec(newImageSpec)
		candidate := fmt.Sprintf("%s-serve-%d", mdKey.Name, gen)
		prober.err = errors.New("unhealthy")
		reconcileOnce()
		candidateReady(candidate)
		reconcileOnce()
		prober.err = nil
		retryNow()
		reconcileOnce()
		candidateReady(candidate)
		reconcileOnce()
		Expect(get().Status.ActivePod).To(Equal(candidate))
		Expect(rec.Close(ctx)).To(Succeed())

		r, err := audit.BuildReport(ctx, store, []ed25519.PublicKey{pub},
			audit.ReportScope{Deployment: testNamespace + "/" + mdKey.Name}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(r.Verified).To(BeTrue())
		Expect(r.Deployments).To(HaveLen(1))
		d := r.Deployments[0]
		Expect(d.Promotions).To(Equal(1), "the release (the first promotion happened before recording)")
		Expect(d.Stopped).To(Equal(1), "the failed attempt")
		whats := make([]string, 0, len(d.Events))
		for _, e := range d.Events {
			whats = append(whats, e.What)
		}
		Expect(whats).To(ContainElements(audit.WhatRolledBack, audit.WhatPromoted, audit.WhatReleased))
		for _, e := range d.Events {
			if e.What == audit.WhatPromoted {
				Expect(e.Summary).To(ContainSubstring(candidate + " took traffic, replacing " + mdKey.Name + "-serve"))
				Expect(e.Image).To(Equal(newImage))
			}
		}

		By("the inventory shows the new version serving")
		inv, err := audit.BuildInventory(ctx, store, []ed25519.PublicKey{pub},
			audit.ReportScope{Deployment: testNamespace + "/" + mdKey.Name}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(inv.Verified).To(BeTrue())
		Expect(inv.Models).To(HaveLen(1), "the failed attempt never served; the first version was not on record")
		Expect(inv.Models[0].Pod).To(Equal(candidate))
		Expect(inv.Models[0].Image).To(Equal(newImage))
		Expect(inv.Models[0].Until).To(BeEmpty())
	})

	Context("with spec.rollout", func() {
		var traffic *fakeTraffic
		const replica = "proxy-1"

		endStep := func() {
			md := get()
			md.Status.Rollout.StepStartedAt = metav1.NewTime(time.Now().Add(-time.Hour))
			Expect(k8sClient.Status().Update(ctx, &md)).To(Succeed())
		}
		// passGate serves the deployment, changes its spec to roll out with
		// rollout, and gets the candidate through the gate.
		passGate := func(name string, rollout amphorav1beta1.RolloutSpec) string {
			serve(name, 80000)
			traffic = &fakeTraffic{counts: map[string]TrafficCounts{replica: {Requests: 7, Errors: 7}}}
			reconciler.Traffic = traffic
			gen := changeSpec(func(md *amphorav1beta1.ModelDeployment) {
				md.Spec.Image = newImage
				md.Spec.Rollout = &rollout
			})
			candidate := fmt.Sprintf("%s-serve-%d", mdKey.Name, gen)
			reconcileOnce()
			candidateReady(candidate)
			reconcileOnce()
			return candidate
		}
		// startRollout is passGate, up to the first step's share of traffic.
		startRollout := func(name string, rollout amphorav1beta1.RolloutSpec) string {
			candidate := passGate(name, rollout)
			endStep()
			reconcileOnce()
			return candidate
		}
		// count sets what the proxy has counted for the new version, on top
		// of the 7 failures counted before the rollout began.
		count := func(requests, errs int64) {
			traffic.counts = map[string]TrafficCounts{replica: {Requests: 7 + requests, Errors: 7 + errs}}
		}

		It("moves traffic step by step, then gives the new version all of it", func() {
			tenPercent := int32(10)
			candidate := startRollout("roll-steps", amphorav1beta1.RolloutSpec{Steps: []int32{10, 50},
				StepSeconds: 30, MaxErrorPercent: &tenPercent, MinRequests: 20})
			old := mdKey.Name + "-serve"
			md := get()
			Expect(md.Status.Rollout).NotTo(BeNil())
			Expect(md.Status.Rollout.Pod).To(Equal(candidate))
			Expect(md.Status.Rollout.Endpoint).To(Equal(candidateURL))
			Expect(md.Status.Rollout.Weight).To(Equal(int32(10)))
			Expect(md.Status.Endpoint).To(Equal(servingURL), "the current version keeps the rest")
			Expect(md.Status.ActivePod).To(Equal(old))
			Expect(released().Reason).To(Equal(reasonRolloutInProgress))
			Expect(servingLabelOf(candidate)).To(Equal(ServingLabelNext),
				"a candidate in a rollout is labelled for the next pool only until it takes over")
			Expect(labelled(old)).To(BeTrue())

			By("failures counted before the rollout do not count against it")
			count(10, 1)
			reconcileOnce()
			md = get()
			Expect(md.Status.Rollout.Requests).To(Equal(int64(10)))
			Expect(md.Status.Rollout.Errors).To(Equal(int64(1)))
			Expect(md.Status.Rollout.Weight).To(Equal(int32(10)), "the step has not lasted stepSeconds")

			By("a step that lasted long enough waits for minRequests")
			endStep()
			reconcileOnce()
			Expect(get().Status.Rollout.Weight).To(Equal(int32(10)))
			count(30, 1)
			reconcileOnce()
			md = get()
			Expect(md.Status.Rollout.Weight).To(Equal(int32(50)))
			Expect(md.Status.Rollout.Step).To(Equal(int32(1)))
			Expect(md.Status.Rollout.StepStartRequests).To(Equal(int64(30)))

			By("after the last step the new version takes all traffic")
			endStep()
			count(60, 2)
			reconcileOnce()
			md = get()
			Expect(md.Status.Rollout).To(BeNil())
			Expect(md.Status.ActivePod).To(Equal(candidate))
			Expect(md.Status.Endpoint).To(Equal(candidateURL))
			Expect(released().Status).To(Equal(metav1.ConditionTrue))
			Expect(gone(old)).To(BeTrue())
			Expect(labelled(candidate)).To(BeTrue())
		})

		It("labels the new version for a gateway's second pool before any request is sent to it", func() {
			candidate := passGate("roll-settle", amphorav1beta1.RolloutSpec{Steps: []int32{50}})
			Expect(servingLabelOf(candidate)).To(Equal(ServingLabelNext))
			Expect(get().Status.Rollout).NotTo(BeNil())
			Expect(get().Status.Rollout.Weight).To(BeZero())
			reconcileOnce()
			Expect(get().Status.Rollout.Weight).To(BeZero(), "a gateway may not know the pod yet")

			endStep()
			reconcileOnce()
			Expect(get().Status.Rollout.Weight).To(Equal(int32(50)))
		})

		It("rolls back when too many of the new version's requests fail", func() {
			candidate := startRollout("roll-errors", amphorav1beta1.RolloutSpec{Steps: []int32{50}})
			Expect(servingLabelOf(candidate)).To(Equal(ServingLabelNext))
			count(20, 2) // 10% > the default 5%
			reconcileOnce()
			md := get()
			Expect(md.Status.Rollout).To(BeNil())
			Expect(md.Status.CandidatePod).To(BeEmpty())
			Expect(md.Status.Endpoint).To(Equal(servingURL))
			Expect(md.Status.EvalFailures).To(Equal(int32(1)))
			Expect(released().Reason).To(Equal(reasonReleaseFailed))
			Expect(released().Message).To(ContainSubstring("2 of 20 requests"))
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, podKey(candidate), &corev1.Pod{}))).To(BeTrue())
		})

		It("stops the new version's share of traffic before taking its label away", func() {
			candidate := startRollout("roll-label-order", amphorav1beta1.RolloutSpec{Steps: []int32{50}})
			count(20, 2)
			reconciler.Client = patchFailingClient{k8sClient}
			_, _ = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mdKey})
			Expect(get().Status.Rollout).To(BeNil(), "no share of traffic is sent to the new version any more")
			Expect(gone(candidate)).To(BeTrue(), "a label that cannot be removed does not stop the rollback")
			Expect(get().Status.EvalFailures).To(Equal(int32(1)))
			reconciler.Client = k8sClient
			reconcileOnce()
			Expect(get().Status.Rollout).To(BeNil(), "the rolled-back version is not tried again at once")
		})

		It("rolls back when the proxy's counts cannot be read", func() {
			startRollout("roll-unmeasured", amphorav1beta1.RolloutSpec{Steps: []int32{50}})
			traffic.err = errors.New("proxy pod proxy-1: connection refused")
			reconcileOnce()
			md := get()
			Expect(md.Status.Rollout).To(BeNil())
			Expect(md.Status.Endpoint).To(Equal(servingURL))
			Expect(released().Message).To(ContainSubstring(reasonRolloutUnmeasured))
		})

		It("rolls back when the new version stops being ready", func() {
			candidate := startRollout("roll-unready", amphorav1beta1.RolloutSpec{Steps: []int32{50}})
			var pod corev1.Pod
			Expect(k8sClient.Get(ctx, podKey(candidate), &pod)).To(Succeed())
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
			Expect(k8sClient.Status().Update(ctx, &pod)).To(Succeed())
			reconcileOnce()
			Expect(get().Status.Rollout).To(BeNil())
			Expect(released().Message).To(ContainSubstring(reasonRolloutPodNotReady))
		})

		It("rolls back when the new version restarts at another address", func() {
			candidate := startRollout("roll-moved", amphorav1beta1.RolloutSpec{Steps: []int32{50}})
			movePod(ctx, podKey(candidate), "10.0.0.99")
			reconcileOnce()
			Expect(get().Status.Rollout).To(BeNil())
			Expect(get().Status.Endpoint).To(Equal(servingURL))
			Expect(released().Message).To(ContainSubstring("another address"))
		})

		It("refuses to start a rollout it could not measure", func() {
			serve("roll-unconfigured", 80000)
			gen := changeSpec(func(md *amphorav1beta1.ModelDeployment) {
				md.Spec.Image = newImage
				md.Spec.Rollout = &amphorav1beta1.RolloutSpec{Steps: []int32{50}}
			})
			reconcileOnce()
			candidateReady(fmt.Sprintf("%s-serve-%d", mdKey.Name, gen))
			reconcileOnce()
			md := get()
			Expect(md.Status.Rollout).To(BeNil())
			Expect(md.Status.Endpoint).To(Equal(servingURL))
			Expect(released().Message).To(ContainSubstring(reasonRolloutNotConfigured))
		})

		It("moves traffic back before removing a candidate a newer spec replaces", func() {
			startRollout("roll-superseded", amphorav1beta1.RolloutSpec{Steps: []int32{50}})
			changeSpec(func(md *amphorav1beta1.ModelDeployment) { md.Spec.Image = newImage + "-b" })
			reconcileOnce()
			md := get()
			Expect(md.Status.Rollout).To(BeNil())
			Expect(md.Status.Endpoint).To(Equal(servingURL))
		})

		It("starts the current step over after a controller restart", func() {
			startRollout("roll-restart", amphorav1beta1.RolloutSpec{Steps: []int32{50}})
			count(10, 0)
			reconcileOnce()
			Expect(get().Status.Rollout.Requests).To(Equal(int64(10)))
			endStep()
			reconciler.tallies.Clear() // what a restart loses
			reconcileOnce()
			md := get()
			Expect(md.Status.Rollout).NotTo(BeNil(), "not completed on counts it no longer has")
			Expect(md.Status.Rollout.Requests).To(BeZero())
			Expect(md.Status.Rollout.StepStartedAt.Time).To(BeTemporally("~", time.Now(), time.Minute))
		})
	})
})

// fakeTraffic stands in for the proxy's request counts.
type fakeTraffic struct {
	counts map[string]TrafficCounts
	err    error
}

func (f *fakeTraffic) ReadNext(context.Context, string, string) (map[string]TrafficCounts, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := make(map[string]TrafficCounts, len(f.counts))
	for k, v := range f.counts {
		out[k] = v
	}
	return out, nil
}

// mustAuditKey returns a fresh audit signing key.
func mustAuditKey() (ed25519.PublicKey, ed25519.PrivateKey) {
	privPEM, pubPEM, err := audit.GenerateKey()
	Expect(err).NotTo(HaveOccurred())
	priv, err := audit.ParsePrivateKey(privPEM)
	Expect(err).NotTo(HaveOccurred())
	pub, err := audit.ParsePublicKey(pubPEM)
	Expect(err).NotTo(HaveOccurred())
	return pub, priv
}

// patchHookClient calls after once a patch is done, and refuses patches of
// the object named refuse.
type patchHookClient struct {
	client.Client
	after  func()
	refuse string
}

func (c patchHookClient) Patch(ctx context.Context, obj client.Object, patch client.Patch,
	opts ...client.PatchOption) error {
	if c.refuse != "" && obj.GetName() == c.refuse {
		return errors.New("patch refused")
	}
	err := c.Client.Patch(ctx, obj, patch, opts...)
	if c.after != nil {
		c.after()
	}
	return err
}

// patchFailingClient refuses every patch, as an API server that rejects
// label changes would.
type patchFailingClient struct{ client.Client }

func (patchFailingClient) Patch(context.Context, client.Object, client.Patch, ...client.PatchOption) error {
	return errors.New("patch refused")
}
