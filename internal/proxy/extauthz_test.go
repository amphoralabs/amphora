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

package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/amphoralabs/amphora/internal/audit"
	"github.com/amphoralabs/amphora/internal/controller"
)

const (
	gatewayCN       = "amphora-gateway"
	xfccA           = `By=spiffe://cluster.local/ns/istio-ingress/sa/gateway;Hash=ab;Subject="CN=team-a,O=test";URI=`
	bodyLlama       = `{"model":"llama","prompt":"x"}`
	pathCompletions = "/v1/completions"
)

// verifiedAs makes r look as if it arrived over mutual TLS with a verified
// client certificate named cn.
func verifiedAs(r *http.Request, cn string) {
	cert := &x509.Certificate{Subject: pkix.Name{CommonName: cn}}
	r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}}
}

func newExtAuthz() (*Registry, http.Handler) {
	var cfg Config
	reg := NewRegistry()
	reg.MarkWarm(Target{Model: modelA, Tenant: tenantA, Upstream: "http://10.0.0.1:8000"})
	reg.MarkWarm(Target{Model: "team-b/other", Tenant: tenantB, Upstream: "http://10.0.0.2:8000"})
	cfg.ExtAuthzGateways = []string{gatewayCN}
	return reg, NewHandler(reg, nil, cfg, prometheus.NewRegistry(), nil).ExtAuthz()
}

func TestExtAuthzLetsThroughOnlyAGatewaysTenantToItsOwnServingModel(t *testing.T) {
	_, h := newExtAuthz()
	cases := []struct {
		name, caller string
		xfcc         []string
		body         string
		want         int
	}{
		{"own serving model", gatewayCN, []string{xfccA}, bodyLlama, http.StatusOK},
		// Only the gateway may name the tenant: anyone else could write the header.
		{"no caller certificate", "", []string{xfccA}, bodyLlama, http.StatusUnauthorized},
		{"caller is a tenant, not the gateway", tenantA, []string{xfccA}, bodyLlama, http.StatusForbidden},
		{"caller is another tenant claiming team-a", tenantB, []string{xfccA}, bodyLlama, http.StatusForbidden},
		// What the gateway passed on must name exactly one tenant.
		{"no tenant certificate", gatewayCN, nil, bodyLlama, http.StatusUnauthorized},
		{"two headers", gatewayCN, []string{xfccA, xfccA}, bodyLlama, http.StatusUnauthorized},
		{"several elements", gatewayCN, []string{xfccA + `,By=x;Hash=cd;Subject="CN=team-b"`}, bodyLlama,
			http.StatusUnauthorized},
		{"no common name", gatewayCN, []string{`Hash=ab;Subject="O=test"`}, bodyLlama, http.StatusUnauthorized},
		{"two common names", gatewayCN, []string{`Hash=ab;Subject="CN=team-a,CN=team-b"`}, bodyLlama,
			http.StatusUnauthorized},
		{"escaped subject", gatewayCN, []string{`Hash=ab;Subject="CN=team-a\,CN=team-b"`}, bodyLlama,
			http.StatusUnauthorized},
		{"name that is not a namespace", gatewayCN, []string{`Hash=ab;Subject="CN=Team A"`}, bodyLlama,
			http.StatusUnauthorized},
		{"subject only", gatewayCN, []string{`Subject="CN=team-a"`}, bodyLlama, http.StatusOK},
		// A gateway that does not escape the subject: a quote in the client's
		// certificate name must not end the subject early.
		{"quote in the name", gatewayCN, []string{`Subject="CN=team-a",x"`}, bodyLlama, http.StatusUnauthorized},
		{"text after the subject", gatewayCN, []string{`Hash=ab;Subject="CN=team-a"x;URI=`}, bodyLlama,
			http.StatusUnauthorized},
		{"subject inside another field", gatewayCN, []string{`URI=xSubject="CN=team-a"`}, bodyLlama,
			http.StatusUnauthorized},
		// The namespace comes from the certificate, never from the body.
		{"another tenant's model", gatewayCN, []string{xfccA}, `{"model":"other"}`, http.StatusForbidden},
		{"another tenant's model by path", gatewayCN, []string{xfccA}, `{"model":"team-b/other"}`,
			http.StatusBadRequest},
		{"unknown model", gatewayCN, []string{xfccA}, `{"model":"nope"}`, http.StatusForbidden},
		{"no model", gatewayCN, []string{xfccA}, `{"prompt":"x"}`, http.StatusBadRequest},
		{"not JSON", gatewayCN, []string{xfccA}, `model=llama`, http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(c.body))
			if c.caller != "" {
				verifiedAs(req, c.caller)
			}
			for _, v := range c.xfcc {
				req.Header.Add(XFCCHeader, v)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != c.want {
				t.Fatalf("status %d, want %d", rec.Code, c.want)
			}
			// The gateway adds these upstream only on 200; on a refusal they
			// must not be offered at all.
			wantTenant, wantModel := "", ""
			if c.want == http.StatusOK {
				wantTenant, wantModel = tenantA, modelA
			}
			if rec.Header().Get(TenantHeader) != wantTenant || rec.Header().Get(ModelHeader) != wantModel {
				t.Fatalf("headers tenant=%q model=%q, want %q %q",
					rec.Header().Get(TenantHeader), rec.Header().Get(ModelHeader), wantTenant, wantModel)
			}
		})
	}
}

func TestExtAuthzRefusesUntilTheModelListIsLoaded(t *testing.T) {
	reg, h := newExtAuthz()
	reg.EnableKnownTracking()
	check := func() int {
		req := httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(bodyLlama))
		verifiedAs(req, gatewayCN)
		req.Header.Set(XFCCHeader, xfccA)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if got := check(); got != http.StatusServiceUnavailable {
		t.Fatalf("before the list is loaded: %d, want 503", got)
	}
	reg.SetSynced()
	if got := check(); got != http.StatusOK {
		t.Fatalf("after the list is loaded: %d, want 200", got)
	}
}

// Over a real mutual-TLS listener: the gateway's certificate is accepted, and
// a tenant's certificate from the same CA cannot pass off a header of its own.
func TestExtAuthzBelievesTheTenantHeaderOnlyFromTheGatewayCertificate(t *testing.T) {
	f := newIdentityFixture(t)
	_, h := newExtAuthz()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cfg, err := ServerTLSConfig(ctx, f.cert, f.key, f.dir+"/ca.crt")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = cfg
	srv.StartTLS()
	t.Cleanup(srv.Close)

	check := func(c *http.Client) int {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/completions", strings.NewReader(bodyLlama))
		req.Header.Set(XFCCHeader, xfccA)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	if got := check(f.client(f.clientCert(t, f.ca, gatewayCN))); got != http.StatusOK {
		t.Errorf("gateway: %d, want 200", got)
	}
	if got := check(f.client(f.clientCert(t, f.ca, tenantB))); got != http.StatusForbidden {
		t.Errorf("tenant writing the header itself: %d, want 403", got)
	}
	if got := check(f.client(nil)); got != http.StatusUnauthorized {
		t.Errorf("no certificate: %d, want 401", got)
	}
	// The client leaves out a certificate the server's CAs did not sign.
	other := newPKI(t, "other-ca")
	if got := check(f.client(f.clientCert(t, other, gatewayCN))); got != http.StatusUnauthorized {
		t.Errorf("gateway name from another CA: %d, want 401", got)
	}
}

func TestExtAuthzRecordsTheGatewayAndTenantSource(t *testing.T) {
	f := newAuditFixture(t, Config{ExtAuthzGateways: []string{gatewayCN}}, 0, 0)
	for _, body := range []string{`{"model":"llm"}`, `{"model":"nope"}`} {
		req := httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(body))
		verifiedAs(req, gatewayCN)
		req.Header.Set(XFCCHeader, xfccA)
		f.h.ExtAuthz().ServeHTTP(httptest.NewRecorder(), req)
	}
	got := f.entries()
	if len(got) != 2 {
		t.Fatalf("got %d access entries, want 2: %+v", len(got), got)
	}
	for i, want := range []struct{ decision, subject string }{
		{decisionAllow, auditModel}, {decisionDeny, "team-a/nope"},
	} {
		e := got[i]
		if e.Decision != want.decision || e.Subject != want.subject || e.Actor != tenantA ||
			e.Details[audit.DetailTenantSource] != audit.TenantSourceGatewayCertificate ||
			e.Details[audit.DetailGateway] != gatewayCN {
			t.Errorf("entry %d = %+v", i, e)
		}
	}
}

func TestExtAuthzPicksTheVersionByTheRolloutWeight(t *testing.T) {
	reg, h := newExtAuthz()
	check := func() string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(bodyLlama))
		verifiedAs(req, gatewayCN)
		req.Header.Set(XFCCHeader, xfccA)
		// A client that names a version itself gets the check's choice.
		req.Header.Set(VersionHeader, controller.ProxyVersionNext)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d, want 200", rec.Code)
		}
		return rec.Header().Get(VersionHeader)
	}
	count := func(n int) map[string]int {
		got := map[string]int{}
		for range n {
			got[check()]++
		}
		return got
	}
	if got := count(50); got[controller.ProxyVersionCurrent] != 50 {
		t.Fatalf("no rollout: %v, want every request on the current version", got)
	}

	next := Target{Model: modelA, Tenant: tenantA, Upstream: "http://10.0.0.3:8000"}
	rollout := func(weight int) {
		reg.MarkWarm(Target{Model: modelA, Tenant: tenantA, Upstream: "http://10.0.0.1:8000", Next: &next,
			NextWeight: weight})
	}
	rollout(0)
	if got := count(50); got[controller.ProxyVersionCurrent] != 50 {
		t.Fatalf("weight 0: %v, want none on the new version", got)
	}
	rollout(100)
	if got := count(50); got[controller.ProxyVersionNext] != 50 {
		t.Fatalf("weight 100: %v, want every request on the new version", got)
	}
	rollout(30)
	if got := count(1000); got[controller.ProxyVersionNext] < 200 || got[controller.ProxyVersionNext] > 400 {
		t.Fatalf("weight 30: %v, want about 300 of 1000 on the new version", got)
	}
}

func TestExtAuthzOffersNoVersionOnARefusal(t *testing.T) {
	_, h := newExtAuthz()
	req := httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"other"}`))
	verifiedAs(req, gatewayCN)
	req.Header.Set(XFCCHeader, xfccA)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || rec.Header().Get(VersionHeader) != "" {
		t.Fatalf("status %d version %q, want 403 and none", rec.Code, rec.Header().Get(VersionHeader))
	}
}

func TestTenantPath(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"/", true},
		{"/v1/completions", true},
		{"/v1/chat/completions/", true},
		{"/v1", true},
		// KServe's routes name the namespace in the path.
		{"/team-a/llm/v1/completions", true},
		{"/team-a", true},
		{"/publishers/team-a/models/facebook/opt-125m/v1/completions", true},
		{"/team-b/llm/v1/completions", false},
		{"/team-b", false},
		{"/publishers/team-b/models/llm/v1/completions", false},
		{"/publishers", false},
		{"/publishers/", false},
		{"/openai/v1/completions", false},
		{"/health", false},
		// Paths the gateway and this check could read differently.
		{"", false},
		{"v1/completions", false},
		{"//team-b/llm", false},
		{"/v1//completions", false},
		{"/team-a/../team-b/llm", false},
		{"/v1/./completions", false},
		{"/team-a%2F..%2Fteam-b/llm", false},
		{"/team%2Da/llm", false},
		{`/team-a\..\team-b`, false},
	}
	for _, c := range cases {
		if got := tenantPath(c.path, tenantA); got != c.want {
			t.Errorf("tenantPath(%q) = %v, want %v", c.path, got, c.want)
		}
	}
}

func TestExtAuthzRefusesAPathThatNamesAnotherTenant(t *testing.T) {
	_, h := newExtAuthz()
	for path, want := range map[string]int{
		pathCompletions:                              http.StatusOK,
		"/team-a/llama/v1/completions":               http.StatusOK,
		"/team-b/other/v1/completions":               http.StatusForbidden,
		"/publishers/team-b/models/x/v1/completions": http.StatusForbidden,
		"/team-a/%2e%2e/team-b/other":                http.StatusForbidden,
	} {
		t.Run(path, func(t *testing.T) {
			// The body names the caller's own serving model, which alone would
			// be let through.
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(bodyLlama))
			verifiedAs(req, gatewayCN)
			req.Header.Set(XFCCHeader, xfccA)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != want {
				t.Fatalf("status %d, want %d", rec.Code, want)
			}
			if want != http.StatusOK && (rec.Header().Get(TenantHeader) != "" || rec.Header().Get(ModelHeader) != "") {
				t.Fatalf("a refusal offered tenant=%q model=%q", rec.Header().Get(TenantHeader),
					rec.Header().Get(ModelHeader))
			}
		})
	}
}

// newExtAuthzWithExternal is newExtAuthz with published declarations of
// models Amphora does not run (team-a is tenantA).
func newExtAuthzWithExternal(t *testing.T, declarations string) (*recordingAudit, http.Handler) {
	t.Helper()
	reg := NewRegistry()
	reg.MarkWarm(Target{Model: modelA, Tenant: tenantA, Upstream: splitCurrent})
	ext := &ExternalModels{}
	if declarations != "-" {
		if err := ext.Set(declarations); err != nil {
			t.Fatal(err)
		}
	}
	rec := &recordingAudit{entries: make(chan audit.Event, 8)}
	cfg := Config{ExtAuthzGateways: []string{gatewayCN}, External: ext, Audit: rec}
	return rec, NewHandler(reg, nil, cfg, prometheus.NewRegistry(), nil).ExtAuthz()
}

func TestExtAuthzApprovesModelsOfServersAmphoraDoesNotRun(t *testing.T) {
	const decls = `{"declarations":[
		{"name":"Qwen/Qwen2.5-0.5B-Instruct","namespace":"team-a","pool":"qwen","servable":true},
		{"name":"Qwen/Qwen2.5-0.5B-Instruct","namespace":"team-a","pool":"qwen-next","servable":true},
		{"name":"opt","namespace":"team-b","pool":"opt","servable":true},
		{"name":"llama","namespace":"team-b","pool":"theirs","servable":true},
		{"name":"shared","namespace":"team-a","pool":"a","servable":true},
		{"name":"shared","namespace":"team-c","pool":"c","servable":true},
		{"name":"old","namespace":"team-a","pool":"old","servable":false,"reason":"PodsNotThroughGate"}]}`
	cases := []struct {
		name, model string
		want        int
		wantModel   string
	}{
		{"own external model, two pools", "Qwen/Qwen2.5-0.5B-Instruct", http.StatusOK,
			"team-a/Qwen/Qwen2.5-0.5B-Instruct"},
		// Fails closed.
		{"another tenant's external model", "opt", http.StatusForbidden, ""},
		{"own ModelDeployment's name, declared by another tenant's pool", "llama", http.StatusForbidden, ""},
		{"declared in two namespaces", "shared", http.StatusForbidden, ""},
		{"own pool that may not be approved", "old", http.StatusForbidden, ""},
		{"undeclared name with a slash", "team-b/opt", http.StatusForbidden, ""},
		{"invalid name", "a/../b", http.StatusBadRequest, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec, h := newExtAuthzWithExternal(t, decls)
			body := `{"model":"` + c.model + `"}`
			req := httptest.NewRequest(http.MethodPost, pathCompletions, strings.NewReader(body))
			verifiedAs(req, gatewayCN)
			req.Header.Set(XFCCHeader, xfccA)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != c.want || w.Header().Get(ModelHeader) != c.wantModel {
				t.Fatalf("status %d model %q, want %d %q", w.Code, w.Header().Get(ModelHeader), c.want, c.wantModel)
			}
			if c.want == http.StatusOK {
				if w.Header().Get(TenantHeader) != tenantA || w.Header().Get(VersionHeader) != "current" {
					t.Fatalf("tenant %q version %q", w.Header().Get(TenantHeader), w.Header().Get(VersionHeader))
				}
				if ev := rec.last(t); ev.Details[audit.DetailPools] != "qwen,qwen-next" || ev.Subject != c.wantModel {
					t.Fatalf("audit %+v", ev)
				}
			}
		})
	}
}

// A route may pick its backend by a gateway model header rather than by the
// body: a header naming a model the tenant may not use is refused.
func TestExtAuthzChecksTheGatewayModelHeaders(t *testing.T) {
	const decls = `{"declarations":[
		{"name":"Qwen/Qwen2.5-0.5B-Instruct","namespace":"team-a","pool":"qwen","servable":true},
		{"name":"publishers/team-a/models/qwen","namespace":"team-a","pool":"qwen","servable":true},
		{"name":"publishers/team-b/models/opt","namespace":"team-b","pool":"opt","servable":true},
		{"name":"old","namespace":"team-a","pool":"old","servable":false,"reason":"PodsNotThroughGate"}]}`
	const own, theirs = "Qwen/Qwen2.5-0.5B-Instruct", "publishers/team-b/models/opt"
	modelHdr, baseHdr := GatewayModelHeaders[0], GatewayModelHeaders[1]
	cases := []struct {
		name, model  string
		headers      map[string][]string
		want         int
		wantRecorded string
	}{
		{"no headers", own, nil, http.StatusOK, ""},
		{"the body's model", own, map[string][]string{modelHdr: {own}}, http.StatusOK, ""},
		{"empty", own, map[string][]string{baseHdr: {""}}, http.StatusOK, ""},
		{"another own external model", own,
			map[string][]string{modelHdr: {"publishers/team-a/models/qwen"}}, http.StatusOK, ""},
		{"own ModelDeployment, body names an external model", own,
			map[string][]string{baseHdr: {modelName}}, http.StatusOK, ""},
		// Fails closed.
		{"another tenant's KServe model", modelName,
			map[string][]string{modelHdr: {theirs}}, http.StatusForbidden,
			reasonOtherHeader},
		{"another tenant's, as the second value", own,
			map[string][]string{modelHdr: {own, theirs}}, http.StatusForbidden,
			reasonOtherHeader},
		{"another tenant's, in the base model header", own,
			map[string][]string{baseHdr: {theirs}}, http.StatusForbidden,
			reasonOtherHeader},
		{"own pool that may not be approved", own,
			map[string][]string{modelHdr: {"old"}}, http.StatusForbidden, reasonOtherHeader},
		{"unknown", modelName, map[string][]string{modelHdr: {"mistral"}}, http.StatusForbidden,
			reasonOtherHeader},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec, h := newExtAuthzWithExternal(t, decls)
			req := httptest.NewRequest(http.MethodPost, pathCompletions, strings.NewReader(`{"model":"`+c.model+`"}`))
			verifiedAs(req, gatewayCN)
			req.Header.Set(XFCCHeader, xfccA)
			for k, vs := range c.headers {
				for _, v := range vs {
					req.Header.Add(k, v)
				}
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != c.want {
				t.Fatalf("status %d, want %d", w.Code, c.want)
			}
			if c.wantRecorded != "" {
				if ev := rec.last(t); ev.Reason != c.wantRecorded {
					t.Fatalf("recorded %q, want %q", ev.Reason, c.wantRecorded)
				}
			}
		})
	}
}

func TestExtAuthzStillApprovesModelDeploymentsWithExternalModels(t *testing.T) {
	_, h := newExtAuthzWithExternal(t, "")
	req := httptest.NewRequest(http.MethodPost, pathCompletions, strings.NewReader(bodyLlama))
	verifiedAs(req, gatewayCN)
	req.Header.Set(XFCCHeader, xfccA)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Header().Get(ModelHeader) != modelA {
		t.Fatalf("status %d model %q", w.Code, w.Header().Get(ModelHeader))
	}
}

func TestExtAuthzRefusesUntilExternalModelsAreRead(t *testing.T) {
	_, h := newExtAuthzWithExternal(t, "-")
	req := httptest.NewRequest(http.MethodPost, pathCompletions, strings.NewReader(bodyLlama))
	verifiedAs(req, gatewayCN)
	req.Header.Set(XFCCHeader, xfccA)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", w.Code)
	}
}

// stubTokens accepts the tokens it maps to a tenant; "down" means the
// identity provider cannot be reached.
type stubTokens map[string]string

func (s stubTokens) Verify(_ context.Context, raw string) (string, error) {
	if raw == "down" {
		return "", ErrIdentityProviderUnavailable
	}
	if tenant, ok := s[raw]; ok {
		return tenant, nil
	}
	return "", errors.New("invalid token")
}

// In gateway mode a caller the gateway verified no certificate of may
// identify with a bearer token; a verified certificate always wins.
func TestExtAuthzTakesTheTenantFromABearerTokenWithoutACertificate(t *testing.T) {
	const bodyA, tokenA = `{"model":"` + modelName + `"}`, "Bearer good-a"
	cases := []struct {
		name, auth string
		xfcc       []string
		want       int
		source     string
	}{
		{"token, no XFCC", tokenA, nil, http.StatusOK, audit.TenantSourceOIDC},
		{"token, agentgateway's none", tokenA, []string{"none"}, http.StatusOK, audit.TenantSourceOIDC},
		{"certificate wins over a token", "Bearer good-b", []string{xfccA}, http.StatusOK,
			audit.TenantSourceGatewayCertificate},
		// Fails closed.
		{"another tenant's token", "Bearer good-b", nil, http.StatusForbidden, audit.TenantSourceOIDC},
		{"invalid token", "Bearer forged", nil, http.StatusUnauthorized, audit.TenantSourceOIDC},
		{"not a bearer token", "Basic Z29vZC1h", nil, http.StatusUnauthorized, audit.TenantSourceOIDC},
		{"no token", "", nil, http.StatusUnauthorized, audit.TenantSourceOIDC},
		{"token naming no namespace", "Bearer bad-name", nil, http.StatusUnauthorized, audit.TenantSourceOIDC},
		{"identity provider down", "Bearer down", nil, http.StatusServiceUnavailable, audit.TenantSourceOIDC},
		{"malformed XFCC is not a missing certificate", tokenA, []string{"garbage"},
			http.StatusUnauthorized, audit.TenantSourceGatewayCertificate},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			reg := NewRegistry()
			reg.MarkWarm(Target{Model: modelA, Tenant: tenantA, Upstream: splitCurrent})
			rec := &recordingAudit{entries: make(chan audit.Event, 8)}
			cfg := Config{ExtAuthzGateways: []string{gatewayCN}, Audit: rec,
				Tokens: stubTokens{"good-a": tenantA, "good-b": tenantB, "bad-name": "Team A"}}
			h := NewHandler(reg, nil, cfg, prometheus.NewRegistry(), nil).ExtAuthz()
			req := httptest.NewRequest(http.MethodPost, pathCompletions, strings.NewReader(bodyA))
			verifiedAs(req, gatewayCN)
			for _, v := range c.xfcc {
				req.Header.Add(XFCCHeader, v)
			}
			if c.auth != "" {
				req.Header.Set("Authorization", c.auth)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != c.want {
				t.Fatalf("status %d, want %d", w.Code, c.want)
			}
			ev := rec.last(t)
			if ev.Details[audit.DetailTenantSource] != c.source || ev.Details[audit.DetailGateway] != gatewayCN {
				t.Fatalf("tenant source %q gateway %q, want %q %q", ev.Details[audit.DetailTenantSource],
					ev.Details[audit.DetailGateway], c.source, gatewayCN)
			}
			if c.want == http.StatusOK && w.Header().Get(TenantHeader) != tenantA {
				t.Fatalf("tenant %q", w.Header().Get(TenantHeader))
			}
		})
	}
}

// Without -oidc-issuer a bearer token changes nothing: no certificate is 401.
func TestExtAuthzIgnoresTokensWithoutAnIssuer(t *testing.T) {
	_, h := newExtAuthz()
	req := httptest.NewRequest(http.MethodPost, pathCompletions, strings.NewReader(`{"model":"`+modelName+`"}`))
	verifiedAs(req, gatewayCN)
	req.Header.Set("Authorization", "Bearer good-a")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", w.Code)
	}
}
