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
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func bigEvent(i int) Event {
	return Event{Kind: kindAccess, Subject: "team-a/llm", Actor: "team-a", Decision: "allow", Reason: "warm",
		Details: map[string]string{"method": "POST", "client": "10.0.0.1", "tenantSource": "certificate",
			"path": strings.Repeat("x", 250) + strconv.Itoa(i)}}
}

// A queue that is full by size refuses entries like one full by number, and
// takes them again once the store has the old ones.
func TestBufferFullBySize(t *testing.T) {
	priv, _ := newKey(t)
	store := &flakyStore{inner: DirStore{Root: t.TempDir()}, failing: true}
	room := memorySize(Event{Kind: KindChainStart}) + 2*memorySize(bigEvent(0))
	r, err := NewRecorder(Config{Chain: testChain, Key: priv, Store: store, MaxPendingBytes: room})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err := r.Record(bigEvent(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Record(bigEvent(2)); !errors.Is(err, ErrBufferFull) {
		t.Fatalf("Record beyond the size limit = %v, want ErrBufferFull", err)
	}
	store.failing = false
	if err := r.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.bytes != 0 {
		t.Errorf("%d bytes still counted after everything was written", r.bytes)
	}
	if err := r.Record(bigEvent(3)); err != nil {
		t.Errorf("Record after the store came back: %v", err)
	}
}

// The estimate must not be below what entries really take, or the limit
// would not hold.
func TestMemorySizeIsNotTooLow(t *testing.T) {
	priv, _ := newKey(t)
	r, err := NewRecorder(Config{Chain: testChain, Key: priv, Store: DirStore{Root: t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	heap := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	const n = 20000
	before := heap()
	for i := range n {
		if err := r.Record(bigEvent(i)); err != nil {
			t.Fatal(err)
		}
	}
	real := int(heap()-before) / n
	estimate := memorySize(bigEvent(0))
	t.Logf("an entry takes %d bytes, estimated %d", real, estimate)
	if estimate < real || estimate > 2*real {
		t.Errorf("an entry takes %d bytes, the estimate is %d", real, estimate)
	}
	runtime.KeepAlive(r)
}
