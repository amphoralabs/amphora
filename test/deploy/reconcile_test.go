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
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// reconcileTarget is the reconcile time the report compares against.
const reconcileTarget = 0.2 // seconds

// reconcileBucket matches one bucket of controller-runtime's reconcile time
// histogram: controller name, upper bound, cumulative count.
var reconcileBucket = regexp.MustCompile(
	`^controller_runtime_reconcile_time_seconds_bucket\{[^}]*controller="([^"]+)"[^}]*le="([^"]+)"[^}]*\} (\S+)$`)

// reconcileHist is, per controller, the cumulative count at each bucket bound.
type reconcileHist map[string]map[float64]float64

// leaderPod returns the manager pod that holds the leader lease (only the
// leader reconciles).
func leaderPod() string {
	GinkgoHelper()
	id := jsonpath("lease", leaderLease, systemNS, "{.spec.holderIdentity}")
	pod, _, _ := strings.Cut(id, "_")
	Expect(pod).To(HavePrefix("amphora-controller-manager-"))
	return pod
}

// readReconcileTimes reads the reconcile time histogram from the manager pod's
// metrics endpoint, as a caller bound to the metrics-reader role.
func readReconcileTimes(pod string) reconcileHist {
	GinkgoHelper()
	const sa = "deploy-metrics"
	if _, err := kubectlTry("get", "serviceaccount", sa, "-n", "default"); err != nil {
		kubectl("create", "serviceaccount", sa, "-n", "default")
		var role string
		for _, r := range strings.Fields(kubectl("get", "clusterrole", "-o", "name")) {
			if strings.HasSuffix(r, "metrics-reader") {
				role = strings.TrimPrefix(r, "clusterrole.rbac.authorization.k8s.io/")
			}
		}
		Expect(role).NotTo(BeEmpty(), "no metrics-reader ClusterRole installed")
		kubectl("create", "clusterrolebinding", sa, "--clusterrole="+role, "--serviceaccount=default:"+sa)
		DeferCleanup(func() {
			_, _ = kubectlTry("delete", "clusterrolebinding", sa, "--ignore-not-found")
			_, _ = kubectlTry("delete", "serviceaccount", sa, "-n", "default", "--ignore-not-found")
		})
	}
	token := kubectl("create", "token", sa, "-n", "default")
	ip := jsonpath("pod", pod, systemNS, "{.status.podIP}")
	Expect(ip).NotTo(BeEmpty(), "pod %s has no IP", pod)
	var out string
	Eventually(func() error {
		var err error
		out, err = curlPod("deploy-curl-metrics", "default", "-sSfk", "-m", "20",
			"-H", "Authorization: Bearer "+token, "https://"+ip+":8443/metrics")
		return err
	}, 2*time.Minute, 5*time.Second).Should(Succeed(), "reading the manager's metrics")
	hist := reconcileHist{}
	for _, line := range strings.Split(out, "\n") {
		m := reconcileBucket.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		le, err := strconv.ParseFloat(m[2], 64) // "+Inf" parses as +Inf
		Expect(err).NotTo(HaveOccurred(), line)
		n, err := strconv.ParseFloat(m[3], 64)
		Expect(err).NotTo(HaveOccurred(), line)
		if hist[m[1]] == nil {
			hist[m[1]] = map[float64]float64{}
		}
		hist[m[1]][le] += n
	}
	Expect(hist).NotTo(BeEmpty(), "no reconcile time histogram in the manager's metrics")
	return hist
}

// writeReconcileReport writes, per controller, the reconciles between two
// readings of the same pod, the share within reconcileTarget and the bucket
// bound the 99th percentile falls under, to bin/reconcile-report.tsv and the
// test log. It reports only; it does not fail the suite.
func writeReconcileReport(before, after reconcileHist, note string) {
	names := make([]string, 0, len(after))
	for n := range after {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "# %s\n", note)
	b.WriteString("controller\treconciles\twithin_200ms_pct\tp99_at_most_s\n")
	for _, name := range names {
		bounds := make([]float64, 0, len(after[name]))
		for le := range after[name] {
			bounds = append(bounds, le)
		}
		sort.Float64s(bounds)
		diff := func(le float64) float64 { return after[name][le] - before[name][le] }
		total := diff(math.Inf(1))
		if total <= 0 {
			_, _ = fmt.Fprintf(&b, "%s\t0\t-\t-\n", name)
			continue
		}
		p99 := math.Inf(1)
		for _, le := range bounds {
			if diff(le) >= 0.99*total {
				p99 = le
				break
			}
		}
		_, _ = fmt.Fprintf(&b, "%s\t%.0f\t%.2f\t%g\n", name, total, 100*diff(reconcileTarget)/total, p99)
	}
	_, _ = fmt.Fprint(GinkgoWriter, b.String())
	path := filepath.Join(repoRoot, "bin", "reconcile-report.tsv")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		_, _ = fmt.Fprintf(GinkgoWriter, "writing %s: %v\n", path, err)
	}
}
