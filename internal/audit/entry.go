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

// Package audit keeps a tamper-evident record of Amphora's gate decisions.
//
// A writer (one per process) appends entries to a chain: every entry carries
// the SHA-256 hash of the previous one, so editing, removing or reordering an
// entry breaks every hash after it. Entries are sealed into numbered segments,
// and each segment is signed (Ed25519) over the hash of its last entry, which
// commits to the whole chain up to that point. Segments are written create-only
// to a Store; with object storage under a retention lock they cannot be
// changed or deleted either. Verify checks all of it independently.
//
// Entries hold decision metadata only (who, what, when, outcome), never
// request or response content.
package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// Kinds that delimit a chain. A chain starts with KindChainStart and, when its
// writer shuts down cleanly, ends with KindChainStop.
const (
	KindChainStart = "chain.start"
	KindChainStop  = "chain.stop"
)

// Event is what a caller records: the decision, without chain bookkeeping.
type Event struct {
	// Kind names the decision, e.g. "image.verification" or "access".
	Kind string `json:"kind"`
	// Subject is what the decision is about, e.g. "<namespace>/<name>".
	Subject string `json:"subject,omitempty"`
	// Actor is who caused it, e.g. the verified tenant of a request.
	Actor string `json:"actor,omitempty"`
	// Decision is the outcome, e.g. "allow", "deny", "pass", "fail".
	Decision string `json:"decision,omitempty"`
	// Reason is a short machine-readable cause.
	Reason string `json:"reason,omitempty"`
	// Details holds further metadata. Never put request content here.
	Details map[string]string `json:"details,omitempty"`
}

// Entry is one link of a chain.
type Entry struct {
	Chain string `json:"chain"`
	Seq   uint64 `json:"seq"`
	// Time is RFC 3339 with nanoseconds, UTC.
	Time string `json:"time"`
	Event
	// Prev is the hash of the previous entry; empty for the first.
	Prev string `json:"prev"`
	// Hash is the SHA-256 (hex) of the entry's canonical encoding without Hash.
	Hash string `json:"hash"`
}

// computeHash returns the hash e should carry. The encoding is encoding/json
// of the entry with Hash cleared: field order is fixed by the struct and map
// keys are sorted, so the same entry always encodes to the same bytes.
func computeHash(e Entry) (string, error) {
	e.Hash = ""
	b, err := json.Marshal(e)
	if err != nil {
		return "", fmt.Errorf("encoding entry %d: %w", e.Seq, err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// Segment is a signed batch of consecutive entries of one chain.
type Segment struct {
	Chain string `json:"chain"`
	// Index numbers the chain's segments from 0 without gaps.
	Index   uint64  `json:"index"`
	Entries []Entry `json:"entries"`
	// KeyID names the public key that verifies Signature.
	KeyID string `json:"keyID"`
	// Signature is Ed25519 over SigningPayload(Chain, Index, last entry hash).
	Signature []byte `json:"signature"`
}

// SigningPayload is what a segment's signature covers. The last entry's hash
// commits to every earlier entry of the chain.
func SigningPayload(chain string, index uint64, head string) []byte {
	return fmt.Appendf(nil, "amphora-audit-v1\n%s\n%d\n%s\n", chain, index, head)
}

// SegmentName is the store object name of a chain's segment: segments of a
// chain list together and in order.
func SegmentName(chain string, index uint64) string {
	return fmt.Sprintf("%s/%012d.json", chain, index)
}
