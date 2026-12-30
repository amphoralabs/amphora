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

package controller

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
)

const (
	// evalFailureThreshold is the number of consecutive gate failures after
	// which auto-promotion pauses pending manual approval
	// (false-negative handling), so a flaky probe cannot loop
	// swap/rollback forever.
	evalFailureThreshold = 3
	// ApprovePromotionAnnotation, set to "true" on a paused ModelDeployment,
	// resets the circuit breaker and lets promotion resume.
	ApprovePromotionAnnotation = "amphora.amphora.sh/approve-promotion"
	// ApprovedByAnnotation holds the account that set
	// ApprovePromotionAnnotation, until the approval is used. The admission
	// webhook writes it; a value from anyone else is replaced or refused.
	ApprovedByAnnotation = "amphora.amphora.sh/promotion-approved-by"
	// evalRetryInterval is the poll interval while waiting for a pod to
	// become Ready.
	evalRetryInterval = 5
	// evalRetryBase is the wait before the next attempt after a first eval-gate
	// failure; it doubles with each consecutive failure, up to evalRetryMax.
	evalRetryBase = 10 * time.Second
	evalRetryMax  = 5 * time.Minute

	defaultProbePort int32 = 8000
	probePath              = "/health"

	conditionQualityVerified = "QualityVerified"
	reasonLatencyOnly        = "LatencyOnly"
)

// EvalProber runs one gate probe against a serving pod's URL. A nil error
// means the probe passed within ctx's deadline.
type EvalProber interface {
	Probe(ctx context.Context, target PodTarget) error
}

// HTTPEvalProber is the default latency-only probe: a GET that must
// return 2xx before the gate deadline. It does not verify output quality;
// callers must record that ("quality unverified") rather than imply it.
type HTTPEvalProber struct {
	// Client is used for plaintext (http) targets; nil uses a default.
	Client *http.Client
	// TLS holds the client credentials for sidecar-protected (https) pods.
	TLS *PodClientTLS
}

// Probe implements EvalProber. Redirects are not followed: the target is a
// pod IP taken from the apiserver and must not be steerable elsewhere. An
// https target is called with the controller's client certificate and the
// pod's certificate is verified against the pod CA.
func (p *HTTPEvalProber) Probe(ctx context.Context, target PodTarget) error {
	client, err := clientFor(p.Client, p.TLS, target)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.URL, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("probe %s returned status %d", target.URL, resp.StatusCode)
	}
	return nil
}

var evalGateResults = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: metricsNamespace,
	Subsystem: metricsSubsystem,
	Name:      "eval_gate_results_total",
	Help:      "Eval gate outcomes (pass, fail, paused), by tenancy class.",
}, []string{"result", "tenancy_class"})

func init() {
	ctrlmetrics.Registry.MustRegister(evalGateResults)
}

const readinessTimeoutSeconds = 5

// readinessProbe is declared on every serving-capable pod at creation (spec
// probes are immutable afterwards). Without it a pause pod reports Ready
// immediately, and the eval gate would probe it in the window right after a
// hijack's image swap while the container is still restarting. With it, a
// pod is Ready only once the container actually answers on the probe path;
// the kubelet resets readiness when a container restarts. The answer may take
// readinessTimeoutSeconds: SGLang generates a token for each health request and
// needs just over a second, the kubelet's default limit.
func readinessProbe(port int32) *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler:     corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: probePath, Port: intstr.FromInt32(port)}},
		TimeoutSeconds:   readinessTimeoutSeconds,
		PeriodSeconds:    2,
		FailureThreshold: 1,
	}
}

func podReady(pod *corev1.Pod) bool {
	if pod.Status.PodIP == "" {
		return false
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// countEvalFailure records one more consecutive eval-gate failure and when it
// happened, which times the next attempt (evalRetryWait).
func countEvalFailure(md *amphorav1beta1.ModelDeployment) {
	md.Status.EvalFailures++
	now := metav1.Now()
	md.Status.LastEvalFailureTime = &now
}

// evalRetryBackoff is the wait after the failures-th consecutive eval-gate
// failure: evalRetryBase, doubled for each further failure, up to evalRetryMax.
func evalRetryBackoff(failures int32) time.Duration {
	wait := evalRetryBase
	for i := int32(1); i < failures && wait < evalRetryMax; i++ {
		wait *= 2
	}
	return min(wait, evalRetryMax)
}

// evalRetryWait is how long the next attempt after md's last eval-gate failure
// must still wait (0 if it may start now, or if the failures reached the
// threshold, where promotion pauses at once until approved). A status update
// after a failure triggers a reconcile at once, so a requeue delay alone does
// not space the attempts.
func evalRetryWait(md *amphorav1beta1.ModelDeployment) time.Duration {
	last := md.Status.LastEvalFailureTime
	if md.Status.EvalFailures <= 0 || md.Status.EvalFailures >= evalFailureThreshold || last == nil {
		return 0
	}
	return max(evalRetryBackoff(md.Status.EvalFailures)-time.Since(last.Time), 0)
}
