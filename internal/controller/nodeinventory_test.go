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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	amphorav1alpha1 "github.com/ramin-fazli/amphora/api/v1alpha1"
	"github.com/ramin-fazli/amphora/internal/scheduler"
)

var _ = Describe("GPU node inventory: nodes that leave", func() {
	const (
		firstNode  = "inv-first"
		secondNode = "inv-second"
	)
	ctx := context.Background()
	var (
		reconciler *ModelDeploymentReconciler
		mdKey      types.NamespacedName
	)

	gpuNode := func(name string) {
		Expect(k8sClient.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: name, Labels: map[string]string{NodeVRAMLabel: "80000"},
		}})).To(Succeed())
	}
	setVRAMLabel := func(name, value string) { // "" removes the label
		var node corev1.Node
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, &node)).To(Succeed())
		if value == "" {
			delete(node.Labels, NodeVRAMLabel)
		} else {
			node.Labels[NodeVRAMLabel] = value
		}
		Expect(k8sClient.Update(ctx, &node)).To(Succeed())
	}
	reconcileOnce := func() {
		GinkgoHelper()
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mdKey})
		Expect(err).NotTo(HaveOccurred())
	}
	// reconcileForNode reconciles the deployment the way a node event does:
	// only if the node watch maps the event to it.
	reconcileForNode := func(name string) {
		GinkgoHelper()
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
		Expect(reconciler.deploymentsForNode(ctx, node)).To(ContainElement(reconcile.Request{NamespacedName: mdKey}))
		reconcileOnce()
	}
	get := func() amphorav1alpha1.ModelDeployment {
		var md amphorav1alpha1.ModelDeployment
		Expect(k8sClient.Get(ctx, mdKey, &md)).To(Succeed())
		return md
	}
	podNode := func() string {
		GinkgoHelper()
		var pod corev1.Pod
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: mdKey.Name + "-serve", Namespace: testNamespace}, &pod)).To(Succeed())
		return pod.Spec.NodeName
	}
	podGone := func() bool {
		err := k8sClient.Get(ctx, types.NamespacedName{Name: mdKey.Name + "-serve", Namespace: testNamespace}, &corev1.Pod{})
		return apierrors.IsNotFound(err)
	}

	// placeOnFirst creates a deployment and places it on firstNode, the only
	// GPU node at that point.
	placeOnFirst := func(name string) {
		gpuNode(firstNode)
		mdKey = types.NamespacedName{Name: name, Namespace: testNamespace}
		reconciler = &ModelDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Scheduler: scheduler.NewScheduler(nil)}
		Expect(k8sClient.Create(ctx, &amphorav1alpha1.ModelDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec:       amphorav1alpha1.ModelDeploymentSpec{Image: testImage, TenancyClass: amphorav1alpha1.TenancySingleTenant},
		})).To(Succeed())
		reconcileOnce() // finalizer
		reconcileOnce() // place + pod
		Expect(podNode()).To(Equal(firstNode))
	}

	AfterEach(func() {
		deleteAndFinalize(ctx, reconciler, mdKey)
		for _, n := range []string{firstNode, secondNode} {
			_ = k8sClient.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: n}})
		}
	})

	It("evicts a deployment from a node that loses its GPU label, and places nothing there", func() {
		placeOnFirst("inv-unlabelled")

		By("the node stops declaring GPU capacity")
		setVRAMLabel(firstNode, "")
		reconcileForNode(firstNode)
		md := get()
		Expect(md.Status.Phase).To(Equal(PhasePending))
		Expect(md.Status.Endpoint).To(BeEmpty())
		Expect(podGone()).To(BeTrue(), "the pod on the former GPU node must be gone")
		Expect(reconciler.Scheduler.NodeIDs()).NotTo(ContainElement(firstNode))

		By("with no other GPU node it stays Pending rather than returning to the unlabelled node")
		reconcileOnce()
		Expect(get().Status.Phase).To(Equal(PhasePending))
		Expect(podGone()).To(BeTrue())

		By("a new GPU node is used")
		gpuNode(secondNode)
		reconcileOnce()
		Expect(podNode()).To(Equal(secondNode))
		Expect(get().Status.Phase).To(Equal(PhaseWarming))
	})

	It("forgets a deleted node and re-places its deployment on another one", func() {
		placeOnFirst("inv-deleted")
		gpuNode(secondNode)

		By("the node is deleted")
		Expect(k8sClient.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: firstNode}})).To(Succeed())
		reconcileForNode(firstNode)
		Expect(get().Status.Phase).To(Equal(PhasePending))
		Expect(reconciler.Scheduler.NodeIDs()).To(ConsistOf(secondNode))

		reconcileOnce()
		Expect(podNode()).To(Equal(secondNode))
	})

	It("keeps a node whose GPU label becomes malformed, so a typo does not evict what runs there", func() {
		placeOnFirst("inv-malformed")

		setVRAMLabel(firstNode, "lots")
		reconcileForNode(firstNode)
		Expect(get().Status.Phase).To(Equal(PhaseWarming))
		Expect(podNode()).To(Equal(firstNode))
		Expect(reconciler.Scheduler.NodeIDs()).To(ContainElement(firstNode))
	})
})
