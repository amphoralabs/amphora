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

package modelverify

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// TestReferenceSignature verifies a signature written by the OpenSSF
// reference tool (testdata/make-reference.sh, model-signing 1.1.1), so the
// format the other tests sign in cannot drift from the real one unnoticed.
func TestReferenceSignature(t *testing.T) {
	pub, err := os.ReadFile("testdata/model.pub")
	if err != nil {
		t.Fatal(err)
	}
	sig, err := os.ReadFile("testdata/model.sig")
	if err != nil {
		t.Fatal(err)
	}
	v, err := NewFromPEM(pub)
	if err != nil {
		t.Fatal(err)
	}

	res, err := v.Verify(context.Background(), "testdata/model", sig)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	// .gitattributes and .github/ are ignored by the reference tool's defaults.
	if res.Name != "model" || res.Files != 5 {
		t.Fatalf("result = %+v, want model \"model\" with 5 files", res)
	}

	tampered := copyDir(t, "testdata/model")
	shard := filepath.Join(tampered, "weights", "model-00002-of-00002.safetensors")
	if err := os.WriteFile(shard, []byte("swapped\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Verify(context.Background(), tampered, sig); !errors.Is(err, ErrModelMismatch) {
		t.Fatalf("tampered copy: Verify = %v, want %v", err, ErrModelMismatch)
	}
}

func copyDir(t *testing.T, src string) string {
	t.Helper()
	dst := t.TempDir()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}
