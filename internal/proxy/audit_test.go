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
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ramin-fazli/amphora/internal/audit"
)

const auditModel = "team-a/llm"

// downableStore is a directory store that refuses writes while down is set.
type downableStore struct {
	audit.DirStore
	down atomic.Bool
}

func (s *downableStore) Put(ctx context.Context, name string, data []byte) error {
	if s.down.Load() {
		return errors.New("store unreachable")
	}
	return s.DirStore.Put(ctx, name, data)
}

type auditFixture struct {
	t     *testing.T
	store *downableStore
	rec   *audit.Recorder
	pub   ed25519.PublicKey
	h     *Handler
	// clock is what the recorder stamps entries with.
	clock atomic.Pointer[time.Time]
}

// newAuditFixture starts a recorder whose clock is offset from now: a negative
// offset makes its first entry (chain.start) old, as after a long outage.
func newAuditFixture(t *testing.T, cfg Config, maxPending int, offset time.Duration) *auditFixture {
	t.Helper()
	f := &auditFixture{t: t, store: &downableStore{DirStore: audit.DirStore{Root: t.TempDir()}}}
	f.setClock(offset)
	privPEM, pubPEM, err := audit.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	priv, err := audit.ParsePrivateKey(privPEM)
	if err != nil {
		t.Fatal(err)
	}
	if f.pub, err = audit.ParsePublicKey(pubPEM); err != nil {
		t.Fatal(err)
	}
	f.rec, err = audit.NewRecorder(audit.Config{
		Chain: "proxy.test.1", Key: priv, Store: f.store, MaxPending: maxPending,
		Now: func() time.Time { return *f.clock.Load() },
	})
	if err != nil {
		t.Fatal(err)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(upstream.Close)
	registry := NewRegistry()
	registry.MarkWarm(Target{Model: auditModel, Tenant: tenantA, Upstream: upstream.URL})
	cfg.Audit = f.rec
	f.h = NewHandler(registry, nil, cfg, prometheus.NewRegistry(), nil)
	return f
}

// setClock makes the recorder stamp new entries with now+offset.
func (f *auditFixture) setClock(offset time.Duration) {
	t := time.Now().Add(offset)
	f.clock.Store(&t)
}

func (f *auditFixture) send(model string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/completions?secret=prompt", strings.NewReader(`{"prompt":"hi"}`))
	if model != "" {
		req.Header.Set(ModelHeader, model)
	}
	req.Header.Set(TenantHeader, tenantA)
	rr := httptest.NewRecorder()
	f.h.ServeHTTP(rr, req)
	return rr
}

// entries flushes, verifies the chain and returns its access entries.
func (f *auditFixture) entries() []audit.Entry {
	f.t.Helper()
	ctx := context.Background()
	if err := f.rec.Flush(ctx); err != nil {
		f.t.Fatal(err)
	}
	rep, err := audit.Verify(ctx, f.store, []ed25519.PublicKey{f.pub})
	if err != nil || !rep.OK() {
		f.t.Fatalf("audit record does not verify: %+v, %v", rep, err)
	}
	names, err := f.store.List(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	out := make([]audit.Entry, 0, len(names))
	for _, n := range names {
		data, err := f.store.Get(ctx, n)
		if err != nil {
			f.t.Fatal(err)
		}
		var seg audit.Segment
		if err := json.Unmarshal(data, &seg); err != nil {
			f.t.Fatal(err)
		}
		for _, e := range seg.Entries {
			if e.Kind == auditKindAccess {
				out = append(out, e)
			}
		}
	}
	return out
}

func TestAuditRecordsEveryRequestAsMetadata(t *testing.T) {
	f := newAuditFixture(t, Config{}, 0, 0)
	if rr := f.send(auditModel); rr.Code != http.StatusOK {
		t.Fatalf("allowed request = %d, want 200", rr.Code)
	}
	if rr := f.send(""); rr.Code != http.StatusBadRequest {
		t.Fatalf("request without a model = %d, want 400", rr.Code)
	}

	got := f.entries()
	if len(got) != 2 {
		t.Fatalf("got %d access entries, want 2: %+v", len(got), got)
	}
	allow, deny := got[0], got[1]
	if allow.Decision != decisionAllow || allow.Reason != "warm" || allow.Subject != auditModel || allow.Actor != tenantA {
		t.Errorf("allow entry = %+v", allow)
	}
	if allow.Details["path"] != "/v1/completions" || allow.Details["method"] != http.MethodPost ||
		allow.Details["tenantSource"] != "asserted" || allow.Details["client"] == "" {
		t.Errorf("allow details = %v", allow.Details)
	}
	if deny.Decision != decisionDeny || deny.Reason != "missing_model" || deny.Details["status"] != "400" {
		t.Errorf("deny entry = %+v", deny)
	}
	for _, e := range got {
		raw, _ := json.Marshal(e)
		if strings.Contains(string(raw), "secret") || strings.Contains(string(raw), "hi") {
			t.Errorf("entry holds request content: %s", raw)
		}
	}
}

// stale is an age beyond DefaultAuditMaxUnwritten.
const stale = -DefaultAuditMaxUnwritten - time.Minute

func TestAuditBuffersAShortOutage(t *testing.T) {
	f := newAuditFixture(t, Config{}, 0, 0)
	f.store.down.Store(true)
	for i := range 3 {
		if rr := f.send(auditModel); rr.Code != http.StatusOK {
			t.Fatalf("request %d during a short outage = %d, want 200", i, rr.Code)
		}
	}
}

func TestAuditRefusesRequestsWhileTheRecordIsBehind(t *testing.T) {
	f := newAuditFixture(t, Config{}, 0, stale) // chain.start, still unwritten, is old
	f.store.down.Store(true)
	f.setClock(0)

	rr := f.send(auditModel)
	if rr.Code != http.StatusServiceUnavailable || rr.Header().Get("Retry-After") == "" {
		t.Fatalf("request with a stale record = %d, want 503 with Retry-After", rr.Code)
	}
	if v := testutil.ToFloat64(f.h.auditDegraded); v != 1 {
		t.Fatalf("audit_degraded = %v, want 1", v)
	}
	if rr := f.send(""); rr.Code != http.StatusBadRequest {
		t.Fatalf("refusals never wait on the record: got %d, want 400", rr.Code)
	}

	f.store.down.Store(false)
	if err := f.rec.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rr := f.send(auditModel); rr.Code != http.StatusOK {
		t.Fatalf("after the store recovers = %d, want 200", rr.Code)
	}
	if v := testutil.ToFloat64(f.h.auditDegraded); v != 0 {
		t.Fatalf("audit_degraded = %v after recovery, want 0", v)
	}
	entries := f.entries()
	got := make([]string, 0, len(entries))
	for _, e := range entries {
		got = append(got, e.Decision+"/"+e.Reason)
	}
	if want := "deny/audit_unavailable deny/missing_model allow/warm"; strings.Join(got, " ") != want {
		t.Fatalf("record = %v, want %s", got, want)
	}
}

func TestAuditRefusesRequestsWhenTheQueueIsFull(t *testing.T) {
	f := newAuditFixture(t, Config{}, 3, 0) // chain.start + 2 entries
	f.store.down.Store(true)
	for i := range 2 {
		if rr := f.send(auditModel); rr.Code != http.StatusOK {
			t.Fatalf("request %d = %d, want 200", i, rr.Code)
		}
	}
	if rr := f.send(auditModel); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("request with a full queue = %d, want 503", rr.Code)
	}
}

func TestAuditFailOpenServesAndAlarms(t *testing.T) {
	f := newAuditFixture(t, Config{AuditFailOpen: true}, 0, stale)
	f.store.down.Store(true)
	f.setClock(0)

	if rr := f.send(auditModel); rr.Code != http.StatusOK {
		t.Fatalf("fail-open request = %d, want 200", rr.Code)
	}
	if v := testutil.ToFloat64(f.h.auditUnrecorded); v != 1 {
		t.Fatalf("audit_unrecorded_requests_total = %v, want 1", v)
	}
	if v := testutil.ToFloat64(f.h.auditDegraded); v != 1 {
		t.Fatalf("audit_degraded = %v, want 1", v)
	}
}
