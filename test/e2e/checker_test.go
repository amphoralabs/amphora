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
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const e2eChecker = "e2e-checker"

// modelDeploymentWithChecker is a deployment gated by the registered
// checker name.
func modelDeploymentWithChecker(name, checker string) string {
	return modelDeployment(name) + fmt.Sprintf(`  evalGate:
    enabled: true
    timeoutMillis: 5000
    checker: %s
`, checker)
}

var _ = Describe("eval-gate checker registered with the manager", Ordered, func() {
	BeforeAll(func() {
		By("running the stub as a checker service beside the manager")
		apply(fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata: {name: %[1]s, namespace: %[2]s}
spec:
  replicas: 1
  selector: {matchLabels: {app: %[1]s}}
  template:
    metadata: {labels: {app: %[1]s}}
    spec:
      containers:
      - name: checker
        image: amphora-stubmodel:e2e
        imagePullPolicy: IfNotPresent
        readinessProbe: {httpGet: {path: /health, port: 8000}, periodSeconds: 1}
---
apiVersion: v1
kind: Service
metadata: {name: %[1]s, namespace: %[2]s}
spec:
  selector: {app: %[1]s}
  ports: [{port: 8000}]
`, e2eChecker, systemNS))
		kubectl("rollout", "status", "deploy/"+e2eChecker, "-n", systemNS, "--timeout=120s")

		By("registering it with the manager")
		arg := fmt.Sprintf("--checker=%[1]s=http://%[1]s.%[2]s.svc:8000", e2eChecker, systemNS)
		kubectl("patch", "deploy/manager", "-n", systemNS, "--type=json", "-p",
			`[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"`+arg+`"}]`)
		// Only a manager with the checker registered admits a deployment that names it.
		waitForManagerRestart(modelDeploymentWithChecker("admission-warmup-checker", e2eChecker))
	})

	AfterAll(func() {
		_, _ = kubectlTry(verbDelete, kindMD, "e2e-checker-pass", "e2e-checker-refuse", "-n", nsDefault,
			"--ignore-not-found", "--timeout=120s")
		stopPodsNow("amphora.amphora.sh/hijacked-by in (e2e-checker-pass,e2e-checker-refuse)")
		_, _ = kubectlTry("rollout", "undo", "deploy/manager", "-n", systemNS)
		// Specs in other containers may run next and create through the webhook.
		waitForManagerRestart(modelDeployment("admission-warmup"))
		_, _ = kubectlTry(verbDelete, "deploy,svc", e2eChecker, "-n", systemNS, "--ignore-not-found")
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			logs, _ := kubectlTry("logs", "deploy/manager", "-n", systemNS, "--tail=80")
			objs, _ := kubectlTry(verbGet, "modeldeployments", "-n", nsDefault, "-o", "yaml")
			_, _ = fmt.Fprintf(GinkgoWriter, "--- manager logs ---\n%s\n--- objects ---\n%s\n", logs, objs)
		}
	})

	It("promotes a release its checker passes, after sending the checker's prompts to the pod", func() {
		const md = "e2e-checker-pass"
		apply(modelDeploymentWithChecker(md, e2eChecker))
		Eventually(func() string { return field(kindMD, md, "{.status.phase}") }, 4*time.Minute, 3*time.Second).
			Should(Equal("Serving"))
		Expect(field(kindMD, md, "{.status.conditions[?(@.type=='QualityVerified')].reason}")).
			To(Equal("CheckerPassed"))
		Expect(field(kindMD, md, "{.status.conditions[?(@.type=='QualityVerified')].message}")).
			To(ContainSubstring(`checker e2e-checker passed 1 cases: answered "4"`))
		deleteAndWait(kindMD, md)
	})

	It("never serves a release its checker refuses", func() {
		const md = "e2e-checker-refuse"
		apply(modelDeploymentWithChecker(md, e2eChecker))
		Eventually(func() string {
			return field(kindMD, md, "{.status.conditions[?(@.type=='QualityVerified')].reason}")
		}, 4*time.Minute, 3*time.Second).Should(Equal("CheckerFailed"))
		Expect(field(kindMD, md, "{.status.conditions[?(@.type=='QualityVerified')].message}")).
			To(ContainSubstring("refused the release"))
		Consistently(func() string { return field(kindMD, md, "{.status.phase}") }, 15*time.Second, 3*time.Second).
			ShouldNot(Equal("Serving"))
		Expect(field(kindMD, md, "{.status.endpoint}")).To(BeEmpty())
		deleteAndWait(kindMD, md)
	})

	It("rejects at admission a checker the manager does not know", func() {
		cmd := exec.Command(kubectlBin, verbApply, "-f", "-")
		cmd.Stdin = strings.NewReader(modelDeploymentWithChecker("e2e-checker-unknown", "not-registered"))
		out, err := cmd.CombinedOutput()
		Expect(err).To(HaveOccurred())
		Expect(string(out)).To(ContainSubstring("is not registered with the manager"))
	})
})
