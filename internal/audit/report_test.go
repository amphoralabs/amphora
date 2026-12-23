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
	"strings"
	"testing"
	"time"
)

const (
	otherSubject = "team-b/llm"
	gatedPod     = "team-a/server-0"
	imageV1      = "registry.example/llm@sha256:aaa"
	imageV2      = "registry.example/llm@sha256:bbb"
	controllerID = "controller"
	teamA        = "team-a"
	approverName = "alice"
	servingPod   = "llm-serve"
	candidatePod = "llm-serve-2"
	teamB        = "team-b"
)

// recordActivity writes one chain holding a deployment's whole life, as the
// controller, proxy and pod gate record it, into a fresh store.
func recordActivity(t *testing.T, priv ed25519.PrivateKey) DirStore {
	t.Helper()
	store := DirStore{Root: t.TempDir()}
	r, err := NewRecorder(Config{Chain: testChain, Key: priv, Store: store, MaxSegmentEntries: 4})
	if err != nil {
		t.Fatal(err)
	}
	md := func(gen, image string, d map[string]string) map[string]string {
		out := map[string]string{DetailGeneration: gen, DetailImage: image, "tenancyClass": "SingleTenant"}
		for k, v := range d {
			out[k] = v
		}
		return out
	}
	for _, ev := range []Event{
		{Kind: KindImageVerification, Subject: testSubject, Actor: controllerID, Decision: decisionPass,
			Reason: "SignatureVerified", Details: md("1", imageV1, nil)},
		{Kind: KindDeploymentPhase, Subject: testSubject, Actor: controllerID, Decision: phaseServing,
			Reason: ReasonEvalGatePassed, Details: md("1", imageV1, map[string]string{DetailPod: servingPod,
				DetailQuality: "CanariesPassed", DetailModelFilesDigest: "sha256:files"})},
		{Kind: KindDeploymentRelease, Subject: testSubject, Actor: controllerID, Decision: decisionStep,
			Reason: "RolloutInProgress", Details: md("2", imageV2, map[string]string{DetailCandidate: candidatePod,
				DetailPod: servingPod, DetailWeight: "10"})},
		{Kind: KindDeploymentRelease, Subject: testSubject, Actor: controllerID, Decision: decisionFail,
			Reason: "RolloutErrors", Details: md("2", imageV2, map[string]string{DetailCandidate: candidatePod,
				DetailPod: servingPod, DetailMessage: "3 of 20 requests | failed"})},
		{Kind: KindDeploymentApproval, Subject: testSubject, Actor: controllerID, Decision: decisionAllow,
			Details: md("2", imageV2, map[string]string{"evalFailures": "3", DetailApprovedBy: approverName})},
		{Kind: KindDeploymentPhase, Subject: testSubject, Actor: controllerID, Decision: "Warming",
			Details: md("2", imageV2, map[string]string{DetailFrom: "Scheduled"})},
		{Kind: KindDeploymentPhase, Subject: otherSubject, Actor: controllerID, Decision: phaseRejected,
			Details: md("1", imageV1, map[string]string{DetailMessage: "image verification: unsigned"})},
		{Kind: KindAccess, Subject: testSubject, Actor: teamA, Decision: decisionAllow,
			Details: map[string]string{DetailTenantSource: "certificate"}},
		{Kind: KindAccess, Subject: testSubject, Actor: teamA, Decision: decisionAllow,
			Details: map[string]string{DetailTenantSource: "asserted"}},
		{Kind: KindAccess, Subject: testSubject, Actor: teamA, Decision: decisionAllow,
			Details: map[string]string{DetailTenantSource: TenantSourceGatewayCertificate, DetailGateway: "gw"}},
		{Kind: KindAccess, Subject: testSubject, Actor: teamB, Decision: decisionDeny, Reason: "forbidden"},
		{Kind: KindPodAdmission, Subject: gatedPod, Decision: decisionAllow},
		{Kind: KindPodAdmission, Subject: "team-a/rogue", Decision: decisionDeny, Reason: "ImageUnverified",
			Details: map[string]string{"user": "alice", DetailMessage: "image is not signed"}},
		{Kind: KindModelFilesVerification, Subject: gatedPod, Decision: decisionPass,
			Details: map[string]string{DetailModelFilesDigest: "sha256:x"}},
		{Kind: KindModelFilesVerification, Subject: gatedPod, Decision: "refuse", Reason: "ModelFilesRefused",
			Details: map[string]string{DetailMessage: "file changed after signing"}},
	} {
		if err := r.Record(ev); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	return store
}

func buildReport(t *testing.T, store Store, pub ed25519.PublicKey, scope ReportScope) ActivityReport {
	t.Helper()
	r, err := BuildReport(context.Background(), store, []ed25519.PublicKey{pub}, scope, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestReportSummarisesTheRecord(t *testing.T) {
	priv, pub := newKey(t)
	r := buildReport(t, recordActivity(t, priv), pub, ReportScope{})
	if !r.Verified || r.Entries != 15 {
		t.Fatalf("verified=%v entries=%d, want a verified record of 15 entries", r.Verified, r.Entries)
	}
	if len(r.Deployments) != 2 || r.Deployments[0].Deployment != testSubject {
		t.Fatalf("deployments %+v", r.Deployments)
	}
	d := r.Deployments[0]
	if d.Promotions != 1 || d.Stopped != 1 || d.Approvals != 1 || len(d.Events) != 6 {
		t.Fatalf("history %+v", d)
	}
	whats := make([]string, 0, len(d.Events))
	for _, e := range d.Events {
		whats = append(whats, e.What)
	}
	want := []string{WhatVerified, WhatPromoted, WhatTrafficShare, WhatRolledBack, WhatApproved, WhatPhase}
	if strings.Join(whats, ",") != strings.Join(want, ",") {
		t.Errorf("events %v, want %v", whats, want)
	}
	if s := d.Events[1].Summary; !strings.Contains(s, "llm-serve took traffic") ||
		!strings.Contains(s, "sha256:files") {
		t.Errorf("promotion summary %q", s)
	}
	if e := d.Events[4]; e.ApprovedBy != approverName || e.Summary != "alice approved a retry after 3 failed attempts" {
		t.Errorf("approval does not name its account: %+v", e)
	}
	if d.Events[3].Generation != "2" || d.Events[3].Image != imageV2 {
		t.Errorf("rollback names its version: %+v", d.Events[3])
	}
	if r.Deployments[1].Events[0].What != WhatRejected {
		t.Errorf("other deployment %+v", r.Deployments[1])
	}

	if len(r.Access) != 1 {
		t.Fatalf("access %+v", r.Access)
	}
	a := r.Access[0]
	if a.Allowed != 3 || a.Denied["forbidden"] != 1 || strings.Join(a.Tenants, ",") != teamA ||
		a.AssertedTenant != 1 {
		t.Errorf("access %+v", a)
	}
	p := r.PodAdmissions
	if p.Allowed != 1 || p.Refused != 1 || p.ModelFilesPassed != 1 || len(p.Events) != 2 {
		t.Errorf("pods %+v", p)
	}
}

func TestReportScope(t *testing.T) {
	priv, pub := newKey(t)
	store := recordActivity(t, priv)
	if r := buildReport(t, store, pub, ReportScope{Namespace: teamB}); r.Entries != 1 ||
		len(r.Deployments) != 1 || len(r.Access) != 0 {
		t.Errorf("namespace team-b: %d entries, %+v", r.Entries, r.Deployments)
	}
	if r := buildReport(t, store, pub, ReportScope{Deployment: testSubject}); len(r.Deployments) != 1 ||
		len(r.Access) != 1 || r.PodAdmissions.Allowed != 0 {
		t.Errorf("deployment scope: %+v", r)
	}
	if r := buildReport(t, store, pub, ReportScope{Since: time.Now().Add(time.Hour)}); r.Entries != 0 {
		t.Errorf("future since: %d entries", r.Entries)
	}
	if r := buildReport(t, store, pub, ReportScope{Until: time.Now().Add(-time.Hour)}); r.Entries != 0 {
		t.Errorf("past until: %d entries", r.Entries)
	}
}

// A report never presents a record that does not verify as trustworthy.
func TestReportOnTamperedRecord(t *testing.T) {
	priv, pub := newKey(t)
	store := recordActivity(t, priv)
	rewrite(t, store, 0, func(s *Segment) { s.Entries[2].Decision = "fail" })
	r := buildReport(t, store, pub, ReportScope{})
	if r.Verified {
		t.Fatal("a tampered record verified")
	}
	for _, e := range r.Deployments[0].Events {
		if !e.Unverified {
			t.Errorf("event %+v from a chain that failed is not marked unverified", e)
		}
	}
	var md bytes.Buffer
	if err := WriteMarkdown(&md, r); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(md.String(), "**FAILED.**") || !strings.Contains(md.String(), "(*unverified*)") {
		t.Errorf("markdown does not say the record failed:\n%s", md.String())
	}
}

func TestReportMarkdown(t *testing.T) {
	priv, pub := newKey(t)
	r := buildReport(t, recordActivity(t, priv), pub, ReportScope{Namespace: teamA})
	var md bytes.Buffer
	if err := WriteMarkdown(&md, r); err != nil {
		t.Fatal(err)
	}
	out := md.String()
	for _, want := range []string{"**Verified.**", "namespace team-a", "### " + testSubject,
		"| " + testSubject + " | 1 | 1 | 1 |", "3 of 20 requests \\| failed", "1 pods allowed, 1 refused",
		"requested by alice: image is not signed"} {
		if !strings.Contains(out, want) {
			t.Errorf("markdown lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, otherSubject) {
		t.Error("another namespace's deployment is in the report")
	}
}

func TestReportOrdersEventsByTime(t *testing.T) {
	b := newReportBuilder(ReportScope{})
	for _, tm := range []string{"2026-01-01T00:00:00.8Z", "2026-01-01T00:00:00.81Z", "2026-01-01T00:00:00.1Z"} {
		b.add(Entry{Chain: testChain, Time: tm, Event: Event{Kind: KindDeploymentApproval, Subject: testSubject}})
	}
	evs := b.finish(Report{}, time.Now()).Deployments[0].Events
	if evs[0].Time != "2026-01-01T00:00:00.1Z" || evs[2].Time != "2026-01-01T00:00:00.81Z" {
		t.Errorf("order %v %v %v", evs[0].Time, evs[1].Time, evs[2].Time)
	}
}

func TestModelFilesSummaryNamesSigner(t *testing.T) {
	e := Entry{Event: Event{Kind: KindModelFilesVerification, Decision: decisionPass,
		Details: map[string]string{DetailModelFilesDigest: "sha256:x"}}}
	if got := modelFilesSummary(e); got != "model files sha256:x" {
		t.Fatalf("without signer: %q", got)
	}
	e.Details[DetailModelSigner] = "keyless ci@example.com (https://issuer.example)"
	if got, want := modelFilesSummary(e), "model files sha256:x, signed by keyless ci@example.com "+
		"(https://issuer.example)"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestModelFilesSummaryNamesAllowedCodeFiles(t *testing.T) {
	const digest = "sha256:code"
	e := Entry{Event: Event{Kind: KindModelFilesVerification, Decision: decisionPass,
		Details: map[string]string{DetailModelFilesDigest: digest, DetailModelCodeFiles: "2"}}}
	if got, want := modelFilesSummary(e), "model files "+digest+", with 2 Python files the operator allows to run"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestReportShowsACompletedRelease(t *testing.T) {
	priv, pub := newKey(t)
	store := DirStore{Root: t.TempDir()}
	r, err := NewRecorder(Config{Chain: testChain, Key: priv, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Record(Event{Kind: KindDeploymentRelease, Subject: testSubject, Decision: DecisionReleaseComplete,
		Reason: "Released", Details: map[string]string{DetailPod: candidatePod, DetailReplaces: servingPod}}); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	rep := buildReport(t, store, pub, ReportScope{})
	if len(rep.Deployments) != 1 || len(rep.Deployments[0].Events) != 1 {
		t.Fatalf("deployments %+v", rep.Deployments)
	}
	e := rep.Deployments[0].Events[0]
	if e.What != WhatReleased || e.Summary != "pod llm-serve-2 serves all requests; llm-serve stopped serving" {
		t.Errorf("event %+v", e)
	}
}

func TestReportCountsTokenTenantsAsVerified(t *testing.T) {
	priv, pub := newKey(t)
	store := DirStore{Root: t.TempDir()}
	r, err := NewRecorder(Config{Chain: testChain, Key: priv, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	for _, src := range []string{TenantSourceOIDC, TenantSourceAsserted} {
		if err := r.Record(Event{Kind: KindAccess, Subject: testSubject, Actor: teamA, Decision: decisionAllow,
			Details: map[string]string{DetailTenantSource: src}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	rep := buildReport(t, store, pub, ReportScope{})
	if len(rep.Access) != 1 || rep.Access[0].Allowed != 2 || rep.Access[0].AssertedTenant != 1 {
		t.Errorf("access %+v, want 2 allowed and only the header one counted as asserted", rep.Access)
	}
}
