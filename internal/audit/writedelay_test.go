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

package audit

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// `make bench-audit` sets these: the measurement runs only on request, for
// AMPHORA_AUDIT_BENCH_DURATION (default 2m).
const (
	envAuditBench         = "AMPHORA_AUDIT_BENCH"
	envAuditBenchDuration = "AMPHORA_AUDIT_BENCH_DURATION"

	// writeDelayTarget is the time within which entries should be stored.
	writeDelayTarget = 5 * time.Second

	kindBenchDecision  = "bench.decision"
	kindBenchPromotion = "bench.promotion"
	kindBenchAccess    = "bench.access"
)

// delayLog collects, per event kind, how long each entry waited between being
// recorded and its segment being stored.
type delayLog struct {
	mu     sync.Mutex
	delays map[string][]time.Duration
	err    error
}

func (d *delayLog) onWritten(entries []Entry, at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, e := range entries {
		rec, err := time.Parse(time.RFC3339Nano, e.Time)
		if err != nil {
			d.err = err
			return
		}
		d.delays[e.Kind] = append(d.delays[e.Kind], at.Sub(rec))
	}
}

// TestObjectLockWriteDelay measures how long audit entries take to reach an
// Object Lock bucket, with the manager's and the proxy's write intervals: a
// manager recorder queues a decision every 200ms and writes a promotion at once
// every 5s (as the controller does), and a proxy recorder queues an access
// entry every 5ms. It reports, per kind, the share stored within 5s and the
// delay percentiles, to the log and bin/audit-write-report.tsv; it does not
// fail on them.
func TestObjectLockWriteDelay(t *testing.T) {
	if os.Getenv(envAuditBench) == "" {
		t.Skipf("%s not set; run make bench-audit", envAuditBench)
	}
	duration := 2 * time.Minute
	if v := os.Getenv(envAuditBenchDuration); v != "" {
		var err error
		if duration, err = time.ParseDuration(v); err != nil {
			t.Fatalf("%s: %v", envAuditBenchDuration, err)
		}
	}
	var store Store
	if os.Getenv(envAzureURL) != "" {
		store = newAzureFixture(t).store()
	} else {
		store = newS3Fixture(t, true).store()
	}
	log := &delayLog{delays: map[string][]time.Duration{}}
	priv, _ := newKey(t)

	newRecorder := func(chain string) *Recorder {
		r, err := NewRecorder(Config{Chain: chain, Key: priv, Store: store, OnWritten: log.onWritten})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	manager, proxy := newRecorder("manager.bench.0"), newRecorder("proxy.bench.0")

	ctx, stop := context.WithTimeout(context.Background(), duration)
	defer stop()
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	run := func(fn func()) { wg.Add(1); go func() { defer wg.Done(); fn() }() }
	// A write still running when the measurement ends is cancelled; Close
	// below writes its entries, so that error is not a failure.
	onError := func(err error) {
		if ctx.Err() == nil {
			errs <- err
		}
	}
	run(func() { manager.Run(ctx, ManagerFlushInterval, onError) })
	run(func() { proxy.Run(ctx, ProxyFlushInterval, onError) })
	every := func(d time.Duration, fn func() error) func() {
		return func() {
			tick := time.NewTicker(d)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
					if err := fn(); err != nil {
						errs <- err
						return
					}
				}
			}
		}
	}
	run(every(200*time.Millisecond, func() error { return manager.Record(Event{Kind: kindBenchDecision}) }))
	run(every(5*time.Millisecond, func() error { return proxy.Record(Event{Kind: kindBenchAccess}) }))
	run(every(5*time.Second, func() error {
		if err := manager.Record(Event{Kind: kindBenchPromotion}); err != nil {
			return err
		}
		fctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return manager.Flush(fctx)
	}))
	wg.Wait()
	for _, r := range []*Recorder{manager, proxy} {
		if err := r.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	close(errs)
	for err := range errs {
		t.Errorf("writing the record: %v", err)
	}
	if log.err != nil {
		t.Fatal(log.err)
	}
	writeDelayReport(t, duration, log.delays)
}

// writeDelayReport writes, per kind, the entries, the share stored within
// writeDelayTarget and the delay percentiles.
func writeDelayReport(t *testing.T, duration time.Duration, delays map[string][]time.Duration) {
	t.Helper()
	pct := func(s []time.Duration, p float64) time.Duration { return s[min(len(s)-1, int(p*float64(len(s))))] }
	ms := func(d time.Duration) string { return fmt.Sprintf("%.0f", float64(d)/float64(time.Millisecond)) }
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "# audit write delay to an Object Lock bucket over %s; manager writes every %s, proxy every %s\n",
		duration, ManagerFlushInterval, ProxyFlushInterval)
	b.WriteString("kind\tentries\twithin_5s_pct\tp50_ms\tp99_ms\tp99.99_ms\tmax_ms\n")
	for _, kind := range []string{kindBenchPromotion, kindBenchDecision, kindBenchAccess} {
		s := slices.Clone(delays[kind])
		if len(s) == 0 {
			t.Errorf("no %s entries were stored", kind)
			continue
		}
		slices.Sort(s)
		within := 0
		for _, d := range s {
			if d <= writeDelayTarget {
				within++
			}
		}
		_, _ = fmt.Fprintf(&b, "%s\t%d\t%.3f\t%s\t%s\t%s\t%s\n", kind, len(s), 100*float64(within)/float64(len(s)),
			ms(pct(s, 0.5)), ms(pct(s, 0.99)), ms(pct(s, 0.9999)), ms(s[len(s)-1]))
	}
	t.Log("\n" + b.String())
	path := filepath.Join("..", "..", "bin", "audit-write-report.tsv")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Logf("writing %s: %v", path, err)
	}
}
