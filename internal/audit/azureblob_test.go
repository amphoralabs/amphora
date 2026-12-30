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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/streaming"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
)

const testAzureURL = "https://account.blob.core.windows.net/audit"

// With envAzureURL set the tests below run against that container (signed in as
// DefaultAzureCredential finds; what they write stays locked for a day).
// Otherwise they run against fakeAzure.
const envAzureURL = "AMPHORA_TEST_AZURE_CONTAINER_URL"

// fakeAzure answers the Blob Storage calls the store makes, for one container
// with versioning: enough to test the store, not Azure's own guarantees.
type fakeAzure struct {
	mu        sync.Mutex
	immutable bool
	pageSize  int
	order     []string
	blobs     map[string]*fakeBlob
	writes    int
}

type fakeBlob struct {
	versions []fakeVersion
	deleted  bool
}

type fakeVersion struct{ id, data, mode, until string }

func (f *fakeAzure) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fail := func(status int, code string) {
		w.Header().Set("x-ms-error-code", code)
		w.WriteHeader(status)
	}
	q, name := r.URL.Query(), strings.TrimPrefix(r.URL.Path, "/audit/")
	switch {
	case q.Get("comp") == "list":
		f.list(w, q.Get("prefix"), q.Get("marker"))
	case q.Get("restype") == "container":
		w.Header().Set("x-ms-immutable-storage-with-versioning-enabled", fmt.Sprint(f.immutable))
	case r.Method == http.MethodPut:
		b := f.blobs[name]
		if b != nil && !b.deleted && r.Header.Get("If-None-Match") == "*" {
			fail(http.StatusConflict, "BlobAlreadyExists")
			return
		}
		if b == nil {
			b = &fakeBlob{}
			f.blobs[name] = b
			f.order = append(f.order, name)
		}
		data, _ := io.ReadAll(r.Body)
		f.writes++
		b.deleted = false
		b.versions = append(b.versions, fakeVersion{
			id: fmt.Sprintf("2026-01-01T00:00:00.%07dZ", f.writes), data: string(data),
			mode: r.Header.Get("x-ms-immutability-policy-mode"), until: r.Header.Get("x-ms-immutability-policy-until-date"),
		})
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodDelete:
		b := f.blobs[name]
		if strings.EqualFold(b.versions[len(b.versions)-1].mode, "locked") { // as Azure does
			fail(http.StatusConflict, "BlobImmutableDueToPolicy")
			return
		}
		b.deleted = true
		w.WriteHeader(http.StatusAccepted)
	default:
		for _, v := range f.blobs[name].versions {
			if v.id == q.Get("versionid") {
				_, _ = io.WriteString(w, v.data)
				return
			}
		}
		fail(http.StatusNotFound, "BlobNotFound")
	}
}

func (f *fakeAzure) list(w http.ResponseWriter, prefix, marker string) {
	var items []string
	for _, name := range f.order {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		b := f.blobs[name]
		for i, v := range b.versions {
			policy := ""
			if v.mode != "" {
				policy = fmt.Sprintf("<ImmutabilityPolicyUntilDate>%s</ImmutabilityPolicyUntilDate>"+
					"<ImmutabilityPolicyMode>%s</ImmutabilityPolicyMode>", v.until, strings.ToLower(v.mode))
			}
			current := ""
			if i == len(b.versions)-1 && !b.deleted {
				current = "<IsCurrentVersion>true</IsCurrentVersion>"
			}
			items = append(items, fmt.Sprintf("<Blob><Name>%s</Name><VersionId>%s</VersionId>%s<Properties>%s</Properties></Blob>",
				name, v.id, current, policy))
		}
	}
	from, next := 0, ""
	_, _ = fmt.Sscan(marker, &from)
	to := min(from+f.pageSize, len(items))
	if to < len(items) {
		next = fmt.Sprint(to)
	}
	w.Header().Set("Content-Type", "application/xml")
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><EnumerationResults><Blobs>%s</Blobs><NextMarker>%s</NextMarker></EnumerationResults>`,
		strings.Join(items[from:to], ""), next)
}

type azureFixture struct {
	t      *testing.T
	raw    *container.Client
	prefix string
}

func newAzureFixture(t *testing.T) *azureFixture {
	t.Helper()
	if u := os.Getenv(envAzureURL); u != "" {
		cred, err := azidentity.NewDefaultAzureCredential(nil)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := container.NewClient(u, cred, nil)
		if err != nil {
			t.Fatal(err)
		}
		run := make([]byte, 6)
		if _, err := rand.Read(run); err != nil {
			t.Fatal(err)
		}
		return &azureFixture{t: t, raw: raw, prefix: testPrefix + "-" + hex.EncodeToString(run)}
	}
	return &azureFixture{t: t, raw: fakeClient(t, true), prefix: testPrefix}
}

func fakeClient(t *testing.T, immutable bool) *container.Client {
	t.Helper()
	srv := httptest.NewServer(&fakeAzure{immutable: immutable, pageSize: 2, blobs: map[string]*fakeBlob{}})
	t.Cleanup(srv.Close)
	raw, err := container.NewClientWithNoCredential(srv.URL+"/audit", nil)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (f *azureFixture) store() *AzureBlobStore {
	f.t.Helper()
	s, err := newAzureBlobStore(context.Background(), f.raw, AzureBlobConfig{Prefix: f.prefix, Retention: testRetention})
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *azureFixture) key(index uint64) string {
	return f.prefix + "/" + SegmentName(testChain, index)
}

func (f *azureFixture) overwrite(key, data string) {
	f.t.Helper()
	if _, err := f.raw.NewBlockBlobClient(key).Upload(context.Background(),
		streaming.NopCloser(strings.NewReader(data)), nil); err != nil {
		f.t.Fatalf("writing %s: %v", key, err)
	}
}

func TestAzureBlobStoreRoundTrip(t *testing.T) {
	f := newAzureFixture(t)
	priv, pub := newKey(t)
	recordChain(t, priv, f.store())
	cr := verifyOne(t, f.store(), pub)
	if len(cr.Problems) > 0 || cr.Entries != 12 || !cr.Stopped {
		t.Fatalf("report = %+v, want 12 entries, stopped, no problems", cr)
	}
	versions, err := f.store().versions(context.Background(), f.key(0))
	if err != nil || len(versions[f.key(0)]) != 1 {
		t.Fatalf("versions = %v, %v; want one", versions, err)
	}
	until := versions[f.key(0)][0].Properties.ImmutabilityPolicyExpiresOn
	if want := time.Now().Add(testRetention); until == nil || until.Before(want.Add(-time.Hour)) || until.After(want) {
		t.Fatalf("locked until %v, want about %v", until, want)
	}
}

func TestAzureBlobStoreIsCreateOnly(t *testing.T) {
	s := newAzureFixture(t).store()
	ctx := context.Background()
	name, first := SegmentName(testChain, 0), []byte(`{"a":1}`)
	for range 2 { // the second is a retry with the same content
		if err := s.Put(ctx, name, first); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Put(ctx, name, []byte(`{"a":2}`)); !errors.Is(err, ErrConflict) {
		t.Fatalf("different content = %v, want ErrConflict", err)
	}
	if got, err := s.Get(ctx, name); err != nil || !bytes.Equal(got, first) {
		t.Fatalf("Get = %q, %v; want the first write", got, err)
	}
	if problems, err := s.History(ctx); err != nil || len(problems) > 0 {
		t.Fatalf("History = %v, %v; want nothing", problems, err)
	}
	if err := s.Put(ctx, "../escape.json", []byte("x")); err == nil {
		t.Fatal("Put accepted a name escaping the prefix")
	}
	if _, err := s.Get(ctx, SegmentName(testChain, 1)); err == nil {
		t.Fatal("Get found a segment that was never written")
	}
}

func TestAzureBlobStoreRefusesAnUnlockedContainer(t *testing.T) {
	ctx := context.Background()
	if _, err := newAzureBlobStore(ctx, fakeClient(t, false), AzureBlobConfig{}); !errors.Is(err, ErrNoVersionImmutability) {
		t.Fatalf("container without immutability: %v, want ErrNoVersionImmutability", err)
	}
	if _, err := newAzureBlobStore(ctx, fakeClient(t, true), AzureBlobConfig{Retention: time.Hour}); err == nil {
		t.Fatal("retention under one day accepted")
	}
	for _, u := range []string{"", "account/audit", "http://account.blob.core.windows.net/audit",
		"https://account.blob.core.windows.net", testAzureURL + "?sv=1&sig=secret", "https://u:secret@account/audit", "https://%zz/secret"} {
		_, err := NewAzureBlobStore(ctx, AzureBlobConfig{ContainerURL: u})
		if err == nil {
			t.Errorf("%q accepted", u)
		} else if strings.Contains(err.Error(), "secret") {
			t.Errorf("the error repeats a credential: %v", err)
		}
	}
}

// TestAzureBlobRecordSurvivesTampering acts as someone holding all access to
// the container: the original segments still verify, and every attempt to
// change or remove them is reported.
func TestAzureBlobRecordSurvivesTampering(t *testing.T) {
	f := newAzureFixture(t)
	priv, pub := newKey(t)
	recordChain(t, priv, f.store())
	ctx := context.Background()

	f.overwrite(f.key(1), `{"forged":true}`)
	if _, err := f.raw.NewBlobClient(f.key(2)).Delete(ctx, nil); err == nil {
		t.Fatal("a locked segment was deleted")
	}
	f.overwrite(f.key(2), `{"unlocked":true}`)
	if _, err := f.raw.NewBlobClient(f.key(2)).Delete(ctx, nil); err != nil {
		t.Fatalf("deleting the unlocked version on top: %v", err)
	}
	if os.Getenv(envAzureURL) != "" { // Azure's guarantee, which the fake cannot show
		versions, err := f.store().versions(ctx, f.key(0))
		if err != nil {
			t.Fatal(err)
		}
		locked, err := f.raw.NewBlobClient(f.key(0)).WithVersionID(*versions[f.key(0)][0].VersionID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := locked.DeleteImmutabilityPolicy(ctx, nil); err == nil {
			t.Fatal("the lock of a version was removed")
		}
		earlier := time.Now().Add(time.Hour)
		if _, err := locked.SetImmutabilityPolicy(ctx, earlier, nil); err == nil {
			t.Fatal("the lock of a version was shortened")
		}
		overwritten, err := f.store().versions(ctx, f.key(1))
		if err != nil {
			t.Fatal(err)
		}
		first, err := f.raw.NewBlobClient(f.key(1)).WithVersionID(*overwritten[f.key(1)][0].VersionID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := first.Delete(ctx, nil); err == nil {
			t.Fatal("a locked earlier version was deleted")
		}
	}
	f.overwrite(f.prefix+"/rogue/000000000000.json", `{}`)

	rep, err := Verify(ctx, f.store(), []ed25519.PublicKey{pub})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range rep.Chains {
		if c.Chain == testChain && (len(c.Problems) > 0 || c.Entries != 12) {
			t.Fatalf("original chain = %+v, want intact with 12 entries", c)
		}
	}
	all := strings.Join(rep.Problems, "\n")
	for _, want := range []string{
		SegmentName(testChain, 1) + " was written 2 times",
		SegmentName(testChain, 2) + " has no current version",
		"rogue/000000000000.json is not under a locked immutability policy",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("problems do not mention %q:\n%s", want, all)
		}
	}
}
