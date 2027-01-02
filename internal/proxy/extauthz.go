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
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/amphoralabs/amphora/internal/audit"

	"github.com/amphoralabs/amphora/internal/controller"
)

// The access check as an inference gateway's external authorization service
// (Envoy's HTTP ext_authz protocol). The gateway sends each request's headers
// and body here before routing it; 200 lets it through, with the tenant and
// model headers to add upstream, and anything else is returned to the client.
// Nothing is forwarded.
//
// During a gradual rollout the check also picks the version a request goes
// to, by the rollout's weight, as the proxy's own split does, and returns it
// in VersionHeader: the gateway's route sends "next" to a second pool that
// selects the new version's pods. The header is set on every answer, so a
// value the client sent is always replaced.
//
// The tenant is the client certificate the gateway verified, passed on in
// X-Forwarded-Client-Cert. That header is believed only from a caller that
// itself presents one of the gateway certificates (Config.ExtAuthzGateways)
// over mutual TLS: anyone else could write it.

const (
	// XFCCHeader carries the client certificate the gateway verified. The
	// gateway must replace any value the client sent (Envoy: SANITIZE_SET).
	XFCCHeader = "X-Forwarded-Client-Cert"
	// VersionHeader names the version a request goes to: "current", or "next"
	// for the version being rolled out.
	VersionHeader = "X-Amphora-Version"
	// extAuthzMaxBody bounds how much of a request body is read for the model name.
	extAuthzMaxBody = 1 << 20

	pathUnauthenticated = "unauthenticated"
	pathForbidden       = "forbidden"
	reasonNotGateway    = "not_gateway"
	reasonMissingModel  = "missing_model"
	reasonOtherPath     = "other_path"
	reasonOtherHeader   = "other_header"
)

// GatewayModelHeaders are the headers by which an inference gateway's routes
// may pick a model server (llm-d's payload processor sets them from the
// body; KServe matches the first). A client can set them where nothing
// overwrites them, so the check reads them too.
var GatewayModelHeaders = []string{"X-Gateway-Model-Name", "X-Gateway-Base-Model-Name"}

// ExtAuthz returns the handler answering a gateway's authorization checks.
// Config.ExtAuthzGateways must be set and the listener must verify client
// certificates (ServerTLSConfig with a client CA); otherwise every check is
// refused.
func (h *Handler) ExtAuthz() http.Handler {
	return http.HandlerFunc(h.serveExtAuthz)
}

func (h *Handler) serveExtAuthz(w http.ResponseWriter, r *http.Request) {
	gateway, ok := clientIdentity(r)
	if !ok {
		h.requestsTotal.WithLabelValues(deniedModelLabel, pathUnauthenticated).Inc()
		h.deny(w, r, "", "", pathUnauthenticated, http.StatusUnauthorized, "a verified client certificate is required")
		return
	}
	if !slices.Contains(h.cfg.ExtAuthzGateways, gateway) {
		h.requestsTotal.WithLabelValues(deniedModelLabel, reasonNotGateway).Inc()
		h.deny(w, r, "", "", reasonNotGateway, http.StatusForbidden, "forbidden")
		return
	}
	tenant, ok := xfccTenant(r.Header.Values(XFCCHeader))
	if !ok && h.cfg.Tokens != nil && noClientCertificate(r.Header.Values(XFCCHeader)) {
		// The caller presented no certificate the gateway verified: its
		// tenant may come from a bearer token instead.
		r = withTenantSource(r, audit.TenantSourceOIDC)
		var refused *refusal
		if tenant, refused = h.tokenIdentity(r); refused != nil {
			h.requestsTotal.WithLabelValues(deniedModelLabel, refused.reason).Inc()
			h.deny(w, r, "", "", refused.reason, refused.status, refused.msg)
			return
		}
		ok = len(validation.IsDNS1123Label(tenant)) == 0
	}
	if !ok {
		h.requestsTotal.WithLabelValues(deniedModelLabel, pathUnauthenticated).Inc()
		h.deny(w, r, "", "", pathUnauthenticated, http.StatusUnauthorized, "a verified client certificate is required")
		return
	}
	defer h.inFlight.Add(-1)
	if h.overloaded(w, r, "", tenant) { // before the body is read into memory
		return
	}
	// The gateway's routes may pick a backend by path, which the body's model
	// does not bind: refuse a path that could name another tenant's server.
	if !tenantPath(r.URL.EscapedPath(), tenant) {
		h.requestsTotal.WithLabelValues(deniedModelLabel, reasonOtherPath).Inc()
		h.deny(w, r, "", tenant, reasonOtherPath, http.StatusForbidden, "forbidden")
		return
	}
	name, ok := modelField(r.Body)
	if ok && h.cfg.External == nil {
		ok = isDNS1123Subdomain(name)
	} else if ok {
		ok = controller.ValidExternalModelName(name)
	}
	if !ok {
		h.requestsTotal.WithLabelValues(deniedModelLabel, reasonMissingModel).Inc()
		h.deny(w, r, "", tenant, reasonMissingModel, http.StatusBadRequest, "missing or invalid model")
		return
	}
	// A caller names only its own models: the key is always in its namespace,
	// so another tenant's model gets the same answer as one that does not exist.
	model := tenant + "/" + name
	if (h.registry.KnownTracking() && !h.registry.Synced()) || (h.cfg.External != nil && !h.cfg.External.Ready()) {
		w.Header().Set("Retry-After", "1")
		h.requestsTotal.WithLabelValues(deniedModelLabel, "starting").Inc()
		h.deny(w, r, model, tenant, "starting", http.StatusServiceUnavailable, "still loading the model list")
		return
	}
	// A route may pick its backend by one of these headers, which the body's
	// model does not bind: each must name the same model or one the check
	// would approve for this tenant on its own.
	if !h.headerModelsAllowed(r, tenant, name) {
		h.requestsTotal.WithLabelValues(deniedModelLabel, reasonOtherHeader).Inc()
		h.deny(w, r, model, tenant, reasonOtherHeader, http.StatusForbidden, "forbidden")
		return
	}
	if h.cfg.External != nil {
		switch verdict, pools := h.cfg.External.verdict(tenant, name); verdict {
		case externalRefused:
			h.requestsTotal.WithLabelValues(deniedModelLabel, pathForbidden).Inc()
			h.deny(w, r, model, tenant, pathForbidden, http.StatusForbidden, "forbidden")
			return
		case externalServable:
			r = r.WithContext(context.WithValue(r.Context(), poolsKey{}, strings.Join(pools, ",")))
			if !h.admit(w, r, model, tenant, "gateway") {
				return
			}
			h.requestsTotal.WithLabelValues(model, "gateway").Inc()
			w.Header().Set(TenantHeader, tenant)
			w.Header().Set(ModelHeader, model)
			w.Header().Set(VersionHeader, controller.ProxyVersionCurrent)
			w.WriteHeader(http.StatusOK)
			return
		case externalNone:
		}
	}
	target, warm := h.registry.Warm(model)
	if !warm || !isDNS1123Subdomain(name) {
		// Cold and unknown look alike: the gateway cannot wait for a model
		// that is not serving, and telling them apart would reveal names.
		h.requestsTotal.WithLabelValues(deniedModelLabel, pathForbidden).Inc()
		h.deny(w, r, model, tenant, pathForbidden, http.StatusForbidden, "forbidden")
		return
	}
	if !h.admit(w, r, model, tenant, "gateway") {
		return
	}
	h.requestsTotal.WithLabelValues(model, "gateway").Inc()
	_, version := choose(target)
	w.Header().Set(TenantHeader, tenant)
	w.Header().Set(ModelHeader, model)
	w.Header().Set(VersionHeader, version)
	w.WriteHeader(http.StatusOK)
}

// headerModelsAllowed reports whether every non-empty value of the gateway's
// model headers is name or a model the check approves for tenant: one of
// its servable external models, or one of its warm ModelDeployments.
func (h *Handler) headerModelsAllowed(r *http.Request, tenant, name string) bool {
	for _, header := range GatewayModelHeaders {
		for _, v := range r.Header.Values(header) {
			if v == "" || v == name {
				continue
			}
			verdict := externalNone
			if h.cfg.External != nil {
				verdict, _ = h.cfg.External.verdict(tenant, v)
			}
			switch verdict {
			case externalServable:
				continue
			case externalNone:
				if _, warm := h.registry.Warm(tenant + "/" + v); warm && isDNS1123Subdomain(v) {
					continue
				}
			}
			return false
		}
	}
	return true
}

// tenantPath reports whether a request path (as the gateway sent it, still
// escaped) is one the check lets through for tenant. Model servers that
// Amphora does not run, such as KServe's, are routed by path
// (/<namespace>/<name>/v1/... or /publishers/<namespace>/models/...), so the
// first segment must be the tenant's own namespace, or "v1" (the shared
// OpenAI-style paths, routed by model), or absent ("/"); under "publishers"
// the second segment must be the tenant. Anything that could read differently
// to the gateway and to this check is refused: escaped characters,
// backslashes, empty segments, "." and "..".
func tenantPath(path, tenant string) bool {
	if path == "/" {
		return true
	}
	rest, ok := strings.CutPrefix(path, "/")
	if !ok || strings.ContainsAny(rest, `%\`) {
		return false
	}
	segments := strings.Split(rest, "/")
	for i, s := range segments {
		// A trailing slash ("/v1/completions/") leaves one empty last segment.
		if (s == "" && i != len(segments)-1) || s == "." || s == ".." {
			return false
		}
	}
	switch segments[0] {
	case "v1":
		return true
	case "publishers":
		return len(segments) > 1 && segments[1] == tenant
	default:
		return segments[0] == tenant
	}
}

// poolsKey carries, in an approved request's context, the InferencePools of
// a model Amphora does not run, for its audit entry.
type poolsKey struct{}

// bodyModel reads the OpenAI-style "model" field of a request body as the
// name of a ModelDeployment. A name with a slash is refused: the namespace
// always comes from the certificate.
func bodyModel(body io.Reader) (string, bool) {
	name, ok := modelField(body)
	return name, ok && isDNS1123Subdomain(name)
}

// modelField reads the OpenAI-style "model" field of a request body.
func modelField(body io.Reader) (string, bool) {
	var req struct {
		Model string `json:"model"`
	}
	if err := json.NewDecoder(io.LimitReader(body, extAuthzMaxBody)).Decode(&req); err != nil {
		return "", false
	}
	return req.Model, req.Model != ""
}

func isDNS1123Subdomain(s string) bool { return len(validation.IsDNS1123Subdomain(s)) == 0 }

// noClientCertificate reports whether a gateway's X-Forwarded-Client-Cert
// says the caller presented no verified certificate: absent (Envoy with
// SANITIZE_SET), or the "none" the shipped agentgateway policy sends.
func noClientCertificate(values []string) bool {
	return len(values) == 0 || (len(values) == 1 && values[0] == "none")
}

// xfccTenant returns the tenant named by the X-Forwarded-Client-Cert value
// the gateway set: the common name of the one certificate it holds (Envoy
// SANITIZE_SET), for example
//
//	By=spiffe://...;Hash=...;Subject="CN=team-a,O=example";URI=
//
// Anything else is refused rather than guessed at: more than one header or
// element, no subject, a subject that is not a whole field (it must start the
// value or follow a ";", and its closing quote must end the value or come
// before a ";"), escaped characters in the subject, more than one common name,
// or a name that is not a namespace name. A gateway that writes the subject
// without escaping it cannot then pass a quote in a name off as the end of
// the subject.
func xfccTenant(values []string) (string, bool) {
	if len(values) != 1 {
		return "", false
	}
	xfcc := values[0]
	if strings.Contains(xfcc, ",By=") || strings.Contains(xfcc, ",Hash=") {
		return "", false // several elements: forwarded through several proxies
	}
	const key = `Subject="`
	i := strings.Index(xfcc, key)
	if i < 0 || (i > 0 && xfcc[i-1] != ';') {
		return "", false
	}
	subject, after, ok := strings.Cut(xfcc[i+len(key):], `"`)
	if !ok || strings.Contains(subject, `\`) || (after != "" && after[0] != ';') {
		return "", false
	}
	var cn string
	for rdn := range strings.SplitSeq(subject, ",") {
		v, ok := strings.CutPrefix(strings.TrimSpace(rdn), "CN=")
		if !ok {
			continue
		}
		if cn != "" {
			return "", false
		}
		cn = v
	}
	return cn, cn != "" && len(validation.IsDNS1123Label(cn)) == 0
}
