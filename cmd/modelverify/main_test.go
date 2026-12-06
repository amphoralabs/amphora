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
	"testing"

	ms "github.com/ramin-fazli/amphora/internal/modelverify/modelsigntest"
)

const (
	weights      = "model.safetensors"
	flagModelDir = "-model-dir"
	flagSig      = "-signature"
	flagKey      = "-public-key"
	flagKeyEnv   = "-public-key-env"
)

func TestRun(t *testing.T) {
	key := ms.NewKey(t)
	other := ms.NewKey(t)
	files := map[string]string{weights: "tensor bytes", "config.json": "{}"}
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
	signed := ms.WriteFiles(t, map[string]string{weights: "tensor bytes"})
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
