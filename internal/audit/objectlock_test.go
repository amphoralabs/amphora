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
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// These tests need a real S3-compatible server with Object Lock; `make
// test-objectlock` starts MinIO and sets the variables below. Without them
// the tests are skipped, unless AMPHORA_TEST_S3_REQUIRED is set.
const (
	envS3Endpoint  = "AMPHORA_TEST_S3_ENDPOINT"
	envS3AccessKey = "AMPHORA_TEST_S3_ACCESS_KEY"
	envS3SecretKey = "AMPHORA_TEST_S3_SECRET_KEY"
	envS3Required  = "AMPHORA_TEST_S3_REQUIRED"

	testRetention = 24 * time.Hour
	testPrefix    = "audit"
)

type s3Fixture struct {
	t      *testing.T
	raw    *minio.Client
	bucket string
}

func newS3Fixture(t *testing.T, objectLock bool) *s3Fixture {
	t.Helper()
	endpoint := os.Getenv(envS3Endpoint)
	if endpoint == "" {
		if os.Getenv(envS3Required) != "" {
			t.Fatalf("%s is set but %s is not", envS3Required, envS3Endpoint)
		}
		t.Skipf("%s not set; run make test-objectlock", envS3Endpoint)
	}
	raw, err := minio.New(endpoint, &minio.Options{
		Creds: credentials.NewStaticV4(os.Getenv(envS3AccessKey), os.Getenv(envS3SecretKey), ""),
	})
	if err != nil {
		t.Fatal(err)
	}
	suffix := make([]byte, 6)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	bucket := "amphora-audit-" + hex.EncodeToString(suffix)
	if err := raw.MakeBucket(context.Background(), bucket, minio.MakeBucketOptions{ObjectLocking: objectLock}); err != nil {
		t.Fatal(err)
	}
	return &s3Fixture{t: t, raw: raw, bucket: bucket}
}

func (f *s3Fixture) config() ObjectLockConfig {
	return ObjectLockConfig{
		Endpoint: os.Getenv(envS3Endpoint), Bucket: f.bucket, Prefix: testPrefix, Insecure: true,
		Retention: testRetention, AccessKey: os.Getenv(envS3AccessKey), SecretKey: os.Getenv(envS3SecretKey),
	}
}

func (f *s3Fixture) store() *ObjectLockStore {
	f.t.Helper()
	s, err := NewObjectLockStore(context.Background(), f.config())
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

// key is the bucket key of segment index of testChain.
func (f *s3Fixture) key(index uint64) string { return testPrefix + "/" + SegmentName(testChain, index) }

func TestObjectLockStoreRoundTrip(t *testing.T) {
	f := newS3Fixture(t, true)
	priv, pub := newKey(t)
	recordChain(t, priv, f.store())

	cr := verifyOne(t, f.store(), pub)
	if len(cr.Problems) > 0 || cr.Entries != 12 || !cr.Stopped {
		t.Fatalf("report = %+v, want 12 entries, stopped, no problems", cr)
	}

	mode, until, err := f.raw.GetObjectRetention(context.Background(), f.bucket, f.key(0), "")
	if err != nil {
		t.Fatal(err)
	}
	if mode == nil || *mode != minio.Compliance {
		t.Fatalf("retention mode = %v, want COMPLIANCE", mode)
	}
	if want := time.Now().Add(testRetention); until == nil || until.Before(want.Add(-time.Hour)) || until.After(want) {
		t.Fatalf("retain until = %v, want about %v", until, want)
	}
}

func TestObjectLockStoreIsCreateOnly(t *testing.T) {
	f := newS3Fixture(t, true)
	s := f.store()
	ctx := context.Background()
	name := SegmentName(testChain, 0)
	first := []byte(`{"a":1}`)
	if err := s.Put(ctx, name, first); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, name, first); err != nil {
		t.Fatalf("identical retry = %v, want nil", err)
	}
	if err := s.Put(ctx, name, []byte(`{"a":2}`)); !errors.Is(err, ErrConflict) {
		t.Fatalf("different content = %v, want ErrConflict", err)
	}
	if n := len(f.listVersions(f.key(0))); n != 1 {
		t.Fatalf("%d versions after retries, want 1", n)
	}
	if got, err := s.Get(ctx, name); err != nil || !bytes.Equal(got, first) {
		t.Fatalf("Get = %q, %v; want the first write", got, err)
	}
	if err := s.Put(ctx, "../escape.json", []byte("x")); err == nil {
		t.Fatal("Put accepted a name escaping the prefix")
	}
}

func TestObjectLockStoreRefusesUnlockedBucket(t *testing.T) {
	f := newS3Fixture(t, false)
	if _, err := NewObjectLockStore(context.Background(), f.config()); !errors.Is(err, ErrNoObjectLock) {
		t.Fatalf("bucket without object lock: %v, want ErrNoObjectLock", err)
	}
	cfg := f.config()
	cfg.Bucket += "-missing"
	if _, err := NewObjectLockStore(context.Background(), cfg); err == nil {
		t.Fatal("missing bucket accepted")
	}
	cfg = f.config()
	cfg.Retention = time.Hour
	if _, err := NewObjectLockStore(context.Background(), cfg); err == nil {
		t.Fatal("retention under one day accepted")
	}
}

// TestObjectLockRecordSurvivesTampering acts as someone holding the bucket's
// write credentials: the original segments still verify, and every attempt
// to change or remove them is reported.
func TestObjectLockRecordSurvivesTampering(t *testing.T) {
	f := newS3Fixture(t, true)
	priv, pub := newKey(t)
	recordChain(t, priv, f.store())
	ctx := context.Background()

	if _, err := f.raw.PutObject(ctx, f.bucket, f.key(1), strings.NewReader(`{"forged":true}`), -1,
		minio.PutObjectOptions{}); err != nil {
		t.Fatalf("overwrite as a new version: %v", err)
	}
	if err := f.raw.RemoveObject(ctx, f.bucket, f.key(2), minio.RemoveObjectOptions{}); err != nil {
		t.Fatalf("delete marker: %v", err)
	}
	first := firstVersion(f.listVersions(f.key(0)))
	if err := f.raw.RemoveObject(ctx, f.bucket, f.key(0), minio.RemoveObjectOptions{
		VersionID: first.VersionID, GovernanceBypass: true,
	}); err == nil {
		t.Fatal("a locked version was deleted")
	}
	rogue := testPrefix + "/rogue/000000000000.json"
	if _, err := f.raw.PutObject(ctx, f.bucket, rogue, strings.NewReader(`{}`), -1, minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}

	rep, err := Verify(ctx, f.store(), []ed25519.PublicKey{pub})
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK() {
		t.Fatalf("tampered store verified OK: %+v", rep)
	}
	for _, c := range rep.Chains {
		if c.Chain == testChain && (len(c.Problems) > 0 || c.Entries != 12) {
			t.Fatalf("original chain = %+v, want intact with 12 entries", c)
		}
	}
	all := strings.Join(rep.Problems, "\n")
	for _, want := range []string{
		SegmentName(testChain, 1) + " was written 2 times",
		SegmentName(testChain, 2) + " has 1 delete marker",
		"rogue/000000000000.json is not under compliance-mode retention",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("problems do not mention %q:\n%s", want, all)
		}
	}
}

func (f *s3Fixture) listVersions(key string) []minio.ObjectInfo {
	f.t.Helper()
	var out []minio.ObjectInfo
	for obj := range f.raw.ListObjects(context.Background(), f.bucket, minio.ListObjectsOptions{
		Prefix: key, WithVersions: true,
	}) {
		if obj.Err != nil {
			f.t.Fatal(obj.Err)
		}
		if obj.Key == key {
			out = append(out, obj)
		}
	}
	return out
}
