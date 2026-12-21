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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// soakFor, when DEPLOY_SOAK is a Go duration (for example 2h), adds a soak to
// the suite: requests through the proxy every 200ms for that long, with a
// release of the model every DEPLOY_SOAK_RELEASE_EVERY (default 15m). It
// checks that no request failed, that the manager and proxy pods were not
// restarted, and that their memory did not keep growing. The load (soakload_test.go)
// is released with the model, and the leader's reconcile times are reported.
var soakFor = os.Getenv("DEPLOY_SOAK")

const (
	soakSampleEvery = time.Minute
	// Memory is judged after this warm-up, against the samples of the
	// following soakBaselineWindow, and only for soaks at least soakMinForGrowth long.
	soakWarmup         = 5 * time.Minute
	soakBaselineWindow = 10 * time.Minute
	soakMinForGrowth   = 30 * time.Minute
	// A container's memory at the end may exceed its baseline by this factor
	// plus this slack before it counts as growing.
	soakGrowthFactor = 1.5
	soakGrowthSlack  = 32 << 20
)

// memSample is one reading of every container in the system namespace.
type memSample struct {
	at    time.Duration
	bytes map[string]uint64 // pod/container -> working set
}

// systemMemory reads the working set of every container in the system
// namespace from the kubelet's summary API, through the API server.
func systemMemory() (map[string]uint64, error) {
	nodes, err := kubectlTry("get", "nodes", "-o", "jsonpath={.items[*].metadata.name}")
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, nodes)
	}
	out := map[string]uint64{}
	for _, node := range strings.Fields(nodes) {
		raw, err := kubectlTry("get", "--raw", "/api/v1/nodes/"+node+"/proxy/stats/summary")
		if err != nil {
			return nil, fmt.Errorf("%w: %s", err, raw)
		}
		var summary struct {
			Pods []struct {
				PodRef struct {
					Name      string `json:"name"`
					Namespace string `json:"namespace"`
				} `json:"podRef"`
				Containers []struct {
					Name   string `json:"name"`
					Memory struct {
						WorkingSetBytes *uint64 `json:"workingSetBytes"`
					} `json:"memory"`
				} `json:"containers"`
			} `json:"pods"`
		}
		if err := json.Unmarshal([]byte(raw), &summary); err != nil {
			return nil, err
		}
		for _, p := range summary.Pods {
			if p.PodRef.Namespace != systemNS {
				continue
			}
			for _, c := range p.Containers {
				if c.Memory.WorkingSetBytes != nil {
					out[p.PodRef.Name+"/"+c.Name] = *c.Memory.WorkingSetBytes
				}
			}
		}
	}
	return out, nil
}

// systemRestarts returns each system pod with its containers' restart counts.
func systemRestarts() string {
	GinkgoHelper()
	return kubectl("get", "pods", "-n", systemNS, "-o",
		`jsonpath={range .items[*]}{.metadata.name}={.status.containerStatuses[*].restartCount}{" "}{end}`)
}

func median(v []uint64) uint64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]uint64(nil), v...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[len(s)/2]
}

// releaseModel changes the model's spec so the controller releases a new
// version beside the serving one, and waits until the new pod serves.
func releaseModel(round int) time.Duration {
	GinkgoHelper()
	start := time.Now()
	before := jsonpath("modeldeployment", modelName, tenantNS, "{.status.activePod}")
	kubectl("patch", "modeldeployment", modelName, "-n", tenantNS, "--type=merge", "-p",
		fmt.Sprintf(`{"spec":{"env":[{"name":"SOAK_ROUND","value":"%d"}]}}`, round))
	gen := jsonpath("modeldeployment", modelName, tenantNS, "{.metadata.generation}")
	candidate := modelName + "-serve-" + gen // the name release.go gives the new version's pod
	Expect(candidate).NotTo(Equal(before), "the patch did not change the spec")
	Eventually(func() string {
		return jsonpathOrEmpty("modeldeployment", modelName, tenantNS,
			"{.status.activePod} {.status.phase} {.status.observedGeneration}")
	}, 5*time.Minute, time.Second).Should(Equal(candidate+" Serving "+gen), "release %d did not take over", round)
	return time.Since(start)
}

func soak() {
	if soakFor == "" {
		Skip("only with DEPLOY_SOAK")
	}
	total, err := time.ParseDuration(soakFor)
	Expect(err).NotTo(HaveOccurred(), "DEPLOY_SOAK")
	releaseEvery := 15 * time.Minute
	if v := os.Getenv("DEPLOY_SOAK_RELEASE_EVERY"); v != "" {
		releaseEvery, err = time.ParseDuration(v)
		Expect(err).NotTo(HaveOccurred(), "DEPLOY_SOAK_RELEASE_EVERY")
	}

	restartsBefore := systemRestarts()
	Expect(restartsBefore).NotTo(BeEmpty())
	leader := leaderPod()
	reconcilesBefore := readReconcileTimes(leader)
	startLoad()
	DeferCleanup(stopLoad)

	By(fmt.Sprintf("requests through the proxy every 200ms for %s, a release every %s", total, releaseEvery))
	stopTraffic := startTraffic("soak-traffic")
	start := time.Now()
	var samples []memSample
	var releases []time.Duration
	nextRelease := start.Add(releaseEvery)
	for elapsed := time.Duration(0); elapsed < total; elapsed = time.Since(start) {
		if m, err := systemMemory(); err == nil {
			samples = append(samples, memSample{at: elapsed, bytes: m})
		} else {
			_, _ = fmt.Fprintf(GinkgoWriter, "memory sample at %s failed: %v\n", elapsed.Round(time.Second), err)
		}
		if time.Now().After(nextRelease) && time.Since(start)+5*time.Minute < total {
			took := releaseModel(len(releases) + 1)
			releases = append(releases, took)
			_, _ = fmt.Fprintf(GinkgoWriter, "release %d served after %s\n", len(releases), took.Round(time.Second))
			loadStart := time.Now()
			releaseLoad(len(releases))
			_, _ = fmt.Fprintf(GinkgoWriter, "release %d of the %d load models served after %s\n",
				len(releases), loadModels, time.Since(loadStart).Round(time.Second))
			nextRelease = time.Now().Add(releaseEvery)
		}
		time.Sleep(soakSampleEvery)
	}

	By("every request succeeded")
	codes, failed := stopTraffic()
	writeSoakReport(samples, releases, len(codes), failed)
	if now := leaderPod(); now == leader {
		writeReconcileReport(reconcilesBefore, readReconcileTimes(leader), fmt.Sprintf(
			"reconcile time of the leader %s during a %s soak with %d releases of %d models and a pause pool of %d",
			leader, total, len(releases), loadModels+1, loadPoolOf))
	} else {
		_, _ = fmt.Fprintf(GinkgoWriter, "reconcile time not reported: the leader changed from %s to %s\n", leader, now)
	}
	Expect(failed).To(BeEmpty(), "of %d requests during the soak, these status codes failed", len(codes))

	By("the manager and proxy pods were not restarted or replaced")
	Expect(systemRestarts()).To(Equal(restartsBefore))

	if total < soakMinForGrowth {
		_, _ = fmt.Fprintf(GinkgoWriter, "memory growth not judged: soak shorter than %s\n", soakMinForGrowth)
		return
	}
	By("no manager or proxy container kept growing in memory")
	for name := range samples[len(samples)-1].bytes {
		var base, end []uint64
		for _, s := range samples {
			v, ok := s.bytes[name]
			switch {
			case !ok:
			case s.at >= soakWarmup && s.at < soakWarmup+soakBaselineWindow:
				base = append(base, v)
			case s.at >= total-5*soakSampleEvery:
				end = append(end, v)
			}
		}
		if len(base) == 0 || len(end) == 0 {
			continue
		}
		limit := uint64(float64(median(base))*soakGrowthFactor) + soakGrowthSlack
		Expect(median(end)).To(BeNumerically("<=", limit),
			"%s: working set %d bytes at the end, %d after warm-up", name, median(end), median(base))
	}
}

// writeSoakReport writes the memory samples and the outcome to
// bin/soak-report.tsv and to the test log.
func writeSoakReport(samples []memSample, releases []time.Duration, requests int, failed map[string]int) {
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "# requests\t%d\tfailed\t%v\n", requests, failed)
	for i, r := range releases {
		_, _ = fmt.Fprintf(&b, "# release\t%d\tserved_after_s\t%.0f\n", i+1, r.Seconds())
	}
	b.WriteString("minute\tcontainer\tworking_set_bytes\n")
	for _, s := range samples {
		names := make([]string, 0, len(s.bytes))
		for n := range s.bytes {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			_, _ = fmt.Fprintf(&b, "%.0f\t%s\t%d\n", s.at.Minutes(), n, s.bytes[n])
		}
	}
	_, _ = fmt.Fprint(GinkgoWriter, b.String())
	path := filepath.Join(repoRoot, "bin", "soak-report.tsv")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		_, _ = fmt.Fprintf(GinkgoWriter, "writing %s: %v\n", path, err)
	}
}
