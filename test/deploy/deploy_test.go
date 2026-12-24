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
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// Pinned: the manifest is fetched over the network on every run.
	certManagerManifest = "https://github.com/cert-manager/cert-manager/releases/download/" +
		"v1.21.2/cert-manager.yaml"
	systemNS  = "amphora-system"
	tenantNS  = "tenant-a"
	modelName = "deploy-model"
	gatedNS   = "gated"
	repoRoot  = "../.."
	// leaderLease is the manager's leader election lease (cmd/main.go).
	leaderLease = "fac29b2f.amphora.sh"

	// publishedRegistry is where releases are published (see release.yml).
	publishedRegistry = "ghcr.io/amphoralabs"
)

// releaseTag, when set (DEPLOY_RELEASE_TAG=v0.1.0-alpha.1), makes the suite
// install the PUBLISHED images instead of building them from this checkout, so
// the release artifacts themselves are what gets tested. The stub model is a
// test fixture and is always built locally.
var releaseTag = os.Getenv("DEPLOY_RELEASE_TAG")

// withHelm, when DEPLOY_INSTALL=helm, installs and uninstalls with the Helm
// chart in charts/amphora instead of kustomize. The chart installs the same
// objects (make chart-check), so every other check is the same.
var withHelm = os.Getenv("DEPLOY_INSTALL") == "helm"

// helmInstall installs charts/amphora as release "amphora" with the images
// under test.
func helmInstall() {
	GinkgoHelper()
	helm := os.Getenv("HELM")
	Expect(helm).NotTo(BeEmpty(), "HELM unset: run via `make test-deploy INSTALL=helm`")
	manager, proxy, podtls := imageRefs()
	images := map[string]string{"manager.image": manager, "proxy.image": proxy, "podTLS.sidecarImage": podtls}
	args := make([]string, 0, 9+4*len(images))
	// DEPLOY_CHART (with DEPLOY_RELEASE_TAG) installs a published chart, at
	// the release's version and with its default values, instead of the one
	// in this checkout.
	chart, published := filepath.Join(repoRoot, "charts", "amphora"), os.Getenv("DEPLOY_CHART")
	if published != "" {
		Expect(releaseTag).NotTo(BeEmpty(), "DEPLOY_CHART needs DEPLOY_RELEASE_TAG")
		chart = published
	}
	args = append(args, "install", "amphora", chart, "-n", systemNS, "--create-namespace", "--timeout", "5m")
	if published != "" {
		// Its default images are the release's: install with them unchanged
		// (the spec then checks they are the ones expected).
		args = append(args, "--version", strings.TrimPrefix(releaseTag, "v"))
		images = nil
	}
	for key, ref := range images {
		i := strings.LastIndex(ref, ":")
		args = append(args, "--set", key+".repository="+ref[:i], "--set", key+".tag="+ref[i+1:])
	}
	out, err := run(helm, args...)
	Expect(err).NotTo(HaveOccurred(), out)
}

// upgradeFrom, when DEPLOY_UPGRADE_FROM=v0.1.0-alpha.12, makes the suite
// install that published release first (its manifests from GitHub at the tag,
// its images from ghcr.io), serve a model on it, and then upgrade it to this
// checkout under traffic before the remaining checks run.
var upgradeFrom = os.Getenv("DEPLOY_UPGRADE_FROM")

// publishedRefs returns the manager, proxy and sidecar images of a release.
// Releases up to v0.1.0-alpha.14 published the manager as "amphora".
func publishedRefs(tag string) (manager, proxy, podtls string) {
	managerRepo := "/amphora-manager:"
	if strings.HasPrefix(tag, "v0.1.0-alpha.") {
		managerRepo = "/amphora:"
	}
	return publishedRegistry + managerRepo + tag,
		publishedRegistry + "/amphora-proxy:" + tag,
		publishedRegistry + "/amphora-podtls:" + tag
}

// imageRefs returns the manager, proxy and sidecar images under test.
func imageRefs() (manager, proxy, podtls string) {
	if releaseTag != "" {
		return publishedRefs(releaseTag)
	}
	return "amphora-manager:deploy", "amphora-proxy:deploy", "amphora-podtls:deploy"
}

func splitRef(ref string) (name, tag string) {
	i := strings.LastIndex(ref, ":")
	return ref[:i], ref[i+1:]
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

func applyStdin(manifest string) error {
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	return nil
}

func jsonpath(kind, name, ns, path string) string {
	out, _ := kubectlGet(kind, name, ns, path)
	return out
}

// kubectlGet reads a jsonpath from stdout only: kubectl writes API warnings,
// such as the deprecation of v1alpha1, to stderr.
func kubectlGet(kind, name, ns, path string) (string, error) {
	cmd := exec.Command("kubectl", "get", kind, name, "-n", ns, "-o", "jsonpath="+path) // #nosec G204 -- test helper
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return strings.TrimSpace(string(out) + stderr.String()), err
	}
	return strings.TrimSpace(string(out)), nil
}

// jsonpathOrEmpty is jsonpath, but "" when kubectl fails (it prints its error
// with the value, which would otherwise compare as one).
func jsonpathOrEmpty(kind, name, ns, path string) string {
	out, err := kubectlGet(kind, name, ns, path)
	if err != nil {
		return ""
	}
	return out
}

// curlPod runs curl in a throwaway pod and returns stdout.
func curlPod(name, ns string, args ...string) (string, error) {
	defer func() { _, _ = kubectlTry("delete", "pod", name, "-n", ns, "--ignore-not-found", "--now") }()
	runArgs := append([]string{"run", name, "--restart=Never", "-n", ns, "--image=curlimages/curl:8.10.1",
		"--command", "--", "curl"}, args...)
	if out, err := kubectlTry(runArgs...); err != nil {
		return out, err
	}
	deadline := time.Now().Add(120 * time.Second)
	for time.Now().Before(deadline) {
		phase, _ := kubectlTry("get", "pod", name, "-n", ns, "-o", "jsonpath={.status.phase}")
		if phase == "Succeeded" || phase == "Failed" {
			logs, _ := kubectlTry("logs", name, "-n", ns)
			if phase == "Failed" {
				return logs, fmt.Errorf("curl failed: %s", logs)
			}
			return logs, nil
		}
		time.Sleep(2 * time.Second)
	}
	return "", fmt.Errorf("pod %s did not finish", name)
}

// overlay renders config/samples/podtls (what an installer would apply) with
// the images under test substituted, and returns the YAML.
func overlay() string {
	GinkgoHelper()
	manager, proxy, podtls := imageRefs()
	return overlayOf(shippedSample("podtls"), manager, proxy, podtls)
}

// callersOverlay is overlay with config/samples/podtls-callers.
func callersOverlay() string {
	GinkgoHelper()
	manager, proxy, podtls := imageRefs()
	return overlayOf(shippedSample("podtls-callers"), manager, proxy, podtls)
}

// shippedSample is the path of this checkout's config/samples/<name>, as seen
// from the directories overlayOf creates.
func shippedSample(name string) string {
	return filepath.Join("..", repoRoot, "config", "samples", name)
}

// releaseOverlay renders config/samples/podtls of a published release, as
// docs/install.md tells users to, with that release's images.
func releaseOverlay(tag string) string {
	GinkgoHelper()
	manager, proxy, podtls := publishedRefs(tag)
	return overlayOf("https://github.com/amphoralabs/amphora//config/samples/podtls?ref="+tag, manager, proxy, podtls)
}

// overlayOf renders base with the given images.
func overlayOf(base, managerRef, proxyRef, podtlsRef string) string {
	GinkgoHelper()
	// kustomize rejects absolute paths in resources, so the overlay is created
	// inside the repo tree and refers to the shipped config relatively.
	dir, err := os.MkdirTemp(".", "overlay-")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = os.RemoveAll(dir) })
	managerName, managerTag := splitRef(managerRef)
	proxyName, proxyTag := splitRef(proxyRef)
	kustomization := fmt.Sprintf(`resources:
- %s
images:
- name: controller
  newName: %s
  newTag: %s
- name: proxy
  newName: %s
  newTag: %s
patches:
# A later --pod-tls-sidecar-image wins over the component's placeholder image.
- target: {kind: Deployment, labelSelector: control-plane=controller-manager}
  patch: |-
    - op: add
      path: /spec/template/spec/containers/0/args/-
      value: --pod-tls-sidecar-image=%s
`, base, managerName, managerTag, proxyName, proxyTag, podtlsRef)
	Expect(os.WriteFile(filepath.Join(dir, "kustomization.yaml"), []byte(kustomization), 0o600)).To(Succeed())
	kustomize := os.Getenv("KUSTOMIZE")
	if kustomize == "" {
		kustomize = "kustomize"
	}
	out, err := run(kustomize, "build", dir)
	Expect(err).NotTo(HaveOccurred(), "kustomize build:\n%s", out)
	return out
}

// uninstallStep returns the first bash block under the "## <n>." heading of
// docs/uninstall.md, so the suite runs the commands the guide tells people to
// run rather than a copy that could drift from it.
func uninstallStep(n int) string {
	GinkgoHelper()
	raw, err := os.ReadFile(filepath.Join(repoRoot, "docs", "uninstall.md")) // #nosec G304 -- in-repo path
	Expect(err).NotTo(HaveOccurred())
	re := regexp.MustCompile(fmt.Sprintf("(?s)\n## %d\\.[^\n]*\n.*?```bash\n(.*?)```", n))
	m := re.FindStringSubmatch(string(raw))
	Expect(m).NotTo(BeNil(), "docs/uninstall.md has no bash block under step %d", n)
	return m[1]
}

// uninstallHelm returns the bash block of docs/uninstall.md that follows
// "If you installed with Helm", with `helm` replaced by "$HELM".
func uninstallHelm() string {
	GinkgoHelper()
	raw, err := os.ReadFile(filepath.Join(repoRoot, "docs", "uninstall.md")) // #nosec G304 -- in-repo path
	Expect(err).NotTo(HaveOccurred())
	m := regexp.MustCompile("(?s)If you installed with Helm[^\n]*\n.*?```bash\n(.*?)```").FindStringSubmatch(string(raw))
	Expect(m).NotTo(BeNil(), "docs/uninstall.md has no bash block for Helm")
	return regexp.MustCompile(`(?m)^helm `).ReplaceAllString(m[1], `"$$HELM" `)
}

// startTraffic runs a pod that sends a request for the test model through the
// proxy Service every 200ms, and returns once one has succeeded. The returned
// function stops it and returns every status code (000: no response) and the
// count of each one that is not 200. At least 50 requests must have been sent.
func startTraffic(name string) func() (codes []string, failed map[string]int) {
	GinkgoHelper()
	loop := fmt.Sprintf(`while [ ! -f /tmp/stop ]; do curl -s -o /dev/null -m 5 -w '%%{http_code}\n' `+
		`-H 'X-Amphora-Model: %s/%s' http://amphora-proxy.amphora-system.svc:8080/; sleep 0.2; done`,
		tenantNS, modelName)
	kubectl("run", name, "-n", "default", "--restart=Never", "--image=curlimages/curl:8.10.1",
		"--command", "--", "sh", "-c", loop)
	DeferCleanup(func() { _, _ = kubectlTry("delete", "pod", name, "-n", "default", "--now") })
	Eventually(func() string {
		out, _ := kubectlTry("logs", name, "-n", "default")
		return out
	}, 2*time.Minute, 2*time.Second).Should(ContainSubstring("200"), "no request succeeded at the start")
	return func() ([]string, map[string]int) {
		GinkgoHelper()
		kubectl("exec", name, "-n", "default", "--", "touch", "/tmp/stop")
		Eventually(func() string { return jsonpath("pod", name, "default", "{.status.phase}") },
			time.Minute, time.Second).Should(Equal("Succeeded"))
		codes := strings.Fields(kubectl("logs", name, "-n", "default"))
		failed := map[string]int{}
		for _, c := range codes {
			if c != "200" {
				failed[c]++
			}
		}
		Expect(len(codes)).To(BeNumerically(">", 50), "too few requests to judge")
		return codes, failed
	}
}

// modelEventReasons returns the reasons of the Events on the test model, or
// "" when kubectl fails.
func modelEventReasons() string {
	out, err := kubectlTry("get", "events", "-n", tenantNS,
		"--field-selector", "involvedObject.kind=ModelDeployment,involvedObject.name="+modelName,
		"-o", "jsonpath={.items[*].reason}")
	if err != nil {
		return ""
	}
	return out
}

// prepareTenant creates namespace ns with the serving certificate and ingress
// policy that config/podtls/tenant gives every tenant namespace.
func prepareTenant(ns string) {
	GinkgoHelper()
	kubectl("create", "namespace", ns)
	for _, f := range []string{"serving-certificate.yaml", "model-pod-ingress-tls.yaml"} {
		raw, err := os.ReadFile(filepath.Join(repoRoot, "config", "podtls", "tenant", f)) // #nosec G304 -- in-repo path
		Expect(err).NotTo(HaveOccurred())
		cmd := exec.Command("kubectl", "apply", "-n", ns, "-f", "-")
		cmd.Stdin = strings.NewReader(strings.ReplaceAll(string(raw), "NAMESPACE", ns))
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
	}
	kubectl("wait", "--for=condition=Ready", "certificate/amphora-model-tls", "-n", ns, "--timeout=120s")
}

// bash runs script with errexit and pipefail, failing the spec on error.
func bash(script string) string {
	GinkgoHelper()
	out, err := run("bash", "-euo", "pipefail", "-c", script)
	Expect(err).NotTo(HaveOccurred(), "%s\n%s", script, out)
	return out
}

var _ = BeforeSuite(func() {
	cluster := os.Getenv("DEPLOY_KIND_CLUSTER")
	Expect(cluster).NotTo(BeEmpty(), "DEPLOY_KIND_CLUSTER unset: run via `make test-deploy`, which owns the cluster")
	Expect(os.Getenv("KUBECONFIG")).NotTo(BeEmpty(), "KUBECONFIG must point at the deploy cluster's own kubeconfig")
	ctxName, err := run("kubectl", "config", "current-context")
	Expect(err).NotTo(HaveOccurred())
	Expect(ctxName).To(Equal("kind-"+cluster), "refusing to run against context %q", ctxName)

	Expect(upgradeFrom == "" || (releaseTag == "" && !withHelm)).To(BeTrue(),
		"DEPLOY_UPGRADE_FROM upgrades to this checkout with kustomize: not with DEPLOY_RELEASE_TAG or INSTALL=helm")

	kind := os.Getenv("KIND")
	if kind == "" {
		kind = "kind"
	}
	images := map[string][]string{"amphora-stubmodel:deploy": {"-f", "test/e2e/stubmodel/Dockerfile"}}
	if releaseTag == "" {
		images["amphora-manager:deploy"] = []string{"-f", "Dockerfile"}
		images["amphora-proxy:deploy"] = []string{"-f", "Dockerfile.proxy"}
		images["amphora-podtls:deploy"] = []string{"-f", "Dockerfile.podtls"}
	} else {
		_, _ = fmt.Fprintf(GinkgoWriter, "installing PUBLISHED images at %s from %s\n", releaseTag, publishedRegistry)
	}
	for tag, file := range images {
		cmd := exec.Command("docker", append([]string{"build", "-q", "-t", tag}, append(file, ".")...)...)
		cmd.Dir = repoRoot
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "docker build %s:\n%s", tag, out)
		out2, err := run(kind, "load", "docker-image", tag, "--name", cluster)
		Expect(err).NotTo(HaveOccurred(), "kind load %s:\n%s", tag, out2)
	}
})

var _ = Describe("amphora installed from the shipped manifests with a real cert-manager", Ordered, func() {
	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			for _, ns := range []string{systemNS, "cert-manager"} {
				pods, _ := kubectlTry("get", "pods", "-n", ns, "-o", "wide")
				_, _ = fmt.Fprintf(GinkgoWriter, "--- pods in %s ---\n%s\n", ns, pods)
			}
			certs, _ := kubectlTry("get", "certificates,certificaterequests,issuers,clusterissuers", "-A")
			_, _ = fmt.Fprintf(GinkgoWriter, "--- certificates ---\n%s\n", certs)
			models, _ := kubectlTry("get", "modeldeployments", "-A", "-o", `jsonpath={range .items[*]}`+
				`{.metadata.namespace}/{.metadata.name} {.status.phase} evalFailures={.status.evalFailures} `+
				`{.status.conditions[?(@.type=="Ready")].message}{"\n"}{end}`)
			_, _ = fmt.Fprintf(GinkgoWriter, "--- model deployments ---\n%s\n", models)
			// Every manager pod: only the one holding the lease logs what happened to a model.
			mgr, _ := kubectlTry("logs", "-l", "control-plane=controller-manager", "-n", systemNS, "--prefix", "--tail=300")
			_, _ = fmt.Fprintf(GinkgoWriter, "--- manager ---\n%s\n", mgr)
			proxy, _ := kubectlTry("logs", "deploy/amphora-proxy", "-n", systemNS, "--tail=60")
			_, _ = fmt.Fprintf(GinkgoWriter, "--- proxy ---\n%s\n", proxy)
			desc, _ := kubectlTry("describe", "pods", "-n", systemNS)
			_, _ = fmt.Fprintf(GinkgoWriter, "--- describe ---\n%s\n", desc)
		}
	})

	It("installs cert-manager and the shipped amphora manifests, and everything becomes Available and Ready", func() {
		By("cert-manager")
		kubectl("apply", "-f", certManagerManifest)
		kubectl("wait", "--for=condition=Available", "deployment", "--all", "-n", "cert-manager", "--timeout=300s")

		wantManager, wantProxy, _ := imageRefs()
		switch {
		case upgradeFrom != "":
			By("amphora " + upgradeFrom + ", from its published manifests and images (upgraded later)")
			manifest := releaseOverlay(upgradeFrom)
			Eventually(func() error { return applyStdin(manifest) }, 120*time.Second, 5*time.Second).
				Should(Succeed(), "applying the release's manifests")
			wantManager, wantProxy, _ = publishedRefs(upgradeFrom)
		case withHelm:
			By("amphora, installed with the Helm chart")
			helmInstall()
		default:
			By("amphora, rendered from config/samples/podtls")
			manifest := overlay()
			// CRDs and the resources that use them are in one document set; the
			// first pass can race CRD establishment, so retry.
			Eventually(func() error { return applyStdin(manifest) }, 120*time.Second, 5*time.Second).
				Should(Succeed(), "applying the shipped manifests")
		}

		By("the manager and proxy become Available")
		kubectl("wait", "--for=condition=Available", "deployment/amphora-controller-manager",
			"-n", systemNS, "--timeout=300s")
		kubectl("wait", "--for=condition=Available", "deployment/amphora-proxy", "-n", systemNS, "--timeout=300s")

		By("the cluster is running the images we meant to test")
		Expect(jsonpath("deployment", "amphora-controller-manager", systemNS,
			"{.spec.template.spec.containers[0].image}")).To(Equal(wantManager))
		Expect(jsonpath("deployment", "amphora-proxy", systemNS,
			"{.spec.template.spec.containers[0].image}")).To(Equal(wantProxy))

		By("cert-manager issued every certificate the manifests ask for")
		kubectl("wait", "--for=condition=Ready", "certificate", "--all", "-A", "--timeout=180s")
	})

	It("injects the CA into the webhook configuration and enforces the tenancy rules through it", func() {
		Eventually(func() string {
			return jsonpath("validatingwebhookconfiguration", "amphora-validating-webhook-configuration", "",
				"{.webhooks[0].clientConfig.caBundle}")
		}, 60*time.Second, 2*time.Second).ShouldNot(BeEmpty(), "cert-manager never injected the CA bundle")

		Eventually(func() string {
			cmd := exec.Command("kubectl", "apply", "--dry-run=server", "-f", "-")
			cmd.Stdin = strings.NewReader(`apiVersion: amphora.amphora.sh/v1alpha1
kind: ModelDeployment
metadata: {name: bad, namespace: default}
spec: {image: x, tenancyClass: RegulatedMultiTenant}
`)
			out, _ := cmd.CombinedOutput()
			return string(out)
		}, 90*time.Second, 3*time.Second).Should(ContainSubstring("allowedRegions is required"),
			"the webhook did not reject an invalid regulated spec")

		if upgradeFrom == "" { // an older release has only v1alpha1, not deprecated there
			By("the deprecated v1alpha1 is still accepted, with a deprecation warning")
			cmd := exec.Command("kubectl", "apply", "--dry-run=server", "-f", "-")
			cmd.Stdin = strings.NewReader(`apiVersion: amphora.amphora.sh/v1alpha1
kind: ModelDeployment
metadata: {name: old-version, namespace: default}
spec: {image: x, tenancyClass: SingleTenant}
`)
			out, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
			Expect(string(out)).To(ContainSubstring("amphora.amphora.sh/v1alpha1 is deprecated"))
		}
	})

	It("serves a model through the TLS sidecar using certificates issued by cert-manager", func() {
		kubectl("label", "node", "--all", "--overwrite", "amphora.amphora.sh/gpu-vram-mb=80000")
		// kind has no NVIDIA runtime; map the class the controller requests to runc.
		runtimeClass := "apiVersion: node.k8s.io/v1\nkind: RuntimeClass\nmetadata: {name: nvidia}\nhandler: runc\n"
		Expect(applyStdin(runtimeClass)).To(Succeed())

		By("preparing a tenant namespace exactly as the shipped manifests describe")
		prepareTenant(tenantNS)

		By("a ModelDeployment becomes Serving over https")
		apiVersion := "v1beta1"
		if upgradeFrom != "" { // created through the release being upgraded from, which has only v1alpha1
			apiVersion = "v1alpha1"
		}
		Expect(applyStdin(fmt.Sprintf(`apiVersion: amphora.amphora.sh/%s
kind: ModelDeployment
metadata: {name: %s, namespace: %s}
spec: {image: "amphora-stubmodel:deploy", tenancyClass: SingleTenant}
`, apiVersion, modelName, tenantNS))).To(Succeed())
		Eventually(func() string { return jsonpath("modeldeployment", modelName, tenantNS, "{.status.phase}") },
			4*time.Minute, 3*time.Second).Should(Equal("Serving"))
		endpoint := jsonpath("modeldeployment", modelName, tenantNS, "{.status.endpoint}")
		Expect(endpoint).To(MatchRegexp(`^https://[0-9.]+:8443$`))

		if upgradeFrom == "" { // an older release may not emit Events; checked after the upgrade instead
			By("the promotion shows as a Kubernetes Event on the ModelDeployment")
			Eventually(func() string { return modelEventReasons() }, 30*time.Second, 2*time.Second).
				Should(ContainSubstring("Promoted"))
		}

		By("and a request through the shipped proxy Service reaches it")
		out, err := curlPod("deploy-curl", "default", "-sS", "-m", "30",
			"-H", fmt.Sprintf("X-Amphora-Model: %s/%s", tenantNS, modelName),
			"http://amphora-proxy.amphora-system.svc:8080/")
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).To(ContainSubstring("model=" + modelName))
	})

	It("upgrades to this checkout while the model keeps serving every request", func() {
		if upgradeFrom == "" {
			Skip("only with DEPLOY_UPGRADE_FROM")
		}
		pod := jsonpath("modeldeployment", modelName, tenantNS, "{.status.activePod}")
		uid := jsonpath("pod", pod, tenantNS, "{.metadata.uid}")
		endpoint := jsonpath("modeldeployment", modelName, tenantNS, "{.status.endpoint}")
		Expect(uid).NotTo(BeEmpty())

		// A release whose proxy is still probed on /healthz stops at once: while
		// its pods are replaced, a few new connections can reach one that has
		// stopped listening. Those (curl's 000, no response) are allowed for it; an HTTP error
		// never is. The restart spec below holds the current proxy to zero.
		oldStopsAtOnce := jsonpath("deployment", "amphora-proxy", systemNS,
			"{.spec.template.spec.containers[0].readinessProbe.httpGet.path}") == "/healthz"

		By("requests through the proxy every 200ms, before, during and after the upgrade")
		stopTraffic := startTraffic("upgrade-traffic")

		By("applying this checkout's manifests and images over " + upgradeFrom)
		manifest := overlay()
		Eventually(func() error { return applyStdin(manifest) }, 120*time.Second, 5*time.Second).
			Should(Succeed(), "applying this checkout's manifests")
		for _, d := range []string{"amphora-controller-manager", "amphora-proxy"} {
			kubectl("rollout", "status", "deployment/"+d, "-n", systemNS, "--timeout=5m")
		}
		wantManager, wantProxy, _ := imageRefs()
		Expect(jsonpath("deployment", "amphora-controller-manager", systemNS,
			"{.spec.template.spec.containers[0].image}")).To(Equal(wantManager))
		Expect(jsonpath("deployment", "amphora-proxy", systemNS,
			"{.spec.template.spec.containers[0].image}")).To(Equal(wantProxy))
		time.Sleep(15 * time.Second) // keep sending through the settled, upgraded proxies

		By("every request succeeded")
		codes, failed := stopTraffic()
		refused := failed["000"]
		if oldStopsAtOnce {
			delete(failed, "000")
			_, _ = fmt.Fprintf(GinkgoWriter, "%d of %d requests got no response from %s proxies stopping\n",
				refused, len(codes), upgradeFrom)
		}
		Expect(failed).To(BeEmpty(), "of %d requests during the upgrade, these status codes failed", len(codes))

		By("the model pod was neither restarted nor replaced, and is still served at the same endpoint")
		Expect(jsonpath("modeldeployment", modelName, tenantNS, "{.status.activePod}")).To(Equal(pod))
		Expect(jsonpath("pod", pod, tenantNS, "{.metadata.uid}")).To(Equal(uid))
		Expect(jsonpath("pod", pod, tenantNS, "{.status.containerStatuses[*].restartCount}")).
			To(MatchRegexp(`^[0 ]+$`))
		Expect(jsonpath("modeldeployment", modelName, tenantNS, "{.status.phase}")).To(Equal("Serving"))
		Expect(jsonpath("modeldeployment", modelName, tenantNS, "{.status.endpoint}")).To(Equal(endpoint))

		By("the model created as v1alpha1 reads as v1beta1, and as v1alpha1 still")
		for _, v := range []string{"v1beta1", "v1alpha1"} {
			Expect(jsonpath("modeldeployments."+v+".amphora.amphora.sh", modelName, tenantNS, "{.apiVersion}")).
				To(Equal("amphora.amphora.sh/" + v))
		}
	})

	It("restarts the proxy under traffic without failing a request", func() {
		stopTraffic := startTraffic("restart-traffic")
		kubectl("rollout", "restart", "deployment/amphora-proxy", "-n", systemNS)
		kubectl("rollout", "status", "deployment/amphora-proxy", "-n", systemNS, "--timeout=5m")
		time.Sleep(10 * time.Second) // let the stopped pods finish their shutdown delay
		codes, failed := stopTraffic()
		Expect(failed).To(BeEmpty(), "of %d requests during the restart, these status codes failed", len(codes))
	})

	It("runs two replicas of the manager and proxy, and keeps reconciling when the leader's pod is deleted", func() {
		By("two ready replicas each, with a disruption budget")
		for _, d := range []string{"amphora-controller-manager", "amphora-proxy"} {
			Expect(jsonpath("deployment", d, systemNS, "{.status.readyReplicas}")).To(Equal("2"), d)
			Expect(jsonpath("poddisruptionbudget", d, systemNS, "{.spec.minAvailable}")).To(Equal("1"), d)
		}

		By("deleting the pod that holds the leader lease")
		holder := func() string {
			id := jsonpathOrEmpty("lease", leaderLease, systemNS, "{.spec.holderIdentity}")
			pod, _, _ := strings.Cut(id, "_")
			return pod
		}
		leader := holder()
		Expect(leader).To(HavePrefix("amphora-controller-manager-"))
		kubectl("delete", "pod", leader, "-n", systemNS, "--wait=false")
		Eventually(holder, 90*time.Second, 2*time.Second).ShouldNot(Or(Equal(leader), BeEmpty()),
			"the other replica never took the lease")

		By("the new leader brings the model back after its pod is deleted")
		// The pod may come back under the same name: compare UIDs.
		uidOfActive := func() string {
			pod := jsonpathOrEmpty("modeldeployment", modelName, tenantNS, "{.status.activePod}")
			if pod == "" {
				return ""
			}
			return jsonpathOrEmpty("pod", pod, tenantNS, "{.metadata.uid}")
		}
		pod := jsonpath("modeldeployment", modelName, tenantNS, "{.status.activePod}")
		oldUID := uidOfActive()
		Expect(oldUID).NotTo(BeEmpty())
		kubectl("delete", "pod", pod, "-n", tenantNS, "--wait=false")
		Eventually(func() bool {
			uid := uidOfActive()
			return uid != "" && uid != oldUID &&
				jsonpath("modeldeployment", modelName, tenantNS, "{.status.phase}") == "Serving"
		}, 4*time.Minute, 3*time.Second).Should(BeTrue(), "the deployment was not served again under the new leader")
		Eventually(func() string { return modelEventReasons() }, 30*time.Second, 2*time.Second).
			Should(ContainSubstring("Promoted"), "the new leader's promotion has no Event")

		By("and requests reach it through the proxy")
		Eventually(func() string {
			out, _ := curlPod("deploy-curl-failover", "default", "-sS", "-m", "30",
				"-H", fmt.Sprintf("X-Amphora-Model: %s/%s", tenantNS, modelName),
				"http://amphora-proxy.amphora-system.svc:8080/")
			return out
		}, 2*time.Minute, 5*time.Second).Should(ContainSubstring("model=" + modelName))
	})

	It("keeps serving under steady traffic and repeated releases for DEPLOY_SOAK", soak)

	It("stamps an approval with the account that gave it, whatever name the caller writes", func() {
		const approve, by = "amphora.amphora.sh/approve-promotion", "amphora.amphora.sh/promotion-approved-by"
		if releaseTag != "" {
			Skip("only for this checkout's manager")
		}
		annotate := func(user string, annotations ...string) {
			GinkgoHelper()
			kubectl(append([]string{"annotate", "modeldeployment", modelName, "-n", tenantNS, "--overwrite",
				"--as=" + user, "--as-group=system:masters"}, annotations...)...)
		}
		stamp := func() string {
			return jsonpath("modeldeployment", modelName, tenantNS,
				`{.metadata.annotations.amphora\.amphora\.sh/promotion-approved-by}`)
		}
		// The deployment is not paused, so the approval waits on it.
		annotate("alice", approve+"=true", by+"=mallory")
		Expect(stamp()).To(Equal("alice"))
		annotate("mallory", by+"=mallory")
		Expect(stamp()).To(Equal("alice"))
		annotate("alice", approve+"-")
		Expect(stamp()).To(BeEmpty())
	})

	It("identifies callers by client certificate once caller certificates are turned on", func() {
		if os.Getenv("DEPLOY_CHART") != "" {
			Skip("a published chart is tested with its default values")
		}
		if withHelm {
			out, err := run(os.Getenv("HELM"), "upgrade", "amphora", filepath.Join(repoRoot, "charts", "amphora"),
				"-n", systemNS, "--reuse-values", "--set", "proxy.callerCertificates.enabled=true", "--timeout", "5m")
			Expect(err).NotTo(HaveOccurred(), out)
		} else {
			Expect(applyStdin(callersOverlay())).To(Succeed())
		}
		// Ready only if the kubelet's probes work over https.
		kubectl("rollout", "status", "deployment/amphora-proxy", "-n", systemNS, "--timeout=5m")

		By("certificates for two tenants, issued as the template says")
		const otherNS = "other-team"
		template := filepath.Join(repoRoot, "config", "callers", "caller-certificate.yaml")
		raw, err := os.ReadFile(template) // #nosec G304 -- in-repo path
		Expect(err).NotTo(HaveOccurred())
		for _, ns := range []string{tenantNS, otherNS} {
			cmd := exec.Command("kubectl", "apply", "-n", systemNS, "-f", "-")
			cmd.Stdin = strings.NewReader(strings.ReplaceAll(string(raw), "NAMESPACE", ns))
			out, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
			kubectl("wait", "--for=condition=Ready", "certificate/amphora-caller-"+ns, "-n", systemNS, "--timeout=120s")
		}

		By("one caller per tenant, one with no certificate, and one with a certificate a tenant issued itself")
		// A tenant who may create Certificates can use the cluster-wide issuer,
		// which must not give them an identity at the proxy.
		Expect(applyStdin(fmt.Sprintf(`apiVersion: cert-manager.io/v1
kind: Certificate
metadata: {name: forged-caller, namespace: %s}
spec:
  commonName: %s
  secretName: forged-caller
  usages: [client auth]
  issuerRef: {name: amphora-ca, kind: ClusterIssuer}
`, systemNS, tenantNS))).To(Succeed())
		kubectl("wait", "--for=condition=Ready", "certificate/forged-caller", "-n", systemNS, "--timeout=120s")
		Expect(applyStdin(fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata: {name: callers, namespace: %[1]s}
spec:
  containers:
  - name: curl
    image: curlimages/curl:8.10.1
    command: [sleep, "600"]
    volumeMounts:
    - {name: own, mountPath: /own}
    - {name: other, mountPath: /other}
    - {name: forged, mountPath: /forged}
  volumes:
  - {name: own, secret: {secretName: amphora-caller-%[2]s}}
  - {name: other, secret: {secretName: amphora-caller-%[3]s}}
  - {name: forged, secret: {secretName: forged-caller}}
`, systemNS, tenantNS, otherNS))).To(Succeed())
		kubectl("wait", "--for=condition=Ready", "pod/callers", "-n", systemNS, "--timeout=120s")
		call := func(certDir string, extra ...string) (string, error) {
			args := []string{"exec", "callers", "-n", systemNS, "--", "curl", "-sS", "-m", "30", "--cacert", "/own/ca.crt",
				"-w", "\nstatus=%{http_code}", "-H", fmt.Sprintf("X-Amphora-Model: %s/%s", tenantNS, modelName)}
			if certDir != "" {
				args = append(args, "--cert", certDir+"/tls.crt", "--key", certDir+"/tls.key")
			}
			args = append(append(args, extra...), "https://amphora-proxy.amphora-system.svc:8080/")
			return kubectlTry(args...)
		}
		Eventually(func() string { out, _ := call("/own"); return out }, 2*time.Minute, 2*time.Second).
			Should(And(ContainSubstring("model="+modelName), ContainSubstring("status=200")))
		out, _ := call("")
		Expect(out).To(ContainSubstring("status=401"), "no certificate")
		out, _ = call("/other")
		Expect(out).To(ContainSubstring("status=403"), "another tenant's certificate")
		out, _ = call("/other", "-H", "X-Amphora-Tenant: "+tenantNS)
		Expect(out).To(ContainSubstring("status=403"), "another tenant's certificate and a false tenant header")
		out, err = call("/forged")
		Expect(err).To(HaveOccurred(), "the proxy accepted a certificate from another CA: %s", out)
		Expect(out).NotTo(ContainSubstring("status=200"))

		By("replacing the CA as docs/install.md says shuts out the certificates handed out before")
		kubectl("exec", "callers", "-n", systemNS, "--", "sh", "-c", "mkdir /tmp/old && cp /own/tls.* /tmp/old/")
		waitSecret := func(name string) {
			Eventually(func() string { return jsonpathOrEmpty("secret", name, systemNS, "{.data.tls\\.crt}") },
				2*time.Minute, time.Second).ShouldNot(BeEmpty(), name)
		}
		kubectl("delete", "secret", "amphora-caller-ca", "-n", systemNS)
		waitSecret("amphora-caller-ca")
		kubectl("delete", "secret", "amphora-proxy-serving", "amphora-caller-"+tenantNS, "-n", systemNS)
		waitSecret("amphora-proxy-serving")
		oldProxies := strings.Fields(kubectl("get", "pods", "-n", systemNS, "-l", "app.kubernetes.io/component=proxy",
			"-o", "name"))
		kubectl("rollout", "restart", "deployment/amphora-proxy", "-n", systemNS)
		// A proxy that is stopping still serves, and still trusts the old CA.
		kubectl(append([]string{"wait", "--for=delete", "-n", systemNS, "--timeout=5m"}, oldProxies...)...)
		Eventually(func() string { out, _ := call("/own"); return out }, 4*time.Minute, 3*time.Second).
			Should(ContainSubstring("status=200"), "the reissued certificate")
		out, err = call("/tmp/old")
		Expect(err).To(HaveOccurred(), "the proxy still accepts a certificate of the replaced CA: %s", out)
		Expect(out).NotTo(ContainSubstring("status=200"))
	})

	It("uninstalls in the order docs/uninstall.md gives and leaves nothing of amphora behind", func() {
		By("a namespace under the pod gate, and the network policies an operator applies")
		kubectl("create", "namespace", gatedNS)
		kubectl("label", "namespace", gatedNS, "amphora.amphora.sh/gate=enforce")
		kubectl("apply", "-n", gatedNS, "-f", filepath.Join(repoRoot, "config", "networkpolicy",
			"gated-namespace-egress.yaml"))
		kubectl("apply", "-n", tenantNS, "-f", filepath.Join(repoRoot, "config", "networkpolicy",
			"model-pod-egress.yaml"))

		By("step 1: deleting the deployments while the controller runs releases their finalizers")
		bash(uninstallStep(1))
		Eventually(func() string {
			out, _ := kubectlTry("get", "pods", "-n", tenantNS, "-o", "name")
			return out
		}, 2*time.Minute, 2*time.Second).Should(BeEmpty(), "the model pod should be garbage-collected")

		By("step 2: namespaces leave the pod gate")
		bash(uninstallStep(2))

		if withHelm {
			By("step 3: the guide's Helm commands remove the release, the resource definitions and the namespace")
			bash("HELM=" + os.Getenv("HELM") + "\n" + uninstallHelm())
		} else {
			By("step 3: the shipped manifests are deleted (the guide's `kubectl delete -k .`)")
			cmd := exec.Command("kubectl", "delete", "--ignore-not-found", "--timeout=5m", "-f", "-")
			cmd.Stdin = strings.NewReader(callersOverlay())
			out, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
		}

		By("step 4: tenant namespaces and the cluster are cleaned up")
		bash(uninstallStep(4))

		By("step 5: nothing named amphora is left")
		for _, kind := range []string{"crd", "clusterrole", "clusterrolebinding", "clusterissuer",
			"validatingwebhookconfiguration", "mutatingwebhookconfiguration", "namespace"} {
			Eventually(func() string {
				out, _ := kubectlTry("get", kind, "-o", "name")
				return grepAmphora(out)
			}, 2*time.Minute, 2*time.Second).Should(BeEmpty(), "leftover %s", kind)
		}
		left, err := kubectlTry("get", "secrets,configmaps,certificates,networkpolicies,pods", "-A", "-o", "name")
		Expect(err).NotTo(HaveOccurred(), left)
		Expect(grepAmphora(left)).To(BeEmpty())
		labels, err := kubectlTry("get", "nodes,namespaces", "--show-labels")
		Expect(err).NotTo(HaveOccurred(), labels)
		Expect(labels).NotTo(ContainSubstring("amphora.amphora.sh/"))

		By("and pods in the formerly gated namespace are admitted without amphora")
		kubectl("run", "after-uninstall", "-n", gatedNS, "--image=amphora-stubmodel:deploy",
			"--image-pull-policy=Never", "--restart=Never")
	})
})

// grepAmphora returns the lines of out that name something of amphora's. The
// kind cluster's own name contains "amphora", so names derived from its node
// (static control-plane pods) are not counted.
func grepAmphora(out string) string {
	cluster := os.Getenv("DEPLOY_KIND_CLUSTER")
	var hits []string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "amphora") && (cluster == "" || !strings.Contains(l, cluster)) {
			hits = append(hits, l)
		}
	}
	return strings.Join(hits, "\n")
}
