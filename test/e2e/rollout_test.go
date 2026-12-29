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
	rolloutMD = "e2e-rollout"
	// stubFailingImage passes the eval gate but fails every other request.
	stubFailingImage = "amphora-stubmodel:e2e-failing"
	stubImage        = "amphora-stubmodel:e2e"
	rolloutRequests  = 20
	codeMarker       = "code="
)

// rolloutTo changes rolloutMD's image (a new release) and returns the new
// generation.
func rolloutTo(image string) string {
	kubectl("patch", kindMD, rolloutMD, "-n", nsDefault, "--type=merge", "-p",
		fmt.Sprintf(`{"spec":{"image":%q}}`, image))
	return field(kindMD, rolloutMD, "{.metadata.generation}")
}

// burst sends rolloutRequests requests through the proxy from one pod and
// returns how many got each status code.
func burst(pod string) map[string]int {
	GinkgoHelper()
	args := make([]string, 0, 7+rolloutRequests)
	args = append(args, "-s", "-m", "5", "-w", "\n"+codeMarker+"%{http_code}\n", "-H",
		"X-Amphora-Model: "+modelKeyPrefix+rolloutMD)
	for range rolloutRequests {
		args = append(args, proxyURL)
	}
	out, err := curlPod(pod, 60, args...)
	Expect(err).NotTo(HaveOccurred(), out)
	codes := map[string]int{}
	for _, line := range strings.Split(out, "\n") {
		if code, ok := strings.CutPrefix(line, codeMarker); ok {
			codes[code]++
		}
	}
	return codes
}

var _ = Describe("rolling out a new version gradually", Ordered, func() {
	AfterAll(func() {
		_, _ = kubectlTry(verbDelete, kindMD, rolloutMD, "-n", nsDefault, "--ignore-not-found", "--timeout=120s")
		stopPodsNow("amphora.amphora.sh/hijacked-by=" + rolloutMD)
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			logs, _ := kubectlTry("logs", "deploy/manager", "-n", systemNS, "--tail=80")
			objs, _ := kubectlTry(verbGet, "modeldeployment/"+rolloutMD, "pods", "-n", nsDefault, "-o", "yaml")
			_, _ = fmt.Fprintf(GinkgoWriter, "--- manager logs ---\n%s\n--- objects ---\n%s\n", logs, objs)
		}
	})

	It("serves the first version", func() {
		apply(modelDeployment(rolloutMD) + `  rollout:
    steps: [50]
    stepSeconds: 20
`)
		Eventually(func() string { return field(kindMD, rolloutMD, "{.status.phase}") }, 4*time.Minute, 3*time.Second).
			Should(Equal("Serving"))
	})

	It("rolls back a new version whose requests fail, while the old one keeps serving", func() {
		endpoint := field(kindMD, rolloutMD, "{.status.endpoint}")
		gen := rolloutTo(stubFailingImage)
		Eventually(func() string { return field(kindMD, rolloutMD, "{.status.rollout.weight}") },
			4*time.Minute, 2*time.Second).Should(Equal("50"))
		Expect(field(kindMD, rolloutMD, "{.status.rollout.pod}")).To(Equal(rolloutMD + "-serve-" + gen))

		codes := burst("curl-rollout-bad")
		Expect(codes["500"]).To(BeNumerically(">", 0), "some requests reached the new version: %v", codes)
		Expect(codes["200"]).To(BeNumerically(">", 0), "the rest reached the old one: %v", codes)

		Eventually(func() string { return field(kindMD, rolloutMD, "{.status.evalFailures}") },
			time.Minute, time.Second).Should(Equal("1"))
		Expect(field(kindMD, rolloutMD, "{.status.endpoint}")).To(Equal(endpoint))
		Expect(field(kindMD, rolloutMD, "{.status.activePod}")).To(Equal(rolloutMD + "-serve"))
	})

	It("moves all traffic to a new version that keeps answering", func() {
		gen := rolloutTo(stubImage)
		Eventually(func() string { return field(kindMD, rolloutMD, "{.status.rollout.pod}") },
			4*time.Minute, 2*time.Second).Should(Equal(rolloutMD + "-serve-" + gen))
		codes := burst("curl-rollout-good")
		Expect(codes).To(Equal(map[string]int{"200": rolloutRequests}))

		Eventually(func() string { return field(kindMD, rolloutMD, "{.status.activePod}") },
			2*time.Minute, 2*time.Second).Should(Equal(rolloutMD + "-serve-" + gen))
		Expect(field(kindMD, rolloutMD, "{.status.rollout}")).To(BeEmpty())
		Expect(field(kindMD, rolloutMD, releasedCond+".status}")).To(Equal("True"))
		Expect(burst("curl-rollout-after")).To(Equal(map[string]int{"200": rolloutRequests}))
	})
})
