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
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// ChainReport is the verification result of one chain.
type ChainReport struct {
	Chain    string `json:"chain"`
	Segments int    `json:"segments"`
	Entries  int    `json:"entries"`
	// FirstTime and LastTime are the times of the first and last entry read.
	FirstTime string `json:"firstTime"`
	LastTime  string `json:"lastTime"`
	// Stopped is true when the chain ends with a KindChainStop entry: its
	// writer shut down cleanly and nothing after it can be missing.
	Stopped bool `json:"stopped"`
	// Problems lists every check that failed. Empty means the chain is intact.
	Problems []string `json:"problems,omitempty"`
}

// Report is the verification result of a whole store.
type Report struct {
	Chains []ChainReport `json:"chains"`
	// Problems are failures not tied to one chain (unreadable objects).
	Problems []string `json:"problems,omitempty"`
}

// OK reports whether every chain verified with no problem.
func (r Report) OK() bool {
	if len(r.Problems) > 0 {
		return false
	}
	for _, c := range r.Chains {
		if len(c.Problems) > 0 {
			return false
		}
	}
	return true
}

// Verify reads every segment in store and checks, per chain: segments are
// numbered from 0 without gaps; each is signed by a trusted key over its last
// entry's hash; entries are numbered from 0 without gaps, start with
// KindChainStart, belong to the chain, carry the correct hash, and link to the
// previous entry's hash, across segment boundaries too. trusted maps key ids
// (see KeyID) to public keys. A store that keeps object versions
// (HistoryChecker) also has every overwrite or delete attempt reported.
// Problems are reported, not returned as errors;
// an error means the store itself could not be read.
func Verify(ctx context.Context, store Store, trusted []ed25519.PublicKey) (Report, error) {
	return VerifyEach(ctx, store, trusted, nil)
}

// VerifyEach is Verify, also passing every entry it reads to visit (when
// not nil), in chain order. An entry is passed whether or not its chain
// verifies: check the Report before relying on it.
func VerifyEach(ctx context.Context, store Store, trusted []ed25519.PublicKey, visit func(Entry)) (Report, error) {
	keys := map[string]ed25519.PublicKey{}
	for _, k := range trusted {
		keys[KeyID(k)] = k
	}
	names, err := store.List(ctx)
	if err != nil {
		return Report{}, fmt.Errorf("listing audit store: %w", err)
	}
	var report Report
	if hc, ok := store.(HistoryChecker); ok {
		history, err := hc.History(ctx)
		if err != nil {
			return Report{}, fmt.Errorf("reading audit store history: %w", err)
		}
		report.Problems = append(report.Problems, history...)
	}
	byChain := map[string][]string{}
	for _, n := range names {
		chain, _, ok := strings.Cut(n, "/")
		if !ok || !strings.HasSuffix(n, ".json") {
			report.Problems = append(report.Problems, fmt.Sprintf("unexpected object %q", n))
			continue
		}
		byChain[chain] = append(byChain[chain], n)
	}
	chains := make([]string, 0, len(byChain))
	for c := range byChain {
		chains = append(chains, c)
	}
	sort.Strings(chains)
	for _, c := range chains {
		cr, err := verifyChain(ctx, store, c, byChain[c], keys, visit)
		if err != nil {
			return Report{}, err
		}
		report.Chains = append(report.Chains, cr)
	}
	return report, nil
}

func verifyChain(ctx context.Context, store Store, chain string, names []string, keys map[string]ed25519.PublicKey,
	visit func(Entry)) (ChainReport, error) {
	cr := ChainReport{Chain: chain}
	problem := func(format string, args ...any) { cr.Problems = append(cr.Problems, fmt.Sprintf(format, args...)) }
	sort.Strings(names)

	var nextSeq uint64
	prev := ""
	var last *Entry
	for i, name := range names {
		if want := SegmentName(chain, uint64(i)); name != want {
			problem("segment %d: found %s, want %s (missing or extra segment)", i, name, want)
			return cr, nil // later numbering cannot be trusted
		}
		data, err := store.Get(ctx, name)
		if err != nil {
			return cr, fmt.Errorf("reading %s: %w", name, err)
		}
		var seg Segment
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&seg); err != nil {
			problem("%s: unreadable: %v", name, err)
			return cr, nil
		}
		cr.Segments++
		if seg.Chain != chain || seg.Index != uint64(i) {
			problem("%s: claims chain %q index %d", name, seg.Chain, seg.Index)
		}
		if len(seg.Entries) == 0 {
			problem("%s: has no entries", name)
			continue
		}
		key, ok := keys[seg.KeyID]
		head := seg.Entries[len(seg.Entries)-1].Hash
		switch {
		case !ok:
			problem("%s: signed by untrusted key %q", name, seg.KeyID)
		case !ed25519.Verify(key, SigningPayload(chain, uint64(i), head), seg.Signature):
			problem("%s: signature does not verify", name)
		}
		for j := range seg.Entries {
			e := seg.Entries[j]
			if e.Chain != chain {
				problem("%s: entry %d belongs to chain %q", name, e.Seq, e.Chain)
			}
			if e.Seq != nextSeq {
				problem("%s: entry seq %d, want %d", name, e.Seq, nextSeq)
			}
			if e.Prev != prev {
				problem("%s: entry %d does not link to the previous entry", name, e.Seq)
			}
			if h, err := computeHash(e); err != nil || h != e.Hash {
				problem("%s: entry %d hash does not match its content", name, e.Seq)
			}
			if nextSeq == 0 && e.Kind != KindChainStart {
				problem("%s: chain does not begin with %s", name, KindChainStart)
			}
			if last != nil && last.Kind == KindChainStop {
				problem("%s: entry %d follows %s", name, e.Seq, KindChainStop)
			}
			if cr.FirstTime == "" {
				cr.FirstTime = e.Time
			}
			cr.LastTime = e.Time
			cr.Entries++
			if visit != nil {
				visit(e)
			}
			nextSeq = e.Seq + 1
			prev = e.Hash
			last = &seg.Entries[j]
		}
	}
	cr.Stopped = last != nil && last.Kind == KindChainStop
	return cr, nil
}
