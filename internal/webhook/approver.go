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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
	"github.com/amphoralabs/amphora/internal/controller"
)

// approverPath is where the API server sends ModelDeployments to be stamped.
const approverPath = "/mutate-amphora-amphora-sh-v1beta1-modeldeployment"

//+kubebuilder:webhook:path=/mutate-amphora-amphora-sh-v1beta1-modeldeployment,mutating=true,failurePolicy=fail,sideEffects=None,groups=amphora.amphora.sh,resources=modeldeployments,verbs=create;update,versions=v1beta1,name=mmodeldeployment.amphora.sh,admissionReviewVersions=v1

// approverStamp writes the account that approves a paused promotion next to
// its approval, for the audit record: only the API server knows who made a
// change. It touches nothing but that annotation. ModelDeploymentValidator
// refuses an object whose stamp is not what this webhook would have written.
type approverStamp struct{}

func setupApproverStamp(mgr ctrl.Manager) {
	mgr.GetWebhookServer().Register(approverPath, &admission.Webhook{Handler: approverStamp{}})
}

// Handle implements admission.Handler.
func (approverStamp) Handle(_ context.Context, req admission.Request) admission.Response {
	var obj, old amphorav1beta1.ModelDeployment
	if err := json.Unmarshal(req.Object.Raw, &obj); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if req.Operation == admissionv1.Update {
		if err := json.Unmarshal(req.OldObject.Raw, &old); err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}
	}
	want := approver(&old, &obj, req.UserInfo.Username)
	got, stamped := obj.Annotations[controller.ApprovedByAnnotation]
	if got == want && stamped == (want != "") {
		return admission.Allowed("")
	}
	// Patch the object as it was sent, not as this version of the API types
	// would write it.
	var raw unstructured.Unstructured
	if err := raw.UnmarshalJSON(req.Object.Raw); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	annotations := raw.GetAnnotations()
	if want == "" {
		delete(annotations, controller.ApprovedByAnnotation)
	} else {
		annotations[controller.ApprovedByAnnotation] = want
	}
	raw.SetAnnotations(annotations)
	patched, err := raw.MarshalJSON()
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	return admission.PatchResponseFromRaw(req.Object.Raw, patched)
}

// approver returns the account to stamp on obj when user changes old to obj:
// "" without an approval, user for a new approval, and the account already on
// record while the same approval waits. A change of the spec under a waiting
// approval makes user the approver: the first one never saw that version.
func approver(old, obj *amphorav1beta1.ModelDeployment, user string) string {
	if !approved(obj) {
		return ""
	}
	if approved(old) && equality.Semantic.DeepEqual(old.Spec, obj.Spec) {
		return old.Annotations[controller.ApprovedByAnnotation]
	}
	return user
}

func approved(md *amphorav1beta1.ModelDeployment) bool {
	return md.Annotations[controller.ApprovePromotionAnnotation] == "true"
}

// validateApprover refuses an approval whose stamp is not the approving
// account, whoever wrote it.
func validateApprover(ctx context.Context, oldObj, newObj runtime.Object) error {
	old, okOld := oldObj.(*amphorav1beta1.ModelDeployment)
	obj, okNew := newObj.(*amphorav1beta1.ModelDeployment)
	if !okOld || !okNew {
		return fmt.Errorf("expected ModelDeployments, got %T and %T", oldObj, newObj)
	}
	got := obj.Annotations[controller.ApprovedByAnnotation]
	user := ""
	if approved(obj) {
		req, err := admission.RequestFromContext(ctx)
		if err != nil {
			return fmt.Errorf("the approving account is unknown: %w", err)
		}
		if user = req.UserInfo.Username; user == "" {
			return errors.New("the approving account is unknown")
		}
	}
	if want := approver(old, obj, user); got != want {
		return fmt.Errorf("metadata.annotations[%s] is %q, want %q: it is set by Amphora, not by callers",
			controller.ApprovedByAnnotation, got, want)
	}
	return nil
}
