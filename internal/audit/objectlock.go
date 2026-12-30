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
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// DefaultRetention is how long a segment is locked when ObjectLockConfig
// does not say otherwise.
const DefaultRetention = 365 * 24 * time.Hour

// maxObjectBytes caps how much of one object Get reads, so a corrupted or
// hostile store cannot exhaust memory. A full segment is far smaller.
const maxObjectBytes = 256 << 20

// ErrNoObjectLock means the bucket does not have S3 Object Lock enabled, so
// segments written to it could be deleted or overwritten.
var ErrNoObjectLock = errors.New("bucket does not have object lock enabled")

// HistoryChecker is implemented by stores that keep every version of an
// object. History describes each object that was written more than once,
// marked deleted, or is not under the expected retention; Verify reports
// each as a problem. Verification itself always reads the first version.
type HistoryChecker interface {
	History(ctx context.Context) ([]string, error)
}

// ObjectLockConfig locates an S3-compatible bucket with Object Lock enabled.
type ObjectLockConfig struct {
	// Endpoint is host[:port], for example s3.eu-central-1.amazonaws.com.
	Endpoint string
	Bucket   string
	// Prefix, if set, is prepended to every segment name ("audit" stores
	// "audit/<chain>/<index>.json").
	Prefix string
	Region string
	// Insecure uses plain http instead of https.
	Insecure bool
	// Retention is how long each segment is locked in compliance mode; zero
	// means DefaultRetention.
	Retention time.Duration
	// AccessKey and SecretKey, when both are empty, come from the standard
	// AWS_* or MINIO_* environment variables, the AWS credentials file, or
	// the instance/pod identity, in that order.
	AccessKey, SecretKey string
}

// ObjectLockStore is a Store on an S3-compatible bucket with Object Lock.
// Every segment is written once, under compliance-mode retention: until the
// retention ends nobody, including the bucket owner, can delete or change
// that version. Overwrites and deletes are possible only as new versions or
// delete markers on top of it; Get reads the first version and History
// reports any later ones.
type ObjectLockStore struct {
	client    *minio.Client
	bucket    string
	prefix    string
	retention time.Duration
	now       func() time.Time
}

// NewObjectLockStore connects to the bucket and fails, closed, unless Object
// Lock is enabled on it.
func NewObjectLockStore(ctx context.Context, cfg ObjectLockConfig) (*ObjectLockStore, error) {
	if cfg.Endpoint == "" || cfg.Bucket == "" {
		return nil, errors.New("object lock store needs an endpoint and a bucket")
	}
	retention, err := checkedRetention(cfg.Retention)
	if err != nil {
		return nil, err
	}
	creds := credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, "")
	if cfg.AccessKey == "" && cfg.SecretKey == "" {
		creds = credentials.NewChainCredentials([]credentials.Provider{
			&credentials.EnvAWS{},
			&credentials.EnvMinio{},
			&credentials.FileAWSCredentials{},
			&credentials.IAM{Client: &http.Client{Transport: http.DefaultTransport}},
		})
	}
	client, err := minio.New(cfg.Endpoint, &minio.Options{Creds: creds, Secure: !cfg.Insecure, Region: cfg.Region})
	if err != nil {
		return nil, err
	}
	lock, _, _, _, err := client.GetObjectLockConfig(ctx, cfg.Bucket)
	if err != nil {
		if code := minio.ToErrorResponse(err).Code; code == "ObjectLockConfigurationNotFoundError" {
			return nil, fmt.Errorf("%s: %w", cfg.Bucket, ErrNoObjectLock)
		}
		return nil, fmt.Errorf("reading object lock configuration of %s: %w", cfg.Bucket, err)
	}
	if lock != "Enabled" {
		return nil, fmt.Errorf("%s: %w", cfg.Bucket, ErrNoObjectLock)
	}
	return &ObjectLockStore{client: client, bucket: cfg.Bucket, prefix: keyPrefix(cfg.Prefix), retention: retention,
		now: time.Now}, nil
}

// checkedRetention applies the default and refuses less than one day.
func checkedRetention(d time.Duration) (time.Duration, error) {
	switch {
	case d == 0:
		return DefaultRetention, nil
	case d < 0:
		return 0, fmt.Errorf("retention %s is negative", d)
	case d < 24*time.Hour:
		return 0, fmt.Errorf("retention %s is shorter than one day", d)
	}
	return d, nil
}

// keyPrefix returns prefix with exactly one slash at its end, or "".
func keyPrefix(prefix string) string {
	if prefix = strings.Trim(prefix, "/"); prefix != "" {
		prefix += "/"
	}
	return prefix
}

func (s *ObjectLockStore) key(name string) (string, error) {
	if err := validName(name); err != nil {
		return "", err
	}
	return s.prefix + name, nil
}

// validName refuses names that could escape the store's root or prefix.
func validName(name string) error {
	if name == "" || strings.HasPrefix(name, "/") {
		return fmt.Errorf("invalid object name %q", name)
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("invalid object name %q", name)
		}
	}
	return nil
}

// Put implements Store. The write is conditional (If-None-Match: *), so it
// never adds a version on top of an existing segment.
func (s *ObjectLockStore) Put(ctx context.Context, name string, data []byte) error {
	key, err := s.key(name)
	if err != nil {
		return err
	}
	opts := minio.PutObjectOptions{
		ContentType:     "application/json",
		Mode:            minio.Compliance,
		RetainUntilDate: s.now().Add(s.retention).UTC(),
		SendContentMd5:  true,
	}
	opts.SetMatchETagExcept("*")
	_, err = s.client.PutObject(ctx, s.bucket, key, bytes.NewReader(data), int64(len(data)), opts)
	if err == nil {
		return nil
	}
	if minio.ToErrorResponse(err).StatusCode != http.StatusPreconditionFailed {
		return fmt.Errorf("writing %s: %w", key, err)
	}
	existing, getErr := s.Get(ctx, name)
	if getErr != nil {
		return getErr
	}
	if bytes.Equal(existing, data) {
		return nil
	}
	return fmt.Errorf("%s: %w", name, ErrConflict)
}

// List implements Store. A name is listed while any version of it holds
// data, even if a delete marker hides it from a plain listing.
func (s *ObjectLockStore) List(ctx context.Context) ([]string, error) {
	versions, err := s.versions(ctx, s.prefix)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(versions))
	for key, vs := range versions {
		if first := firstVersion(vs); first != nil {
			names = append(names, strings.TrimPrefix(key, s.prefix))
		}
	}
	sort.Strings(names)
	return names, nil
}

// Get implements Store. It reads the first version written under name.
func (s *ObjectLockStore) Get(ctx context.Context, name string) ([]byte, error) {
	key, err := s.key(name)
	if err != nil {
		return nil, err
	}
	versions, err := s.versions(ctx, key)
	if err != nil {
		return nil, err
	}
	first := firstVersion(versions[key])
	if first == nil {
		return nil, fmt.Errorf("%s: object not found", name)
	}
	obj, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{VersionID: first.VersionID})
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", key, err)
	}
	defer func() { _ = obj.Close() }()
	data, err := io.ReadAll(io.LimitReader(obj, maxObjectBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", key, err)
	}
	if len(data) > maxObjectBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", key, maxObjectBytes)
	}
	return data, nil
}

// History implements HistoryChecker: it reports names written more than once,
// delete markers, and first versions that are not under compliance retention.
func (s *ObjectLockStore) History(ctx context.Context) ([]string, error) {
	versions, err := s.versions(ctx, s.prefix)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(versions))
	for k := range versions {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var problems []string
	for _, key := range keys {
		vs := versions[key]
		name := strings.TrimPrefix(key, s.prefix)
		var data, markers int
		for _, v := range vs {
			if v.IsDeleteMarker {
				markers++
			} else {
				data++
			}
		}
		if data > 1 {
			problems = append(problems, fmt.Sprintf("%s was written %d times; the first version is the one verified", name, data))
		}
		if markers > 0 {
			problems = append(problems, fmt.Sprintf("%s has %d delete marker(s): something tried to delete it", name, markers))
		}
		first := firstVersion(vs)
		if first == nil {
			continue
		}
		mode, until, err := s.client.GetObjectRetention(ctx, s.bucket, key, first.VersionID)
		if err != nil && minio.ToErrorResponse(err).Code != "NoSuchObjectLockConfiguration" {
			return nil, fmt.Errorf("reading retention of %s: %w", key, err)
		}
		if mode == nil || *mode != minio.Compliance || until == nil {
			problems = append(problems, fmt.Sprintf("%s is not under compliance-mode retention", name))
		}
	}
	return problems, nil
}

// versions lists every version and delete marker under prefix, by key.
func (s *ObjectLockStore) versions(ctx context.Context, prefix string) (map[string][]minio.ObjectInfo, error) {
	out := map[string][]minio.ObjectInfo{}
	for obj := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{
		Prefix: prefix, Recursive: true, WithVersions: true,
	}) {
		if obj.Err != nil {
			return nil, fmt.Errorf("listing %s: %w", s.bucket, obj.Err)
		}
		out[obj.Key] = append(out[obj.Key], obj)
	}
	return out, nil
}

// firstVersion returns the oldest version that holds data, or nil. Versions
// are listed newest first, so on equal timestamps the later one in the list
// is the older.
func firstVersion(vs []minio.ObjectInfo) *minio.ObjectInfo {
	var first *minio.ObjectInfo
	for i := range vs {
		v := &vs[i]
		if v.IsDeleteMarker {
			continue
		}
		if first == nil || !v.LastModified.After(first.LastModified) {
			first = v
		}
	}
	return first
}
