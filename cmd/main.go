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

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsfilters "sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
	"github.com/amphoralabs/amphora/internal/audit"
	"github.com/amphoralabs/amphora/internal/controller"
	"github.com/amphoralabs/amphora/internal/imageverify"
	"github.com/amphoralabs/amphora/internal/modelverify"
	"github.com/amphoralabs/amphora/internal/scheduler"
	amphorawebhook "github.com/amphoralabs/amphora/internal/webhook"
	//+kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(amphorav1beta1.AddToScheme(scheme))
	//+kubebuilder:scaffold:scheme
}

func main() {
	var metricsAddr string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var podTLSImage, podTLSSecret, podTLSGateways, podClientCert, podClientKey, podCA string
	var checkerCA string
	var imageSigning imageSigningFlags
	var modelSigning modelSigningFlags
	var checkerFlags checkerList
	var proxyMetricsPort int
	var proxyNamespace, proxySelector string
	var enableHTTP2 bool
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", false,
		"If set the metrics endpoint is served over https and requires an authenticated, authorized caller")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	flag.StringVar(&podTLSImage, "pod-tls-sidecar-image", "",
		"amphora-podtls image. When set, every serving pod gets a TLS sidecar and the proxy and controller "+
			"reach models over mutual TLS; requires the tenant serving-certificate Secret in each namespace")
	flag.StringVar(&podTLSSecret, "pod-tls-secret", controller.DefaultPodTLSSecretName,
		"name of the per-namespace Secret holding the serving certificate (tls.crt, tls.key, ca.crt)")
	flag.StringVar(&podTLSGateways, "pod-tls-gateway-clients", "",
		"comma-separated client-certificate common names of inference gateways the TLS sidecar also lets in, "+
			"under the same check as the proxy (requests must name a model in the pod's namespace)")
	flag.StringVar(&podClientCert, "pod-client-cert", "", "controller client certificate for sidecar-protected pods")
	flag.StringVar(&podClientKey, "pod-client-key", "", "private key for -pod-client-cert")
	flag.StringVar(&podCA, "pod-ca", "", "CA bundle pod serving certificates must chain to")
	imageSigning.bind(flag.CommandLine)
	modelSigning.bind(flag.CommandLine)
	flag.Var(&checkerFlags, "checker",
		"Register an eval-gate checker as name=url (http or https; repeatable). Deployments select it with "+
			"spec.evalGate.checker")
	flag.StringVar(&checkerCA, "checker-ca", "", "PEM CA bundle for https checkers (default: system roots)")
	flag.IntVar(&proxyMetricsPort, "proxy-metrics-port", 0,
		"Port of the proxy's plain-HTTP metrics listener (its -metrics-addr). Required for spec.rollout unless "+
			"-pod-tls-gateway-clients is set: a rollout is judged on the request counts read there from every Ready "+
			"proxy pod. With gateway clients the counts come from the new version's TLS sidecar instead")
	flag.StringVar(&proxyNamespace, "proxy-namespace", "",
		"Namespace of the proxy pods (default: the manager's own namespace)")
	flag.StringVar(&proxySelector, "proxy-selector", "app.kubernetes.io/component=proxy",
		"Label selector of the proxy pods")
	var auditFlags audit.Flags
	auditFlags.Bind(flag.CommandLine)
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}

	tlsOpts := []func(*tls.Config){}
	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	webhookServer := webhook.NewServer(webhook.Options{
		TLSOpts: tlsOpts,
	})

	metricsOpts := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}
	if secureMetrics {
		// Serve metrics over TLS and require an authenticated, authorized
		// caller (TokenReview + SubjectAccessReview against the apiserver), so
		// no kube-rbac-proxy sidecar is needed. Callers need the
		// metrics-reader ClusterRole (config/rbac).
		metricsOpts.FilterProvider = metricsfilters.WithAuthenticationAndAuthorization
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsOpts,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "fac29b2f.amphora.sh",
		// A stopping leader steps down at once, so the other replica takes over
		// without waiting out the lease. Safe because main ends as soon as the
		// manager stops; the audit record is closed by a runnable before that.
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	var podTLS *controller.PodTLSConfig
	var podClientTLS *controller.PodClientTLS
	if podTLSImage != "" {
		if podClientCert == "" || podClientKey == "" || podCA == "" {
			setupLog.Error(nil, "-pod-tls-sidecar-image requires -pod-client-cert, -pod-client-key and -pod-ca")
			os.Exit(1)
		}
		gateways, err := controller.ParseGatewayClients(podTLSGateways)
		if err != nil {
			setupLog.Error(err, "invalid -pod-tls-gateway-clients")
			os.Exit(1)
		}
		podTLS = &controller.PodTLSConfig{SidecarImage: podTLSImage, SecretName: podTLSSecret,
			GatewayClients: gateways}
		podClientTLS = &controller.PodClientTLS{CertFile: podClientCert, KeyFile: podClientKey, CAFile: podCA}
		setupLog.Info("model pod TLS enabled", "sidecarImage", podTLSImage, "secret", podTLSSecret,
			"gatewayClients", gateways)
	} else if podTLSGateways != "" {
		setupLog.Error(nil, "-pod-tls-gateway-clients requires -pod-tls-sidecar-image")
		os.Exit(1)
	}

	// Typed as the interface so that "off" is a true nil, not a nil pointer.
	var imageVerifier controller.ImageVerifier
	if v, err := imageSigning.verifier(); err != nil {
		setupLog.Error(err, "model image signature verification")
		os.Exit(1)
	} else if v != nil {
		imageVerifier = v
		setupLog.Info("model image signature verification enabled", "signers", imageSigning.signers())
	}

	modelVerify, err := modelSigning.config()
	if err != nil {
		setupLog.Error(err, "model file verification")
		os.Exit(1)
	}
	if modelVerify != nil {
		setupLog.Info("model file verification enabled", "signers", modelSigning.signers(),
			"image", modelSigning.verifierImage, "allowRemoteCode", modelVerify.AllowRemoteCode)
	}

	checkers, err := checkerFlags.open(checkerCA)
	if err != nil {
		setupLog.Error(err, "registering checkers")
		os.Exit(1)
	}

	// Typed as the interface so that "off" is a true nil, not a nil pointer.
	var auditRecorder controller.DecisionRecorder
	rec, err := auditFlags.Open(context.Background(), "controller")
	if err != nil {
		setupLog.Error(err, "opening the audit record")
		os.Exit(1)
	}
	if rec != nil {
		auditRecorder = rec
		if err := mgr.Add(auditRunnable{rec}); err != nil {
			setupLog.Error(err, "unable to start the audit recorder")
			os.Exit(1)
		}
		setupLog.Info("audit record enabled: promotions are withheld while they cannot be recorded",
			"bucket", auditFlags.S3.Bucket, "container", auditFlags.Azure.ContainerURL, "dir", auditFlags.Dir)
	} else {
		setupLog.Info("audit record disabled (set --audit-signing-key to enable)")
	}

	if err = setupControllers(mgr, controllers{
		proxyMetricsPort: proxyMetricsPort, proxyNamespace: proxyNamespace, proxySelector: proxySelector,
		podTLS: podTLS, podClientTLS: podClientTLS, imageVerifier: imageVerifier,
		modelVerify: modelVerify, audit: auditRecorder, checkers: checkers,
	}); err != nil {
		setupLog.Error(err, "unable to create controllers")
		os.Exit(1)
	}
	// ENABLE_WEBHOOKS=false skips the admission webhooks (e.g. `make run`
	// locally, where no serving certificate exists). Enabled by default so a
	// deployment is never unintentionally unvalidated.
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err = amphorawebhook.SetupWithManager(mgr, amphorawebhook.ModelDeploymentValidator{
			RequireImageDigest: imageVerifier != nil,
			VerifyModelFiles:   modelVerify != nil,
			AllowRemoteCode:    modelVerify != nil && modelVerify.AllowRemoteCode,
			Checkers:           checkerFlags.names(),
			MeasuresTraffic:    measuresTraffic(proxyMetricsPort, podTLS), // a bad setting stopped setupControllers
		}); err != nil {
			setupLog.Error(err, "unable to create webhooks")
			os.Exit(1)
		}
		if err = setupPodGate(mgr, imageVerifier, modelVerify, rec); err != nil {
			setupLog.Error(err, "unable to set up the pod gate")
			os.Exit(1)
		}
		// Not Ready until the webhook server is actually listening. With
		// failurePolicy Fail, a pod that is Ready but not yet serving the
		// webhook makes every create/update fail for the duration of a rollout.
		if err = mgr.AddReadyzCheck("webhook", webhookServer.StartedChecker()); err != nil {
			setupLog.Error(err, "unable to set up webhook ready check")
			os.Exit(1)
		}
	}
	//+kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// controllers is what the reconcilers are configured with.
type controllers struct {
	podTLS        *controller.PodTLSConfig
	podClientTLS  *controller.PodClientTLS
	imageVerifier controller.ImageVerifier
	modelVerify   *controller.ModelVerifyConfig
	audit         controller.DecisionRecorder
	checkers      map[string]controller.Checker
	// Where rollouts read the proxy's request counts (proxyTraffic).
	proxyMetricsPort int
	proxyNamespace   string
	proxySelector    string
}

// keylessFlags name the identity trusted for keyless signatures.
type keylessFlags struct {
	issuer, identity, identityRegexp, trustedRoot string
}

// load returns the identity, or nil when no flag is set. prefix is the
// flags' common prefix, for the error message.
func (f keylessFlags) load(prefix string) (*modelverify.Keyless, error) {
	if f == (keylessFlags{}) {
		return nil, nil
	}
	if f.trustedRoot == "" {
		return nil, fmt.Errorf("keyless signing needs -%s-trusted-root", prefix)
	}
	b, err := os.ReadFile(f.trustedRoot) // #nosec G304 -- operator-supplied path
	if err != nil {
		return nil, err
	}
	return &modelverify.Keyless{Issuer: f.issuer, Identity: f.identity, IdentityRegexp: f.identityRegexp,
		TrustedRoot: b}, nil
}

// String describes the identity for the startup log.
func (f keylessFlags) String() string {
	return "keyless " + f.identity + f.identityRegexp + " (" + f.issuer + ")"
}

// imageSigningFlags name the signers model images may be signed by.
type imageSigningFlags struct {
	publicKey string
	keyless   keylessFlags
}

func (f *imageSigningFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&f.publicKey, "image-signing-public-key", "",
		"PEM public key (cosign) trusted to sign model images. With any trusted image signer, images must be pinned "+
			"by digest and a deployment whose image signature does not verify never runs")
	fs.StringVar(&f.keyless.issuer, "image-signing-oidc-issuer", "",
		"OIDC issuer of the identity trusted for keylessly signed model images (`cosign sign` without a key)")
	fs.StringVar(&f.keyless.identity, "image-signing-identity", "",
		"identity (email or workflow URI) trusted for keylessly signed model images")
	fs.StringVar(&f.keyless.identityRegexp, "image-signing-identity-regexp", "",
		"pattern matching the trusted identity, instead of -image-signing-identity")
	fs.StringVar(&f.keyless.trustedRoot, "image-signing-trusted-root", "",
		"Sigstore trusted root (trusted_root.json) keyless image signatures are checked against")
}

// verifier returns the image verifier, or nil when no signer is trusted.
func (f *imageSigningFlags) verifier() (*imageverify.Verifier, error) {
	var p imageverify.Policy
	if f.publicKey != "" {
		b, err := os.ReadFile(f.publicKey) // #nosec G304 -- operator-supplied path
		if err != nil {
			return nil, err
		}
		if len(b) == 0 {
			return nil, fmt.Errorf("-image-signing-public-key %s is empty", f.publicKey)
		}
		p.PublicKey = b
	}
	k, err := f.keyless.load("image-signing")
	if err != nil {
		return nil, err
	}
	p.Keyless = k
	if p.PublicKey == nil && p.Keyless == nil {
		return nil, nil
	}
	return imageverify.New(p)
}

// signers describes the trusted image signers for the startup log.
func (f *imageSigningFlags) signers() []string {
	var out []string
	if f.publicKey != "" {
		out = append(out, "key "+f.publicKey)
	}
	if f.keyless != (keylessFlags{}) {
		out = append(out, f.keyless.String())
	}
	return out
}

// modelSigningFlags name the signers model files (spec.modelFiles and gated
// pods) may be signed by, and the image that verifies them.
type modelSigningFlags struct {
	publicKey, certificateRoots, verifierImage string
	keyless                                    keylessFlags
	allowRemoteCode                            bool
}

func (f *modelSigningFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&f.publicKey, "model-signing-public-key", "",
		"PEM public key (ECDSA) trusted to sign model files (OpenSSF Model Signing, `model_signing sign key`)")
	fs.StringVar(&f.certificateRoots, "model-signing-certificate-roots", "",
		"PEM file of CA certificates trusted for model files signed with a certificate (`model_signing sign "+
			"certificate`, as NVIDIA signs NGC models)")
	fs.StringVar(&f.keyless.issuer, "model-signing-oidc-issuer", "",
		"OIDC issuer of the identity trusted for keylessly signed model files (`model_signing sign sigstore`)")
	fs.StringVar(&f.keyless.identity, "model-signing-identity", "",
		"identity (email or workflow URI) trusted for keylessly signed model files")
	fs.StringVar(&f.keyless.identityRegexp, "model-signing-identity-regexp", "",
		"pattern matching the trusted identity, instead of -model-signing-identity")
	fs.StringVar(&f.keyless.trustedRoot, "model-signing-trusted-root", "",
		"Sigstore trusted root (trusted_root.json) keyless signatures are checked against")
	fs.StringVar(&f.verifierImage, "model-verifier-image", "",
		"amphora-modelverify image run as an init container to verify model files before the model server "+
			"starts. Required with any trusted model signer; deployments that set spec.modelFiles need both")
	fs.BoolVar(&f.allowRemoteCode, "allow-model-remote-code", false,
		"let model servers with verified model files run code shipped with them: accept settings that turn on "+
			"remote code (--trust-remote-code) and Python files in the model folder. Off, both are refused")
}

// config returns the model file verification settings, or nil when no
// signer is trusted. A policy the verifier could not use fails here, at
// startup, not in every pod.
func (f *modelSigningFlags) config() (*controller.ModelVerifyConfig, error) {
	var p modelverify.Policy
	if f.publicKey != "" {
		b, err := os.ReadFile(f.publicKey) // #nosec G304 -- operator-supplied path
		if err != nil {
			return nil, err
		}
		p.PublicKeys = []string{string(b)}
	}
	if f.certificateRoots != "" {
		b, err := os.ReadFile(f.certificateRoots) // #nosec G304 -- operator-supplied path
		if err != nil {
			return nil, err
		}
		p.CertificateRoots = string(b)
	}
	k, err := f.keyless.load("model-signing")
	if err != nil {
		return nil, err
	}
	p.Keyless = k
	trusted := len(p.PublicKeys) > 0 || p.CertificateRoots != "" || p.Keyless != nil
	if trusted != (f.verifierImage != "") {
		return nil, errors.New("a trusted model signer and -model-verifier-image must be set together")
	}
	if !trusted {
		if f.allowRemoteCode {
			return nil, errors.New("-allow-model-remote-code needs a trusted model signer")
		}
		return nil, nil
	}
	if _, err := modelverify.New(p); err != nil {
		return nil, err
	}
	return &controller.ModelVerifyConfig{Image: f.verifierImage, Policy: p, AllowRemoteCode: f.allowRemoteCode}, nil
}

// signers describes the trusted model signers for the startup log.
func (f *modelSigningFlags) signers() []string {
	var out []string
	if f.publicKey != "" {
		out = append(out, "key "+f.publicKey)
	}
	if f.certificateRoots != "" {
		out = append(out, "certificate roots "+f.certificateRoots)
	}
	if f.keyless != (keylessFlags{}) {
		out = append(out, f.keyless.String())
	}
	return out
}

// measuresTraffic reports whether rollouts can read request counts: from
// the proxy, or from model pods' sidecars when gateways call them.
func measuresTraffic(proxyMetricsPort int, podTLS *controller.PodTLSConfig) bool {
	return proxyMetricsPort != 0 || podTLS.GatewayMode()
}

// proxyTraffic reads the proxy's request counts for rollouts, or is nil
// (rollouts refused) when port is 0.
func proxyTraffic(mgr ctrl.Manager, port int, namespace, selector string) (controller.TrafficReader, error) {
	if port == 0 {
		return nil, nil
	}
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("--proxy-metrics-port %d is not a port", port)
	}
	sel, err := labels.Parse(selector)
	if err != nil || sel.Empty() {
		return nil, fmt.Errorf("--proxy-selector %q must be a non-empty label selector (%v)", selector, err)
	}
	if namespace == "" {
		own, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
		if err != nil {
			return nil, fmt.Errorf("--proxy-namespace is unset and the manager's own namespace is unknown: %w", err)
		}
		namespace = strings.TrimSpace(string(own))
	}
	setupLog.Info("rollouts read the proxy's request counts", "namespace", namespace, "selector", selector,
		"port", port)
	return &controller.ProxyMetricsReader{
		Client: mgr.GetClient(), Namespace: namespace, Selector: sel, Port: port,
		HTTP: &http.Client{Timeout: 3 * time.Second},
	}, nil
}

func setupControllers(mgr ctrl.Manager, c controllers) error {
	traffic, err := proxyTraffic(mgr, c.proxyMetricsPort, c.proxyNamespace, c.proxySelector)
	if err != nil {
		return fmt.Errorf("configuring the proxy's request counts: %w", err)
	}
	if c.podTLS.GatewayMode() {
		// Gateways call model pods directly, so the proxy does not see all of
		// a new version's traffic; its own sidecar does.
		setupLog.Info("rollouts read the new version's request counts from its TLS sidecar")
		traffic = &controller.SidecarTrafficReader{Client: mgr.GetClient(), TLS: c.podClientTLS}
	}
	canaries := &controller.HTTPCanaryRunner{TLS: c.podClientTLS}
	if err := (&controller.ModelDeploymentReconciler{
		Client:    mgr.GetClient(),
		Scheme:    mgr.GetScheme(),
		Scheduler: scheduler.NewScheduler(metrics.Registry),
		Events:    mgr.GetEventRecorderFor(controller.EventRecorderName),

		EvalProber:    &controller.HTTPEvalProber{TLS: c.podClientTLS},
		CanaryRunner:  canaries,
		Prompts:       canaries,
		Checkers:      c.checkers,
		PodTLS:        c.podTLS,
		APIReader:     mgr.GetAPIReader(),
		ImageVerifier: c.imageVerifier,
		ModelVerify:   c.modelVerify,
		Audit:         c.audit,
		Traffic:       traffic,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("ModelDeployment: %w", err)
	}
	// Pods the pod gate gave a model file check: record each run's outcome.
	if c.modelVerify != nil && c.audit != nil {
		if err := (&controller.GatedModelFilesReconciler{
			Client:      mgr.GetClient(),
			ModelVerify: c.modelVerify,
			Audit:       c.audit,
		}).SetupWithManager(mgr); err != nil {
			return fmt.Errorf("GatedModelFiles: %w", err)
		}
	}
	if err := (&controller.PausePoolReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
		PodTLS: c.podTLS,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("PausePool: %w", err)
	}
	return nil
}

// selfUsername returns the username the API server knows this process as.
func selfUsername(ctx context.Context, cfg *rest.Config) (string, error) {
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return "", err
	}
	review, err := cs.AuthenticationV1().SelfSubjectReviews().Create(ctx,
		&authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		return "", err
	}
	return review.Status.UserInfo.Username, nil
}

// auditRunnable writes the audit record in the background for as long as the
// manager runs, then ends the chain cleanly. It runs on every replica, not
// only the leader, so each process's chain is complete.
type auditRunnable struct{ rec *audit.Recorder }

func (a auditRunnable) Start(ctx context.Context) error {
	log := ctrl.Log.WithName("audit")
	a.rec.Run(ctx, audit.ManagerFlushInterval, func(err error) { log.Error(err, "writing the audit record") })
	closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.rec.Close(closeCtx); err != nil {
		log.Error(err, "closing the audit record; its last entries may be missing")
	}
	return nil
}

func (auditRunnable) NeedLeaderElection() bool { return false }

var _ manager.LeaderElectionRunnable = auditRunnable{}

// checkerList collects repeated --checker name=url flags.
type checkerList map[string]string

func (l *checkerList) String() string {
	if l == nil {
		return ""
	}
	return strings.Join(l.names(), ",")
}

func (l *checkerList) Set(v string) error {
	name, url, ok := strings.Cut(v, "=")
	if !ok || !controller.ValidCheckerName(name) || url == "" {
		return fmt.Errorf("want name=url with name a DNS label, got %q", v)
	}
	if *l == nil {
		*l = checkerList{}
	}
	if _, dup := (*l)[name]; dup {
		return fmt.Errorf("checker %q registered twice", name)
	}
	(*l)[name] = url
	return nil
}

func (l *checkerList) names() []string {
	if l == nil {
		return nil
	}
	out := make([]string, 0, len(*l))
	for n := range *l {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// open builds the registered checkers; caFile, if set, is the CA bundle for
// https checkers.
func (l *checkerList) open(caFile string) (map[string]controller.Checker, error) {
	var ca []byte
	if caFile != "" {
		var err error
		if ca, err = os.ReadFile(caFile); err != nil { // #nosec G304 -- operator-supplied path
			return nil, fmt.Errorf("reading --checker-ca: %w", err)
		}
	}
	out := map[string]controller.Checker{}
	for _, name := range l.names() {
		c, err := controller.NewHTTPChecker((*l)[name], ca)
		if err != nil {
			return nil, fmt.Errorf("checker %s: %w", name, err)
		}
		out[name] = c
		setupLog.Info("eval-gate checker registered", "name", name, "url", (*l)[name])
	}
	return out, nil
}

// setupPodGate registers the pod gate's webhooks and, with them, the
// controller that stamps enforced namespaces. Pods the manager creates are
// checked by the controller; the gate exempts exactly the manager's own
// identity.
func setupPodGate(mgr ctrl.Manager, imageVerifier controller.ImageVerifier,
	modelVerify *controller.ModelVerifyConfig, rec *audit.Recorder) error {
	self, err := selfUsername(context.Background(), mgr.GetConfig())
	if err != nil {
		return fmt.Errorf("looking up the manager's own identity: %w", err)
	}
	gate := &amphorawebhook.PodGate{
		Reader:        mgr.GetClient(),
		ImageVerifier: imageVerifier,
		ExemptUser:    self,
		ModelVerify:   modelVerify,
	}
	if rec != nil {
		gate.Audit = rec
	}
	if err := amphorawebhook.SetupPodGateWithManager(mgr, gate); err != nil {
		return fmt.Errorf("the pod gate webhooks: %w", err)
	}
	setupLog.Info("pod gate ready for namespaces labelled "+amphorawebhook.GateLabel+"="+
		amphorawebhook.GateEnforce, "exempt", self)
	// Only where the gate runs: the stamp says every later pod went through it.
	if err := (&controller.GatedNamespaceReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("the gated namespace controller: %w", err)
	}
	return setupExternalModels(mgr)
}

// setupExternalModels publishes the models of servers Amphora does not run
// (InferencePools in gated namespaces) for the gateway's access check, when
// the InferencePool API is installed. KServe's LLMInferenceService is read
// too when installed. Restart the manager after installing either.
func setupExternalModels(mgr ctrl.Manager) error {
	mapper := mgr.GetRESTMapper()
	pool := controller.InferencePoolGVK
	if _, err := mapper.RESTMapping(pool.GroupKind(), pool.Version); err != nil {
		if meta.IsNoMatchError(err) {
			setupLog.Info("InferencePool API not installed: no models of servers Amphora does not run are published")
			return nil
		}
		return fmt.Errorf("looking up the InferencePool API: %w", err)
	}
	ns, err := controller.OwnNamespace()
	if err != nil {
		setupLog.Info("not running in a pod: no models of servers Amphora does not run are published",
			"reason", err.Error())
		return nil
	}
	r := &controller.ExternalModelsReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Namespace: ns}
	kserve := schema.GroupKind{Group: controller.LLMInferenceServiceGroup, Kind: "LLMInferenceService"}
	if m, err := mapper.RESTMapping(kserve); err == nil {
		r.KServe = m.GroupVersionKind
	} else if !meta.IsNoMatchError(err) {
		return fmt.Errorf("looking up KServe's LLMInferenceService API: %w", err)
	}
	if err := r.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("the external models controller: %w", err)
	}
	setupLog.Info("publishing models of servers Amphora does not run", "configMap",
		ns+"/"+controller.ExternalModelsConfigMap, "kserve", r.KServe.Version)
	return nil
}
