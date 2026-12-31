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
	"errors"
	"fmt"
	"strings"
	"testing"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
)

// twoGPUs is a machine with two 24 GB GPUs that offers devices nvidia.com/gpu.
func twoGPUs(devices int64) NodeSpec {
	return NodeSpec{ID: "two", TotalVRAMMB: 48000, GPUs: 2, GPUDevices: devices, GPUsShared: devices > 2}
}

func trusted(model string, vramMB, devices int64) PlacementRequest {
	return PlacementRequest{Model: model, TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant,
		RequestedMode: PackingModeTimeSlice, VRAMMB: vramMB, GPUDevices: devices}
}

// placeAll places the requests in order and fails the test if one is refused.
func placeAll(t *testing.T, s *Scheduler, reqs ...PlacementRequest) {
	t.Helper()
	for _, req := range reqs {
		if _, err := s.Place(req); err != nil {
			t.Fatalf("%s: %v", req.Model, err)
		}
	}
}

func wantRefused(t *testing.T, s *Scheduler, req PlacementRequest, reason string) {
	t.Helper()
	if _, err := s.Place(req); !errors.Is(err, ErrNoCapacity) || !strings.Contains(err.Error(), reason) {
		t.Fatalf("%s: got %v, want a refusal with %q", req.Model, err, reason)
	}
}

func TestModelMustFitOnOneGPU(t *testing.T) {
	const noSingle = "1 with several GPUs but no single one with"
	s := schedulerWith(t, twoGPUs(0))
	wantRefused(t, s, trusted("larger-than-a-gpu", 30000, 0), noSingle)

	// 16 GB on each GPU leaves 16 GB in all, but only 8 GB on either.
	placeAll(t, s, trusted("a", 16000, 0), trusted("b", 16000, 0))
	wantRefused(t, s, trusted("c", 10000, 0), noSingle)
	placeAll(t, s, trusted("d", 8000, 0), trusted("e", 8000, 0))
	s.Release("a")
	placeAll(t, s, trusted("c", 10000, 0))
}

func TestOneGPUCountsAsBefore(t *testing.T) {
	for _, gpus := range []int{0, 1} {
		s := schedulerWith(t, NodeSpec{ID: "one", TotalVRAMMB: 48000, GPUs: gpus})
		// nvidia.com/gpu is left to Kubernetes there.
		placeAll(t, s, trusted("a", 30000, 1), trusted("b", 18000, 1))
	}
}

func TestWholeGPUs(t *testing.T) {
	s := schedulerWith(t, twoGPUs(2))
	wantRefused(t, s, trusted("three", 8192, 3), "without 3 free nvidia.com/gpu")
	placeAll(t, s, trusted("a", 8192, 1))
	// Kubernetes gave "a" a GPU of its own: one is left, and nothing fits beside "a".
	wantRefused(t, s, trusted("both", 8192, 2), "without 2 free nvidia.com/gpu")
	placeAll(t, s, trusted("b", 8192, 1))
	wantRefused(t, s, trusted("no-device", 8192, 0), "no single one with 8192 MB free")

	s.Release("a")
	s.Release("b")
	placeAll(t, s, trusted("both", 8192, 2))
	wantRefused(t, s, trusted("a", 8192, 1), "without 1 free nvidia.com/gpu")
}

func TestSharedGPUs(t *testing.T) {
	s := schedulerWith(t, twoGPUs(8)) // four shares of each GPU
	for i := range 3 {                // two of 10 GB on one GPU, one on the other
		placeAll(t, s, trusted(fmt.Sprintf("m%d", i), 10000, 1))
	}
	wantRefused(t, s, trusted("large", 16000, 1), "without 1 free nvidia.com/gpu that have 16000 MB each")
	placeAll(t, s, trusted("small", 4000, 5))
	wantRefused(t, s, trusted("no-share-left", 4000, 1), "without 1 free nvidia.com/gpu")
}

// An idle pool pod on a preferred node already holds the device the model gets.
func TestPreferredNodeHoldsTheDevice(t *testing.T) {
	s := schedulerWith(t, twoGPUs(0))
	req := trusted("a", 8192, 1)
	wantRefused(t, s, req, "without 1 free nvidia.com/gpu")
	req.PreferredNodes = []string{"two"}
	placeAll(t, s, req)
}

// The scheduler's own packing must never evict what already runs: Kubernetes may
// have put the pods on other GPUs, and the count can change under them.
func TestRestoreOnSeveralGPUsEvictsNothing(t *testing.T) {
	s := schedulerWith(t, twoGPUs(0)) // the device plugin is restarting: no devices
	for _, req := range []PlacementRequest{trusted("a", 14000, 1), trusted("b", 14000, 1), trusted("c", 14000, 1)} {
		if _, err := s.Restore(req, "two"); err != nil {
			t.Fatalf("%s: %v", req.Model, err)
		}
	}
	fewer := twoGPUs(0)
	fewer.GPUs = 1
	if err := s.SyncNode(fewer); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"a", "b", "c"} {
		if _, ok := s.Placement(m); !ok {
			t.Fatalf("%s lost its placement", m)
		}
	}
	more := twoGPUs(8)
	more.GPUs = 4
	if err := s.SyncNode(more); err != nil {
		t.Fatal(err)
	}
	placeAll(t, s, trusted("d", 5000, 1))
}

// Which GPU a pod got is not known, so tenants are kept apart per machine.
func TestSharingRulesStayPerNode(t *testing.T) {
	s := schedulerWith(t, twoGPUs(2))
	placeAll(t, s, PlacementRequest{Model: "alone", TenancyClass: amphorav1beta1.TenancySingleTenant, VRAMMB: 8192, GPUDevices: 1})
	wantRefused(t, s, trusted("other", 8192, 1), "sharing rules")
}

func TestMIGSlicesOnSeveralGPUsAreCountedByName(t *testing.T) {
	node := a100("two", 14)
	node.TotalVRAMMB, node.GPUs = 2*81920, 2
	s := schedulerWith(t, node)
	for i := range 14 {
		placeAll(t, s, sliceRequest(fmt.Sprintf("m%d", i)))
	}
	wantRefused(t, s, sliceRequest("one-too-many"), "without a free MIG slice")
}
