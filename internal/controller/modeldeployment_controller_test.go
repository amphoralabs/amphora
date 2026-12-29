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
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
	"github.com/amphoralabs/amphora/internal/scheduler"
)

const (
	testNamespace = "default"
	testImage     = "example.com/models/demo:v1"
)

// deleteAndFinalize deletes md and drives reconciler through the deletion
// path so the schedulerFinalizer is removed and envtest can actually
// garbage-collect the object between specs.
func deleteAndFinalize(ctx context.Context, reconciler *ModelDeploymentReconciler, key types.NamespacedName) {
	var current amphorav1beta1.ModelDeployment
	if err := k8sClient.Get(ctx, key, &current); errors.IsNotFound(err) {
		return
	}
	Expect(k8sClient.Delete(ctx, &current)).To(Succeed())
	// envtest runs no garbage collector or kubelet; remove the deployment's pods by hand.
	Expect(k8sClient.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(key.Namespace),
		client.MatchingLabels{hijackedByLabel: key.Name}, client.GracePeriodSeconds(0))).To(Succeed())
	_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	Expect(err).NotTo(HaveOccurred())
}

var _ = Describe("ModelDeployment Controller", func() {
	Context("When a compatible GPU node has capacity", func() {
		const resourceName = "test-resource-scheduled"
		const nodeName = "gpu-node-1"

		ctx := context.Background()
		typeNamespacedName := types.NamespacedName{Name: resourceName, Namespace: testNamespace}
		var reconciler *ModelDeploymentReconciler

		BeforeEach(func() {
			reconciler = &ModelDeploymentReconciler{
				Client:    k8sClient,
				Scheme:    k8sClient.Scheme(),
				Scheduler: scheduler.NewScheduler(nil),
			}

			By("registering a GPU node")
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeName,
					Labels: map[string]string{
						NodeVRAMLabel:       "80000",
						NodeMIGCapableLabel: nodeMIGCapableTrue,
					},
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())

			By("creating the ModelDeployment")
			resource := &amphorav1beta1.ModelDeployment{
				ObjectMeta: metav1.ObjectMeta{Name: resourceName, Namespace: testNamespace},
				Spec: amphorav1beta1.ModelDeploymentSpec{
					Image:        testImage,
					TenancyClass: amphorav1beta1.TenancySingleTenant,
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())
		})

		AfterEach(func() {
			deleteAndFinalize(ctx, reconciler, typeNamespacedName)
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}
			_ = k8sClient.Delete(ctx, node)
		})

		It("adds a finalizer on the first reconcile, then schedules the placement", func() {
			By("first reconcile: adds the scheduler finalizer")
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			var afterFinalizer amphorav1beta1.ModelDeployment
			Expect(k8sClient.Get(ctx, typeNamespacedName, &afterFinalizer)).To(Succeed())
			Expect(afterFinalizer.Finalizers).To(ContainElement(schedulerFinalizer))

			By("second reconcile: places the deployment via the Packing Scheduler")
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			var scheduled amphorav1beta1.ModelDeployment
			Expect(k8sClient.Get(ctx, typeNamespacedName, &scheduled)).To(Succeed())
			Expect(scheduled.Status.Phase).To(Equal(PhaseWarming))
			Expect(scheduled.Status.EffectivePackingMode).To(Equal(string(scheduler.PackingModeDedicated)))
			Expect(scheduled.Status.ObservedGeneration).To(Equal(scheduled.Generation))

			placement, ok := reconciler.Scheduler.Placement(typeNamespacedName.String())
			Expect(ok).To(BeTrue())
			Expect(placement.NodeID).To(Equal(nodeName))
		})

		It("releases the placement's capacity when the resource is deleted", func() {
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			_, ok := reconciler.Scheduler.Placement(typeNamespacedName.String())
			Expect(ok).To(BeTrue())

			deleteAndFinalize(ctx, reconciler, typeNamespacedName)

			_, ok = reconciler.Scheduler.Placement(typeNamespacedName.String())
			Expect(ok).To(BeFalse())
		})
	})

	Context("When the only GPU node cannot do MIG", func() {
		const nodeName = "gpu-node-no-mig"

		ctx := context.Background()
		var reconciler *ModelDeploymentReconciler

		BeforeEach(func() {
			reconciler = &ModelDeploymentReconciler{
				Client:    k8sClient,
				Scheme:    k8sClient.Scheme(),
				Scheduler: scheduler.NewScheduler(nil),
			}
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name:   nodeName,
				Labels: map[string]string{NodeVRAMLabel: "24000"}, // e.g. an L4: no MIG
			}}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}})
		})

		create := func(name, gpuFraction string) types.NamespacedName {
			key := types.NamespacedName{Name: name, Namespace: testNamespace}
			Expect(k8sClient.Create(ctx, &amphorav1beta1.ModelDeployment{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
				Spec: amphorav1beta1.ModelDeploymentSpec{
					Image:        testImage,
					TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant,
					GPUFraction:  gpuFraction,
				},
			})).To(Succeed())
			DeferCleanup(func() { deleteAndFinalize(ctx, reconciler, key) })
			for range 2 { // finalizer, then placement
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).NotTo(HaveOccurred())
			}
			return key
		}

		It("places a TrustedMultiTenant model that asks for a time-sliced share", func() {
			key := create("trusted-timeslice", GPUFractionTimeSlice)

			var md amphorav1beta1.ModelDeployment
			Expect(k8sClient.Get(ctx, key, &md)).To(Succeed())
			Expect(md.Status.Phase).To(Equal(PhaseWarming))
			Expect(md.Status.EffectivePackingMode).To(Equal(string(scheduler.PackingModeTimeSlice)))
			placement, ok := reconciler.Scheduler.Placement(key.String())
			Expect(ok).To(BeTrue())
			Expect(placement.NodeID).To(Equal(nodeName))
		})

		It("keeps a TrustedMultiTenant model with no gpuFraction Pending, since it defaults to MIG", func() {
			key := create("trusted-default", "")

			var md amphorav1beta1.ModelDeployment
			Expect(k8sClient.Get(ctx, key, &md)).To(Succeed())
			Expect(md.Status.Phase).To(Equal(PhasePending))
			_, ok := reconciler.Scheduler.Placement(key.String())
			Expect(ok).To(BeFalse())
		})
	})

	Context("When no GPU node has capacity", func() {
		const resourceName = "test-resource-pending"

		ctx := context.Background()
		typeNamespacedName := types.NamespacedName{Name: resourceName, Namespace: testNamespace}
		var reconciler *ModelDeploymentReconciler

		BeforeEach(func() {
			reconciler = &ModelDeploymentReconciler{
				Client:    k8sClient,
				Scheme:    k8sClient.Scheme(),
				Scheduler: scheduler.NewScheduler(nil),
			}
			resource := &amphorav1beta1.ModelDeployment{
				ObjectMeta: metav1.ObjectMeta{Name: resourceName, Namespace: testNamespace},
				Spec: amphorav1beta1.ModelDeploymentSpec{
					Image:        testImage,
					TenancyClass: amphorav1beta1.TenancySingleTenant,
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())
		})

		AfterEach(func() {
			deleteAndFinalize(ctx, reconciler, typeNamespacedName)
		})

		It("marks the deployment Pending and requeues rather than erroring", func() {
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(pendingRequeueInterval))

			var pending amphorav1beta1.ModelDeployment
			Expect(k8sClient.Get(ctx, typeNamespacedName, &pending)).To(Succeed())
			Expect(pending.Status.Phase).To(Equal(PhasePending))
		})
	})

	Context("When the gpuFraction doesn't match the MIG profile pattern", func() {
		const resourceName = "test-resource-rejected"

		ctx := context.Background()
		typeNamespacedName := types.NamespacedName{Name: resourceName, Namespace: testNamespace}
		var reconciler *ModelDeploymentReconciler

		BeforeEach(func() {
			reconciler = &ModelDeploymentReconciler{
				Client:    k8sClient,
				Scheme:    k8sClient.Scheme(),
				Scheduler: scheduler.NewScheduler(nil),
			}
			resource := &amphorav1beta1.ModelDeployment{
				ObjectMeta: metav1.ObjectMeta{Name: resourceName, Namespace: testNamespace},
				Spec: amphorav1beta1.ModelDeploymentSpec{
					Image:        testImage,
					TenancyClass: amphorav1beta1.TenancySingleTenant,
					GPUFraction:  "not-a-mig-profile",
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())
		})

		AfterEach(func() {
			deleteAndFinalize(ctx, reconciler, typeNamespacedName)
		})

		It("marks the deployment Rejected without requeueing", func() {
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))

			var rejected amphorav1beta1.ModelDeployment
			Expect(k8sClient.Get(ctx, typeNamespacedName, &rejected)).To(Succeed())
			Expect(rejected.Status.Phase).To(Equal(PhaseRejected))
		})
	})
})
