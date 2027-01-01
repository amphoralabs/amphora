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
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sigstore/sigstore-go/pkg/sign"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/amphoralabs/amphora/internal/imageverify"
)

const (
	registryImage  = "amphora-registry:e2e"
	registryName   = "e2e-registry"
	imageSigningCM = "amphora-image-signing"
	gatedImagesNS  = "e2e-gated-images"
	condImage      = "{.status.conditions[?(@.type=='ImageVerified')]"
)

// imageStore pushes images and signatures to the in-cluster registry through a
// port-forward. Images are named by the registry's cluster IP, the one address
// that both the manager and the nodes reach (a private address is read over
// plain HTTP by the manager's client).
type imageStore struct {
	base v1.Image // the stub model server
	host string   // <cluster IP>:5000
}

// push stores a copy of the stub model server with a digest of its own under
// repo:v1, and returns its reference as the cluster sees it, pinned by digest.
func (s imageStore) push(repo string) string {
	GinkgoHelper()
	cfg, err := s.base.ConfigFile()
	Expect(err).NotTo(HaveOccurred())
	cfg = cfg.DeepCopy()
	cfg.Config.Labels = map[string]string{"amphora.test/image": repo}
	img, err := mutate.ConfigFile(s.base, cfg)
	Expect(err).NotTo(HaveOccurred())
	digest, err := img.Digest()
	Expect(err).NotTo(HaveOccurred())
	s.forwarded(func(local string) {
		tag, err := name.NewTag(local + "/" + repo + ":v1")
		Expect(err).NotTo(HaveOccurred())
		Expect(remote.Write(tag, img)).To(Succeed())
	})
	return s.host + "/" + repo + "@" + digest.String()
}

// sign attaches to image what `cosign sign --key` attaches: a Sigstore bundle
// over the image digest, stored as an OCI referrer.
func (s imageStore) sign(image string, key *sign.EphemeralKeypair) {
	GinkgoHelper()
	repo, digest, _ := strings.Cut(strings.TrimPrefix(image, s.host+"/"), "@")
	stmt, err := json.Marshal(map[string]any{
		"_type": "https://in-toto.io/Statement/v1",
		"subject": []map[string]any{{keyName: "image",
			"digest": map[string]string{"sha256": strings.TrimPrefix(digest, "sha256:")}}},
		"predicateType": "https://sigstore.dev/cosign/sign/v1",
		"predicate":     map[string]any{},
	})
	Expect(err).NotTo(HaveOccurred())
	pb, err := sign.Bundle(&sign.DSSEData{Data: stmt, PayloadType: "application/vnd.in-toto+json"}, key,
		sign.BundleOptions{})
	Expect(err).NotTo(HaveOccurred())
	bundle, err := protojson.Marshal(pb)
	Expect(err).NotTo(HaveOccurred())

	s.forwarded(func(local string) {
		subject, err := name.NewDigest(local + "/" + repo + "@" + digest)
		Expect(err).NotTo(HaveOccurred())
		desc, err := remote.Head(subject)
		Expect(err).NotTo(HaveOccurred())
		img, err := mutate.AppendLayers(empty.Image, static.NewLayer(bundle, imageverify.BundleArtifactType))
		Expect(err).NotTo(HaveOccurred())
		img = mutate.MediaType(mutate.ConfigMediaType(img, imageverify.BundleArtifactType), types.OCIManifestSchema1)
		referrer, ok := mutate.Subject(img, *desc).(v1.Image)
		Expect(ok).To(BeTrue())
		h, err := referrer.Digest()
		Expect(err).NotTo(HaveOccurred())
		Expect(remote.Write(subject.Context().Digest(h.String()), referrer)).To(Succeed())
	})
}

// forwarded calls do with a local address of the registry.
func (s imageStore) forwarded(do func(local string)) {
	GinkgoHelper()
	local, stop := portForward(systemNS, "deploy/"+registryName, 5000)
	defer stop()
	do(local)
}

func modelDeploymentOf(name, image string) string {
	return strings.Replace(modelDeployment(name), "amphora-stubmodel:e2e", image, 1)
}

// gatedImagePod is a plain pod, as a team would run a model server itself.
func gatedImagePod(name, image string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata: {name: %s, namespace: %s}
spec:
  containers: [{name: server, image: "%s"}]
`, name, gatedImagesNS, image)
}

// tryApply applies manifest and returns kubectl's output.
func tryApply(manifest string) (string, error) {
	cmd := exec.Command(kubectlBin, verbApply, "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// expectNoPodOf checks for 15 seconds that md has no pod and no endpoint.
func expectNoPodOf(md string) {
	GinkgoHelper()
	Consistently(func() int { return hijackedPods(md) }, 15*time.Second, time.Second).Should(BeZero())
	Expect(field(kindMD, md, "{.status.endpoint}")).To(BeEmpty())
}

var _ = Describe("image signatures on a real cluster", Ordered, func() {
	var (
		store    imageStore
		trusted  *sign.EphemeralKeypair
		signed   string
		unsigned string
	)

	BeforeAll(func() {
		By("running a registry in the cluster")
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
      - name: registry
        image: %[3]s
        imagePullPolicy: IfNotPresent
        readinessProbe: {httpGet: {path: /v2/, port: 5000}, periodSeconds: 1}
---
apiVersion: v1
kind: Service
metadata: {name: %[1]s, namespace: %[2]s}
spec:
  selector: {app: %[1]s}
  ports: [{port: 5000}]
`, registryName, systemNS, registryImage))
		kubectl("rollout", "status", "deploy/"+registryName, "-n", systemNS, "--timeout=120s")
		store.host = kubectl(verbGet, "svc", registryName, "-n", systemNS, "-o", "jsonpath={.spec.clusterIP}") + ":5000"

		By("letting the GPU node pull from it over plain HTTP")
		dir := "/etc/containerd/certs.d/" + store.host
		out, err := exec.Command("docker", "exec", gpuNode(), "sh", "-c",
			fmt.Sprintf(`mkdir -p %[1]s && echo 'server = "http://%[2]s"' > %[1]s/hosts.toml`, dir, store.host)).CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))

		By("pushing a signed and an unsigned model server image")
		tar := filepath.Join(GinkgoT().TempDir(), "stub.tar")
		save, err := run("docker", "save", "-o", tar, "amphora-stubmodel:e2e")
		Expect(err).NotTo(HaveOccurred(), save)
		store.base, err = tarball.ImageFromPath(tar, nil)
		Expect(err).NotTo(HaveOccurred())
		trusted, err = sign.NewEphemeralKeypair(nil)
		Expect(err).NotTo(HaveOccurred())
		signed, unsigned = store.push("models/signed"), store.push("models/unsigned")
		store.sign(signed, trusted)

		By("giving the manager the public key")
		pub, err := trusted.GetPublicKeyPem()
		Expect(err).NotTo(HaveOccurred())
		pubFile := filepath.Join(GinkgoT().TempDir(), "cosign.pub")
		Expect(os.WriteFile(pubFile, []byte(pub), 0o600)).To(Succeed())
		kubectl("create", "configmap", imageSigningCM, "-n", systemNS, "--from-file=cosign.pub="+pubFile)
		kubectl("patch", "deploy/manager", "-n", systemNS, "--type=json", "-p", `[
 {"op":"add","path":"/spec/template/spec/containers/0/args/-",
  "value":"--image-signing-public-key=/etc/amphora/signing/cosign.pub"},
 {"op":"add","path":"/spec/template/spec/containers/0/volumeMounts/-",
  "value":{"name":"image-signing","mountPath":"/etc/amphora/signing","readOnly":true}},
 {"op":"add","path":"/spec/template/spec/volumes/-",
  "value":{"name":"image-signing","configMap":{"name":"`+imageSigningCM+`"}}}
]`)
		waitForManagerRestart(modelDeploymentOf("admission-warmup-signed", signed))
	})

	AfterAll(func() {
		_, _ = kubectlTry(verbDelete, "namespace", gatedImagesNS, "--ignore-not-found", "--timeout=120s")
		for _, md := range []string{"e2e-image-signed", "e2e-image-unsigned", "e2e-image-foreign", "e2e-image-outage"} {
			_, _ = deleteNow(kindMD, md)
		}
		_, _ = kubectlTry("rollout", "undo", "deploy/manager", "-n", systemNS)
		// Specs in other containers may run next and create through the webhook.
		waitForManagerRestart(modelDeployment("admission-warmup"))
		_, _ = kubectlTry(verbDelete, "configmap", imageSigningCM, "-n", systemNS, "--ignore-not-found")
		_, _ = kubectlTry(verbDelete, "deploy,svc", registryName, "-n", systemNS, "--ignore-not-found")
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			logs, _ := kubectlTry("logs", "deploy/manager", "-n", systemNS, "--tail=80")
			objs, _ := kubectlTry(verbGet, "modeldeployments,pods,events", "-n", nsDefault, "-o", "wide")
			gated, _ := kubectlTry(verbGet, "pods,events", "-n", gatedImagesNS, "-o", "wide")
			_, _ = fmt.Fprintf(GinkgoWriter, "--- manager logs ---\n%s\n--- objects ---\n%s\n%s\n", logs, objs, gated)
		}
	})

	It("refuses at admission an image that is not pinned by digest", func() {
		tagged, _, _ := strings.Cut(signed, "@")
		out, err := tryApply(modelDeploymentOf("e2e-image-tag", tagged+":v1"))
		Expect(err).To(HaveOccurred(), "an image named by tag was admitted")
		Expect(out).To(ContainSubstring("digest"))
	})

	It("serves a signed image, and keeps it serving when the next version is not signed", func() {
		const md = "e2e-image-signed"
		apply(modelDeploymentOf(md, signed))
		Eventually(func() string { return field(kindMD, md, "{.status.phase}") }, 4*time.Minute, 2*time.Second).
			Should(Equal("Serving"))
		Expect(field(kindMD, md, condImage+".reason}")).To(Equal("SignatureVerified"))
		pod := field(kindMD, md, "{.status.activePod}")
		_, digest, _ := strings.Cut(signed, "@")
		Expect(field(kindPod, pod, "{.status.containerStatuses[0].imageID}")).To(ContainSubstring(digest))

		kubectl("patch", kindMD, md, "-n", nsDefault, "--type=merge", "-p", `{"spec":{"image":"`+unsigned+`"}}`)
		Eventually(func() string { return field(kindMD, md, condImage+".reason}") }, time.Minute, time.Second).
			Should(Equal("SignatureNotFound"))
		Consistently(func() int { return hijackedPods(md) }, 15*time.Second, time.Second).Should(Equal(1))
		Expect(field(kindMD, md, "{.status.activePod}")).To(Equal(pod))
		out, err := viaProxy("curl-image-signed", modelKeyPrefix+md, 20)
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).To(ContainSubstring("model=" + md))
		deleteAndWait(kindMD, md)
	})

	It("starts no pod for an unsigned image, until the trusted key signs it", func() {
		const md = "e2e-image-unsigned"
		apply(modelDeploymentOf(md, unsigned))
		Eventually(func() string { return field(kindMD, md, condImage+".reason}") }, time.Minute, time.Second).
			Should(Equal("SignatureNotFound"))
		expectNoPodOf(md)
		Expect(field(kindMD, md, "{.status.phase}")).To(Equal("Pending"))
		Expect(field(kindMD, md, "{.status.conditions[?(@.type=='Ready')].reason}")).To(Equal("ImageNotVerified"))

		store.sign(unsigned, trusted)
		Eventually(func() string { return field(kindMD, md, "{.status.phase}") }, 4*time.Minute, 2*time.Second).
			Should(Equal("Serving"))
		deleteAndWait(kindMD, md)
	})

	It("rejects an image signed with a key it does not trust", func() {
		const md = "e2e-image-foreign"
		foreign, err := sign.NewEphemeralKeypair(nil)
		Expect(err).NotTo(HaveOccurred())
		image := store.push("models/foreign")
		store.sign(image, foreign)
		apply(modelDeploymentOf(md, image))
		Eventually(func() string { return field(kindMD, md, condImage+".reason}") }, time.Minute, time.Second).
			Should(Equal("SignatureInvalid"))
		expectNoPodOf(md)
		Expect(field(kindMD, md, "{.status.phase}")).To(Equal("Rejected"))
		deleteAndWait(kindMD, md)
	})

	It("lets only signed images into a gated namespace", func() {
		kubectl("create", "namespace", gatedImagesNS)
		kubectl("label", "namespace", gatedImagesNS, "amphora.amphora.sh/gate=enforce")
		image := store.push("models/gated")
		// A namespace's label takes a moment to reach the API server's webhook
		// matching; until then a pod is not checked. Dry runs create nothing.
		Eventually(func() error {
			cmd := exec.Command(kubectlBin, verbApply, "--dry-run=server", "-f", "-")
			cmd.Stdin = strings.NewReader(gatedImagePod("probe", image))
			return cmd.Run()
		}, time.Minute, time.Second).ShouldNot(Succeed(), "the gate never refused an unsigned image")

		out, err := tryApply(gatedImagePod("unsigned", image))
		Expect(err).To(HaveOccurred(), "an unsigned image was admitted to a gated namespace")
		Expect(out).To(ContainSubstring(imageverify.ErrNoSignature.Error()))

		apply(gatedImagePod("signed", signed))
		Eventually(func() string {
			out, _ := kubectlTry(verbGet, kindPod, "signed", "-n", gatedImagesNS, "-o", "jsonpath={.status.phase}")
			return out
		}, 2*time.Minute, 2*time.Second).Should(Equal("Running"))
	})

	// Last: the registry keeps images in memory, so stopping it loses them.
	It("starts no pod while the registry cannot be reached", func() {
		const md = "e2e-image-outage"
		kubectl("scale", "deploy/"+registryName, "-n", systemNS, "--replicas=0")
		Eventually(func() string {
			out, _ := kubectlTry(verbGet, kindPod, "-n", systemNS, "-l", "app="+registryName, "-o", keyName)
			return out
		}, time.Minute, time.Second).Should(BeEmpty())
		apply(modelDeploymentOf(md, signed))
		Eventually(func() string { return field(kindMD, md, condImage+".reason}") }, 2*time.Minute, time.Second).
			Should(Equal("VerificationUnavailable"))
		expectNoPodOf(md)
		deleteAndWait(kindMD, md)
	})
})
