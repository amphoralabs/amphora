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
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ms "github.com/amphoralabs/amphora/internal/modelverify/modelsigntest"
)

const (
	weights      = "model.safetensors"
	flagModelDir = "-model-dir"
	flagSig      = "-signature"
	flagKey      = "-public-key"
	flagKeyEnv   = "-public-key-env"
)

var tensorBytes = ms.Safetensors("tensor bytes")

func TestRun(t *testing.T) {
	key := ms.NewKey(t)
	other := ms.NewKey(t)
	files := map[string]string{weights: tensorBytes, "config.json": "{}"}
	signed := ms.WriteFiles(t, files)
	sig := ms.SignDir(t, key, "tiny", signed)

	tampered := ms.WriteFiles(t, map[string]string{weights: "evil", "config.json": "{}"})

	aux := t.TempDir()
	write := func(name string, data []byte) string {
		p := filepath.Join(aux, name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	keyFile := write("model.pub", key.PublicPEM)
	otherKeyFile := write("other.pub", other.PublicPEM)
	sigFile := write("model.sig", sig)

	for _, tc := range []struct {
		name       string
		args       []string
		wantCode   int
		wantResult string
	}{
		{"verified", []string{flagModelDir, signed, flagSig, sigFile, flagKey, keyFile},
			exitVerified, resultVerified},
		{"tampered files refused", []string{flagModelDir, tampered, flagSig, sigFile, flagKey, keyFile},
			exitRefused, resultRefused},
		{"untrusted key refused", []string{flagModelDir, signed, flagSig, sigFile, flagKey, otherKeyFile},
			exitRefused, resultRefused},
		{"missing signature is an error", []string{flagModelDir, signed, flagSig,
			filepath.Join(aux, "absent.sig"), flagKey, keyFile}, exitError, resultError},
		{"missing flags", []string{flagModelDir, signed}, exitError, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), tc.args, &stdout, &stderr)
			if code != tc.wantCode {
				t.Fatalf("exit %d, want %d; stderr: %s", code, tc.wantCode, stderr.String())
			}
			if tc.wantResult == "" {
				return
			}
			out := stderr.Bytes()
			if code == exitVerified {
				out = stdout.Bytes()
			}
			var rep report
			if err := json.Unmarshal(out, &rep); err != nil {
				t.Fatalf("output %q is not one JSON report: %v", out, err)
			}
			if rep.Result != tc.wantResult {
				t.Fatalf("result %q, want %q (%+v)", rep.Result, tc.wantResult, rep)
			}
			if code == exitVerified && (rep.Model != "tiny" || rep.Files != len(files) || rep.Digest == "") {
				t.Fatalf("report %+v lacks the verified model's name, file count or digest", rep)
			}
		})
	}
}

func TestRunKeyFromEnvAndTerminationLog(t *testing.T) {
	key := ms.NewKey(t)
	signed := ms.WriteFiles(t, map[string]string{weights: tensorBytes})
	aux := t.TempDir()
	sigFile := filepath.Join(aux, "model.sig")
	if err := os.WriteFile(sigFile, ms.SignDir(t, key, "tiny", signed), 0o600); err != nil {
		t.Fatal(err)
	}
	termLog := filepath.Join(aux, "termination-log")
	const env = "MODELVERIFY_TEST_KEY"
	t.Setenv(env, string(key.PublicPEM))

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{flagModelDir, signed, flagSig, sigFile,
		flagKeyEnv, env, "-termination-log", termLog}, &stdout, &stderr)
	if code != exitVerified {
		t.Fatalf("exit %d, want %d; stderr: %s", code, exitVerified, stderr.String())
	}
	written, err := os.ReadFile(termLog)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(written, stdout.Bytes()) {
		t.Fatalf("termination log %q differs from the report %q", written, stdout.String())
	}

	t.Setenv(env, "")
	if code := run(context.Background(), []string{flagModelDir, signed, flagSig, sigFile, flagKeyEnv, env},
		&stdout, &stderr); code != exitError {
		t.Fatalf("empty key variable: exit %d, want %d", code, exitError)
	}
	if code := run(context.Background(), []string{flagModelDir, signed, flagSig, sigFile, flagKeyEnv, env,
		flagKey, sigFile}, &stdout, &stderr); code != exitError {
		t.Fatalf("both key flags: exit %d, want %d", code, exitError)
	}
}

// TestRunPolicyFromEnv uses the reference tool's certificate signature and
// the JSON policy the manager hands to the verification step.
func TestRunPolicyFromEnv(t *testing.T) {
	const env = "MODELVERIFY_TEST_POLICY"
	ref := "../../internal/modelverify/testdata/reference"
	root, err := os.ReadFile(filepath.Join(ref, "ca-cert.pem"))
	if err != nil {
		t.Fatal(err)
	}
	args := []string{flagModelDir, filepath.Join(ref, "certificate"), flagSig,
		filepath.Join(ref, "certificate", "model.sig"), "-policy-env", env}

	for _, tc := range []struct {
		name     string
		policy   string
		wantCode int
	}{
		{"certificate root", mustJSON(t, map[string]any{"certificateRoots": string(root)}), exitVerified},
		{"key only", mustJSON(t, map[string]any{"publicKeys": []string{string(ms.NewKey(t).PublicPEM)}}),
			exitRefused},
		{"unknown field", `{"certificateRoot": "x"}`, exitError},
		{"no signer", `{}`, exitError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(env, tc.policy)
			var stdout, stderr bytes.Buffer
			if code := run(context.Background(), args, &stdout, &stderr); code != tc.wantCode {
				t.Fatalf("exit %d, want %d; stderr: %s", code, tc.wantCode, stderr.String())
			}
			if tc.wantCode != exitVerified {
				return
			}
			var rep report
			if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
				t.Fatal(err)
			}
			if rep.Signer != "certificate CN=intermediate-ca" {
				t.Fatalf("report %+v does not name the signer", rep)
			}
		})
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A signed folder with remote code is refused (exit 1) unless
// -allow-remote-code is given, and then the report counts the code files.
func TestRunRemoteCode(t *testing.T) {
	key := ms.NewKey(t)
	dir := ms.WriteFiles(t, map[string]string{weights: tensorBytes, "modeling_tiny.py": "import os"})
	aux := t.TempDir()
	keyFile, sigFile := filepath.Join(aux, "model.pub"), filepath.Join(aux, "model.sig")
	if err := os.WriteFile(keyFile, key.PublicPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sigFile, ms.SignDir(t, key, "tiny", dir), 0o600); err != nil {
		t.Fatal(err)
	}
	args := make([]string, 0, 7)
	args = append(args, flagModelDir, dir, flagSig, sigFile, flagKey, keyFile)

	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), args, &stdout, &stderr); code != exitRefused ||
		!strings.Contains(stderr.String(), `"result":"refused"`) || !strings.Contains(stderr.String(), "Python files") {
		t.Fatalf("exit %d, stderr %s; want refused for the Python file", code, stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run(context.Background(), append(args, "-allow-remote-code"), &stdout, &stderr); code != exitVerified {
		t.Fatalf("exit %d with -allow-remote-code, stderr %s", code, stderr.String())
	}
	var rep report
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil || rep.CodeFiles != 1 {
		t.Fatalf("report %s (%v), want codeFiles 1", stdout.String(), err)
	}
}
