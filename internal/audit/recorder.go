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
	"regexp"
	"sync"
	"time"
)

// ErrBufferFull means the recorder holds MaxPending unsealed entries, or
// MaxPendingBytes of them, because segments could not be written. The caller decides whether to proceed
// without a record (fail open) or to refuse the action (fail closed).
var ErrBufferFull = errors.New("audit buffer full: segments are not being written")

// ErrClosed means Record was called after Close.
var ErrClosed = errors.New("audit recorder closed")

// defaultMaxPending is Config.MaxPending when unset.
const defaultMaxPending = 100000

// defaultMaxPendingBytes is Config.MaxPendingBytes when unset.
const defaultMaxPendingBytes = 128 << 20

// DefaultFlushTimeout is Config.FlushTimeout when unset.
const DefaultFlushTimeout = 30 * time.Second

// How often the manager and the proxy write their queued entries (the
// interval each passes to Run). Promotions do not wait for it: the controller
// writes them at once (Flush). Both leave about 3s of a 5s budget for the write
// itself (make bench-audit measures it); an empty flush writes nothing.
const (
	ManagerFlushInterval = 2 * time.Second
	ProxyFlushInterval   = 2 * time.Second
)

var chainIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,199}$`)

// Config configures a Recorder.
type Config struct {
	// Chain identifies this writer's chain, unique per process lifetime
	// (e.g. "<component>.<pod>.<start time>"). Letters, digits, '.', '_', '-'.
	Chain string
	// Key signs segments.
	Key ed25519.PrivateKey
	// Store receives sealed segments.
	Store Store
	// MaxPending bounds unsealed entries held in memory (default 100000).
	MaxPending int
	// MaxPendingBytes bounds the memory those entries take, estimated
	// (default 128 MiB). Entries differ in size, and a process that runs out of
	// memory loses every entry it holds.
	MaxPendingBytes int
	// MaxSegmentEntries bounds the entries sealed into one segment
	// (default 10000).
	MaxSegmentEntries int
	// FlushTimeout bounds each background flush in Run (default
	// DefaultFlushTimeout), so a store that stops answering cannot hold the
	// flush slot for longer.
	FlushTimeout time.Duration
	// Now returns the current time (default time.Now).
	Now func() time.Time
	// OnWritten, when set, is called after each segment is stored, with its
	// entries and the time the store accepted it. It must return quickly.
	OnWritten func(entries []Entry, at time.Time)
}

// Recorder appends entries to one chain and seals them into signed segments.
// It is safe for concurrent use.
type Recorder struct {
	cfg   Config
	keyID string

	mu       sync.Mutex
	seq      uint64
	prev     string
	pending  []Entry
	bytes    int // estimated memory of pending
	closed   bool
	segIndex uint64

	// flushSlot serialises flushes, so segments are written in order. It is
	// a channel rather than a mutex so that a caller waiting for it gives up
	// when its context ends.
	flushSlot chan struct{}
	// retry holds a sealed segment whose write failed. It is written again,
	// byte for byte, before anything newer: the failed write may have reached
	// the store, which accepts an identical retry but nothing different.
	retry *sealed
}

type sealed struct {
	name    string
	data    []byte
	entries []Entry
}

// NewRecorder starts a chain and records its KindChainStart entry.
func NewRecorder(cfg Config) (*Recorder, error) {
	if !chainIDPattern.MatchString(cfg.Chain) {
		return nil, fmt.Errorf("invalid chain id %q", cfg.Chain)
	}
	if len(cfg.Key) != ed25519.PrivateKeySize {
		return nil, errors.New("an Ed25519 signing key is required")
	}
	if cfg.Store == nil {
		return nil, errors.New("a store is required")
	}
	if cfg.MaxPending <= 0 {
		cfg.MaxPending = defaultMaxPending
	}
	if cfg.MaxPendingBytes <= 0 {
		cfg.MaxPendingBytes = defaultMaxPendingBytes
	}
	if cfg.MaxSegmentEntries <= 0 {
		cfg.MaxSegmentEntries = 10000
	}
	if cfg.FlushTimeout <= 0 {
		cfg.FlushTimeout = DefaultFlushTimeout
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	pub, ok := cfg.Key.Public().(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("unexpected public key type")
	}
	r := &Recorder{cfg: cfg, keyID: KeyID(pub), flushSlot: make(chan struct{}, 1)}
	if err := r.Record(Event{Kind: KindChainStart}); err != nil {
		return nil, err
	}
	return r, nil
}

// KeyID returns the id of the key signing this chain.
func (r *Recorder) KeyID() string { return r.keyID }

// Record appends ev to the chain. It only fails if the recorder is closed or
// the buffer is full (ErrBufferFull); the entry is then not recorded.
func (r *Recorder) Record(ev Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrClosed
	}
	return r.appendLocked(ev)
}

func (r *Recorder) appendLocked(ev Event) error {
	size := memorySize(ev)
	if len(r.pending) >= r.cfg.MaxPending || r.bytes+size > r.cfg.MaxPendingBytes {
		return ErrBufferFull
	}
	e := Entry{
		Chain: r.cfg.Chain,
		Seq:   r.seq,
		Time:  r.cfg.Now().UTC().Format(time.RFC3339Nano),
		Event: ev,
		Prev:  r.prev,
	}
	h, err := computeHash(e)
	if err != nil {
		return err
	}
	e.Hash = h
	r.pending = append(r.pending, e)
	r.bytes += size
	r.seq++
	r.prev = h
	return nil
}

// memorySize estimates the memory a pending entry for ev takes: the entry with
// its hashes and time, a share of the growing slice, and ev's own text.
func memorySize(ev Event) int {
	const entry, details, detail = 700, 300, 32
	n := entry + len(ev.Kind) + len(ev.Subject) + len(ev.Actor) + len(ev.Decision) + len(ev.Reason)
	if len(ev.Details) > 0 {
		n += details
	}
	for k, v := range ev.Details {
		n += detail + len(k) + len(v)
	}
	return n
}

// Pending returns the number of entries not yet written to the store.
func (r *Recorder) Pending() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending)
}

// Unwritten returns how many entries are not yet written to the store and
// when the oldest of them was recorded (zero when there are none). A caller
// that must not run far ahead of its record uses it to stop when the store
// has been unreachable for too long.
func (r *Recorder) Unwritten() (int, time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.pending) == 0 {
		return 0, time.Time{}
	}
	oldest, err := time.Parse(time.RFC3339Nano, r.pending[0].Time)
	if err != nil {
		// Written by appendLocked in this format; treat the impossible as old.
		return len(r.pending), time.Time{}.Add(1)
	}
	return len(r.pending), oldest
}

// Flush seals pending entries into segments and writes them, oldest first,
// until those that were pending when it started are written. Newer ones may
// fill the last segment; the rest wait for the next Flush. Otherwise, when they
// come faster than the store takes a segment, it would never end and would
// write a tiny segment for every few of them.
// On error the unwritten entries stay pending and the next Flush retries.
// It returns when ctx ends, also while another flush holds the slot.
func (r *Recorder) Flush(ctx context.Context) error {
	select {
	case r.flushSlot <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("waiting for another audit write: %w", ctx.Err())
	}
	defer func() { <-r.flushSlot }()
	r.mu.Lock()
	left := len(r.pending)
	r.mu.Unlock()
	for left > 0 {
		if r.retry == nil {
			s, err := r.seal()
			if err != nil || s == nil {
				return err
			}
			r.retry = s
		}
		if err := r.cfg.Store.Put(ctx, r.retry.name, r.retry.data); err != nil {
			return fmt.Errorf("writing audit segment %s: %w", r.retry.name, err)
		}
		r.mu.Lock()
		written := r.pending[:len(r.retry.entries)]
		for _, e := range written {
			r.bytes -= memorySize(e.Event)
		}
		clear(written) // the array lives on; what its entries point to must not
		r.pending = r.pending[len(written):]
		r.segIndex++
		r.mu.Unlock()
		if r.cfg.OnWritten != nil {
			r.cfg.OnWritten(r.retry.entries, r.cfg.Now())
		}
		left -= len(r.retry.entries)
		r.retry = nil
	}
	return nil
}

// seal signs the oldest pending entries into the next segment, or returns nil
// if nothing is pending. Entries stay pending until the segment is written.
func (r *Recorder) seal() (*sealed, error) {
	r.mu.Lock()
	n := min(len(r.pending), r.cfg.MaxSegmentEntries)
	if n == 0 {
		r.mu.Unlock()
		return nil, nil
	}
	entries := append([]Entry(nil), r.pending[:n]...)
	index := r.segIndex
	r.mu.Unlock()

	head := entries[n-1].Hash
	seg := Segment{
		Chain:     r.cfg.Chain,
		Index:     index,
		Entries:   entries,
		KeyID:     r.keyID,
		Signature: ed25519.Sign(r.cfg.Key, SigningPayload(r.cfg.Chain, index, head)),
	}
	data, err := json.Marshal(seg)
	if err != nil {
		return nil, fmt.Errorf("encoding audit segment: %w", err)
	}
	return &sealed{name: SegmentName(r.cfg.Chain, index), data: data, entries: entries}, nil
}

// Run flushes every interval until ctx is done, each flush bounded by
// FlushTimeout. Flush errors are passed to onError (which may be nil); the
// entries stay pending and are retried.
func (r *Recorder) Run(ctx context.Context, interval time.Duration, onError func(error)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := r.flushWithin(ctx, r.cfg.FlushTimeout); err != nil && onError != nil {
				onError(err)
			}
		}
	}
}

func (r *Recorder) flushWithin(ctx context.Context, timeout time.Duration) error {
	fctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return r.Flush(fctx)
}

// Close records KindChainStop, refuses further entries, and flushes. A chain
// without a stop entry did not shut down cleanly: entries recorded after its
// last written segment were lost.
func (r *Recorder) Close(ctx context.Context) error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return r.Flush(ctx)
	}
	r.closed = true
	err := r.appendLocked(Event{Kind: KindChainStop})
	r.mu.Unlock()
	if flushErr := r.Flush(ctx); flushErr != nil {
		return flushErr
	}
	return err
}
