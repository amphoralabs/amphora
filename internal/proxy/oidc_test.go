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
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amphoralabs/amphora/internal/audit"
)

const (
	testAudience    = "amphora-proxy"
	testTenantClaim = "amphora_tenant"
	testKeyID       = "k1"
	algRS256        = "RS256"
	claimAlg        = "alg"
	pemCertificate  = "CERTIFICATE"
	testIssuerURL   = "https://idp.example"
	notAJWT         = "abc"
)

// issuer is a minimal OpenID Connect provider: a discovery document and the
// public key that verifies its tokens, over TLS.
type issuer struct {
	srv  *httptest.Server
	key  *rsa.PrivateKey
	down atomic.Bool
}

func newIssuer(t *testing.T) *issuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	is := &issuer{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		if is.down.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": is.srv.URL, "jwks_uri": is.srv.URL + "/keys",
			"authorization_endpoint": is.srv.URL + "/auth", "token_endpoint": is.srv.URL + "/token",
			"id_token_signing_alg_values_supported": []string{algRS256},
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": testKeyID, claimAlg: algRS256, "use": "sig",
			"n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	is.srv = httptest.NewTLSServer(mux)
	t.Cleanup(is.srv.Close)
	return is
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// token signs claims (RS256) with key; the standard claims default to a
// valid token for tenantA.
func (is *issuer) token(t *testing.T, key *rsa.PrivateKey, edit func(map[string]any)) string {
	t.Helper()
	claims := map[string]any{"iss": is.srv.URL, "aud": testAudience, "sub": "svc-1",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), testTenantClaim: tenantA}
	if edit != nil {
		edit(claims)
	}
	head, _ := json.Marshal(map[string]string{claimAlg: algRS256, "kid": testKeyID, "typ": "JWT"})
	body, _ := json.Marshal(claims)
	signed := b64(head) + "." + b64(body)
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signed + "." + b64(sig)
}

// caFile writes the issuer's TLS certificate as a CA bundle.
func (is *issuer) caFile(t *testing.T) string {
	t.Helper()
	return writeFile(t, t.TempDir(), "oidc-ca.crt",
		pem.EncodeToMemory(&pem.Block{Type: pemCertificate, Bytes: is.srv.Certificate().Raw}))
}

func (is *issuer) verifier(t *testing.T) *OIDCVerifier {
	t.Helper()
	v, err := NewOIDCVerifier(OIDCConfig{Issuer: is.srv.URL, Audience: testAudience, TenantClaim: testTenantClaim,
		CAFile: is.caFile(t)})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// oidcFixture is the proxy handler with bearer-token sign-in (and, like
// production with both, client certificates) in front of an upstream that
// records what reaches it.
type oidcFixture struct {
	*identityFixture
	issuer   *issuer
	lastAuth atomic.Value // string: Authorization seen by the upstream
	audit    *recordingAudit
}

// recordingAudit keeps the access entries the handler records.
type recordingAudit struct {
	entries chan audit.Event
}

func (a *recordingAudit) Record(ev audit.Event) error { a.entries <- ev; return nil }
func (a *recordingAudit) Unwritten() (int, time.Time) { return 0, time.Time{} }

func (a *recordingAudit) last(t *testing.T) audit.Event {
	t.Helper()
	select {
	case ev := <-a.entries:
		return ev
	default:
		t.Fatal("no access entry recorded")
		return audit.Event{}
	}
}

func newOIDCFixture(t *testing.T) *oidcFixture {
	t.Helper()
	f := &oidcFixture{issuer: newIssuer(t), audit: &recordingAudit{entries: make(chan audit.Event, 100)}}
	f.identityFixture = newIdentityFixtureWith(t, func(cfg *Config) {
		cfg.Tokens = f.issuer.verifier(t)
		cfg.Audit = f.audit
	}, func(r *http.Request) { f.lastAuth.Store(r.Header.Get("Authorization")) })
	return f
}

func (f *oidcFixture) doBearer(t *testing.T, model, token string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, f.proxyURL+"/", http.NoBody)
	req.Header.Set(ModelHeader, model)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := f.client(nil).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func TestBearerTokenSignIn(t *testing.T) {
	f := newOIDCFixture(t)
	is := f.issuer

	t.Run("a valid token reaches its own tenant's model, without the token", func(t *testing.T) {
		if code := f.doBearer(t, modelA, is.token(t, is.key, nil)); code != http.StatusOK {
			t.Fatalf("status %d, want 200", code)
		}
		if got := f.lastTen.Load(); got != tenantA {
			t.Errorf("upstream saw tenant %v, want %s", got, tenantA)
		}
		if got := f.lastAuth.Load(); got != "" {
			t.Errorf("the token was passed on to the model server: %q", got)
		}
		ev := f.audit.last(t)
		if ev.Actor != tenantA || ev.Details[audit.DetailTenantSource] != audit.TenantSourceOIDC {
			t.Errorf("access entry %+v", ev)
		}
	})

	t.Run("another tenant's model is 403", func(t *testing.T) {
		before := f.upstreamN.Load()
		if code := f.doBearer(t, modelB, is.token(t, is.key, nil)); code != http.StatusForbidden {
			t.Fatalf("status %d, want 403", code)
		}
		if f.upstreamN.Load() != before {
			t.Error("a refused request reached the upstream")
		}
	})

	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for name, tok := range map[string]string{
		"no token":              "",
		"not a JWT":             notAJWT,
		"signed by another key": is.token(t, other, nil),
		"expired":               is.token(t, is.key, func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() }),
		"another audience":      is.token(t, is.key, func(c map[string]any) { c["aud"] = "someone-else" }),
		"another issuer":        is.token(t, is.key, func(c map[string]any) { c["iss"] = "https://evil.example" }),
		"no tenant claim":       is.token(t, is.key, func(c map[string]any) { delete(c, testTenantClaim) }),
		"tenant not a string":   is.token(t, is.key, func(c map[string]any) { c[testTenantClaim] = []string{tenantA} }),
		"unsigned":              unsigned(t, is, tenantA),
	} {
		t.Run(name+" is 401 and never reaches the upstream", func(t *testing.T) {
			before := f.upstreamN.Load()
			if code := f.doBearer(t, modelA, tok); code != http.StatusUnauthorized {
				t.Fatalf("status %d, want 401", code)
			}
			if f.upstreamN.Load() != before {
				t.Error("a refused request reached the upstream")
			}
		})
	}

	t.Run("a client certificate still works beside tokens", func(t *testing.T) {
		code, err := f.do(t, f.client(f.clientCert(t, f.ca, tenantB)), modelB, "")
		if err != nil || code != http.StatusOK {
			t.Fatalf("status %d (%v), want 200", code, err)
		}
	})
}

// unsigned returns a token with alg "none", which must never verify.
func unsigned(t *testing.T, is *issuer, tenant string) string {
	t.Helper()
	head, _ := json.Marshal(map[string]string{claimAlg: "none", "typ": "JWT"})
	body, _ := json.Marshal(map[string]any{"iss": is.srv.URL, "aud": testAudience,
		"exp": time.Now().Add(time.Hour).Unix(), testTenantClaim: tenant})
	return b64(head) + "." + b64(body) + "."
}

// Fail closed: while the identity provider cannot be reached, a token
// cannot be checked and the request is refused, never let through.
func TestBearerTokenWhileTheIssuerIsDown(t *testing.T) {
	is := newIssuer(t)
	is.down.Store(true)
	v := is.verifier(t)
	now := time.Now()
	v.now = func() time.Time { return now }
	tok := is.token(t, is.key, nil)

	if _, err := v.Verify(context.Background(), tok); !errors.Is(err, ErrIdentityProviderUnavailable) {
		t.Fatalf("err %v, want ErrIdentityProviderUnavailable", err)
	}
	is.down.Store(false)
	if _, err := v.Verify(context.Background(), tok); !errors.Is(err, ErrIdentityProviderUnavailable) {
		t.Fatalf("retried before the interval: %v", err)
	}
	now = now.Add(oidcRetryInterval)
	if tenant, err := v.Verify(context.Background(), tok); err != nil || tenant != tenantA {
		t.Fatalf("after the retry interval: %q, %v", tenant, err)
	}
}

func TestBearerTokenRefusedWithServiceUnavailable(t *testing.T) {
	f := newOIDCFixture(t)
	f.issuer.down.Store(true)
	// A fresh verifier: the fixture's has not fetched the configuration yet.
	if code := f.doBearer(t, modelA, f.issuer.token(t, f.issuer.key, nil)); code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", code)
	}
	if ev := f.audit.last(t); ev.Decision != "deny" || ev.Reason != reasonIdentityProviderDown {
		t.Errorf("access entry %+v", ev)
	}
}

func TestNewOIDCVerifierValidates(t *testing.T) {
	for _, cfg := range []OIDCConfig{
		{Issuer: "http://idp.example", Audience: "a", TenantClaim: "t"},
		{Issuer: testIssuerURL, TenantClaim: "t"},
		{Issuer: testIssuerURL, Audience: "a"},
		{Issuer: testIssuerURL, Audience: "a", TenantClaim: "t", CAFile: "/nonexistent"},
	} {
		if _, err := NewOIDCVerifier(cfg); err == nil {
			t.Errorf("accepted %+v", cfg)
		}
	}
}

func TestBearerToken(t *testing.T) {
	for header, want := range map[string]string{"Bearer abc": notAJWT, "bearer abc": notAJWT, "Basic abc": "",
		"Bearer": "", "": ""} {
		r := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
		r.Header.Set("Authorization", header)
		if got, _ := bearerToken(r); got != want {
			t.Errorf("%q: %q, want %q", header, got, strings.TrimSpace(want))
		}
	}
}
