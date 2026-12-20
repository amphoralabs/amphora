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
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/amphoralabs/amphora/internal/audit"
)

// ErrIdentityProviderUnavailable means a bearer token could not be checked
// because the identity provider's configuration could not be fetched. The
// request is refused (503), never let through.
var ErrIdentityProviderUnavailable = errors.New("the identity provider cannot be reached")

// TokenVerifier checks a caller's bearer token and returns its tenant.
type TokenVerifier interface {
	// Verify returns the tenant the token names. An error wrapping
	// ErrIdentityProviderUnavailable means the token could not be checked;
	// any other error means it is not valid.
	Verify(ctx context.Context, raw string) (string, error)
}

// OIDCConfig configures bearer-token sign-in for callers.
type OIDCConfig struct {
	// Issuer is the identity provider's issuer URL (https); its discovery
	// document names the signing keys.
	Issuer string
	// Audience must be one of the token's audiences.
	Audience string
	// TenantClaim names the token claim (a string) holding the tenant.
	TenantClaim string
	// CAFile, when set, is the only CA bundle the issuer's certificate may
	// chain to (a private identity provider).
	CAFile string
}

const (
	// oidcRetryInterval is how soon a failed discovery is tried again.
	oidcRetryInterval = 10 * time.Second
	// oidcFetchTimeout bounds one discovery request.
	oidcFetchTimeout = 5 * time.Second
)

// OIDCVerifier verifies OpenID Connect JWTs (ID tokens or JWT access tokens)
// from one issuer: signature with the issuer's published keys, issuer,
// audience and expiry, then reads the tenant from TenantClaim. The issuer's
// configuration is fetched on first use and retried every 10s while it
// cannot be, so the proxy starts, and serves certificate callers, while the
// identity provider is down. Keys are re-fetched when a token names an
// unknown one.
type OIDCVerifier struct {
	cfg    OIDCConfig
	client *http.Client
	now    func() time.Time

	mu       sync.Mutex
	verifier *oidc.IDTokenVerifier
	lastTry  time.Time
	lastErr  error
}

// NewOIDCVerifier checks cfg and returns a verifier; it does not contact
// the issuer yet.
func NewOIDCVerifier(cfg OIDCConfig) (*OIDCVerifier, error) {
	if !strings.HasPrefix(cfg.Issuer, "https://") {
		return nil, errors.New("the OIDC issuer must be an https URL")
	}
	if cfg.Audience == "" || cfg.TenantClaim == "" {
		return nil, errors.New("an OIDC issuer needs an audience and a tenant claim")
	}
	client := &http.Client{Timeout: oidcFetchTimeout}
	if cfg.CAFile != "" {
		pem, err := os.ReadFile(cfg.CAFile) // #nosec G304 -- operator-supplied path
		if err != nil {
			return nil, fmt.Errorf("reading the OIDC CA bundle: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no certificates in %s", cfg.CAFile)
		}
		client.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
	}
	return &OIDCVerifier{cfg: cfg, client: client, now: time.Now}, nil
}

// Start fetches the issuer's configuration in the background, so the first
// caller does not wait for it.
func (v *OIDCVerifier) Start(ctx context.Context) {
	go func() { _, _ = v.idTokenVerifier(ctx) }()
}

func (v *OIDCVerifier) idTokenVerifier(ctx context.Context) (*oidc.IDTokenVerifier, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.verifier != nil {
		return v.verifier, nil
	}
	if !v.lastTry.IsZero() && v.now().Sub(v.lastTry) < oidcRetryInterval {
		return nil, v.lastErr
	}
	v.lastTry = v.now()
	fctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, v.client), oidcFetchTimeout)
	defer cancel()
	provider, err := oidc.NewProvider(fctx, v.cfg.Issuer)
	if err != nil {
		v.lastErr = fmt.Errorf("%w: %v", ErrIdentityProviderUnavailable, err)
		return nil, v.lastErr
	}
	v.verifier = provider.Verifier(&oidc.Config{ClientID: v.cfg.Audience})
	return v.verifier, nil
}

// Verify implements TokenVerifier.
func (v *OIDCVerifier) Verify(ctx context.Context, raw string) (string, error) {
	idv, err := v.idTokenVerifier(ctx)
	if err != nil {
		return "", err
	}
	tok, err := idv.Verify(ctx, raw)
	if err != nil {
		return "", err
	}
	var claims map[string]any
	if err := tok.Claims(&claims); err != nil {
		return "", err
	}
	tenant, ok := claims[v.cfg.TenantClaim].(string)
	if !ok || tenant == "" {
		return "", fmt.Errorf("the token has no string claim %q", v.cfg.TenantClaim)
	}
	return tenant, nil
}

// bearerToken returns the token of an "Authorization: Bearer" header.
func bearerToken(r *http.Request) (string, bool) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return "", false
	}
	return token, true
}

// Reasons a caller without a usable identity is refused.
const (
	reasonUnauthenticated      = "unauthenticated"
	reasonIdentityProviderDown = "identity_provider_unavailable"
)

// refusal is why a caller's identity was not accepted.
type refusal struct {
	reason string
	status int
	msg    string
}

// callerIdentity returns the tenant of a verified client certificate or,
// failing that, of a verified bearer token (which it removes from r), with
// its audit tenant source; or why the caller is refused.
func (h *Handler) callerIdentity(r *http.Request) (string, string, *refusal) {
	if identity, ok := clientIdentity(r); ok {
		return identity, audit.TenantSourceCertificate, nil
	}
	missing := &refusal{reasonUnauthenticated, http.StatusUnauthorized, "a verified client certificate is required"}
	if h.cfg.Tokens == nil {
		return "", audit.TenantSourceCertificate, missing
	}
	tenant, refused := h.tokenIdentity(r)
	if refused != nil {
		return "", audit.TenantSourceOIDC, refused
	}
	// The model server must never see the caller's credential.
	r.Header.Del("Authorization")
	return tenant, audit.TenantSourceOIDC, nil
}

// tokenIdentity returns the tenant of the request's verified bearer token,
// or why it is refused. h.cfg.Tokens must be set.
func (h *Handler) tokenIdentity(r *http.Request) (string, *refusal) {
	missing := &refusal{reasonUnauthenticated, http.StatusUnauthorized,
		"a verified client certificate or bearer token is required"}
	token, ok := bearerToken(r)
	if !ok {
		return "", missing
	}
	tenant, err := h.cfg.Tokens.Verify(r.Context(), token)
	if errors.Is(err, ErrIdentityProviderUnavailable) {
		h.logger.Warn("bearer token not checked", "error", err)
		return "", &refusal{reasonIdentityProviderDown, http.StatusServiceUnavailable,
			"the identity provider cannot be reached"}
	}
	if err != nil {
		h.logger.Info("bearer token refused", "error", err)
		return "", missing
	}
	return tenant, nil
}

// tenantSourceKey carries a request's audit tenant source in its context.
type tenantSourceKey struct{}

func withTenantSource(r *http.Request, source string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), tenantSourceKey{}, source))
}
