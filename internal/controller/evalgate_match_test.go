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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	parisPrompt  = "capital of France?"
	parisAnswer  = "Paris"
	answerHeader = `{"choices":[{"text":`
)

func TestCanaryMatchers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		canary string
		pass   []string
		fail   []string
	}{
		{"exact (default)", `{"expected":"Paris"}`,
			[]string{"Paris", "  Paris\n"}, []string{"paris", "Paris.", "Paris, France"}},
		{"exact with alternatives", `{"expected":"4","any_of":["four"]}`,
			[]string{"4", "four"}, []string{"Four", "44"}},
		{"normalized", `{"match":"normalized","expected":"Paris"}`,
			[]string{"paris", "PARIS.", `"Paris"`, " paris !"}, []string{"Paris, France", "Pari"}},
		{"normalized collapses whitespace", `{"match":"normalized","expected":"New  York"}`,
			[]string{"new york", "New\nYork."}, []string{"NewYork"}},
		{"contains", `{"match":"contains","expected":"paris","any_of":["île-de-france"]}`,
			[]string{"The capital is Paris.", "ÎLE-DE-FRANCE region"}, []string{"Lyon"}},
		{"regex is anchored", `{"match":"regex","expected":"[0-9]{4}-[0-9]{2}-[0-9]{2}"}`,
			[]string{"2026-12-06", " 2026-12-06\n"}, []string{"on 2026-12-06", "2026-12-6"}},
		{"number", `{"match":"number","expected":"3.14","tolerance":0.01}`,
			[]string{"3.14", "3.141", "3.15.", "3.13"}, []string{"3.2", "pi", "3.14 approximately", "NaN"}},
		{"number without tolerance", `{"match":"number","expected":"42"}`,
			[]string{"42", "42.0", "42.", "42,", "42!", "42 ;"},
			[]string{"42.01", "forty-two", "42, 43", "4,2", "42,000", ",", "."}},
		{"json subset", `{"match":"json","expected_json":{"city":"Paris","pop":2.1,"tags":["a","b"]},"tolerance":0.1}`,
			[]string{`{"city":"Paris","pop":2.15,"tags":["a","b"],"extra":1}`,
				"```json\n{\"city\":\"Paris\",\"pop\":2.1,\"tags\":[\"a\",\"b\"]}\n```"},
			[]string{`{"city":"paris","pop":2.1,"tags":["a","b"]}`, `{"city":"Paris","pop":2.3,"tags":["a","b"]}`,
				`{"city":"Paris","pop":2.1,"tags":["a"]}`, `{"city":"Paris"}`, `not json`,
				`{"city":"Paris","pop":2.1,"tags":["a","b"]} trailing`}},
		{"json scalar", `{"match":"json","expected_json":true}`, []string{"true"}, []string{`"true"`, "1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c Canary
			if err := json.Unmarshal([]byte(tc.canary), &c); err != nil {
				t.Fatal(err)
			}
			c.Prompt = "p"
			if err := c.prepare(); err != nil {
				t.Fatalf("prepare(%s) = %v", tc.canary, err)
			}
			for _, a := range tc.pass {
				if !c.matches(a) {
					t.Errorf("%q does not match %s, want a match", a, tc.canary)
				}
			}
			for _, a := range tc.fail {
				if c.matches(a) {
					t.Errorf("%q matches %s, want no match", a, tc.canary)
				}
			}
		})
	}
}

// TestParseCanariesRejectsWhatCannotBeChecked: a canary set that could not
// be checked as written is refused (and the gate fails closed).
func TestParseCanariesRejectsWhatCannotBeChecked(t *testing.T) {
	for name, raw := range map[string]string{
		"unknown match":              `[{"prompt":"p","expected":"e","match":"fuzzy"}]`,
		"invalid regex":              `[{"prompt":"p","expected":"(","match":"regex"}]`,
		"number not a number":        `[{"prompt":"p","expected":"ten","match":"number"}]`,
		"negative tolerance":         `[{"prompt":"p","expected":"1","match":"number","tolerance":-1}]`,
		"tolerance on exact":         `[{"prompt":"p","expected":"1","tolerance":1}]`,
		"any_of on regex":            `[{"prompt":"p","expected":"a","any_of":["b"],"match":"regex"}]`,
		"json without expected_json": `[{"prompt":"p","match":"json"}]`,
		"json with expected":         `[{"prompt":"p","expected":"{}","match":"json"}]`,
		"expected_json on exact":     `[{"prompt":"p","expected":"e","expected_json":{}}]`,
		"normalizes to nothing":      `[{"prompt":"p","expected":"...","match":"normalized"}]`,
		"blank alternative":          `[{"prompt":"p","expected":"e","any_of":[" "]}]`,
		"min_passing zero":           `{"min_passing":0,"canaries":[{"prompt":"p","expected":"e"}]}`,
		"min_passing too high":       `{"min_passing":2,"canaries":[{"prompt":"p","expected":"e"}]}`,
		"unknown field":              `{"min_pass":1,"canaries":[{"prompt":"p","expected":"e"}]}`,
		"no canaries":                `{"min_passing":1}`,
	} {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"},
			Data: map[string]string{canaryConfigKey: raw}}
		if _, err := parseCanaries(cm); err == nil {
			t.Errorf("%s: parseCanaries(%s) = nil error, want error", name, raw)
		}
	}
	cm := &corev1.ConfigMap{Data: map[string]string{canaryConfigKey: `{"min_passing":2,"canaries":[
		{"prompt":"a","expected":"x"},{"prompt":"b","expected":"y","match":"normalized"},{"prompt":"c","expected":"z"}]}`}}
	set, err := parseCanaries(cm)
	if err != nil || set.MinPassing != 2 || len(set.Canaries) != 3 || set.Canaries[1].Match != matchNormalized {
		t.Fatalf("parseCanaries = %+v, %v; want 3 canaries, 2 required", set, err)
	}
}

func TestHTTPCanaryRunnerMinPassing(t *testing.T) {
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["prompt"] {
		case parisPrompt:
			_, _ = w.Write([]byte(answerHeader + `"Paris."}]}`))
		case "broken":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			_, _ = w.Write([]byte(answerHeader + `"no idea"}]}`))
		}
	}))
	defer srv.Close()
	r := &HTTPCanaryRunner{}
	target := PodTarget{URL: srv.URL}
	paris := Canary{Prompt: parisPrompt, Expected: parisAnswer, Match: matchNormalized}
	wrong := Canary{Prompt: "q", Expected: "x"}
	set := func(min int, cs ...Canary) CanarySet {
		s := exactSet(cs...)
		s.MinPassing = min
		return s
	}

	passed, err := r.Run(context.Background(), target, "m", set(2, paris, wrong, paris))
	if err != nil || passed != 2 {
		t.Fatalf("2 of 3 required, 2 right: passed=%d err=%v, want a pass", passed, err)
	}

	asked.Store(0)
	passed, err = r.Run(context.Background(), target, "m", set(2, wrong, wrong, paris))
	if err == nil || !strings.Contains(err.Error(), "0 of 3 canaries passed, 2 required") {
		t.Fatalf("2 of 3 required, 2 wrong: passed=%d err=%v, want a refusal", passed, err)
	}
	if asked.Load() != 2 {
		t.Errorf("asked %d canaries, want the run to stop once 2 of 3 could no longer pass", asked.Load())
	}

	_, err = r.Run(context.Background(), target, "m", set(1, Canary{Prompt: "broken", Expected: "x"}, paris))
	if err == nil || !strings.Contains(err.Error(), "status 500") {
		t.Fatalf("a canary that could not be asked: err=%v, want the run to fail closed whatever min_passing allows", err)
	}
}

// SGLang answers /health after just over a second; the kubelet's default limit
// is one second, so its pods never became Ready.
func TestReadinessProbeWaitsForASlowHealthAnswer(t *testing.T) {
	if got := readinessProbe(8000).TimeoutSeconds; got < 2 {
		t.Fatalf("readiness probe limit = %ds, too short for a server that generates a token per health request", got)
	}
}
