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
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
	"github.com/amphoralabs/amphora/internal/audit"
)

// DecisionRecorder receives the controller's decisions for the audit record
// (internal/audit). *audit.Recorder implements it.
type DecisionRecorder interface {
	// Record queues an entry; it fails only when the queue is full or closed.
	Record(ev audit.Event) error
	// Flush writes every queued entry to the store.
	Flush(ctx context.Context) error
}

// Audit entry kinds the controller writes.
const (
	// auditKindPhase is a deployment's phase change. Decision is the new
	// phase; a change to Serving is a promotion and is written to the store
	// before traffic may reach the pod.
	auditKindPhase = audit.KindDeploymentPhase
	// auditKindApproval is an operator's approve-promotion annotation being
	// consumed after the eval gate paused promotion.
	auditKindApproval = audit.KindDeploymentApproval
	// auditKindImage is a model image passing signature verification.
	auditKindImage = audit.KindImageVerification
	// auditKindModelFiles is a pod's model files passing or failing
	// signature verification.
	auditKindModelFiles = audit.KindModelFilesVerification

	auditActorController = "controller"

	// auditFlushTimeout bounds the synchronous write of a promotion.
	auditFlushTimeout = 10 * time.Second
	// auditRetryInterval is how soon a promotion that could not be recorded
	// is retried.
	auditRetryInterval = 10 * time.Second
	// auditMessageMax caps free-text messages copied into entries.
	auditMessageMax = 512

	conditionPromotionRecorded = "PromotionRecorded"
	reasonRecorded             = "Recorded"
	reasonAuditUnavailable     = "AuditUnavailable"
)

// Keys of audit entry details.
const (
	auditDetailFrom         = audit.DetailFrom
	auditDetailPod          = audit.DetailPod
	auditDetailNode         = audit.DetailNode
	auditDetailMessage      = audit.DetailMessage
	auditDetailEndpoint     = "endpoint"
	auditDetailQuality      = audit.DetailQuality
	auditDetailPackingMode  = audit.DetailPackingMode
	auditDetailGeneration   = audit.DetailGeneration
	auditDetailImage        = audit.DetailImage
	auditDetailTenancyClass = audit.DetailTenancyClass
	auditDetailEvalFailures = "evalFailures"
	auditDetailApprovedBy   = audit.DetailApprovedBy
	auditDetailModelDigest  = audit.DetailModelFilesDigest
	auditDetailModelSigner  = audit.DetailModelSigner
	auditDetailCodeFiles    = audit.DetailModelCodeFiles
	auditDetailRegion       = audit.DetailRegion
)

var auditRecordFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: metricsNamespace,
	Subsystem: metricsSubsystem,
	Name:      "audit_record_failures_total",
	Help:      "Decisions that could not be added to the audit record, by entry kind.",
}, []string{"kind"})

func init() {
	ctrlmetrics.Registry.MustRegister(auditRecordFailures)
}

// auditEvent returns an entry about md with the details every entry carries.
func auditEvent(md *amphorav1beta1.ModelDeployment, kind, decision, reason string) audit.Event {
	return audit.Event{
		Kind:     kind,
		Subject:  md.Namespace + "/" + md.Name,
		Actor:    auditActorController,
		Decision: decision,
		Reason:   reason,
		Details: map[string]string{
			auditDetailGeneration:   strconv.FormatInt(md.Generation, 10),
			auditDetailImage:        md.Spec.Image,
			auditDetailTenancyClass: string(md.Spec.TenancyClass),
		},
	}
}

// recordDecision queues ev without waiting for it to be written, and mirrors
// it as a Kubernetes Event on md. It is used
// for decisions that take traffic away or refuse something: those must never
// wait on the audit store. A failure is logged and counted.
func (r *ModelDeploymentReconciler) recordDecision(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	ev audit.Event) {
	emitEvent(r.Events, md, ev)
	if r.Audit == nil {
		return
	}
	if err := r.Audit.Record(ev); err != nil {
		auditRecordFailures.WithLabelValues(ev.Kind).Inc()
		log.FromContext(ctx).Error(err, "decision not added to the audit record", "kind", ev.Kind,
			"subject", ev.Subject, "decision", ev.Decision)
	}
}

// recordPhaseChange queues a phase change of md (not a promotion: see
// recordPromotion). cause, when set, is why.
func (r *ModelDeploymentReconciler) recordPhaseChange(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	from, packingMode string, cause error) {
	ev := auditEvent(md, auditKindPhase, md.Status.Phase, "")
	ev.Details[auditDetailFrom] = from
	if md.Status.ActivePod != "" {
		ev.Details[auditDetailPod] = md.Status.ActivePod
	}
	if packingMode != "" {
		ev.Details[auditDetailPackingMode] = packingMode
	}
	if cause != nil {
		ev.Details[auditDetailMessage] = truncate(cause.Error(), auditMessageMax)
	}
	r.recordDecision(ctx, md, ev)
}

// recordPromotion writes the promotion of md's pod to Serving to the audit
// store and waits for it. No traffic may reach a model whose promotion is
// not on record, so an error here must stop the promotion. The Event about
// the promotion is emitted only once it is on record (or the record is off).
func (r *ModelDeploymentReconciler) recordPromotion(ctx context.Context, md *amphorav1beta1.ModelDeployment,
	node, packingMode, endpoint, quality string, details map[string]string) error {
	ev := auditEvent(md, auditKindPhase, PhaseServing, audit.ReasonEvalGatePassed)
	ev.Details[auditDetailFrom] = md.Status.Phase
	ev.Details[auditDetailPod] = md.Status.ActivePod
	ev.Details[auditDetailNode] = node
	ev.Details[auditDetailRegion] = r.nodeRegion(ctx, node)
	ev.Details[auditDetailPackingMode] = packingMode
	ev.Details[auditDetailEndpoint] = endpoint
	ev.Details[auditDetailQuality] = quality
	for k, v := range details {
		ev.Details[k] = v
	}
	if md.Status.ModelFilesDigest != "" {
		ev.Details[auditDetailModelDigest] = md.Status.ModelFilesDigest
	}
	if r.Audit == nil {
		emitEvent(r.Events, md, ev)
		return nil
	}
	if err := r.Audit.Record(ev); err != nil {
		auditRecordFailures.WithLabelValues(ev.Kind).Inc()
		return err
	}
	fctx, cancel := context.WithTimeout(ctx, auditFlushTimeout)
	defer cancel()
	if err := r.Audit.Flush(fctx); err != nil {
		auditRecordFailures.WithLabelValues(ev.Kind).Inc()
		return fmt.Errorf("writing the audit record: %w", err)
	}
	meta.SetStatusCondition(&md.Status.Conditions, metav1.Condition{
		Type: conditionPromotionRecorded, Status: metav1.ConditionTrue, Reason: reasonRecorded,
		Message: "promotion written to the audit record", ObservedGeneration: md.Generation,
	})
	emitEvent(r.Events, md, ev)
	return nil
}

// nodeRegion returns the region label of node for the record, or "" when the
// node cannot be read or has none. It only describes where a pod ran:
// residency itself was enforced when the pod was placed.
func (r *ModelDeploymentReconciler) nodeRegion(ctx context.Context, node string) string {
	if node == "" {
		return ""
	}
	var n corev1.Node
	if err := r.Get(ctx, client.ObjectKey{Name: node}, &n); err != nil {
		log.FromContext(ctx).Error(err, "the node's region is left out of the audit record", "node", node)
		return ""
	}
	return n.Labels[RegionLabel]
}

// recordDeletion records that md is being deleted: nothing of it serves
// after this entry.
func (r *ModelDeploymentReconciler) recordDeletion(ctx context.Context, md *amphorav1beta1.ModelDeployment) {
	ev := auditEvent(md, auditKindPhase, audit.PhaseDeleted, "")
	ev.Details[auditDetailFrom] = md.Status.Phase
	if md.Status.ActivePod != "" {
		ev.Details[auditDetailPod] = md.Status.ActivePod
	}
	r.recordDecision(ctx, md, ev)
}
