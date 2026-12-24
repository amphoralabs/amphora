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

package deploy

import (
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/resource"
)

// The soak's load: more deployments and a pause pool beside the test model,
// so the reconcile times cover many deployments and the pool controller.
const (
	loadNS        = "tenant-load"
	loadPool      = "load-pool"
	maxLoadModels = 20
	loadPoolOf    = 4
	// Enough VRAM on each node for every load model and its release candidate.
	loadNodeVRAMMB = "1000000"
	// The load models start all at once, so on a small machine their health probes
	// can take longer than the default 150ms; three misses would pause a model until
	// it is approved. The soak measures the controller, not that limit.
	loadEvalTimeoutMillis = 5000
	// What the TLS sidecar of every model and pool pod requests; the stub model
	// itself requests nothing.
	loadPodMilliCPU = 250
)

// loadModels is how many load models this run has; startLoad sets it.
var loadModels int

// loadModelsFor returns how many load models fit on node, at most maxLoadModels.
// A release runs a second pod of each beside the first, and the pause pool is
// refilled meanwhile; the kubelet rejects a pod its CPU has no room for.
func loadModelsFor(node string) int {
	GinkgoHelper()
	allocatable := resource.MustParse(jsonpath("node", node, "", "{.status.allocatable.cpu}"))
	free := allocatable.MilliValue()
	for _, request := range strings.Fields(kubectl("get", "pods", "-A", "--field-selector", "spec.nodeName="+node,
		"-o", "jsonpath={.items[*].spec.containers[*].resources.requests.cpu}")) {
		q := resource.MustParse(request)
		free -= q.MilliValue()
	}
	fit := (int(free/loadPodMilliCPU) - loadPoolOf) / 2
	Expect(fit).To(BeNumerically(">=", 1), "node %s has %dm CPU free: too little for the soak's load", node, free)
	return min(fit, maxLoadModels)
}

func loadModel(i int) string { return fmt.Sprintf("load-model-%02d", i) }

// startLoad creates the load on the node the test model does not occupy (it is
// SingleTenant and owns its node) and waits until every load model serves.
func startLoad() {
	GinkgoHelper()
	nodes := strings.Fields(kubectl("get", "nodes", "-o", "jsonpath={.items[*].metadata.name}"))
	Expect(nodes).To(HaveLen(2), "the soak's cluster must have two nodes (test/deploy/kind-soak.yaml)")
	used := jsonpath("pod", jsonpath("modeldeployment", modelName, tenantNS, "{.status.activePod}"), tenantNS,
		"{.spec.nodeName}")
	Expect(nodes).To(ContainElement(used))
	free := nodes[0]
	if free == used {
		free = nodes[1]
	}

	loadModels = loadModelsFor(free)
	By(fmt.Sprintf("load: %d more deployments and a pause pool of %d on node %s", loadModels, loadPoolOf, free))
	kubectl("label", "node", "--all", "--overwrite", "amphora.amphora.sh/gpu-vram-mb="+loadNodeVRAMMB)
	prepareTenant(loadNS)
	Expect(applyStdin(fmt.Sprintf(`apiVersion: amphora.amphora.sh/v1beta1
kind: PausePool
metadata: {name: %s, namespace: %s}
spec: {nodeName: %s, tenancyClass: TrustedMultiTenant, gpuSlice: timeslice, targetSize: %d}
`, loadPool, loadNS, free, loadPoolOf))).To(Succeed())
	var b strings.Builder
	for i := 1; i <= loadModels; i++ {
		_, _ = fmt.Fprintf(&b, `---
apiVersion: amphora.amphora.sh/v1beta1
kind: ModelDeployment
metadata: {name: %s, namespace: %s}
spec:
  image: "amphora-stubmodel:deploy"
  tenancyClass: TrustedMultiTenant
  gpuFraction: timeslice
  evalGate: {timeoutMillis: %d}
`, loadModel(i), loadNS, loadEvalTimeoutMillis)
	}
	Expect(applyStdin(b.String())).To(Succeed())
	waitLoadServing(0)
	Eventually(func() string { return jsonpathOrEmpty("pausepool", loadPool, loadNS, "{.status.currentSize}") },
		4*time.Minute, 3*time.Second).Should(Equal(fmt.Sprint(loadPoolOf)), "the pause pool did not refill")
}

// waitLoadServing waits until every load model serves its latest generation;
// after release round r (r > 0), from the pod that round's release created.
func waitLoadServing(round int) {
	GinkgoHelper()
	for i := 1; i <= loadModels; i++ {
		name := loadModel(i)
		Eventually(func() bool {
			gen := jsonpathOrEmpty("modeldeployment", name, loadNS, "{.metadata.generation}")
			got := jsonpathOrEmpty("modeldeployment", name, loadNS,
				"{.status.activePod} {.status.phase} {.status.observedGeneration}")
			f := strings.Fields(got)
			if gen == "" || len(f) != 3 || f[1] != "Serving" || f[2] != gen {
				return false
			}
			return round == 0 || f[0] == name+"-serve-"+gen
		}, 5*time.Minute, 2*time.Second).Should(BeTrue(), "load model %s did not serve after round %d", name, round)
	}
}

// releaseLoad releases every load model at once and waits until all serve.
func releaseLoad(round int) {
	GinkgoHelper()
	for i := 1; i <= loadModels; i++ {
		kubectl("patch", "modeldeployment", loadModel(i), "-n", loadNS, "--type=merge", "-p",
			fmt.Sprintf(`{"spec":{"env":[{"name":"SOAK_ROUND","value":"%d"}]}}`, round))
	}
	waitLoadServing(round)
}

// stopLoad deletes the load while the controller still runs, so the
// deployments' finalizers are released before the uninstall.
func stopLoad() {
	GinkgoHelper()
	kubectl("delete", "modeldeployments,pausepools", "--all", "-n", loadNS, "--timeout=3m")
	kubectl("delete", "namespace", loadNS, "--timeout=3m")
}
