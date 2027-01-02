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
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
)

// Flags configures where a component writes its audit record. Bind adds the
// --audit-* command-line flags; Open builds the Recorder they describe.
type Flags struct {
	SigningKey string
	Dir        string
	S3         ObjectLockConfig
	Azure      AzureBlobConfig
	// MaxPending bounds entries held in memory while the store cannot be
	// written (Config.MaxPending).
	MaxPending int
	// MaxPendingMiB bounds the memory of those entries (Config.MaxPendingBytes).
	MaxPendingMiB int
}

// Bind registers the --audit-* flags on fs.
func (f *Flags) Bind(fs *flag.FlagSet) {
	fs.StringVar(&f.SigningKey, "audit-signing-key", "",
		"PEM Ed25519 private key (amphora-audit keygen) that signs the audit record. "+
			"Setting it turns the audit record on; it then needs --audit-s3-bucket, --audit-azure-container-url or --audit-dir")
	fs.StringVar(&f.Dir, "audit-dir", "",
		"write the audit record to this local directory (no protection against deletion; for testing)")
	fs.StringVar(&f.S3.Endpoint, "audit-s3-endpoint", "s3.amazonaws.com",
		"S3 endpoint (host[:port]) of the audit bucket")
	fs.StringVar(&f.S3.Bucket, "audit-s3-bucket", "",
		"S3 bucket with Object Lock enabled that receives the audit record")
	fs.StringVar(&f.S3.Prefix, "audit-s3-prefix", "", "key prefix for the audit record in the bucket")
	fs.StringVar(&f.S3.Region, "audit-s3-region", "", "region of the audit bucket")
	fs.BoolVar(&f.S3.Insecure, "audit-s3-insecure", false, "use plain http to reach the bucket (test servers only)")
	fs.StringVar(&f.Azure.ContainerURL, "audit-azure-container-url", "",
		"Azure Blob Storage container with version-level immutability enabled that receives the audit record, "+
			"as https://<account>.blob.core.windows.net/<container>")
	fs.StringVar(&f.Azure.Prefix, "audit-azure-prefix", "", "name prefix for the audit record in the container")
	fs.IntVar(&f.MaxPending, "audit-max-pending", defaultMaxPending,
		"most audit entries held in memory while the store cannot be written; beyond it new entries are refused")
	fs.IntVar(&f.MaxPendingMiB, "audit-max-pending-mib", defaultMaxPendingBytes>>20,
		"most memory, in MiB, for those entries (estimated); beyond it new entries are refused. "+
			"Keep it well below the container's memory limit, because a process that runs out of memory loses them: "+
			"the default is for the proxy (512Mi), so lower it for the manager (128Mi), which records far less")
	fs.DurationVar(&f.S3.Retention, "audit-retention", DefaultRetention,
		"how long each part of the audit record is locked against deletion (at least 24h)")
}

// Enabled reports whether the audit record is turned on.
func (f *Flags) Enabled() bool { return f.SigningKey != "" }

// Open validates the flags and returns a Recorder on a new chain named
// "<component>.<host>.<start time>". It fails, rather than running without a
// record, when the key cannot be read or the store refuses (for example a
// bucket without Object Lock). Credentials for the store come from the
// environment (see ObjectLockConfig and AzureBlobConfig).
func (f *Flags) Open(ctx context.Context, component string) (*Recorder, error) {
	stores := 0
	for _, where := range []string{f.Dir, f.S3.Bucket, f.Azure.ContainerURL} {
		if where != "" {
			stores++
		}
	}
	if !f.Enabled() {
		if stores > 0 {
			return nil, errors.New("--audit-s3-bucket, --audit-azure-container-url and --audit-dir need --audit-signing-key")
		}
		return nil, nil
	}
	if stores != 1 {
		return nil, errors.New("--audit-signing-key needs exactly one of --audit-s3-bucket, --audit-azure-container-url or --audit-dir")
	}
	keyPEM, err := os.ReadFile(f.SigningKey) // #nosec G304 -- operator-supplied path
	if err != nil {
		return nil, fmt.Errorf("reading --audit-signing-key: %w", err)
	}
	key, err := ParsePrivateKey(keyPEM)
	if err != nil {
		return nil, fmt.Errorf("loading --audit-signing-key: %w", err)
	}
	var store Store = DirStore{Root: f.Dir}
	switch {
	case f.S3.Bucket != "":
		store, err = NewObjectLockStore(ctx, f.S3)
	case f.Azure.ContainerURL != "":
		azure := f.Azure
		azure.Retention = f.S3.Retention // --audit-retention
		store, err = NewAzureBlobStore(ctx, azure)
	}
	if err != nil {
		return nil, err
	}
	host, err := os.Hostname()
	if err != nil {
		host = "unknown"
	}
	rec, err := NewRecorder(Config{
		Chain: ChainID(component, host, time.Now()), Key: key, Store: store, MaxPending: f.MaxPending,
		MaxPendingBytes: f.MaxPendingMiB << 20,
	})
	if err != nil {
		return nil, err
	}
	return rec, nil
}

// ChainID returns "<component>.<host>.<start>", with any character a chain id
// does not allow in host replaced by '-'. In Kubernetes the host is the pod
// name, so every process lifetime gets its own chain.
func ChainID(component, host string, start time.Time) string {
	host = strings.Map(func(r rune) rune {
		if r == '.' || r == '_' || r == '-' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return r
		}
		return '-'
	}, host)
	const maxHost = 120
	if len(host) > maxHost {
		host = host[:maxHost]
	}
	return component + "." + host + "." + start.UTC().Format("20060102T150405Z")
}
