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
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
	"github.com/amphoralabs/amphora/internal/scheduler"
)

func TestNodeSpecGPUs(t *testing.T) {
	for name, tc := range map[string]struct {
		labels  map[string]string
		devices string
		gpus    int
		shared  bool
		invalid bool
	}{
		"no count means one":                 {devices: "1", gpus: 1},
		"one GPU, time-sliced":               {devices: "4", gpus: 1, shared: true},
		"NVIDIA's label":                     {labels: map[string]string{gpuCountDiscoveryLabel: "2"}, devices: "2", gpus: 2},
		"two GPUs, time-sliced":              {labels: map[string]string{gpuCountDiscoveryLabel: "2"}, devices: "8", gpus: 2, shared: true},
		"Amphora's label wins over NVIDIA's": {labels: map[string]string{NodeGPUCountLabel: "4", gpuCountDiscoveryLabel: "2"}, devices: "4", gpus: 4},
		"the Operator's default MIG strategy, MIG off": {labels: map[string]string{gpuCountDiscoveryLabel: "2",
			"nvidia.com/mig.strategy": "single", gpuProductLabel: "NVIDIA-L4"}, devices: "2", gpus: 2},
		"NVIDIA's label counts slices": {labels: map[string]string{gpuCountDiscoveryLabel: "7",
			"nvidia.com/mig.strategy": "single", gpuProductLabel: "NVIDIA-A100-SXM4-80GB-MIG-1g.10gb"},
			devices: "7", gpus: 1, shared: true},
		"zero GPUs is refused":                 {labels: map[string]string{NodeGPUCountLabel: "0"}, devices: "1", invalid: true},
		"a count that is no number is refused": {labels: map[string]string{NodeGPUCountLabel: "two"}, devices: "1", invalid: true},
		"an absurd count is refused":           {labels: map[string]string{NodeGPUCountLabel: "1000000000"}, devices: "1", invalid: true},
	} {
		t.Run(name, func(t *testing.T) {
			node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", Labels: map[string]string{NodeVRAMLabel: "48000"}}}
			for k, v := range tc.labels {
				node.Labels[k] = v
			}
			node.Status.Capacity = corev1.ResourceList{nvidiaGPU: resource.MustParse(tc.devices)}
			node.Status.Allocatable = node.Status.Capacity
			spec, err := nodeSpecFromLabels(node)
			if (err != nil) != tc.invalid {
				t.Fatalf("error = %v, want invalid = %v", err, tc.invalid)
			}
			if spec.GPUs != tc.gpus || spec.GPUsShared != tc.shared {
				t.Fatalf("GPUs = %d shared = %v, want %d and %v", spec.GPUs, spec.GPUsShared, tc.gpus, tc.shared)
			}
		})
	}
}

var _ = Describe("a node with several GPUs", func() {
	It("does not count a GPU that another pod holds", func() {
		ctx := context.Background()
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "two-gpu-node",
			Labels: map[string]string{NodeVRAMLabel: "48000", NodeGPUCountLabel: "2"}}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, node) })
		node.Status.Capacity = corev1.ResourceList{nvidiaGPU: resource.MustParse("2")}
		node.Status.Allocatable = node.Status.Capacity
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
		other := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "holds-a-gpu", Namespace: testNamespace},
			Spec: corev1.PodSpec{NodeName: node.Name, Containers: []corev1.Container{{Name: "c", Image: testImage,
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{nvidiaGPU: resource.MustParse("1")}}}}}}
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, other, client.GracePeriodSeconds(0)) })

		reconciler := &ModelDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Scheduler: scheduler.NewScheduler(nil)}
		place := func(model string, gpus string) error {
			GinkgoHelper()
			Expect(reconciler.syncSchedulerNodes(ctx)).To(Succeed())
			req, err := placementRequestFor(&amphorav1beta1.ModelDeployment{
				ObjectMeta: metav1.ObjectMeta{Name: model, Namespace: testNamespace},
				Spec: amphorav1beta1.ModelDeploymentSpec{TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant,
					GPUFraction: GPUFractionTimeSlice, Resources: &corev1.ResourceRequirements{
						Limits: corev1.ResourceList{nvidiaGPU: resource.MustParse(gpus)}}},
			})
			Expect(err).NotTo(HaveOccurred())
			_, err = reconciler.Scheduler.Place(req)
			return err
		}
		Expect(place("both", "2")).To(MatchError(ContainSubstring("without 2 free nvidia.com/gpu")))
		Expect(place("one", "1")).To(Succeed())
		Expect(place("one-more", "1")).To(MatchError(ContainSubstring("without 1 free nvidia.com/gpu")))
	})
})
