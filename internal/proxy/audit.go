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
	"errors"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/amphoralabs/amphora/internal/audit"
)

// AccessRecorder receives the proxy's access decisions for the audit record
// (internal/audit). *audit.Recorder implements it.
type AccessRecorder interface {
	// Record queues an entry; it fails only when the queue is full or closed.
	Record(ev audit.Event) error
	// Unwritten reports how many entries are queued and when the oldest was
	// recorded.
	Unwritten() (int, time.Time)
}

// DefaultAuditMaxUnwritten is Config.AuditMaxUnwritten when unset.
const DefaultAuditMaxUnwritten = 5 * time.Minute

const (
	auditKindAccess = audit.KindAccess
	decisionAllow   = "allow"
	decisionDeny    = "deny"

	// pathAuditUnavailable labels requests refused because they could not be
	// recorded.
	pathAuditUnavailable = "audit_unavailable"

	// auditFieldMax caps client-supplied strings copied into an entry.
	auditFieldMax = 256
)

var errAuditBacklog = errors.New("audit entries have not been written for too long")

// accessEvent describes one request decision. It holds metadata only: never
// the request body, query string or headers other than the routing ones.
func (h *Handler) accessEvent(r *http.Request, model, tenant, decision, reason string, status int) audit.Event {
	tenantSource := audit.TenantSourceAsserted
	gateway := ""
	switch {
	case len(h.cfg.ExtAuthzGateways) > 0:
		tenantSource = audit.TenantSourceGatewayCertificate
		if source, ok := r.Context().Value(tenantSourceKey{}).(string); ok {
			tenantSource = source // a bearer token the check verified
		}
		gateway, _ = clientIdentity(r)
	case r.Context().Value(tenantSourceKey{}) != nil:
		tenantSource, _ = r.Context().Value(tenantSourceKey{}).(string)
	case h.cfg.RequireClientIdentity:
		tenantSource = audit.TenantSourceCertificate
	}
	ev := audit.Event{
		Kind:     auditKindAccess,
		Subject:  clip(model),
		Actor:    clip(tenant),
		Decision: decision,
		Reason:   reason,
		Details: map[string]string{
			"method": clip(r.Method),
			"path":   clip(r.URL.Path),
			"client": clientIP(r),
			// Whether Actor is a verified certificate or token identity,
			// or only the client's X-Amphora-Tenant header.
			audit.DetailTenantSource: tenantSource,
		},
	}
	if gateway != "" {
		ev.Details[audit.DetailGateway] = clip(gateway)
	}
	if pools, ok := r.Context().Value(poolsKey{}).(string); ok {
		ev.Details[audit.DetailPools] = clip(pools)
	}
	if status != 0 {
		ev.Details[audit.DetailStatus] = strconv.Itoa(status)
	}
	return ev
}

func clip(s string) string {
	if len(s) > auditFieldMax {
		return s[:auditFieldMax]
	}
	return s
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return clip(r.RemoteAddr)
	}
	return host
}

// recordDenied adds a refused request to the audit record. A refusal never
// waits on the record: if the entry cannot be queued it is counted and the
// refusal stands.
func (h *Handler) recordDenied(r *http.Request, model, tenant, reason string, status int) {
	if h.cfg.Audit == nil {
		return
	}
	if err := h.cfg.Audit.Record(h.accessEvent(r, model, tenant, decisionDeny, reason, status)); err != nil {
		h.auditFailures.WithLabelValues(decisionDeny).Inc()
	}
}

// deny refuses the request with status and records the refusal.
func (h *Handler) deny(w http.ResponseWriter, r *http.Request, model, tenant, reason string, status int, msg string) {
	h.recordDenied(r, model, tenant, reason, status)
	http.Error(w, msg, status)
}

// admit records that the request is about to be forwarded. It returns false,
// having answered 503, when the request must not be served because it cannot
// be recorded: the entry was refused (queue full) or entries have gone
// unwritten for longer than AuditMaxUnwritten. With AuditFailOpen the request
// is served anyway and the gap is counted (serve and alarm).
func (h *Handler) admit(w http.ResponseWriter, r *http.Request, model, tenant, reason string) bool {
	if h.cfg.Audit == nil {
		return true
	}
	err := errAuditBacklog
	if n, oldest := h.cfg.Audit.Unwritten(); n == 0 || time.Since(oldest) <= h.cfg.AuditMaxUnwritten {
		err = h.cfg.Audit.Record(h.accessEvent(r, model, tenant, decisionAllow, reason, 0))
	}
	if err == nil {
		h.auditDegraded.Set(0)
		return true
	}
	h.auditDegraded.Set(1)
	h.auditFailures.WithLabelValues(decisionAllow).Inc()
	if h.cfg.AuditFailOpen {
		h.auditUnrecorded.Inc()
		if h.auditWarn.allow(time.Now()) {
			h.logger.Error("serving requests that are not in the audit record (audit fail-open)", "error", err.Error())
		}
		return true
	}
	if h.auditWarn.allow(time.Now()) {
		h.logger.Error("refusing requests: they cannot be added to the audit record", "error", err.Error())
	}
	h.requestsTotal.WithLabelValues(model, pathAuditUnavailable).Inc()
	w.Header().Set("Retry-After", retryAfterSeconds)
	h.deny(w, r, model, tenant, pathAuditUnavailable, http.StatusServiceUnavailable, "audit record unavailable")
	return false
}

// logLimiter allows one log line per interval, so an outage hit by every
// request does not flood the log.
type logLimiter struct {
	mu   sync.Mutex
	last time.Time
}

const auditLogInterval = 30 * time.Second

func (l *logLimiter) allow(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.last) < auditLogInterval {
		return false
	}
	l.last = now
	return true
}
