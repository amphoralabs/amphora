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
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ramin-fazli/amphora/internal/podtls"
)

// SidecarTrafficReader reads a rollout's counts from the TLS sidecar of the
// version being rolled out, which sees every request that reaches it, from
// the proxy or from an inference gateway. It is used when gateways may call
// model pods, because the proxy then does not see all of their traffic.
type SidecarTrafficReader struct {
	Client client.Reader
	TLS    *PodClientTLS
	// Port is the sidecar's port; 0 means PodTLSPort.
	Port int
}

// maxCountsBytes bounds the sidecar's answer.
const maxCountsBytes = 4 << 10

// ReadNext implements TrafficReader for pod, the version being rolled out.
// The counts are keyed by the pod's UID; a sidecar restart starts its
// counters over, which trafficTally handles.
func (s *SidecarTrafficReader) ReadNext(ctx context.Context, model, pod string) (map[string]TrafficCounts, error) {
	ns, _, ok := strings.Cut(model, "/")
	if !ok || pod == "" {
		return nil, fmt.Errorf("no new version of %q to read counts from", model)
	}
	return s.readPod(ctx, ns, pod)
}

func (s *SidecarTrafficReader) readPod(ctx context.Context, ns, podName string) (map[string]TrafficCounts, error) {
	var pod corev1.Pod
	if err := s.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: podName}, &pod); err != nil {
		return nil, fmt.Errorf("new version's pod %s: %w", podName, err)
	}
	if !pod.DeletionTimestamp.IsZero() || pod.Status.PodIP == "" || !podReady(&pod) {
		return nil, fmt.Errorf("new version's pod %s is not ready", podName)
	}
	port := s.Port
	if port == 0 {
		port = int(PodTLSPort)
	}
	u := url.URL{Scheme: "https", Host: net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(port)), Path: podtls.CountsPath}
	hc, err := s.TLS.httpClient(PodTLSServerName(ns))
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("reading counts from pod %s: %w", podName, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("pod %s's sidecar answered %s for its counts", podName, resp.Status)
	}
	var c podtls.Counts
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxCountsBytes)).Decode(&c); err != nil {
		return nil, fmt.Errorf("pod %s's counts: %w", podName, err)
	}
	if c.Requests < 0 || c.Errors < 0 || c.Errors > c.Requests {
		return nil, fmt.Errorf("pod %s's counts are inconsistent: %+v", podName, c)
	}
	return map[string]TrafficCounts{string(pod.UID): {Requests: c.Requests, Errors: c.Errors}}, nil
}
