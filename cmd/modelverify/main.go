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
// Model Signing signature made with a key (`model_signing sign key`):
//
//	modelverify -model-dir /models/tiny -signature /models/tiny.sig -public-key /keys/model.pub
//
// It is meant to run before a model server starts, for example as an init
// container. Exit status: 0 the files are exactly what the trusted key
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
	"syscall"

	"github.com/ramin-fazli/amphora/internal/modelverify"
)

const (
	exitVerified = 0
	exitRefused  = 1
	exitError    = 2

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
	sigPath := fs.String("signature", "", "signature bundle written by `model_signing sign key` (required)")
	keyPath := fs.String("public-key", "", "PEM public key trusted to sign models (required)")
	if err := fs.Parse(args); err != nil {
		return exitError
	}
	if *modelDir == "" || *sigPath == "" || *keyPath == "" || fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "-model-dir, -signature and -public-key are required")
		fs.Usage()
		return exitError
	}

	rep := report{ModelDir: *modelDir, Signature: *sigPath}
	emit := func(w io.Writer, code int, err error) int {
		if err != nil {
			rep.Error = err.Error()
		}
		_ = json.NewEncoder(w).Encode(rep)
		return code
	}

	keyPEM, err := os.ReadFile(*keyPath)
	if err != nil {
		rep.Result = resultError
		return emit(stderr, exitError, err)
	}
	v, err := modelverify.NewFromPEM(keyPEM)
	if err != nil {
		rep.Result = resultError
		return emit(stderr, exitError, err)
	}
	sig, err := readCapped(*sigPath, modelverify.MaxSignatureBytes)
	if err != nil {
		rep.Result = resultError
		return emit(stderr, exitError, err)
	}

	res, err := v.Verify(ctx, *modelDir, sig)
	switch {
	case err == nil:
		rep.Result, rep.Model, rep.Digest, rep.Files = resultVerified, res.Name, res.Digest, res.Files
		return emit(stdout, exitVerified, nil)
	case errors.Is(err, modelverify.ErrSignatureInvalid),
		errors.Is(err, modelverify.ErrUnsupported),
		errors.Is(err, modelverify.ErrModelMismatch):
		rep.Result = resultRefused
		return emit(stderr, exitRefused, err)
	default:
		rep.Result = resultError
		return emit(stderr, exitError, err)
	}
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
