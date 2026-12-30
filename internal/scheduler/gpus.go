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

package scheduler

import (
	"fmt"
	"slices"
	"sort"
)

// A node with several GPUs. Kubernetes picks the GPU a pod gets and does not
// tell the scheduler which, so what is booked per GPU here is the scheduler's
// own packing: it refuses a model that no single GPU could hold, but does not
// say where the pod runs. That is why the sharing rules stay per node.
//
// MIG slices need none of this: each is on one GPU, and they are counted by name.

// gpuBooking is what a placement takes of a node's GPUs.
type gpuBooking struct {
	gpus    []int // which, by the scheduler's own numbering
	vramMB  int64 // on each of them, unless the pod has them to itself
	devices int64 // nvidia.com/gpu its pod asks for
}

func (n *nodeState) multiGPU() bool { return n.spec.GPUs > 1 }

// wholeGPUs reports whether a pod that asks for devices nvidia.com/gpu gets GPUs
// of its own on n.
func (n *nodeState) wholeGPUs(devices int64) bool { return devices > 0 && !n.spec.GPUsShared }

// usedPerGPU is the VRAM booked on each GPU.
func (n *nodeState) usedPerGPU() []int64 {
	used, size := make([]int64, n.spec.GPUs), n.spec.TotalVRAMMB/int64(n.spec.GPUs)
	for _, b := range n.onGPUs {
		for _, g := range b.gpus {
			switch {
			case g >= len(used): // the node had more GPUs when this was booked
			case n.wholeGPUs(b.devices):
				used[g] += size
			default:
				used[g] += b.vramMB
			}
		}
	}
	return used
}

// hasGPUsFor reports whether a node with several GPUs has a single one with
// room for req, or enough unused ones when req takes whole GPUs, and enough
// nvidia.com/gpu left. On a preferred node the pod takes over an idle one that
// already holds its devices.
func (n *nodeState) hasGPUsFor(req PlacementRequest) bool {
	if !n.multiGPU() || len(req.MIGSlices) > 0 {
		return true
	}
	if !slices.Contains(req.PreferredNodes, n.spec.ID) {
		free := n.spec.GPUDevices
		for _, b := range n.onGPUs {
			free -= b.devices
		}
		if free < req.GPUDevices {
			return false
		}
	}
	_, ok := n.chooseGPUs(req)
	return ok
}

// chooseGPUs picks the GPUs for req: the fullest one that has room, or unused
// ones when it takes whole GPUs. When none fits it returns the least used and
// false, for a pod that already runs and is only being recorded.
func (n *nodeState) chooseGPUs(req PlacementRequest) ([]int, bool) {
	used, size := n.usedPerGPU(), n.spec.TotalVRAMMB/int64(n.spec.GPUs)
	order := make([]int, len(used))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return used[order[a]] < used[order[b]] })
	if n.wholeGPUs(req.GPUDevices) {
		if req.GPUDevices > int64(len(order)) {
			return order, false
		}
		chosen := order[:req.GPUDevices]
		return chosen, used[chosen[len(chosen)-1]] == 0 && size >= req.VRAMMB
	}
	for i := len(order) - 1; i >= 0; i-- {
		if used[order[i]]+req.VRAMMB <= size {
			return order[i : i+1], true
		}
	}
	return order[:1], false
}

// bookGPUs records what req takes of the GPUs of a node with several.
func (n *nodeState) bookGPUs(req PlacementRequest) {
	if !n.multiGPU() || len(req.MIGSlices) > 0 {
		return
	}
	gpus, _ := n.chooseGPUs(req)
	n.onGPUs[req.Model] = gpuBooking{gpus: gpus, vramMB: req.VRAMMB, devices: req.GPUDevices}
}

// noGPUReason says why count nodes with several GPUs cannot take req.
func noGPUReason(count int, req PlacementRequest) string {
	if req.GPUDevices > 0 {
		return fmt.Sprintf("%d with several GPUs but without %d free nvidia.com/gpu that have %d MB each",
			count, req.GPUDevices, req.VRAMMB)
	}
	return fmt.Sprintf("%d with several GPUs but no single one with %d MB free", count, req.VRAMMB)
}
