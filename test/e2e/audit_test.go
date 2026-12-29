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
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/amphoralabs/amphora/internal/audit"
)

const (
	auditNS     = "amphora-audit"
	auditBucket = "amphora-audit"
	auditUser   = "amphora"
	auditKeySec = "amphora-audit-key"
	auditS3Sec  = "amphora-audit-s3"
	// Same pinned server as `make test-objectlock` and the GPU suite.
	minioImage = "cgr.dev/chainguard/minio@sha256:7cba7a29c46ea160cf4680fec4071732fb46837c2ef403bd322cd8ed8a7c2589"
	// The proxy refuses requests once entries have waited this long for the
	// bucket; short, so the outage spec sees it.
	auditMaxUnwritten = "15s"
	reasonAuditDown   = "AuditUnavailable"
	condPromotionRec  = `{.status.conditions[?(@.type=="PromotionRecorded")]`
)

var forwardedPort = regexp.MustCompile(`Forwarding from 127\.0\.0\.1:(\d+)`)

func minioManifest(pass string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata: {name: %[1]s}
---
apiVersion: v1
kind: Secret
metadata: {name: minio, namespace: %[1]s}
stringData: {MINIO_ROOT_USER: %[2]s, MINIO_ROOT_PASSWORD: %[3]s}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: minio, namespace: %[1]s}
spec:
  accessModes: [ReadWriteOnce]
  resources: {requests: {storage: 1Gi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: minio, namespace: %[1]s}
spec:
  replicas: 1
  strategy: {type: Recreate}
  selector: {matchLabels: {app: minio}}
  template:
    metadata: {labels: {app: minio}}
    spec:
      containers:
      - name: minio
        image: %[4]s
        args: [server, /data]
        envFrom: [{secretRef: {name: minio}}]
        ports: [{containerPort: 9000}]
        readinessProbe: {httpGet: {path: /minio/health/ready, port: 9000}, periodSeconds: 2}
        volumeMounts: [{name: data, mountPath: /data}]
      volumes: [{name: data, persistentVolumeClaim: {claimName: minio}}]
---
apiVersion: v1
kind: Service
metadata: {name: minio, namespace: %[1]s}
spec:
  selector: {app: minio}
  ports: [{port: 9000, targetPort: 9000}]
`, auditNS, auditUser, pass, minioImage)
}

// auditArgsPatch adds the audit flags, the bucket credentials and the signing
// key to container 0 of a Deployment. withMounts says the container already
// has volumeMounts and the pod volumes (append to them); otherwise they are
// created.
func auditArgsPatch(dash string, withMounts bool, extraArgs ...string) string {
	const container = "/spec/template/spec/containers/0/"
	add := func(path string, value any) map[string]any {
		return map[string]any{"op": "add", "path": path, "value": value}
	}
	args := append([]string{
		dash + "audit-signing-key=/etc/amphora/audit/audit.key",
		dash + "audit-s3-bucket=" + auditBucket,
		dash + "audit-s3-endpoint=minio." + auditNS + ".svc:9000",
		dash + "audit-s3-region=us-east-1",
		dash + "audit-s3-insecure",
	}, extraArgs...)
	ops := make([]map[string]any, 0, len(args)+3)
	for _, a := range args {
		ops = append(ops, add(container+"args/-", a))
	}
	mount := map[string]any{keyName: "audit-key", "mountPath": "/etc/amphora/audit", "readOnly": true}
	volume := map[string]any{keyName: "audit-key", "secret": map[string]any{"secretName": auditKeySec}}
	ops = append(ops, add(container+"envFrom", []any{map[string]any{"secretRef": map[string]any{keyName: auditS3Sec}}}))
	if withMounts {
		ops = append(ops, add(container+"volumeMounts/-", mount), add("/spec/template/spec/volumes/-", volume))
	} else {
		ops = append(ops, add(container+"volumeMounts", []any{mount}), add("/spec/template/spec/volumes", []any{volume}))
	}
	b, err := json.Marshal(ops)
	Expect(err).NotTo(HaveOccurred())
	return string(b)
}

// portForward forwards a free local port to port of target and returns
// "127.0.0.1:<port>" and a function that stops the forward.
func portForward(ns, target string, port int) (string, func()) {
	GinkgoHelper()
	cmd := exec.Command(kubectlBin, "port-forward", "-n", ns, target, fmt.Sprintf(":%d", port))
	stdout, err := cmd.StdoutPipe()
	Expect(err).NotTo(HaveOccurred())
	Expect(cmd.Start()).To(Succeed())
	stop := func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }
	found := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if m := forwardedPort.FindStringSubmatch(sc.Text()); m != nil {
				found <- m[1]
				break
			}
		}
		for sc.Scan() { // keep the pipe drained
		}
	}()
	select {
	case p := <-found:
		return "127.0.0.1:" + p, stop
	case <-time.After(30 * time.Second):
		stop()
		Fail("kubectl port-forward to " + target + " never started")
		return "", nil
	}
}

// setMinIOReplicas scales MinIO and waits until the change is complete.
func setMinIOReplicas(n int) {
	GinkgoHelper()
	kubectl("scale", "deploy/minio", "-n", auditNS, fmt.Sprintf("--replicas=%d", n))
	kubectl("rollout", "status", "deploy/minio", "-n", auditNS, "--timeout=180s")
	Eventually(func() int {
		out, _ := kubectlTry(verbGet, kindPod, "-n", auditNS, "-l", "app=minio", "-o", keyName)
		return len(strings.Fields(out))
	}, 2*time.Minute, 2*time.Second).Should(Equal(n))
}

// waitForSinglePod waits until the deployment's rollout is done and its old
// pod is gone, so the Service only reaches the new one.
func waitForSinglePod(deploy, app string) {
	GinkgoHelper()
	kubectl("rollout", "status", "deploy/"+deploy, "-n", systemNS, "--timeout=180s")
	Eventually(func() int {
		out, _ := kubectlTry(verbGet, kindPod, "-n", systemNS, "-l", "app="+app, "-o", keyName)
		return len(strings.Fields(out))
	}, 2*time.Minute, 2*time.Second).Should(Equal(1), "the old %s pod never went away", deploy)
}

var _ = Describe("audit record in an Object Lock bucket", Ordered, func() {
	var (
		auditCLI string
		pubKey   string
		s3Pass   string
	)

	// auditCmd runs amphora-audit against the bucket through a port-forward to
	// MinIO, and returns its stdout, stderr and exit code.
	auditCmd := func(sub string, args ...string) (string, string, int) {
		GinkgoHelper()
		endpoint, stop := portForward(auditNS, "deploy/minio", 9000)
		defer stop()
		full := append([]string{sub, "-s3-endpoint", endpoint, "-s3-bucket", auditBucket,
			"-s3-region", "us-east-1", "-s3-insecure", "-public-key", pubKey}, args...)
		cmd := exec.Command(auditCLI, full...)
		cmd.Env = append(os.Environ(), "AWS_ACCESS_KEY_ID="+auditUser, "AWS_SECRET_ACCESS_KEY="+s3Pass)
		var out, errOut strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errOut
		err := cmd.Run()
		code := 0
		if exitErr, ok := err.(*exec.ExitError); ok {
			code = exitErr.ExitCode()
		} else {
			Expect(err).NotTo(HaveOccurred())
		}
		return out.String(), errOut.String(), code
	}

	// report returns the activity report for one deployment.
	report := func(deployment string) audit.ActivityReport {
		GinkgoHelper()
		out, errOut, code := auditCmd("report", "-format", "json", "-deployment", deployment)
		Expect(code).To(Equal(0), "amphora-audit report:\n%s\n%s", out, errOut)
		var r audit.ActivityReport
		Expect(json.Unmarshal([]byte(out), &r)).To(Succeed(), out)
		return r
	}

	// inventory returns, for each model component of one deployment's
	// inventory (CycloneDX), its Amphora properties by name.
	inventory := func(deployment string) []map[string]string {
		GinkgoHelper()
		out, errOut, code := auditCmd("inventory", "-deployment", deployment)
		Expect(code).To(Equal(0), "amphora-audit inventory:\n%s\n%s", out, errOut)
		var bom struct {
			Components []struct {
				Type       string `json:"type"`
				Properties []struct{ Name, Value string }
			} `json:"components"`
		}
		Expect(json.Unmarshal([]byte(out), &bom)).To(Succeed(), out)
		var models []map[string]string
		for _, c := range bom.Components {
			if c.Type != "machine-learning-model" {
				continue
			}
			p := map[string]string{}
			for _, kv := range c.Properties {
				p[kv.Name] = kv.Value
			}
			models = append(models, p)
		}
		return models
	}

	expectVerified := func() {
		GinkgoHelper()
		out, errOut, code := auditCmd("verify")
		Expect(code).To(Equal(0), "amphora-audit verify:\n%s\n%s", out, errOut)
	}

	BeforeAll(func() {
		By("building amphora-audit and a signing key")
		dir := GinkgoT().TempDir()
		auditCLI = filepath.Join(dir, "amphora-audit")
		build := exec.Command("go", verbBuild, "-o", auditCLI, "./cmd/amphora-audit")
		build.Dir = "../.."
		out, err := build.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "go build amphora-audit:\n%s", out)
		out, err = exec.Command(auditCLI, "keygen", "-out", filepath.Join(dir, "audit")).CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "amphora-audit keygen:\n%s", out)
		pubKey = filepath.Join(dir, "audit.pub")
		privPEM, err := os.ReadFile(filepath.Join(dir, "audit.key"))
		Expect(err).NotTo(HaveOccurred())

		By("starting MinIO and creating a bucket with Object Lock")
		buf := make([]byte, 16)
		_, err = rand.Read(buf)
		Expect(err).NotTo(HaveOccurred())
		s3Pass = hex.EncodeToString(buf)
		apply(minioManifest(s3Pass))
		kubectl("rollout", "status", "deploy/minio", "-n", auditNS, "--timeout=180s")
		endpoint, stop := portForward(auditNS, "deploy/minio", 9000)
		client, err := minio.New(endpoint, &minio.Options{Creds: credentials.NewStaticV4(auditUser, s3Pass, "")})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() error {
			return client.MakeBucket(context.Background(), auditBucket,
				minio.MakeBucketOptions{Region: "us-east-1", ObjectLocking: true})
		}, time.Minute, 2*time.Second).Should(Succeed())
		stop()

		By("giving the manager and the proxy the key and the bucket")
		apply(secretManifest(auditKeySec, systemNS, map[string][]byte{"audit.key": privPEM}))
		apply(secretManifest(auditS3Sec, systemNS, map[string][]byte{
			"AWS_ACCESS_KEY_ID": []byte(auditUser), "AWS_SECRET_ACCESS_KEY": []byte(s3Pass)}))
		kubectl("patch", "deploy/manager", "-n", systemNS, "--type=json", "-p", auditArgsPatch("--", true))
		kubectl("patch", "deploy/proxy", "-n", systemNS, "--type=json", "-p",
			auditArgsPatch("-", false, "-audit-max-unwritten="+auditMaxUnwritten))
		waitForManagerRestart(modelDeployment("admission-warmup"))
		waitForSinglePod("proxy", "proxy")
		// Both open the bucket at startup and exit if it refuses, so a
		// running pod with this line is writing to it.
		Eventually(func() string {
			logs, _ := kubectlTry("logs", "deploy/manager", "-n", systemNS)
			return logs
		}, time.Minute, 2*time.Second).Should(ContainSubstring("audit record enabled"))
		Eventually(func() string {
			logs, _ := kubectlTry("logs", "deploy/proxy", "-n", systemNS)
			return logs
		}, time.Minute, 2*time.Second).Should(ContainSubstring("audit record enabled"))
	})

	AfterAll(func() {
		_, _ = kubectlTry(verbDelete, kindMD, "e2e-audit", "e2e-audit-outage", "-n", nsDefault,
			"--ignore-not-found", "--timeout=120s")
		stopPodsNow("amphora.amphora.sh/hijacked-by in (e2e-audit,e2e-audit-outage)")
		_, _ = kubectlTry("rollout", "undo", "deploy/manager", "-n", systemNS)
		_, _ = kubectlTry("rollout", "undo", "deploy/proxy", "-n", systemNS)
		// Specs in other containers may run next and create through the webhook
		// or send requests through the proxy.
		waitForManagerRestart(modelDeployment("admission-warmup"))
		waitForSinglePod("proxy", "proxy")
		_, _ = kubectlTry(verbDelete, "secret", auditKeySec, auditS3Sec, "-n", systemNS, "--ignore-not-found")
		_, _ = kubectlTry(verbDelete, "namespace", auditNS, "--ignore-not-found", "--timeout=120s")
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			var b strings.Builder
			for _, d := range []string{"manager", "proxy"} {
				logs, _ := kubectlTry("logs", "deploy/"+d, "-n", systemNS, "--tail=80")
				fmt.Fprintf(&b, "--- %s logs ---\n%s\n", d, logs)
			}
			objs, _ := kubectlTry(verbGet, "modeldeployments,pods", "-n", nsDefault, "-o", "yaml")
			minioState, _ := kubectlTry(verbGet, "deploy,pods,svc,endpoints", "-n", auditNS, "-o", "wide")
			fmt.Fprintf(&b, "--- objects ---\n%s\n--- %s ---\n%s\n", objs, auditNS, minioState)
			_, _ = fmt.Fprint(GinkgoWriter, b.String())
		}
	})

	It("records a promotion and the requests served, in a record that verifies", func() {
		const name = "e2e-audit"
		apply(modelDeployment(name))
		Eventually(func() string { return field(kindMD, name, "{.status.phase}") }, 3*time.Minute, 2*time.Second).
			Should(Equal("Serving"))
		Expect(field(kindMD, name, condPromotionRec+".status}")).To(Equal("True"))

		Eventually(func() (string, error) { return viaProxy("audit-req", modelKeyPrefix+name, 20) },
			time.Minute, 3*time.Second).Should(ContainSubstring("model=" + name))
		Expect(statusViaProxy("audit-missing", modelKeyPrefix+"e2e-audit-missing")).To(Equal("404"))

		expectVerified()
		// The proxy writes every couple of seconds; wait for the request.
		Eventually(func() int {
			for _, a := range report(modelKeyPrefix + name).Access {
				if a.Model == modelKeyPrefix+name {
					return a.Allowed
				}
			}
			return 0
		}, time.Minute, 3*time.Second).Should(BeNumerically(">=", 1))
		r := report(modelKeyPrefix + name)
		Expect(r.Verified).To(BeTrue())
		Expect(r.Deployments).To(HaveLen(1))
		Expect(r.Deployments[0].Promotions).To(Equal(1))

		Eventually(func() map[string]int {
			for _, a := range report(modelKeyPrefix + "e2e-audit-missing").Access {
				return a.Denied
			}
			return nil
		}, time.Minute, 3*time.Second).Should(HaveKeyWithValue("unknown_model", BeNumerically(">=", 1)))
	})

	It("refuses requests and withholds promotions while the bucket cannot be written", func() {
		const name = "e2e-audit-outage"
		served := modelKeyPrefix + "e2e-audit"

		By("cutting the manager and the proxy off from the bucket")
		// MinIO stops; its data stays on the volume. Stopping closes open
		// connections, and new ones are refused (the Service has no endpoints).
		setMinIOReplicas(0)
		// Only for a failure before the bucket is back; by then AfterAll may
		// have removed the namespace, so this must not fail.
		DeferCleanup(func() { _, _ = kubectlTry("scale", "deploy/minio", "-n", auditNS, "--replicas=1") })

		// The first request is queued; once entries have waited longer than
		// -audit-max-unwritten the proxy refuses rather than serve unrecorded.
		Eventually(func() string { return statusViaProxy("audit-outage", served) }, 2*time.Minute, 3*time.Second).
			Should(Equal("503"))

		// The GPU node takes one SingleTenant model: free it for the next one.
		deleteAndWait(kindMD, "e2e-audit")
		apply(modelDeployment(name))
		Eventually(func() string { return field(kindMD, name, condPromotionRec+".reason}") },
			3*time.Minute, 2*time.Second).Should(Equal(reasonAuditDown))
		Consistently(func() string { return field(kindMD, name, "{.status.phase}") }, 15*time.Second, 3*time.Second).
			ShouldNot(Equal("Serving"))
		Expect(field(kindMD, name, "{.status.endpoint}")).To(BeEmpty())

		By("reconnecting the bucket")
		setMinIOReplicas(1)
		Eventually(func() string { return field(kindMD, name, "{.status.phase}") }, 3*time.Minute, 2*time.Second).
			Should(Equal("Serving"))
		Expect(field(kindMD, name, condPromotionRec+".status}")).To(Equal("True"))
		Eventually(func() (string, error) { return viaProxy("audit-back", modelKeyPrefix+name, 20) },
			2*time.Minute, 3*time.Second).Should(ContainSubstring("model=" + name))

		By("checking the record still verifies and shows the outage")
		expectVerified()
		r := report(modelKeyPrefix + name)
		Expect(r.Verified).To(BeTrue())
		Expect(r.Deployments).To(HaveLen(1))
		// Each retry during the outage queued a promotion and then the entry
		// saying it was withheld; both reach the record once it is back.
		Expect(r.Deployments[0].Promotions).To(BeNumerically(">=", 1))
		Expect(r.Deployments[0].Events).To(ContainElement(And(
			HaveField("Decision", "Warming"), HaveField("Reason", reasonAuditDown))))
		// Refusals are queued like any entry and written once the bucket is back.
		Eventually(func() map[string]int {
			for _, a := range report(served).Access {
				return a.Denied
			}
			return nil
		}, time.Minute, 3*time.Second).Should(HaveKeyWithValue("audit_unavailable", BeNumerically(">=", 1)))

		By("listing the deleted deployment in the inventory, with its region, until its deletion")
		// The deletion was queued during the outage and written once the bucket was back.
		Eventually(func() []map[string]string { return inventory(served) }, time.Minute, 3*time.Second).
			Should(ConsistOf(And(HaveKeyWithValue("amphora:region", regionPrimary),
				HaveKeyWithValue("amphora:live:endedBy", "deleted"))))
	})
})
