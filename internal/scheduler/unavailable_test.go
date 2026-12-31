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

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
)

// A node that does not answer or is cordoned gets nothing new, not even as a
// preferred node; what is placed there stays, and can be restored there.
func TestUnavailableNodeGetsNothingNew(t *testing.T) {
	const lost, other = "lost", "other"
	s := NewScheduler(nil)
	sync := func(spec NodeSpec) {
		t.Helper()
		if err := s.SyncNode(spec); err != nil {
			t.Fatal(err)
		}
	}
	req := func(model string) PlacementRequest {
		return PlacementRequest{Model: model, TenancyClass: amphorav1beta1.TenancyTrustedMultiTenant, VRAMMB: 1000,
			RequestedMode: PackingModeTimeSlice, PreferredNodes: []string{lost}}
	}
	sync(NodeSpec{ID: lost, TotalVRAMMB: 80000})
	if p, err := s.Place(req("before")); err != nil || p.NodeID != lost {
		t.Fatalf("Place = %+v, %v", p, err)
	}

	sync(NodeSpec{ID: lost, TotalVRAMMB: 80000, Unavailable: true})
	if _, err := s.Place(req("new")); !errors.Is(err, ErrNoCapacity) || !strings.Contains(err.Error(), "1 not ready or cordoned") {
		t.Fatalf("Place with only an unavailable node = %v, want ErrNoCapacity saying so", err)
	}
	if p, err := s.Place(req("before")); err != nil || p.NodeID != lost {
		t.Errorf("an existing placement must stay: %+v, %v", p, err)
	}
	if _, err := s.Restore(req("running"), lost); err != nil {
		t.Errorf("a pod that runs there must be restored there: %v", err)
	}
	sync(NodeSpec{ID: other, TotalVRAMMB: 80000})
	if p, err := s.Place(req("new")); err != nil || p.NodeID != other {
		t.Errorf("Place = %+v, %v; want the other node", p, err)
	}
}
