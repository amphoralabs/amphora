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

package audit

import (
	"context"
	"crypto/ed25519"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const (
	flagAuditDir    = "-audit-dir"
	flagAuditAzure  = "-audit-azure-container-url"
	flagAuditBucket = "-audit-s3-bucket"
	flagAuditKey    = "-audit-signing-key"
)

func TestChainID(t *testing.T) {
	start := time.Date(2026, 12, 5, 10, 4, 5, 0, time.FixedZone("x", 3600))
	got := ChainID("controller", "amphora-controller-manager-7d9f/x:y", start)
	if want := "controller.amphora-controller-manager-7d9f-x-y.20261205T090405Z"; got != want {
		t.Fatalf("ChainID = %q, want %q", got, want)
	}
	if !chainIDPattern.MatchString(ChainID("proxy", string(make([]byte, 500)), start)) {
		t.Fatal("ChainID with a long, invalid host is not a valid chain id")
	}
}

func TestFlagsOpen(t *testing.T) {
	dir := t.TempDir()
	privPEM, pubPEM, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(dir, "audit.key")
	if err := os.WriteFile(keyFile, privPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	records := filepath.Join(dir, "records")

	parse := func(args ...string) *Flags {
		t.Helper()
		var f Flags
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		f.Bind(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return &f
	}

	if rec, err := parse().Open(context.Background(), "controller"); rec != nil || err != nil {
		t.Fatalf("no flags: Open = %v, %v; want off", rec, err)
	}
	for _, args := range [][]string{
		{flagAuditDir, records},
		{flagAuditBucket, "b"},
		{flagAuditKey, keyFile},
		{flagAuditKey, keyFile, flagAuditDir, records, flagAuditBucket, "b"},
		{flagAuditAzure, testAzureURL},
		{flagAuditKey, keyFile, flagAuditDir, records, flagAuditAzure, testAzureURL},
		{flagAuditKey, keyFile, flagAuditBucket, "b", flagAuditAzure, testAzureURL},
		{flagAuditKey, keyFile, flagAuditAzure, testAzureURL + "?sig=secret"},
		{flagAuditKey, filepath.Join(dir, "missing.key"), flagAuditDir, records},
	} {
		if rec, err := parse(args...).Open(context.Background(), "controller"); rec != nil || err == nil {
			t.Errorf("Open(%v) = %v, %v; want an error", args, rec, err)
		}
	}

	rec, err := parse(flagAuditKey, keyFile, flagAuditDir, records).Open(context.Background(), "controller")
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	pub, err := ParsePublicKey(pubPEM)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Verify(context.Background(), DirStore{Root: records}, []ed25519.PublicKey{pub})
	if err != nil || !rep.OK() || len(rep.Chains) != 1 || !rep.Chains[0].Stopped {
		t.Fatalf("record written through Flags: %+v, %v; want one clean chain", rep, err)
	}
}
