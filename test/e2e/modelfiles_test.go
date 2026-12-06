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

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	ms "github.com/ramin-fazli/amphora/internal/modelverify/modelsigntest"
)

const (
	modelHostDir   = "/srv/amphora-e2e-models"
	modelClaim     = "e2e-models"
	modelPV        = "amphora-e2e-models"
	modelSigningCM = "amphora-model-signing"
	weightsName    = "weights/model.safetensors"
)

// modelDeploymentWithFiles is a deployment loading the model directory dir
// of the e2e volume, signed by dir's signature file (sig).
func modelDeploymentWithFiles(name, dir, sig string) string {
	return modelDeployment(name) + fmt.Sprintf(`  modelFiles:
    persistentVolumeClaim: %s
    path: %s
    signaturePath: %s
`, modelClaim, dir, sig)
}

var _ = Describe("model file signatures on a real cluster", Ordered, func() {
	BeforeAll(func() {
		By("signing a model directory, and making a tampered copy carrying the same signature")
		key := ms.NewKey(GinkgoT())
		files := map[string]string{"config.json": `{"hidden_size":8}`, weightsName: "tensor bytes"}
		good := ms.WriteFiles(GinkgoT(), files)
		sig := ms.SignDir(GinkgoT(), key, "tiny", good)

		// The volume's contents: models/good and models/bad with their
		// signatures beside them (outside the model directories).
		root := GinkgoT().TempDir()
		write := func(rel, data string) {
			p := filepath.Join(root, filepath.FromSlash(rel))
			Expect(os.MkdirAll(filepath.Dir(p), 0o755)).To(Succeed())
			Expect(os.WriteFile(p, []byte(data), 0o644)).To(Succeed())
		}
		for name, data := range files {
			write("models/good/"+name, data)
			if name == weightsName {
				data = "swapped tensor bytes"
			}
			write("models/bad/"+name, data)
		}
		write("models/good.sig", string(sig))
		write("models/bad.sig", string(sig))

		By("copying the files onto the kind node and exposing them as a read-only volume")
		node := os.Getenv("E2E_KIND_CLUSTER") + "-control-plane"
		for _, args := range [][]string{
			{"exec", node, "mkdir", "-p", modelHostDir},
			{"cp", root + "/.", node + ":" + modelHostDir},
		} {
			out, err := exec.Command("docker", args...).CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), "docker %v:\n%s", args, out)
		}
		apply(fmt.Sprintf(`apiVersion: v1
kind: PersistentVolume
metadata: {name: %[1]s}
spec:
  capacity: {storage: 1Gi}
  accessModes: [ReadOnlyMany]
  storageClassName: ""
  hostPath: {path: %[2]s, type: Directory}
  claimRef: {namespace: default, name: %[3]s}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: %[3]s, namespace: default}
spec:
  accessModes: [ReadOnlyMany]
  storageClassName: ""
  volumeName: %[1]s
  resources: {requests: {storage: 1Gi}}
`, modelPV, modelHostDir, modelClaim))
		Eventually(func() string { return field("pvc", modelClaim, "{.status.phase}") },
			time.Minute, 2*time.Second).Should(Equal("Bound"))

		By("giving the manager the model signing key and the verifier image")
		pub := strings.ReplaceAll(strings.TrimSpace(string(key.PublicPEM)), "\n", "\n    ")
		apply(fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata: {name: %s, namespace: %s}
data:
  model.pub: |
    %s
`, modelSigningCM, systemNS, pub))
		kubectl("patch", "deploy/manager", "-n", systemNS, "--type=json", "-p", `[
 {"op":"add","path":"/spec/template/spec/containers/0/args/-",
  "value":"--model-signing-public-key=/model-signing/model.pub"},
 {"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--model-verifier-image=amphora-modelverify:e2e"},
 {"op":"add","path":"/spec/template/spec/containers/0/volumeMounts/-",
  "value":{"name":"model-signing","mountPath":"/model-signing","readOnly":true}},
 {"op":"add","path":"/spec/template/spec/volumes/-",
  "value":{"name":"model-signing","configMap":{"name":"amphora-model-signing"}}}
]`)
		kubectl("rollout", "status", "deploy/manager", "-n", systemNS, "--timeout=180s")
		waitForAdmission()
	})

	AfterAll(func() {
		_, _ = kubectlTry(verbDelete, kindMD, "e2e-files-good", "e2e-files-bad", "-n", nsDefault,
			"--ignore-not-found", "--timeout=120s")
		_, _ = kubectlTry("rollout", "undo", "deploy/manager", "-n", systemNS)
		_, _ = kubectlTry("rollout", "status", "deploy/manager", "-n", systemNS, "--timeout=180s")
		// Specs in other containers may run next and create through the webhook.
		waitForAdmission()
		_, _ = kubectlTry(verbDelete, "configmap", modelSigningCM, "-n", systemNS, "--ignore-not-found")
		_, _ = kubectlTry(verbDelete, "pvc", modelClaim, "-n", nsDefault, "--ignore-not-found")
		_, _ = kubectlTry(verbDelete, "pv", modelPV, "--ignore-not-found")
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			logs, _ := kubectlTry("logs", "deploy/manager", "-n", systemNS, "--tail=80")
			objs, _ := kubectlTry(verbGet, "modeldeployments,pods", "-n", nsDefault, "-o", "yaml")
			_, _ = fmt.Fprintf(GinkgoWriter, "--- manager logs ---\n%s\n--- objects ---\n%s\n", logs, objs)
		}
	})

	It("serves a model whose files match their signature, and records their digest", func() {
		const name = "e2e-files-good"
		apply(modelDeploymentWithFiles(name, "models/good", "models/good.sig"))
		Eventually(func() string { return field(kindMD, name, "{.status.phase}") }, 4*time.Minute, 3*time.Second).
			Should(Equal("Serving"))
		Expect(field(kindMD, name, "{.status.modelFilesDigest}")).To(HavePrefix("sha256:"))
		Expect(field(kindMD, name, `{.status.conditions[?(@.type=="ModelFilesVerified")].status}`)).To(Equal("True"))
		Expect(field(kindPod, name+"-serve", "{.spec.initContainers[0].name}")).To(Equal("amphora-modelverify"))
		Expect(field(kindPod, name+"-serve", "{.status.initContainerStatuses[0].state.terminated.exitCode}")).
			To(Equal("0"))
		deleteAndWait(kindMD, name)
	})

	It("never starts a model whose files were changed after signing", func() {
		const name = "e2e-files-bad"
		apply(modelDeploymentWithFiles(name, "models/bad", "models/bad.sig"))
		Eventually(func() string {
			return field(kindMD, name, `{.status.conditions[?(@.type=="ModelFilesVerified")].reason}`)
		}, 4*time.Minute, 3*time.Second).Should(Equal("ModelFilesRefused"))
		Expect(field(kindMD, name, "{.status.phase}")).To(Equal("Rejected"))
		Expect(field(kindMD, name, "{.status.endpoint}")).To(BeEmpty())
		Expect(field(kindMD, name, `{.status.conditions[?(@.type=="ModelFilesVerified")].message}`)).
			To(ContainSubstring(weightsName))
		Consistently(func() string { return field(kindMD, name, "{.status.phase}") }, 15*time.Second, 3*time.Second).
			ShouldNot(Equal("Serving"))
		deleteAndWait(kindMD, name)
	})

	It("rejects at admission a signature inside the model directory", func() {
		cmd := exec.Command(kubectlBin, verbApply, "-f", "-")
		cmd.Stdin = strings.NewReader(modelDeploymentWithFiles("e2e-files-inside", "models/good", "models/good/x.sig"))
		out, err := cmd.CombinedOutput()
		Expect(err).To(HaveOccurred())
		Expect(string(out)).To(ContainSubstring("outside spec.modelFiles.path"))
	})
})
