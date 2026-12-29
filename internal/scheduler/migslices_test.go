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

const (
	slice10GB = "nvidia.com/mig-1g.10gb"
	slice20GB = "nvidia.com/mig-1g.20gb"
)

// a100 is an 80 GB A100 split into 10 GB slices: memory for eight, seven slices.
func a100(id string, slices int64) NodeSpec {
	return NodeSpec{ID: id, TotalVRAMMB: 81920, MIGCapable: true, MIGSlices: map[string]int64{slice10GB: slices}}
}

func sliceRequest(model string) PlacementRequest {
	return PlacementRequest{Model: model, TenancyClass: amphorav1beta1.TenancyRegulatedMultiTenant, VRAMMB: 10240,
		MIGSlices: map[string]int64{slice10GB: 1}}
}

func schedulerWith(t *testing.T, nodes ...NodeSpec) *Scheduler {
	t.Helper()
	s := NewScheduler(nil)
	for _, n := range nodes {
		if err := s.RegisterNode(n); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestPlaceCountsMIGSlices(t *testing.T) {
	s := schedulerWith(t, a100("a", 7), a100("b", 7))
	perNode := map[string]int{}
	for i := range 14 {
		p, err := s.Place(sliceRequest(fmt.Sprintf("m%d", i)))
		if err != nil {
			t.Fatalf("model %d: %v", i, err)
		}
		perNode[p.NodeID]++
	}
	if perNode["a"] != 7 || perNode["b"] != 7 {
		t.Fatalf("placements per node = %v, want 7 on each", perNode)
	}
	_, err := s.Place(sliceRequest("one-too-many"))
	if !errors.Is(err, ErrNoCapacity) || !strings.Contains(err.Error(), "2 without a free MIG slice ("+slice10GB+")") {
		t.Fatalf("with every slice taken: %v", err)
	}
	s.Release("m0")
	if _, err := s.Place(sliceRequest("one-too-many")); err != nil {
		t.Fatalf("after a slice was released: %v", err)
	}
}

func TestPlaceNeedsTheRequestedSliceProfile(t *testing.T) {
	other := a100("other", 0)
	other.MIGSlices = map[string]int64{slice20GB: 4}
	none := a100("none", 0)
	none.MIGSlices = nil
	s := schedulerWith(t, other, none)
	if _, err := s.Place(sliceRequest("m")); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("no node offers the slice: err = %v, want ErrNoCapacity", err)
	}
	// A pod that asks Kubernetes for no slice is placed by memory only.
	req := sliceRequest("m")
	req.MIGSlices = nil
	if _, err := s.Place(req); err != nil {
		t.Fatalf("without a slice request: %v", err)
	}
}

func TestPlaceTakesOverAPoolPodsSlice(t *testing.T) {
	s := schedulerWith(t, a100("a", 0)) // the only slice left is the idle pool pod's
	req := sliceRequest("m")
	req.PreferredNodes = []string{"a"}
	if _, err := s.Place(req); err != nil {
		t.Fatalf("the idle pool pod already holds the slice: %v", err)
	}
}

func TestRestoreBooksSlicesWithoutCheckingThem(t *testing.T) {
	s := schedulerWith(t, a100("a", 0)) // the device plugin is restarting
	if _, err := s.Restore(sliceRequest("running"), "a"); err != nil {
		t.Fatalf("a running pod must not be evicted: %v", err)
	}
	if err := s.SyncNode(a100("a", 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Place(sliceRequest("new")); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("the restored pod holds the only slice: err = %v, want ErrNoCapacity", err)
	}
}
