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

// Command amphora-audit creates audit signing keys, verifies an audit record
// independently of the components that wrote it, and reports what the
// record shows: every decision about each deployment, requests per model
// and the pod gate's decisions, after verifying the record.
//
//	amphora-audit keygen -out audit           # writes audit.key and audit.pub
//	amphora-audit verify -dir <path> -public-key audit.pub [-public-key old.pub]
//	amphora-audit verify -s3-endpoint <host> -s3-bucket <bucket> [-s3-prefix audit] -public-key audit.pub
//	amphora-audit verify -azure-container-url <url> [-azure-prefix audit] -public-key audit.pub
//	amphora-audit report <store flags as for verify> -public-key audit.pub [-namespace ns |
//	    -deployment ns/name] [-since 2026-01-01] [-until 2026-04-01] [-format markdown|json] [-o file]
//	amphora-audit inventory <store flags as for verify> -public-key audit.pub [-namespace, -deployment,
//	    -since, -until as for report] [-o file]
//
// inventory writes what ran as a CycloneDX 1.6 ML-BOM: every period a version
// of a deployment served (model, model file digest and signer, image, node,
// region, tenants), and every model server pod the pod gate let in.
//
// verify exits 0 only if every chain is intact and, for a bucket or
// container, no segment was overwritten, marked deleted or left unlocked.
// Bucket credentials come from the standard AWS_* or MINIO_* environment
// variables, the AWS credentials file, or the instance identity;
// Azure credentials from the AZURE_* variables, the workload or managed identity,
// or the Azure CLI login.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/amphoralabs/amphora/internal/audit"
)

const (
	cmdKeygen    = "keygen"
	cmdVerify    = "verify"
	cmdReport    = "report"
	cmdInventory = "inventory"

	formatMarkdown = "markdown"
	formatJSON     = "json"
	keyExt         = ".key"
	pubExt         = ".pub"
)

type keyFiles []string

func (k *keyFiles) String() string     { return strings.Join(*k, ",") }
func (k *keyFiles) Set(v string) error { *k = append(*k, v); return nil }

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "usage: amphora-audit keygen|verify|report|inventory [flags]")
		return 2
	}
	switch args[0] {
	case cmdKeygen:
		return keygen(args[1:], stdout, stderr)
	case cmdVerify:
		return verify(args[1:], stdout, stderr)
	case cmdReport:
		return report(args[1:], stdout, stderr)
	case cmdInventory:
		return inventory(args[1:], stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "unknown command %q (want keygen, verify, report or inventory)\n", args[0])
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

// recordFlags are the flags that locate a record and the keys it must be
// signed with.
type recordFlags struct {
	dir   string
	s3    audit.ObjectLockConfig
	azure audit.AzureBlobConfig
	keys  keyFiles
}

func (f *recordFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&f.dir, "dir", "", "directory holding the audit segments")
	fs.StringVar(&f.s3.Endpoint, "s3-endpoint", "", "S3 endpoint (host[:port]) of the Object Lock bucket")
	fs.StringVar(&f.s3.Bucket, "s3-bucket", "", "bucket holding the segments")
	fs.StringVar(&f.s3.Prefix, "s3-prefix", "", "key prefix the segments are stored under")
	fs.StringVar(&f.s3.Region, "s3-region", "", "bucket region")
	fs.BoolVar(&f.s3.Insecure, "s3-insecure", false, "use plain http (test servers only)")
	fs.StringVar(&f.azure.ContainerURL, "azure-container-url", "",
		"Azure Blob Storage container holding the segments (https://<account>.blob.core.windows.net/<container>)")
	fs.StringVar(&f.azure.Prefix, "azure-prefix", "", "name prefix the segments are stored under in the container")
	fs.Var(&f.keys, "public-key", "trusted public key (PEM); repeat for rotated keys")
}

// open returns the store and trusted keys, or an exit code and false.
func (f *recordFlags) open(ctx context.Context, cmd string, stderr io.Writer) (audit.Store, []ed25519.PublicKey,
	int, bool) {
	useS3 := f.s3.Endpoint != "" || f.s3.Bucket != ""
	places := 0
	for _, given := range []bool{f.dir != "", useS3, f.azure.ContainerURL != ""} {
		if given {
			places++
		}
	}
	if places != 1 || len(f.keys) == 0 {
		_, _ = fmt.Fprintf(stderr, "%s needs one of -dir, -s3-endpoint with -s3-bucket, or -azure-container-url, "+
			"and at least one -public-key\n", cmd)
		return nil, nil, 2, false
	}
	var trusted []ed25519.PublicKey
	for _, k := range f.keys {
		data, err := os.ReadFile(k) // #nosec G304 -- operator-supplied path
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return nil, nil, 2, false
		}
		pub, err := audit.ParsePublicKey(data)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", k, err)
			return nil, nil, 2, false
		}
		trusted = append(trusted, pub)
	}
	if f.dir != "" {
		return audit.DirStore{Root: f.dir}, trusted, 0, true
	}
	var s audit.Store
	var err error
	if useS3 {
		s, err = audit.NewObjectLockStore(ctx, f.s3)
	} else {
		s, err = audit.NewAzureBlobStore(ctx, f.azure)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return nil, nil, 1, false
	}
	return s, trusted, 0, true
}

func verify(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(cmdVerify, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var rf recordFlags
	rf.bind(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ctx := context.Background()
	store, trusted, code, ok := rf.open(ctx, cmdVerify, stderr)
	if !ok {
		return code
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

// report writes an activity report. It exits 1 when the record does not
// verify, after writing the report (which says so).
func report(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(cmdReport, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var rf recordFlags
	rf.bind(fs)
	var sf scopeFlags
	sf.bind(fs)
	format := fs.String("format", formatMarkdown, "markdown or json")
	out := fs.String("o", "", "write the report to this file instead of standard output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	scope, ok := sf.scope(stderr)
	if !ok {
		return 2
	}
	if *format != formatMarkdown && *format != formatJSON {
		_, _ = fmt.Fprintf(stderr, "-format must be %s or %s\n", formatMarkdown, formatJSON)
		return 2
	}
	ctx := context.Background()
	store, trusted, code, ok := rf.open(ctx, cmdReport, stderr)
	if !ok {
		return code
	}
	r, err := audit.BuildReport(ctx, store, trusted, scope, time.Now())
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if code := writeReport(r, *format, *out, stdout, stderr); code != 0 {
		return code
	}
	if !r.Verified {
		_, _ = fmt.Fprintln(stderr, "the audit record does not verify: the report lists the problems")
		return 1
	}
	return 0
}

func writeReport(r audit.ActivityReport, format, out string, stdout, stderr io.Writer) int {
	w, closeOut, ok := openOut(out, stdout, stderr)
	if !ok {
		return 1
	}
	defer closeOut()
	var err error
	if format == formatJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		err = enc.Encode(r)
	} else {
		err = audit.WriteMarkdown(w, r)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// openOut returns the file named out (created or truncated), or stdout when
// out is empty, and a function that closes it.
func openOut(out string, stdout, stderr io.Writer) (io.Writer, func(), bool) {
	if out == "" {
		return stdout, func() {}, true
	}
	f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644) // #nosec G304 G302 -- operator-supplied path
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return nil, nil, false
	}
	return f, func() { _ = f.Close() }, true
}

// scopeFlags are the flags that limit a report or an inventory.
type scopeFlags struct {
	namespace, deployment, since, until string
}

func (f *scopeFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&f.namespace, "namespace", "", "only what concerns this namespace")
	fs.StringVar(&f.deployment, "deployment", "", "only this deployment, as <namespace>/<name>")
	fs.StringVar(&f.since, "since", "", "only entries at or after this time (RFC 3339, or a date YYYY-MM-DD)")
	fs.StringVar(&f.until, "until", "", "only entries before this time (RFC 3339, or a date YYYY-MM-DD)")
}

// scope returns the parsed scope, or false after saying what is wrong.
func (f *scopeFlags) scope(stderr io.Writer) (audit.ReportScope, bool) {
	scope := audit.ReportScope{Namespace: f.namespace, Deployment: f.deployment}
	var err error
	if scope.Since, err = parseTime(f.since); err != nil {
		_, _ = fmt.Fprintf(stderr, "-since: %v\n", err)
		return scope, false
	}
	if scope.Until, err = parseTime(f.until); err != nil {
		_, _ = fmt.Fprintf(stderr, "-until: %v\n", err)
		return scope, false
	}
	if scope.Deployment != "" && strings.Count(scope.Deployment, "/") != 1 {
		_, _ = fmt.Fprintln(stderr, "-deployment must be <namespace>/<name>")
		return scope, false
	}
	return scope, true
}

// inventory writes what ran as a CycloneDX ML-BOM. Like report, it exits 1
// when the record does not verify, after writing the inventory (which says
// so in its metadata).
func inventory(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(cmdInventory, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var rf recordFlags
	rf.bind(fs)
	var sf scopeFlags
	sf.bind(fs)
	out := fs.String("o", "", "write the inventory to this file instead of standard output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	scope, ok := sf.scope(stderr)
	if !ok {
		return 2
	}
	ctx := context.Background()
	store, trusted, code, ok := rf.open(ctx, cmdInventory, stderr)
	if !ok {
		return code
	}
	inv, err := audit.BuildInventory(ctx, store, trusted, scope, time.Now())
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	w, closeOut, ok := openOut(*out, stdout, stderr)
	if !ok {
		return 1
	}
	defer closeOut()
	if err := audit.WriteCycloneDX(w, inv, serialNumber()); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if !inv.Verified {
		_, _ = fmt.Fprintln(stderr, "the audit record does not verify: run verify to see the problems")
		return 1
	}
	return 0
}

// serialNumber returns a random (version 4) UUID URN for a BOM.
func serialNumber() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("urn:uuid:%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// parseTime accepts RFC 3339 or a plain date (midnight UTC); "" is zero.
func parseTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Parse(time.DateOnly, s)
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
