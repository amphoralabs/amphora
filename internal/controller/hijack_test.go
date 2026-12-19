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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
	"github.com/amphoralabs/amphora/internal/scheduler"
)

var _ = Describe("ModelDeployment pause-pod hijack", func() {
	Context("When a matching PausePool has an idle pod", func() {
		const mdName = "test-md-hijack"
		const poolName = "test-pool-hijack"
		const nodeName = "gpu-node-hijack"

		ctx := context.Background()
		mdKey := types.NamespacedName{Name: mdName, Namespace: testNamespace}
		poolKey := types.NamespacedName{Name: poolName, Namespace: testNamespace}
		var mdReconciler *ModelDeploymentReconciler
		var poolReconciler *PausePoolReconciler

		BeforeEach(func() {
			mdReconciler = &ModelDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Scheduler: scheduler.NewScheduler(nil)}
			poolReconciler = &PausePoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}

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

			pool := &amphorav1beta1.PausePool{
				ObjectMeta: metav1.ObjectMeta{Name: poolName, Namespace: testNamespace},
				Spec: amphorav1beta1.PausePoolSpec{
					NodeName:     nodeName,
					TenancyClass: amphorav1beta1.TenancySingleTenant,
					GPUSlice:     "full",
					TargetSize:   1,
					PauseImage:   testPauseImage,
				},
			}
			Expect(k8sClient.Create(ctx, pool)).To(Succeed())
			_, err := poolReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: poolKey})
			Expect(err).NotTo(HaveOccurred())
			Expect(listPausePods(ctx, poolName)).To(HaveLen(1))

			md := &amphorav1beta1.ModelDeployment{
				ObjectMeta: metav1.ObjectMeta{Name: mdName, Namespace: testNamespace},
				Spec: amphorav1beta1.ModelDeploymentSpec{
					Image:        testImage,
					TenancyClass: amphorav1beta1.TenancySingleTenant,
				},
			}
			Expect(k8sClient.Create(ctx, md)).To(Succeed())
		})

		AfterEach(func() {
			deleteAndFinalize(ctx, mdReconciler, mdKey)
			for _, p := range listPausePods(ctx, poolName) {
				_ = k8sClient.Delete(ctx, &p)
			}
			var hijacked corev1.PodList
			_ = k8sClient.List(ctx, &hijacked, client.InNamespace(testNamespace), client.MatchingLabels{hijackedByLabel: mdName})
			for i := range hijacked.Items {
				_ = k8sClient.Delete(ctx, &hijacked.Items[i])
			}
			var pool amphorav1beta1.PausePool
			if err := k8sClient.Get(ctx, poolKey, &pool); err == nil {
				_ = k8sClient.Delete(ctx, &pool)
			}
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}
			_ = k8sClient.Delete(ctx, node)
		})

		It("hijacks the idle pod, patches it, and reaches PhaseWarming", func() {
			By("first reconcile: adds the scheduler finalizer")
			_, err := mdReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mdKey})
			Expect(err).NotTo(HaveOccurred())

			By("second reconcile: schedules and hijacks the pause pod")
			_, err = mdReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mdKey})
			Expect(err).NotTo(HaveOccurred())

			var warmed amphorav1beta1.ModelDeployment
			Expect(k8sClient.Get(ctx, mdKey, &warmed)).To(Succeed())
			Expect(warmed.Status.Phase).To(Equal(PhaseWarming))
			Expect(warmed.Status.ActivePod).NotTo(BeEmpty())

			var pod corev1.Pod
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: warmed.Status.ActivePod, Namespace: testNamespace}, &pod)).To(Succeed())
			Expect(pod.Spec.Containers[0].Image).To(Equal(testImage))
			Expect(pod.Spec.RuntimeClassName).NotTo(BeNil())
			Expect(*pod.Spec.RuntimeClassName).To(Equal(nvidiaRuntimeClassName))
			Expect(pod.Annotations).To(HaveKeyWithValue(modelAnnotation, mdName))
			Expect(pod.Labels).To(HaveKeyWithValue(hijackedByLabel, mdName))
			Expect(pod.Labels).NotTo(HaveKey(poolNameLabel))
			Expect(pod.OwnerReferences).To(HaveLen(1))
			Expect(pod.OwnerReferences[0].Name).To(Equal(mdName))
			Expect(pod.OwnerReferences[0].Kind).To(Equal("ModelDeployment"))

			By("the pool no longer counts the hijacked pod")
			Expect(listPausePods(ctx, poolName)).To(BeEmpty())

			By("re-reconciling is idempotent: no second pod is hijacked")
			_, err = mdReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mdKey})
			Expect(err).NotTo(HaveOccurred())
			var reconfirmed amphorav1beta1.ModelDeployment
			Expect(k8sClient.Get(ctx, mdKey, &reconfirmed)).To(Succeed())
			Expect(reconfirmed.Status.ActivePod).To(Equal(warmed.Status.ActivePod))

			By("a lost status.activePod (failed status write) adopts the hijacked pod instead of hijacking another")
			reconfirmed.Status.ActivePod = ""
			Expect(k8sClient.Status().Update(ctx, &reconfirmed)).To(Succeed())
			_, err = mdReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mdKey})
			Expect(err).NotTo(HaveOccurred())
			var adopted amphorav1beta1.ModelDeployment
			Expect(k8sClient.Get(ctx, mdKey, &adopted)).To(Succeed())
			Expect(adopted.Status.ActivePod).To(Equal(warmed.Status.ActivePod))
			var owned corev1.PodList
			Expect(k8sClient.List(ctx, &owned, client.InNamespace(testNamespace), client.MatchingLabels{hijackedByLabel: mdName})).To(Succeed())
			Expect(owned.Items).To(HaveLen(1))

			By("pool pods carry a readiness probe so a freshly swapped container is not seen as Ready early")
			Expect(pod.Spec.Containers[0].ReadinessProbe).NotTo(BeNil())
			Expect(pod.Spec.Containers[0].ReadinessProbe.HTTPGet.Path).To(Equal(probePath))
		})
	})

	Context("When a time-sliced TrustedMultiTenant pool runs on a node without MIG", func() {
		const mdName = "test-md-hijack-timeslice"
		const poolName = "test-pool-timeslice"
		const nodeName = "gpu-node-timeslice"

		ctx := context.Background()
		mdKey := types.NamespacedName{Name: mdName, Namespace: testNamespace}
		poolKey := types.NamespacedName{Name: poolName, Namespace: testNamespace}
		var mdReconciler *ModelDeploymentReconciler

		BeforeEach(func() {
			mdReconciler = &ModelDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Scheduler: scheduler.NewScheduler(nil)}
			poolReconciler := &PausePoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}

			Expect(k8sClient.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: nodeName, Labels: map[string]string{NodeVRAMLabel: "24000"},
			}})).To(Succeed())
			Expect(k8sClient.Create(ctx, &amphorav1beta1.PausePool{
				ObjectMeta: metav1.ObjectMeta{Name: poolName, Namespace: testNamespace},
				Spec: amphorav1beta1.PausePoolSpec{
					NodeName:     nodeName,
					TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant,
					GPUSlice:     GPUFractionTimeSlice,
					TargetSize:   1,
					PauseImage:   testPauseImage,
				},
			})).To(Succeed())
			_, err := poolReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: poolKey})
			Expect(err).NotTo(HaveOccurred())
			Expect(listPausePods(ctx, poolName)).To(HaveLen(1))

			Expect(k8sClient.Create(ctx, &amphorav1beta1.ModelDeployment{
				ObjectMeta: metav1.ObjectMeta{Name: mdName, Namespace: testNamespace},
				Spec: amphorav1beta1.ModelDeploymentSpec{
					Image:        testImage,
					TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant,
					GPUFraction:  GPUFractionTimeSlice,
				},
			})).To(Succeed())
		})

		AfterEach(func() {
			deleteAndFinalize(ctx, mdReconciler, mdKey)
			for _, p := range listPausePods(ctx, poolName) {
				_ = k8sClient.Delete(ctx, &p)
			}
			var hijacked corev1.PodList
			_ = k8sClient.List(ctx, &hijacked, client.InNamespace(testNamespace), client.MatchingLabels{hijackedByLabel: mdName})
			for i := range hijacked.Items {
				_ = k8sClient.Delete(ctx, &hijacked.Items[i])
			}
			_ = k8sClient.Delete(ctx, &amphorav1beta1.PausePool{ObjectMeta: metav1.ObjectMeta{Name: poolName, Namespace: testNamespace}})
			_ = k8sClient.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}})
		})

		It("takes the pool's idle pod for a model that asks for a time-sliced share", func() {
			poolPod := listPausePods(ctx, poolName)[0].Name
			for range 2 { // finalizer, then placement and hijack
				_, err := mdReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mdKey})
				Expect(err).NotTo(HaveOccurred())
			}

			var warmed amphorav1beta1.ModelDeployment
			Expect(k8sClient.Get(ctx, mdKey, &warmed)).To(Succeed())
			Expect(warmed.Status.Phase).To(Equal(PhaseWarming))
			Expect(warmed.Status.EffectivePackingMode).To(Equal(string(scheduler.PackingModeTimeSlice)))
			Expect(warmed.Status.ActivePod).To(Equal(poolPod))
			Expect(listPausePods(ctx, poolName)).To(BeEmpty())
		})
	})

	Context("When the idle pool pod is on a roomier node than a free GPU elsewhere", func() {
		const mdName = "test-md-prefer-pool"
		const poolName = "test-pool-prefer"
		const poolNode = "gpu-node-prefer-pool"
		const tightNode = "gpu-node-prefer-tight"

		ctx := context.Background()
		mdKey := types.NamespacedName{Name: mdName, Namespace: testNamespace}
		poolKey := types.NamespacedName{Name: poolName, Namespace: testNamespace}
		var mdReconciler *ModelDeploymentReconciler

		BeforeEach(func() {
			mdReconciler = &ModelDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Scheduler: scheduler.NewScheduler(nil)}
			poolReconciler := &PausePoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}

			// Best fit alone picks the node with the least free VRAM, the
			// one without a pool pod.
			Expect(k8sClient.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: poolNode, Labels: map[string]string{NodeVRAMLabel: "80000"},
			}})).To(Succeed())
			Expect(k8sClient.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: tightNode, Labels: map[string]string{NodeVRAMLabel: "9000"},
			}})).To(Succeed())
			Expect(k8sClient.Create(ctx, &amphorav1beta1.PausePool{
				ObjectMeta: metav1.ObjectMeta{Name: poolName, Namespace: testNamespace},
				Spec: amphorav1beta1.PausePoolSpec{
					NodeName:     poolNode,
					TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant,
					GPUSlice:     GPUFractionTimeSlice,
					TargetSize:   1,
					PauseImage:   testPauseImage,
				},
			})).To(Succeed())
			_, err := poolReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: poolKey})
			Expect(err).NotTo(HaveOccurred())
			Expect(listPausePods(ctx, poolName)).To(HaveLen(1))

			Expect(k8sClient.Create(ctx, &amphorav1beta1.ModelDeployment{
				ObjectMeta: metav1.ObjectMeta{Name: mdName, Namespace: testNamespace},
				Spec: amphorav1beta1.ModelDeploymentSpec{
					Image:        testImage,
					TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant,
					GPUFraction:  GPUFractionTimeSlice,
				},
			})).To(Succeed())
		})

		AfterEach(func() {
			deleteAndFinalize(ctx, mdReconciler, mdKey)
			for _, p := range listPausePods(ctx, poolName) {
				_ = k8sClient.Delete(ctx, &p)
			}
			var owned corev1.PodList
			_ = k8sClient.List(ctx, &owned, client.InNamespace(testNamespace), client.MatchingLabels{hijackedByLabel: mdName})
			for i := range owned.Items {
				_ = k8sClient.Delete(ctx, &owned.Items[i])
			}
			_ = k8sClient.Delete(ctx, &amphorav1beta1.PausePool{ObjectMeta: metav1.ObjectMeta{Name: poolName, Namespace: testNamespace}})
			_ = k8sClient.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: poolNode}})
			_ = k8sClient.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: tightNode}})
		})

		It("places the model on the pool pod's node and takes the pod instead of cold-creating", func() {
			poolPod := listPausePods(ctx, poolName)[0].Name
			for range 2 { // finalizer, then placement and hijack
				_, err := mdReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mdKey})
				Expect(err).NotTo(HaveOccurred())
			}

			var warmed amphorav1beta1.ModelDeployment
			Expect(k8sClient.Get(ctx, mdKey, &warmed)).To(Succeed())
			Expect(warmed.Status.Phase).To(Equal(PhaseWarming))
			Expect(warmed.Status.ActivePod).To(Equal(poolPod))
			var pod corev1.Pod
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: poolPod, Namespace: testNamespace}, &pod)).To(Succeed())
			Expect(pod.Spec.NodeName).To(Equal(poolNode))
			Expect(pod.Labels).NotTo(HaveKey(coldStartLabel))
		})
	})

	Context("When no PausePool has an idle pod for the placement", func() {
		const mdName = "test-md-no-pool"
		const nodeName = "gpu-node-no-pool"

		ctx := context.Background()
		mdKey := types.NamespacedName{Name: mdName, Namespace: testNamespace}
		var mdReconciler *ModelDeploymentReconciler

		BeforeEach(func() {
			mdReconciler = &ModelDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Scheduler: scheduler.NewScheduler(nil)}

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

			md := &amphorav1beta1.ModelDeployment{
				ObjectMeta: metav1.ObjectMeta{Name: mdName, Namespace: testNamespace},
				Spec: amphorav1beta1.ModelDeploymentSpec{
					Image:        testImage,
					TenancyClass: amphorav1beta1.TenancySingleTenant,
				},
			}
			Expect(k8sClient.Create(ctx, md)).To(Succeed())
		})

		AfterEach(func() {
			deleteAndFinalize(ctx, mdReconciler, mdKey)
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}
			_ = k8sClient.Delete(ctx, node)
		})

		It("falls back to a cold-created pod and reaches PhaseWarming", func() {
			_, err := mdReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mdKey})
			Expect(err).NotTo(HaveOccurred())
			_, err = mdReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mdKey})
			Expect(err).NotTo(HaveOccurred())

			var warmed amphorav1beta1.ModelDeployment
			Expect(k8sClient.Get(ctx, mdKey, &warmed)).To(Succeed())
			Expect(warmed.Status.Phase).To(Equal(PhaseWarming))
			Expect(warmed.Status.ActivePod).To(Equal(mdName + "-serve"))

			var pod corev1.Pod
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: warmed.Status.ActivePod, Namespace: testNamespace}, &pod)).To(Succeed())
			Expect(pod.Spec.NodeName).To(Equal(nodeName))
			Expect(pod.Spec.Containers[0].Image).To(Equal(testImage))
			Expect(pod.Labels).To(HaveKeyWithValue(coldStartLabel, labelValueTrue))
			Expect(pod.Spec.Containers[0].ReadinessProbe).NotTo(BeNil())
			Expect(pod.OwnerReferences).To(HaveLen(1))
			Expect(pod.OwnerReferences[0].Name).To(Equal(mdName))

			By("re-reconciling adopts the same pod instead of creating another")
			_, err = mdReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mdKey})
			Expect(err).NotTo(HaveOccurred())
			var again amphorav1beta1.ModelDeployment
			Expect(k8sClient.Get(ctx, mdKey, &again)).To(Succeed())
			Expect(again.Status.ActivePod).To(Equal(warmed.Status.ActivePod))
		})
	})
})
