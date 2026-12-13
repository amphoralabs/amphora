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
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	amphorav1alpha1 "github.com/ramin-fazli/amphora/api/v1alpha1"
	"github.com/ramin-fazli/amphora/internal/scheduler"
)

const testMIGProfile = "1g.10gb"

func TestGPUFractionToPackingMode(t *testing.T) {
	tests := []struct {
		fraction string
		want     scheduler.PackingMode
		wantErr  bool
	}{
		{"", "", false},
		{GPUFractionTimeSlice, scheduler.PackingModeTimeSlice, false},
		{testMIGProfile, scheduler.PackingModeMIG, false},
		{"3g.40gb", scheduler.PackingModeMIG, false},
		{"1g.24gb-me", scheduler.PackingModeMIG, false},
		{"1g.24gb+gfx", scheduler.PackingModeMIG, false},
		{"1g.24gb+me.all", scheduler.PackingModeMIG, false},
		{"1g.24gb-", "", true},
		{"1g.24gb-me2", "", true},
		{"1g.24gb me", "", true},
		{"TimeSlice", "", true},
		{"whole", "", true},
		{"half", "", true},
	}
	for _, tc := range tests {
		got, err := GPUFractionToPackingMode(tc.fraction)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("GPUFractionToPackingMode(%q) = %q, %v; want %q, error %v", tc.fraction, got, err, tc.want, tc.wantErr)
		}
	}
}

// The placement request carries the mode gpuFraction asks for; the scheduler
// then enforces the §4 matrix on it.
func TestPlacementRequestForCarriesTheRequestedMode(t *testing.T) {
	tests := []struct {
		name     string
		class    amphorav1alpha1.TenancyClass
		fraction string
		wantMode scheduler.PackingMode
		wantVRAM int64
	}{
		{"no preference", amphorav1alpha1.TenancyTrustedMultiTenant, "", "", defaultVRAMMB},
		{"time-sliced share", amphorav1alpha1.TenancyTrustedMultiTenant, GPUFractionTimeSlice, scheduler.PackingModeTimeSlice, defaultVRAMMB},
		{"MIG slice", amphorav1alpha1.TenancyRegulatedMultiTenant, testMIGProfile, scheduler.PackingModeMIG, 10 * 1024},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, err := placementRequestFor(&amphorav1alpha1.ModelDeployment{
				ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "ns"},
				Spec:       amphorav1alpha1.ModelDeploymentSpec{TenancyClass: tc.class, GPUFraction: tc.fraction},
			})
			if err != nil {
				t.Fatal(err)
			}
			if req.RequestedMode != tc.wantMode || req.VRAMMB != tc.wantVRAM {
				t.Errorf("mode %q, VRAM %d; want %q, %d", req.RequestedMode, req.VRAMMB, tc.wantMode, tc.wantVRAM)
			}
		})
	}
	if _, err := placementRequestFor(&amphorav1alpha1.ModelDeployment{
		Spec: amphorav1alpha1.ModelDeploymentSpec{TenancyClass: amphorav1alpha1.TenancyTrustedMultiTenant, GPUFraction: "half"},
	}); err == nil {
		t.Error("a malformed gpuFraction was accepted")
	}

	// RegulatedMultiTenant asking for time-slicing fails closed at placement
	// too, not only at admission.
	req, err := placementRequestFor(&amphorav1alpha1.ModelDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "ns"},
		Spec:       amphorav1alpha1.ModelDeploymentSpec{TenancyClass: amphorav1alpha1.TenancyRegulatedMultiTenant, GPUFraction: GPUFractionTimeSlice},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := scheduler.NewScheduler(nil)
	if err := s.RegisterNode(scheduler.NodeSpec{ID: "n1", TotalVRAMMB: 80_000, MIGCapable: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Place(req); err == nil {
		t.Error("the scheduler placed RegulatedMultiTenant + timeslice")
	}
}

// NVIDIA names some slices with a media-engine or graphics suffix (only those
// exist on an RTX PRO 6000); they count as MIG slices of the stated size, for
// deployments and pools alike.
func TestMIGProfileSuffixes(t *testing.T) {
	tests := []struct {
		profile string
		vramMB  int64
	}{
		{testMIGProfile, 10 * 1024},
		{"1g.5gb", 5 * 1024},
		{"1g.24gb-me", 24 * 1024},
		{"1g.24gb+me", 24 * 1024},
		{"1g.24gb+gfx", 24 * 1024},
		{"1g.24gb+me.all", 24 * 1024},
		{"2g.48gb", 48 * 1024},
	}
	for _, tc := range tests {
		got, err := ParseGPUFractionVRAMMB(tc.profile)
		if err != nil || got != tc.vramMB {
			t.Errorf("ParseGPUFractionVRAMMB(%q) = %d, %v; want %d", tc.profile, got, err, tc.vramMB)
		}
		mode, err := GPUSliceToPackingMode(tc.profile)
		if err != nil || mode != scheduler.PackingModeMIG {
			t.Errorf("GPUSliceToPackingMode(%q) = %q, %v; want MIG", tc.profile, mode, err)
		}
	}
	for _, bad := range []string{"1g.24gb-", "1g.24gb+", "1g.24gb-me2", "1g.24gb--me", "24gb me"} {
		if _, err := ParseGPUFractionVRAMMB(bad); err == nil {
			t.Errorf("ParseGPUFractionVRAMMB(%q) accepted a malformed profile", bad)
		}
		if _, err := GPUSliceToPackingMode(bad); err == nil {
			t.Errorf("GPUSliceToPackingMode(%q) accepted a malformed profile", bad)
		}
	}
}
