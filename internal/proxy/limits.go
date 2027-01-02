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
	"net"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/net/netutil"
)

// DefaultMaxConnections fits the memory limit the proxy ships with (512 MiB)
// together with a full audit queue; `make test-stress` checks the two at once.
const DefaultMaxConnections = 2000

const (
	// spareConnections are accepted beyond the limit so that readiness checks
	// and refusals still get through.
	spareConnections = 100
	// idleTimeout gives back connections that callers keep open unused.
	idleTimeout = 2 * time.Minute
	// maxHeaderBytes bounds a request's headers, which are read into memory
	// before the caller is identified. Envoy's default limit is 60 KiB.
	maxHeaderBytes = 64 << 10
)

// LimitConnections returns the listener for srv to serve on. While more than
// limit connections are open, each is closed after its next answer; a few
// beyond the limit are accepted, and further callers wait. It also bounds the
// headers of a request. It must be called before srv is used.
func LimitConnections(srv *http.Server, l net.Listener, limit int) net.Listener {
	var open atomic.Int64
	srv.IdleTimeout = idleTimeout
	srv.MaxHeaderBytes = maxHeaderBytes
	srv.ConnState = func(_ net.Conn, s http.ConnState) {
		switch s {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
	}
	next := srv.Handler
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if open.Load() > int64(limit) {
			w.Header().Set("Connection", "close")
		}
		next.ServeHTTP(w, r)
	})
	return netutil.LimitListener(l, limit+spareConnections)
}

// overloaded counts a request in, and refuses it when that makes more than
// MaxInFlight. The caller must defer h.inFlight.Add(-1).
func (h *Handler) overloaded(w http.ResponseWriter, r *http.Request, model, tenant string) bool {
	if n := h.inFlight.Add(1); h.cfg.MaxInFlight <= 0 || n <= int64(h.cfg.MaxInFlight) {
		return false
	}
	w.Header().Set("Retry-After", retryAfterSeconds)
	h.requestsTotal.WithLabelValues(deniedModelLabel, pathOverloaded).Inc()
	h.deny(w, r, model, tenant, pathOverloaded, http.StatusServiceUnavailable, "too many requests at the same time")
	return true
}

// cgroupMemoryMax holds the container's memory limit (cgroup v2).
const cgroupMemoryMax = "/sys/fs/cgroup/memory.max"

// ApplyMemoryLimit tells the Go runtime to collect garbage harder before the
// container's memory limit is reached, and returns the limit it set (0: none).
// GOMEMLIMIT, when set, wins.
func ApplyMemoryLimit() int64 {
	if os.Getenv("GOMEMLIMIT") != "" {
		return 0
	}
	data, err := os.ReadFile(cgroupMemoryMax)
	if err != nil {
		return 0
	}
	limit := memoryTarget(string(data))
	if limit > 0 {
		debug.SetMemoryLimit(limit)
	}
	return limit
}

// memoryTarget is 85% of a cgroup limit; the rest is for memory the runtime
// does not count. 0 when there is no limit ("max").
func memoryTarget(cgroup string) int64 {
	v, err := strconv.ParseInt(strings.TrimSpace(cgroup), 10, 64)
	if err != nil || v <= 0 {
		return 0
	}
	return v / 100 * 85
}
