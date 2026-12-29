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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
	"github.com/amphoralabs/amphora/internal/scheduler"
)

const testMIGResource = "nvidia.com/mig-1g.10gb"

var _ = Describe("MIG slices a node offers", func() {
	const (
		nodeName = "mig-node"
		mdName   = "mig-model"
	)
	ctx := context.Background()
	oneSlice := corev1.ResourceRequirements{Limits: corev1.ResourceList{testMIGResource: resource.MustParse("1")}}
	key := types.NamespacedName{Name: mdName, Namespace: testNamespace}

	It("places a model only where a slice is left after the pods that already hold one", func() {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName,
			Labels: map[string]string{NodeVRAMLabel: "81920", NodeMIGCapableLabel: nodeMIGCapableTrue}}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })
		node.Status.Capacity = corev1.ResourceList{testMIGResource: resource.MustParse("1")}
		node.Status.Allocatable = node.Status.Capacity
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())

		By("a pod Amphora did not create holds the only slice")
		other := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "holds-a-slice", Namespace: testNamespace},
			Spec: corev1.PodSpec{NodeName: nodeName,
				Containers: []corev1.Container{{Name: "c", Image: testImage, Resources: oneSlice}}}}
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, other, client.GracePeriodSeconds(0)) })

		reconciler := &ModelDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Scheduler: scheduler.NewScheduler(nil)}
		Expect(k8sClient.Create(ctx, &amphorav1beta1.ModelDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: mdName, Namespace: testNamespace},
			Spec: amphorav1beta1.ModelDeploymentSpec{Image: testImage, GPUFraction: "1g.10gb",
				TenancyClass: amphorav1beta1.TenancyRegulatedMultiTenant, Resources: &oneSlice},
		})).To(Succeed())
		DeferCleanup(func() { deleteAndFinalize(ctx, reconciler, key) })
		reconcileOnce := func() {
			GinkgoHelper()
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
		}
		reconcileOnce() // finalizer
		reconcileOnce()
		var md amphorav1beta1.ModelDeployment
		Expect(k8sClient.Get(ctx, key, &md)).To(Succeed())
		Expect(md.Status.Phase).To(Equal(PhasePending))
		var pod corev1.Pod
		podKey := types.NamespacedName{Name: mdName + "-serve", Namespace: testNamespace}
		Expect(client.IgnoreNotFound(k8sClient.Get(ctx, podKey, &pod))).To(Succeed())
		Expect(pod.Name).To(BeEmpty(), "no pod may be sent to a node without a free slice")

		By("the slice is free again")
		Expect(k8sClient.Delete(ctx, other, client.GracePeriodSeconds(0))).To(Succeed())
		reconcileOnce()
		Expect(k8sClient.Get(ctx, podKey, &pod)).To(Succeed())
		Expect(pod.Spec.NodeName).To(Equal(nodeName))
	})
	It("keeps other tenants off a node until a removed SingleTenant model has stopped", func() {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "stopping-node", Labels: map[string]string{NodeVRAMLabel: "81920"}}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })
		old := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "old-serve", Namespace: testNamespace, Labels: map[string]string{hijackedByLabel: "old"}},
			Spec: corev1.PodSpec{NodeName: node.Name, Containers: []corev1.Container{{Name: "c", Image: testImage,
				Env: []corev1.EnvVar{{Name: tenancyClassEnv, Value: string(amphorav1beta1.TenancySingleTenant)}}}}}}
		Expect(k8sClient.Create(ctx, old)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, old, client.GracePeriodSeconds(0)) })
		// No kubelet here: the pod keeps its deletion timestamp, as during its grace period.
		Expect(k8sClient.Delete(ctx, old)).To(Succeed())

		reconciler := &ModelDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Scheduler: scheduler.NewScheduler(nil)}
		place := func() error {
			GinkgoHelper()
			Expect(reconciler.syncSchedulerNodes(ctx)).To(Succeed())
			_, err := reconciler.Scheduler.Place(scheduler.PlacementRequest{Model: "other/new", VRAMMB: 8192,
				TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant, RequestedMode: scheduler.PackingModeTimeSlice})
			return err
		}
		Expect(place()).To(MatchError(ContainSubstring("still stopping")))

		By("the deployment is created again with a class that could share")
		again := old.DeepCopy()
		again.ObjectMeta = metav1.ObjectMeta{Name: "old-serve-again", Namespace: testNamespace, Labels: old.Labels}
		again.Spec.Containers[0].Env[0].Value = string(amphorav1beta1.TenancyTrustedMultiTenant)
		Expect(k8sClient.Create(ctx, again)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, again, client.GracePeriodSeconds(0)) })
		Expect(place()).To(MatchError(ContainSubstring("still stopping")))

		By("the old pod has gone")
		Expect(k8sClient.Delete(ctx, old, client.GracePeriodSeconds(0))).To(Succeed())
		Expect(place()).To(Succeed())
	})
})
