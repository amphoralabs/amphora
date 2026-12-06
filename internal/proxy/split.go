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
	"math/rand/v2"
	"net/http"

	"github.com/ramin-fazli/amphora/internal/controller"
)

// choose picks where one request for t goes: to t.Next for t.NextWeight
// percent of requests (a rollout in progress), otherwise to t itself. It
// returns the version label the request is counted under.
func choose(t Target) (Target, string) {
	if t.Next != nil && t.NextWeight > 0 && rand.IntN(100) < t.NextWeight { //nolint:gosec // traffic split, not security
		return *t.Next, controller.ProxyVersionNext
	}
	return t, controller.ProxyVersionCurrent
}

// outcome is the label a forwarded request is counted under: an answer
// with a 5xx status (including the proxy's own 502 when the upstream
// cannot be reached) is an error.
func outcome(status int) string {
	if status >= http.StatusInternalServerError {
		return controller.ProxyOutcomeError
	}
	return controller.ProxyOutcomeOK
}

// statusRecorder remembers the status written through it.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController (flushing, hijacking) reach the
// underlying writer.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// code is the status the client got; a request the upstream never
// answered (the client went away) counts as an error.
func (s *statusRecorder) code() int {
	if s.status == 0 {
		return http.StatusBadGateway
	}
	return s.status
}
