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
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	metricsModel = "tenant-a/m"
	proxyNS      = "amphora-system"
)

func exposition(model string, nextOK, nextErr, currentErr int) string {
	return fmt.Sprintf(`# TYPE %[1]s counter
%[1]s{model=%[2]q,outcome="ok",version="next"} %[3]d
%[1]s{model=%[2]q,outcome="error",version="next"} %[4]d
%[1]s{model=%[2]q,outcome="error",version="current"} %[5]d
%[1]s{model="tenant-b/m",outcome="error",version="next"} 99
`, ProxyResponsesMetric, model, nextOK, nextErr, currentErr)
}

func TestParseNextCounts(t *testing.T) {
	c, err := parseNextCounts(strings.NewReader(exposition(metricsModel, 8, 2, 50)), metricsModel)
	if err != nil || c != (TrafficCounts{Requests: 10, Errors: 2}) {
		t.Fatalf("counts %+v err %v, want 10 requests 2 errors", c, err)
	}
	c, err = parseNextCounts(strings.NewReader("# nothing forwarded yet\n"), metricsModel)
	if err != nil || c != (TrafficCounts{}) {
		t.Errorf("empty exposition: %+v %v", c, err)
	}
	if _, err := parseNextCounts(strings.NewReader("not {metrics"), metricsModel); err == nil {
		t.Error("garbage parsed")
	}
}

func TestTrafficTally(t *testing.T) {
	tally := newTrafficTally(map[string]TrafficCounts{"a": {Requests: 100, Errors: 50}})
	if got := tally.update(map[string]TrafficCounts{"a": {Requests: 110, Errors: 51}}); got !=
		(TrafficCounts{Requests: 10, Errors: 1}) {
		t.Fatalf("since start: %+v", got)
	}
	// Replica a restarts (counters from zero); b appears after the start.
	got := tally.update(map[string]TrafficCounts{"a": {Requests: 5}, "b": {Requests: 3, Errors: 3}})
	if got != (TrafficCounts{Requests: 18, Errors: 4}) {
		t.Fatalf("after restart: %+v", got)
	}
	// b stops being read: what it counted is kept.
	if got := tally.update(map[string]TrafficCounts{"a": {Requests: 6}}); got !=
		(TrafficCounts{Requests: 19, Errors: 4}) {
		t.Fatalf("after b left: %+v", got)
	}
}

func TestProxyMetricsReader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, exposition(metricsModel, 4, 1, 0))
	}))
	defer srv.Close()
	host, portStr, _ := net.SplitHostPort(srv.Listener.Addr().String())
	port, _ := strconv.Atoi(portStr)

	pod := func(name string, ready bool) *corev1.Pod {
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: proxyNS, UID: types.UID(name),
				Labels: map[string]string{"app": "proxy"}},
			Status: corev1.PodStatus{PodIP: host,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}},
		}
	}
	reader := func(objs ...*corev1.Pod) *ProxyMetricsReader {
		scheme := runtime.NewScheme()
		_ = corev1.AddToScheme(scheme)
		b := fake.NewClientBuilder().WithScheme(scheme)
		for _, o := range objs {
			b = b.WithObjects(o)
		}
		return &ProxyMetricsReader{Client: b.Build(), Namespace: proxyNS,
			Selector: labels.SelectorFromSet(labels.Set{"app": "proxy"}), Port: port, HTTP: srv.Client()}
	}
	ctx := context.Background()

	got, err := reader(pod("p1", true), pod("p2", true), pod("starting", false)).ReadNext(ctx, metricsModel, "")
	if err != nil || len(got) != 2 || got["p1"] != (TrafficCounts{Requests: 5, Errors: 1}) {
		t.Fatalf("read %+v err %v, want both Ready replicas", got, err)
	}
	// Fail closed: no replica to read means nothing was measured.
	if _, err := reader(pod("starting", false)).ReadNext(ctx, metricsModel, ""); err == nil {
		t.Error("no Ready proxy pod read as zero traffic")
	}
	// Fail closed: one unreadable replica makes the whole reading incomplete.
	broken := pod("broken", true)
	broken.Status.PodIP = "127.0.0.2"
	if _, err := reader(pod("p1", true), broken).ReadNext(ctx, metricsModel, ""); err == nil {
		t.Error("an unreadable replica was skipped")
	}
}
