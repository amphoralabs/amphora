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
	"errors"
	"sync"
	"testing"
	"time"
)

// stallingStore holds every Put until released, like a bucket that accepts
// connections but never answers. With honorCtx it gives up when the write's
// context ends; without, it ignores the context (the worst case).
type stallingStore struct {
	inner    DirStore
	honorCtx bool
	entered  chan struct{} // receives once per Put that starts stalling

	mu      sync.Mutex
	release chan struct{} // nil: writes go straight through
}

func newStallingStore(t *testing.T, honorCtx bool) *stallingStore {
	return &stallingStore{inner: DirStore{Root: t.TempDir()}, honorCtx: honorCtx,
		entered: make(chan struct{}, 100), release: make(chan struct{})}
}

func (s *stallingStore) unstall() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.release != nil {
		close(s.release)
		s.release = nil
	}
}

func (s *stallingStore) Put(ctx context.Context, name string, data []byte) error {
	s.mu.Lock()
	release := s.release
	s.mu.Unlock()
	if release != nil {
		s.entered <- struct{}{}
		if s.honorCtx {
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		} else {
			<-release
		}
	}
	return s.inner.Put(ctx, name, data)
}

func (s *stallingStore) List(ctx context.Context) ([]string, error) { return s.inner.List(ctx) }
func (s *stallingStore) Get(ctx context.Context, n string) ([]byte, error) {
	return s.inner.Get(ctx, n)
}

func TestRunBoundsEachFlush(t *testing.T) {
	priv, pub := newKey(t)
	store := newStallingStore(t, true)
	r, err := NewRecorder(Config{Chain: testChain, Key: priv, Store: store, FlushTimeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Record(Event{Kind: kindAccess}); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 100)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx, 10*time.Millisecond, func(err error) {
			select {
			case errs <- err:
			default:
			}
		})
	}()

	// Two timed-out flushes: the first did not keep the slot.
	for range 2 {
		select {
		case err := <-errs:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("flush error = %v, want a deadline", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a flush to a stalled store never timed out")
		}
	}
	if n, _ := r.Unwritten(); n != 2 {
		t.Fatalf("unwritten = %d, want the 2 entries kept", n)
	}

	store.unstall()
	deadline := time.Now().Add(5 * time.Second)
	for n, _ := r.Unwritten(); n != 0; n, _ = r.Unwritten() {
		if time.Now().After(deadline) {
			t.Fatalf("%d entries still unwritten after the store recovered", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if cr := verifyOne(t, store, pub); len(cr.Problems) > 0 || cr.Entries != 3 {
		t.Fatalf("report = %+v, want 3 intact entries", cr)
	}
}

// A flush with a deadline (the controller's, before a promotion) must return
// by it even while another flush is stuck in a store that ignores contexts.
func TestFlushGivesUpWhileAnotherFlushIsStuck(t *testing.T) {
	priv, pub := newKey(t)
	store := newStallingStore(t, false)
	r, err := NewRecorder(Config{Chain: testChain, Key: priv, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	stuck := make(chan error, 1)
	go func() { stuck <- r.Flush(context.Background()) }()
	select {
	case <-store.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first flush never reached the store")
	}

	if err := r.Record(Event{Kind: kindAccess}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = r.Flush(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("flush behind a stuck one = %v, want a deadline", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("flush behind a stuck one took %v, want about its 100ms deadline", took)
	}
	if n, _ := r.Unwritten(); n != 2 {
		t.Fatalf("unwritten = %d, want both entries kept", n)
	}

	store.unstall()
	if err := <-stuck; err != nil {
		t.Fatal(err)
	}
	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if cr := verifyOne(t, store, pub); len(cr.Problems) > 0 || cr.Entries != 3 {
		t.Fatalf("report = %+v, want 3 intact entries", cr)
	}
}

// busyStore records another entry during every Put, like a proxy whose
// requests come faster than the store takes a segment.
type busyStore struct {
	DirStore
	during func()
	puts   int
}

func (s *busyStore) Put(ctx context.Context, name string, data []byte) error {
	s.puts++
	if s.puts > 100 {
		return errors.New("the flush does not end")
	}
	s.during()
	return s.DirStore.Put(ctx, name, data)
}

func TestFlushEndsWhileEntriesKeepComing(t *testing.T) {
	priv, pub := newKey(t)
	store := &busyStore{DirStore: DirStore{Root: t.TempDir()}}
	r, err := NewRecorder(Config{Chain: testChain, Key: priv, Store: store, MaxSegmentEntries: 2})
	if err != nil {
		t.Fatal(err)
	}
	record := func() {
		if err := r.Record(Event{Kind: "test.event"}); err != nil {
			t.Error(err)
		}
	}
	store.during = record
	for range 4 {
		record()
	}
	queued := r.Pending()
	if err := r.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := (queued + 1) / 2; store.puts != want {
		t.Fatalf("%d segments for the %d entries queued at the start, want %d", store.puts, queued, want)
	}
	if r.Pending() == 0 {
		t.Fatal("the entries recorded meanwhile should wait for the next flush")
	}
	store.during = func() {}
	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if cr := verifyOne(t, store.DirStore, pub); len(cr.Problems) > 0 || !cr.Stopped {
		t.Fatalf("report = %+v, want a complete chain", cr)
	}
}
