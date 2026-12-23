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
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
	"github.com/amphoralabs/amphora/internal/audit"
)

// EventRecorderName is the component name on the Kubernetes Events the
// controller emits.
const EventRecorderName = "amphora-controller"

// eventMessageMax caps an Event's message.
const eventMessageMax = 1000

// auditDecisionFail is a release candidate failing its gate.
const auditDecisionFail = "fail"

// Event reasons that differ from the audit entry's reason.
const (
	eventReasonPromoted           = "Promoted"
	eventReasonPromotionWithheld  = "PromotionWithheld"
	eventReasonPromotionApproved  = "PromotionApproved"
	eventReasonImageVerified      = "ImageVerified"
	eventReasonModelFilesVerified = "ModelFilesVerified"
	eventReasonRolloutStep        = "RolloutStep"
	eventReasonReleaseFailed      = "ReleaseFailed"
)

// eventDetails are the audit details copied into an Event's message, in order.
var eventDetails = []string{
	auditDetailPod, auditDetailCandidate, auditDetailWeight, auditDetailModelSigner, auditDetailApprovedBy,
	auditDetailMessage,
}

// emitEvent mirrors a decision about md as a Kubernetes Event, so
// `kubectl describe` and `kubectl get events` show it. It is informational
// only: Events are sent in the background, may be dropped, and never take
// the place of the audit record. A nil recorder emits nothing.
func emitEvent(rec record.EventRecorder, md *amphorav1beta1.ModelDeployment, ev audit.Event) {
	if rec == nil || md == nil {
		return
	}
	eventType, reason, message := eventFor(ev)
	rec.Event(md, eventType, reason, message)
}

// eventFor returns the type, reason and message of the Event for ev.
func eventFor(ev audit.Event) (eventType, reason, message string) {
	eventType = corev1.EventTypeNormal
	if isWarning(ev) {
		eventType = corev1.EventTypeWarning
	}
	reason = eventReason(ev)
	head := fmt.Sprintf("%s: %s", ev.Kind, ev.Decision)
	if ev.Reason != "" && ev.Reason != reason {
		head += " (" + ev.Reason + ")"
	}
	parts := []string{head}
	for _, k := range eventDetails {
		if v := ev.Details[k]; v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	return eventType, reason, truncate(strings.Join(parts, ", "), eventMessageMax)
}

func isWarning(ev audit.Event) bool {
	switch ev.Decision {
	case auditDecisionRefuse, auditDecisionFail, auditDecisionError,
		PhaseRolledBack, PhasePromotionPaused, PhaseRejected:
		return true
	}
	return ev.Reason == reasonAuditUnavailable
}

func eventReason(ev audit.Event) string {
	switch {
	case ev.Kind == auditKindPhase && ev.Reason == reasonAuditUnavailable:
		return eventReasonPromotionWithheld
	case ev.Kind == auditKindPhase && ev.Decision == PhaseServing:
		return eventReasonPromoted
	case ev.Kind == auditKindPhase:
		return ev.Decision
	case ev.Kind == auditKindApproval:
		return eventReasonPromotionApproved
	case ev.Kind == auditKindImage && ev.Decision == auditDecisionPass:
		return eventReasonImageVerified
	case ev.Kind == auditKindModelFiles && ev.Decision == auditDecisionPass:
		return eventReasonModelFilesVerified
	case ev.Kind == auditKindRelease && ev.Decision == auditDecisionRolloutStep:
		return eventReasonRolloutStep
	case ev.Kind == auditKindRelease && ev.Decision == auditDecisionFail:
		return eventReasonReleaseFailed
	case ev.Reason != "":
		return ev.Reason
	}
	return ev.Decision
}
