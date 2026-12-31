// Command stubmodel is a stand-in "model server" for e2e tests: GPU-less, it
// serves 200 on /health (what the eval gate probes), answers
// POST /v1/completions deterministically ("2+2=" -> "4", or "5" with
// STUB_WRONG_ANSWERS set; anything else -> "unknown") so canary matching can be tested, and echoes the AMPHORA_MODEL
// env var on every other path, so tests can prove which model identity
// reached the container and that traffic was routed to it. GET
// /dial?addr=<ip:port> opens a TCP connection to addr and reports "open" or
// "blocked", standing in for a model that tries to connect out. POST
// /v1/cases and /v1/verdict make it an eval-gate checker too: it asks
// "2+2=" and passes an answer of "4", unless the deployment's name contains
// "refuse".
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

func main() {
	model := os.Getenv("AMPHORA_MODEL")
	wrongAnswers := os.Getenv("STUB_WRONG_ANSWERS") != ""
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/v1/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Prompt string `json:"prompt"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		answer := "unknown"
		if req.Prompt == "2+2=" {
			answer = "4"
			if wrongAnswers {
				answer = "5"
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]string{{"text": " " + answer}}})
	})
	// 204 when the request carried no Authorization header, 400 when it did:
	// the gateway suite checks that a caller's token never reaches the model.
	mux.HandleFunc("/v1/authorization", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			http.Error(w, "the model server received the caller's credential", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/dial", func(w http.ResponseWriter, r *http.Request) {
		conn, err := net.DialTimeout("tcp", r.URL.Query().Get("addr"), 3*time.Second)
		if err != nil {
			_, _ = fmt.Fprintln(w, "blocked")
			return
		}
		_ = conn.Close()
		_, _ = fmt.Fprintln(w, "open")
	})
	mux.HandleFunc("POST /v1/cases", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"cases":[{"id":"sum","prompt":"2+2=","max_tokens":4}]}`)
	})
	mux.HandleFunc("POST /v1/verdict", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Deployment struct {
				Name string `json:"name"`
			} `json:"deployment"`
			Answers []struct {
				ID     string `json:"id"`
				Answer string `json:"answer"`
			} `json:"answers"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if len(req.Answers) != 1 {
			http.Error(w, "want one answer", http.StatusBadRequest)
			return
		}
		got := strings.TrimSpace(req.Answers[0].Answer)
		passed := got == "4" && !strings.Contains(req.Deployment.Name, "refuse")
		_ = json.NewEncoder(w).Encode(map[string]any{"passed": passed, "summary": fmt.Sprintf("answered %q", got)})
	})
	// An answer that takes a while, as a real model's does, naming the pod.
	mux.HandleFunc("/slow", func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(3 * time.Second)
		host, _ := os.Hostname()
		_, _ = fmt.Fprintln(w, host)
	})
	// A build with FAIL_REQUESTS passes the eval gate (/health and
	// /v1/completions answer) but fails every other request: a bad release
	// only real traffic reveals.
	failRequests := os.Getenv("STUB_FAIL_REQUESTS") != ""
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		if failRequests {
			http.Error(w, "stub failure", http.StatusInternalServerError)
			return
		}
		_, _ = fmt.Fprintf(w, "model=%s\n", model)
	})
	srv := &http.Server{Addr: ":8000", Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
