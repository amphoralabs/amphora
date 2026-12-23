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

package webhook

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/amphoralabs/amphora/internal/audit"
	"github.com/amphoralabs/amphora/internal/controller"
	"github.com/amphoralabs/amphora/internal/imageverify"
)

// Opting a namespace in, and its policy. Only cluster administrators should
// be able to change a namespace's labels and annotations: whoever can, can
// turn the gate off for it.
const (
	// GateLabel on a namespace, set to GateEnforce, puts every pod created
	// in it under the pod gate, whatever created it (a Deployment, KServe,
	// an operator). The webhook configuration selects only such namespaces.
	GateLabel   = controller.GateLabel
	GateEnforce = controller.GateEnforce
	// AllowedRegionsAnnotation on an enforced namespace is a comma-separated
	// list of regions (the topology.kubernetes.io/region node label) its pods
	// may run in. Pods get a matching required node affinity.
	AllowedRegionsAnnotation = "amphora.amphora.sh/allowed-regions"

	regionLabel = "topology.kubernetes.io/region"
)

// Audit entry fields for pod gate decisions.
const (
	auditKindPodAdmission = audit.KindPodAdmission
	auditActorAdmission   = "admission"
	decisionAllow         = "allow"
	decisionDeny          = "deny"

	reasonAllowed           = "Allowed"
	reasonImageNotPinned    = "ImageNotPinned"
	reasonSignatureNotFound = "SignatureNotFound"
	reasonSignatureInvalid  = "SignatureInvalid"
	reasonImageUnavailable  = "VerificationUnavailable"
	reasonRegionNotAllowed  = "RegionNotAllowed"
	reasonAuditUnavailable  = "AuditUnavailable"

	// podGateMaxUnwritten is how long admission decisions may wait for the
	// audit store before new pods are refused, as for the proxy.
	podGateMaxUnwritten = 5 * time.Minute
	// imageVerifyBudget bounds all image checks of one request; the webhook
	// itself times out after podGateTimeoutSeconds.
	imageVerifyBudget = 20 * time.Second
	// verifiedImageTTL is how long a passing image check is reused.
	verifiedImageTTL = 10 * time.Minute
	auditMessageMax  = 512
)

// PodGateRecorder is the part of the audit recorder the pod gate uses.
type PodGateRecorder interface {
	Record(ev audit.Event) error
	Unwritten() (int, time.Time)
}

//+kubebuilder:webhook:path=/mutate--v1-pod,mutating=true,failurePolicy=fail,sideEffects=None,groups="",resources=pods,verbs=create,versions=v1,name=mpod.amphora.sh,admissionReviewVersions=v1,reinvocationPolicy=IfNeeded
//+kubebuilder:webhook:path=/validate--v1-pod,mutating=false,failurePolicy=fail,sideEffects=NoneOnDryRun,groups="",resources=pods;pods/ephemeralcontainers,verbs=create;update,versions=v1,name=vpod.amphora.sh,admissionReviewVersions=v1,timeoutSeconds=25
//+kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch

// PodGate puts pods in enforced namespaces (GateLabel=GateEnforce) under the
// same checks as Amphora's own deployments, whatever created them: every
// image pinned by digest and signed by a trusted signer (when image
// verification is on), and pods kept to the namespace's allowed regions.
// Every decision is added to the audit record (when on). It fails closed:
// an image that cannot be verified, a region that cannot be confirmed, or an
// audit record that has fallen behind refuses the pod.
type PodGate struct {
	// Reader reads namespaces and nodes.
	Reader client.Reader
	// ImageVerifier, when set, requires every image to be signed.
	ImageVerifier controller.ImageVerifier
	// ExemptUser is the manager's own identity: the pods it creates are
	// already checked by the controller.
	ExemptUser string
	// Audit, when set, receives every decision.
	Audit PodGateRecorder
	// ModelVerify, when set, verifies the model files pods declare (see
	// ModelVolumeAnnotation). Without it a pod that declares them is refused.
	ModelVerify *controller.ModelVerifyConfig

	mu       sync.Mutex
	verified map[string]time.Time
}

var (
	_ admission.CustomDefaulter = &PodGate{}
	_ admission.CustomValidator = &PodGate{}
)

// SetupPodGateWithManager registers the pod gate's mutating and validating
// webhooks with mgr.
func SetupPodGateWithManager(mgr ctrl.Manager, g *PodGate) error {
	return ctrl.NewWebhookManagedBy(mgr).For(&corev1.Pod{}).WithDefaulter(g).WithValidator(g).Complete()
}

// enforced returns the namespace's policy, or nil when the gate does not
// apply to req.
func (g *PodGate) enforced(ctx context.Context, req admission.Request) (*corev1.Namespace, error) {
	if g.ExemptUser != "" && req.UserInfo.Username == g.ExemptUser {
		return nil, nil
	}
	var ns corev1.Namespace
	if err := g.Reader.Get(ctx, types.NamespacedName{Name: req.Namespace}, &ns); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("namespace %s not found", req.Namespace)
		}
		return nil, fmt.Errorf("reading namespace %s: %w", req.Namespace, err)
	}
	// The webhook configuration selects enforced namespaces; checking again
	// keeps a hand-edited configuration from gating others by accident.
	if ns.Labels[GateLabel] != GateEnforce {
		return nil, nil
	}
	return &ns, nil
}

// Default adds the required node affinity for the namespace's allowed
// regions, and the verification step for declared model files. The
// validating webhook checks the result, so a later mutation that removes
// either is still caught.
func (g *PodGate) Default(ctx context.Context, obj runtime.Object) error {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return fmt.Errorf("expected a Pod, got %T", obj)
	}
	req, err := admission.RequestFromContext(ctx)
	if err != nil {
		return err
	}
	ns, err := g.enforced(ctx, req)
	if err != nil || ns == nil {
		return err
	}
	if regions, set := allowedRegions(ns); set && len(regions) > 0 && pod.Spec.NodeName == "" {
		requireRegions(pod, regions)
	}
	g.addModelVerification(pod)
	return nil
}

// ValidateCreate implements admission.CustomValidator.
func (g *PodGate) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return nil, fmt.Errorf("expected a Pod, got %T", obj)
	}
	return nil, g.validate(ctx, nil, pod)
}

// ValidateUpdate implements admission.CustomValidator. Of a running pod only
// its images, ephemeral containers and annotations can change; updates that
// change none of the images, ephemeral containers or model file annotations
// are not re-checked or recorded.
func (g *PodGate) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	oldPod, ok1 := oldObj.(*corev1.Pod)
	pod, ok2 := newObj.(*corev1.Pod)
	if !ok1 || !ok2 {
		return nil, fmt.Errorf("expected Pods, got %T and %T", oldObj, newObj)
	}
	if slices.Equal(podImages(oldPod), podImages(pod)) && !modelFilesChanged(oldPod, pod) &&
		equality.Semantic.DeepEqual(oldPod.Spec.EphemeralContainers, pod.Spec.EphemeralContainers) {
		return nil, nil
	}
	return nil, g.validate(ctx, oldPod, pod)
}

// ValidateDelete implements admission.CustomValidator; deletes are not
// intercepted.
func (g *PodGate) ValidateDelete(context.Context, runtime.Object) (admission.Warnings, error) {
	return nil, nil
}

// denial is one reason a pod is refused.
type denial struct {
	reason string
	err    error
}

// validate checks pod; oldPod is nil on create.
func (g *PodGate) validate(ctx context.Context, oldPod, pod *corev1.Pod) error {
	req, err := admission.RequestFromContext(ctx)
	if err != nil {
		return err
	}
	ns, err := g.enforced(ctx, req)
	if err != nil || ns == nil {
		return err
	}

	var denials []denial
	if g.Audit != nil {
		if n, oldest := g.Audit.Unwritten(); n > 0 && time.Since(oldest) > podGateMaxUnwritten {
			denials = append(denials, denial{reasonAuditUnavailable,
				errors.New("the audit record has fallen behind; no new pods until it is written")})
		}
	}
	if oldPod == nil {
		denials = append(denials, g.checkRegions(ctx, ns, pod)...)
	} else if modelFilesChanged(oldPod, pod) {
		denials = append(denials, denial{reasonModelFilesInvalid,
			errors.New("the model file annotations of a pod cannot change")})
	}
	denials = append(denials, g.checkImages(ctx, pod)...)
	denials = append(denials, g.checkModelFiles(ns, pod)...)

	if err := g.record(req, pod, denials); err != nil {
		logf.FromContext(ctx).Error(err, "pod gate decision not added to the audit record", "namespace", req.Namespace)
		if len(denials) == 0 {
			return fmt.Errorf("amphora pod gate: the decision could not be recorded, so the pod is refused: %w", err)
		}
	}
	if len(denials) == 0 {
		return nil
	}
	errs := make([]error, len(denials))
	for i, d := range denials {
		errs[i] = d.err
	}
	return fmt.Errorf("amphora pod gate (namespace %s has %s=%s): %w", ns.Name, GateLabel, GateEnforce,
		errors.Join(errs...))
}

// allowedRegions parses the namespace's allowed regions. set reports whether
// the annotation is present at all; present but empty allows no region.
func allowedRegions(ns *corev1.Namespace) (regions []string, set bool) {
	v, ok := ns.Annotations[AllowedRegionsAnnotation]
	if !ok {
		return nil, false
	}
	for _, r := range strings.Split(v, ",") {
		if r = strings.TrimSpace(r); r != "" && !slices.Contains(regions, r) {
			regions = append(regions, r)
		}
	}
	sort.Strings(regions)
	return regions, true
}

// requireRegions adds "region In regions" to every required node selector
// term of pod (terms are ORed, so each needs it), creating one if there are
// none.
func requireRegions(pod *corev1.Pod, regions []string) {
	want := corev1.NodeSelectorRequirement{Key: regionLabel, Operator: corev1.NodeSelectorOpIn, Values: regions}
	if pod.Spec.Affinity == nil {
		pod.Spec.Affinity = &corev1.Affinity{}
	}
	if pod.Spec.Affinity.NodeAffinity == nil {
		pod.Spec.Affinity.NodeAffinity = &corev1.NodeAffinity{}
	}
	na := pod.Spec.Affinity.NodeAffinity
	if na.RequiredDuringSchedulingIgnoredDuringExecution == nil ||
		len(na.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms) == 0 {
		na.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{}},
		}
	}
	terms := na.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	for i := range terms {
		if !termRestrictsTo(terms[i], regions) {
			terms[i].MatchExpressions = append(terms[i].MatchExpressions, want)
		}
	}
}

// termRestrictsTo reports whether term only matches nodes in regions.
func termRestrictsTo(term corev1.NodeSelectorTerm, regions []string) bool {
	for _, e := range term.MatchExpressions {
		if e.Key != regionLabel || e.Operator != corev1.NodeSelectorOpIn || len(e.Values) == 0 {
			continue
		}
		inside := true
		for _, v := range e.Values {
			if !slices.Contains(regions, v) {
				inside = false
				break
			}
		}
		if inside {
			return true
		}
	}
	return false
}

func (g *PodGate) checkRegions(ctx context.Context, ns *corev1.Namespace, pod *corev1.Pod) []denial {
	regions, set := allowedRegions(ns)
	if !set {
		return nil
	}
	deny := func(format string, args ...any) []denial {
		return []denial{{reasonRegionNotAllowed, fmt.Errorf(format, args...)}}
	}
	if len(regions) == 0 {
		return deny("%s is empty: no region is allowed", AllowedRegionsAnnotation)
	}
	if pod.Spec.NodeName != "" {
		// Bound to a node directly (no scheduler): check that node now.
		var node corev1.Node
		if err := g.Reader.Get(ctx, types.NamespacedName{Name: pod.Spec.NodeName}, &node); err != nil {
			return deny("cannot confirm the region of node %s: %v", pod.Spec.NodeName, err)
		}
		if r := node.Labels[regionLabel]; !slices.Contains(regions, r) {
			return deny("node %s is in region %q, not in %v", pod.Spec.NodeName, r, regions)
		}
		return nil
	}
	var terms []corev1.NodeSelectorTerm
	if a := pod.Spec.Affinity; a != nil && a.NodeAffinity != nil &&
		a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
		terms = a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	}
	if len(terms) == 0 {
		return deny("the pod is not restricted to the allowed regions %v", regions)
	}
	for _, t := range terms {
		if !termRestrictsTo(t, regions) {
			return deny("a required node affinity term is not restricted to the allowed regions %v", regions)
		}
	}
	return nil
}

// podImages lists every image the pod runs, sorted and deduplicated.
func podImages(pod *corev1.Pod) []string {
	out := make([]string, 0, len(pod.Spec.InitContainers)+len(pod.Spec.Containers)+len(pod.Spec.EphemeralContainers))
	for _, c := range pod.Spec.InitContainers {
		out = append(out, c.Image)
	}
	for _, c := range pod.Spec.Containers {
		out = append(out, c.Image)
	}
	for _, c := range pod.Spec.EphemeralContainers {
		out = append(out, c.Image)
	}
	sort.Strings(out)
	return slices.Compact(out)
}

func (g *PodGate) checkImages(ctx context.Context, pod *corev1.Pod) []denial {
	if g.ImageVerifier == nil {
		return nil
	}
	images := podImages(pod)
	results := make([]error, len(images))
	vctx, cancel := context.WithTimeout(ctx, imageVerifyBudget)
	defer cancel()
	var eg errgroup.Group
	for i, img := range images {
		// The verifier is the operator's own configured image.
		if g.recentlyVerified(img) || (g.ModelVerify != nil && img == g.ModelVerify.Image) {
			continue
		}
		eg.Go(func() error {
			if err := g.ImageVerifier.Verify(vctx, img); err != nil {
				results[i] = err
				return nil
			}
			g.markVerified(img)
			return nil
		})
	}
	_ = eg.Wait()
	var out []denial
	for i, err := range results {
		if err != nil {
			out = append(out, denial{imageReason(err), fmt.Errorf("image %s: %w", images[i], err)})
		}
	}
	return out
}

func imageReason(err error) string {
	switch {
	case errors.Is(err, imageverify.ErrNotPinned):
		return reasonImageNotPinned
	case errors.Is(err, imageverify.ErrNoSignature):
		return reasonSignatureNotFound
	case errors.Is(err, imageverify.ErrSignatureInvalid):
		return reasonSignatureInvalid
	default:
		return reasonImageUnavailable
	}
}

func (g *PodGate) recentlyVerified(image string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	t, ok := g.verified[image]
	return ok && time.Since(t) < verifiedImageTTL
}

func (g *PodGate) markVerified(image string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.verified == nil {
		g.verified = map[string]time.Time{}
	}
	now := time.Now()
	for img, t := range g.verified {
		if now.Sub(t) >= verifiedImageTTL {
			delete(g.verified, img)
		}
	}
	g.verified[image] = now
}

// record adds the decision to the audit record. Dry runs change nothing and
// are not recorded. The caller refuses an allowed pod whose decision cannot
// be queued, since it would run without a record.
func (g *PodGate) record(req admission.Request, pod *corev1.Pod, denials []denial) error {
	if g.Audit == nil || (req.DryRun != nil && *req.DryRun) {
		return nil
	}
	ev := audit.Event{
		Kind:     auditKindPodAdmission,
		Subject:  req.Namespace + "/" + podName(pod),
		Actor:    auditActorAdmission,
		Decision: decisionAllow,
		Reason:   reasonAllowed,
		Details: map[string]string{
			"operation": string(req.Operation),
			"user":      req.UserInfo.Username,
			"images":    strings.Join(podImages(pod), ","),
		},
	}
	if owner := controllerOf(pod); owner != "" {
		ev.Details["owner"] = owner
	}
	if mf, declared := declaredModelFiles(pod); declared {
		ev.Details["modelFiles"] = mf.volume + ":" + mf.path
	}
	if len(denials) > 0 {
		ev.Decision, ev.Reason = decisionDeny, denials[0].reason
		msgs := make([]string, len(denials))
		for i, d := range denials {
			msgs[i] = d.err.Error()
		}
		ev.Details["message"] = truncate(strings.Join(msgs, "; "), auditMessageMax)
	}
	return g.Audit.Record(ev)
}

func podName(pod *corev1.Pod) string {
	if pod.Name != "" {
		return pod.Name
	}
	return pod.GenerateName + "*"
}

func controllerOf(pod *corev1.Pod) string {
	for _, o := range pod.OwnerReferences {
		if o.Controller != nil && *o.Controller {
			return o.Kind + "/" + o.Name
		}
	}
	return ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
