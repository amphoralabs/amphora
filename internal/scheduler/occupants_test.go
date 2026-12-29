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
	"strings"
	"testing"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
)

const oldModel, newModel = "a/old", "b/new"

// The sharing rules hold for a pod whose placement is already released, until
// it has left the node.
func TestStoppingPodKeepsTheSharingRules(t *testing.T) {
	const single, trusted, regulated = amphorav1beta1.TenancySingleTenant, amphorav1beta1.TenancyTrustedMultiTenant,
		amphorav1beta1.TenancyRegulatedMultiTenant
	for _, tc := range []struct {
		name          string
		stopping, new amphorav1beta1.TenancyClass
		group         string
		allowed       bool
	}{
		{"nothing beside a stopping SingleTenant", single, trusted, newModel, false},
		{"no SingleTenant beside a stopping pod", trusted, single, newModel, false},
		{"no regulated beside trusted", trusted, regulated, newModel, false},
		{"no trusted beside regulated", regulated, trusted, newModel, false},
		{"trusted beside trusted", trusted, trusted, newModel, true},
		{"a deployment beside its own old pod", single, single, oldModel, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewScheduler(nil)
			node := NodeSpec{ID: "n", TotalVRAMMB: 81920, MIGCapable: true,
				Occupants: map[string]amphorav1beta1.TenancyClass{oldModel: tc.stopping}}
			if err := s.SyncNode(node); err != nil {
				t.Fatal(err)
			}
			req := PlacementRequest{Model: tc.group, Group: tc.group, TenancyClass: tc.new, VRAMMB: 8192}
			_, err := s.Place(req)
			if (err == nil) != tc.allowed {
				t.Fatalf("Place: %v, want allowed=%v", err, tc.allowed)
			}
			if tc.allowed {
				return
			}
			if !strings.Contains(err.Error(), "still stopping") {
				t.Errorf("the reason does not say why: %v", err)
			}
			node.Occupants = nil // it has stopped
			if err := s.SyncNode(node); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Place(req); err != nil {
				t.Errorf("Place once the node is free: %v", err)
			}
		})
	}
}

// A pod that already runs is adopted after a manager restart even beside one
// that is stopping: evicting it would stop a healthy model.
func TestRestoreBesideAStoppingPod(t *testing.T) {
	s := NewScheduler(nil)
	if err := s.SyncNode(NodeSpec{ID: "n", TotalVRAMMB: 81920, Occupants: map[string]amphorav1beta1.TenancyClass{
		oldModel: amphorav1beta1.TenancySingleTenant}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Restore(PlacementRequest{Model: newModel, TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant,
		RequestedMode: PackingModeTimeSlice, VRAMMB: 8192}, "n"); err != nil {
		t.Fatalf("Restore: %v", err)
	}
}
