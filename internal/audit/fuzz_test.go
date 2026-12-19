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
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
)

// memStore is an in-memory Store whose objects the fuzz target overwrites,
// as someone with write access to the bucket would.
type memStore struct {
	mu   sync.Mutex
	objs map[string][]byte
}

func (s *memStore) Put(_ context.Context, name string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objs[name] = slices.Clone(data)
	return nil
}

func (s *memStore) List(context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.objs)), nil
}

func (s *memStore) Get(_ context.Context, name string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.objs[name]), nil
}

// fuzzChain records a short closed chain (three entries per segment) and
// returns its segments, in order, and the public key.
func fuzzChain(f *testing.F) ([][]byte, ed25519.PublicKey) {
	f.Helper()
	privPEM, pubPEM, err := GenerateKey()
	if err != nil {
		f.Fatal(err)
	}
	priv, err := ParsePrivateKey(privPEM)
	if err != nil {
		f.Fatal(err)
	}
	pub, err := ParsePublicKey(pubPEM)
	if err != nil {
		f.Fatal(err)
	}
	store := &memStore{objs: map[string][]byte{}}
	r, err := NewRecorder(Config{Chain: testChain, Key: priv, Store: store, MaxSegmentEntries: 3})
	if err != nil {
		f.Fatal(err)
	}
	for i := range 5 {
		if err := r.Record(Event{Kind: kindAccess, Subject: testSubject, Actor: teamA, Decision: decAllow,
			Details: map[string]string{"status": fmt.Sprint(200 + i)}}); err != nil {
			f.Fatal(err)
		}
	}
	if err := r.Close(context.Background()); err != nil {
		f.Fatal(err)
	}
	names, _ := store.List(context.Background())
	segs := make([][]byte, 0, len(names))
	for _, n := range names {
		segs = append(segs, store.objs[n])
	}
	return segs, pub
}

// canonical encodes entries the way their hashes are computed, so two
// decodings of the same content compare equal.
func canonical(t *testing.T, entries []Entry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		b, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(b))
	}
	return out
}

// FuzzVerifySegment replaces one segment of a valid chain with arbitrary
// bytes. Verify must not fail or panic, and whenever it reports the store as
// intact, every entry it read must be exactly an entry that was written: no
// change to a segment may verify unless it leaves the content as it was.
func FuzzVerifySegment(f *testing.F) {
	segs, pub := fuzzChain(f)
	ctx := context.Background()
	original := &memStore{objs: map[string][]byte{}}
	for i, s := range segs {
		original.objs[SegmentName(testChain, uint64(i))] = s
	}
	var want []Entry
	if _, err := VerifyEach(ctx, original, []ed25519.PublicKey{pub}, func(e Entry) { want = append(want, e) }); err != nil {
		f.Fatal(err)
	}
	for i, s := range segs {
		f.Add(uint8(i), s)
	}
	f.Add(uint8(0), []byte(`{}`))
	f.Add(uint8(1), []byte(`{"chain":"`+testChain+`","index":1,"entries":[]}`))

	f.Fuzz(func(t *testing.T, index uint8, data []byte) {
		store := &memStore{objs: maps.Clone(original.objs)}
		store.objs[SegmentName(testChain, uint64(int(index)%len(segs)))] = data
		var got []Entry
		report, err := VerifyEach(ctx, store, []ed25519.PublicKey{pub}, func(e Entry) { got = append(got, e) })
		if err != nil {
			t.Fatalf("Verify returned an error for a readable store: %v", err)
		}
		if !report.OK() {
			return
		}
		if !slices.Equal(canonical(t, got), canonical(t, want)) {
			t.Fatalf("a changed segment verified with different content:\n%s", data)
		}
	})
}

// FuzzParseKeys checks that key files that are not well-formed are refused
// without a panic, and that an accepted key has the right size.
func FuzzParseKeys(f *testing.F) {
	privPEM, pubPEM, err := GenerateKey()
	if err != nil {
		f.Fatal(err)
	}
	f.Add(privPEM)
	f.Add(pubPEM)
	f.Add([]byte("-----BEGIN PUBLIC KEY-----\nAAAA\n-----END PUBLIC KEY-----\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if k, err := ParsePublicKey(data); err == nil && len(k) != ed25519.PublicKeySize {
			t.Fatalf("public key of %d bytes accepted", len(k))
		}
		if k, err := ParsePrivateKey(data); err == nil && len(k) != ed25519.PrivateKeySize {
			t.Fatalf("private key of %d bytes accepted", len(k))
		}
	})
}
