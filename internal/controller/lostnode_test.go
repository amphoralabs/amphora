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
	"time"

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

var _ = Describe("a node that disappears or is drained", func() {
	const (
		lostNode = "lost-first"
		freeNode = "lost-second"
		region   = "eu-west-1"
	)
	ctx := context.Background()
	var (
		reconciler *ModelDeploymentReconciler
		keys       []types.NamespacedName
	)

	addNode := func(name, inRegion string) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: name, Labels: map[string]string{NodeVRAMLabel: "80000", RegionLabel: inRegion},
		}})).To(Succeed())
	}
	setReady := func(name string, status corev1.ConditionStatus) {
		GinkgoHelper()
		var node corev1.Node
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, &node)).To(Succeed())
		node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}
		Expect(k8sClient.Status().Update(ctx, &node)).To(Succeed())
	}
	reconcileOnce := func(key types.NamespacedName) {
		GinkgoHelper()
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
	}
	get := func(key types.NamespacedName) amphorav1beta1.ModelDeployment {
		GinkgoHelper()
		var md amphorav1beta1.ModelDeployment
		Expect(k8sClient.Get(ctx, key, &md)).To(Succeed())
		return md
	}
	// pods maps the deployment's pods to their node, live and being deleted.
	pods := func(key types.NamespacedName) (live, deleting map[string]string) {
		GinkgoHelper()
		var list corev1.PodList
		Expect(k8sClient.List(ctx, &list, client.InNamespace(key.Namespace),
			client.MatchingLabels{hijackedByLabel: key.Name})).To(Succeed())
		live, deleting = map[string]string{}, map[string]string{}
		for _, p := range list.Items {
			if p.DeletionTimestamp.IsZero() {
				live[p.Name] = p.Spec.NodeName
			} else {
				deleting[p.Name] = p.Spec.NodeName
			}
		}
		return live, deleting
	}
	create := func(name string, regions ...string) types.NamespacedName {
		GinkgoHelper()
		key := types.NamespacedName{Name: name, Namespace: testNamespace}
		keys = append(keys, key)
		Expect(k8sClient.Create(ctx, &amphorav1beta1.ModelDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: amphorav1beta1.ModelDeploymentSpec{Image: testImage,
				TenancyClass: amphorav1beta1.TenancySingleTenant, AllowedRegions: regions},
		})).To(Succeed())
		reconcileOnce(key) // finalizer
		reconcileOnce(key) // place + pod
		return key
	}
	// evictPod does what Kubernetes does with a lost node's pods. envtest has no
	// kubelet, so, as on a lost node, the deletion never completes.
	evictPod := func(key types.NamespacedName) {
		GinkgoHelper()
		Expect(k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: get(key).Status.ActivePod, Namespace: key.Namespace}})).To(Succeed())
	}

	BeforeEach(func() {
		keys = nil
		reconciler = &ModelDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(),
			Scheduler: scheduler.NewScheduler(nil)}
		addNode(lostNode, region)
		setReady(lostNode, corev1.ConditionTrue)
	})
	AfterEach(func() {
		for _, key := range keys {
			deleteAndFinalize(ctx, reconciler, key)
		}
		for _, n := range []string{lostNode, freeNode} {
			_ = k8sClient.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: n}})
		}
	})

	It("places the model on another node once Kubernetes gave the pod up, without removing the old pod", func() {
		key := create("lost-model")
		addNode(freeNode, region)

		By("the node stops answering: until Kubernetes gives the pod up, it is waited for")
		setReady(lostNode, corev1.ConditionUnknown)
		reconcileOnce(key)
		live, _ := pods(key)
		Expect(live).To(Equal(map[string]string{"lost-model-serve": lostNode}))

		By("Kubernetes marks the pod for deletion")
		evictPod(key)
		reconcileOnce(key)
		Expect(get(key).Status.Phase).To(Equal(PhasePending))
		Expect(get(key).Status.Endpoint).To(BeEmpty())
		reconcileOnce(key)
		live, deleting := pods(key)
		Expect(live).To(HaveLen(1))
		Expect(live).To(HaveKeyWithValue(get(key).Status.ActivePod, freeNode))
		Expect(deleting).To(Equal(map[string]string{"lost-model-serve": lostNode}),
			"it may still run there, so it is not force-deleted")

		By("reconciling again changes nothing")
		reconcileOnce(key)
		again, _ := pods(key)
		Expect(again).To(Equal(live))
	})

	It("does so after a controller restart too", func() {
		key := create("lost-restart")
		addNode(freeNode, region)
		setReady(lostNode, corev1.ConditionUnknown)
		evictPod(key)
		reconciler = &ModelDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(),
			Scheduler: scheduler.NewScheduler(nil)}
		reconcileOnce(key)
		reconcileOnce(key)
		live, _ := pods(key)
		Expect(live).To(HaveLen(1))
		Expect(live).To(HaveKeyWithValue(get(key).Status.ActivePod, freeNode))
	})

	It("keeps the isolation and residency rules", func() {
		key := create("lost-resident", region)
		addNode(freeNode, "us-east-1")
		setReady(lostNode, corev1.ConditionUnknown)
		evictPod(key)
		reconcileOnce(key)
		reconcileOnce(key)
		live, _ := pods(key)
		Expect(live).To(BeEmpty(), "the free node is outside the allowed regions")
		Expect(get(key).Status.Phase).To(Equal(PhasePending))

		By("the node answers again, its old pod not stopped yet: another tenant still may not share it")
		Expect(k8sClient.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: freeNode}})).To(Succeed())
		setReady(lostNode, corev1.ConditionTrue)
		other := create("lost-other")
		live, _ = pods(other)
		Expect(live).To(BeEmpty())
		Expect(get(other).Status.Phase).To(Equal(PhasePending))
	})

	It("does not put a drained model back on the cordoned node", func() {
		key := create("lost-drained")
		podName := key.Name + "-serve"
		addNode(freeNode, region)
		var node corev1.Node
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lostNode}, &node)).To(Succeed())
		node.Spec.Unschedulable = true
		Expect(k8sClient.Update(ctx, &node)).To(Succeed())

		By("cordoning alone moves nothing")
		reconcileOnce(key)
		live, _ := pods(key)
		Expect(live).To(Equal(map[string]string{podName: lostNode}))

		By("the pod is evicted and stops before the next reconcile")
		Expect(k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: podName, Namespace: testNamespace}}, client.GracePeriodSeconds(0))).To(Succeed())
		reconcileOnce(key)
		reconcileOnce(key)
		live, _ = pods(key)
		Expect(live).To(Equal(map[string]string{podName: freeNode}))
	})

	It("moves a release candidate off the node while the current version keeps serving", func() {
		key := create("lost-release")
		md := get(key)
		req, err := placementRequestFor(&md)
		Expect(err).NotTo(HaveOccurred())
		addNode(freeNode, region)
		Expect(reconciler.syncSchedulerNodes(ctx)).To(Succeed())
		_, err = reconciler.Scheduler.Restore(candidateRequest(req), freeNode)
		Expect(err).NotTo(HaveOccurred())
		setReady(freeNode, corev1.ConditionFalse)
		left, err := reconciler.leaveUnavailableNodes(ctx, &md, req.Model)
		Expect(err).NotTo(HaveOccurred())
		Expect(left).To(BeEmpty(), "the serving pod was not lost")
		_, placed := reconciler.Scheduler.Placement(candidateKey(req.Model))
		Expect(placed).To(BeFalse())
		_, placed = reconciler.Scheduler.Placement(req.Model)
		Expect(placed).To(BeTrue())
	})

	It("does not refill a PausePool on the node", func() {
		pool := &amphorav1beta1.PausePool{ObjectMeta: metav1.ObjectMeta{Name: "lost-pool", Namespace: testNamespace},
			Spec: amphorav1beta1.PausePoolSpec{NodeName: lostNode, TargetSize: 2, GPUSlice: GPUFractionTimeSlice,
				TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant}}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		defer func() { Expect(k8sClient.Delete(ctx, pool)).To(Succeed()) }()
		setReady(lostNode, corev1.ConditionUnknown)
		pools := &PausePoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		reconcilePool := func() (time.Duration, int) {
			GinkgoHelper()
			res, err := pools.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(pool)})
			Expect(err).NotTo(HaveOccurred())
			list, err := pools.listPoolPods(ctx, pool)
			Expect(err).NotTo(HaveOccurred())
			return res.RequeueAfter, len(list)
		}
		wait, count := reconcilePool()
		Expect(count).To(BeZero())
		Expect(wait).To(BeNumerically(">", 0), "it is filled once the node is back")

		setReady(lostNode, corev1.ConditionTrue)
		_, count = reconcilePool()
		Expect(count).To(Equal(2))
		Expect(k8sClient.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(testNamespace),
			client.MatchingLabels{poolNameLabel: pool.Name}, client.GracePeriodSeconds(0))).To(Succeed())
	})
})
