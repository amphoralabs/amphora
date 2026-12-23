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

// Package webhook implements Amphora's admission webhooks. They reject policy violations at
// create/update time, ahead of the Packing Scheduler and the reconcilers
// (which keep enforcing the same rules independently, as defense in depth
// rather than a single enforcement point). The tenancy-matrix rules are the
// scheduler's own (scheduler.ResolvePackingMode), reused rather than copied.
//
// Residency is enforced by the Packing Scheduler against the
// topology.kubernetes.io/region node label; the webhook checks that
// allowedRegions is present for regulated specs and well-formed.
package webhook

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
	"github.com/amphoralabs/amphora/internal/controller"
	"github.com/amphoralabs/amphora/internal/imageverify"
	"github.com/amphoralabs/amphora/internal/scheduler"
)

// failurePolicy=fail: if the webhook is unreachable, creates/updates of these
// kinds are refused rather than admitted unchecked. The cost is that
// ModelDeployments and PausePools cannot be created or changed while the
// manager is down; deletes are not intercepted.

//+kubebuilder:webhook:path=/validate-amphora-amphora-sh-v1beta1-modeldeployment,mutating=false,failurePolicy=fail,sideEffects=None,groups=amphora.amphora.sh,resources=modeldeployments,verbs=create;update,versions=v1beta1,name=vmodeldeployment.kb.io,admissionReviewVersions=v1
//+kubebuilder:webhook:path=/validate-amphora-amphora-sh-v1beta1-pausepool,mutating=false,failurePolicy=fail,sideEffects=None,groups=amphora.amphora.sh,resources=pausepools,verbs=create;update,versions=v1beta1,name=vpausepool.kb.io,admissionReviewVersions=v1

// SetupWithManager registers both validators, and the webhook that stamps who
// approved a promotion, with mgr's webhook server.
// md configures the ModelDeployment validator from what the manager verifies.
func SetupWithManager(mgr ctrl.Manager, md ModelDeploymentValidator) error {
	setupApproverStamp(mgr)
	if err := ctrl.NewWebhookManagedBy(mgr).For(&amphorav1beta1.ModelDeployment{}).
		WithValidator(&md).Complete(); err != nil {
		return fmt.Errorf("registering ModelDeployment webhook: %w", err)
	}
	if err := ctrl.NewWebhookManagedBy(mgr).For(&amphorav1beta1.PausePool{}).
		WithValidator(&PausePoolValidator{}).Complete(); err != nil {
		return fmt.Errorf("registering PausePool webhook: %w", err)
	}
	return nil
}

// ModelDeploymentValidator validates ModelDeployment create/update.
type ModelDeploymentValidator struct {
	// RequireImageDigest rejects images not pinned by digest. It is set when
	// the manager verifies image signatures: a signature covers a digest, so
	// a tag-only image could never pass, and failing at admission is clearer
	// than a Rejected deployment later.
	RequireImageDigest bool
	// VerifyModelFiles is set when the manager trusts a model signer.
	// Without one, spec.modelFiles could never be verified, so it is
	// refused at admission.
	VerifyModelFiles bool
	// AllowRemoteCode is the operator's choice to let model servers with
	// verified files run the code shipped with them; without it, settings
	// that turn on remote code are refused for such deployments.
	AllowRemoteCode bool
	// Checkers are the names of the checkers registered with the manager;
	// spec.evalGate.checker must name one of them.
	Checkers []string
	// MeasuresTraffic is set when the manager can read a rollout's request
	// counts (from the Proxy, or from model pods' TLS sidecars); without them
	// a rollout could never be judged, so spec.rollout is refused.
	MeasuresTraffic bool
}

var _ admission.CustomValidator = &ModelDeploymentValidator{}

// ValidateCreate implements admission.CustomValidator.
func (v *ModelDeploymentValidator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	warnings, err := v.validate(obj)
	return warnings, errors.Join(err, validateApprover(ctx, &amphorav1beta1.ModelDeployment{}, obj))
}

// ValidateUpdate implements admission.CustomValidator. The same rules apply
// to the new object; tenancyClass immutability is enforced by the CRD's CEL
// rule and is deliberately not duplicated here.
func (v *ModelDeploymentValidator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	warnings, err := v.validate(newObj)
	return warnings, errors.Join(err, validateApprover(ctx, oldObj, newObj))
}

// ValidateDelete implements admission.CustomValidator. Deletes are not
// intercepted (see the webhook markers); this is never called.
func (v *ModelDeploymentValidator) ValidateDelete(context.Context, runtime.Object) (admission.Warnings, error) {
	return nil, nil
}

func (v *ModelDeploymentValidator) validate(obj runtime.Object) (admission.Warnings, error) {
	md, ok := obj.(*amphorav1beta1.ModelDeployment)
	if !ok {
		return nil, fmt.Errorf("expected a ModelDeployment, got %T", obj)
	}
	var errs []error
	var warnings admission.Warnings
	spec := md.Spec

	if strings.TrimSpace(spec.Image) == "" {
		errs = append(errs, errors.New("spec.image must not be empty"))
	} else if v.RequireImageDigest {
		if _, err := imageverify.ParseDigest(spec.Image); err != nil {
			errs = append(errs, fmt.Errorf("spec.image: image signature verification is enabled, so %w", err))
		}
	}

	if spec.ModelFiles != nil {
		if !v.VerifyModelFiles {
			errs = append(errs, errors.New("spec.modelFiles: the manager trusts no model signer, so the files "+
				"could never be verified"))
		}
		if err := controller.ValidateModelFiles(spec.ModelFiles); err != nil {
			errs = append(errs, err)
		}
	}

	if c := spec.EvalGate.Checker; c != "" {
		if !slices.Contains(v.Checkers, c) {
			errs = append(errs, fmt.Errorf("spec.evalGate.checker: %q is not registered with the manager", c))
		}
		if !spec.EvalGate.Enabled {
			warnings = append(warnings, "spec.evalGate.checker is set but spec.evalGate.enabled is false: "+
				"the checker will not run")
		}
	}

	// The packing mode gpuFraction asks for (a MIG profile, "timeslice", or no
	// preference) must be permitted for the tenancy class by the matrix:
	// the scheduler's own rule, so e.g. RegulatedMultiTenant + "timeslice" is
	// refused here and again at placement.
	requestedMode, modeErr := controller.GPUFractionToPackingMode(spec.GPUFraction)
	if modeErr != nil {
		errs = append(errs, fmt.Errorf("spec.gpuFraction: %w", modeErr))
	}

	knownClass := true
	switch spec.TenancyClass {
	case amphorav1beta1.TenancySingleTenant, amphorav1beta1.TenancyTrustedMultiTenant:
	case amphorav1beta1.TenancyRegulatedMultiTenant:
		// MIG-only, hardware-enforced isolation; the CRD documents
		// gpuFraction as required here.
		if spec.GPUFraction == "" {
			errs = append(errs, fmt.Errorf("spec.gpuFraction is required for %s: it is MIG-only", spec.TenancyClass))
		}
		// Regulated workloads must declare where they may run.
		if len(spec.AllowedRegions) == 0 {
			errs = append(errs, fmt.Errorf("spec.allowedRegions is required for %s: it must declare where it may run", spec.TenancyClass))
		}
	default:
		errs = append(errs, fmt.Errorf("spec.tenancyClass %q is not a known tenancy class", spec.TenancyClass))
		knownClass = false // the matrix check below would only repeat this
	}
	if knownClass && modeErr == nil && requestedMode != "" {
		if _, err := scheduler.ResolvePackingMode(spec.TenancyClass, requestedMode); err != nil {
			errs = append(errs, fmt.Errorf("spec.gpuFraction %q for tenancyClass %s: %w", spec.GPUFraction, spec.TenancyClass, err))
		}
	}

	errs = append(errs, validateRegions(spec.AllowedRegions)...)

	errs = append(errs, validateResources("spec.resources", derefResources(spec.Resources))...)
	if !hasExtendedResource(derefResources(spec.Resources)) && (spec.GPUFraction != "" || spec.TenancyClass == amphorav1beta1.TenancyRegulatedMultiTenant) {
		// gpuFraction and tenancyClass steer the Packing Scheduler; only a
		// resource request makes Kubernetes allocate and isolate a device.
		warnings = append(warnings, "spec.resources requests no GPU or MIG resource (for example nvidia.com/gpu): "+
			"gpuFraction and tenancyClass are placement policy only, so Kubernetes will not allocate or isolate a device for this model")
	}

	errs = append(errs, v.validateRollout(spec.Rollout)...)
	if err := controller.ValidateServerConfig(&spec, v.AllowRemoteCode); err != nil {
		errs = append(errs, err)
	}

	gate := spec.EvalGate
	if gate.CanaryConfigMapRef != "" {
		if problems := validation.IsDNS1123Subdomain(gate.CanaryConfigMapRef); len(problems) > 0 {
			errs = append(errs, fmt.Errorf("spec.evalGate.canaryConfigMapRef %q is not a valid ConfigMap name: %s",
				gate.CanaryConfigMapRef, strings.Join(problems, "; ")))
		}
		if !gate.Enabled {
			warnings = append(warnings, "spec.evalGate.canaryConfigMapRef is ignored unless spec.evalGate.enabled is true")
		}
	} else if gate.Enabled && gate.Checker == "" {
		warnings = append(warnings, "spec.evalGate.enabled has no canaryConfigMapRef or checker: only the latency "+
			"probe will run and output quality stays unverified")
	}

	return warnings, errors.Join(errs...)
}

// validateRegions checks spec.allowedRegions.
func validateRegions(regions []string) []error {
	var errs []error
	seen := map[string]struct{}{}
	for i, region := range regions {
		if strings.TrimSpace(region) == "" {
			errs = append(errs, fmt.Errorf("spec.allowedRegions[%d] must not be empty", i))
			continue
		}
		// Regions are matched against the topology.kubernetes.io/region node
		// label, so a value that is not a valid label value can never match.
		if problems := validation.IsValidLabelValue(region); len(problems) > 0 {
			errs = append(errs, fmt.Errorf("spec.allowedRegions[%d] %q cannot be a node region label value: %s",
				i, region, strings.Join(problems, "; ")))
		}
		if _, dup := seen[region]; dup {
			errs = append(errs, fmt.Errorf("spec.allowedRegions[%d]: duplicate region %q", i, region))
		}
		seen[region] = struct{}{}
	}
	return errs
}

// validateRollout checks spec.rollout, if set.
func (v *ModelDeploymentValidator) validateRollout(ro *amphorav1beta1.RolloutSpec) []error {
	if ro == nil {
		return nil
	}
	var errs []error
	if !v.MeasuresTraffic {
		errs = append(errs, errors.New("spec.rollout: the manager cannot read request counts "+
			"(--proxy-metrics-port, or --pod-tls-gateway-clients), so a rollout could not be judged"))
	}
	for i := 1; i < len(ro.Steps); i++ {
		if ro.Steps[i] <= ro.Steps[i-1] {
			errs = append(errs, fmt.Errorf("spec.rollout.steps must be strictly increasing: step %d (%d%%) "+
				"is not above step %d (%d%%)", i, ro.Steps[i], i-1, ro.Steps[i-1]))
			break
		}
	}
	return errs
}

// PausePoolValidator validates PausePool create/update.
type PausePoolValidator struct{}

var _ admission.CustomValidator = &PausePoolValidator{}

// ValidateCreate implements admission.CustomValidator.
func (v *PausePoolValidator) ValidateCreate(_ context.Context, obj runtime.Object) (admission.Warnings, error) {
	return validatePausePool(obj)
}

// ValidateUpdate implements admission.CustomValidator.
func (v *PausePoolValidator) ValidateUpdate(_ context.Context, _, newObj runtime.Object) (admission.Warnings, error) {
	return validatePausePool(newObj)
}

// ValidateDelete implements admission.CustomValidator; never called.
func (v *PausePoolValidator) ValidateDelete(context.Context, runtime.Object) (admission.Warnings, error) {
	return nil, nil
}

func validatePausePool(obj runtime.Object) (admission.Warnings, error) {
	pool, ok := obj.(*amphorav1beta1.PausePool)
	if !ok {
		return nil, fmt.Errorf("expected a PausePool, got %T", obj)
	}
	var errs []error
	spec := pool.Spec

	if problems := validation.IsDNS1123Subdomain(spec.NodeName); len(problems) > 0 {
		errs = append(errs, fmt.Errorf("spec.nodeName %q is not a valid node name: %s", spec.NodeName, strings.Join(problems, "; ")))
	}

	// Same check the PausePool reconciler applies, but at admission: the
	// declared slice must be a known form and permitted for the tenancy class
	// by the matrix. Node-dependent checks (existence, MIG capability)
	// stay in the reconciler since the node may not exist yet.
	mode, err := controller.GPUSliceToPackingMode(spec.GPUSlice)
	if err != nil {
		errs = append(errs, fmt.Errorf("spec.gpuSlice: %w", err))
	} else if _, err := scheduler.ResolvePackingMode(spec.TenancyClass, mode); err != nil {
		errs = append(errs, fmt.Errorf("spec.gpuSlice %q for tenancyClass %s: %w", spec.GPUSlice, spec.TenancyClass, err))
	}

	errs = append(errs, validateResources("spec.resources", derefResources(spec.Resources))...)
	var warnings admission.Warnings
	if !hasExtendedResource(derefResources(spec.Resources)) {
		warnings = append(warnings, "spec.resources requests no GPU or MIG resource (for example nvidia.com/gpu): "+
			"idle pods in this pool reserve no device, which is the point of a pool")
	}

	return warnings, errors.Join(errs...)
}
