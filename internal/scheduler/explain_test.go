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

	amphorav1alpha1 "github.com/ramin-fazli/amphora/api/v1alpha1"
)

// The no-capacity error is shown on the deployment's status, so it must say
// which rule each node failed, without naming other tenants' models.
func TestNoCapacityExplainsWhy(t *testing.T) {
	trusted := amphorav1alpha1.TenancyTrustedMultiTenant
	cases := []struct {
		name    string
		nodes   []NodeSpec
		before  []PlacementRequest
		req     PlacementRequest
		want    []string
		notWant []string
	}{
		{
			name: "no nodes",
			req:  PlacementRequest{Model: "m", TenancyClass: trusted, VRAMMB: 1_000},
			want: []string{"no GPU nodes are known"},
		},
		{
			name:  "wrong region",
			nodes: []NodeSpec{{ID: nodeBig, TotalVRAMMB: 80_000, MIGCapable: true, Region: regionEU}, {ID: nodeSmall, TotalVRAMMB: 80_000, MIGCapable: true}},
			req:   PlacementRequest{Model: "m", TenancyClass: trusted, VRAMMB: 1_000, AllowedRegions: []string{regionUS}},
			want:  []string{"(2 known)", "2 outside the allowed regions [us-east-1]", "node regions: eu-west-1, unlabelled"},
		},
		{
			name:  "no MIG",
			nodes: []NodeSpec{{ID: nodeBig, TotalVRAMMB: 80_000}},
			req:   PlacementRequest{Model: "m", TenancyClass: amphorav1alpha1.TenancyRegulatedMultiTenant, VRAMMB: 1_000, RequestedMode: PackingModeMIG, AllowedRegions: nil},
			want:  []string{"1 without MIG"},
		},
		{
			name:    "sharing rules",
			nodes:   []NodeSpec{{ID: nodeBig, TotalVRAMMB: 80_000, MIGCapable: true}},
			before:  []PlacementRequest{{Model: "tenant-b/secret-model", TenancyClass: amphorav1alpha1.TenancySingleTenant, VRAMMB: 1_000}},
			req:     PlacementRequest{Model: "m", TenancyClass: trusted, VRAMMB: 1_000},
			want:    []string{"1 where the sharing rules"},
			notWant: []string{"secret-model"},
		},
		{
			name:  "full",
			nodes: []NodeSpec{{ID: nodeBig, TotalVRAMMB: 8_000, MIGCapable: true}},
			req:   PlacementRequest{Model: "m", TenancyClass: trusted, VRAMMB: 10_000},
			want:  []string{"1 without 10000 MB of free GPU memory"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestScheduler(t)
			for _, n := range tc.nodes {
				mustRegisterNode(t, s, n)
			}
			for _, b := range tc.before {
				if _, err := s.Place(b); err != nil {
					t.Fatalf("Place(%s) = %v", b.Model, err)
				}
			}
			_, err := s.Place(tc.req)
			if !errors.Is(err, ErrNoCapacity) {
				t.Fatalf("Place() = %v, want ErrNoCapacity", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not contain %q", err, w)
				}
			}
			for _, w := range tc.notWant {
				if strings.Contains(err.Error(), w) {
					t.Errorf("error %q must not contain %q", err, w)
				}
			}
		})
	}
}
