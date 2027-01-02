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

// Package stress loads the proxy's container image, held to the CPU and memory
// limits it ships with, until something gives. Run with `make test-stress`
// (Linux and Docker).
package stress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/amphoralabs/amphora/internal/audit"
	"github.com/amphoralabs/amphora/internal/proxy"
	"github.com/amphoralabs/amphora/internal/testpki"
)

const (
	// The limits in config/proxy/proxy.yaml.
	cpuLimit    = "1"
	memoryLimit = 512 << 20

	tenant = "team-a"
	model  = "team-a/llm"
	bucket = "audit"

	holdPath = "/hold" // the test's model server keeps these answers open

	s3User = "amphora"
	s3Pass = "stress-test-only"
)

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func eventually(t *testing.T, within time.Duration, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(within); !ok(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not within %s: %s", within, what)
		}
	}
}

// bed is one proxy container, its audit bucket and the caller's side.
type bed struct {
	url, proxyID, minioID string
	healthURL             string
	client                *http.Client
	store                 *audit.ObjectLockStore
	key                   ed25519.PublicKey
}

// newBed starts MinIO and the proxy (client certificates and the audit record
// on, as in a secured install) in front of upstream.
func newBed(t *testing.T, upstream string) *bed {
	t.Helper()
	image, minioImage := os.Getenv("STRESS_PROXY_IMAGE"), os.Getenv("MINIO_IMAGE")
	if image == "" || minioImage == "" {
		t.Skip("STRESS_PROXY_IMAGE and MINIO_IMAGE are not set (make test-stress)")
	}
	b := &bed{}
	dir := t.TempDir()

	s3 := "127.0.0.1:" + strconv.Itoa(freePort(t))
	b.minioID = docker(t, "run", "-d", "--quiet", "--network=host",
		"-e", "MINIO_ROOT_USER="+s3User, "-e", "MINIO_ROOT_PASSWORD="+s3Pass,
		minioImage, "server", "--address", s3, "/data")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", b.minioID).Run() })
	raw, err := minio.New(s3, &minio.Options{Creds: credentials.NewStaticV4(s3User, s3Pass, "")})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, time.Minute, "the audit bucket", func() bool {
		return raw.MakeBucket(context.Background(), bucket, minio.MakeBucketOptions{ObjectLocking: true}) == nil
	})
	t.Setenv("AWS_ACCESS_KEY_ID", s3User)
	t.Setenv("AWS_SECRET_ACCESS_KEY", s3Pass)
	b.store, err = audit.NewObjectLockStore(context.Background(),
		audit.ObjectLockConfig{Endpoint: s3, Bucket: bucket, Region: "us-east-1", Insecure: true, Retention: 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}

	ca := testpki.New(t, "stress-ca")
	cert, key := ca.Issue(t, "proxy.test", x509.ExtKeyUsageServerAuth, "proxy.test")
	files := ca.WriteFiles(t, cert, key)
	priv, pub, err := audit.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if b.key, err = audit.ParsePublicKey(pub); err != nil {
		t.Fatal(err)
	}
	for name, from := range map[string]string{"tls.crt": files.Cert, "tls.key": files.Key, "ca.crt": files.CA} {
		data, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		writeReadable(t, filepath.Join(dir, name), data)
	}
	writeReadable(t, filepath.Join(dir, "audit.key"), priv)
	if err := os.Chmod(dir, 0o755); err != nil { // #nosec G302 -- throwaway keys, read by the container's user
		t.Fatal(err)
	}

	addr := "127.0.0.1:" + strconv.Itoa(freePort(t))
	b.url = "https://" + addr
	health := "127.0.0.1:" + strconv.Itoa(freePort(t))
	b.healthURL = "https://" + health + "/healthz"
	mem := strconv.Itoa(memoryLimit)
	b.proxyID = docker(t, "run", "-d", "--quiet", "--network=host", "--read-only",
		"--cpus="+cpuLimit, "--memory="+mem, "--memory-swap="+mem,
		"-v", dir+":/pki:ro", "-e", "AWS_ACCESS_KEY_ID="+s3User, "-e", "AWS_SECRET_ACCESS_KEY="+s3Pass, image,
		"-addr="+addr, "-health-addr="+health, "-enable-admin-endpoints",
		"-tls-cert=/pki/tls.crt", "-tls-key=/pki/tls.key", "-tls-client-ca=/pki/ca.crt",
		"-audit-signing-key=/pki/audit.key", "-audit-s3-endpoint="+s3, "-audit-s3-bucket="+bucket,
		"-audit-s3-region=us-east-1", "-audit-s3-insecure", "-audit-retention=24h")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", b.proxyID).Run() })

	ccert, ckey := ca.Issue(t, tenant, x509.ExtKeyUsageClientAuth)
	pair, err := tls.X509KeyPair(ccert, ckey)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	caPEM, err := os.ReadFile(files.CA)
	if err != nil || !roots.AppendCertsFromPEM(caPEM) {
		t.Fatalf("reading the test CA: %v", err)
	}
	b.client = &http.Client{Timeout: 2 * time.Minute, Transport: &http.Transport{
		TLSClientConfig:     &tls.Config{RootCAs: roots, ServerName: "proxy.test", Certificates: []tls.Certificate{pair}},
		MaxIdleConnsPerHost: 20000,
	}}
	warm := fmt.Sprintf(`{"model":%q,"tenant":%q,"upstream":%q}`, model, tenant, upstream)
	eventually(t, 30*time.Second, "the proxy's model", func() bool {
		resp, err := b.client.Post(b.url+"/admin/warm", "application/json", strings.NewReader(warm))
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusNoContent
	})
	return b
}

func writeReadable(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil { // #nosec G306 -- throwaway keys, read by the container's user
		t.Fatal(err)
	}
}

// alive fails the test if the proxy's container has stopped.
func (b *bed) alive(t *testing.T) bool {
	t.Helper()
	state := docker(t, "inspect", "-f", "{{.State.Running}} {{.State.OOMKilled}} {{.State.ExitCode}}", b.proxyID)
	if state == "true false 0" {
		return true
	}
	t.Errorf("the proxy died (running, out of memory, exit code): %s", state)
	return false
}

// memory is the container's memory use in MiB, without the page cache.
func (b *bed) memory(t *testing.T) int {
	t.Helper()
	out := docker(t, "stats", "--no-stream", "--format", "{{.MemUsage}}", b.proxyID)
	v, unit := 0.0, ""
	_, _ = fmt.Sscanf(strings.Fields(out)[0], "%f%s", &v, &unit)
	if unit == "GiB" {
		v *= 1024
	}
	return int(v)
}

func (b *bed) get(path string) (int, error) {
	req, err := http.NewRequest(http.MethodGet, b.url+path, http.NoBody)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Amphora-Model", model)
	resp, err := b.client.Do(req)
	if err != nil {
		return 0, err
	}
	_, err = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, errors.Join(err, resp.Body.Close())
}

// result counts what callers saw.
type result struct {
	mu      sync.Mutex
	codes   map[int]int
	errs    int
	lastErr error
	took    []time.Duration
}

func (r *result) quantile(q float64) time.Duration {
	if len(r.took) == 0 {
		return 0
	}
	return r.took[int(float64(len(r.took)-1)*q)].Round(100 * time.Microsecond)
}

// drive has conc callers send requests one after another until stop says so.
func (b *bed) drive(conc int, path string, stop func() bool) *result {
	r := &result{codes: map[int]int{}}
	var wg sync.WaitGroup
	for range conc {
		wg.Go(func() {
			codes, errs, took := map[int]int{}, 0, []time.Duration(nil)
			var last error
			for !stop() && errs < 10 {
				start := time.Now()
				code, err := b.get(path)
				if err != nil {
					errs, last = errs+1, err
					continue
				}
				codes[code]++
				took = append(took, time.Since(start))
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			for c, n := range codes {
				r.codes[c] += n
			}
			r.errs += errs
			if last != nil {
				r.lastErr = last
			}
			r.took = append(r.took, took...)
		})
	}
	wg.Wait()
	sort.Slice(r.took, func(i, j int) bool { return r.took[i] < r.took[j] })
	return r
}

func forTime(d time.Duration) func() bool {
	end := time.Now().Add(d)
	return func() bool { return time.Now().After(end) }
}

// TestAuditStorageOutage stops the audit store under traffic. The proxy must
// answer until its queue is full, then refuse, stay alive, and once the store
// is back the record must hold every request it answered. The last case does
// it with nearly as many streams open as the proxy serves.
func TestAuditStorageOutage(t *testing.T) {
	longest := "/" + strings.Repeat("x", 300) // entries clip a path at 256 bytes
	for _, tc := range []struct {
		name, path string
		streams    int
	}{
		{"short paths", "/v1/chat/completions", 0},
		{"longest paths", longest, 0},
		{"longest paths and open streams", longest, proxy.DefaultMaxConnections - 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.path
			var reached, open atomic.Int64
			released := make(chan struct{})
			release := sync.OnceFunc(func() { close(released) })
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reached.Add(1)
				if r.URL.Path == holdPath {
					_, _ = io.WriteString(w, "begin")
					w.(http.Flusher).Flush()
					open.Add(1)
					<-released
				}
				_, _ = io.WriteString(w, "ok")
			}))
			defer up.Close()
			defer release()
			b := newBed(t, up.URL)
			var streams sync.WaitGroup
			var broken atomic.Int64
			for range tc.streams {
				streams.Go(func() {
					if code, err := b.get(holdPath); err != nil || code != http.StatusOK {
						broken.Add(1)
					}
				})
			}
			eventually(t, 30*time.Second, "every stream open", func() bool { return open.Load() == int64(tc.streams) })
			before := b.drive(32, path, forTime(2*time.Second))
			t.Logf("before: %v, %d errors, %d MiB", before.codes, before.errs, b.memory(t))

			docker(t, "pause", b.minioID)
			var refused atomic.Bool
			peak := 0
			watchDone, stopWatch := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(watchDone)
				for {
					select {
					case <-stopWatch:
						return
					default:
						peak = max(peak, b.memory(t))
					}
				}
			}()
			limit := forTime(90 * time.Second)
			start := time.Now()
			down := b.drive(64, path, func() bool {
				if !refused.Load() {
					if code, err := b.get(path); err == nil && code == http.StatusServiceUnavailable {
						refused.Store(true)
					} else if err == nil && code == http.StatusOK {
						before.add(code)
					}
				}
				return refused.Load() || limit()
			})
			t.Logf("store down: %v, %d errors (%v) in %s", down.codes, down.errs, down.lastErr,
				time.Since(start).Round(time.Second))
			if !refused.Load() {
				t.Error("the proxy never refused a request")
			}
			// Callers keep trying.
			after := b.drive(64, path, forTime(10*time.Second))
			close(stopWatch)
			<-watchDone
			t.Logf("queue full: %v, %d errors (%v); most memory %d MiB", after.codes, after.errs, after.lastErr, peak)
			release()
			streams.Wait()
			if broken.Load() > 0 {
				t.Errorf("%d of %d open streams broke", broken.Load(), tc.streams)
			}
			docker(t, "unpause", b.minioID)
			if !b.alive(t) {
				t.Log(docker(t, "logs", "--tail=5", b.proxyID))
				return
			}
			eventually(t, 2*time.Minute, "requests answered again", func() bool {
				code, err := b.get(path)
				if err == nil && code == http.StatusOK {
					before.add(code)
				}
				return err == nil && code == http.StatusOK
			})
			docker(t, "stop", "--time=30", b.proxyID)
			if state := docker(t, "inspect", "-f", "{{.State.OOMKilled}} {{.State.ExitCode}}", b.proxyID); state != "false 0" {
				t.Errorf("the proxy did not stop cleanly (out of memory, exit code): %s", state)
			}
			allowed := 0
			rep, err := audit.VerifyEach(context.Background(), b.store, []ed25519.PublicKey{b.key}, func(e audit.Entry) {
				if e.Kind == audit.KindAccess && e.Decision == "allow" {
					allowed++
				}
			})
			if err != nil || !rep.OK() {
				t.Errorf("the audit record does not verify: %v %+v", err, rep)
			}
			answered := before.codes[http.StatusOK] + down.codes[http.StatusOK] + after.codes[http.StatusOK]
			t.Logf("answered %d, reached the model %d, recorded %d", answered, reached.Load(), allowed)
			if int64(allowed) < reached.Load() {
				t.Errorf("%d requests reached the model, only %d are in the audit record", reached.Load(), allowed)
			}
		})
	}
}

func (r *result) add(code int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.codes[code]++
}

// TestRisingLoad adds callers step by step. More callers than the proxy can
// serve may wait longer, and beyond its limit get 503; no connection may break.
func TestRisingLoad(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer up.Close()
	b := newBed(t, up.URL)
	const step = 5 * time.Second
	for _, conc := range []int{1, 8, 32, 128, 512, 2000, 4000} {
		r := b.drive(conc, "/v1/chat/completions", forTime(step))
		t.Logf("%4d callers: %6.0f requests/s, p50 %s, p99 %s, %v, %d errors (%v), %d MiB", conc,
			float64(len(r.took))/step.Seconds(), r.quantile(0.5), r.quantile(0.99), r.codes, r.errs, r.lastErr, b.memory(t))
		ok := r.codes[http.StatusOK]
		if conc > proxy.DefaultMaxConnections {
			ok += r.codes[http.StatusServiceUnavailable]
		}
		if r.errs > 0 || len(r.took) != ok || r.codes[http.StatusOK] == 0 {
			t.Errorf("%d callers: not every request was answered as it should be", conc)
		}
		if !b.alive(t) {
			return
		}
	}
}

// TestManyStreams holds streamed answers open at the same time, as chat does.
func TestManyStreams(t *testing.T) {
	const chunks = 20
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // as a model server does before it answers
		f := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		for i := range chunks {
			_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"token %d\"}}]}\n\n", i)
			f.Flush()
			select {
			case <-time.After(500 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer up.Close()
	b := newBed(t, up.URL)
	for _, n := range []int{500, 1000, 2000, 4000} {
		var complete, refused, broken atomic.Int64
		var lastErr atomic.Value
		var wg sync.WaitGroup
		start := time.Now()
		for i := range n {
			wg.Go(func() {
				time.Sleep(time.Duration(i) * 3 * time.Second / time.Duration(n)) // callers arrive over 3 s
				err := b.stream(chunks)
				if errors.Is(err, errRefused) {
					refused.Add(1)
					return
				}
				if err != nil {
					broken.Add(1)
					lastErr.Store(err.Error())
					return
				}
				complete.Add(1)
			})
		}
		time.Sleep(6 * time.Second)
		mem := b.memory(t)
		wg.Wait()
		t.Logf("%5d streams at once: %d complete, %d refused, %d broken (%v), %d MiB, %s", n,
			complete.Load(), refused.Load(), broken.Load(), lastErr.Load(), mem,
			time.Since(start).Round(100*time.Millisecond))
		if broken.Load() > 0 {
			t.Errorf("%d of %d streams broke; the proxy says: %s", broken.Load(), n, b.complaints(t))
		}
		if n <= proxy.DefaultMaxConnections && refused.Load() > 0 {
			t.Errorf("%d streams: %d refused below the limit", n, refused.Load())
		}
		if !b.alive(t) {
			return
		}
	}
}

// TestAlivePastFullConnections has a caller that never identifies itself take
// every connection. The liveness check must still be answered, or Kubernetes
// would restart the proxy; once the caller is gone, requests are served again.
func TestAlivePastFullConnections(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer up.Close()
	b := newBed(t, up.URL)
	anonymous := b.client.Transport.(*http.Transport).TLSClientConfig.Clone()
	anonymous.Certificates = nil
	addr := strings.TrimPrefix(b.url, "https://")
	quick := &http.Client{Timeout: 2 * time.Second,
		Transport: &http.Transport{TLSClientConfig: anonymous, DisableKeepAlives: true}}
	check := func(url string) error {
		resp, err := quick.Get(url)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("status %d", resp.StatusCode)
		}
		return nil
	}

	// Up to the limit a connection stays open after its answer (401) ...
	held := make([]net.Conn, proxy.DefaultMaxConnections+300)
	var wg sync.WaitGroup
	for i := range proxy.DefaultMaxConnections {
		wg.Go(func() {
			time.Sleep(time.Duration(i) * time.Millisecond)
			c, err := tls.Dial("tcp", addr, anonymous)
			if err != nil {
				t.Errorf("connection %d: %v", i, err)
				return
			}
			held[i] = c
			_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: proxy.test\r\n\r\n")
			if _, err := c.Read(make([]byte, 512)); err != nil {
				t.Errorf("connection %d: %v", i, err)
			}
		})
	}
	wg.Wait()
	// ... and the places beyond it go to connections that say nothing.
	for i := proxy.DefaultMaxConnections; i < len(held); i++ {
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			break // the kernel's queue is full too
		}
		held[i] = c
	}
	if err := check(b.url + "/healthz"); err == nil {
		t.Error("the proxy still takes connections: this test did not fill it")
	}
	if err := check(b.healthURL); err != nil {
		t.Errorf("liveness check with every connection taken: %v", err)
	}
	t.Logf("every connection taken: %d MiB", b.memory(t))
	for _, c := range held {
		if c != nil {
			_ = c.Close()
		}
	}
	eventually(t, 30*time.Second, "requests served again", func() bool {
		code, err := b.get("/v1/models")
		return err == nil && code == http.StatusOK
	})
	b.alive(t)
}

// TestAliveWithHugeHeaders has callers that never identify themselves send
// request headers that do not end, on every connection at once.
func TestAliveWithHugeHeaders(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer up.Close()
	b := newBed(t, up.URL)
	anonymous := b.client.Transport.(*http.Transport).TLSClientConfig.Clone()
	anonymous.Certificates = nil
	header := []byte("GET / HTTP/1.1\r\nHost: proxy.test\r\nX-Long: " + strings.Repeat("x", 1<<20))
	stop := forTime(15 * time.Second)
	var wg sync.WaitGroup
	for range proxy.DefaultMaxConnections {
		wg.Go(func() {
			for !stop() {
				c, err := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp",
					strings.TrimPrefix(b.url, "https://"), anonymous)
				if err != nil {
					time.Sleep(100 * time.Millisecond)
					continue
				}
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))
				_, _ = c.Write(header)
				_, _ = c.Read(make([]byte, 512)) // until the proxy gives up on it
				_ = c.Close()
			}
		})
	}
	peak := 0
	for !stop() {
		peak = max(peak, b.memory(t))
	}
	wg.Wait()
	t.Logf("most memory %d MiB", peak)
	if !b.alive(t) {
		return
	}
	eventually(t, 30*time.Second, "requests served again", func() bool {
		code, err := b.get("/v1/models")
		return err == nil && code == http.StatusOK
	})
}

// complaints are the proxy's log lines that are not its ordinary JSON ones.
func (b *bed) complaints(t *testing.T) string {
	t.Helper()
	var out []string
	for line := range strings.Lines(docker(t, "logs", b.proxyID)) {
		if !strings.HasPrefix(line, "{") && !strings.HasPrefix(line, "\t") && !strings.HasPrefix(line, ">") && len(out) < 10 {
			out = append(out, line)
		}
	}
	return strings.Join(out, "")
}

var errRefused = errors.New("refused with 503")

func (b *bed) stream(chunks int) error {
	req, err := http.NewRequest(http.MethodPost, b.url+"/v1/chat/completions", bytes.NewBufferString(`{"stream":true}`))
	if err != nil {
		return err
	}
	req.Header.Set("X-Amphora-Model", model)
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get("Retry-After") != "" {
		return errRefused
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	got, done := 0, false
	s := bufio.NewScanner(resp.Body)
	for s.Scan() {
		switch line := s.Text(); {
		case line == "data: [DONE]":
			done = true
		case strings.Contains(line, fmt.Sprintf("token %d\"", got)):
			got++
		}
	}
	if s.Err() != nil || got != chunks || !done {
		return fmt.Errorf("%d of %d parts, end seen: %t: %w", got, chunks, done, s.Err())
	}
	return nil
}
