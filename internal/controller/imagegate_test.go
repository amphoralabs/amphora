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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	amphorav1alpha1 "github.com/ramin-fazli/amphora/api/v1alpha1"
	"github.com/ramin-fazli/amphora/internal/imageverify"
	"github.com/ramin-fazli/amphora/internal/scheduler"
)

// fakeImageVerifier returns err for every image and counts its calls.
type fakeImageVerifier struct {
	err   error
	calls int
}

func (f *fakeImageVerifier) Verify(context.Context, string) error {
	f.calls++
	return f.err
}

var _ = Describe("Model image signature gate", func() {
	const nodeName = "gpu-node-imagegate"
	ctx := context.Background()
	var (
		reconciler *ModelDeploymentReconciler
		verifier   *fakeImageVerifier
	)

	BeforeEach(func() {
		verifier = &fakeImageVerifier{}
		reconciler = &ModelDeploymentReconciler{
			Client:        k8sClient,
			Scheme:        k8sClient.Scheme(),
			Scheduler:     scheduler.NewScheduler(nil),
			ImageVerifier: verifier,
		}
		Expect(k8sClient.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   nodeName,
			Labels: map[string]string{NodeVRAMLabel: "80000"},
		}})).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}})
		})
	})

	create := func(name string) types.NamespacedName {
		key := types.NamespacedName{Name: name, Namespace: testNamespace}
		Expect(k8sClient.Create(ctx, &amphorav1alpha1.ModelDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: amphorav1alpha1.ModelDeploymentSpec{
				Image:        testImage,
				TenancyClass: amphorav1alpha1.TenancySingleTenant,
			},
		})).To(Succeed())
		DeferCleanup(func() { deleteAndFinalize(ctx, reconciler, key) })
		return key
	}
	reconcileOnce := func(key types.NamespacedName) ctrl.Result {
		res, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	get := func(key types.NamespacedName) amphorav1alpha1.ModelDeployment {
		var md amphorav1alpha1.ModelDeployment
		Expect(k8sClient.Get(ctx, key, &md)).To(Succeed())
		return md
	}
	// livePods counts md's pods that are not being deleted.
	livePods := func(name string) int {
		var pods corev1.PodList
		Expect(k8sClient.List(ctx, &pods, client.InNamespace(testNamespace),
			client.MatchingLabels{hijackedByLabel: name})).To(Succeed())
		n := 0
		for _, p := range pods.Items {
			if p.DeletionTimestamp.IsZero() {
				n++
			}
		}
		return n
	}
	expectCondition := func(md amphorav1alpha1.ModelDeployment, status metav1.ConditionStatus, reason string) {
		GinkgoHelper()
		c := meta.FindStatusCondition(md.Status.Conditions, conditionImageVerified)
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(status))
		Expect(c.Reason).To(Equal(reason))
		Expect(c.ObservedGeneration).To(Equal(md.Generation))
	}

	It("runs a verified image, and does not re-check it on every reconcile", func() {
		key := create("imagegate-verified")
		reconcileOnce(key) // finalizer
		reconcileOnce(key)

		md := get(key)
		Expect(md.Status.Phase).To(Equal(PhaseWarming))
		expectCondition(md, metav1.ConditionTrue, reasonSignatureVerified)
		Expect(livePods(key.Name)).To(Equal(1))
		Expect(verifier.calls).To(Equal(1))

		reconcileOnce(key)
		Expect(verifier.calls).To(Equal(1), "a verified generation must not be re-checked")
	})

	It("never creates a pod for an image whose signature is invalid, and does not retry", func() {
		verifier.err = fmt.Errorf("%w: wrong key", imageverify.ErrSignatureInvalid)
		key := create("imagegate-invalid")
		reconcileOnce(key)
		res := reconcileOnce(key)

		md := get(key)
		Expect(md.Status.Phase).To(Equal(PhaseRejected))
		Expect(md.Status.Endpoint).To(BeEmpty())
		expectCondition(md, metav1.ConditionFalse, reasonSignatureInvalid)
		Expect(livePods(key.Name)).To(BeZero())
		Expect(res).To(Equal(ctrl.Result{}))
		_, placed := reconciler.Scheduler.Placement(key.String())
		Expect(placed).To(BeFalse())
	})

	It("keeps an image with no signature yet Pending, and retries", func() {
		verifier.err = imageverify.ErrNoSignature
		key := create("imagegate-unsigned")
		reconcileOnce(key)
		res := reconcileOnce(key)

		md := get(key)
		Expect(md.Status.Phase).To(Equal(PhasePending))
		expectCondition(md, metav1.ConditionFalse, reasonSignatureNotFound)
		Expect(livePods(key.Name)).To(BeZero())
		Expect(res.RequeueAfter).To(Equal(pendingRequeueInterval))
	})

	It("treats an unreachable registry as not verified (Pending), never as a pass", func() {
		verifier.err = errors.New("dial tcp: connection refused")
		key := create("imagegate-unreachable")
		reconcileOnce(key)
		res := reconcileOnce(key)

		md := get(key)
		Expect(md.Status.Phase).To(Equal(PhasePending))
		expectCondition(md, metav1.ConditionFalse, reasonVerificationUnavailable)
		Expect(livePods(key.Name)).To(BeZero())
		Expect(res.RequeueAfter).To(Equal(pendingRequeueInterval))
	})

	It("removes a running pod when the image changes to one that does not verify", func() {
		key := create("imagegate-changed")
		reconcileOnce(key)
		reconcileOnce(key)
		Expect(livePods(key.Name)).To(Equal(1))

		By("switching to an image whose signature does not verify")
		verifier.err = fmt.Errorf("%w: wrong key", imageverify.ErrSignatureInvalid)
		md := get(key)
		md.Spec.Image = testImage + "-unsigned"
		Expect(k8sClient.Update(ctx, &md)).To(Succeed())
		reconcileOnce(key)

		md = get(key)
		Expect(md.Status.Phase).To(Equal(PhaseRejected))
		Expect(md.Status.ActivePod).To(BeEmpty())
		expectCondition(md, metav1.ConditionFalse, reasonSignatureInvalid)
		Expect(livePods(key.Name)).To(BeZero())
		var pod corev1.Pod
		err := k8sClient.Get(ctx, types.NamespacedName{Name: key.Name + "-serve", Namespace: testNamespace}, &pod)
		Expect(apierrors.IsNotFound(err) || !pod.DeletionTimestamp.IsZero()).To(BeTrue(),
			"the pod running the old image must be deleted")
	})

	It("does nothing when verification is off", func() {
		reconciler.ImageVerifier = nil
		key := create("imagegate-off")
		reconcileOnce(key)
		reconcileOnce(key)

		md := get(key)
		Expect(md.Status.Phase).To(Equal(PhaseWarming))
		Expect(meta.FindStatusCondition(md.Status.Conditions, conditionImageVerified)).To(BeNil())
	})
})
