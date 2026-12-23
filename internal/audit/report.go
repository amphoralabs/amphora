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
	"fmt"
	"sort"
	"strings"
	"time"
)

// What a deployment event in an activity report was.
const (
	WhatPromoted     = "promoted"
	WhatRolledBack   = "rolled back"
	WhatRejected     = "rejected"
	WhatPaused       = "paused"
	WhatApproved     = "approved"
	WhatTrafficShare = "traffic share"
	WhatReleased     = "released"
	WhatVerified     = "verified"
	WhatRefused      = "refused"
	WhatError        = "error"
	WhatPhase        = "phase"
)

// Phases of a ModelDeployment that refuse or stop a version.
const (
	phaseServing         = "Serving"
	phaseRolledBack      = "RolledBack"
	phaseRejected        = "Rejected"
	phasePromotionPaused = "PromotionPaused"

	decisionAllow = "allow"
	decisionPass  = "pass"
	decisionFail  = "fail"
	decisionStep  = "step"
	decisionDeny  = "deny"
)

// ReportScope limits an activity report.
type ReportScope struct {
	// Namespace keeps only what concerns this namespace.
	Namespace string `json:"namespace,omitempty"`
	// Deployment keeps only this deployment ("<namespace>/<name>") and the
	// requests to it.
	Deployment string `json:"deployment,omitempty"`
	// Since and Until bound entry times (Since inclusive, Until exclusive);
	// zero is unbounded.
	Since time.Time `json:"since,omitzero"`
	Until time.Time `json:"until,omitzero"`
}

// ActivityReport is what the audit record shows for a scope: every
// decision about each deployment, a summary of requests per model, and the
// pod gate's decisions. It is only as trustworthy as Verification says.
type ActivityReport struct {
	GeneratedAt time.Time   `json:"generatedAt"`
	Scope       ReportScope `json:"scope"`
	// Verified is true when every chain of the record verified. Otherwise
	// Verification lists the problems, and events from chains with
	// problems are marked Unverified.
	Verified     bool   `json:"verified"`
	Verification Report `json:"verification"`
	// Entries is how many entries fell in the scope.
	Entries       int                 `json:"entries"`
	Deployments   []DeploymentHistory `json:"deployments"`
	Access        []AccessSummary     `json:"access"`
	PodAdmissions PodSummary          `json:"podAdmissions"`
}

// DeploymentHistory is every recorded decision about one deployment, in time
// order.
type DeploymentHistory struct {
	Deployment string `json:"deployment"`
	Promotions int    `json:"promotions"`
	// Stopped counts versions refused, rolled back or paused.
	Stopped   int           `json:"stopped"`
	Approvals int           `json:"approvals"`
	Events    []ReportEvent `json:"events"`
}

// ReportEvent is one decision in a report.
type ReportEvent struct {
	Time       string `json:"time"`
	Subject    string `json:"subject"`
	What       string `json:"what"`
	Kind       string `json:"kind"`
	Decision   string `json:"decision,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Generation string `json:"generation,omitempty"`
	Image      string `json:"image,omitempty"`
	Summary    string `json:"summary,omitempty"`
	// ApprovedBy is the account that approved a paused promotion.
	ApprovedBy string `json:"approvedBy,omitempty"`
	// Chain and Seq locate the entry in the record.
	Chain string `json:"chain"`
	Seq   uint64 `json:"seq"`
	// Unverified is set when the entry's chain failed verification.
	Unverified bool `json:"unverified,omitempty"`
}

// AccessSummary counts the proxy's request decisions for one model.
type AccessSummary struct {
	Model   string         `json:"model"`
	Allowed int            `json:"allowed"`
	Denied  map[string]int `json:"denied,omitempty"`
	// Tenants are the distinct callers allowed in.
	Tenants []string `json:"tenants,omitempty"`
	// AssertedTenant counts requests whose tenant was only the client's
	// header, not a verified certificate.
	AssertedTenant int `json:"assertedTenant,omitempty"`
}

// PodSummary is the pod gate's decisions: counts, and every refusal or
// failed model file check in full.
type PodSummary struct {
	Allowed int `json:"allowed"`
	Refused int `json:"refused"`
	// ModelFilesPassed counts passed model file checks of gated pods.
	ModelFilesPassed int           `json:"modelFilesPassed"`
	Events           []ReportEvent `json:"events"`
}

// BuildReport verifies the record in store with trusted keys and reports
// the activity in scope. An error means the store could not be read; a
// record that fails verification still gives a report, with Verified false.
func BuildReport(ctx context.Context, store Store, trusted []ed25519.PublicKey, scope ReportScope,
	now time.Time) (ActivityReport, error) {
	b := newReportBuilder(scope)
	verification, err := VerifyEach(ctx, store, trusted, b.add)
	if err != nil {
		return ActivityReport{}, err
	}
	return b.finish(verification, now), nil
}

type reportBuilder struct {
	scope       ReportScope
	entries     int
	deployments map[string]*DeploymentHistory
	access      map[string]*accessTally
	pods        PodSummary
}

type accessTally struct {
	AccessSummary
	tenants map[string]struct{}
}

func newReportBuilder(scope ReportScope) *reportBuilder {
	return &reportBuilder{scope: scope, deployments: map[string]*DeploymentHistory{},
		access: map[string]*accessTally{}}
}

// entryTime parses an entry's time; an unparsable one sorts first.
func entryTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

// inScope reports whether e concerns the scope. Subjects are
// "<namespace>/<name>" for deployments, models and pods alike.
func (b *reportBuilder) inScope(e Entry) bool {
	if t, err := time.Parse(time.RFC3339Nano, e.Time); err == nil {
		if !b.scope.Since.IsZero() && t.Before(b.scope.Since) {
			return false
		}
		if !b.scope.Until.IsZero() && !t.Before(b.scope.Until) {
			return false
		}
	}
	if b.scope.Namespace != "" && !strings.HasPrefix(e.Subject, b.scope.Namespace+"/") {
		return false
	}
	if b.scope.Deployment != "" && e.Subject != b.scope.Deployment {
		return false
	}
	return true
}

func (b *reportBuilder) add(e Entry) {
	switch e.Kind {
	case KindChainStart, KindChainStop:
		return
	}
	if !b.inScope(e) {
		return
	}
	b.entries++
	switch {
	case e.Kind == KindAccess:
		b.addAccess(e)
	case e.Kind == KindPodAdmission:
		b.addPod(e)
	case e.Kind == KindModelFilesVerification && e.Details[DetailGeneration] == "":
		// A pod the pod gate gave a model file check, not a deployment.
		if e.Decision == decisionPass {
			b.pods.ModelFilesPassed++
			return
		}
		b.pods.Events = append(b.pods.Events, event(e, whatFor(e), modelFilesSummary(e)))
	default:
		b.addDeployment(e)
	}
}

func (b *reportBuilder) addAccess(e Entry) {
	t, ok := b.access[e.Subject]
	if !ok {
		t = &accessTally{AccessSummary: AccessSummary{Model: e.Subject, Denied: map[string]int{}},
			tenants: map[string]struct{}{}}
		b.access[e.Subject] = t
	}
	if e.Decision != decisionAllow {
		t.Denied[e.Reason]++
		return
	}
	t.Allowed++
	if e.Actor != "" {
		t.tenants[e.Actor] = struct{}{}
	}
	if src := e.Details[DetailTenantSource]; src != TenantSourceCertificate && src != TenantSourceGatewayCertificate &&
		src != TenantSourceOIDC {
		t.AssertedTenant++
	}
}

func (b *reportBuilder) addPod(e Entry) {
	if e.Decision == decisionAllow {
		b.pods.Allowed++
		return
	}
	b.pods.Refused++
	summary := e.Details[DetailMessage]
	if user := e.Details["user"]; user != "" {
		summary = fmt.Sprintf("requested by %s: %s", user, summary)
	}
	b.pods.Events = append(b.pods.Events, event(e, WhatRefused, summary))
}

func (b *reportBuilder) addDeployment(e Entry) {
	what := whatFor(e)
	if what == "" {
		return // not a decision this report covers
	}
	d, ok := b.deployments[e.Subject]
	if !ok {
		d = &DeploymentHistory{Deployment: e.Subject}
		b.deployments[e.Subject] = d
	}
	switch what {
	case WhatPromoted:
		d.Promotions++
	case WhatRolledBack, WhatRejected, WhatPaused, WhatRefused:
		d.Stopped++
	case WhatApproved:
		d.Approvals++
	}
	d.Events = append(d.Events, event(e, what, summaryFor(e, what)))
}

// whatFor classifies a deployment's entry ("" for kinds it does not know).
func whatFor(e Entry) string {
	switch e.Kind {
	case KindDeploymentPhase:
		switch {
		case e.Decision == phaseServing && e.Reason == ReasonEvalGatePassed:
			return WhatPromoted
		case e.Decision == phaseRolledBack:
			return WhatRolledBack
		case e.Decision == phaseRejected:
			return WhatRejected
		case e.Decision == phasePromotionPaused:
			return WhatPaused
		}
		return WhatPhase
	case KindDeploymentRelease:
		switch e.Decision {
		case decisionFail:
			return WhatRolledBack
		case decisionStep:
			return WhatTrafficShare
		case DecisionReleaseComplete:
			return WhatReleased
		}
		return WhatPhase
	case KindDeploymentApproval:
		return WhatApproved
	case KindImageVerification, KindModelFilesVerification:
		switch e.Decision {
		case decisionPass:
			return WhatVerified
		case decisionFail, decisionDeny, "refuse":
			return WhatRefused
		}
		return WhatError
	}
	return ""
}

func summaryFor(e Entry, what string) string {
	d := e.Details
	switch {
	case what == WhatPromoted:
		parts := []string{"pod " + d[DetailPod] + " took traffic"}
		if r := d[DetailReplaces]; r != "" {
			parts[0] += ", replacing " + r
		}
		if q := d[DetailQuality]; q != "" {
			parts = append(parts, "quality: "+q)
		}
		if c := d[DetailChecker]; c != "" {
			parts = append(parts, fmt.Sprintf("checker %s: %s", c, d[DetailCheckerSummary]))
		}
		if m := d[DetailModelFilesDigest]; m != "" {
			parts = append(parts, "model files "+m)
		}
		return strings.Join(parts, "; ")
	case e.Kind == KindDeploymentRelease && what == WhatRolledBack:
		return fmt.Sprintf("new version %s removed (%s: %s); %s kept serving", d[DetailCandidate], e.Reason,
			d[DetailMessage], d[DetailPod])
	case what == WhatTrafficShare:
		return fmt.Sprintf("new version %s receives %s%% of requests; %s serves the rest", d[DetailCandidate],
			d[DetailWeight], d[DetailPod])
	case what == WhatReleased:
		return fmt.Sprintf("pod %s serves all requests; %s stopped serving", d[DetailPod], d[DetailReplaces])
	case what == WhatApproved:
		who := d[DetailApprovedBy]
		if who == "" {
			who = "an operator (account not recorded)"
		}
		return who + " approved a retry after " + d["evalFailures"] + " failed attempts"
	case e.Kind == KindImageVerification:
		return "image signature: " + e.Reason
	case e.Kind == KindModelFilesVerification:
		return modelFilesSummary(e)
	case what == WhatPhase:
		s := fmt.Sprintf("%s -> %s", d[DetailFrom], e.Decision)
		if m := d[DetailMessage]; m != "" {
			s += ": " + m
		}
		return s
	}
	return d[DetailMessage]
}

func modelFilesSummary(e Entry) string {
	if dg := e.Details[DetailModelFilesDigest]; dg != "" {
		s := "model files " + dg
		if signer := e.Details[DetailModelSigner]; signer != "" {
			s += ", signed by " + signer
		}
		if n := e.Details[DetailModelCodeFiles]; n != "" {
			s += ", with " + n + " Python files the operator allows to run"
		}
		return s
	}
	if m := e.Details[DetailMessage]; m != "" {
		return e.Reason + ": " + m
	}
	return e.Reason
}

func event(e Entry, what, summary string) ReportEvent {
	return ReportEvent{Time: e.Time, Subject: e.Subject, What: what, Kind: e.Kind, Decision: e.Decision,
		Reason: e.Reason, Generation: e.Details[DetailGeneration], Image: e.Details[DetailImage], Summary: summary,
		ApprovedBy: e.Details[DetailApprovedBy], Chain: e.Chain, Seq: e.Seq}
}

func (b *reportBuilder) finish(v Report, now time.Time) ActivityReport {
	failed := map[string]bool{}
	for _, c := range v.Chains {
		if len(c.Problems) > 0 {
			failed[c.Chain] = true
		}
	}
	mark := func(evs []ReportEvent) {
		for i := range evs {
			evs[i].Unverified = failed[evs[i].Chain]
		}
		// By time, not text: recorded times drop trailing zeros, so
		// ".8Z" would sort after ".81Z".
		sort.SliceStable(evs, func(i, j int) bool { return entryTime(evs[i].Time).Before(entryTime(evs[j].Time)) })
	}
	r := ActivityReport{GeneratedAt: now.UTC(), Scope: b.scope, Verified: v.OK(), Verification: v,
		Entries: b.entries, Deployments: []DeploymentHistory{}, Access: []AccessSummary{}, PodAdmissions: b.pods}
	for _, d := range b.deployments {
		mark(d.Events)
		r.Deployments = append(r.Deployments, *d)
	}
	sort.Slice(r.Deployments, func(i, j int) bool { return r.Deployments[i].Deployment < r.Deployments[j].Deployment })
	for _, t := range b.access {
		for tenant := range t.tenants {
			t.Tenants = append(t.Tenants, tenant)
		}
		sort.Strings(t.Tenants)
		r.Access = append(r.Access, t.AccessSummary)
	}
	sort.Slice(r.Access, func(i, j int) bool { return r.Access[i].Model < r.Access[j].Model })
	if r.PodAdmissions.Events == nil {
		r.PodAdmissions.Events = []ReportEvent{}
	}
	mark(r.PodAdmissions.Events)
	return r
}
