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

// Command modelverify checks a directory of model files against an OpenSSF
// Model Signing signature:
//
//	modelverify -model-dir /models/tiny -signature /models/tiny.sig -public-key /keys/model.pub
//
// The trusted key may instead come from an environment variable
// (-public-key-env NAME). To also trust certificate or keyless (Sigstore)
// signatures, -policy-env NAME names an environment variable holding a JSON
// modelverify.Policy, as the Amphora manager sets it. With -termination-log
// the JSON report is also written to that file, so a Kubernetes init
// container's result is readable from the pod's status.
//
// A folder holding Python files is refused unless -allow-remote-code is
// given: a model server would run them. One holding pickle files beside
// safetensors ones, or a file named .safetensors that does not start as one, is always
// refused.
//
// It is meant to run before a model server starts, for example as an init
// container. Exit status: 0 the files are exactly what a trusted signer
// signed; 1 they are not, or the signature cannot be trusted or is in an
// unsupported form; 2 the check could not run (bad flags, unreadable
// files). Each run prints one JSON line.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/amphoralabs/amphora/internal/modelverify"
)

const (
	exitVerified = 0
	exitRefused  = 1
	exitError    = 2

	maxTerminationMessage = 4096
	maxReportedError      = 1500

	resultVerified = "verified"
	resultRefused  = "refused"
	resultError    = "error"
)

type report struct {
	Result    string `json:"result"`
	ModelDir  string `json:"modelDir"`
	Model     string `json:"model,omitempty"`
	Digest    string `json:"digest,omitempty"`
	Files     int    `json:"files,omitempty"`
	Signer    string `json:"signer,omitempty"`
	CodeFiles int    `json:"codeFiles,omitempty"`
	Error     string `json:"error,omitempty"`
	Signature string `json:"signature"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("modelverify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	modelDir := fs.String("model-dir", "", "directory holding the model files (required)")
	sigPath := fs.String("signature", "", "signature bundle written by `model_signing sign` (required)")
	keyPath := fs.String("public-key", "", "PEM public key trusted to sign models")
	keyEnv := fs.String("public-key-env", "", "environment variable holding the PEM public key, instead of -public-key")
	policyEnv := fs.String("policy-env", "",
		"environment variable holding the trusted signers as a JSON policy, instead of a public key")
	termLog := fs.String("termination-log", "", "also write the JSON report to this file (e.g. /dev/termination-log)")
	allowCode := fs.Bool("allow-remote-code", false,
		"accept Python files in the model folder (for servers allowed to run code shipped with a model)")
	if err := fs.Parse(args); err != nil {
		return exitError
	}
	trust := 0
	for _, f := range []string{*keyPath, *keyEnv, *policyEnv} {
		if f != "" {
			trust++
		}
	}
	if *modelDir == "" || *sigPath == "" || trust != 1 || fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr,
			"-model-dir, -signature and exactly one of -public-key, -public-key-env or -policy-env are required")
		fs.Usage()
		return exitError
	}

	rep := report{ModelDir: *modelDir, Signature: *sigPath}
	emit := func(w io.Writer, code int, err error) int {
		if err != nil {
			// Keep the report within a Kubernetes termination message.
			rep.Error = truncate(err.Error(), maxReportedError)
		}
		line, _ := json.Marshal(rep)
		line = append(line, '\n')
		_, _ = w.Write(line)
		if *termLog != "" {
			// Kubernetes keeps at most 4096 bytes of a termination message.
			_ = os.WriteFile(*termLog, line[:min(len(line), maxTerminationMessage)], 0o644) // #nosec G306 -- not secret
		}
		return code
	}

	v, err := newVerifier(*keyPath, *keyEnv, *policyEnv)
	if err != nil {
		rep.Result = resultError
		return emit(stderr, exitError, err)
	}
	v.AllowCodeFiles = *allowCode
	sig, err := readCapped(*sigPath, modelverify.MaxSignatureBytes)
	if err != nil {
		rep.Result = resultError
		return emit(stderr, exitError, err)
	}

	res, err := v.Verify(ctx, *modelDir, sig)
	switch {
	case err == nil:
		rep.Result, rep.Model, rep.Digest, rep.Files, rep.Signer = resultVerified, res.Name, res.Digest, res.Files,
			res.Signer
		rep.CodeFiles = res.CodeFiles
		return emit(stdout, exitVerified, nil)
	case errors.Is(err, modelverify.ErrSignatureInvalid),
		errors.Is(err, modelverify.ErrUnsupported),
		errors.Is(err, modelverify.ErrModelMismatch),
		errors.Is(err, modelverify.ErrUnsafeFiles):
		rep.Result = resultRefused
		return emit(stderr, exitRefused, err)
	default:
		rep.Result = resultError
		return emit(stderr, exitError, err)
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func newVerifier(keyPath, keyEnv, policyEnv string) (*modelverify.Verifier, error) {
	if keyPath != "" {
		keyPEM, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, err
		}
		return modelverify.NewFromPEM(keyPEM)
	}
	env := keyEnv
	if policyEnv != "" {
		env = policyEnv
	}
	v, ok := os.LookupEnv(env)
	if !ok || v == "" {
		return nil, fmt.Errorf("environment variable %s is not set", env)
	}
	if keyEnv != "" {
		return modelverify.NewFromPEM([]byte(v))
	}
	var p modelverify.Policy
	dec := json.NewDecoder(strings.NewReader(v))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("parsing the policy in %s: %w", env, err)
	}
	return modelverify.New(p)
}

// readCapped reads at most limit+1 bytes, so an oversized signature is
// refused by the verifier rather than read whole.
func readCapped(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, limit+1))
}
