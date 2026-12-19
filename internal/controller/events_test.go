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

package controller

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"

	amphorav1alpha1 "github.com/ramin-fazli/amphora/api/v1alpha1"
	"github.com/ramin-fazli/amphora/internal/audit"
)

func TestEventFor(t *testing.T) {
	ev := func(kind, decision, reason string, details map[string]string) audit.Event {
		return audit.Event{Kind: kind, Decision: decision, Reason: reason, Details: details}
	}
	cases := []struct {
		name       string
		ev         audit.Event
		wantType   string
		wantReason string
	}{
		{"promotion", ev(auditKindPhase, PhaseServing, audit.ReasonEvalGatePassed, nil),
			corev1.EventTypeNormal, eventReasonPromoted},
		{"withheld promotion", ev(auditKindPhase, PhaseWarming, reasonAuditUnavailable, nil),
			corev1.EventTypeWarning, eventReasonPromotionWithheld},
		{"warming", ev(auditKindPhase, PhaseWarming, "", nil), corev1.EventTypeNormal, PhaseWarming},
		{"rolled back", ev(auditKindPhase, PhaseRolledBack, "", nil), corev1.EventTypeWarning, PhaseRolledBack},
		{"paused", ev(auditKindPhase, PhasePromotionPaused, "", nil),
			corev1.EventTypeWarning, PhasePromotionPaused},
		{"rejected", ev(auditKindPhase, PhaseRejected, "", nil), corev1.EventTypeWarning, PhaseRejected},
		{"approval", ev(auditKindApproval, "allow", approvePromotionAnnotation, nil),
			corev1.EventTypeNormal, eventReasonPromotionApproved},
		{"image verified", ev(auditKindImage, auditDecisionPass, reasonSignatureVerified, nil),
			corev1.EventTypeNormal, eventReasonImageVerified},
		{"model files verified", ev(auditKindModelFiles, auditDecisionPass, reasonModelFilesVerified, nil),
			corev1.EventTypeNormal, eventReasonModelFilesVerified},
		{"model files refused", ev(auditKindModelFiles, auditDecisionRefuse, reasonModelFilesRefused, nil),
			corev1.EventTypeWarning, reasonModelFilesRefused},
		{"release failed", ev(auditKindRelease, auditDecisionFail, reasonRolloutErrors, nil),
			corev1.EventTypeWarning, eventReasonReleaseFailed},
		{"rollout step", ev(auditKindRelease, auditDecisionRolloutStep, reasonRolloutInProgress, nil),
			corev1.EventTypeNormal, eventReasonRolloutStep},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotType, gotReason, _ := eventFor(tc.ev)
			if gotType != tc.wantType || gotReason != tc.wantReason {
				t.Errorf("eventFor = %s %s, want %s %s", gotType, gotReason, tc.wantType, tc.wantReason)
			}
		})
	}
}

func TestEventMessage(t *testing.T) {
	_, _, msg := eventFor(audit.Event{
		Kind: auditKindRelease, Decision: auditDecisionRolloutStep, Reason: reasonRolloutInProgress,
		Details: map[string]string{
			auditDetailPod: "m-serve", auditDetailCandidate: "m-serve-2", auditDetailWeight: "25",
			auditDetailImage: "not-copied", auditDetailNode: "not-copied",
		},
	})
	want := "deployment.release: step (RolloutInProgress), pod=m-serve, candidate=m-serve-2, weight=25"
	if msg != want {
		t.Errorf("message = %q, want %q", msg, want)
	}
	_, _, long := eventFor(audit.Event{Kind: auditKindPhase, Decision: PhaseRejected,
		Details: map[string]string{auditDetailMessage: strings.Repeat("x", 4*eventMessageMax)}})
	if len(long) > eventMessageMax+len("...") {
		t.Errorf("message not capped: %d bytes", len(long))
	}
}

func TestEmitEventWithoutRecorder(t *testing.T) {
	md := &amphorav1alpha1.ModelDeployment{}
	emitEvent(nil, md, audit.Event{Kind: auditKindPhase, Decision: PhaseServing}) // must not panic

	rec := record.NewFakeRecorder(1)
	emitEvent(rec, md, audit.Event{Kind: auditKindPhase, Decision: PhaseRejected})
	if got := <-rec.Events; !strings.HasPrefix(got, corev1.EventTypeWarning+" "+PhaseRejected+" ") {
		t.Errorf("event = %q", got)
	}
}
