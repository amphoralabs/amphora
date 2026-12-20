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
	"sort"
	"strings"
	"time"
)

// Why a live period ended (LiveModel.EndedBy).
const (
	EndedReplaced      = "replaced"
	EndedReleaseFailed = "release failed"
	EndedDeleted       = "deleted"
	// EndedPhase is followed by the phase the deployment left Serving for.
	EndedPhase = "phase "
)

// Inventory is what the audit record shows ran: every period a version of
// a deployment served, and every pod the pod gate let in. It is only as
// trustworthy as Verification says.
type Inventory struct {
	GeneratedAt  time.Time   `json:"generatedAt"`
	Scope        ReportScope `json:"scope"`
	Verified     bool        `json:"verified"`
	Verification Report      `json:"verification"`
	Models       []LiveModel `json:"models"`
	GatedPods    []GatedPod  `json:"gatedPods"`
}

// LiveModel is one period a version of a deployment served: from its
// promotion until it was replaced, stopped or deleted (Until is empty while
// the record shows it still serving).
type LiveModel struct {
	Deployment       string `json:"deployment"`
	Pod              string `json:"pod"`
	Generation       string `json:"generation,omitempty"`
	Image            string `json:"image,omitempty"`
	ModelFilesDigest string `json:"modelFilesDigest,omitempty"`
	ModelSigner      string `json:"modelSigner,omitempty"`
	Node             string `json:"node,omitempty"`
	Region           string `json:"region,omitempty"`
	PackingMode      string `json:"packingMode,omitempty"`
	TenancyClass     string `json:"tenancyClass,omitempty"`
	From             string `json:"from"`
	Until            string `json:"until,omitempty"`
	EndedBy          string `json:"endedBy,omitempty"`
	// Tenants are the callers allowed to the deployment while this version
	// served (during a gradual rollout, both versions list them).
	Tenants []string `json:"tenants,omitempty"`
	// Chain and Seq locate the promotion in the record.
	Chain      string `json:"chain"`
	Seq        uint64 `json:"seq"`
	Unverified bool   `json:"unverified,omitempty"`
}

// GatedPod is a model server Amphora did not create that the pod gate let
// in. The record shows when it was admitted, not when it stopped.
type GatedPod struct {
	Pod              string   `json:"pod"`
	Owner            string   `json:"owner,omitempty"`
	Images           []string `json:"images,omitempty"`
	ModelFilesDigest string   `json:"modelFilesDigest,omitempty"`
	ModelSigner      string   `json:"modelSigner,omitempty"`
	Node             string   `json:"node,omitempty"`
	Admitted         string   `json:"admitted"`
	Chain            string   `json:"chain"`
	Seq              uint64   `json:"seq"`
	Unverified       bool     `json:"unverified,omitempty"`
}

// BuildInventory verifies the record in store with trusted keys and lists
// what ran in scope: a version counts when its live period overlaps
// [Since, Until). An error means the store could not be read; a record that
// fails verification still gives an inventory, with Verified false.
func BuildInventory(ctx context.Context, store Store, trusted []ed25519.PublicKey, scope ReportScope,
	now time.Time) (Inventory, error) {
	var entries []Entry
	verification, err := VerifyEach(ctx, store, trusted, func(e Entry) {
		if e.Kind != KindChainStart && e.Kind != KindChainStop {
			entries = append(entries, e)
		}
	})
	if err != nil {
		return Inventory{}, err
	}
	// Chains are read one after another; decisions apply in time order.
	sort.SliceStable(entries, func(i, j int) bool {
		return entryTime(entries[i].Time).Before(entryTime(entries[j].Time))
	})
	b := inventoryBuilder{scope: scope, open: map[string]*liveTally{}, signers: map[string]string{},
		pending: map[string]pendingReplace{}, gated: map[string]*GatedPod{}}
	for _, e := range entries {
		b.add(e)
	}
	return b.finish(verification, now), nil
}

type liveTally struct {
	LiveModel
	tenants map[string]struct{}
}

// pendingReplace is a promotion recorded before releases were marked
// complete: the version it replaced is taken to stop serving at the
// promotion, unless the release failed.
type pendingReplace struct {
	old  string
	time string
}

type inventoryBuilder struct {
	scope ReportScope
	// open holds live periods by "<deployment>|<pod>".
	open   map[string]*liveTally
	closed []*liveTally
	// signers holds the signer of a deployment pod's verified model files.
	signers map[string]string
	pending map[string]pendingReplace
	gated   map[string]*GatedPod
}

func podKey(subject, pod string) string { return subject + "|" + pod }

func (b *inventoryBuilder) add(e Entry) {
	d := e.Details
	switch {
	case e.Kind == KindDeploymentPhase && e.Decision == phaseServing && e.Reason == ReasonEvalGatePassed:
		b.promote(e)
	case e.Kind == KindDeploymentPhase:
		ended := EndedPhase + e.Decision
		if e.Decision == PhaseDeleted {
			ended = EndedDeleted
		}
		for k, t := range b.open {
			if t.Deployment == e.Subject {
				b.end(k, e.Time, ended)
			}
		}
	case e.Kind == KindDeploymentRelease && e.Decision == DecisionReleaseComplete:
		b.end(podKey(e.Subject, d[DetailReplaces]), e.Time, EndedReplaced)
	case e.Kind == KindDeploymentRelease && e.Decision == decisionFail:
		b.end(podKey(e.Subject, d[DetailCandidate]), e.Time, EndedReleaseFailed)
		delete(b.pending, podKey(e.Subject, d[DetailCandidate]))
	case e.Kind == KindModelFilesVerification && e.Decision == decisionPass:
		if d[DetailGeneration] != "" {
			b.signers[podKey(e.Subject, d[DetailPod])] = d[DetailModelSigner]
		} else if g := b.gated[e.Subject]; g != nil {
			g.ModelFilesDigest, g.ModelSigner, g.Node = d[DetailModelFilesDigest], d[DetailModelSigner], d[DetailNode]
		}
	case e.Kind == KindPodAdmission && e.Decision == decisionAllow:
		b.admit(e)
	case e.Kind == KindAccess && e.Decision == decisionAllow && e.Actor != "" && b.inWindow(e.Time):
		for _, t := range b.open {
			if t.Deployment == e.Subject {
				t.tenants[e.Actor] = struct{}{}
			}
		}
	}
}

func (b *inventoryBuilder) promote(e Entry) {
	d := e.Details
	key := podKey(e.Subject, d[DetailPod])
	b.end(key, e.Time, EndedReplaced) // the same pod promoted again starts a new period
	b.open[key] = &liveTally{LiveModel: LiveModel{Deployment: e.Subject, Pod: d[DetailPod],
		Generation: d[DetailGeneration], Image: d[DetailImage], ModelFilesDigest: d[DetailModelFilesDigest],
		ModelSigner: b.signers[key], Node: d[DetailNode], Region: d[DetailRegion], PackingMode: d[DetailPackingMode],
		TenancyClass: d[DetailTenancyClass], From: e.Time, Chain: e.Chain, Seq: e.Seq},
		tenants: map[string]struct{}{}}
	// Promotions that carry a region were recorded by a controller that
	// also records when a release completes; older ones did not.
	if _, current := d[DetailRegion]; !current && d[DetailReplaces] != "" {
		b.pending[key] = pendingReplace{old: d[DetailReplaces], time: e.Time}
	}
}

func (b *inventoryBuilder) end(key, at, why string) {
	t, ok := b.open[key]
	if !ok {
		return
	}
	delete(b.open, key)
	t.Until, t.EndedBy = at, why
	b.closed = append(b.closed, t)
}

func (b *inventoryBuilder) admit(e Entry) {
	g, ok := b.gated[e.Subject]
	if !ok {
		g = &GatedPod{Pod: e.Subject, Admitted: e.Time, Chain: e.Chain, Seq: e.Seq}
		b.gated[e.Subject] = g
	}
	g.Owner = e.Details["owner"]
	if imgs := e.Details["images"]; imgs != "" {
		g.Images = strings.Split(imgs, ",")
	}
}

// inWindow reports whether t falls in the scope's time bounds.
func (b *inventoryBuilder) inWindow(t string) bool {
	at := entryTime(t)
	return (b.scope.Since.IsZero() || !at.Before(b.scope.Since)) && (b.scope.Until.IsZero() || at.Before(b.scope.Until))
}

// inScope reports whether subject, live from from until until ("" for still
// live), falls in the scope.
func (b *inventoryBuilder) inScope(subject, from, until string) bool {
	if b.scope.Namespace != "" && !strings.HasPrefix(subject, b.scope.Namespace+"/") {
		return false
	}
	if b.scope.Deployment != "" && subject != b.scope.Deployment {
		return false
	}
	if !b.scope.Until.IsZero() && !entryTime(from).Before(b.scope.Until) {
		return false
	}
	return b.scope.Since.IsZero() || until == "" || entryTime(until).After(b.scope.Since)
}

func (b *inventoryBuilder) finish(v Report, now time.Time) Inventory {
	for key, p := range b.pending {
		subject, _, _ := strings.Cut(key, "|")
		b.end(podKey(subject, p.old), p.time, EndedReplaced)
	}
	failed := map[string]bool{}
	for _, c := range v.Chains {
		if len(c.Problems) > 0 {
			failed[c.Chain] = true
		}
	}
	inv := Inventory{GeneratedAt: now.UTC(), Scope: b.scope, Verified: v.OK(), Verification: v,
		Models: []LiveModel{}, GatedPods: []GatedPod{}}
	all := b.closed
	for _, t := range b.open {
		all = append(all, t)
	}
	for _, t := range all {
		if !b.inScope(t.Deployment, t.From, t.Until) {
			continue
		}
		for tenant := range t.tenants {
			t.Tenants = append(t.Tenants, tenant)
		}
		sort.Strings(t.Tenants)
		t.Unverified = failed[t.Chain]
		inv.Models = append(inv.Models, t.LiveModel)
	}
	sort.SliceStable(inv.Models, func(i, j int) bool {
		a, c := inv.Models[i], inv.Models[j]
		if a.Deployment != c.Deployment {
			return a.Deployment < c.Deployment
		}
		return entryTime(a.From).Before(entryTime(c.From))
	})
	for _, g := range b.gated {
		if !b.inScope(g.Pod, g.Admitted, "") {
			continue
		}
		g.Unverified = failed[g.Chain]
		inv.GatedPods = append(inv.GatedPods, *g)
	}
	sort.Slice(inv.GatedPods, func(i, j int) bool { return inv.GatedPods[i].Pod < inv.GatedPods[j].Pod })
	return inv
}
