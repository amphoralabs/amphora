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
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
)

const (
	testNodeID = "gpu-0"
	regionUS   = "us-east-1"
	nodeBig    = "big"
	nodeSmall  = "small"
	regionEU   = "eu-west-1"
)

func newTestScheduler(t *testing.T) *Scheduler {
	t.Helper()
	return NewScheduler(nil)
}

func mustRegisterNode(t *testing.T, s *Scheduler, spec NodeSpec) {
	t.Helper()
	if err := s.RegisterNode(spec); err != nil {
		t.Fatalf("RegisterNode(%+v) = %v, want nil", spec, err)
	}
}

func TestPlaceSingleTenantDedicatesFullNode(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: testNodeID, TotalVRAMMB: 80_000, MIGCapable: true})

	p, err := s.Place(PlacementRequest{Model: "m1", TenancyClass: amphorav1beta1.TenancySingleTenant, VRAMMB: 10_000})
	if err != nil {
		t.Fatalf("Place() = %v, want nil", err)
	}
	if p.Mode != PackingModeDedicated {
		t.Errorf("Mode = %v, want %v", p.Mode, PackingModeDedicated)
	}

	// A second model, even a tiny one, must not co-locate on a node holding
	// a SingleTenant placement.
	_, err = s.Place(PlacementRequest{Model: "m2", TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant, VRAMMB: 1_000})
	if !errors.Is(err, ErrNoCapacity) {
		t.Errorf("Place(m2) = %v, want ErrNoCapacity", err)
	}
}

func TestPlaceSingleTenantRejectsNodeAlreadyOccupied(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: testNodeID, TotalVRAMMB: 80_000, MIGCapable: true})

	if _, err := s.Place(PlacementRequest{Model: "m1", TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant, VRAMMB: 1_000}); err != nil {
		t.Fatalf("Place(m1) = %v, want nil", err)
	}

	_, err := s.Place(PlacementRequest{Model: "m2", TenancyClass: amphorav1beta1.TenancySingleTenant, VRAMMB: 1_000})
	if !errors.Is(err, ErrNoCapacity) {
		t.Errorf("Place(m2) = %v, want ErrNoCapacity", err)
	}
}

func TestPlaceRegulatedMultiTenantRequiresMIG(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: testNodeID, TotalVRAMMB: 80_000, MIGCapable: true})

	p, err := s.Place(PlacementRequest{Model: "m1", TenancyClass: amphorav1beta1.TenancyRegulatedMultiTenant, VRAMMB: 10_000})
	if err != nil {
		t.Fatalf("Place() = %v, want nil", err)
	}
	if p.Mode != PackingModeMIG {
		t.Errorf("Mode = %v, want %v", p.Mode, PackingModeMIG)
	}
}

func TestPlaceRegulatedMultiTenantRejectsTimeSlice(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: testNodeID, TotalVRAMMB: 80_000, MIGCapable: true})

	_, err := s.Place(PlacementRequest{
		Model:         "m1",
		TenancyClass:  amphorav1beta1.TenancyRegulatedMultiTenant,
		VRAMMB:        10_000,
		RequestedMode: PackingModeTimeSlice,
	})
	if !errors.Is(err, ErrTenancyViolation) {
		t.Fatalf("Place() = %v, want ErrTenancyViolation", err)
	}

	if got := testCounterValue(t, s.violationsBlocked, string(amphorav1beta1.TenancyRegulatedMultiTenant)); got != 1 {
		t.Errorf("violationsBlocked = %v, want 1", got)
	}
}

func TestPlaceRegulatedMultiTenantRejectsNonMIGCapableNode(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: testNodeID, TotalVRAMMB: 80_000, MIGCapable: false})

	_, err := s.Place(PlacementRequest{Model: "m1", TenancyClass: amphorav1beta1.TenancyRegulatedMultiTenant, VRAMMB: 10_000})
	if !errors.Is(err, ErrNoCapacity) {
		t.Errorf("Place() = %v, want ErrNoCapacity", err)
	}
}

func TestPlaceTrustedMultiTenantCanShareViaTimeSlice(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: testNodeID, TotalVRAMMB: 80_000, MIGCapable: false})

	p, err := s.Place(PlacementRequest{
		Model:         "m1",
		TenancyClass:  amphorav1beta1.TenancyTrustedMultiTenant,
		VRAMMB:        10_000,
		RequestedMode: PackingModeTimeSlice,
	})
	if err != nil {
		t.Fatalf("Place() = %v, want nil", err)
	}
	if p.Mode != PackingModeTimeSlice {
		t.Errorf("Mode = %v, want %v", p.Mode, PackingModeTimeSlice)
	}

	p2, err := s.Place(PlacementRequest{
		Model:         "m2",
		TenancyClass:  amphorav1beta1.TenancyTrustedMultiTenant,
		VRAMMB:        10_000,
		RequestedMode: PackingModeTimeSlice,
	})
	if err != nil {
		t.Fatalf("Place(m2) = %v, want nil", err)
	}
	if p2.NodeID != p.NodeID {
		t.Errorf("m2 placed on %s, want co-located on %s", p2.NodeID, p.NodeID)
	}
}

func TestPlaceRejectsMixingRegulatedAndTrustedOnSameNode(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: testNodeID, TotalVRAMMB: 80_000, MIGCapable: true})

	if _, err := s.Place(PlacementRequest{Model: "m1", TenancyClass: amphorav1beta1.TenancyRegulatedMultiTenant, VRAMMB: 10_000}); err != nil {
		t.Fatalf("Place(m1) = %v, want nil", err)
	}

	_, err := s.Place(PlacementRequest{Model: "m2", TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant, VRAMMB: 10_000, RequestedMode: PackingModeMIG})
	if !errors.Is(err, ErrNoCapacity) {
		t.Errorf("Place(m2) = %v, want ErrNoCapacity", err)
	}
}

func TestPlaceEnforcesMaxColocatedModels(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: testNodeID, TotalVRAMMB: 80_000, MIGCapable: true})

	req := func(model string) PlacementRequest {
		return PlacementRequest{
			Model:              model,
			TenancyClass:       amphorav1beta1.TenancyTrustedMultiTenant,
			VRAMMB:             1_000,
			MaxColocatedModels: 1,
		}
	}
	if _, err := s.Place(req("m1")); err != nil {
		t.Fatalf("Place(m1) = %v, want nil", err)
	}
	_, err := s.Place(req("m2"))
	if !errors.Is(err, ErrNoCapacity) {
		t.Errorf("Place(m2) = %v, want ErrNoCapacity (MaxColocatedModels=1)", err)
	}
}

func TestPlaceEnforcesVRAMCapacity(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: testNodeID, TotalVRAMMB: 10_000, MIGCapable: true})

	if _, err := s.Place(PlacementRequest{Model: "m1", TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant, VRAMMB: 9_000}); err != nil {
		t.Fatalf("Place(m1) = %v, want nil", err)
	}
	_, err := s.Place(PlacementRequest{Model: "m2", TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant, VRAMMB: 2_000})
	if !errors.Is(err, ErrNoCapacity) {
		t.Errorf("Place(m2) = %v, want ErrNoCapacity", err)
	}
}

// Node and model names shared by the best-fit and preference tests.
const (
	roomyNode  = "roomy"
	tightNode  = "tight"
	takenNode  = "taken"
	otherModel = "other"
)

func TestPlaceBestFitPacksDenserNodeFirst(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: roomyNode, TotalVRAMMB: 80_000, MIGCapable: true})
	mustRegisterNode(t, s, NodeSpec{ID: tightNode, TotalVRAMMB: 12_000, MIGCapable: true})

	p, err := s.Place(PlacementRequest{Model: "m1", TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant, VRAMMB: 10_000, RequestedMode: PackingModeMIG})
	if err != nil {
		t.Fatalf("Place() = %v, want nil", err)
	}
	if p.NodeID != tightNode {
		t.Errorf("NodeID = %q, want %q (best-fit should prefer the node with least remaining free VRAM that still fits)", p.NodeID, tightNode)
	}
}

func TestPlacePrefersPreferredNodes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		preferred []string
		regions   []string
		want      string
	}{
		{name: "no preference: best fit", want: tightNode},
		{name: "preferred node beats a tighter fit", preferred: []string{roomyNode}, want: roomyNode},
		{name: "best fit among preferred nodes", preferred: []string{roomyNode, tightNode}, want: tightNode},
		{name: "unknown preferred node is ignored", preferred: []string{"gone"}, want: tightNode},
		{name: "preferred node outside the allowed regions is not chosen", preferred: []string{roomyNode},
			regions: []string{"eu"}, want: tightNode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestScheduler(t)
			mustRegisterNode(t, s, NodeSpec{ID: roomyNode, TotalVRAMMB: 80_000, MIGCapable: true, Region: "us"})
			mustRegisterNode(t, s, NodeSpec{ID: tightNode, TotalVRAMMB: 12_000, MIGCapable: true, Region: "eu"})

			p, err := s.Place(PlacementRequest{Model: "m1", TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant,
				VRAMMB: 10_000, RequestedMode: PackingModeMIG, PreferredNodes: tc.preferred, AllowedRegions: tc.regions})
			if err != nil {
				t.Fatalf("Place() = %v, want nil", err)
			}
			if p.NodeID != tc.want {
				t.Errorf("NodeID = %q, want %q", p.NodeID, tc.want)
			}
		})
	}
}

func TestPlacePreferredNodeStillFollowsTenancy(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: takenNode, TotalVRAMMB: 80_000, MIGCapable: true})
	mustRegisterNode(t, s, NodeSpec{ID: "free", TotalVRAMMB: 80_000, MIGCapable: true})
	if _, err := s.Place(PlacementRequest{Model: otherModel, TenancyClass: amphorav1beta1.TenancySingleTenant,
		VRAMMB: 10_000, PreferredNodes: []string{takenNode}}); err != nil {
		t.Fatalf("Place(other) = %v, want nil", err)
	}
	p, err := s.Place(PlacementRequest{Model: "m1", TenancyClass: amphorav1beta1.TenancySingleTenant,
		VRAMMB: 10_000, PreferredNodes: []string{takenNode}})
	if err != nil {
		t.Fatalf("Place(m1) = %v, want nil", err)
	}
	if p.NodeID != "free" {
		t.Errorf("NodeID = %q, want %q: a SingleTenant model must not join another one's node because it is preferred", p.NodeID, "free")
	}
}

func TestPlaceIsIdempotentForSameTenancyClass(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: testNodeID, TotalVRAMMB: 80_000, MIGCapable: true})

	req := PlacementRequest{Model: "m1", TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant, VRAMMB: 10_000}
	p1, err := s.Place(req)
	if err != nil {
		t.Fatalf("Place() = %v, want nil", err)
	}
	p2, err := s.Place(req)
	if err != nil {
		t.Fatalf("Place() (repeat) = %v, want nil", err)
	}
	if p1 != p2 {
		t.Errorf("repeat Place() = %+v, want unchanged %+v", p2, p1)
	}
}

func TestPlaceRejectsDifferentTenancyClassForAlreadyPlacedModel(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: testNodeID, TotalVRAMMB: 80_000, MIGCapable: true})

	if _, err := s.Place(PlacementRequest{Model: "m1", TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant, VRAMMB: 10_000}); err != nil {
		t.Fatalf("Place() = %v, want nil", err)
	}
	_, err := s.Place(PlacementRequest{Model: "m1", TenancyClass: amphorav1beta1.TenancyRegulatedMultiTenant, VRAMMB: 10_000})
	if !errors.Is(err, ErrAlreadyPlaced) {
		t.Errorf("Place() = %v, want ErrAlreadyPlaced", err)
	}
}

func TestReleaseFreesCapacity(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: testNodeID, TotalVRAMMB: 10_000, MIGCapable: true})

	if _, err := s.Place(PlacementRequest{Model: "m1", TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant, VRAMMB: 9_000}); err != nil {
		t.Fatalf("Place(m1) = %v, want nil", err)
	}
	s.Release("m1")

	if _, ok := s.Placement("m1"); ok {
		t.Errorf("Placement(m1) found after Release, want not found")
	}
	if _, err := s.Place(PlacementRequest{Model: "m2", TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant, VRAMMB: 9_000}); err != nil {
		t.Errorf("Place(m2) after Release = %v, want nil", err)
	}
}

func TestSyncNodeRegistersUnknownNode(t *testing.T) {
	s := newTestScheduler(t)

	if err := s.SyncNode(NodeSpec{ID: testNodeID, TotalVRAMMB: 40_000, MIGCapable: true}); err != nil {
		t.Fatalf("SyncNode() = %v, want nil", err)
	}
	if _, err := s.Place(PlacementRequest{Model: "m1", TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant, VRAMMB: 10_000}); err != nil {
		t.Errorf("Place() after SyncNode = %v, want nil", err)
	}
}

func TestSyncNodeUpdatesCapacityWithoutEvictingPlacements(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: testNodeID, TotalVRAMMB: 40_000, MIGCapable: false})

	if _, err := s.Place(PlacementRequest{Model: "m1", TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant, VRAMMB: 10_000, RequestedMode: PackingModeTimeSlice}); err != nil {
		t.Fatalf("Place() = %v, want nil", err)
	}

	if err := s.SyncNode(NodeSpec{ID: testNodeID, TotalVRAMMB: 80_000, MIGCapable: true}); err != nil {
		t.Fatalf("SyncNode() (update) = %v, want nil", err)
	}

	if _, ok := s.Placement("m1"); !ok {
		t.Fatalf("Placement(m1) not found after SyncNode update, want preserved")
	}
	if _, err := s.Place(PlacementRequest{Model: "m2", TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant, VRAMMB: 10_000, RequestedMode: PackingModeMIG}); err != nil {
		t.Errorf("Place(m2) after capacity/MIG update = %v, want nil (node is now MIG-capable with room)", err)
	}
}

func TestSyncNodeRejectsInvalidSpec(t *testing.T) {
	s := newTestScheduler(t)
	if err := s.SyncNode(NodeSpec{ID: "", TotalVRAMMB: 1_000}); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("SyncNode() = %v, want ErrInvalidRequest", err)
	}
}

func TestResolvePackingModeMatchesResolveModeRules(t *testing.T) {
	cases := []struct {
		name     string
		class    amphorav1beta1.TenancyClass
		mode     PackingMode
		wantMode PackingMode
		wantErr  error
	}{
		{"single tenant any mode dedicates", amphorav1beta1.TenancySingleTenant, PackingModeTimeSlice, PackingModeDedicated, nil},
		{"regulated requires mig", amphorav1beta1.TenancyRegulatedMultiTenant, PackingModeMIG, PackingModeMIG, nil},
		{"regulated rejects time-slice", amphorav1beta1.TenancyRegulatedMultiTenant, PackingModeTimeSlice, "", ErrTenancyViolation},
		{"regulated rejects dedicated", amphorav1beta1.TenancyRegulatedMultiTenant, PackingModeDedicated, "", ErrTenancyViolation},
		{"regulated unspecified resolves to mig", amphorav1beta1.TenancyRegulatedMultiTenant, "", PackingModeMIG, nil},
		{"trusted allows mig", amphorav1beta1.TenancyTrustedMultiTenant, PackingModeMIG, PackingModeMIG, nil},
		{"trusted rejects dedicated", amphorav1beta1.TenancyTrustedMultiTenant, PackingModeDedicated, "", ErrTenancyViolation},
		{"trusted unspecified defaults to mig", amphorav1beta1.TenancyTrustedMultiTenant, "", PackingModeMIG, nil},
		{"unknown tenancy class", amphorav1beta1.TenancyClass("bogus"), "", "", ErrInvalidRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotMode, err := ResolvePackingMode(tc.class, tc.mode)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("ResolvePackingMode(%s, %s) = %v, want nil", tc.class, tc.mode, err)
				}
				if gotMode != tc.wantMode {
					t.Fatalf("ResolvePackingMode(%s, %s) mode = %s, want %s", tc.class, tc.mode, gotMode, tc.wantMode)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ResolvePackingMode(%s, %s) = %v, want error wrapping %v", tc.class, tc.mode, err, tc.wantErr)
			}
		})
	}
}

func TestPlaceRejectsInvalidRequest(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: testNodeID, TotalVRAMMB: 80_000, MIGCapable: true})

	cases := []PlacementRequest{
		{Model: "", TenancyClass: amphorav1beta1.TenancySingleTenant, VRAMMB: 1_000},
		{Model: "m1", TenancyClass: amphorav1beta1.TenancySingleTenant, VRAMMB: 0},
		{Model: "m1", TenancyClass: "NotARealClass", VRAMMB: 1_000},
		{Model: "m1", TenancyClass: amphorav1beta1.TenancySingleTenant, VRAMMB: 1_000, RequestedMode: "NotAMode"},
	}
	for _, req := range cases {
		if _, err := s.Place(req); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("Place(%+v) = %v, want ErrInvalidRequest", req, err)
		}
	}
}

func TestRegisterNodeRejectsDuplicateID(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: testNodeID, TotalVRAMMB: 80_000})

	err := s.RegisterNode(NodeSpec{ID: testNodeID, TotalVRAMMB: 40_000})
	if !errors.Is(err, ErrNodeExists) {
		t.Errorf("RegisterNode() = %v, want ErrNodeExists", err)
	}
}

func TestRemoveNodeNotFound(t *testing.T) {
	s := newTestScheduler(t)
	if err := s.RemoveNode("missing"); !errors.Is(err, ErrNodeNotFound) {
		t.Errorf("RemoveNode() = %v, want ErrNodeNotFound", err)
	}
}

// TestRemoveNodeForgetsItsPlacements: after a node leaves, its models have no
// placement, its ID is no longer listed, and the same model can be placed
// on another node from scratch (no leftover tenancy class or group).
func TestRemoveNodeForgetsItsPlacements(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: "gone", TotalVRAMMB: 80_000})
	req := PlacementRequest{Model: "ns/m", Group: "ns/m", TenancyClass: amphorav1beta1.TenancySingleTenant, VRAMMB: 8192}
	if _, err := s.Place(req); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveNode("gone"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Placement("ns/m"); ok {
		t.Error("the model still has a placement on the removed node")
	}
	if ids := s.NodeIDs(); len(ids) != 0 {
		t.Errorf("NodeIDs() = %v, want none", ids)
	}
	if _, ok := s.group["ns/m"]; ok {
		t.Error("the removed node's model is still in the group map")
	}

	mustRegisterNode(t, s, NodeSpec{ID: "other", TotalVRAMMB: 80_000})
	p, err := s.Place(req)
	if err != nil || p.NodeID != "other" {
		t.Errorf("Place() = %+v, %v; want a placement on the remaining node", p, err)
	}
}

// testCounterValue reads the current value of a CounterVec's child metric
// without needing a full Prometheus registry/gatherer round-trip.
func testCounterValue(t *testing.T, cv *prometheus.CounterVec, label string) float64 {
	t.Helper()
	m := &dto.Metric{}
	if err := cv.WithLabelValues(label).Write(m); err != nil {
		t.Fatalf("Write() = %v", err)
	}
	return m.GetCounter().GetValue()
}

func TestPlaceRespectsAllowedRegions(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: "us", TotalVRAMMB: 80_000, Region: regionUS})
	mustRegisterNode(t, s, NodeSpec{ID: "eu", TotalVRAMMB: 80_000, Region: regionEU})
	mustRegisterNode(t, s, NodeSpec{ID: "unlabeled", TotalVRAMMB: 80_000})

	req := func(model string, regions ...string) PlacementRequest {
		return PlacementRequest{Model: model, TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant,
			VRAMMB: 10_000, RequestedMode: PackingModeTimeSlice, AllowedRegions: regions}
	}

	p, err := s.Place(req("a", regionEU))
	if err != nil || p.NodeID != "eu" {
		t.Fatalf("Place in eu-west-1 = %+v, %v; want node eu", p, err)
	}
	p, err = s.Place(req("b", regionUS, regionEU))
	if err != nil || (p.NodeID != "us" && p.NodeID != "eu") {
		t.Fatalf("Place in either region = %+v, %v; want us or eu, never the unlabeled node", p, err)
	}
	if _, err = s.Place(req("c", "ap-south-1")); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("Place in a region with no node = %v, want ErrNoCapacity", err)
	}
	if !strings.Contains(err.Error(), "ap-south-1") {
		t.Errorf("error should name the requested regions for the operator: %v", err)
	}
}

func TestPlaceNeverUsesUnlabeledNodeForRegionConstrainedRequest(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: "unlabeled", TotalVRAMMB: 80_000})
	_, err := s.Place(PlacementRequest{Model: "a", TenancyClass: amphorav1beta1.TenancySingleTenant,
		VRAMMB: 10_000, AllowedRegions: []string{regionEU}})
	if !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("Place on an unlabeled node = %v, want ErrNoCapacity (fail closed)", err)
	}
	// With no constraint the same node is fine.
	if _, err := s.Place(PlacementRequest{Model: "b", TenancyClass: amphorav1beta1.TenancySingleTenant, VRAMMB: 10_000}); err != nil {
		t.Fatalf("unconstrained Place on an unlabeled node = %v, want nil", err)
	}
}

func TestPlaceDetectsExistingPlacementOutsideAllowedRegions(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: "us", TotalVRAMMB: 80_000, Region: regionUS})
	req := PlacementRequest{Model: "a", TenancyClass: amphorav1beta1.TenancySingleTenant, VRAMMB: 10_000, AllowedRegions: []string{regionUS}}
	if _, err := s.Place(req); err != nil {
		t.Fatal(err)
	}
	// Idempotent while still compliant.
	if _, err := s.Place(req); err != nil {
		t.Fatalf("re-Place while compliant = %v", err)
	}

	req.AllowedRegions = []string{regionEU} // spec changed after placement
	if _, err := s.Place(req); !errors.Is(err, ErrResidencyViolation) {
		t.Fatalf("Place after allowedRegions changed = %v, want ErrResidencyViolation", err)
	}

	// After the caller releases (evicts), re-placement honors the new constraint.
	s.Release("a")
	if _, err := s.Place(req); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("re-Place with no eu node = %v, want ErrNoCapacity", err)
	}
	mustRegisterNode(t, s, NodeSpec{ID: "eu", TotalVRAMMB: 80_000, Region: regionEU})
	if p, err := s.Place(req); err != nil || p.NodeID != "eu" {
		t.Fatalf("re-Place after an eu node appears = %+v, %v", p, err)
	}
}

func TestRelabeledNodeTriggersViolationOnNextPlace(t *testing.T) {
	s := newTestScheduler(t)
	if err := s.SyncNode(NodeSpec{ID: "n", TotalVRAMMB: 80_000, Region: regionEU}); err != nil {
		t.Fatal(err)
	}
	req := PlacementRequest{Model: "a", TenancyClass: amphorav1beta1.TenancySingleTenant, VRAMMB: 10_000, AllowedRegions: []string{regionEU}}
	if _, err := s.Place(req); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncNode(NodeSpec{ID: "n", TotalVRAMMB: 80_000, Region: regionUS}); err != nil { // relabeled
		t.Fatal(err)
	}
	if _, err := s.Place(req); !errors.Is(err, ErrResidencyViolation) {
		t.Fatalf("Place after the node moved regions = %v, want ErrResidencyViolation", err)
	}
}

func TestRestoreRecordsPlacementAtObservedNode(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: nodeBig, TotalVRAMMB: 80_000})
	mustRegisterNode(t, s, NodeSpec{ID: nodeSmall, TotalVRAMMB: 40_000}) // best-fit would prefer this one
	req := PlacementRequest{Model: "a", TenancyClass: amphorav1beta1.TenancySingleTenant, VRAMMB: 10_000}

	p, err := s.Restore(req, nodeBig)
	if err != nil || p.NodeID != nodeBig {
		t.Fatalf("Restore = %+v, %v; want recorded on big", p, err)
	}
	if got, _ := s.Placement("a"); got.NodeID != nodeBig {
		t.Fatalf("Placement = %+v, want node big", got)
	}
	// Idempotent at the same node; a different observed node is a conflict.
	if _, err := s.Restore(req, nodeBig); err != nil {
		t.Fatalf("repeat Restore = %v, want nil", err)
	}
	if _, err := s.Restore(req, nodeSmall); !errors.Is(err, ErrRestoreConflict) {
		t.Fatalf("Restore at a different node = %v, want ErrRestoreConflict", err)
	}
	// And Place keeps honoring the restored placement.
	if p, err := s.Place(req); err != nil || p.NodeID != nodeBig {
		t.Fatalf("Place after Restore = %+v, %v; want big", p, err)
	}
}

func TestRestoredPlacementBlocksSharingASingleTenantNode(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: "a", TotalVRAMMB: 80_000})
	mustRegisterNode(t, s, NodeSpec{ID: "b", TotalVRAMMB: 80_000})
	if _, err := s.Restore(PlacementRequest{Model: "first", TenancyClass: amphorav1beta1.TenancySingleTenant, VRAMMB: 10_000}, "a"); err != nil {
		t.Fatal(err)
	}
	p, err := s.Place(PlacementRequest{Model: "second", TenancyClass: amphorav1beta1.TenancySingleTenant, VRAMMB: 10_000})
	if err != nil || p.NodeID != "b" {
		t.Fatalf("second SingleTenant = %+v, %v; want node b, never the restored node a", p, err)
	}
}

func TestRestoreRejectsPlacementsThatNoLongerSatisfyTheRules(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: "n", TotalVRAMMB: 20_000, Region: regionEU})
	single := func(model string, regions ...string) PlacementRequest {
		return PlacementRequest{Model: model, TenancyClass: amphorav1beta1.TenancySingleTenant, VRAMMB: 10_000, AllowedRegions: regions}
	}

	if _, err := s.Restore(single("a"), "missing"); !errors.Is(err, ErrNodeNotFound) {
		t.Errorf("unknown node = %v, want ErrNodeNotFound", err)
	}
	if _, err := s.Restore(single("b", regionUS), "n"); !errors.Is(err, ErrResidencyViolation) {
		t.Errorf("node outside allowed regions = %v, want ErrResidencyViolation", err)
	}
	if _, err := s.Restore(PlacementRequest{Model: "c", TenancyClass: amphorav1beta1.TenancySingleTenant, VRAMMB: 30_000}, "n"); !errors.Is(err, ErrRestoreConflict) {
		t.Errorf("more VRAM than the node has = %v, want ErrRestoreConflict", err)
	}
	if _, err := s.Restore(PlacementRequest{Model: "d", TenancyClass: amphorav1beta1.TenancyRegulatedMultiTenant, VRAMMB: 5_000}, "n"); !errors.Is(err, ErrRestoreConflict) {
		t.Errorf("MIG-requiring class on a non-MIG node = %v, want ErrRestoreConflict", err)
	}
	// Two SingleTenant claims on one node: the second cannot be restored.
	if _, err := s.Restore(single("e"), "n"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Restore(single("f"), "n"); !errors.Is(err, ErrRestoreConflict) {
		t.Errorf("second SingleTenant on an occupied node = %v, want ErrRestoreConflict", err)
	}
	if _, err := s.Restore(PlacementRequest{Model: "", VRAMMB: 1}, "n"); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("invalid request = %v, want ErrInvalidRequest", err)
	}
}

// TestGroupPlacementsDoNotExcludeEachOther: a deployment's release candidate
// may sit beside its serving pod on a SingleTenant node, but no other
// deployment may join them, and both still need room.
func TestGroupPlacementsDoNotExcludeEachOther(t *testing.T) {
	s := newTestScheduler(t)
	mustRegisterNode(t, s, NodeSpec{ID: testNodeID, TotalVRAMMB: 40_000})
	serving := PlacementRequest{Model: "ns/a", Group: "ns/a", TenancyClass: amphorav1beta1.TenancySingleTenant,
		VRAMMB: 16_000, MaxColocatedModels: 1}
	if _, err := s.Place(serving); err != nil {
		t.Fatal(err)
	}
	candidate := serving
	candidate.Model = "ns/a#next"
	if p, err := s.Place(candidate); err != nil || p.NodeID != testNodeID {
		t.Fatalf("candidate beside its own serving pod: %+v, %v", p, err)
	}
	other := PlacementRequest{Model: "ns/b", TenancyClass: amphorav1beta1.TenancySingleTenant, VRAMMB: 1_000}
	if _, err := s.Place(other); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("another deployment joined a SingleTenant node: err=%v", err)
	}
	s.Release(candidate.Model)
	big := candidate
	big.VRAMMB = 30_000
	if _, err := s.Place(big); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("a candidate that does not fit beside its serving pod was placed: err=%v", err)
	}
}
