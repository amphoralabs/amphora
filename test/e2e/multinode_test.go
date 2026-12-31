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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// phaseOf and podNodeOf read a deployment's phase and its serving pod's node.
func phaseOf(md string) func() string {
	return func() string { return field(kindMD, md, "{.status.phase}") }
}

func podNodeOf(md string) func() string {
	return func() string { return field(kindPod, md+"-serve", "{.spec.nodeName}") }
}

// servingOn waits until md is Serving from a pod on node, then checks the
// proxy reaches it.
func servingOn(md, node, probe string) {
	GinkgoHelper()
	Eventually(func() string { return phaseOf(md)() + "@" + podNodeOf(md)() }, 4*time.Minute, 3*time.Second).
		Should(Equal("Serving@" + node))
	out, err := viaProxy(probe, modelKeyPrefix+md, 30)
	Expect(err).NotTo(HaveOccurred(), out)
	Expect(out).To(ContainSubstring("model=" + md))
}

// servingOnAnyPod is servingOn for a model whose pod may have another name than
// usual, because the usual one is still taken on the node it left.
func servingOnAnyPod(md, node, probe string) {
	GinkgoHelper()
	Eventually(func() string {
		return phaseOf(md)() + "@" + field(kindPod, field(kindMD, md, "{.status.activePod}"), "{.spec.nodeName}")
	}, 4*time.Minute, 3*time.Second).Should(Equal("Serving@" + node))
	out, err := viaProxy(probe, modelKeyPrefix+md, 30)
	Expect(err).NotTo(HaveOccurred(), out)
	Expect(out).To(ContainSubstring("model=" + md))
}

// signalKubelet freezes (SIGSTOP) or resumes (SIGCONT) the kubelet of a kind node.
func signalKubelet(node, signal string) {
	GinkgoHelper()
	out, err := run("docker", "exec", node, "systemctl", "kill", "--signal="+signal, "kubelet")
	Expect(err).NotTo(HaveOccurred(), out)
}

func printMultiNodeState() {
	logs, _ := kubectlTry("logs", "deploy/manager", "-n", systemNS, "--tail=80")
	objs, _ := kubectlTry(verbGet, "modeldeployments,pods", "-n", nsDefault, "-o", "wide")
	nodes, _ := kubectlTry(verbGet, "nodes", "-L", nodeVRAMLabel+","+regionLabel)
	_, _ = fmt.Fprintf(GinkgoWriter, "--- manager ---\n%s\n--- objects ---\n%s\n--- nodes ---\n%s\n", logs, objs, nodes)
}

// Placement, residency and eviction across two GPU nodes in different
// regions. The second node is a GPU node only while these specs run.
var _ = Describe("two GPU nodes", Ordered, func() {
	const (
		mdCentral  = "e2e-mn-central"
		mdAnywhere = "e2e-mn-anywhere"
		mdThird    = "e2e-mn-third"
		mdMoving   = "e2e-mn-moving"
	)
	var first, second string

	BeforeAll(func() {
		first, second = gpuNode(), secondNode()
		Expect(first).NotTo(Equal(second))
		kubectl("label", "node", second, "--overwrite", nodeVRAMLabel+"=80000", regionLabel+"="+regionSecond)
	})

	AfterAll(func() {
		for _, md := range []string{mdCentral, mdAnywhere, mdThird, mdMoving} {
			_, _ = deleteNow(kindMD, md)
		}
		// Back to one GPU node for every other spec.
		_, _ = kubectlTry("label", "node", second, nodeVRAMLabel+"-", regionLabel+"-")
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			printMultiNodeState()
		}
	})

	It("places a deployment on the node in the region it allows, and the proxy reaches it there", func() {
		apply(modelDeploymentInRegions(mdCentral, regionSecond))
		servingOn(mdCentral, second, "curl-mn-central")
	})

	It("never puts two SingleTenant deployments on one node", func() {
		apply(modelDeployment(mdAnywhere)) // no region: only the first node is free
		servingOn(mdAnywhere, first, "curl-mn-anywhere")

		apply(modelDeployment(mdThird)) // both nodes are taken
		Eventually(phaseOf(mdThird), time.Minute, 2*time.Second).Should(Equal("Pending"))
		Consistently(func() bool {
			_, err := kubectlTry(verbGet, kindPod, mdThird+"-serve", "-n", nsDefault)
			return err != nil
		}, 10*time.Second, 2*time.Second).Should(BeTrue(), "no pod may share a node with a SingleTenant deployment")
		deleteAndWait(kindMD, mdThird)
	})

	It("moves a deployment to the other node when its allowed region changes", func() {
		// The first node is free once this deployment's pod is gone. Until then that pod still
		// answers requests and counts for the sharing rules, so the other deployment has to wait.
		kubectl(verbDelete, kindMD, mdAnywhere, "-n", nsDefault, "--timeout=120s")
		kubectl("patch", kindMD, mdCentral, "-n", nsDefault, "--type=merge",
			"-p", fmt.Sprintf(`{"spec":{"allowedRegions":[%q]}}`, regionPrimary))
		servingOn(mdCentral, first, "curl-mn-moved")
	})

	It("moves a deployment off a node that stops being a GPU node", func() {
		apply(modelDeployment(mdMoving)) // the first node is taken, so it lands on the second
		servingOn(mdMoving, second, "curl-mn-moving")

		deleteAndWait(kindMD, mdCentral) // frees the first node
		kubectl("label", "node", second, nodeVRAMLabel+"-")
		servingOn(mdMoving, first, "curl-mn-moved-off")
	})
})

// Three GPU nodes, two of them in the same region. The second and third are GPU
// nodes only while these specs run.
var _ = Describe("three GPU nodes", Ordered, func() {
	const (
		mdWaiting  = "e2e-tn-waiting"
		mdResident = "e2e-tn-resident"
		mdLeaving  = "e2e-tn-leaving"
		mdLost     = "e2e-tn-lost"
	)
	mds := []string{"e2e-tn-a", "e2e-tn-b", "e2e-tn-c"}
	var first, second, third string

	BeforeAll(func() {
		first, second, third = gpuNode(), secondNode(), thirdNode()
		kubectl("label", "node", second, third, "--overwrite", nodeVRAMLabel+"=80000", regionLabel+"="+regionSecond)
	})

	AfterAll(func() {
		for _, md := range append(mds, mdWaiting, mdResident, mdLeaving, mdLost) {
			_, _ = deleteNow(kindMD, md)
		}
		// Back to one GPU node for every other spec.
		_, _ = kubectlTry("label", "node", second, third, nodeVRAMLabel+"-", regionLabel+"-")
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			printMultiNodeState()
		}
	})

	It("gives each of three SingleTenant deployments its own node, and a fourth the first one freed", func() {
		for _, md := range mds {
			apply(modelDeployment(md))
		}
		nodes := map[string]string{}
		for _, md := range mds {
			Eventually(phaseOf(md), 4*time.Minute, 3*time.Second).Should(Equal("Serving"))
			nodes[md] = podNodeOf(md)()
			servingOn(md, nodes[md], "curl-"+md)
		}
		Expect([]string{nodes[mds[0]], nodes[mds[1]], nodes[mds[2]]}).To(ConsistOf(first, second, third))

		apply(modelDeployment(mdWaiting))
		Eventually(phaseOf(mdWaiting), time.Minute, 2*time.Second).Should(Equal("Pending"))
		kubectl(verbDelete, kindMD, mds[1], "-n", nsDefault, "--timeout=120s")
		servingOn(mdWaiting, nodes[mds[1]], "curl-tn-waiting")
	})

	It("moves a deployment to the other node of its region, not to a free one outside it", func() {
		for _, md := range append(mds, mdWaiting) {
			_, _ = deleteNow(kindMD, md)
		}
		apply(modelDeploymentInRegions(mdResident, regionSecond))
		Eventually(phaseOf(mdResident), 4*time.Minute, 3*time.Second).Should(Equal("Serving"))
		from := podNodeOf(mdResident)()
		Expect(from).To(BeElementOf(second, third))
		to := second
		if from == second {
			to = third
		}
		kubectl("label", "node", from, nodeVRAMLabel+"-")
		servingOn(mdResident, to, "curl-tn-resident")
	})

	It("starts a model elsewhere when its node is drained, not on the cordoned node again", func() {
		_, _ = deleteNow(kindMD, mdResident)
		// The second node is the control plane; the model must run on a node the specs may lose.
		kubectl("label", "node", second, nodeVRAMLabel+"-")
		kubectl("label", "node", third, "--overwrite", nodeVRAMLabel+"=80000")
		apply(modelDeploymentInRegions(mdLeaving, regionSecond))
		servingOn(mdLeaving, third, "curl-tn-leaving")

		kubectl("label", "node", second, "--overwrite", nodeVRAMLabel+"=80000")
		defer func() { _, _ = kubectlTry("uncordon", third) }()
		kubectl("drain", third, "--ignore-daemonsets", "--force", "--delete-emptydir-data", "--timeout=120s",
			"--pod-selector=amphora.amphora.sh/hijacked-by="+mdLeaving)
		servingOnAnyPod(mdLeaving, second, "curl-tn-drained")
	})

	It("starts a model elsewhere when its node stops answering", func() {
		_, _ = deleteNow(kindMD, mdLeaving)
		kubectl("label", "node", second, nodeVRAMLabel+"-")
		apply(modelDeploymentInRegions(mdLost, regionSecond))
		servingOn(mdLost, third, "curl-tn-lost")
		kubectl("label", "node", second, "--overwrite", nodeVRAMLabel+"=80000")

		By("freezing the kubelet, so that nothing on the node can confirm that a pod has stopped")
		signalKubelet(third, "SIGSTOP")
		defer func() { _, _ = run("docker", "exec", third, "systemctl", "kill", "--signal=SIGCONT", "kubelet") }()
		Eventually(func() string {
			return kubectl(verbGet, "node", third, "-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`)
		}, 3*time.Minute, 3*time.Second).Should(Equal("Unknown"))

		By("giving the pod up, as Kubernetes does by itself after five minutes")
		kubectl(verbDelete, kindPod, mdLost+"-serve", "-n", nsDefault, "--wait=false")
		servingOnAnyPod(mdLost, second, "curl-tn-relocated")
		Expect(podNodeOf(mdLost)()).To(Equal(third), "the old pod cannot be confirmed as stopped, so it stays on record")

		By("the node coming back, which removes the old pod")
		signalKubelet(third, "SIGCONT")
		Eventually(func() string {
			return kubectl(verbGet, kindPod, mdLost+"-serve", "-n", nsDefault, "--ignore-not-found", "-o", "name")
		}, 3*time.Minute, 3*time.Second).Should(BeEmpty())
		servingOnAnyPod(mdLost, second, "curl-tn-still-there")
	})
})
