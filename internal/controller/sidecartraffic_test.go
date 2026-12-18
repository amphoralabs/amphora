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
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/ramin-fazli/amphora/internal/podtls"
	"github.com/ramin-fazli/amphora/internal/testpki"
)

func TestSidecarTrafficReader(t *testing.T) {
	ca := testpki.New(t, "pod-ca")
	answer := `{"requests":12,"errors":2}`
	srv := tlsModelServer(t, ca, PodTLSServerName(tlsNS), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != podtls.CountsPath {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, answer)
	}))
	host, portStr, _ := net.SplitHostPort(srv.Listener.Addr().String())
	port, _ := strconv.Atoi(portStr)
	cc, ck := ca.Issue(t, podTLSControllerClient, x509.ExtKeyUsageClientAuth)
	f := ca.WriteFiles(t, cc, ck)
	creds := &PodClientTLS{CertFile: f.Cert, KeyFile: f.Key, CAFile: f.CA}

	pod := func(name string, ready bool) *corev1.Pod {
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: tlsNS, UID: types.UID("uid-" + name)},
			Status: corev1.PodStatus{PodIP: host,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}},
		}
	}
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	// Another tenant's pod at an address that serves this tenant's certificate.
	other := pod("next", true)
	other.Namespace = tlsOther
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod("next", true), pod("starting", false), other).Build()
	reader := &SidecarTrafficReader{Client: c, TLS: creds, Port: port}
	ctx := context.Background()
	model := tlsNS + "/m"

	got, err := reader.ReadNext(ctx, model, "next")
	if err != nil || len(got) != 1 || got["uid-next"] != (TrafficCounts{Requests: 12, Errors: 2}) {
		t.Fatalf("read %+v err %v, want the new version's counts", got, err)
	}
	// Fail closed: anything that is not a reading of the new version is an error.
	for name, check := range map[string]func() error{
		"pod not ready": func() error { _, err := reader.ReadNext(ctx, model, "starting"); return err },
		"pod gone":      func() error { _, err := reader.ReadNext(ctx, model, "gone"); return err },
		"no pod named":  func() error { _, err := reader.ReadNext(ctx, model, ""); return err },
		"no credentials": func() error {
			_, err := (&SidecarTrafficReader{Client: c, Port: port}).ReadNext(ctx, model, "next")
			return err
		},
		"another tenant's certificate name": func() error {
			_, err := reader.ReadNext(ctx, tlsOther+"/m", "next")
			return err
		},
		"inconsistent counts": func() error {
			answer = `{"requests":1,"errors":2}`
			defer func() { answer = `{"requests":12,"errors":2}` }()
			_, err := reader.ReadNext(ctx, model, "next")
			return err
		},
	} {
		if check() == nil {
			t.Errorf("%s: read as counts", name)
		}
	}
}
