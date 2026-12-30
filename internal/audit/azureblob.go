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
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/streaming"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
)

// ErrNoVersionImmutability means the container does not support version-level
// immutability, so segments written to it could be deleted or overwritten.
var ErrNoVersionImmutability = errors.New("container does not have version-level immutability enabled")

// AzureBlobConfig locates an Azure Blob Storage container with version-level
// immutability enabled.
type AzureBlobConfig struct {
	// ContainerURL is https://<account>.blob.core.windows.net/<container>.
	// Credentials do not belong in it: they come from the workload or managed
	// identity, the AZURE_* environment variables or the Azure CLI's login.
	ContainerURL string
	// Prefix, if set, is prepended to every segment name.
	Prefix string
	// Retention is how long each segment is locked; zero means DefaultRetention.
	Retention time.Duration
}

// AzureBlobStore is a Store on an Azure Blob Storage container. Every segment
// is written once, in one request with a locked immutability policy: until it
// expires nobody, including the account's owner, can delete or change that
// version or shorten its policy. Overwrites and deletes leave it in place as an
// earlier version; Get reads the first version and History reports the rest.
type AzureBlobStore struct {
	client    *container.Client
	prefix    string
	retention time.Duration
	now       func() time.Time
}

// NewAzureBlobStore connects to the container and fails, closed, unless
// version-level immutability is enabled on it.
func NewAzureBlobStore(ctx context.Context, cfg AzureBlobConfig) (*AzureBlobStore, error) {
	u, err := url.Parse(cfg.ContainerURL)
	if err != nil {
		return nil, errors.New("the Azure container URL cannot be parsed") // the error would repeat it
	}
	if u.Scheme != "https" || u.Host == "" || strings.Trim(u.Path, "/") == "" {
		return nil, errors.New("the Azure container URL must be https://<account>.blob.core.windows.net/<container>")
	}
	if u.RawQuery != "" || u.User != nil {
		return nil, errors.New("the Azure container URL must not carry credentials (a SAS token): use an identity")
	}
	cred, err := azidentity.NewDefaultAzureCredential(nil)
	if err != nil {
		return nil, fmt.Errorf("finding Azure credentials: %w", err)
	}
	client, err := container.NewClient(cfg.ContainerURL, cred, nil)
	if err != nil {
		return nil, err
	}
	return newAzureBlobStore(ctx, client, cfg)
}

func newAzureBlobStore(ctx context.Context, client *container.Client, cfg AzureBlobConfig) (*AzureBlobStore, error) {
	retention, err := checkedRetention(cfg.Retention)
	if err != nil {
		return nil, err
	}
	props, err := client.GetProperties(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("reading the properties of the Azure container: %w", err)
	}
	if enabled := props.IsImmutableStorageWithVersioningEnabled; enabled == nil || !*enabled {
		return nil, ErrNoVersionImmutability
	}
	return &AzureBlobStore{client: client, prefix: keyPrefix(cfg.Prefix), retention: retention, now: time.Now}, nil
}

func (s *AzureBlobStore) key(name string) (string, error) {
	if err := validName(name); err != nil {
		return "", err
	}
	return s.prefix + name, nil
}

// Put implements Store. The write is conditional (If-None-Match: *), so it
// never adds a version on top of an existing segment.
func (s *AzureBlobStore) Put(ctx context.Context, name string, data []byte) error {
	key, err := s.key(name)
	if err != nil {
		return err
	}
	_, err = s.client.NewBlockBlobClient(key).Upload(ctx, streaming.NopCloser(bytes.NewReader(data)), &blockblob.UploadOptions{
		HTTPHeaders:                  &blob.HTTPHeaders{BlobContentType: to.Ptr("application/json")},
		TransactionalValidation:      blob.TransferValidationTypeComputeCRC64(),
		ImmutabilityPolicyMode:       to.Ptr(blob.ImmutabilityPolicySettingLocked),
		ImmutabilityPolicyExpiryTime: to.Ptr(s.now().Add(s.retention).UTC()),
		AccessConditions: &blob.AccessConditions{
			ModifiedAccessConditions: &blob.ModifiedAccessConditions{IfNoneMatch: to.Ptr(azcore.ETagAny)},
		},
	})
	if err == nil {
		return nil
	}
	if !bloberror.HasCode(err, bloberror.BlobAlreadyExists, bloberror.ConditionNotMet, bloberror.BlobImmutableDueToPolicy) {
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

// List implements Store. A name is listed while any version of it exists, even
// if a delete hides it from a plain listing.
func (s *AzureBlobStore) List(ctx context.Context) ([]string, error) {
	versions, err := s.versions(ctx, s.prefix)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(versions))
	for key := range versions {
		names = append(names, strings.TrimPrefix(key, s.prefix))
	}
	sort.Strings(names)
	return names, nil
}

// Get implements Store. It reads the first version written under name.
func (s *AzureBlobStore) Get(ctx context.Context, name string) ([]byte, error) {
	key, err := s.key(name)
	if err != nil {
		return nil, err
	}
	versions, err := s.versions(ctx, key)
	if err != nil {
		return nil, err
	}
	if len(versions[key]) == 0 {
		return nil, fmt.Errorf("%s: object not found", name)
	}
	first, err := s.client.NewBlobClient(key).WithVersionID(*versions[key][0].VersionID)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", key, err)
	}
	resp, err := first.DownloadStream(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", key, err)
	}
	body := resp.NewRetryReader(ctx, nil)
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(io.LimitReader(body, maxObjectBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", key, err)
	}
	if len(data) > maxObjectBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", key, maxObjectBytes)
	}
	return data, nil
}

// History implements HistoryChecker: it reports names written more than once,
// deleted names, and first versions without a locked immutability policy.
func (s *AzureBlobStore) History(ctx context.Context) ([]string, error) {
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
		vs, name := versions[key], strings.TrimPrefix(key, s.prefix)
		if len(vs) > 1 {
			problems = append(problems, fmt.Sprintf("%s was written %d times; the first version is the one verified", name, len(vs)))
		}
		// Deleting a blob leaves its versions, none of them the current one.
		if last := vs[len(vs)-1]; last.IsCurrentVersion == nil || !*last.IsCurrentVersion {
			problems = append(problems, name+" has no current version: something deleted it")
		}
		p := vs[0].Properties
		if p == nil || p.ImmutabilityPolicyExpiresOn == nil || p.ImmutabilityPolicyMode == nil ||
			!strings.EqualFold(string(*p.ImmutabilityPolicyMode), "locked") { // Azure and its SDK differ in case
			problems = append(problems, name+" is not under a locked immutability policy")
		}
	}
	return problems, nil
}

// versions lists every version under prefix, by key, oldest first.
func (s *AzureBlobStore) versions(ctx context.Context, prefix string) (map[string][]*container.BlobItem, error) {
	out := map[string][]*container.BlobItem{}
	pager := s.client.NewListBlobsFlatPager(&container.ListBlobsFlatOptions{
		Prefix: &prefix, Include: container.ListBlobsInclude{Versions: true, ImmutabilityPolicy: true},
	})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing the Azure container: %w", err)
		}
		if page.Segment == nil {
			continue
		}
		for _, item := range page.Segment.BlobItems {
			if item.Name == nil || item.VersionID == nil {
				return nil, errors.New("the Azure container lists a blob without a version: is versioning enabled?")
			}
			out[*item.Name] = append(out[*item.Name], item)
		}
	}
	for _, vs := range out {
		// A version's ID is the time it was written, in one fixed format.
		sort.Slice(vs, func(i, j int) bool { return *vs[i].VersionID < *vs[j].VersionID })
	}
	return out, nil
}
