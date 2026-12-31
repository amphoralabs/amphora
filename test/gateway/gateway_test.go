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

package gateway

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// Pinned: fetched over the network on every run.
	certManagerManifest = "https://github.com/cert-manager/cert-manager/releases/download/v1.21.2/cert-manager.yaml"
	gatewayAPIManifest  = "https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.7.0/standard-install.yaml"
	inferenceCRDs       = "github.com/kubernetes-sigs/gateway-api-inference-extension/config/crd?ref=v1.6.2"

	repoRoot        = "../.."
	systemNS        = "amphora-system"
	gatewayNS       = "ingress"
	tenantNS        = "team-a"
	model           = "llm"
	pathCompletions = "/v1/completions"

	stubImage        = "amphora-stubmodel:gateway"
	stubFailingImage = "amphora-stubmodel:gateway-failing"
	kindMD           = "modeldeployment"
	kindPod          = "pod"
	servingLabel     = "{.metadata.labels.amphora\\.amphora\\.sh/serving}"
	code200          = "200"

	istio        = "istio"
	agentgateway = "agentgateway"
	// Pinned: the charts are fetched over the network on every run.
	agentgatewayChart   = "oci://cr.agentgateway.dev/charts/agentgateway"
	agentgatewayVersion = "v1.8.1"
)

// gatewayKind is the inference gateway under test: $GATEWAY, istio by default.
func gatewayKind() string {
	if g := os.Getenv("GATEWAY"); g != "" {
		return g
	}
	return istio
}

// gatewayService is the Service the gateway controller creates for the
// Gateway named "gateway" (and the name of its Deployment).
func gatewayService() string {
	if gatewayKind() == istio {
		return "gateway-istio"
	}
	return "gateway"
}

func run(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput() // #nosec G204 -- test helper, fixed binaries
	return strings.TrimSpace(string(out)), err
}

func kubectl(args ...string) string {
	GinkgoHelper()
	out, err := run("kubectl", args...)
	Expect(err).NotTo(HaveOccurred(), "kubectl %s:\n%s", strings.Join(args, " "), out)
	return out
}

func kubectlTry(args ...string) (string, error) { return run("kubectl", args...) }

// apply applies manifest, in namespace ns if set.
func apply(ns, manifest string) error {
	args := []string{"apply", "-f", "-"}
	if ns != "" {
		args = append(args, "-n", ns)
	}
	cmd := exec.Command("kubectl", args...) // #nosec G204 -- test helper
	cmd.Stdin = strings.NewReader(manifest)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	return nil
}

// shipped reads a file under config/ with its placeholders replaced, in the
// order given (as the file's own instructions say).
func shipped(path string, replace ...string) string {
	GinkgoHelper()
	raw, err := os.ReadFile(filepath.Join(repoRoot, "config", path)) // #nosec G304 -- in-repo path
	Expect(err).NotTo(HaveOccurred())
	s := string(raw)
	for i := 0; i+1 < len(replace); i += 2 {
		s = strings.ReplaceAll(s, replace[i], replace[i+1])
	}
	return s
}

func testdata(name string) string {
	GinkgoHelper()
	raw, err := os.ReadFile(filepath.Join("testdata", name)) // #nosec G304 -- in-repo path
	Expect(err).NotTo(HaveOccurred())
	return string(raw)
}

func field(kind, name, ns, path string) string {
	out, err := kubectlTry("get", kind, name, "-n", ns, "-o", "jsonpath="+path)
	if err != nil {
		return ""
	}
	return out
}

func mdField(path string) string { return field(kindMD, model, tenantNS, path) }

// overlay renders config/samples/gateway (what an installer applies) with
// the locally built images.
func overlay() string {
	GinkgoHelper()
	// kustomize rejects absolute paths in resources: the overlay lives in the
	// repo tree and refers to the shipped config relatively.
	dir, err := os.MkdirTemp(".", "overlay-")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = os.RemoveAll(dir) })
	rel, err := filepath.Rel(dir, filepath.Join(repoRoot, "config", "samples", "gateway"))
	Expect(err).NotTo(HaveOccurred())
	kustomization := fmt.Sprintf(`resources:
- %s
images:
- {name: controller, newName: amphora-manager, newTag: gateway}
- {name: proxy, newName: amphora-proxy, newTag: gateway}
patches:
# A later --pod-tls-sidecar-image wins over the component's placeholder image.
- target: {kind: Deployment, labelSelector: control-plane=controller-manager}
  patch: |-
    - {op: add, path: /spec/template/spec/containers/0/args/-, value: --pod-tls-sidecar-image=amphora-podtls:gateway}
# Callers without a client certificate may identify with a token from Dex.
- target: {kind: Deployment, labelSelector: app.kubernetes.io/component=gatekeeper}
  patch: |-
%s
`, rel, gatekeeperOIDCPatch())
	Expect(os.WriteFile(filepath.Join(dir, "kustomization.yaml"), []byte(kustomization), 0o600)).To(Succeed())
	kustomize := os.Getenv("KUSTOMIZE")
	if kustomize == "" {
		kustomize = "kustomize"
	}
	out, err := run(kustomize, "build", dir)
	Expect(err).NotTo(HaveOccurred(), "kustomize build:\n%s", out)
	return out
}

// request sends n requests for model through the gateway, as the caller
// whose client certificate is in Secret caller (in the gateway's
// namespace), and returns how many got each status code.
func request(name, caller, model string, n int) map[string]int {
	GinkgoHelper()
	return requestPath(name, caller, model, "/", n)
}

// requestPath is request with the URL path given.
func requestPath(name, caller, model, path string, n int, headers ...string) map[string]int {
	GinkgoHelper()
	body, _ := json.Marshal(map[string]string{"model": model, "prompt": "hi"})
	args := make([]string, 0, 14+2*len(headers)+3*n)
	args = append(args, "-s", "-m", "10", "--cacert", "/c/ca.crt", "--cert", "/c/tls.crt", "--key", "/c/tls.key",
		"-H", "content-type: application/json", "-d", string(body), "-w", "%{http_code}\n")
	for _, h := range headers {
		args = append(args, "-H", h)
	}
	for range n {
		args = append(args, "-o", "/dev/null", "https://"+gatewayService()+"."+gatewayNS+".svc"+path) // -o is per URL
	}
	return statusCodes(curl(name, gatewayNS, caller, args))
}

// curl runs curl with args in a pod in namespace ns, with Secret secret
// mounted at /c, and returns what it printed.
func curl(name, ns, secret string, args []string) string {
	GinkgoHelper()
	const key = "name"
	overrides, err := json.Marshal(map[string]any{"spec": map[string]any{
		"restartPolicy": "Never",
		"volumes":       []any{map[string]any{key: "c", "secret": map[string]any{"secretName": secret}}},
		"containers": []any{map[string]any{
			key: name, "image": "curlimages/curl:8.10.1", "command": []string{"curl"}, "args": args,
			"volumeMounts": []any{map[string]any{key: "c", "mountPath": "/c"}},
		}},
	}})
	Expect(err).NotTo(HaveOccurred())
	defer func() { _, _ = kubectlTry("delete", "pod", name, "-n", ns, "--ignore-not-found", "--now") }()
	kubectl("run", name, "-n", ns, "--restart=Never", "--image=curlimages/curl:8.10.1",
		"--overrides="+string(overrides))
	Eventually(func() string { return field(kindPod, name, ns, "{.status.phase}") },
		3*time.Minute, 2*time.Second).Should(BeElementOf("Succeeded", "Failed"))
	return kubectl("logs", name, "-n", ns)
}

// startRequests sends requests for model through the gateway without a pause,
// four at a time, until the returned function is called, which returns how
// many got each status code.
func startRequests(name, caller, model string) func() map[string]int {
	GinkgoHelper()
	const load = `for w in 1 2 3 4; do (while true; do
curl -s -m 10 --cacert /c/ca.crt --cert /c/tls.crt --key /c/tls.key -H 'content-type: application/json' \
  -d '{"model":"%[1]s","prompt":"hi"}' -o /dev/null -w '%%{http_code}\n' 'https://%[2]s/?[1-50]'
done) & done; wait`
	Expect(apply(gatewayNS, fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata: {name: %s}
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  volumes: [{name: c, secret: {secretName: %s}}]
  containers:
  - name: load
    image: curlimages/curl:8.10.1
    volumeMounts: [{name: c, mountPath: /c}]
    command: [sh, -c, %q]
`, name, caller, fmt.Sprintf(load, model, gatewayService()+"."+gatewayNS+".svc")))).To(Succeed())
	DeferCleanup(func() { _, _ = kubectlTry("delete", "pod", name, "-n", gatewayNS, "--ignore-not-found", "--now") })
	kubectl("wait", "--for=condition=Ready", "pod/"+name, "-n", gatewayNS, "--timeout=120s")
	return func() map[string]int {
		GinkgoHelper()
		return statusCodes(kubectl("logs", name, "-n", gatewayNS))
	}
}

// statusCodes counts the status codes curl printed, one per line.
func statusCodes(logs string) map[string]int {
	codes := map[string]int{}
	for _, line := range strings.Split(logs, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			codes[line]++
		}
	}
	return codes
}

var _ = BeforeSuite(func() {
	cluster := os.Getenv("GATEWAY_KIND_CLUSTER")
	Expect(cluster).NotTo(BeEmpty(), "GATEWAY_KIND_CLUSTER unset: run via `make test-gateway`, which owns the cluster")
	Expect(os.Getenv("KUBECONFIG")).NotTo(BeEmpty(), "KUBECONFIG must point at the gateway cluster's own kubeconfig")
	switch gatewayKind() {
	case istio:
		Expect(os.Getenv("ISTIOCTL")).NotTo(BeEmpty(), "ISTIOCTL unset: run via `make test-gateway`")
	case agentgateway:
		Expect(os.Getenv("HELM")).NotTo(BeEmpty(), "HELM unset: run via `make test-gateway GATEWAY=agentgateway`")
	default:
		Fail("GATEWAY must be istio or agentgateway, not " + gatewayKind())
	}
	ctxName, err := run("kubectl", "config", "current-context")
	Expect(err).NotTo(HaveOccurred())
	Expect(ctxName).To(Equal("kind-"+cluster), "refusing to run against context %q", ctxName)

	kind := os.Getenv("KIND")
	if kind == "" {
		kind = "kind"
	}
	images := map[string][]string{
		"amphora-manager:gateway": {"-f", "Dockerfile"},
		"amphora-proxy:gateway":   {"-f", "Dockerfile.proxy"},
		"amphora-podtls:gateway":  {"-f", "Dockerfile.podtls"},
		stubImage:                 {"-f", "test/e2e/stubmodel/Dockerfile"},
		stubFailingImage:          {"--build-arg", "FAIL_REQUESTS=1", "-f", "test/e2e/stubmodel/Dockerfile"},
	}
	for tag, args := range images {
		cmd := exec.Command("docker", append(append([]string{"build", "-q", "-t", tag}, args...), ".")...) // #nosec G204
		cmd.Dir = repoRoot
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "docker build %s:\n%s", tag, out)
		out2, err := run(kind, "load", "docker-image", tag, "--name", cluster)
		Expect(err).NotTo(HaveOccurred(), "kind load %s:\n%s", tag, out2)
	}
})

// installGateway installs the gateway controller with the shipped settings
// for it, the test Gateway, and the shipped files for the gateway's side.
func installGateway() {
	GinkgoHelper()
	switch gatewayKind() {
	case istio:
		out, err := run(os.Getenv("ISTIOCTL"), "install", "-y", "--set", "profile=minimal",
			"--set", "values.pilot.env.SUPPORT_GATEWAY_API_INFERENCE_EXTENSION=true",
			"--set", "values.pilot.env.ENABLE_GATEWAY_API_INFERENCE_EXTENSION=true",
			"-f", filepath.Join(repoRoot, "config", "gateway", "istio", "mesh-config.yaml"))
		Expect(err).NotTo(HaveOccurred(), out)
	case agentgateway:
		helm := os.Getenv("HELM")
		for _, c := range [][]string{
			{"agentgateway-crds", agentgatewayChart + "-crds"},
			{agentgateway, agentgatewayChart, "--set", "inferenceExtension.enabled=true"},
		} {
			args := append([]string{"upgrade", "-i", c[0], c[1], "--version", agentgatewayVersion,
				"-n", "agentgateway-system", "--create-namespace", "--wait"}, c[2:]...)
			out, err := run(helm, args...)
			Expect(err).NotTo(HaveOccurred(), "helm %s:\n%s", c[0], out)
		}
	}
}

// setUpGateway applies the test Gateway and the shipped files for the
// gateway's side, once the callers' certificates exist.
func setUpGateway() {
	GinkgoHelper()
	switch gatewayKind() {
	case istio:
		Expect(apply(gatewayNS, shipped("gateway/istio/gateway-namespace.yaml", "GATEWAY_NAME", "gateway"))).
			To(Succeed())
	case agentgateway:
		Expect(apply(systemNS, shipped("gateway/agentgateway/system.yaml", "GATEWAY_NAMESPACE", gatewayNS))).
			To(Succeed())
		Expect(apply(gatewayNS, shipped("gateway/agentgateway/gateway-namespace.yaml", "GATEWAY_NAME", "gateway"))).
			To(Succeed())
		// The listener verifies callers against a CA bundle in a ConfigMap.
		ca := kubectl("get", "secret", "callers-ca", "-n", gatewayNS, "-o", "jsonpath={.data.tls\\.crt}")
		pem, err := base64.StdEncoding.DecodeString(ca)
		Expect(err).NotTo(HaveOccurred())
		kubectl("create", "configmap", "callers-ca-bundle", "-n", gatewayNS, "--from-literal=ca.crt="+string(pem))
	}
	kubectl("wait", "--for=condition=Ready", "certificate", "--all", "-n", gatewayNS, "--timeout=180s")
	Expect(apply("", testdata("gateway-"+gatewayKind()+".yaml"))).To(Succeed())
}

// setUpTenant applies the shipped per-tenant files for the gateway.
func setUpTenant() {
	GinkgoHelper()
	Expect(apply(tenantNS, shipped("gateway/"+gatewayKind()+"/tenant.yaml", "GATEWAY_NAMESPACE", gatewayNS,
		"NAMESPACE", tenantNS))).To(Succeed())
	if gatewayKind() == istio {
		Expect(apply("", testdata("tenant-istio.yaml"))).To(Succeed())
	}
}

var _ = Describe("amphora behind an inference gateway, installed from the shipped manifests", Ordered, func() {
	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			for _, ns := range []string{systemNS, gatewayNS, tenantNS} {
				pods, _ := kubectlTry("get", "pods", "-n", ns, "-o", "wide", "--show-labels")
				_, _ = fmt.Fprintf(GinkgoWriter, "--- pods in %s ---\n%s\n", ns, pods)
			}
			for _, d := range []string{"deploy/amphora-controller-manager", "deploy/amphora-gatekeeper"} {
				logs, _ := kubectlTry("logs", d, "-n", systemNS, "--tail=60")
				_, _ = fmt.Fprintf(GinkgoWriter, "--- %s ---\n%s\n", d, logs)
			}
			gw, _ := kubectlTry("logs", "deploy/"+gatewayService(), "-n", gatewayNS, "--tail=40")
			md, _ := kubectlTry("get", kindMD, model, "-n", tenantNS, "-o", "yaml")
			_, _ = fmt.Fprintf(GinkgoWriter, "--- gateway ---\n%s\n--- %s ---\n%s\n", gw, model, md)
		}
	})

	It("installs cert-manager, the gateway with the shipped settings, and amphora in gateway mode", func() {
		By("cert-manager")
		kubectl("apply", "-f", certManagerManifest)
		kubectl("wait", "--for=condition=Available", "deployment", "--all", "-n", "cert-manager", "--timeout=300s")

		By("the Gateway API and InferencePool definitions, and " + gatewayKind())
		kubectl("apply", "--server-side", "-f", gatewayAPIManifest)
		kubectl("apply", "--server-side", "-k", inferenceCRDs)
		installGateway()

		By("amphora, rendered from config/samples/gateway")
		manifest := overlay()
		Eventually(func() error { return apply("", manifest) }, 2*time.Minute, 5*time.Second).Should(Succeed())
		for _, d := range []string{"amphora-controller-manager", "amphora-proxy", "amphora-gatekeeper"} {
			kubectl("wait", "--for=condition=Available", "deployment/"+d, "-n", systemNS, "--timeout=300s")
		}
		Expect(field("deployment", "amphora-gatekeeper", systemNS, "{.status.readyReplicas}")).To(Equal("2"))

		By("the gateway, set up with config/gateway/" + gatewayKind())
		Eventually(func() error { return apply("", testdata("callers.yaml")) }, time.Minute, 5*time.Second).
			Should(Succeed())
		kubectl("wait", "--for=condition=Ready", "certificate", "--all", "-n", gatewayNS, "--timeout=180s")
		setUpGateway()

		By("a tenant, set up with config/podtls/tenant and config/gateway/istio/tenant.yaml")
		kubectl("label", "node", "--all", "--overwrite", "amphora.amphora.sh/gpu-vram-mb=80000")
		// kind has no NVIDIA runtime; map the class the controller requests to runc.
		Expect(apply("", "apiVersion: node.k8s.io/v1\nkind: RuntimeClass\nmetadata: {name: nvidia}\nhandler: runc\n")).
			To(Succeed())
		kubectl("create", "namespace", tenantNS)
		for _, f := range []string{"podtls/tenant/serving-certificate.yaml", "podtls/tenant/model-pod-ingress-tls.yaml"} {
			Expect(apply(tenantNS, shipped(f, "NAMESPACE", tenantNS))).To(Succeed())
		}
		setUpTenant()
		kubectl("wait", "--for=condition=Ready", "certificate", "--all", "-A", "--timeout=180s")
		Expect(apply("", testdata("tenant.yaml"))).To(Succeed())
		Eventually(func() error {
			_, err := kubectlTry("get", "deployment/"+gatewayService(), "-n", gatewayNS)
			return err
		}, 2*time.Minute, 3*time.Second).Should(Succeed())
		kubectl("rollout", "status", "deployment/"+gatewayService(), "-n", gatewayNS, "--timeout=300s")
		Eventually(func() string { return mdField("{.status.phase}") }, 4*time.Minute, 3*time.Second).
			Should(Equal("Serving"))
		Expect(field(kindPod, model+"-serve", tenantNS, servingLabel)).To(Equal("true"))
	})

	It("lets a tenant reach its own model through the gateway, and refuses everything else", func() {
		Eventually(func() map[string]int { return request("own", "caller-team-a", model, 5) },
			2*time.Minute, 5*time.Second).Should(Equal(map[string]int{code200: 5}))
		Expect(request("unknown", "caller-team-a", "no-such-model", 2)).To(Equal(map[string]int{"403": 2}))
		Expect(request("other-tenant", "caller-team-b", model, 2)).To(Equal(map[string]int{"403": 2}),
			"team-b's certificate for team-a's model")
		Expect(request("odd-name", "caller-odd", model, 2)).NotTo(HaveKey(code200),
			"a certificate named team-a\",x is not team-a")
		// A route may pick its backend by path (KServe's /<namespace>/<name>/...):
		// the check sees the path and refuses one that names another tenant.
		Expect(requestPath("own-path", "caller-team-a", model, pathCompletions, 2)).
			To(Equal(map[string]int{code200: 2}))
		Expect(requestPath("other-path", "caller-team-a", model, "/team-b/"+model+pathCompletions, 2)).
			To(Equal(map[string]int{"403": 2}), "team-a's own model on a path that names team-b")
	})

	It("lets a caller without a client certificate identify with a token from a real identity provider", func() {
		By("Dex, with users team-a and team-b")
		users := setUpDex(tenantNS, "team-b")
		tokenA, tokenB := users.token(tenantNS), users.token("team-b")

		By("a caller with its own tenant's token, on the port that asks for no certificate")
		Eventually(func() map[string]int { return requestWithToken("token-own", tokenA, "/", 3) },
			2*time.Minute, 5*time.Second).Should(Equal(map[string]int{code200: 3}))
		Expect(requestWithToken("token-not-forwarded", tokenA, "/v1/authorization", 2)).
			To(Equal(map[string]int{"204": 2}), "the model server must not receive the token")

		By("and no one else")
		Expect(requestWithToken("token-other", tokenB, "/", 2)).
			To(Equal(map[string]int{"403": 2}), "team-b's token for team-a's model")
		Expect(requestWithToken("token-none", "", "/", 2)).
			To(Equal(map[string]int{"401": 2}), "no token")
		Expect(requestWithToken("token-forged", forged(tokenA, tokenB), "/", 2)).
			To(Equal(map[string]int{"401": 2}), "team-a's claims with team-b's signature")
	})

	It("refuses every request while the access check is down", func() {
		kubectl("scale", "deployment/amphora-gatekeeper", "-n", systemNS, "--replicas=0")
		kubectl("wait", "--for=delete", "pod", "-l", "app.kubernetes.io/component=gatekeeper", "-n", systemNS,
			"--timeout=120s")
		codes := request("check-down", "caller-team-a", model, 5)
		Expect(codes).NotTo(HaveKey(code200), "a request went through with no access check: %v", codes)

		kubectl("scale", "deployment/amphora-gatekeeper", "-n", systemNS, "--replicas=2")
		kubectl("rollout", "status", "deployment/amphora-gatekeeper", "-n", systemNS, "--timeout=180s")
		Eventually(func() map[string]int { return request("check-back", "caller-team-a", model, 3) },
			2*time.Minute, 5*time.Second).Should(Equal(map[string]int{code200: 3}))
	})

	It("rolls back a new version whose requests fail, judged on what reached it through the gateway", func() {
		kubectl("patch", kindMD, model, "-n", tenantNS, "--type=merge", "-p",
			fmt.Sprintf(`{"spec":{"image":%q}}`, stubFailingImage))
		gen := mdField("{.metadata.generation}")
		next := fmt.Sprintf("%s-serve-%s", model, gen)
		Eventually(func() string { return mdField("{.status.rollout.pod} {.status.rollout.weight}") },
			4*time.Minute, 2*time.Second).Should(Equal(next + " 50"))
		Expect(field(kindPod, next, tenantNS, servingLabel)).To(Equal("next"))
		Expect(field(kindPod, model+"-serve", tenantNS, servingLabel)).To(Equal("true"))

		codes := request("rollout-bad", "caller-team-a", model, 20)
		Expect(codes["500"]).To(BeNumerically(">", 0), "the access check sent some requests to the new version: %v",
			codes)
		Expect(codes[code200]).To(BeNumerically(">", 0), "and the rest to the one that serves: %v", codes)
		Eventually(func() string { return mdField("{.status.evalFailures}") }, time.Minute, 2*time.Second).
			ShouldNot(BeElementOf("", "0"), "rolled back on the new version's sidecar counts")
		Expect(mdField("{.status.activePod}")).To(Equal(model + "-serve"))
		Expect(mdField("{.status.conditions[?(@.type=='Released')].message}")).
			To(ContainSubstring("requests to the new version failed"))
	})

	It("moves all traffic to a new version that answers, through the second pool", func() {
		kubectl("patch", kindMD, model, "-n", tenantNS, "--type=merge", "-p",
			fmt.Sprintf(`{"spec":{"image":%q}}`, stubImage))
		gen := mdField("{.metadata.generation}")
		next := fmt.Sprintf("%s-serve-%s", model, gen)
		Eventually(func() string { return mdField("{.status.rollout.pod} {.status.rollout.weight}") },
			4*time.Minute, 2*time.Second).Should(Equal(next + " 50"))
		// minRequests (10) must reach the new version through the gateway
		// before the rollout can finish.
		Expect(request("rollout-good", "caller-team-a", model, 40)).To(Equal(map[string]int{code200: 40}))
		Eventually(func() string { return mdField("{.status.activePod}") }, 2*time.Minute, 2*time.Second).
			Should(Equal(next))
		Expect(mdField("{.status.rollout}")).To(BeEmpty())
		Expect(field(kindPod, next, tenantNS, servingLabel)).To(Equal("true"))
		Expect(request("after", "caller-team-a", model, 5)).To(Equal(map[string]int{code200: 5}))
	})

	It("answers every request while new versions take over", func() {
		rollout := mdField("{.spec.rollout}")
		stop := startRequests("switch-load", "caller-team-a", model)
		// At once, step by step, and at once again.
		for i, how := range []string{"null", rollout, "null"} {
			before := mdField("{.status.activePod}")
			kubectl("patch", kindMD, model, "-n", tenantNS, "--type=merge", "-p",
				fmt.Sprintf(`{"spec":{"rollout":%s,"env":[{"name":"RELEASE","value":"%d"}]}}`, how, i))
			Eventually(func() string { return mdField("{.status.activePod}") }, 4*time.Minute, time.Second).
				ShouldNot(BeElementOf("", before))
			// Not waiting for the old pod: requests must go on while it stops.
			time.Sleep(5 * time.Second)
		}
		codes := stop()
		Expect(codes[code200]).To(BeNumerically(">", 100))
		if gatewayKind() == agentgateway {
			// Its endpoint picker can name the new pod a moment before
			// agentgateway itself knows it ("no backends available"; see
			// docs/limitations.md). Nothing else may fail.
			Expect(codes["503"]*100).To(BeNumerically("<", codes[code200]), "503s during three releases: %v", codes)
			delete(codes, "503")
		}
		Expect(codes).To(HaveLen(1), "status codes during three releases: %v", codes)
	})

	It("approves a model of a server Amphora does not run once all its pods went through the pod gate", func() {
		const (
			externalNS = "team-b"
			qwen       = "Qwen/Qwen2.5-0.5B-Instruct"
			qwenPath   = "/team-b/qwen/v1/completions"
		)
		By("a server started before its namespace is gated")
		kubectl("create", "namespace", externalNS)
		Expect(apply("", testdata("external-server.yaml"))).To(Succeed())
		kubectl("rollout", "status", "deployment/qwen", "-n", externalNS, "--timeout=300s")
		kubectl("label", "namespace", externalNS, "amphora.amphora.sh/gate=enforce")
		Eventually(func() string {
			out, err := kubectlTry("get", "namespace", externalNS, "-o",
				`jsonpath={.metadata.annotations.amphora\.amphora\.sh/gated-since}`)
			if err != nil {
				return ""
			}
			return out
		}, time.Minute, time.Second).ShouldNot(BeEmpty())

		By("its InferencePool, declaring the model name, and a route that picks it by path")
		Expect(apply("", testdata("external-pool.yaml"))).To(Succeed())
		if gatewayKind() == istio {
			Expect(apply("", testdata("external-istio.yaml"))).To(Succeed())
		}
		kubectl("rollout", "status", "deployment/qwen-epp", "-n", externalNS, "--timeout=300s")
		published := func() string {
			return field("configmap", "amphora-external-models", systemNS, `{.data.models\.json}`)
		}
		Eventually(published, time.Minute, 2*time.Second).Should(ContainSubstring("PodsNotThroughGate"))
		Expect(requestPath("external-unchecked", "caller-team-b", qwen, qwenPath, 2)).
			To(Equal(map[string]int{"403": 2}), "a pod that predates the gate")

		By("once its pods are re-created through the gate")
		kubectl("rollout", "restart", "deployment/qwen", "-n", externalNS)
		kubectl("rollout", "status", "deployment/qwen", "-n", externalNS, "--timeout=300s")
		Eventually(published, 2*time.Minute, 2*time.Second).Should(ContainSubstring(`"servable":true`))
		Eventually(func() map[string]int { return requestPath("external-own", "caller-team-b", qwen, qwenPath, 3) },
			2*time.Minute, 5*time.Second).Should(Equal(map[string]int{code200: 3}))

		By("and to no one else")
		Expect(requestPath("external-other-path", "caller-team-a", qwen, qwenPath, 2)).
			To(Equal(map[string]int{"403": 2}), "team-a on team-b's path")
		Expect(requestPath("external-other", "caller-team-a", qwen, pathCompletions, 2)).
			To(Equal(map[string]int{"403": 2}), "team-a naming team-b's model")

		By("also where a route picks the server by a header the client sets")
		byHeader := "X-Gateway-Model-Name: " + qwen
		Eventually(func() map[string]int {
			return requestPath("external-header-own", "caller-team-b", qwen, pathCompletions, 3, byHeader)
		}, 2*time.Minute, 5*time.Second).Should(Equal(map[string]int{code200: 3}))
		Expect(requestPath("external-header-other", "caller-team-a", model, pathCompletions, 2, byHeader)).
			To(Equal(map[string]int{"403": 2}), "team-a's own model, with a header naming team-b's")
		Expect(requestPath("external-header-own-model", "caller-team-a", model, pathCompletions, 2,
			"X-Gateway-Model-Name: "+model)).To(Equal(map[string]int{code200: 2}), "team-a's own model in the header")
	})
})
