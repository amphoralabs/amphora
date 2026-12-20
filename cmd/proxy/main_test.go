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

package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/amphoralabs/amphora/internal/proxy"
)

func TestReadyHandler(t *testing.T) {
	registry := proxy.NewRegistry()
	var draining atomic.Bool
	ready := readyHandler(true, registry, nil, &draining)
	code := func() int {
		rec := httptest.NewRecorder()
		ready(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		return rec.Code
	}
	if got := code(); got != http.StatusServiceUnavailable {
		t.Fatalf("before the model list is loaded: %d, want 503", got)
	}
	registry.SetSynced()
	if got := code(); got != http.StatusOK {
		t.Fatalf("with the model list loaded: %d, want 200", got)
	}
	draining.Store(true)
	if got := code(); got != http.StatusServiceUnavailable {
		t.Fatalf("while stopping: %d, want 503", got)
	}
}

const testAudience = "amphora"

func TestTokenVerifierFlags(t *testing.T) {
	full := proxy.OIDCConfig{Issuer: "https://idp.example", Audience: testAudience, TenantClaim: "tenant"}
	if v, err := tokenVerifier(proxy.OIDCConfig{}, false, false); v != nil || err != nil {
		t.Fatalf("no issuer: %v, %v", v, err)
	}
	if v, err := tokenVerifier(full, true, false); v == nil || err != nil {
		t.Fatalf("complete flags: %v, %v", v, err)
	}
	for name, c := range map[string]struct {
		cfg           proxy.OIDCConfig
		tls, extAuthz bool
	}{
		"audience without issuer": {cfg: proxy.OIDCConfig{Audience: testAudience}, tls: true},
		"plain http":              {cfg: full},
		"gateway mode":            {cfg: full, tls: true, extAuthz: true},
		"no tenant claim":         {cfg: proxy.OIDCConfig{Issuer: full.Issuer, Audience: testAudience}, tls: true},
	} {
		if _, err := tokenVerifier(c.cfg, c.tls, c.extAuthz); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
