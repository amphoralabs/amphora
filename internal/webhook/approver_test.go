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
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
	"github.com/amphoralabs/amphora/internal/controller"
)

const (
	alice = "alice"
	bob   = "bob"
)

func approvalOf(image, approve, by string) *amphorav1beta1.ModelDeployment {
	md := &amphorav1beta1.ModelDeployment{}
	md.APIVersion, md.Kind = amphorav1beta1.GroupVersion.String(), "ModelDeployment"
	md.Spec.Image = image
	md.Spec.TenancyClass = amphorav1beta1.TenancySingleTenant
	md.Annotations = map[string]string{"example.com/note": "kept"}
	if approve != "" {
		md.Annotations[controller.ApprovePromotionAnnotation] = approve
	}
	if by != "" {
		md.Annotations[controller.ApprovedByAnnotation] = by
	}
	return md
}

func approvalRequest(t *testing.T, old, obj *amphorav1beta1.ModelDeployment, user string) admission.Request {
	t.Helper()
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Operation: admissionv1.Create,
		Object: runtime.RawExtension{Raw: raw}, UserInfo: authenticationv1.UserInfo{Username: user}}}
	if old != nil {
		req.Operation = admissionv1.Update
		if req.OldObject.Raw, err = json.Marshal(old); err != nil {
			t.Fatal(err)
		}
	}
	return req
}

// TestApproverStamp also proves the validator accepts exactly what the stamp
// writes and refuses the object as the caller sent it whenever that differs.
func TestApproverStamp(t *testing.T) {
	const img, next = "registry/a:1", "registry/a:2"
	cases := []struct {
		name     string
		old, obj *amphorav1beta1.ModelDeployment
		want     string
	}{
		{"no approval", approvalOf(img, "", ""), approvalOf(img, "", ""), ""},
		{"new approval", approvalOf(img, "", ""), approvalOf(img, "true", ""), bob},
		{"new approval in someone else's name", approvalOf(img, "", ""), approvalOf(img, "true", alice), bob},
		{"approved at creation in someone else's name", nil, approvalOf(img, "true", alice), bob},
		{"name without an approval", approvalOf(img, "", ""), approvalOf(img, "", alice), ""},
		{"value other than true approves nothing", approvalOf(img, "", ""), approvalOf(img, "yes", alice), ""},
		{"waiting approval keeps its account", approvalOf(img, "true", alice), approvalOf(img, "true", alice), alice},
		{"waiting approval cannot change account", approvalOf(img, "true", alice), approvalOf(img, "true", "carol"), alice},
		{"waiting approval cannot lose its account", approvalOf(img, "true", alice), approvalOf(img, "true", ""), alice},
		{"spec changed under a waiting approval", approvalOf(img, "true", alice), approvalOf(next, "true", alice), bob},
		{"approval withdrawn", approvalOf(img, "true", alice), approvalOf(img, "", alice), ""},
	}
	v := &ModelDeploymentValidator{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := approvalRequest(t, tc.old, tc.obj, bob)
			resp := approverStamp{}.Handle(context.Background(), req)
			if !resp.Allowed {
				t.Fatalf("refused: %+v", resp.Result)
			}
			got := tc.obj.DeepCopy()
			for _, p := range resp.Patches {
				if p.Path != "/metadata/annotations/amphora.amphora.sh~1promotion-approved-by" {
					t.Fatalf("the stamp changes %s", p.Path)
				}
				if p.Operation == "remove" {
					delete(got.Annotations, controller.ApprovedByAnnotation)
				} else {
					got.Annotations[controller.ApprovedByAnnotation] = p.Value.(string)
				}
			}
			by, stamped := got.Annotations[controller.ApprovedByAnnotation]
			if by != tc.want || stamped != (tc.want != "") {
				t.Errorf("approved by %q (present %v), want %q", by, stamped, tc.want)
			}

			ctx := admission.NewContextWithRequest(context.Background(), req)
			validate := func(obj *amphorav1beta1.ModelDeployment) error {
				if tc.old == nil {
					_, err := v.ValidateCreate(ctx, obj)
					return err
				}
				_, err := v.ValidateUpdate(ctx, tc.old, obj)
				return err
			}
			if err := validate(got); err != nil {
				t.Errorf("the validator refused the stamped object: %v", err)
			}
			if sent := tc.obj.Annotations[controller.ApprovedByAnnotation]; sent != tc.want {
				if err := validate(tc.obj); err == nil {
					t.Errorf("the validator accepted approver %q, want %q", sent, tc.want)
				}
			}
		})
	}
}

func TestApprovalWithoutAnAccountIsRefused(t *testing.T) {
	v := &ModelDeploymentValidator{}
	old, obj := approvalOf("registry/a:1", "", ""), approvalOf("registry/a:1", "true", "")
	if _, err := v.ValidateUpdate(context.Background(), old, obj); err == nil {
		t.Error("an approval outside an admission request was accepted")
	}
	ctx := admission.NewContextWithRequest(context.Background(), approvalRequest(t, old, obj, ""))
	if _, err := v.ValidateUpdate(ctx, old, obj); err == nil {
		t.Error("an approval without an account was accepted")
	}
}
