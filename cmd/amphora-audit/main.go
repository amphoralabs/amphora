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

// Command amphora-audit creates audit signing keys and verifies an audit
// record independently of the components that wrote it.
//
//	amphora-audit keygen -out audit           # writes audit.key and audit.pub
//	amphora-audit verify -dir <path> -public-key audit.pub [-public-key old.pub]
//	amphora-audit verify -s3-endpoint <host> -s3-bucket <bucket> [-s3-prefix audit] -public-key audit.pub
//
// verify exits 0 only if every chain is intact and, for a bucket, no segment
// was overwritten, marked deleted or written without compliance retention.
// Bucket credentials come from the standard AWS_* or MINIO_* environment
// variables, the AWS credentials file, or the instance identity.
package main

import (
	"context"
	"crypto/ed25519"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/ramin-fazli/amphora/internal/audit"
)

const (
	cmdKeygen = "keygen"
	cmdVerify = "verify"
	keyExt    = ".key"
	pubExt    = ".pub"
)

type keyFiles []string

func (k *keyFiles) String() string     { return strings.Join(*k, ",") }
func (k *keyFiles) Set(v string) error { *k = append(*k, v); return nil }

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "usage: amphora-audit keygen|verify [flags]")
		return 2
	}
	switch args[0] {
	case cmdKeygen:
		return keygen(args[1:], stdout, stderr)
	case cmdVerify:
		return verify(args[1:], stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "unknown command %q (want keygen or verify)\n", args[0])
		return 2
	}
}

func keygen(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(cmdKeygen, flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("out", "audit", "file prefix: writes <prefix>.key (private) and <prefix>.pub")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	priv, pub, err := audit.GenerateKey()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if err := writeNew(*out+keyExt, priv, 0o600); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if err := writeNew(*out+pubExt, pub, 0o644); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "wrote %s.key and %s.pub\n", *out, *out)
	return 0
}

// writeNew refuses to overwrite an existing file: replacing a signing key by
// accident would make the old record unverifiable without its public key.
func writeNew(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode) // #nosec G304 -- operator-supplied path
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func verify(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(cmdVerify, flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", "", "directory holding the audit segments")
	var s3 audit.ObjectLockConfig
	fs.StringVar(&s3.Endpoint, "s3-endpoint", "", "S3 endpoint (host[:port]) of an Object Lock bucket holding the segments")
	fs.StringVar(&s3.Bucket, "s3-bucket", "", "bucket holding the segments")
	fs.StringVar(&s3.Prefix, "s3-prefix", "", "key prefix the segments are stored under")
	fs.StringVar(&s3.Region, "s3-region", "", "bucket region")
	fs.BoolVar(&s3.Insecure, "s3-insecure", false, "use plain http (test servers only)")
	var keys keyFiles
	fs.Var(&keys, "public-key", "trusted public key (PEM); repeat for rotated keys")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	useS3 := s3.Endpoint != "" || s3.Bucket != ""
	if (*dir == "") == !useS3 || len(keys) == 0 {
		_, _ = fmt.Fprintln(stderr,
			"verify needs either -dir or -s3-endpoint and -s3-bucket, and at least one -public-key")
		return 2
	}
	var trusted []ed25519.PublicKey
	for _, k := range keys {
		data, err := os.ReadFile(k) // #nosec G304 -- operator-supplied path
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 2
		}
		pub, err := audit.ParsePublicKey(data)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", k, err)
			return 2
		}
		trusted = append(trusted, pub)
	}
	ctx := context.Background()
	var store audit.Store = audit.DirStore{Root: *dir}
	if useS3 {
		s, err := audit.NewObjectLockStore(ctx, s3)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		store = s
	}
	report, err := audit.Verify(ctx, store, trusted)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	printReport(stdout, report)
	if !report.OK() {
		return 1
	}
	return 0
}

func printReport(w io.Writer, r audit.Report) {
	for _, p := range r.Problems {
		_, _ = fmt.Fprintf(w, "PROBLEM %s\n", p)
	}
	for _, c := range r.Chains {
		status := "OK"
		if len(c.Problems) > 0 {
			status = "FAILED"
		}
		end := "stopped cleanly"
		if !c.Stopped {
			end = "no stop entry: entries after the last segment may be missing"
		}
		_, _ = fmt.Fprintf(w, "%s %s: %d entries in %d segments, %s .. %s, %s\n",
			status, c.Chain, c.Entries, c.Segments, c.FirstTime, c.LastTime, end)
		for _, p := range c.Problems {
			_, _ = fmt.Fprintf(w, "  - %s\n", p)
		}
	}
	if len(r.Chains) == 0 {
		_, _ = fmt.Fprintln(w, "no chains found")
	}
}
