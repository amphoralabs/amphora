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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	amphorav1alpha1 "github.com/ramin-fazli/amphora/api/v1alpha1"
)

const (
	// canaryConfigKey is the ConfigMap data key holding the canary set: a JSON
	// array of Canary objects.
	canaryConfigKey = "canaries.json"
	// maxCanaries bounds gate duration and config size.
	maxCanaries = 20
	// defaultCanaryMaxTokens caps generation when a canary sets no max_tokens.
	defaultCanaryMaxTokens = 16
	// maxCanaryResponseBytes bounds how much of a pod's reply is read: the
	// pod is untrusted until it passes the gate.
	maxCanaryResponseBytes = 1 << 20
	canaryPath             = "/v1/completions"

	reasonCanaryPassed = "CanaryPassed"
	reasonCanaryFailed = "CanaryFailed"
)

// Canary is one prompt with the answer a healthy model must give. Match
// selects how the answer is compared (matchExact by default, see
// evalgate_match.go).
type Canary struct {
	Prompt   string `json:"prompt"`
	Expected string `json:"expected,omitempty"`
	// AnyOf lists further accepted answers (exact, normalized, contains).
	AnyOf []string `json:"any_of,omitempty"`
	// ExpectedJSON is the value a json-matched answer must contain.
	ExpectedJSON json.RawMessage `json:"expected_json,omitempty"`
	Match        string          `json:"match,omitempty"`
	// Tolerance is the largest accepted difference for number matching and
	// for numbers inside json matching.
	Tolerance float64 `json:"tolerance,omitempty"`
	MaxTokens int     `json:"max_tokens,omitempty"`

	re     *regexp.Regexp
	number float64
	json   any
}

// CanarySet is a deployment's canaries and how many must pass.
type CanarySet struct {
	Canaries []Canary
	// MinPassing is how many canaries must pass; all of them by default.
	MinPassing int
}

// CanaryRunner sends canaries to a serving pod and checks the answers. A
// nil error means at least MinPassing canaries passed within ctx's
// deadline; passed is how many did.
type CanaryRunner interface {
	Run(ctx context.Context, base PodTarget, model string, set CanarySet) (passed int, err error)
}

// canaryFile is the object form of canaries.json; a plain array is also
// accepted and means every canary must pass.
type canaryFile struct {
	MinPassing *int     `json:"min_passing"`
	Canaries   []Canary `json:"canaries"`
}

// parseCanaries validates a canary ConfigMap: present key, valid JSON, 1 to
// maxCanaries valid canaries, and min_passing (if set) between 1 and their
// number.
func parseCanaries(cm *corev1.ConfigMap) (CanarySet, error) {
	where := fmt.Sprintf("ConfigMap %s/%s", cm.Namespace, cm.Name)
	raw, ok := cm.Data[canaryConfigKey]
	if !ok {
		return CanarySet{}, fmt.Errorf("%s has no %q key", where, canaryConfigKey)
	}
	var file canaryFile
	trimmed := strings.TrimSpace(raw)
	var err error
	if strings.HasPrefix(trimmed, "{") {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.DisallowUnknownFields()
		err = dec.Decode(&file)
	} else {
		err = json.Unmarshal([]byte(trimmed), &file.Canaries)
	}
	if err != nil {
		return CanarySet{}, fmt.Errorf("%s: invalid %s: %w", where, canaryConfigKey, err)
	}
	n := len(file.Canaries)
	if n == 0 || n > maxCanaries {
		return CanarySet{}, fmt.Errorf("%s: need 1 to %d canaries, got %d", where, maxCanaries, n)
	}
	for i := range file.Canaries {
		if err := file.Canaries[i].prepare(); err != nil {
			return CanarySet{}, fmt.Errorf("%s: canary %d: %w", where, i, err)
		}
	}
	set := CanarySet{Canaries: file.Canaries, MinPassing: n}
	if file.MinPassing != nil {
		if *file.MinPassing < 1 || *file.MinPassing > n {
			return CanarySet{}, fmt.Errorf("%s: min_passing must be between 1 and %d", where, n)
		}
		set.MinPassing = *file.MinPassing
	}
	return set, nil
}

// loadCanaries reads md's canary ConfigMap, in md's own namespace, through the
// uncached reader so the controller needs only `get` on configmaps rather than
// a cluster-wide ConfigMap informer.
func (r *ModelDeploymentReconciler) loadCanaries(ctx context.Context, md *amphorav1alpha1.ModelDeployment) (CanarySet, error) {
	if r.APIReader == nil {
		return CanarySet{}, errors.New("no APIReader configured to read the canary ConfigMap")
	}
	var cm corev1.ConfigMap
	key := client.ObjectKey{Namespace: md.Namespace, Name: md.Spec.EvalGate.CanaryConfigMapRef}
	if err := r.APIReader.Get(ctx, key, &cm); err != nil {
		return CanarySet{}, fmt.Errorf("reading canary ConfigMap: %w", err)
	}
	return parseCanaries(&cm)
}

// HTTPCanaryRunner implements CanaryRunner against an OpenAI-style
// /v1/completions endpoint (what vLLM serves) with temperature 0.
type HTTPCanaryRunner struct {
	// Client is used for plaintext (http) targets; nil uses a default.
	Client *http.Client
	// TLS holds the client credentials for sidecar-protected (https) pods.
	TLS *PodClientTLS
}

// PromptSender sends one prompt to a serving pod and returns its answer.
type PromptSender interface {
	Send(ctx context.Context, base PodTarget, model, prompt string, maxTokens int) (string, error)
}

// Send implements PromptSender with the same rules as Run.
func (h *HTTPCanaryRunner) Send(ctx context.Context, base PodTarget, model, prompt string, maxTokens int) (string,
	error) {
	client, err := clientFor(h.Client, h.TLS, base)
	if err != nil {
		return "", err
	}
	return askCompletion(ctx, client, base, model, prompt, maxTokens)
}

func askCompletion(ctx context.Context, client *http.Client, base PodTarget, model, prompt string,
	maxTokens int) (string, error) {
	body, err := json.Marshal(map[string]any{"model": model, "prompt": prompt, "max_tokens": maxTokens, "temperature": 0})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base.URL+canaryPath, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	return doCanary(client, req)
}

// Run implements CanaryRunner. Redirects are not followed and replies are
// size-limited: the pod is untrusted until it passes. A canary that cannot
// be asked (error status, bad reply, deadline) fails the whole run; only
// wrong answers count against MinPassing. The run stops once MinPassing can
// no longer be reached.
func (h *HTTPCanaryRunner) Run(ctx context.Context, base PodTarget, model string, set CanarySet) (int, error) {
	client, err := clientFor(h.Client, h.TLS, base)
	if err != nil {
		return 0, err
	}
	canaries := set.Canaries
	if set.MinPassing < 1 || set.MinPassing > len(canaries) {
		return 0, fmt.Errorf("min passing %d out of range for %d canaries", set.MinPassing, len(canaries))
	}
	passed := 0
	var wrong []string
	for i := range canaries {
		c := &canaries[i]
		maxTokens := c.MaxTokens
		if maxTokens == 0 {
			maxTokens = defaultCanaryMaxTokens
		}
		got, err := askCompletion(ctx, client, base, model, c.Prompt, maxTokens)
		if err != nil {
			return passed, fmt.Errorf("canary %d: %w", i, err)
		}
		if c.matches(got) {
			passed++
			continue
		}
		wrong = append(wrong, fmt.Sprintf("canary %d (%s): got %q, want %q", i, c.Match,
			truncate(strings.TrimSpace(got), 80), truncate(c.describeExpected(), 80)))
		if len(wrong) > len(canaries)-set.MinPassing {
			break // MinPassing can no longer be reached
		}
	}
	if passed < set.MinPassing {
		if len(wrong) > 3 {
			wrong = append(wrong[:3], fmt.Sprintf("and %d more", len(wrong)-3))
		}
		return passed, fmt.Errorf("%d of %d canaries passed, %d required: %s", passed, len(canaries), set.MinPassing,
			strings.Join(wrong, "; "))
	}
	return passed, nil
}

func doCanary(client *http.Client, req *http.Request) (string, error) {
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", fmt.Errorf("status %d", resp.StatusCode)
	}
	var parsed struct {
		Choices []struct {
			Text string `json:"text"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxCanaryResponseBytes)).Decode(&parsed); err != nil {
		return "", fmt.Errorf("decoding reply: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return "", errors.New("reply has no choices")
	}
	return parsed.Choices[0].Text, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
