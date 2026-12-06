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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	releaseMD     = "e2e-release"
	releaseBadCM  = "release-bad"
	releaseGoodCM = "release-good"
	releasedCond  = "{.status.conditions[?(@.type=='Released')]"
)

// gateWithCanaries patches releaseMD's eval gate to use the canary
// ConfigMap cm, which changes its spec (a new release).
func gateWithCanaries(cm string) {
	kubectl("patch", kindMD, releaseMD, "-n", nsDefault, "--type=merge", "-p", fmt.Sprintf(
		`{"spec":{"evalGate":{"enabled":true,"timeoutMillis":5000,"canaryConfigMapRef":%q}}}`, cm))
}

var _ = Describe("releasing a changed spec of a Serving deployment", Ordered, func() {
	AfterAll(func() {
		_, _ = kubectlTry(verbDelete, kindMD, releaseMD, "-n", nsDefault, "--ignore-not-found", "--timeout=120s")
		_, _ = kubectlTry(verbDelete, "configmap", releaseBadCM, releaseGoodCM, "-n", nsDefault, "--ignore-not-found")
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			logs, _ := kubectlTry("logs", "deploy/manager", "-n", systemNS, "--tail=80")
			objs, _ := kubectlTry(verbGet, "modeldeployment/"+releaseMD, "pods", "-n", nsDefault, "-o", "yaml")
			_, _ = fmt.Fprintf(GinkgoWriter, "--- manager logs ---\n%s\n--- objects ---\n%s\n", logs, objs)
		}
	})

	It("serves the first version", func() {
		apply(canaryConfigMap(releaseBadCM, "5")) // the stub answers "4"
		apply(canaryConfigMap(releaseGoodCM, "4"))
		apply(modelDeployment(releaseMD))
		Eventually(func() string { return field(kindMD, releaseMD, "{.status.phase}") }, 4*time.Minute, 3*time.Second).
			Should(Equal("Serving"))
		Expect(field(kindMD, releaseMD, "{.status.activePod}")).To(Equal(releaseMD + "-serve"))
	})

	It("keeps the old version serving while a failing new version is tried and removed", func() {
		endpoint := field(kindMD, releaseMD, "{.status.endpoint}")
		gateWithCanaries(releaseBadCM)
		// Failed, or paused after repeated failures: either way refused.
		Eventually(func() string { return field(kindMD, releaseMD, releasedCond+".reason}") },
			4*time.Minute, 2*time.Second).Should(BeElementOf("ReleaseFailed", "ReleasePaused"))
		Expect(field(kindMD, releaseMD, "{.status.candidatePod}")).To(BeEmpty())
		Expect(field(kindMD, releaseMD, "{.status.phase}")).To(Equal("Serving"))
		Expect(field(kindMD, releaseMD, "{.status.endpoint}")).To(Equal(endpoint))
		Expect(field(kindMD, releaseMD, "{.status.activePod}")).To(Equal(releaseMD + "-serve"))
		out, err := viaProxy("curl-release-during", modelKeyPrefix+releaseMD, 10)
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).To(ContainSubstring("model=" + releaseMD))
	})

	It("switches traffic to a new version that passes, then removes the old pod", func() {
		before := field(kindMD, releaseMD, "{.status.endpoint}")
		gateWithCanaries(releaseGoodCM)
		gen := field(kindMD, releaseMD, "{.metadata.generation}")
		Eventually(func() string { return field(kindMD, releaseMD, "{.status.activePod}") },
			4*time.Minute, 2*time.Second).Should(Equal(releaseMD + "-serve-" + gen))
		Expect(field(kindMD, releaseMD, "{.status.phase}")).To(Equal("Serving"))
		Expect(field(kindMD, releaseMD, releasedCond+".status}")).To(Equal("True"))
		Expect(field(kindMD, releaseMD, "{.status.endpoint}")).NotTo(Equal(before))
		Eventually(func() string {
			out, _ := kubectlTry(verbGet, "pods", "-n", nsDefault, "-l", "amphora.amphora.sh/hijacked-by="+releaseMD,
				"-o", "jsonpath={.items[*].metadata.name}")
			return strings.TrimSpace(out)
		}, 2*time.Minute, 2*time.Second).Should(Equal(releaseMD + "-serve-" + gen))
		out, err := viaProxy("curl-release-after", modelKeyPrefix+releaseMD, 10)
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).To(ContainSubstring("model=" + releaseMD))
	})
})
