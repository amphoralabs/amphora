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
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	amphorav1alpha1 "github.com/ramin-fazli/amphora/api/v1alpha1"
	"github.com/ramin-fazli/amphora/internal/audit"
)

// The checker contract (version CheckerAPIVersion). A checker is an HTTP
// service the operator registers with the manager by name; a deployment
// selects one with spec.evalGate.checker. The controller asks, the checker
// judges: the checker never reaches the candidate pod.
//
//  1. POST <url>/v1/cases with CheckerCasesRequest; the checker answers
//     with CheckerCasesResponse, the prompts to send.
//  2. The controller sends each prompt to the candidate pod
//     (/v1/completions, temperature 0) and collects the answers.
//  3. POST <url>/v1/verdict with CheckerVerdictRequest; the checker
//     answers with CheckerVerdict.
//
// Anything else (an error status, a malformed or oversized reply, a
// deadline, a prompt the pod cannot answer) fails the gate.
const (
	CheckerAPIVersion = "amphora.sh/checker/v1"

	checkerCasesPath   = "/v1/cases"
	checkerVerdictPath = "/v1/verdict"
	maxCheckerCases    = 50
	maxCheckerCaseID   = 128
	maxCheckerTokens   = 4096
	maxCheckerReply    = 1 << 20
	maxCheckerSummary  = 512

	reasonCheckerPassed = "CheckerPassed"
	reasonCheckerFailed = "CheckerFailed"

	auditDetailChecker         = audit.DetailChecker
	auditDetailCheckerSummary  = audit.DetailCheckerSummary
	auditDetailCheckerScore    = "checkerScore"
	auditDetailCheckerExchange = "checkerExchange"
)

var checkerNameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// CheckerDeployment identifies the release being checked.
type CheckerDeployment struct {
	Namespace        string `json:"namespace"`
	Name             string `json:"name"`
	Generation       int64  `json:"generation"`
	Image            string `json:"image"`
	ServedModelName  string `json:"servedModelName"`
	ModelFilesDigest string `json:"modelFilesDigest,omitempty"`
}

// CheckerCasesRequest is the body of POST /v1/cases.
type CheckerCasesRequest struct {
	APIVersion string            `json:"apiVersion"`
	Deployment CheckerDeployment `json:"deployment"`
}

// CheckerCase is one prompt to send to the candidate.
type CheckerCase struct {
	ID        string `json:"id"`
	Prompt    string `json:"prompt"`
	MaxTokens int    `json:"max_tokens,omitempty"`
}

// CheckerCasesResponse is the reply to POST /v1/cases: 1 to 50 cases with
// unique ids.
type CheckerCasesResponse struct {
	Cases []CheckerCase `json:"cases"`
}

// CheckerAnswer is the candidate's answer to one case.
type CheckerAnswer struct {
	ID     string `json:"id"`
	Answer string `json:"answer"`
}

// CheckerVerdictRequest is the body of POST /v1/verdict.
type CheckerVerdictRequest struct {
	APIVersion string            `json:"apiVersion"`
	Deployment CheckerDeployment `json:"deployment"`
	Answers    []CheckerAnswer   `json:"answers"`
}

// CheckerVerdict is the reply to POST /v1/verdict. Passed is required.
type CheckerVerdict struct {
	Passed  *bool    `json:"passed"`
	Score   *float64 `json:"score,omitempty"`
	Summary string   `json:"summary,omitempty"`
}

// Checker is one registered checker.
type Checker interface {
	Cases(ctx context.Context, d CheckerDeployment) ([]CheckerCase, error)
	Verdict(ctx context.Context, d CheckerDeployment, answers []CheckerAnswer) (CheckerVerdict, error)
}

// ValidCheckerName reports whether name can name a checker (a DNS label).
func ValidCheckerName(name string) bool { return checkerNameRE.MatchString(name) }

// HTTPChecker calls a checker over http or https. Redirects are not
// followed and replies are size-limited.
type HTTPChecker struct {
	url    string
	client *http.Client
}

// NewHTTPChecker returns a checker at rawURL (http or https, no query or
// fragment). caPEM, if not empty, replaces the system roots for https.
func NewHTTPChecker(rawURL string, caPEM []byte) (*HTTPChecker, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" ||
		u.Fragment != "" || u.User != nil {
		return nil, fmt.Errorf("checker URL %q must be an http or https URL without credentials, query or fragment",
			rawURL)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	if len(caPEM) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("checker CA bundle holds no certificates")
		}
		tr.TLSClientConfig.RootCAs = pool
	}
	return &HTTPChecker{
		url: strings.TrimSuffix(u.String(), "/"),
		client: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

// Cases implements Checker.
func (h *HTTPChecker) Cases(ctx context.Context, d CheckerDeployment) ([]CheckerCase, error) {
	var resp CheckerCasesResponse
	if err := h.post(ctx, checkerCasesPath, CheckerCasesRequest{APIVersion: CheckerAPIVersion, Deployment: d},
		&resp); err != nil {
		return nil, err
	}
	return resp.Cases, nil
}

// Verdict implements Checker.
func (h *HTTPChecker) Verdict(ctx context.Context, d CheckerDeployment, answers []CheckerAnswer) (CheckerVerdict,
	error) {
	var v CheckerVerdict
	err := h.post(ctx, checkerVerdictPath, CheckerVerdictRequest{APIVersion: CheckerAPIVersion, Deployment: d,
		Answers: answers}, &v)
	return v, err
}

func (h *HTTPChecker) post(ctx context.Context, path string, body, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.url+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.client.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: status %d", path, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxCheckerReply+1))
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if len(data) > maxCheckerReply {
		return fmt.Errorf("%s: reply larger than %d bytes", path, maxCheckerReply)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("%s: invalid reply: %w", path, err)
	}
	return nil
}

// validateCheckerCases checks a checker's cases before any is sent.
func validateCheckerCases(cases []CheckerCase) error {
	if len(cases) == 0 || len(cases) > maxCheckerCases {
		return fmt.Errorf("need 1 to %d cases, got %d", maxCheckerCases, len(cases))
	}
	seen := map[string]bool{}
	for i, c := range cases {
		switch {
		case c.ID == "" || len(c.ID) > maxCheckerCaseID:
			return fmt.Errorf("case %d: id must be 1 to %d bytes", i, maxCheckerCaseID)
		case seen[c.ID]:
			return fmt.Errorf("case %d: duplicate id %q", i, c.ID)
		case c.Prompt == "":
			return fmt.Errorf("case %q: empty prompt", c.ID)
		case c.MaxTokens < 0 || c.MaxTokens > maxCheckerTokens:
			return fmt.Errorf("case %q: max_tokens must be 0 to %d", c.ID, maxCheckerTokens)
		}
		seen[c.ID] = true
	}
	return nil
}

// checkerOutcome is a passing checker run, for the status and the record.
type checkerOutcome struct {
	message string
	details map[string]string
}

// runChecker runs md's checker against the candidate at base. Every
// failure, including the checker's own, fails closed.
func (r *ModelDeploymentReconciler) runChecker(ctx context.Context, md *amphorav1alpha1.ModelDeployment,
	base PodTarget) (checkerOutcome, error) {
	name := md.Spec.EvalGate.Checker
	checker, ok := r.Checkers[name]
	if !ok {
		return checkerOutcome{}, fmt.Errorf("checker %q is not registered with the manager", name)
	}
	if r.Prompts == nil {
		return checkerOutcome{}, errors.New("checker evaluation requires a prompt sender; refusing to promote without one")
	}
	d := CheckerDeployment{
		Namespace: md.Namespace, Name: md.Name, Generation: md.Generation, Image: md.Spec.Image,
		ServedModelName: servedModelName(md), ModelFilesDigest: md.Status.ModelFilesDigest,
	}
	cases, err := checker.Cases(ctx, d)
	if err != nil {
		return checkerOutcome{}, fmt.Errorf("checker %s: %w", name, err)
	}
	if err := validateCheckerCases(cases); err != nil {
		return checkerOutcome{}, fmt.Errorf("checker %s: %w", name, err)
	}
	answers := make([]CheckerAnswer, len(cases))
	for i, c := range cases {
		tokens := c.MaxTokens
		if tokens == 0 {
			tokens = defaultCanaryMaxTokens
		}
		got, err := r.Prompts.Send(ctx, base, d.ServedModelName, c.Prompt, tokens)
		if err != nil {
			return checkerOutcome{}, fmt.Errorf("checker %s: case %q: %w", name, c.ID, err)
		}
		answers[i] = CheckerAnswer{ID: c.ID, Answer: got}
	}
	v, err := checker.Verdict(ctx, d, answers)
	if err != nil {
		return checkerOutcome{}, fmt.Errorf("checker %s: %w", name, err)
	}
	summary := truncate(strings.TrimSpace(v.Summary), maxCheckerSummary)
	if v.Passed == nil {
		return checkerOutcome{}, fmt.Errorf("checker %s: verdict has no \"passed\"", name)
	}
	if !*v.Passed {
		return checkerOutcome{}, fmt.Errorf("checker %s refused the release: %s", name, summary)
	}
	exchange, err := json.Marshal(struct {
		Cases   []CheckerCase   `json:"cases"`
		Answers []CheckerAnswer `json:"answers"`
	}{cases, answers})
	if err != nil {
		return checkerOutcome{}, err
	}
	sum := sha256.Sum256(exchange)
	out := checkerOutcome{
		message: fmt.Sprintf("checker %s passed %d cases: %s", name, len(cases), summary),
		details: map[string]string{
			auditDetailChecker:         name,
			auditDetailCheckerSummary:  summary,
			auditDetailCheckerExchange: "sha256:" + hex.EncodeToString(sum[:]),
		},
	}
	if v.Score != nil {
		out.details[auditDetailCheckerScore] = fmt.Sprint(*v.Score)
	}
	return out, nil
}

// servedModelName is the "model" value prompts are sent with.
func servedModelName(md *amphorav1alpha1.ModelDeployment) string {
	if md.Spec.EvalGate.ServedModelName != "" {
		return md.Spec.EvalGate.ServedModelName
	}
	return md.Name
}

// defaultCheckerTimeout applies when spec.evalGate.checkerTimeoutMillis is
// unset.
const defaultCheckerTimeout = 30 * time.Second

func checkerTimeoutFor(md *amphorav1alpha1.ModelDeployment) time.Duration {
	if ms := md.Spec.EvalGate.CheckerTimeoutMillis; ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return defaultCheckerTimeout
}
