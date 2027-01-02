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

// Command proxy is Amphora's request-path proxy: it routes inbound inference
// requests to a warm target immediately, or holds the connection open for a
// bounded time while the target is not yet serving.
//
// With -sync-from-cluster the warm-target registry follows ModelDeployment
// status (Serving == warm). The opt-in -enable-admin-endpoints /admin/warm
// and /admin/cold simulate that locally without a cluster.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
	"github.com/amphoralabs/amphora/internal/audit"
	"github.com/amphoralabs/amphora/internal/controller"
	"github.com/amphoralabs/amphora/internal/proxy"
)

func main() {
	var (
		addr              string
		metricsAddr       string
		healthAddr        string
		deferralTimeout   time.Duration
		shutdownTimeout   time.Duration
		shutdownDelay     time.Duration
		readHeaderTimeout time.Duration
		maxConnections    int
		syncFromCluster   bool
		enableAdmin       bool
		extAuthz          bool
		extAuthzGateways  string
		tlsCert           string
		tlsKey            string
		tlsClientCA       string
		upstreamCert      string
		upstreamKey       string
		upstreamCA        string
		auditFlags        audit.Flags
		auditMaxUnwritten time.Duration
		auditFailOpen     bool
		oidcCfg           proxy.OIDCConfig
	)
	auditFlags.Bind(flag.CommandLine)
	flag.DurationVar(&auditMaxUnwritten, "audit-max-unwritten", proxy.DefaultAuditMaxUnwritten,
		"refuse new requests (503) once audit entries have waited this long for the store")
	flag.BoolVar(&auditFailOpen, "audit-fail-open", false,
		"serve requests the audit record cannot take instead of refusing them, and count them in "+
			"amphora_proxy_audit_unrecorded_requests_total")
	flag.StringVar(&addr, "addr", ":8080", "address to listen on for inbound inference traffic")
	flag.StringVar(&metricsAddr, "metrics-addr", "",
		"also serve /metrics, plain HTTP, on this address (e.g. :9090): the manager reads a rollout's "+
			"request counts there (--proxy-metrics-port). Off by default")
	flag.StringVar(&healthAddr, "health-addr", ":8082",
		"also serve /healthz on this address, over TLS when -addr does, for the liveness probe: callers that take up "+
			"every connection of -addr must not get the proxy restarted. Empty: off")
	flag.DurationVar(&deferralTimeout, "deferral-timeout", proxy.DefaultDeferralTimeout,
		"max time to hold a request open waiting for a cold model to become warm")
	flag.DurationVar(&shutdownTimeout, "shutdown-timeout", 10*time.Second, "graceful shutdown deadline")
	flag.DurationVar(&shutdownDelay, "shutdown-delay", 5*time.Second,
		"how long to keep serving after SIGTERM, reporting not ready, before shutting down: Kubernetes keeps "+
			"sending new connections to a stopping pod until every node has removed it from the Service")
	flag.DurationVar(&readHeaderTimeout, "read-header-timeout", 5*time.Second, "max time to read request headers")
	flag.BoolVar(&syncFromCluster, "sync-from-cluster", false,
		"watch ModelDeployments via the Kubernetes API and route only to models the controller reports Serving")
	flag.BoolVar(&enableAdmin, "enable-admin-endpoints", false,
		"expose unauthenticated /admin/warm and /admin/cold for local simulation; never enable alongside real traffic")
	flag.StringVar(&tlsCert, "tls-cert", "", "serve inference traffic over TLS with this certificate (re-read on change)")
	flag.StringVar(&tlsKey, "tls-key", "", "private key for -tls-cert")
	flag.StringVar(&tlsClientCA, "tls-client-ca", "",
		"require clients to present a certificate signed by this CA bundle; the tenant is then taken from the "+
			"certificate's common name and a tenant may only reach its own models")
	flag.StringVar(&upstreamCert, "upstream-client-cert", "",
		"client certificate presented to model pods fronted by the TLS sidecar (re-read on change)")
	flag.StringVar(&upstreamKey, "upstream-client-key", "", "private key for -upstream-client-cert")
	flag.StringVar(&upstreamCA, "upstream-ca", "", "CA bundle model-pod serving certificates must chain to")
	flag.BoolVar(&extAuthz, "ext-authz", false,
		"answer an inference gateway's external authorization checks (Envoy HTTP ext_authz) instead of "+
			"forwarding requests: the tenant is the client certificate the gateway passes on in "+
			"X-Forwarded-Client-Cert. Requires -tls-client-ca and -ext-authz-gateways")
	flag.StringVar(&extAuthzGateways, "ext-authz-gateways", "",
		"comma-separated client-certificate common names of the gateways allowed to ask (-ext-authz)")
	flag.StringVar(&oidcCfg.Issuer, "oidc-issuer", "",
		"https issuer URL of an OpenID Connect provider whose bearer tokens identify callers, besides client "+
			"certificates (with -ext-authz: callers the gateway verified no certificate of). "+
			"Requires -tls-cert, -oidc-audience and -oidc-tenant-claim")
	flag.StringVar(&oidcCfg.Audience, "oidc-audience", "", "audience a caller's token must have (-oidc-issuer)")
	flag.StringVar(&oidcCfg.TenantClaim, "oidc-tenant-claim", "",
		"token claim (a string) holding the caller's tenant, which must equal the model's namespace (-oidc-issuer)")
	flag.StringVar(&oidcCfg.CAFile, "oidc-ca", "",
		"CA bundle the issuer's certificate must chain to, for a private identity provider (-oidc-issuer)")
	flag.IntVar(&maxConnections, "max-connections", proxy.DefaultMaxConnections,
		"most requests served at the same time, beyond which they get 503 with Retry-After. While more client connections "+
			"than this are open, each is closed after its next answer. Raise it together with the container's memory limit")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if limit := proxy.ApplyMemoryLimit(); limit > 0 {
		logger.Info("memory limit from the container", "bytes", limit)
	}

	registry := proxy.NewRegistry()
	notifier := proxy.NoopWakeupNotifier{Logger: logger}
	registerer := prometheus.NewRegistry()

	if (tlsCert == "") != (tlsKey == "") {
		logger.Error("-tls-cert and -tls-key must be set together")
		os.Exit(1)
	}
	if tlsClientCA != "" && tlsCert == "" {
		logger.Error("-tls-client-ca requires -tls-cert and -tls-key: client identity is only meaningful over TLS")
		os.Exit(1)
	}

	gateways, err := gatewayNames(extAuthz, extAuthzGateways, tlsClientCA)
	if err != nil {
		logger.Error(err.Error())
		os.Exit(1)
	}
	tokenCheck, err := startTokenVerifier(oidcCfg, tlsCert != "", logger)
	if err != nil {
		logger.Error(err.Error())
		os.Exit(1)
	}

	var upstreamTLS *proxy.UpstreamTLS
	if upstreamCert != "" || upstreamKey != "" || upstreamCA != "" {
		if upstreamCert == "" || upstreamKey == "" || upstreamCA == "" {
			logger.Error("-upstream-client-cert, -upstream-client-key and -upstream-ca must be set together")
			os.Exit(1)
		}
		upstreamTLS = &proxy.UpstreamTLS{CertFile: upstreamCert, KeyFile: upstreamKey, CAFile: upstreamCA}
	}

	auditRec, err := auditFlags.Open(context.Background(), "proxy")
	if err != nil {
		logger.Error("opening the audit record", "error", err)
		os.Exit(1)
	}
	// Typed as the interface so that "off" is a true nil, not a nil pointer.
	var accessRecorder proxy.AccessRecorder
	auditCtx, stopAudit := context.WithCancel(context.Background())
	defer stopAudit()
	auditDone := make(chan struct{})
	if auditRec != nil {
		accessRecorder = auditRec
		go func() {
			defer close(auditDone)
			auditRec.Run(auditCtx, audit.ProxyFlushInterval, func(err error) {
				logger.Error("writing the audit record", "error", err)
			})
		}()
		logger.Info("audit record enabled", "bucket", auditFlags.S3.Bucket,
			"container", auditFlags.Azure.ContainerURL, "dir", auditFlags.Dir,
			"failOpen", auditFailOpen, "maxUnwritten", auditMaxUnwritten)
	} else {
		close(auditDone)
		logger.Info("audit record disabled (set -audit-signing-key to enable)")
	}

	// Gateway mode reading the cluster also approves models of servers
	// Amphora does not run, as the manager publishes them.
	var external *proxy.ExternalModels
	if extAuthz && syncFromCluster {
		external = &proxy.ExternalModels{}
	}
	handler := proxy.NewHandler(registry, notifier, proxy.Config{
		DeferralTimeout:       deferralTimeout,
		MaxInFlight:           maxConnections,
		RequireClientIdentity: tlsClientCA != "",
		UpstreamTLS:           upstreamTLS,
		Audit:                 accessRecorder,
		AuditMaxUnwritten:     auditMaxUnwritten,
		AuditFailOpen:         auditFailOpen,
		ExtAuthzGateways:      gateways,
		Tokens:                tokenCheck,
		External:              external,
	}, registerer, logger)

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthz)
	var draining atomic.Bool
	mux.HandleFunc("/readyz", readyHandler(syncFromCluster, registry, external, &draining))
	mux.Handle("/metrics", promhttp.HandlerFor(registerer, promhttp.HandlerOpts{}))
	if enableAdmin {
		// Unauthenticated and on the public listener: anyone reaching it can
		// redirect a model's traffic. Local simulation only.
		logger.Warn("admin endpoints enabled; do not use in production")
		mux.HandleFunc("/admin/warm", adminWarmHandler(registry, logger))
		mux.HandleFunc("/admin/cold", adminColdHandler(registry, logger))
	}
	mux.Handle("/", requestHandler(handler, gateways, logger))

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: readHeaderTimeout,
	}
	tlsCtx, cancelTLS := context.WithCancel(context.Background())
	defer cancelTLS()
	if tlsCert != "" {
		if err := serveTLS(tlsCtx, srv, tlsCert, tlsKey, tlsClientCA, tokenCheck != nil, logger); err != nil {
			logger.Error("configuring TLS", "error", err)
			os.Exit(1)
		}
	} else {
		logger.Warn("serving plaintext HTTP with no client authentication; the X-Amphora-Tenant header " +
			"is client-asserted. Use -tls-cert/-tls-key/-tls-client-ca outside local development")
	}

	syncCtx, cancelSync := context.WithCancel(context.Background())
	defer cancelSync()
	if syncFromCluster {
		startClusterSync(syncCtx, registry, external, logger)
	}

	listener := listen(srv, addr, maxConnections, logger)

	serveErr := make(chan error, 1)
	metrics := promhttp.HandlerFor(registerer, promhttp.HandlerOpts{})
	defer serveBeside(metricsAddr, "/metrics", metrics, nil, readHeaderTimeout, logger, serveErr)()
	defer serveBeside(healthAddr, "/healthz", http.HandlerFunc(healthz), srv.TLSConfig.Clone(), readHeaderTimeout,
		logger, serveErr)()
	go func() {
		logger.Info("proxy listening", "addr", addr)
		if srv.TLSConfig != nil {
			serveErr <- srv.ServeTLS(listener, "", "") // certificates come from TLSConfig
			return
		}
		serveErr <- srv.Serve(listener)
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	select {
	case err := <-serveErr:
		if err != nil && err != http.ErrServerClosed {
			logger.Error("server error", "error", err)
			os.Exit(1)
		}
	case <-stop:
		draining.Store(true)
		logger.Info("stopping: serving until the shutdown delay ends", "delay", shutdownDelay)
		time.Sleep(shutdownDelay)
		logger.Info("shutting down")
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			logger.Error("graceful shutdown failed", "error", err)
			os.Exit(1)
		}
	}
	// Requests have finished: end the audit chain and write what is left.
	stopAudit()
	<-auditDone
	if auditRec != nil {
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := auditRec.Close(ctx); err != nil {
			logger.Error("closing the audit record; its last entries may be missing", "error", err)
			os.Exit(1)
		}
	}
}

// listen opens srv's address for at most limit connections.
func listen(srv *http.Server, addr string, limit int, logger *slog.Logger) net.Listener {
	if limit < 1 {
		logger.Error("-max-connections must be at least 1")
		os.Exit(1)
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		logger.Error("listening", "addr", addr, "error", err)
		os.Exit(1)
	}
	return proxy.LimitConnections(srv, l, limit)
}

// serveTLS configures srv for TLS, and warns when callers are not
// authenticated (no client CA and no bearer tokens).
func serveTLS(ctx context.Context, srv *http.Server, cert, key, clientCA string, tokens bool,
	logger *slog.Logger) error {
	tlsCfg, err := proxy.ServerTLSConfig(ctx, cert, key, clientCA)
	if err != nil {
		return err
	}
	srv.TLSConfig = tlsCfg
	if clientCA == "" && !tokens {
		logger.Warn("TLS without -tls-client-ca: callers are not authenticated and the " +
			"X-Amphora-Tenant header is client-asserted")
	}
	return nil
}

// startTokenVerifier returns the bearer-token verifier, already fetching
// the issuer's configuration, or nil when -oidc-issuer is not set.
func startTokenVerifier(cfg proxy.OIDCConfig, tls bool, logger *slog.Logger) (proxy.TokenVerifier, error) {
	v, err := tokenVerifier(cfg, tls)
	if err != nil || v == nil {
		return nil, err
	}
	v.Start(context.Background())
	logger.Info("callers may identify with OpenID Connect bearer tokens", "issuer", cfg.Issuer,
		"tenantClaim", cfg.TenantClaim)
	return v, nil
}

// tokenVerifier checks the bearer-token flags and returns the verifier, or
// nil when -oidc-issuer is not set.
func tokenVerifier(cfg proxy.OIDCConfig, tls bool) (*proxy.OIDCVerifier, error) {
	if cfg.Issuer == "" {
		if cfg.Audience != "" || cfg.TenantClaim != "" || cfg.CAFile != "" {
			return nil, errors.New("-oidc-audience, -oidc-tenant-claim and -oidc-ca are only used with -oidc-issuer")
		}
		return nil, nil
	}
	if !tls {
		return nil, errors.New("-oidc-issuer requires -tls-cert and -tls-key: a bearer token must not cross plain http")
	}
	return proxy.NewOIDCVerifier(cfg)
}

// gatewayNames checks the gateway-mode flags and returns the gateway names.
func gatewayNames(extAuthz bool, csv, tlsClientCA string) ([]string, error) {
	if !extAuthz {
		if csv != "" {
			return nil, errors.New("-ext-authz-gateways is only used with -ext-authz")
		}
		return nil, nil
	}
	names := splitNames(csv)
	if tlsClientCA == "" || len(names) == 0 {
		return nil, errors.New("-ext-authz requires -tls-client-ca and -ext-authz-gateways: the tenant is " +
			"believed only from a gateway that authenticates with a client certificate")
	}
	return names, nil
}

// requestHandler is what answers inference traffic: the proxy itself, or, in
// gateway mode (gateways set), the gateway's authorization check.
func requestHandler(handler *proxy.Handler, gateways []string, logger *slog.Logger) http.Handler {
	if len(gateways) == 0 {
		return handler
	}
	logger.Info("answering gateway authorization checks; nothing is forwarded", "gateways", gateways)
	return handler.ExtAuthz()
}

// readyHandler reports ready once the model list is loaded (before that every
// request would be refused as "starting") and until the proxy starts stopping.
func readyHandler(syncFromCluster bool, registry *proxy.Registry, external *proxy.ExternalModels,
	draining *atomic.Bool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if draining.Load() {
			http.Error(w, "stopping", http.StatusServiceUnavailable)
			return
		}
		if syncFromCluster && (!registry.Synced() || (external != nil && !external.Ready())) {
			http.Error(w, "loading the model list", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
}

// splitNames splits a comma-separated list, dropping empty entries.
func splitNames(s string) []string {
	var names []string
	for n := range strings.SplitSeq(s, ",") {
		if n = strings.TrimSpace(n); n != "" {
			names = append(names, n)
		}
	}
	return names
}

// warmRequest is the /admin/warm request body.
type warmRequest struct {
	Model    string `json:"model"`
	Tenant   string `json:"tenant"`
	Upstream string `json:"upstream"`
}

func adminWarmHandler(registry *proxy.Registry, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req warmRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		if req.Model == "" || req.Upstream == "" {
			http.Error(w, "model and upstream are required", http.StatusBadRequest)
			return
		}
		registry.MarkWarm(proxy.Target{Model: req.Model, Tenant: req.Tenant, Upstream: req.Upstream})
		logger.Info("model marked warm", "model", req.Model, "upstream", req.Upstream)
		w.WriteHeader(http.StatusNoContent)
	}
}

func adminColdHandler(registry *proxy.Registry, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		model := r.URL.Query().Get("model")
		if model == "" {
			http.Error(w, "model query parameter is required", http.StatusBadRequest)
			return
		}
		registry.MarkCold(model)
		logger.Info("model marked cold", "model", model)
		w.WriteHeader(http.StatusNoContent)
	}
}

func healthz(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }

// serveBeside serves one path on an address of its own, apart from inference
// traffic and its connection limit; over TLS when tlsCfg is set. It returns
// the function that stops it; a failure is sent to errs. An empty addr serves
// nothing.
func serveBeside(addr, path string, h http.Handler, tlsCfg *tls.Config, readHeaderTimeout time.Duration,
	logger *slog.Logger, errs chan<- error) func() {
	if addr == "" {
		return func() {}
	}
	mux := http.NewServeMux()
	mux.Handle(path, h)
	srv := &http.Server{Addr: addr, Handler: mux, TLSConfig: tlsCfg, ReadHeaderTimeout: readHeaderTimeout,
		MaxHeaderBytes: 8 << 10}
	go func() {
		logger.Info("listening", "path", path, "addr", addr)
		serve := srv.ListenAndServe
		if tlsCfg != nil {
			serve = func() error { return srv.ListenAndServeTLS("", "") }
		}
		if err := serve(); err != nil && err != http.ErrServerClosed {
			select {
			case errs <- err:
			default:
			}
		}
	}()
	return func() { _ = srv.Close() }
}

// startClusterSync follows ModelDeployment status and, in gateway mode, the
// manager's list of models of servers Amphora does not run.
func startClusterSync(ctx context.Context, registry *proxy.Registry, external *proxy.ExternalModels,
	logger *slog.Logger) {
	scheme := runtime.NewScheme()
	if err := amphorav1beta1.AddToScheme(scheme); err != nil {
		logger.Error("registering scheme", "error", err)
		os.Exit(1)
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		logger.Error("loading kubeconfig", "error", err)
		os.Exit(1)
	}
	go func() {
		if err := proxy.SyncFromCluster(ctx, cfg, scheme, registry, logger); err != nil {
			logger.Error("cluster sync failed", "error", err)
			os.Exit(1)
		}
	}()
	if external != nil {
		startExternalModels(ctx, cfg, external, logger)
	}
}

// startExternalModels follows the ConfigMap the manager writes in this pod's
// own namespace. Until it has been read, /readyz reports not ready and every
// check is refused.
func startExternalModels(ctx context.Context, cfg *rest.Config, external *proxy.ExternalModels,
	logger *slog.Logger) {
	ns, err := controller.OwnNamespace()
	if err != nil {
		logger.Error("finding the namespace of the manager's model list", "error", err)
		os.Exit(1)
	}
	go func() {
		if err := proxy.WatchExternalModels(ctx, cfg, ns, external, logger); err != nil {
			logger.Error("following the models of servers Amphora does not run", "error", err)
			os.Exit(1)
		}
	}()
}
