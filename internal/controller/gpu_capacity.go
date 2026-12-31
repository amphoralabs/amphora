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
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
	"github.com/amphoralabs/amphora/internal/scheduler"
)

const (
	// NodeVRAMLabel declares a node's total GPU VRAM capacity in MiB. Nodes
	// without this label are not GPU nodes and are skipped by Packing
	// Scheduler node discovery. This is a placeholder convention: a real GPU
	// fleet would populate node capacity via a device-plugin/node-feature-
	// discovery integration, which doesn't exist yet.
	NodeVRAMLabel = "amphora.amphora.sh/gpu-vram-mb"
	// NodeGPUCountLabel declares how many GPUs of equal size the memory in
	// NodeVRAMLabel is spread over. Without it the count comes from
	// gpuCountDiscoveryLabel, and without that it is one.
	NodeGPUCountLabel = "amphora.amphora.sh/gpu-count"
	// gpuCountDiscoveryLabel is set by NVIDIA's GPU feature discovery, which the
	// GPU Operator installs.
	gpuCountDiscoveryLabel = "nvidia.com/gpu.count"
	// gpuProductLabel is set by the same discovery. It contains migProductPart
	// when nvidia.com/gpu stands for MIG slices (MIG strategy "single" on a node
	// with MIG on); gpuCountDiscoveryLabel then counts slices instead of GPUs.
	gpuProductLabel = "nvidia.com/gpu.product"
	migProductPart  = "-MIG-"
	// NodeMIGCapableLabel declares whether the node's GPU supports MIG
	// (Hopper/Blackwell), required for RegulatedMultiTenant placements.
	// Defaults to false if absent.
	NodeMIGCapableLabel = "amphora.amphora.sh/gpu-mig-capable"

	// RegionLabel is the standard Kubernetes node region label (set by cloud
	// providers, or by the operator on bare metal). The Packing Scheduler uses
	// it to enforce allowedRegions; a node without it never matches a
	// deployment that declares allowedRegions.
	RegionLabel = "topology.kubernetes.io/region"

	// labelValueTrue is the canonical truthy label value used across
	// controller labels (shared to satisfy goconst).
	labelValueTrue = "true"
	// nodeMIGCapableTrue is NodeMIGCapableLabel's only truthy value.
	nodeMIGCapableTrue = labelValueTrue
)

// GPUFractionTimeSlice is the gpuFraction (and PausePool gpuSlice) value that
// asks for a time-sliced share of a GPU instead of a MIG slice: logical
// separation only, no guaranteed VRAM or fault isolation, so only
// TrustedMultiTenant may use it.
const GPUFractionTimeSlice = "timeslice"

// defaultVRAMMB is used when spec.GPUFraction doesn't declare a MIG profile
// name. It's a PoC placeholder standing in for a real per-model footprint
// estimate (e.g. from the model's weight size), pending that mechanism.
const defaultVRAMMB int64 = 8192

// syncSchedulerNodes lists cluster nodes carrying NodeVRAMLabel and
// registers/refreshes them in the Packing Scheduler's inventory.
// Malformed labels on an individual node are skipped rather than failing
// the whole sync, so one bad node doesn't block reconciling every
// ModelDeployment in the cluster (a node already known keeps its last good
// state, so a typo cannot evict what runs there).
//
// A node that was deleted, or no longer carries NodeVRAMLabel, is removed
// from the inventory, so nothing new is placed on it. Its placements go
// with it: each deployment that had one then fails to restore at the node
// its pod occupies and is evicted and re-placed (evictAndReplace). The node
// watch queues those deployments on the same event.
func (r *ModelDeploymentReconciler) syncSchedulerNodes(ctx context.Context) error {
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes, client.HasLabels{NodeVRAMLabel}); err != nil {
		return fmt.Errorf("listing GPU nodes: %w", err)
	}
	held, occupants, err := r.podsOnNodes(ctx, nodes.Items)
	if err != nil {
		return err
	}
	labelled := make(map[string]struct{}, len(nodes.Items))
	for _, n := range nodes.Items {
		labelled[n.Name] = struct{}{}
		spec, err := nodeSpecFromLabels(n)
		if err != nil {
			continue
		}
		for name, count := range held[n.Name] {
			if name == nvidiaGPU {
				spec.GPUDevices -= count
				continue
			}
			spec.MIGSlices[name] -= count
		}
		spec.Occupants = occupants[n.Name]
		if err := r.Scheduler.SyncNode(spec); err != nil {
			continue
		}
	}
	for _, id := range r.Scheduler.NodeIDs() {
		if _, ok := labelled[id]; !ok {
			log.FromContext(ctx).Info("GPU node gone or no longer labelled; removing it from the scheduler", "node", id)
			_ = r.Scheduler.RemoveNode(id) // only fails if it is already gone
		}
	}
	return nil
}

func nodeSpecFromLabels(n corev1.Node) (scheduler.NodeSpec, error) {
	vramStr := n.Labels[NodeVRAMLabel]
	vramMB, err := strconv.ParseInt(vramStr, 10, 64)
	if err != nil || vramMB <= 0 {
		return scheduler.NodeSpec{}, fmt.Errorf("node %s: invalid %s label %q", n.Name, NodeVRAMLabel, vramStr)
	}
	gpus, err := gpuCount(n.Labels)
	if err != nil {
		return scheduler.NodeSpec{}, fmt.Errorf("node %s: %w", n.Name, err)
	}
	return scheduler.NodeSpec{
		ID:          n.Name,
		TotalVRAMMB: vramMB,
		GPUs:        gpus,
		GPUDevices:  gpuDevices(n.Status.Allocatable),
		// With time-slicing the device plugin offers each GPU several times.
		GPUsShared: gpuDevices(n.Status.Capacity) > int64(gpus),
		MIGCapable: n.Labels[NodeMIGCapableLabel] == nodeMIGCapableTrue,
		Region:     n.Labels[RegionLabel],
		MIGSlices:  migSlices(n.Status.Allocatable),

		Unavailable: nodeUnavailable(&n),
	}, nil
}

// gpuCount is how many GPUs a node's labels declare: one unless they say more.
func gpuCount(labels map[string]string) (int, error) {
	for _, label := range []string{NodeGPUCountLabel, gpuCountDiscoveryLabel} {
		value, ok := labels[label]
		if !ok || (label == gpuCountDiscoveryLabel && strings.Contains(labels[gpuProductLabel], migProductPart)) {
			continue
		}
		count, err := strconv.Atoi(value)
		if err != nil || count < 1 || count > maxGPUsPerNode {
			return 0, fmt.Errorf("invalid %s label %q", label, value)
		}
		return count, nil
	}
	return 1, nil
}

// maxGPUsPerNode bounds the count a label can declare, far above any machine.
const maxGPUsPerNode = 1024

// nvidiaGPU is the extended resource the NVIDIA device plugin offers GPUs, or
// time-sliced shares of them, as.
const nvidiaGPU = "nvidia.com/gpu"

// gpuDevices returns how many nvidia.com/gpu are in list.
func gpuDevices(list corev1.ResourceList) int64 {
	quantity := list[nvidiaGPU]
	return quantity.Value()
}

// migResourcePrefix starts the extended resources the NVIDIA device plugin
// offers MIG slices as with its mixed strategy, e.g. "nvidia.com/mig-1g.10gb".
const migResourcePrefix = "nvidia.com/mig-"

// migSlices returns the MIG slices in list, by resource name (never nil).
func migSlices(list corev1.ResourceList) map[string]int64 {
	out := map[string]int64{}
	for name, quantity := range list {
		if strings.HasPrefix(string(name), migResourcePrefix) {
			out[string(name)] = quantity.Value()
		}
	}
	return out
}

// podsOnNodes reads what is on each node. held counts the MIG slices and nvidia.com/gpu held by
// pods that are not a placement in the scheduler: idle PausePool pods, pods
// Amphora did not create, and deployments' pods that are still shutting down.
// occupants are the deployments with a pod there, shutting down or not.
func (r *ModelDeploymentReconciler) podsOnNodes(ctx context.Context, nodes []corev1.Node) (
	held map[string]map[string]int64, occupants map[string]map[string]amphorav1beta1.TenancyClass, err error) {
	held = map[string]map[string]int64{}
	occupants = map[string]map[string]amphorav1beta1.TenancyClass{}
	for _, n := range nodes {
		held[n.Name] = map[string]int64{}
		occupants[n.Name] = map[string]amphorav1beta1.TenancyClass{}
	}
	var pods corev1.PodList
	// Read-only, and on every reconcile: do not copy each pod out of the cache.
	if err := r.List(ctx, &pods, client.UnsafeDisableDeepCopy); err != nil {
		return nil, nil, fmt.Errorf("listing the pods on GPU nodes: %w", err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		onNode, ok := held[pod.Spec.NodeName]
		if !ok || isTerminal(pod) {
			continue
		}
		if name := pod.Labels[hijackedByLabel]; name != "" {
			key, class := pod.Namespace+"/"+name, podTenancyClass(pod)
			if other, seen := occupants[pod.Spec.NodeName][key]; seen && other != class {
				// Deleted and created again with another class while the old
				// pod is stopping: share with nobody until it has gone.
				class = amphorav1beta1.TenancySingleTenant
			}
			occupants[pod.Spec.NodeName][key] = class
			if pod.DeletionTimestamp.IsZero() {
				continue // a placement holds its slices
			}
		}
		for _, c := range pod.Spec.Containers {
			for name, count := range migSlices(c.Resources.Limits) {
				onNode[name] += count
			}
			onNode[nvidiaGPU] += gpuDevices(c.Resources.Limits)
		}
	}
	return held, occupants, nil
}

// tenancyClassEnv tells a serving or pool pod its tenancy class.
const tenancyClassEnv = "AMPHORA_TENANCY_CLASS"

// podTenancyClass is the tenancy class a serving pod was created for. A pod
// that does not say is taken for the strictest one.
func podTenancyClass(pod *corev1.Pod) amphorav1beta1.TenancyClass {
	for _, c := range pod.Spec.Containers {
		for _, e := range c.Env {
			if e.Name == tenancyClassEnv && e.Value != "" {
				return amphorav1beta1.TenancyClass(e.Value)
			}
		}
	}
	return amphorav1beta1.TenancySingleTenant
}

// migProfileVRAMPattern matches the VRAM component of NVIDIA's MIG profile
// naming convention, e.g. "1g.10gb" -> "10", including the media-engine and
// graphics variants some GPUs only offer, e.g. "1g.24gb-me" or "1g.24gb+gfx"
// (RTX PRO 6000) -> "24".
var migProfileVRAMPattern = regexp.MustCompile(`(?i)(\d+)gb(?:[-+][a-z]+(?:\.[a-z]+)*)?$`)

// ParseGPUFractionVRAMMB extracts the VRAM footprint (MiB) implied by a MIG
// profile name. Empty input and GPUFractionTimeSlice return defaultVRAMMB. A non-empty value that
// doesn't match the "<slices>g.<N>gb" convention is rejected rather than
// guessed at.
func ParseGPUFractionVRAMMB(gpuFraction string) (int64, error) {
	if gpuFraction == "" || gpuFraction == GPUFractionTimeSlice {
		return defaultVRAMMB, nil
	}
	m := migProfileVRAMPattern.FindStringSubmatch(gpuFraction)
	if m == nil {
		return 0, fmt.Errorf("gpuFraction %q does not match the MIG profile pattern \"<slices>g.<N>gb\"", gpuFraction)
	}
	gb, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || gb <= 0 || gb > math.MaxInt64/1024 {
		return 0, fmt.Errorf("gpuFraction %q has an invalid VRAM component", gpuFraction)
	}
	return gb * 1024, nil
}

// GPUFractionToPackingMode derives the packing mode a ModelDeployment's
// gpuFraction asks for: empty states no preference (the scheduler picks the
// mode the tenancy class prefers), GPUFractionTimeSlice a time-sliced share,
// and a MIG profile a MIG slice. Anything else is an error. Whether the mode
// is permitted for the tenancy class is scheduler.ResolvePackingMode's call.
func GPUFractionToPackingMode(gpuFraction string) (scheduler.PackingMode, error) {
	switch {
	case gpuFraction == "":
		return "", nil
	case gpuFraction == GPUFractionTimeSlice:
		return scheduler.PackingModeTimeSlice, nil
	case migProfileVRAMPattern.MatchString(gpuFraction):
		if _, err := ParseGPUFractionVRAMMB(gpuFraction); err != nil {
			return "", err
		}
		return scheduler.PackingModeMIG, nil
	default:
		return "", fmt.Errorf("gpuFraction %q must be %q or a MIG profile matching \"<slices>g.<N>gb\"",
			gpuFraction, GPUFractionTimeSlice)
	}
}
