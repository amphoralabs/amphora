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
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testChain   = "controller.test-pod.20261205T000000Z"
	kindAccess  = "access"
	decAllow    = "allow"
	decDeny     = "deny"
	testSubject = "team-a/llm"
)

func newKey(t *testing.T) (ed25519.PrivateKey, ed25519.PublicKey) {
	t.Helper()
	privPEM, pubPEM, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	priv, err := ParsePrivateKey(privPEM)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := ParsePublicKey(pubPEM)
	if err != nil {
		t.Fatal(err)
	}
	return priv, pub
}

// writeChain records ten access events into a fresh directory store, three
// entries per segment, closes the chain and returns the store.
func writeChain(t *testing.T, priv ed25519.PrivateKey) DirStore {
	t.Helper()
	store := DirStore{Root: t.TempDir()}
	recordChain(t, priv, store)
	return store
}

// recordChain records testChain into store: chain.start, ten access events
// and chain.stop, three entries per segment.
func recordChain(t *testing.T, priv ed25519.PrivateKey, store Store) {
	t.Helper()
	r, err := NewRecorder(Config{Chain: testChain, Key: priv, Store: store, MaxSegmentEntries: 3})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 10 {
		if err := r.Record(Event{Kind: kindAccess, Subject: testSubject, Actor: teamA, Decision: decAllow,
			Details: map[string]string{"status": fmt.Sprint(200 + i)}}); err != nil {
			t.Fatal(err)
		}
		if i%4 == 0 {
			if err := r.Flush(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func verifyOne(t *testing.T, store Store, pub ed25519.PublicKey) ChainReport {
	t.Helper()
	rep, err := Verify(context.Background(), store, []ed25519.PublicKey{pub})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Problems) > 0 || len(rep.Chains) != 1 {
		t.Fatalf("report = %+v, want exactly one chain and no store problems", rep)
	}
	return rep.Chains[0]
}

func TestRoundTripVerifies(t *testing.T) {
	priv, pub := newKey(t)
	store := writeChain(t, priv)
	cr := verifyOne(t, store, pub)
	if len(cr.Problems) > 0 {
		t.Fatalf("intact chain reported problems: %v", cr.Problems)
	}
	if cr.Entries != 12 || !cr.Stopped || cr.Segments < 4 {
		t.Fatalf("report = %+v, want 12 entries (start + 10 + stop) over 4+ segments, stopped", cr)
	}
}

// rewrite applies edit to the decoded segment index of the chain in store,
// bypassing the create-only store as an attacker with file access would.
func rewrite(t *testing.T, store DirStore, index uint64, edit func(*Segment)) {
	t.Helper()
	p := filepath.Join(store.Root, filepath.FromSlash(SegmentName(testChain, index)))
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var seg Segment
	if err := json.Unmarshal(data, &seg); err != nil {
		t.Fatal(err)
	}
	edit(&seg)
	out, err := json.Marshal(seg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, out, 0o600); err != nil {
		t.Fatal(err)
	}
}

func remove(t *testing.T, store DirStore, index uint64) {
	t.Helper()
	if err := os.Remove(filepath.Join(store.Root, filepath.FromSlash(SegmentName(testChain, index)))); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyDetectsTampering(t *testing.T) {
	priv, pub := newKey(t)
	cases := []struct {
		name   string
		tamper func(t *testing.T, s DirStore)
		want   string
	}{{
		name: "decision changed",
		tamper: func(t *testing.T, s DirStore) {
			rewrite(t, s, 1, func(seg *Segment) { seg.Entries[0].Decision = decDeny })
		},
		want: "hash does not match",
	}, {
		name: "decision changed and its hash recomputed",
		tamper: func(t *testing.T, s DirStore) {
			rewrite(t, s, 1, func(seg *Segment) {
				seg.Entries[0].Decision = decDeny
				seg.Entries[0].Hash, _ = computeHash(seg.Entries[0])
			})
		},
		want: "does not link",
	}, {
		name: "whole segment rewritten and re-signed with another key",
		tamper: func(t *testing.T, s DirStore) {
			other, otherPub := newKey(t)
			rewrite(t, s, 1, func(seg *Segment) {
				seg.Entries = seg.Entries[:1]
				seg.KeyID = KeyID(otherPub)
				seg.Signature = ed25519.Sign(other, SigningPayload(testChain, 1, seg.Entries[0].Hash))
			})
		},
		want: "untrusted key",
	}, {
		name: "entry dropped from a segment",
		tamper: func(t *testing.T, s DirStore) {
			rewrite(t, s, 1, func(seg *Segment) { seg.Entries = seg.Entries[1:] })
		},
		want: "does not link",
	}, {
		name: "signature replaced",
		tamper: func(t *testing.T, s DirStore) {
			rewrite(t, s, 0, func(seg *Segment) { seg.Signature[0] ^= 0xff })
		},
		want: "signature does not verify",
	}, {
		name:   "middle segment deleted",
		tamper: func(t *testing.T, s DirStore) { remove(t, s, 1) },
		want:   "missing or extra segment",
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := writeChain(t, priv)
			tc.tamper(t, store)
			cr := verifyOne(t, store, pub)
			if !strings.Contains(strings.Join(cr.Problems, "\n"), tc.want) {
				t.Fatalf("problems = %v, want one containing %q", cr.Problems, tc.want)
			}
		})
	}
}

func TestVerifyShowsUncleanEnd(t *testing.T) {
	priv, pub := newKey(t)
	store := writeChain(t, priv)
	names, err := store.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	remove(t, store, uint64(len(names)-1))
	cr := verifyOne(t, store, pub)
	if len(cr.Problems) > 0 || cr.Stopped {
		t.Fatalf("report = %+v: a chain missing its tail must verify but show Stopped=false", cr)
	}
}

// flakyStore fails Put while failing is true and records successful writes.
type flakyStore struct {
	mu      sync.Mutex
	failing bool
	inner   DirStore
	puts    map[string][]byte
}

func (s *flakyStore) Put(ctx context.Context, name string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failing {
		if s.puts == nil {
			s.puts = map[string][]byte{}
		}
		s.puts[name] = data // what a write that "failed" after storing would leave
		return errors.New("storage unavailable")
	}
	if prior, ok := s.puts[name]; ok && string(prior) != string(data) {
		return fmt.Errorf("%s: %w", name, ErrConflict)
	}
	return s.inner.Put(ctx, name, data)
}
func (s *flakyStore) List(ctx context.Context) ([]string, error) { return s.inner.List(ctx) }
func (s *flakyStore) Get(ctx context.Context, n string) ([]byte, error) {
	return s.inner.Get(ctx, n)
}

func TestFailedWriteIsRetriedByteForByte(t *testing.T) {
	priv, pub := newKey(t)
	store := &flakyStore{inner: DirStore{Root: t.TempDir()}, failing: true}
	r, err := NewRecorder(Config{Chain: testChain, Key: priv, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Record(Event{Kind: kindAccess, Decision: decAllow}); err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(context.Background()); err == nil {
		t.Fatal("Flush succeeded against a failing store")
	}
	if r.Pending() != 2 {
		t.Fatalf("pending = %d after a failed flush, want 2", r.Pending())
	}

	// More entries arrive while storage is down, then it recovers.
	if err := r.Record(Event{Kind: kindAccess, Decision: decDeny}); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	store.failing = false
	store.mu.Unlock()
	if err := r.Close(context.Background()); err != nil {
		t.Fatalf("Close after recovery: %v (a retry must reuse the first attempt's bytes)", err)
	}
	cr := verifyOne(t, store.inner, pub)
	if len(cr.Problems) > 0 || cr.Entries != 4 || !cr.Stopped {
		t.Fatalf("report = %+v, want 4 intact entries, stopped", cr)
	}
}

// OnWritten reports exactly the entries a stored segment holds, once, and
// nothing for a write that failed.
func TestOnWrittenReportsStoredEntries(t *testing.T) {
	priv, _ := newKey(t)
	store := &flakyStore{inner: DirStore{Root: t.TempDir()}, failing: true}
	var mu sync.Mutex
	var seqs []uint64
	r, err := NewRecorder(Config{Chain: testChain, Key: priv, Store: store, MaxSegmentEntries: 2,
		OnWritten: func(entries []Entry, _ time.Time) {
			mu.Lock()
			defer mu.Unlock()
			for _, e := range entries {
				seqs = append(seqs, e.Seq)
			}
		}})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := r.Record(Event{Kind: kindAccess, Decision: decAllow}); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Flush(context.Background()); err == nil {
		t.Fatal("Flush succeeded against a failing store")
	}
	mu.Lock()
	if len(seqs) != 0 {
		t.Fatalf("entries %v reported for a failed write", seqs)
	}
	mu.Unlock()
	store.mu.Lock()
	store.failing = false
	store.mu.Unlock()
	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []uint64{0, 1, 2, 3}; !slices.Equal(seqs, want) {
		t.Fatalf("reported entries %v, want %v (chain start, two entries, chain stop)", seqs, want)
	}
}

func TestBufferFullAndClosed(t *testing.T) {
	priv, _ := newKey(t)
	store := &flakyStore{inner: DirStore{Root: t.TempDir()}, failing: true}
	r, err := NewRecorder(Config{Chain: testChain, Key: priv, Store: store, MaxPending: 3})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := r.Record(Event{Kind: kindAccess}); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Record(Event{Kind: kindAccess}); !errors.Is(err, ErrBufferFull) {
		t.Fatalf("Record with a full buffer = %v, want ErrBufferFull", err)
	}
	_ = r.Close(context.Background())
	if err := r.Record(Event{Kind: kindAccess}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Record after Close = %v, want ErrClosed", err)
	}
}

func TestConcurrentRecordAndFlush(t *testing.T) {
	priv, pub := newKey(t)
	store := DirStore{Root: t.TempDir()}
	r, err := NewRecorder(Config{Chain: testChain, Key: priv, Store: store, MaxSegmentEntries: 7})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				if err := r.Record(Event{Kind: kindAccess, Actor: fmt.Sprint(w)}); err != nil {
					t.Error(err)
				}
				if i%10 == 0 {
					if err := r.Flush(context.Background()); err != nil {
						t.Error(err)
					}
				}
			}
		}()
	}
	wg.Wait()
	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	cr := verifyOne(t, store, pub)
	if len(cr.Problems) > 0 || cr.Entries != 402 {
		t.Fatalf("report = %+v, want 402 intact entries", cr)
	}
}

func TestDirStoreIsCreateOnly(t *testing.T) {
	const object = "c/000000000000.json"
	s := DirStore{Root: t.TempDir()}
	ctx := context.Background()
	if err := s.Put(ctx, object, []byte("a")); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, object, []byte("a")); err != nil {
		t.Fatalf("identical retry = %v, want nil", err)
	}
	if err := s.Put(ctx, object, []byte("b")); !errors.Is(err, ErrConflict) {
		t.Fatalf("overwrite = %v, want ErrConflict", err)
	}
	for _, bad := range []string{"", "../x", "/abs"} {
		if err := s.Put(ctx, bad, []byte("a")); err == nil {
			t.Errorf("Put(%q) accepted", bad)
		}
	}
}

func TestNewRecorderValidates(t *testing.T) {
	priv, _ := newKey(t)
	store := DirStore{Root: t.TempDir()}
	for _, cfg := range []Config{
		{Chain: "bad/chain", Key: priv, Store: store},
		{Chain: testChain, Store: store},
		{Chain: testChain, Key: priv},
	} {
		if _, err := NewRecorder(cfg); err == nil {
			t.Errorf("NewRecorder(%+v) accepted an invalid config", cfg.Chain)
		}
	}
	if _, err := ParsePrivateKey([]byte("junk")); err == nil {
		t.Error("ParsePrivateKey accepted junk")
	}
	if _, err := ParsePublicKey([]byte("junk")); err == nil {
		t.Error("ParsePublicKey accepted junk")
	}
}
