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

package proxy

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	amphorav1alpha1 "github.com/ramin-fazli/amphora/api/v1alpha1"
	"github.com/ramin-fazli/amphora/internal/controller"
)

const (
	splitModel   = "tenant-a/m"
	splitCurrent = "http://10.0.0.1:8000"
	splitNext    = "http://10.0.0.2:8000"
)

func TestRolloutSplitsTrafficAndCountsEachVersion(t *testing.T) {
	current := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("current"))
	}))
	defer current.Close()
	next := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "broken", http.StatusInternalServerError)
	}))
	defer next.Close()

	registry := NewRegistry()
	registry.MarkWarm(Target{Model: splitModel, Upstream: current.URL,
		Next: &Target{Model: splitModel, Upstream: next.URL}, NextWeight: 30})
	h := NewHandler(registry, nil, Config{}, prometheus.NewRegistry(), nil)

	const n = 1000
	for range n {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(ModelHeader, splitModel)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	count := func(version, outcome string) float64 {
		return testutil.ToFloat64(h.upstreamTotal.WithLabelValues(splitModel, version, outcome))
	}
	okCurrent := count(controller.ProxyVersionCurrent, controller.ProxyOutcomeOK)
	errNext := count(controller.ProxyVersionNext, controller.ProxyOutcomeError)
	if okCurrent+errNext != n || count(controller.ProxyVersionNext, controller.ProxyOutcomeOK) != 0 ||
		count(controller.ProxyVersionCurrent, controller.ProxyOutcomeError) != 0 {
		t.Fatalf("counts: current ok %v, next error %v, want all %d accounted for", okCurrent, errNext, n)
	}
	if errNext < 200 || errNext > 400 {
		t.Errorf("next got %v of %d requests, want about 30%%", errNext, n)
	}
}

func TestUnreachableUpstreamCountsAsError(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	registry := NewRegistry()
	registry.MarkWarm(Target{Model: splitModel, Upstream: dead.URL})
	h := NewHandler(registry, nil, Config{}, prometheus.NewRegistry(), nil)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(ModelHeader, splitModel)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if got := testutil.ToFloat64(h.upstreamTotal.WithLabelValues(splitModel, controller.ProxyVersionCurrent,
		controller.ProxyOutcomeError)); got != 1 {
		t.Errorf("errors = %v, want 1", got)
	}
}

func TestApplyModelDeploymentRollout(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tc := range []struct {
		name     string
		rollout  *amphorav1alpha1.RolloutStatus
		wantNext string
	}{
		{"no rollout", nil, ""},
		{"split", &amphorav1alpha1.RolloutStatus{Endpoint: splitNext, Weight: 25}, splitNext},
		{"zero weight", &amphorav1alpha1.RolloutStatus{Endpoint: splitNext}, ""},
		{"invalid endpoint", &amphorav1alpha1.RolloutStatus{Endpoint: "ftp://x", Weight: 25}, ""},
		{"weight 100 is not a split", &amphorav1alpha1.RolloutStatus{Endpoint: splitNext, Weight: 100}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := NewRegistry()
			md := testMD(controller.PhaseServing, splitCurrent)
			md.Status.Rollout = tc.rollout
			ApplyModelDeployment(reg, md, logger)
			tgt, warm := reg.Warm(ModelKey(md))
			if !warm || tgt.Upstream != splitCurrent {
				t.Fatalf("current target %+v warm=%v", tgt, warm)
			}
			got := ""
			if tgt.Next != nil {
				got = tgt.Next.Upstream
				if tgt.NextWeight != int(tc.rollout.Weight) || tgt.Next.Model != tgt.Model {
					t.Errorf("next %+v weight %d", tgt.Next, tgt.NextWeight)
				}
			}
			if got != tc.wantNext {
				t.Errorf("next upstream %q, want %q", got, tc.wantNext)
			}
		})
	}
}
