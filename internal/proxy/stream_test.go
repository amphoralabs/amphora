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
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Regression: a model that began to answer the moment it had the request lost
// its connection now and then, and the caller got half a stream. Go's server
// closes a request's body when the answer begins, and the transport, still
// checking that the body had ended, took that for a failed upload.
func TestEarlyAnswersAreNotCutOff(t *testing.T) {
	const want = "first second"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "first ")
		w.(http.Flusher).Flush()
		time.Sleep(2 * time.Millisecond)
		_, _ = io.WriteString(w, "second")
	}))
	defer upstream.Close()
	reg := NewRegistry()
	reg.MarkWarm(Target{Model: benchModel, Tenant: tenantA, Upstream: upstream.URL})
	proxy := httptest.NewServer(NewHandler(reg, nil, Config{}, nil, slog.New(slog.DiscardHandler)))
	defer proxy.Close()
	c := newClient(nil)

	var cut atomic.Int64
	var wg sync.WaitGroup
	for range 64 {
		wg.Go(func() {
			for range 400 {
				req, err := http.NewRequest(http.MethodPost, proxy.URL, strings.NewReader(`{"stream":true}`))
				if err != nil {
					t.Error(err)
					return
				}
				req.Header.Set(ModelHeader, benchModel)
				resp, err := c.Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				body, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if err != nil || string(body) != want {
					cut.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if n := cut.Load(); n > 0 {
		t.Errorf("%d of %d answers were cut off", n, 64*400)
	}
}
