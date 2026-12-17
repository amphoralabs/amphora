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
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	amphorav1alpha1 "github.com/ramin-fazli/amphora/api/v1alpha1"
	"github.com/ramin-fazli/amphora/internal/audit"
	"github.com/ramin-fazli/amphora/internal/modelverify"
	"github.com/ramin-fazli/amphora/internal/scheduler"
)

const (
	testModelVerifierImage = "registry.example/amphora-modelverify@sha256:" +
		"0000000000000000000000000000000000000000000000000000000000000000"
	testModelKeyPEM   = "-----BEGIN PUBLIC KEY-----\ntest\n-----END PUBLIC KEY-----\n"
	testModelClaim    = "model-weights"
	testModelPath     = "models/tiny"
	testModelSigPath  = "models/tiny.sig"
	testModelRootHex  = "1111111111111111111111111111111111111111111111111111111111111111"
	pathField         = "spec.modelFiles.path"
	verifiedReportMsg = `{"result":"verified","model":"tiny","digest":"` + testModelRootHex + `","files":3}`
)

// captureRecorder keeps the decisions sent to the audit record.
type captureRecorder struct {
	mu     sync.Mutex
	events []audit.Event
}

func (c *captureRecorder) Record(ev audit.Event) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, ev)
	return nil
}

func (c *captureRecorder) Flush(context.Context) error { return nil }

func (c *captureRecorder) kind(kind string) []audit.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []audit.Event
	for _, ev := range c.events {
		if ev.Kind == kind {
			out = append(out, ev)
		}
	}
	return out
}

var _ = Describe("Model file signature gate", func() {
	const nodeName = "gpu-node-modelfiles"
	ctx := context.Background()
	var (
		reconciler *ModelDeploymentReconciler
		recorder   *captureRecorder
	)

	BeforeEach(func() {
		recorder = &captureRecorder{}
		reconciler = &ModelDeploymentReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Scheduler: scheduler.NewScheduler(nil),
			ModelVerify: &ModelVerifyConfig{Image: testModelVerifierImage,
				Policy: modelverify.Policy{PublicKeys: []string{testModelKeyPEM}}},
			Audit: recorder,
		}
		Expect(k8sClient.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   nodeName,
			Labels: map[string]string{NodeVRAMLabel: "80000"},
		}})).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}})
		})
	})

	modelFiles := func() *amphorav1alpha1.ModelFilesSpec {
		return &amphorav1alpha1.ModelFilesSpec{
			PersistentVolumeClaim: testModelClaim, Path: testModelPath, SignaturePath: testModelSigPath,
		}
	}
	create := func(name string, mf *amphorav1alpha1.ModelFilesSpec) types.NamespacedName {
		key := types.NamespacedName{Name: name, Namespace: testNamespace}
		Expect(k8sClient.Create(ctx, &amphorav1alpha1.ModelDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: amphorav1alpha1.ModelDeploymentSpec{
				Image: testImage, TenancyClass: amphorav1alpha1.TenancySingleTenant, ModelFiles: mf,
			},
		})).To(Succeed())
		DeferCleanup(func() { deleteAndFinalize(ctx, reconciler, key) })
		return key
	}
	reconcileOnce := func(key types.NamespacedName) ctrl.Result {
		GinkgoHelper()
		res, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	get := func(key types.NamespacedName) amphorav1alpha1.ModelDeployment {
		GinkgoHelper()
		var md amphorav1alpha1.ModelDeployment
		Expect(k8sClient.Get(ctx, key, &md)).To(Succeed())
		return md
	}
	servePod := func(key types.NamespacedName) (*corev1.Pod, error) {
		var pod corev1.Pod
		err := k8sClient.Get(ctx, types.NamespacedName{Name: key.Name + "-serve", Namespace: testNamespace}, &pod)
		if err == nil && !pod.DeletionTimestamp.IsZero() {
			return nil, apierrors.NewNotFound(corev1.Resource("pods"), pod.Name)
		}
		return &pod, err
	}
	// finishVerification stands in for the kubelet: the verification step
	// exited with code and wrote message as its termination message. With
	// restarting, it is being run again and the result is its last run's.
	finishVerification := func(key types.NamespacedName, code int32, message string, restarting bool) {
		GinkgoHelper()
		pod, err := servePod(key)
		Expect(err).NotTo(HaveOccurred())
		term := &corev1.ContainerStateTerminated{ExitCode: code, Message: message, Reason: "Completed"}
		st := corev1.ContainerStatus{Name: modelVerifyContainer, Image: testModelVerifierImage}
		if restarting {
			st.State.Running = &corev1.ContainerStateRunning{}
			st.LastTerminationState.Terminated = term
			st.RestartCount = 1
		} else {
			st.State.Terminated = term
		}
		pod.Status.InitContainerStatuses = []corev1.ContainerStatus{st}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}
	condition := func(key types.NamespacedName) *metav1.Condition {
		md := get(key)
		return meta.FindStatusCondition(md.Status.Conditions, conditionModelFilesVerified)
	}

	It("verifies the files in an init container before the server starts, read-only, and never in a pool pod", func() {
		key := create("modelfiles-pod", modelFiles())
		reconcileOnce(key)
		reconcileOnce(key)

		pod, err := servePod(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(pod.Labels).To(HaveKeyWithValue(coldStartLabel, labelValueTrue), "never a hijacked pool pod")
		Expect(pod.Spec.InitContainers).To(HaveLen(1))
		ic := pod.Spec.InitContainers[0]
		Expect(ic.Name).To(Equal(modelVerifyContainer))
		Expect(ic.Image).To(Equal(testModelVerifierImage))
		Expect(ic.Args).To(Equal([]string{
			"-model-dir", modelVolumeRoot + "/" + testModelPath,
			"-signature", modelVolumeRoot + "/" + testModelSigPath,
			"-public-key-env", modelSigningKeyEnv, "-termination-log", terminationLogPath,
		}))
		Expect(ic.Env).To(ContainElement(corev1.EnvVar{Name: modelSigningKeyEnv, Value: testModelKeyPEM}))
		Expect(ic.VolumeMounts).To(ConsistOf(corev1.VolumeMount{
			Name: modelFilesVolume, MountPath: modelVolumeRoot, ReadOnly: true}))
		Expect(*ic.SecurityContext.ReadOnlyRootFilesystem).To(BeTrue())
		Expect(ic.Resources.Requests).To(Equal(ic.Resources.Limits))

		Expect(pod.Spec.Containers[0].VolumeMounts).To(ContainElement(corev1.VolumeMount{
			Name: modelFilesVolume, MountPath: defaultModelMount, SubPath: testModelPath, ReadOnly: true}))
		var vol *corev1.Volume
		for i := range pod.Spec.Volumes {
			if pod.Spec.Volumes[i].Name == modelFilesVolume {
				vol = &pod.Spec.Volumes[i]
			}
		}
		Expect(vol).NotTo(BeNil())
		Expect(vol.PersistentVolumeClaim.ClaimName).To(Equal(testModelClaim))
		Expect(vol.PersistentVolumeClaim.ReadOnly).To(BeTrue())
		Expect(get(key).Status.Phase).To(Equal(PhaseWarming))
	})

	It("records a pass with the files' digest, and keeps the deployment warming until the pod is ready", func() {
		key := create("modelfiles-pass", modelFiles())
		reconcileOnce(key)
		reconcileOnce(key)
		finishVerification(key, 0, verifiedReportMsg, false)
		reconcileOnce(key)

		md := get(key)
		Expect(md.Status.Phase).To(Equal(PhaseWarming))
		Expect(md.Status.ModelFilesDigest).To(Equal("sha256:" + testModelRootHex))
		c := condition(key)
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(c.Reason).To(Equal(reasonModelFilesVerified))
		passes := recorder.kind(auditKindModelFiles)
		Expect(passes).To(HaveLen(1))
		Expect(passes[0].Decision).To(Equal(auditDecisionPass))
		Expect(passes[0].Details).To(HaveKeyWithValue(auditDetailModelDigest, "sha256:"+testModelRootHex))

		reconcileOnce(key)
		Expect(recorder.kind(auditKindModelFiles)).To(HaveLen(1), "a pass is recorded once")
	})

	// Fail closed: files that do not match their signature never serve, the
	// pod is removed, and no new pod is started until the retry interval.
	It("rejects the deployment and removes the pod when the files are refused, then retries later", func() {
		key := create("modelfiles-refused", modelFiles())
		reconcileOnce(key)
		reconcileOnce(key)
		finishVerification(key, exitModelRefused,
			`{"result":"refused","error":"model files do not match the signature: 1 changed (weights.bin)"}`, true)
		res := reconcileOnce(key)

		md := get(key)
		Expect(md.Status.Phase).To(Equal(PhaseRejected))
		Expect(md.Status.Endpoint).To(BeEmpty())
		Expect(md.Status.ActivePod).To(BeEmpty())
		Expect(md.Status.ModelFilesDigest).To(BeEmpty())
		c := condition(key)
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal(reasonModelFilesRefused))
		Expect(c.Message).To(ContainSubstring("1 changed (weights.bin)"))
		Expect(res.RequeueAfter).To(Equal(modelRefusedRetry))
		_, err := servePod(key)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the refused pod must be removed")
		_, placed := reconciler.Scheduler.Placement(key.String())
		Expect(placed).To(BeFalse())
		refusals := recorder.kind(auditKindModelFiles)
		Expect(refusals).To(HaveLen(1))
		Expect(refusals[0].Decision).To(Equal(auditDecisionRefuse))

		By("no new pod within the retry interval")
		// envtest has no garbage collector or kubelet: finish the deletion.
		if pod, err := servePod(key); err == nil {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)))).To(Succeed())
		}
		res = reconcileOnce(key)
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		Expect(res.RequeueAfter).To(BeNumerically("<=", modelRefusedRetry))
		_, err = servePod(key)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(get(key).Status.Phase).To(Equal(PhaseRejected))

		By("after the interval a fresh pod verifies the files again")
		saved := modelRefusedRetry
		modelRefusedRetry = 0
		DeferCleanup(func() { modelRefusedRetry = saved })
		Eventually(func() error { reconcileOnce(key); _, err := servePod(key); return err }).
			WithTimeout(10 * time.Second).Should(Succeed())
	})

	It("keeps a pod whose check could not run (it is retried) without serving it", func() {
		key := create("modelfiles-error", modelFiles())
		reconcileOnce(key)
		reconcileOnce(key)
		finishVerification(key, 2, `{"result":"error","error":"open /amphora/model-volume/models/tiny.sig: permission denied"}`,
			true)
		reconcileOnce(key)

		md := get(key)
		Expect(md.Status.Phase).To(Equal(PhaseWarming))
		Expect(md.Status.ModelFilesDigest).To(BeEmpty())
		c := condition(key)
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal(reasonModelVerifyError))
		Expect(c.Message).To(ContainSubstring("permission denied"))
		_, err := servePod(key)
		Expect(err).NotTo(HaveOccurred())
	})

	It("replaces a pod that lacks the verification step", func() {
		key := create("modelfiles-nostep", modelFiles())
		reconcileOnce(key)
		Expect(k8sClient.Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name + "-serve", Namespace: testNamespace,
				Labels: map[string]string{hijackedByLabel: key.Name}},
			Spec: corev1.PodSpec{NodeName: nodeName, Containers: []corev1.Container{{Name: "model", Image: testImage}}},
		})).To(Succeed())
		reconcileOnce(key)

		_, err := servePod(key)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "a pod without the verification step must not be kept")
		Expect(get(key).Status.Phase).To(Equal(PhasePending))
	})

	It("rejects a deployment with model files when verification is not configured, and starts no pod", func() {
		reconciler.ModelVerify = nil
		key := create("modelfiles-off", modelFiles())
		reconcileOnce(key)
		reconcileOnce(key)

		Expect(get(key).Status.Phase).To(Equal(PhaseRejected))
		Expect(condition(key).Reason).To(Equal(reasonModelVerifyNotConfigured))
		_, err := servePod(key)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("rejects a signature inside the model directory, and starts no pod", func() {
		mf := modelFiles()
		mf.SignaturePath = testModelPath + "/model.sig"
		key := create("modelfiles-badpath", mf)
		reconcileOnce(key)
		reconcileOnce(key)

		Expect(get(key).Status.Phase).To(Equal(PhaseRejected))
		Expect(condition(key).Reason).To(Equal(reasonModelFilesInvalid))
		_, err := servePod(key)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("does not change deployments without model files", func() {
		key := create("modelfiles-none", nil)
		reconcileOnce(key)
		reconcileOnce(key)

		pod, err := servePod(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(pod.Spec.InitContainers).To(BeEmpty())
		Expect(condition(key)).To(BeNil())
	})

	It("refuses changing modelFiles after creation", func() {
		key := create("modelfiles-immutable", modelFiles())
		md := get(key)
		md.Spec.ModelFiles.Path = "models/other"
		err := k8sClient.Update(ctx, &md)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("modelFiles is immutable"))
	})
})

func TestValidateModelFiles(t *testing.T) {
	valid := amphorav1alpha1.ModelFilesSpec{PersistentVolumeClaim: "w", Path: "m/tiny", SignaturePath: "m/tiny.sig"}
	for _, tc := range []struct {
		name   string
		change func(*amphorav1alpha1.ModelFilesSpec)
		want   string
	}{
		{"valid", func(*amphorav1alpha1.ModelFilesSpec) {}, ""},
		{"valid mount path", func(m *amphorav1alpha1.ModelFilesSpec) { m.MountPath = "/srv/model" }, ""},
		{"signature next to a prefix-sharing dir", func(m *amphorav1alpha1.ModelFilesSpec) {
			m.SignaturePath = "m/tiny2.sig"
		}, ""},
		{"absolute path", func(m *amphorav1alpha1.ModelFilesSpec) { m.Path = "/m" }, pathField},
		{"escaping path", func(m *amphorav1alpha1.ModelFilesSpec) { m.Path = "../m" }, pathField},
		{"unclean path", func(m *amphorav1alpha1.ModelFilesSpec) { m.Path = "m//tiny" }, pathField},
		{"volume root", func(m *amphorav1alpha1.ModelFilesSpec) { m.Path = "." }, pathField},
		{"signature inside the model", func(m *amphorav1alpha1.ModelFilesSpec) {
			m.SignaturePath = "m/tiny/model.sig"
		}, "outside"},
		{"signature is the model dir", func(m *amphorav1alpha1.ModelFilesSpec) { m.SignaturePath = "m/tiny" }, "outside"},
		{"escaping signature", func(m *amphorav1alpha1.ModelFilesSpec) {
			m.SignaturePath = "../x.sig"
		}, "spec.modelFiles.signaturePath"},
		{"relative mount", func(m *amphorav1alpha1.ModelFilesSpec) { m.MountPath = "models" }, "mountPath"},
		{"root mount", func(m *amphorav1alpha1.ModelFilesSpec) { m.MountPath = "/" }, "mountPath"},
		{"no claim", func(m *amphorav1alpha1.ModelFilesSpec) { m.PersistentVolumeClaim = "" }, "persistentVolumeClaim"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mf := valid
			tc.change(&mf)
			err := ValidateModelFiles(&mf)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("ValidateModelFiles = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ValidateModelFiles = %v, want an error mentioning %q", err, tc.want)
			}
		})
	}
}
