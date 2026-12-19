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
	ready := readyHandler(true, registry, &draining)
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
