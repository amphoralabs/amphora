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
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
	"github.com/amphoralabs/amphora/internal/audit"
	"github.com/amphoralabs/amphora/internal/scheduler"
)

// switchableStore is a directory store that refuses writes while down is set,
// like an unreachable bucket.
type switchableStore struct {
	audit.DirStore
	down atomic.Bool
}

func (s *switchableStore) Put(ctx context.Context, name string, data []byte) error {
	if s.down.Load() {
		return errors.New("audit store unreachable")
	}
	return s.DirStore.Put(ctx, name, data)
}

var _ = Describe("Audit record of controller decisions", func() {
	const (
		nodeName        = "gpu-node-audit"
		auditTestRegion = "eu-audit-1"
	)
	ctx := context.Background()
	var (
		reconciler *ModelDeploymentReconciler
		prober     *fakeProber
		store      *switchableStore
		rec        *audit.Recorder
		events     *record.FakeRecorder
		pub        ed25519.PublicKey
		mdKey      types.NamespacedName
	)

	BeforeEach(func() {
		privPEM, pubPEM, err := audit.GenerateKey()
		Expect(err).NotTo(HaveOccurred())
		priv, err := audit.ParsePrivateKey(privPEM)
		Expect(err).NotTo(HaveOccurred())
		pub, err = audit.ParsePublicKey(pubPEM)
		Expect(err).NotTo(HaveOccurred())
		store = &switchableStore{DirStore: audit.DirStore{Root: GinkgoT().TempDir()}}
		rec, err = audit.NewRecorder(audit.Config{Chain: "controller.test.1", Key: priv, Store: store})
		Expect(err).NotTo(HaveOccurred())

		prober = &fakeProber{}
		events = record.NewFakeRecorder(100)
		reconciler = &ModelDeploymentReconciler{
			Client: k8sClient, Scheme: k8sClient.Scheme(), Scheduler: scheduler.NewScheduler(nil),
			EvalProber: prober, APIReader: k8sClient, Audit: rec, Events: events,
		}
		Expect(k8sClient.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: nodeName, Labels: map[string]string{NodeVRAMLabel: "80000", RegionLabel: auditTestRegion},
		}})).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}})
		})
	})

	reconcileOnce := func() reconcile.Result {
		GinkgoHelper()
		res, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mdKey})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	get := func() amphorav1beta1.ModelDeployment {
		GinkgoHelper()
		var md amphorav1beta1.ModelDeployment
		Expect(k8sClient.Get(ctx, mdKey, &md)).To(Succeed())
		return md
	}
	podKey := func() types.NamespacedName {
		return types.NamespacedName{Name: mdKey.Name + "-serve", Namespace: testNamespace}
	}
	// readyToPromote creates a deployment and brings its pod to Ready, so the
	// next reconcile runs the eval gate.
	readyToPromote := func(name string) {
		GinkgoHelper()
		mdKey = types.NamespacedName{Name: name, Namespace: testNamespace}
		Expect(k8sClient.Create(ctx, &amphorav1beta1.ModelDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: amphorav1beta1.ModelDeploymentSpec{
				Image: testImage, TenancyClass: amphorav1beta1.TenancySingleTenant,
				EvalGate: amphorav1beta1.EvalGateSpec{TimeoutMillis: 150},
			},
		})).To(Succeed())
		DeferCleanup(func() { deleteAndFinalize(ctx, reconciler, mdKey) })
		reconcileOnce()
		reconcileOnce()
		Expect(get().Status.Phase).To(Equal(PhaseWarming))
		markPodReady(ctx, podKey())
	}
	// written returns the entries in the store, after checking the chain
	// verifies.
	written := func() []audit.Entry {
		GinkgoHelper()
		report, err := audit.Verify(ctx, store, []ed25519.PublicKey{pub})
		Expect(err).NotTo(HaveOccurred())
		Expect(report.OK()).To(BeTrue(), "audit record does not verify: %+v", report)
		names, err := store.List(ctx)
		Expect(err).NotTo(HaveOccurred())
		out := make([]audit.Entry, 0, len(names))
		for _, n := range names {
			data, err := store.Get(ctx, n)
			Expect(err).NotTo(HaveOccurred())
			var seg audit.Segment
			Expect(json.Unmarshal(data, &seg)).To(Succeed())
			out = append(out, seg.Entries...)
		}
		return out
	}
	// decisions lists "<kind> <decision>" for mdKey's entries, in order.
	decisions := func(entries []audit.Entry) []string {
		var out []string
		for _, e := range entries {
			if e.Subject == mdKey.String() {
				out = append(out, e.Kind+" "+e.Decision)
			}
		}
		return out
	}
	promoted := auditKindPhase + " " + PhaseServing
	// emitted drains the Events emitted so far ("<type> <reason> <message>").
	emitted := func() []string {
		var out []string
		for {
			select {
			case e := <-events.Events:
				out = append(out, e)
			default:
				return out
			}
		}
	}
	promotedEvent := corev1.EventTypeNormal + " " + eventReasonPromoted

	It("writes a promotion to the store before the model receives traffic", func() {
		readyToPromote("audit-promote")
		reconcileOnce()

		md := get()
		Expect(md.Status.Phase).To(Equal(PhaseServing))
		cond := meta.FindStatusCondition(md.Status.Conditions, conditionPromotionRecorded)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))

		Expect(emitted()).To(ContainElement(HavePrefix(promotedEvent)))

		// Read without flushing: the promotion must already be in the store.
		entries := written()
		Expect(decisions(entries)).To(ContainElement(promoted))
		for _, e := range entries {
			if e.Kind == auditKindPhase && e.Decision == PhaseServing {
				Expect(e.Details).To(HaveKeyWithValue(auditDetailNode, nodeName))
				Expect(e.Details).To(HaveKeyWithValue(auditDetailRegion, auditTestRegion))
				Expect(e.Details).To(HaveKeyWithValue(auditDetailEndpoint, md.Status.Endpoint))
				Expect(e.Details).To(HaveKeyWithValue(auditDetailQuality, reasonLatencyOnly))
				Expect(e.Details).To(HaveKeyWithValue(auditDetailImage, testImage))
			}
		}
	})

	It("records which account approved a paused promotion, before the approved version takes traffic", func() {
		readyToPromote("audit-approver")
		md := get()
		md.Status.EvalFailures = evalFailureThreshold
		Expect(k8sClient.Status().Update(ctx, &md)).To(Succeed())
		reconcileOnce()
		Expect(get().Status.Phase).To(Equal(PhasePromotionPaused))

		md = get()
		md.Annotations = map[string]string{ApprovePromotionAnnotation: labelValueTrue, ApprovedByAnnotation: "alice"}
		Expect(k8sClient.Update(ctx, &md)).To(Succeed())
		reconcileOnce()
		Expect(get().Status.Phase).To(Equal(PhaseServing))

		entries := written()
		Expect(decisions(entries)).To(ContainElement(promoted))
		Expect(entries).To(ContainElement(And(
			HaveField("Event.Kind", auditKindApproval),
			HaveField("Event.Details", HaveKeyWithValue(audit.DetailApprovedBy, "alice")))))
		Expect(emitted()).To(ContainElement(And(ContainSubstring(eventReasonPromotionApproved),
			ContainSubstring("approvedBy=alice"))))
	})

	It("withholds a promotion it cannot record, keeps the pod, and promotes once the store is back", func() {
		readyToPromote("audit-withhold")
		store.down.Store(true)
		res := reconcileOnce()

		md := get()
		Expect(md.Status.Phase).To(Equal(PhaseWarming), "no traffic without a recorded promotion")
		Expect(md.Status.Endpoint).To(BeEmpty())
		Expect(md.Status.EvalFailures).To(BeZero(), "an audit outage is not a model failure")
		cond := meta.FindStatusCondition(md.Status.Conditions, conditionPromotionRecorded)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(reasonAuditUnavailable))
		Expect(res.RequeueAfter).To(Equal(auditRetryInterval))
		var pod corev1.Pod
		Expect(k8sClient.Get(ctx, podKey(), &pod)).To(Succeed(), "the pod is kept for the retry")
		Expect(pod.DeletionTimestamp.IsZero()).To(BeTrue())
		withheld := emitted()
		Expect(withheld).To(ContainElement(HavePrefix(corev1.EventTypeWarning + " " + eventReasonPromotionWithheld)))
		Expect(withheld).NotTo(ContainElement(HavePrefix(promotedEvent)),
			"no Promoted event for a promotion that is not on record")

		store.down.Store(false)
		reconcileOnce()
		Expect(get().Status.Phase).To(Equal(PhaseServing))
		Expect(emitted()).To(ContainElement(HavePrefix(promotedEvent)))
		got := decisions(written())
		Expect(len(got)).To(BeNumerically(">=", 3))
		Expect(got[len(got)-3:]).To(Equal([]string{promoted, auditKindPhase + " " + PhaseWarming, promoted}),
			"the record shows the withheld promotion, then the real one")
	})

	It("keeps a Serving model serving while the store is down", func() {
		readyToPromote("audit-keep-serving")
		reconcileOnce()
		Expect(get().Status.Phase).To(Equal(PhaseServing))

		store.down.Store(true)
		reconcileOnce()
		Expect(get().Status.Phase).To(Equal(PhaseServing))
		Expect(get().Status.Endpoint).NotTo(BeEmpty())
	})

	It("records a deletion, which ends what the inventory shows serving", func() {
		readyToPromote("audit-delete")
		reconcileOnce()
		Expect(get().Status.Phase).To(Equal(PhaseServing))
		emitted()

		deleteAndFinalize(ctx, reconciler, mdKey)
		Expect(emitted()).To(ContainElement(HavePrefix(corev1.EventTypeNormal + " " + audit.PhaseDeleted)))
		Expect(rec.Flush(ctx)).To(Succeed())
		Expect(decisions(written())).To(ContainElement(auditKindPhase + " " + audit.PhaseDeleted))

		inv, err := audit.BuildInventory(ctx, store, []ed25519.PublicKey{pub},
			audit.ReportScope{Deployment: mdKey.String()}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(inv.Models).To(HaveLen(1))
		m := inv.Models[0]
		Expect(m.Pod).To(Equal(podKey().Name))
		Expect(m.Region).To(Equal(auditTestRegion))
		Expect(m.Node).To(Equal(nodeName))
		Expect(m.EndedBy).To(Equal(audit.EndedDeleted))
	})

	It("records a rollback without waiting for the store", func() {
		readyToPromote("audit-rollback")
		store.down.Store(true)
		prober.err = errors.New("health probe failed")
		reconcileOnce()
		Expect(get().Status.Phase).To(Equal(PhaseRolledBack), "a rollback never waits on the audit store")

		store.down.Store(false)
		Expect(rec.Flush(ctx)).To(Succeed())
		entries := written()
		Expect(decisions(entries)).To(ContainElement(auditKindPhase + " " + PhaseRolledBack))
		for _, e := range entries {
			if e.Decision == PhaseRolledBack {
				Expect(e.Details).To(HaveKeyWithValue(auditDetailFrom, PhaseWarming))
				Expect(e.Details[auditDetailMessage]).To(ContainSubstring("health probe failed"))
			}
		}
	})
})
