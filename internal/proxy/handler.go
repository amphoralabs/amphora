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
	"errors"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/amphoralabs/amphora/internal/controller"
)

// Route-path labels and messages used more than once.
const (
	pathUnknownModel = "unknown_model"
	msgUnknownModel  = "unknown model"
)

// deniedModelLabel replaces the client-controlled model name as the metric
// label for requests rejected before routing.
const deniedModelLabel = "-"

// ModelHeader is the request header naming the target model. TenantHeader
// optionally names the requesting tenant, propagated for cost/audit tagging
// (so every request can be attributed to a model and tenant).
const (
	ModelHeader    = "X-Amphora-Model"
	TenantHeader   = "X-Amphora-Tenant"
	routedAtHeader = "X-Amphora-Routed-At"

	metricsNamespace = "amphora"
	metricsSubsystem = "proxy"
)

// DefaultDeferralTimeout is used when Config.DeferralTimeout is unset.
const DefaultDeferralTimeout = 30 * time.Second

// Config configures a Handler.
type Config struct {
	// DeferralTimeout bounds how long a request is held open waiting for a
	// cold model to become warm before failing with 503. Zero uses
	// DefaultDeferralTimeout.
	DeferralTimeout time.Duration

	// RequireClientIdentity makes the handler take the tenant from the
	// verified client certificate instead of trusting the X-Amphora-Tenant
	// header, and only let a tenant reach its own models (without it the
	// header is client-asserted, so audit tags and access are spoofable).
	// Requests without a verified certificate get 401; a
	// tenant asking for another tenant's model, or asserting a different
	// tenant in the header, gets 403. Requires the listener to be configured
	// with ServerTLSConfig and a client CA.
	RequireClientIdentity bool

	// Tokens, when set, also lets callers identify with an OpenID Connect
	// bearer token ("Authorization: Bearer"), whose verified tenant claim is
	// the tenant, with the same rules as a certificate. A verified client
	// certificate is used first. A token that does not verify gets 401; one
	// that cannot be checked because the identity provider is unreachable
	// gets 503. The token is removed before the request is forwarded.
	Tokens TokenVerifier

	// MaxDeferredPerModel and MaxDeferredTotal bound how many requests may be
	// parked waiting on cold models, per model and overall; beyond them the
	// proxy answers 503 with Retry-After instead of holding the connection.
	// Zero uses DefaultMaxDeferredPerModel / DefaultMaxDeferredTotal.
	MaxDeferredPerModel int
	MaxDeferredTotal    int

	// MaxInFlight bounds how many requests are served or waiting at the same
	// time; beyond it the proxy answers 503 with Retry-After, rather than run
	// out of memory and drop every caller. Zero: no bound.
	MaxInFlight int

	// UpstreamTLS are the credentials for https upstreams (model pods fronted
	// by the TLS sidecar). Without them an https upstream is refused
	// rather than reached insecurely.
	UpstreamTLS *UpstreamTLS

	// Audit, when set, receives every access decision for the audit record:
	// one entry per request, allowed or refused, holding metadata only. A
	// request is forwarded only once its entry is queued, and by default the
	// proxy refuses requests (503) while it cannot record them: the queue is
	// full, or queued entries have gone unwritten for AuditMaxUnwritten.
	Audit AccessRecorder
	// AuditMaxUnwritten is how long entries may wait for the store before
	// new requests are refused. Zero uses DefaultAuditMaxUnwritten.
	AuditMaxUnwritten time.Duration
	// AuditFailOpen serves requests the record cannot take instead of
	// refusing them, counting them in amphora_proxy_audit_unrecorded_requests_total.
	AuditFailOpen bool

	// ExtAuthzGateways are the client-certificate common names of the
	// gateways whose authorization checks ExtAuthz answers. Only a caller
	// presenting one of them may name the tenant in X-Forwarded-Client-Cert;
	// audit entries then record the tenant source as "gateway-certificate".
	ExtAuthzGateways []string
	// External, with ExtAuthz, holds the models of servers Amphora does not
	// run (InferencePools in gated namespaces), as the manager publishes
	// them. Nil: only ModelDeployments are approved.
	External *ExternalModels
}

const (
	// DefaultMaxDeferredPerModel caps parked requests for one cold model.
	DefaultMaxDeferredPerModel = 256
	// DefaultMaxDeferredTotal caps parked requests across all models.
	DefaultMaxDeferredTotal = 4096
	// pathOverloaded labels requests refused to shed load.
	pathOverloaded = "overloaded"
	// retryAfterSeconds is advertised when shedding load.
	retryAfterSeconds = "5"
)

// Handler is the proxy's HTTP entrypoint: it routes
// immediately to a warm target if one exists, otherwise
// triggers a wakeup and holds the connection open until the target becomes
// warm or the deferral timeout elapses.
type Handler struct {
	registry *Registry
	notifier WakeupNotifier
	cfg      Config
	logger   *slog.Logger

	proxies sync.Map // upstream URL string -> *httputil.ReverseProxy

	// plainTransport is shared by every plaintext upstream; one pool keyed by
	// host is what keeps connections to a model warm.
	plainTransport *http.Transport

	inFlight atomic.Int64

	deferMu         sync.Mutex
	deferredTotal   int
	deferredByModel map[string]int

	requestsTotal    *prometheus.CounterVec
	upstreamTotal    *prometheus.CounterVec
	warmRouteLatency prometheus.Histogram
	coldWaitSeconds  prometheus.Histogram

	auditFailures   *prometheus.CounterVec
	auditUnrecorded prometheus.Counter
	auditDegraded   prometheus.Gauge
	auditWarn       logLimiter
}

// NewHandler builds a Handler, registering its metrics against reg (pass a
// dedicated *prometheus.Registry in tests to avoid collisions with the
// default global registry).
func NewHandler(registry *Registry, notifier WakeupNotifier, cfg Config, reg prometheus.Registerer, logger *slog.Logger) *Handler {
	if cfg.DeferralTimeout <= 0 {
		cfg.DeferralTimeout = DefaultDeferralTimeout
	}
	if logger == nil {
		logger = slog.Default()
	}
	if notifier == nil {
		notifier = NoopWakeupNotifier{Logger: logger}
	}

	if cfg.MaxDeferredPerModel <= 0 {
		cfg.MaxDeferredPerModel = DefaultMaxDeferredPerModel
	}
	if cfg.MaxDeferredTotal <= 0 {
		cfg.MaxDeferredTotal = DefaultMaxDeferredTotal
	}
	if cfg.AuditMaxUnwritten <= 0 {
		cfg.AuditMaxUnwritten = DefaultAuditMaxUnwritten
	}

	h := &Handler{
		plainTransport:  newUpstreamTransport(nil),
		deferredByModel: make(map[string]int),
		registry:        registry,
		notifier:        notifier,
		cfg:             cfg,
		logger:          logger,
		requestsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      "requests_total",
			Help:      "Total inbound requests by model and route path (warm/cold/timeout).",
		}, []string{"model", "path"}),
		upstreamTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: controller.ProxyResponsesMetric,
			Help: "Forwarded requests by model, version (current, or next during a rollout) and outcome " +
				"(error: a 5xx answer or none).",
		}, []string{controller.ProxyLabelModel, controller.ProxyLabelVersion, controller.ProxyLabelOutcome}),
		warmRouteLatency: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      "warm_route_latency_seconds",
			Help:      "Latency from inbound request to route decision on the warm path (target: p99 < 15ms).",
			Buckets:   prometheus.DefBuckets,
		}),
		coldWaitSeconds: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      "cold_wait_seconds",
			Help:      "Time spent holding a request on the cold/deferred path before the target became warm or timed out.",
			Buckets:   []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30},
		}),
		auditFailures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      "audit_record_failures_total",
			Help:      "Access decisions that could not be added to the audit record, by decision.",
		}, []string{"decision"}),
		auditUnrecorded: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      "audit_unrecorded_requests_total",
			Help:      "Requests served without an audit entry (only with audit fail-open).",
		}),
		auditDegraded: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      "audit_degraded",
			Help:      "1 while requests cannot be added to the audit record, else 0.",
		}),
	}

	if reg != nil {
		reg.MustRegister(h.requestsTotal, h.upstreamTotal, h.warmRouteLatency, h.coldWaitSeconds,
			h.auditFailures, h.auditUnrecorded, h.auditDegraded)
	}

	return h
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	model := r.Header.Get(ModelHeader)
	tenant := r.Header.Get(TenantHeader)
	if model == "" {
		h.deny(w, r, "", tenant, "missing_model", http.StatusBadRequest, "missing "+ModelHeader+" header")
		return
	}

	if h.cfg.RequireClientIdentity || h.cfg.Tokens != nil {
		identity, source, refusal := h.callerIdentity(r)
		r = withTenantSource(r, source)
		if refusal != nil {
			// The model label is client-controlled, so denied requests are
			// not labeled with it (bounded metric cardinality).
			h.requestsTotal.WithLabelValues(deniedModelLabel, refusal.reason).Inc()
			h.deny(w, r, model, "", refusal.reason, refusal.status, refusal.msg)
			return
		}
		// Same answer for "not yours" and "does not exist": a tenant cannot
		// probe for other tenants' models.
		if (tenant != "" && tenant != identity) || modelOwner(model) != identity {
			h.requestsTotal.WithLabelValues(deniedModelLabel, "forbidden").Inc()
			h.logger.Warn("denied request", "identity", identity, "asserted_tenant", tenant)
			h.deny(w, r, model, identity, "forbidden", http.StatusForbidden, "forbidden")
			return
		}
		tenant = identity
	}

	defer h.inFlight.Add(-1)
	if n := h.inFlight.Add(1); h.cfg.MaxInFlight > 0 && n > int64(h.cfg.MaxInFlight) {
		w.Header().Set("Retry-After", retryAfterSeconds)
		h.requestsTotal.WithLabelValues(deniedModelLabel, pathOverloaded).Inc()
		h.deny(w, r, model, tenant, pathOverloaded, http.StatusServiceUnavailable, "too many requests at the same time")
		return
	}

	start := time.Now()
	if target, warm := h.registry.Warm(model); warm {
		h.warmRouteLatency.Observe(time.Since(start).Seconds())
		if h.admit(w, r, model, tenant, "warm") {
			h.requestsTotal.WithLabelValues(model, "warm").Inc()
			h.tagAndProxy(w, r, target, tenant)
		}
		return
	}

	// Cold path. With known-model tracking (cluster sync), only models that
	// exist are worth waiting for: an unknown name can never become warm, so
	// parking it would only let a caller hold connections for the whole
	// deferral timeout and mint metric series. Answer immediately instead.
	if h.registry.KnownTracking() {
		if !h.registry.Synced() {
			w.Header().Set("Retry-After", "1")
			h.requestsTotal.WithLabelValues(deniedModelLabel, "starting").Inc()
			h.deny(w, r, model, tenant, "starting", http.StatusServiceUnavailable, "proxy is still loading the model list")
			return
		}
		if !h.registry.IsKnown(model) {
			h.requestsTotal.WithLabelValues(deniedModelLabel, pathUnknownModel).Inc()
			h.deny(w, r, model, tenant, pathUnknownModel, http.StatusNotFound, msgUnknownModel)
			return
		}
	}

	// Bound how many connections can be parked (deferral is not free).
	if !h.acquireDeferral(model) {
		w.Header().Set("Retry-After", retryAfterSeconds)
		h.requestsTotal.WithLabelValues(model, pathOverloaded).Inc()
		h.deny(w, r, model, tenant, pathOverloaded, http.StatusServiceUnavailable, "too many requests waiting for this model")
		return
	}
	defer h.releaseDeferral(model)

	// Defer the connection rather than failing fast.
	if err := h.notifier.NotifyWakeup(r.Context(), model, tenant); err != nil {
		h.logger.Error("wakeup notify failed", "model", model, "error", err)
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.cfg.DeferralTimeout)
	defer cancel()

	waitStart := time.Now()
	target, err := h.registry.Await(ctx, model)
	h.coldWaitSeconds.Observe(time.Since(waitStart).Seconds())
	if errors.Is(err, ErrModelGone) {
		h.requestsTotal.WithLabelValues(deniedModelLabel, pathUnknownModel).Inc()
		h.deny(w, r, model, tenant, pathUnknownModel, http.StatusNotFound, msgUnknownModel)
		return
	}
	if err != nil {
		h.requestsTotal.WithLabelValues(model, "timeout").Inc()
		h.deny(w, r, model, tenant, "timeout", http.StatusServiceUnavailable, "timed out waiting for model to become available")
		return
	}

	if h.admit(w, r, model, tenant, "cold") {
		h.requestsTotal.WithLabelValues(model, "cold").Inc()
		h.tagAndProxy(w, r, target, tenant)
	}
}

// tagAndProxy attaches cost/audit tags and forwards the request to target.
func (h *Handler) tagAndProxy(w http.ResponseWriter, r *http.Request, target Target, tenant string) {
	target, version := choose(target)
	rec := &statusRecorder{ResponseWriter: w}
	defer func() {
		h.upstreamTotal.WithLabelValues(target.Model, version, outcome(rec.code())).Inc()
	}()
	w = rec
	rp := h.reverseProxyFor(target)
	if rp == nil {
		http.Error(w, "invalid upstream target", http.StatusBadGateway)
		return
	}

	routedAt := time.Now().UTC().Format(time.RFC3339Nano)
	r.Header.Set(ModelHeader, target.Model)
	if tenant != "" {
		r.Header.Set(TenantHeader, tenant)
	}
	r.Header.Set(routedAtHeader, routedAt)

	h.logger.Info("routing request",
		"model", target.Model,
		"tenant", tenant,
		"upstream", target.Upstream,
		"version", version,
		"routed_at", routedAt,
	)

	// Without this Go's HTTP/1 server closes the request's body as soon as the
	// answer begins. The transport may still be reading its end then, takes that
	// for a failed upload and cuts the answer off. HTTP/2 does not need it and
	// says so with an error.
	_ = http.NewResponseController(w).EnableFullDuplex()
	rp.ServeHTTP(w, r)
}

func (h *Handler) reverseProxyFor(target Target) *httputil.ReverseProxy {
	// Keyed by name as well as address: the TLS name verified differs per
	// tenant even though the upstream URL identifies the pod.
	key := target.Upstream + "|" + target.ServerName
	if v, ok := h.proxies.Load(key); ok {
		return v.(*httputil.ReverseProxy)
	}
	u, err := url.Parse(target.Upstream)
	if err != nil || u.Scheme == "" || u.Host == "" {
		h.logger.Error("invalid upstream URL", "upstream", target.Upstream, "error", err)
		return nil
	}
	rp := httputil.NewSingleHostReverseProxy(u)
	rp.Transport = h.plainTransport
	if u.Scheme == schemeHTTPS {
		transport, err := h.cfg.UpstreamTLS.transport(target.ServerName)
		if err != nil {
			h.logger.Error("cannot reach https upstream", "upstream", target.Upstream, "error", err)
			return nil
		}
		rp.Transport = transport
	}
	actual, _ := h.proxies.LoadOrStore(key, rp)
	return actual.(*httputil.ReverseProxy)
}

// acquireDeferral reserves a parked-request slot for model, or reports false
// if the per-model or global cap is reached.
func (h *Handler) acquireDeferral(model string) bool {
	h.deferMu.Lock()
	defer h.deferMu.Unlock()
	if h.deferredTotal >= h.cfg.MaxDeferredTotal || h.deferredByModel[model] >= h.cfg.MaxDeferredPerModel {
		return false
	}
	h.deferredTotal++
	h.deferredByModel[model]++
	return true
}

func (h *Handler) releaseDeferral(model string) {
	h.deferMu.Lock()
	defer h.deferMu.Unlock()
	h.deferredTotal--
	if h.deferredByModel[model]--; h.deferredByModel[model] <= 0 {
		delete(h.deferredByModel, model)
	}
}
