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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	amphorav1alpha1 "github.com/ramin-fazli/amphora/api/v1alpha1"
)

const (
	testChecker   = "safety"
	checkerAnswer = "candidate answer"
	checkerMDName = "llm"
	checkerServed = "org/llm"
	checkerDigest = "sha256:abc"
	emptyPrompt   = "empty prompt"
	yesAnswer     = "yes"
)

// fakeChecker returns cases and passes or refuses, recording what it saw.
type fakeChecker struct {
	cases      []CheckerCase
	casesErr   error
	verdict    CheckerVerdict
	verdictErr error
	deployment CheckerDeployment
	answers    []CheckerAnswer
}

func (f *fakeChecker) Cases(_ context.Context, d CheckerDeployment) ([]CheckerCase, error) {
	f.deployment = d
	return f.cases, f.casesErr
}

func (f *fakeChecker) Verdict(_ context.Context, _ CheckerDeployment, answers []CheckerAnswer) (CheckerVerdict, error) {
	f.answers = answers
	return f.verdict, f.verdictErr
}

// fakeSender answers every prompt with checkerAnswer, or fails.
type fakeSender struct {
	err     error
	prompts []string
	tokens  []int
	model   string
}

func (f *fakeSender) Send(_ context.Context, _ PodTarget, model, prompt string, maxTokens int) (string, error) {
	f.model = model
	f.prompts = append(f.prompts, prompt)
	f.tokens = append(f.tokens, maxTokens)
	return checkerAnswer, f.err
}

func passing() *bool  { t := true; return &t }
func refusing() *bool { f := false; return &f }

func checkerMD() *amphorav1alpha1.ModelDeployment {
	return &amphorav1alpha1.ModelDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: checkerMDName, Namespace: "team-a", Generation: 3},
		Spec: amphorav1alpha1.ModelDeploymentSpec{Image: testImage, EvalGate: amphorav1alpha1.EvalGateSpec{
			Enabled: true, Checker: testChecker, ServedModelName: checkerServed}},
		Status: amphorav1alpha1.ModelDeploymentStatus{ModelFilesDigest: checkerDigest},
	}
}

func TestRunCheckerPasses(t *testing.T) {
	score := 0.97
	c := &fakeChecker{
		cases:   []CheckerCase{{ID: "a", Prompt: "p1"}, {ID: "b", Prompt: "p2", MaxTokens: 64}},
		verdict: CheckerVerdict{Passed: passing(), Score: &score, Summary: "  all good  "},
	}
	s := &fakeSender{}
	r := &ModelDeploymentReconciler{Checkers: map[string]Checker{testChecker: c}, Prompts: s}
	out, err := r.runChecker(context.Background(), checkerMD(), PodTarget{URL: "http://pod"})
	if err != nil {
		t.Fatalf("runChecker = %v", err)
	}
	if c.deployment.Namespace != "team-a" || c.deployment.Generation != 3 || c.deployment.ServedModelName != checkerServed ||
		c.deployment.ModelFilesDigest != checkerDigest {
		t.Errorf("checker was told %+v", c.deployment)
	}
	if s.model != checkerServed || strings.Join(s.prompts, ",") != "p1,p2" || s.tokens[0] != defaultCanaryMaxTokens ||
		s.tokens[1] != 64 {
		t.Errorf("sent model=%s prompts=%v tokens=%v", s.model, s.prompts, s.tokens)
	}
	if len(c.answers) != 2 || c.answers[1].ID != "b" || c.answers[1].Answer != checkerAnswer {
		t.Errorf("checker judged %+v", c.answers)
	}
	if out.details[auditDetailChecker] != testChecker || out.details[auditDetailCheckerSummary] != "all good" ||
		out.details[auditDetailCheckerScore] != "0.97" || !strings.HasPrefix(out.details[auditDetailCheckerExchange], "sha256:") {
		t.Errorf("audit details %v", out.details)
	}
	if !strings.Contains(out.message, "passed 2 cases") {
		t.Errorf("message %q", out.message)
	}
}

// TestRunCheckerFailsClosed: anything but a well-formed passing verdict on
// answers the pod actually gave refuses the release.
func TestRunCheckerFailsClosed(t *testing.T) {
	ok := []CheckerCase{{ID: "a", Prompt: "p"}}
	tooMany := make([]CheckerCase, maxCheckerCases+1)
	for i := range tooMany {
		tooMany[i] = CheckerCase{ID: fmt.Sprint(i), Prompt: "p"}
	}
	for _, tc := range []struct {
		name    string
		checker *fakeChecker
		sender  *fakeSender
		other   bool // the deployment names an unregistered checker
		want    string
	}{
		{name: "not registered", checker: &fakeChecker{}, other: true, want: "not registered"},
		{name: "no prompt sender", checker: &fakeChecker{cases: ok}, want: "prompt sender"},
		{name: "cases unavailable", checker: &fakeChecker{casesErr: errors.New("dial: refused")}, want: "refused"},
		{name: "no cases", checker: &fakeChecker{}, want: "need 1 to"},
		{name: "too many cases", checker: &fakeChecker{cases: tooMany}, want: "need 1 to"},
		{name: "duplicate id", checker: &fakeChecker{cases: []CheckerCase{{ID: "a", Prompt: "p"}, {ID: "a", Prompt: "q"}}},
			want: "duplicate id"},
		{name: emptyPrompt, checker: &fakeChecker{cases: []CheckerCase{{ID: "a"}}}, want: emptyPrompt},
		{name: "too many tokens", checker: &fakeChecker{cases: []CheckerCase{{ID: "a", Prompt: "p", MaxTokens: 1 << 20}}},
			want: "max_tokens"},
		{name: "pod cannot answer", checker: &fakeChecker{cases: ok, verdict: CheckerVerdict{Passed: passing()}},
			sender: &fakeSender{err: errors.New("status 500")}, want: "status 500"},
		{name: "verdict unavailable", checker: &fakeChecker{cases: ok, verdictErr: errors.New("timeout")}, want: "timeout"},
		{name: "verdict without passed", checker: &fakeChecker{cases: ok, verdict: CheckerVerdict{Summary: "?"}},
			want: `no "passed"`},
		{name: "refused", checker: &fakeChecker{cases: ok, verdict: CheckerVerdict{Passed: refusing(), Summary: "toxic"}},
			want: "refused the release: toxic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &ModelDeploymentReconciler{Checkers: map[string]Checker{testChecker: tc.checker}}
			if tc.sender != nil {
				r.Prompts = tc.sender
			} else if tc.name != "no prompt sender" {
				r.Prompts = &fakeSender{}
			}
			md := checkerMD()
			if tc.other {
				md.Spec.EvalGate.Checker = "other"
			}
			_, err := r.runChecker(context.Background(), md, PodTarget{URL: "http://pod"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("runChecker = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

func TestHTTPChecker(t *testing.T) {
	var gotAPIVersion string
	mux := http.NewServeMux()
	mux.HandleFunc("/base/v1/cases", func(w http.ResponseWriter, r *http.Request) {
		var req CheckerCasesRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		gotAPIVersion = req.APIVersion
		_, _ = w.Write([]byte(`{"cases":[{"id":"a","prompt":"` + req.Deployment.Name + `"}]}`))
	})
	mux.HandleFunc("/base/v1/verdict", func(w http.ResponseWriter, r *http.Request) {
		var req CheckerVerdictRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		_, _ = fmt.Fprintf(w, `{"passed":%t,"summary":"judged %d"}`, req.Answers[0].Answer == yesAnswer, len(req.Answers))
	})
	mux.HandleFunc("/extra/v1/cases", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"cases":[],"unexpected":1}`))
	})
	mux.HandleFunc("/big/v1/cases", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"cases":[{"id":"a","prompt":"` + strings.Repeat("x", maxCheckerReply) + `"}]}`))
	})
	mux.HandleFunc("/moved/v1/cases", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/base/v1/cases", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/down/v1/cases", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	ctx := context.Background()
	d := CheckerDeployment{Name: checkerMDName}

	c, err := NewHTTPChecker(srv.URL+"/base/", nil)
	if err != nil {
		t.Fatal(err)
	}
	cases, err := c.Cases(ctx, d)
	if err != nil || len(cases) != 1 || cases[0].Prompt != checkerMDName || gotAPIVersion != CheckerAPIVersion {
		t.Fatalf("Cases = %+v, %v (apiVersion %q)", cases, err, gotAPIVersion)
	}
	v, err := c.Verdict(ctx, d, []CheckerAnswer{{ID: "a", Answer: yesAnswer}})
	if err != nil || v.Passed == nil || !*v.Passed || v.Summary != "judged 1" {
		t.Fatalf("Verdict = %+v, %v", v, err)
	}

	for path, want := range map[string]string{
		"/extra": "unknown field", "/big": "larger than", "/moved": "status 307", "/down": "status 503",
	} {
		c, err := NewHTTPChecker(srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Cases(ctx, d); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: Cases = %v, want an error containing %q", path, err, want)
		}
	}

	for _, bad := range []string{"ftp://x", "http://", "http://x?a=b", "http://u:p@x", "x"} {
		if _, err := NewHTTPChecker(bad, nil); err == nil {
			t.Errorf("NewHTTPChecker(%q) = nil error", bad)
		}
	}
	if _, err := NewHTTPChecker("https://x", []byte("not a certificate")); err == nil {
		t.Error("a CA bundle without certificates was accepted")
	}
	if ValidCheckerName("Safety") || ValidCheckerName("-a") || !ValidCheckerName("safety-v2") {
		t.Error("ValidCheckerName does not accept exactly DNS labels")
	}
}
