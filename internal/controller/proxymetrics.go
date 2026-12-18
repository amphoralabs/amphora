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
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"

	"github.com/prometheus/common/expfmt"
	prommodel "github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The Proxy counts every forwarded request under these names; a rollout
// reads them back (TrafficReader) to judge the new version.
const (
	// ProxyResponsesMetric counts forwarded requests by model, version and
	// outcome.
	ProxyResponsesMetric = "amphora_proxy_upstream_responses_total"
	ProxyLabelModel      = "model"
	ProxyLabelVersion    = "version"
	ProxyLabelOutcome    = "outcome"
	// ProxyVersionCurrent is the version at status.endpoint;
	// ProxyVersionNext the one being rolled out (status.rollout.endpoint).
	ProxyVersionCurrent = "current"
	ProxyVersionNext    = "next"
	ProxyOutcomeOK      = "ok"
	ProxyOutcomeError   = "error"
)

// TrafficCounts are forwarded requests and those that failed.
type TrafficCounts struct {
	Requests int64
	Errors   int64
}

// TrafficReader reads the counts for the version of model being rolled out
// (pod), keyed by where they were counted. An error means the counts are
// incomplete: a rollout is then never advanced on them.
type TrafficReader interface {
	ReadNext(ctx context.Context, model, pod string) (map[string]TrafficCounts, error)
}

// ProxyMetricsReader reads the counts from the /metrics of every Ready
// proxy pod (selected by Namespace and Selector) on Port, plain HTTP (the
// proxy's -metrics-addr).
type ProxyMetricsReader struct {
	Client    client.Reader
	Namespace string
	Selector  labels.Selector
	Port      int
	HTTP      *http.Client
}

// maxMetricsBytes bounds one replica's /metrics answer.
const maxMetricsBytes = 8 << 20

// ReadNext implements TrafficReader, from every Ready proxy replica, keyed by
// replica. The proxy counts by version, so pod is not needed.
func (p *ProxyMetricsReader) ReadNext(ctx context.Context, model, _ string) (map[string]TrafficCounts, error) {
	var pods corev1.PodList
	if err := p.Client.List(ctx, &pods, client.InNamespace(p.Namespace),
		client.MatchingLabelsSelector{Selector: p.Selector}); err != nil {
		return nil, fmt.Errorf("listing proxy pods: %w", err)
	}
	out := map[string]TrafficCounts{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		// Only a Ready replica receives traffic from the proxy Service.
		if !pod.DeletionTimestamp.IsZero() || pod.Status.PodIP == "" || !podReady(pod) {
			continue
		}
		c, err := p.readPod(ctx, pod.Status.PodIP, model)
		if err != nil {
			return nil, fmt.Errorf("proxy pod %s: %w", pod.Name, err)
		}
		out[string(pod.UID)] = c
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no Ready proxy pod in %s matches %q", p.Namespace, p.Selector)
	}
	return out, nil
}

func (p *ProxyMetricsReader) readPod(ctx context.Context, ip, model string) (TrafficCounts, error) {
	u := url.URL{Scheme: "http", Host: net.JoinHostPort(ip, strconv.Itoa(p.Port)), Path: "/metrics"}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return TrafficCounts{}, err
	}
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return TrafficCounts{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return TrafficCounts{}, fmt.Errorf("/metrics answered %s", resp.Status)
	}
	return parseNextCounts(io.LimitReader(resp.Body, maxMetricsBytes), model)
}

// parseNextCounts sums ProxyResponsesMetric for model's next version from
// a Prometheus text exposition.
func parseNextCounts(r io.Reader, model string) (TrafficCounts, error) {
	parser := expfmt.NewTextParser(prommodel.UTF8Validation)
	families, err := parser.TextToMetricFamilies(r)
	if err != nil {
		return TrafficCounts{}, fmt.Errorf("parsing /metrics: %w", err)
	}
	var c TrafficCounts
	fam, ok := families[ProxyResponsesMetric]
	if !ok {
		return c, nil // nothing forwarded yet
	}
	for _, m := range fam.GetMetric() {
		var mdl, version, result string
		for _, l := range m.GetLabel() {
			switch l.GetName() {
			case ProxyLabelModel:
				mdl = l.GetValue()
			case ProxyLabelVersion:
				version = l.GetValue()
			case ProxyLabelOutcome:
				result = l.GetValue()
			}
		}
		if mdl != model || version != ProxyVersionNext {
			continue
		}
		n := int64(m.GetCounter().GetValue())
		c.Requests += n
		if result == ProxyOutcomeError {
			c.Errors += n
		}
	}
	return c, nil
}

// trafficTally turns per-replica counters into totals since a rollout
// began. Counters restart from zero when a replica restarts and a replica
// can stop being read (deleted, not Ready); what each replica counted is
// kept, so the totals never go down.
type trafficTally struct {
	replicas map[string]*replicaTally
}

type replicaTally struct {
	base TrafficCounts // the counter when it was first seen (or restarted)
	last TrafficCounts // the counter when last read
	prev TrafficCounts // counted before a restart
}

// newTrafficTally starts counting from now: what the replicas have
// already counted is the baseline.
func newTrafficTally(now map[string]TrafficCounts) *trafficTally {
	t := &trafficTally{replicas: map[string]*replicaTally{}}
	for id, c := range now {
		t.replicas[id] = &replicaTally{base: c, last: c}
	}
	return t
}

// update records a new reading and returns the totals since the start. A
// replica first seen now counted everything after the start (it was not
// serving before).
func (t *trafficTally) update(now map[string]TrafficCounts) TrafficCounts {
	for id, c := range now {
		r, ok := t.replicas[id]
		if !ok {
			t.replicas[id] = &replicaTally{last: c}
			continue
		}
		if c.Requests < r.last.Requests || c.Errors < r.last.Errors {
			r.prev = r.prev.add(r.last.sub(r.base))
			r.base = TrafficCounts{}
		}
		r.last = c
	}
	var total TrafficCounts
	for _, r := range t.replicas {
		total = total.add(r.prev).add(r.last.sub(r.base))
	}
	return total
}

func (c TrafficCounts) add(o TrafficCounts) TrafficCounts {
	return TrafficCounts{Requests: c.Requests + o.Requests, Errors: c.Errors + o.Errors}
}

func (c TrafficCounts) sub(o TrafficCounts) TrafficCounts {
	return TrafficCounts{Requests: c.Requests - o.Requests, Errors: c.Errors - o.Errors}
}
