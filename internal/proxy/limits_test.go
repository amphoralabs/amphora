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
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Beyond MaxInFlight a request gets 503, does not reach the model, and the
// refusal is in the audit record; a finished request frees its place.
func TestTooManyRequestsAreRefusedAndRecorded(t *testing.T) {
	f := newAuditFixture(t, Config{MaxInFlight: 1}, 0, 0)
	arrived, release := make(chan struct{}), make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		arrived <- struct{}{}
		<-release
		_, _ = io.WriteString(w, "ok")
	}))
	defer slow.Close()
	f.h.registry.MarkWarm(Target{Model: auditModel, Tenant: tenantA, Upstream: slow.URL})

	first := make(chan int)
	go func() { first <- f.send(auditModel).Code }()
	<-arrived
	rr := f.send(auditModel) // would block on arrived if it were forwarded
	if rr.Code != http.StatusServiceUnavailable || rr.Header().Get("Retry-After") == "" {
		t.Errorf("second request: %d, Retry-After %q; want 503 with a Retry-After", rr.Code, rr.Header().Get("Retry-After"))
	}
	close(release)
	if code := <-first; code != http.StatusOK {
		t.Errorf("first request: %d", code)
	}
	go func() { <-arrived }()
	if code := f.send(auditModel).Code; code != http.StatusOK {
		t.Errorf("request after the first had finished: %d", code)
	}
	var refused int
	for _, e := range f.entries() {
		if e.Decision == decisionDeny && e.Reason == pathOverloaded {
			refused++
		}
	}
	if refused != 1 {
		t.Errorf("%d refusals recorded as %q, want 1", refused, pathOverloaded)
	}
}

// Beyond the limit a connection is closed after its answer; idle ones below
// the limit stay open.
func TestConnectionsBeyondTheLimitAreGivenBack(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{ReadHeaderTimeout: time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })}
	limited := LimitConnections(srv, l, 2)
	go func() { _ = srv.Serve(limited) }()
	defer func() { _ = srv.Close() }()
	for i, wantClose := range []bool{false, false, true} {
		c := newClient(nil) // a pool, so a connection, of its own
		resp, err := c.Get("http://" + l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.Close != wantClose {
			t.Errorf("connection %d: closed after the answer = %t, want %t", i+1, resp.Close, wantClose)
		}
	}
}

func TestMemoryTarget(t *testing.T) {
	for in, want := range map[string]int64{"1000000\n": 850000, "max\n": 0, "": 0, "-1": 0} {
		if got := memoryTarget(in); got != want {
			t.Errorf("memoryTarget(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestNoLimitMeansNoRefusal(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer up.Close()
	reg := NewRegistry()
	reg.MarkWarm(Target{Model: auditModel, Tenant: tenantA, Upstream: up.URL})
	h := NewHandler(reg, nil, Config{}, prometheus.NewRegistry(), slog.New(slog.DiscardHandler))
	req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	req.Header.Set(ModelHeader, auditModel)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("got %d", rr.Code)
	}
}
