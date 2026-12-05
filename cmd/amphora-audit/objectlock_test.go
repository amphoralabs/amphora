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
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/ramin-fazli/amphora/internal/audit"
)

// TestVerifyObjectLockBucket needs the MinIO server `make test-objectlock`
// starts; see internal/audit/objectlock_test.go.
func TestVerifyObjectLockBucket(t *testing.T) {
	endpoint := os.Getenv("AMPHORA_TEST_S3_ENDPOINT")
	if endpoint == "" {
		if os.Getenv("AMPHORA_TEST_S3_REQUIRED") != "" {
			t.Fatal("AMPHORA_TEST_S3_REQUIRED is set but AMPHORA_TEST_S3_ENDPOINT is not")
		}
		t.Skip("AMPHORA_TEST_S3_ENDPOINT not set; run make test-objectlock")
	}
	access, secret := os.Getenv("AMPHORA_TEST_S3_ACCESS_KEY"), os.Getenv("AMPHORA_TEST_S3_SECRET_KEY")
	ctx := context.Background()
	raw, err := minio.New(endpoint, &minio.Options{Creds: credentials.NewStaticV4(access, secret, "")})
	if err != nil {
		t.Fatal(err)
	}
	suffix := make([]byte, 6)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	bucket := "amphora-cli-" + hex.EncodeToString(suffix)
	if err := raw.MakeBucket(ctx, bucket, minio.MakeBucketOptions{ObjectLocking: true}); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	prefix := filepath.Join(dir, "audit")
	var out, errOut bytes.Buffer
	if code := run([]string{cmdKeygen, flagOut, prefix}, &out, &errOut); code != 0 {
		t.Fatalf("keygen exit %d: %s", code, errOut.String())
	}
	privPEM, err := os.ReadFile(prefix + keyExt)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := audit.ParsePrivateKey(privPEM)
	if err != nil {
		t.Fatal(err)
	}
	store, err := audit.NewObjectLockStore(ctx, audit.ObjectLockConfig{
		Endpoint: endpoint, Bucket: bucket, Prefix: recordsDir, Insecure: true, AccessKey: access, SecretKey: secret,
	})
	if err != nil {
		t.Fatal(err)
	}
	r, err := audit.NewRecorder(audit.Config{Chain: testChain, Key: priv, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Record(audit.Event{Kind: "access", Decision: "allow"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// The CLI takes credentials from the environment, as an auditor would.
	t.Setenv("AWS_ACCESS_KEY_ID", access)
	t.Setenv("AWS_SECRET_ACCESS_KEY", secret)
	args := []string{cmdVerify, "-s3-endpoint", endpoint, "-s3-bucket", bucket, "-s3-prefix", recordsDir,
		"-s3-insecure", flagPublicKey, prefix + pubExt}
	out.Reset()
	if code := run(args, &out, &errOut); code != 0 {
		t.Fatalf("verify exit %d: %s%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "OK "+testChain+": 3 entries") {
		t.Fatalf("verify output = %q", out.String())
	}

	key := recordsDir + "/" + audit.SegmentName(testChain, 0)
	if _, err := raw.PutObject(ctx, bucket, key, strings.NewReader("{}"), -1, minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := run(args, &out, &errOut); code != 1 {
		t.Fatalf("verify after an overwrite exit %d, want 1: %s", code, out.String())
	}
	if !strings.Contains(out.String(), "PROBLEM "+audit.SegmentName(testChain, 0)+" was written 2 times") {
		t.Fatalf("verify output = %q, want the overwrite reported", out.String())
	}
}
