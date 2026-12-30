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
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"
)

// Connection-pool sizing for upstream (model) connections. Go's default
// transport keeps only 2 idle connections per host, so a model serving more
// than 2 concurrent requests made the proxy close and reopen connections
// constantly: 20-46% of requests at concurrency 4-64 opened a new upstream
// connection (measured), each a full mutual-TLS handshake on the sidecar path.
// Idle connections to one model are bounded by the per-model deferral cap
// (DefaultMaxDeferredPerModel), so keep that many warm.
const (
	upstreamMaxIdlePerHost = 256
	upstreamMaxIdle        = 1024
	upstreamIdleTimeout    = 90 * time.Second
)

// upstreamSilenceLimit is how long the machine at the other end of an upstream
// connection may leave data or keep-alive probes unacknowledged before the
// connection is closed and its request fails. When a machine disappears,
// nothing closes its connections, and requests on them would wait for the
// operating system to give up (about 15 minutes on Linux). The other machine's
// kernel acknowledges, not the model server, so a slow answer is never cut off.
const upstreamSilenceLimit = 15 * time.Second

// upstreamDialer opens upstream connections that fail after upstreamSilenceLimit.
func upstreamDialer() *net.Dialer {
	return &net.Dialer{
		Timeout: 10 * time.Second,
		KeepAliveConfig: net.KeepAliveConfig{
			Enable: true, Idle: upstreamSilenceLimit / 3, Interval: upstreamSilenceLimit / 3, Count: 2,
		},
		Control: limitUnacknowledged(upstreamSilenceLimit),
	}
}

// newUpstreamTransport returns a transport tuned for a reverse proxy in front
// of a handful of long-lived model servers. tlsCfg is nil for plaintext.
func newUpstreamTransport(tlsCfg *tls.Config) *http.Transport {
	return &http.Transport{
		DialContext:         upstreamDialer().DialContext,
		TLSClientConfig:     tlsCfg,
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConns:        upstreamMaxIdle,
		MaxIdleConnsPerHost: upstreamMaxIdlePerHost,
		IdleConnTimeout:     upstreamIdleTimeout,
		// A proxy forwards bytes untouched: do not let the transport add
		// Accept-Encoding and decompress model output on its own.
		DisableCompression: true,
	}
}

// UpstreamTLS holds the proxy's credentials for connecting to model pods
// fronted by the TLS sidecar. The client certificate is re-read on
// each new connection, so cert-manager renewal needs no restart; the CA
// bundle is read when a pod's transport is created, which follows pod churn.
type UpstreamTLS struct {
	CertFile string
	KeyFile  string
	CAFile   string
}

// transport returns an HTTP transport that presents the proxy's client
// certificate and verifies the pod's certificate against the CA, requiring
// serverName. A nil receiver means no credentials are configured, which is
// reported as an error so an https upstream is never reached insecurely.
func (u *UpstreamTLS) transport(serverName string) (*http.Transport, error) {
	if u == nil {
		return nil, errors.New("https upstream but no upstream TLS credentials are configured")
	}
	if serverName == "" {
		return nil, errors.New("https upstream has no TLS server name to verify")
	}
	pem, err := os.ReadFile(u.CAFile) // #nosec G304 -- operator-supplied path
	if err != nil {
		return nil, fmt.Errorf("reading upstream CA bundle: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("upstream CA bundle %s contains no valid certificates", u.CAFile)
	}
	return newUpstreamTransport(&tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    pool,
		ServerName: serverName,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			pair, err := tls.LoadX509KeyPair(u.CertFile, u.KeyFile)
			if err != nil {
				return nil, fmt.Errorf("loading proxy client certificate: %w", err)
			}
			return &pair, nil
		},
	}), nil
}
