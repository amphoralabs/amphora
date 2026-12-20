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

const (
	gatedNS     = "e2e-gated"
	regionAnnot = "amphora.amphora.sh/allowed-regions"
)

// plainServer is a Deployment of the stub model, as a team would run a model
// server without Amphora.
func plainServer(name string) string {
	return fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata: {name: %[1]s, namespace: %[2]s}
spec:
  replicas: 1
  selector: {matchLabels: {app: %[1]s}}
  template:
    metadata: {labels: {app: %[1]s}}
    spec:
      containers:
      - name: server
        image: amphora-stubmodel:e2e
        imagePullPolicy: IfNotPresent
`, name, gatedNS)
}

func gatedPodField(name, jsonpath string) string {
	out, err := kubectlTry(verbGet, kindPod, name, "-n", gatedNS, "-o", "jsonpath="+jsonpath)
	if err != nil {
		return "" // kubectl prints its error to the output
	}
	return out
}

// podOf returns the name of the Deployment's pod, once there is one.
func podOf(app string) string {
	out, err := kubectlTry(verbGet, "pods", "-n", gatedNS, "-l", "app="+app, "-o", "jsonpath={.items[0].metadata.name}")
	if err != nil {
		return "" // kubectl prints its error to the output
	}
	return out
}

// gatedSince returns the namespace's gated-since stamp, or "".
func gatedSince() string {
	out, err := kubectlTry(verbGet, "namespace", gatedNS, "-o",
		`jsonpath={.metadata.annotations.amphora\.amphora\.sh/gated-since}`)
	if err != nil {
		return ""
	}
	return out
}

var _ = Describe("pod gate for model servers Amphora does not run", Ordered, func() {
	BeforeAll(func() {
		kubectl("create", "namespace", gatedNS)
		kubectl("annotate", "namespace", gatedNS, regionAnnot+"=eu-west-1")
		kubectl("label", "namespace", gatedNS, "amphora.amphora.sh/gate=enforce")
		// As the install guide says: servers go in once the namespace is stamped.
		Eventually(func() string { return gatedSince() }, time.Minute, time.Second).ShouldNot(BeEmpty())
	})

	AfterAll(func() {
		_, _ = kubectlTry(verbDelete, "namespace", gatedNS, "--wait=false")
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			logs, _ := kubectlTry("logs", "deploy/manager", "-n", systemNS, "--tail=80")
			objs, _ := kubectlTry(verbGet, "deploy,rs,pods,events", "-n", gatedNS, "-o", "wide")
			_, _ = fmt.Fprintf(GinkgoWriter, "--- manager logs ---\n%s\n--- objects ---\n%s\n", logs, objs)
		}
	})

	It("admits a server's pods and keeps them to the namespace's allowed regions", func() {
		apply(plainServer("in-region"))
		Eventually(func() string { return podOf("in-region") }, time.Minute, 2*time.Second).ShouldNot(BeEmpty())
		pod := podOf("in-region")
		Expect(gatedPodField(pod, "{.spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution"+
			".nodeSelectorTerms[0].matchExpressions[0].values[0]}")).To(Equal("eu-west-1"))
		Eventually(func() string { return gatedPodField(pod, "{.status.phase}") }, 2*time.Minute, 2*time.Second).
			Should(Equal("Running"))
	})

	It("stamps the namespace with the time from which its pods went through the gate", func() {
		since, err := time.Parse(time.RFC3339, gatedSince())
		Expect(err).NotTo(HaveOccurred())
		created, err := time.Parse(time.RFC3339, gatedPodField(podOf("in-region"), "{.metadata.creationTimestamp}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(created.Before(since)).To(BeFalse(), "the admitted pod (%s) predates the stamp (%s)", created, since)
	})

	It("blocks outbound connections of every pod in the namespace with the shipped policy", func() {
		ip := gatedPodField(podOf("in-region"), "{.status.podIP}")
		Expect(ip).NotTo(BeEmpty())
		proxyIP := kubectl(verbGet, "svc", "proxy", "-n", systemNS, "-o", "jsonpath={.spec.clusterIP}")
		dial := fmt.Sprintf("http://%s:8000/dial?addr=%s:8080", ip, proxyIP)

		By("control: before the policy, the server can connect out")
		out, err := curlPod("gated-dial-before", 15, "-sS", "-m", "10", dial)
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).To(Equal("open"))

		By("after applying it, its outbound connections are blocked")
		kubectl(verbApply, "-n", gatedNS, "-f", "../../config/networkpolicy/gated-namespace-egress.yaml")
		Eventually(func() string {
			out, _ := curlPod("gated-dial-after", 15, "-sS", "-m", "10", dial)
			return out
		}, 90*time.Second, 2*time.Second).Should(Equal("blocked"))
	})

	It("never schedules a server outside its allowed regions", func() {
		kubectl("annotate", "namespace", gatedNS, "--overwrite", regionAnnot+"=us-east-1")
		apply(plainServer("out-of-region"))
		Eventually(func() string { return podOf("out-of-region") }, time.Minute, 2*time.Second).ShouldNot(BeEmpty())
		pod := podOf("out-of-region")
		Consistently(func() string { return gatedPodField(pod, "{.status.phase}") }, 20*time.Second, 4*time.Second).
			Should(Equal("Pending"))
		Expect(gatedPodField(pod, `{.status.conditions[?(@.type=="PodScheduled")].reason}`)).
			To(Equal("Unschedulable"))
	})

	It("refuses a pod bound straight to a node outside the allowed regions", func() {
		node := gpuNode()
		cmd := exec.Command(kubectlBin, verbApply, "-f", "-")
		cmd.Stdin = strings.NewReader(fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata: {name: pinned, namespace: %s}
spec:
  nodeName: %s
  containers: [{name: server, image: amphora-stubmodel:e2e, imagePullPolicy: IfNotPresent}]
`, gatedNS, node))
		out, err := cmd.CombinedOutput()
		Expect(err).To(HaveOccurred(), "a pod bound to a node in eu-west-1 was admitted to a us-east-1 namespace")
		Expect(string(out)).To(ContainSubstring("not in [us-east-1]"))
	})
})
