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
	"crypto/elliptic"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ms "github.com/amphoralabs/amphora/internal/modelverify/modelsigntest"
)

const (
	weightsFile = "weights/model.safetensors"
	configFile  = "config.json"
	ignoredFile = ".git/HEAD"
	nestedFile  = "a/b"
	dashFile    = "a-c"
	modelName   = "tiny"
)

type resource = ms.Resource

var (
	payload              = ms.Statement
	defaultSerialization = ms.DefaultSerialization
	writeModel           = ms.WriteFiles
)

func digestOf(data string) string { return ms.File("", data).Digest }

func sign(t *testing.T, k ms.Key, statement any) []byte { return ms.Sign(t, k, statement) }

func newVerifier(t *testing.T, k ms.Key) *Verifier {
	t.Helper()
	v, err := NewFromPEM(k.PublicPEM)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

var modelFiles = map[string]string{
	weightsFile: ms.Safetensors("tensor bytes"),
	configFile:  `{"hidden_size":8}`,
	// "a/b" sorts before "a-c" by path component but after it as a string:
	// verification must not depend on the order the signer listed files in.
	nestedFile: "nested",
	dashFile:   "dash",
}

// withFiles returns modelFiles with set added or replaced and drop removed.
func withFiles(set map[string]string, drop ...string) map[string]string {
	out := make(map[string]string, len(modelFiles)+len(set))
	for n, d := range modelFiles {
		out[n] = d
	}
	for n, d := range set {
		out[n] = d
	}
	for _, n := range drop {
		delete(out, n)
	}
	return out
}

// signedResources lists modelFiles in the reference signer's order (by path
// component).
func signedResources() []resource {
	names := []string{nestedFile, dashFile, configFile, weightsFile}
	res := make([]resource, 0, len(names))
	for _, n := range names {
		res = append(res, ms.File(n, modelFiles[n]))
	}
	return res
}

func TestVerifyAcceptsSignedModel(t *testing.T) {
	for _, tc := range []struct {
		name  string
		curve elliptic.Curve
	}{
		{"P-256", elliptic.P256()},
		{"P-384", elliptic.P384()},
		{"P-521", elliptic.P521()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := ms.NewKeyOn(t, tc.curve)
			files := map[string]string{ignoredFile: "ref: main", ".gitattributes": "x"}
			for n, d := range modelFiles {
				files[n] = d
			}
			dir := writeModel(t, files)
			st := payload(modelName, signedResources(), defaultSerialization())
			res, err := newVerifier(t, k).Verify(context.Background(), dir, sign(t, k, st))
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			subject := st["subject"].([]map[string]any)[0]["digest"].(map[string]string)[sha256Name]
			if res.Name != modelName || res.Files != len(modelFiles) || res.Digest != subject {
				t.Fatalf("result = %+v, want name tiny, %d files, digest %s", res, len(modelFiles), subject)
			}
		})
	}
}

// TestVerifyFailsClosed proves a model that is not exactly what was signed,
// or whose signature cannot be trusted, is refused.
func TestVerifyFailsClosed(t *testing.T) {
	k := ms.NewKey(t)
	other := ms.NewKey(t)
	good := sign(t, k, payload(modelName, signedResources(), defaultSerialization()))

	withSer := func(change func(map[string]any)) []byte {
		ser := defaultSerialization()
		change(ser)
		return sign(t, k, payload(modelName, signedResources(), ser))
	}
	withRes := func(change func([]resource) []resource) []byte {
		return sign(t, k, payload(modelName, change(signedResources()), defaultSerialization()))
	}
	tamperedPayload := func() []byte {
		var b map[string]any
		_ = json.Unmarshal(good, &b)
		env := b["dsseEnvelope"].(map[string]any)
		body, _ := base64.StdEncoding.DecodeString(env["payload"].(string))
		altered := strings.Replace(string(body), `"tiny"`, `"tinx"`, 1)
		if altered == string(body) {
			t.Fatal("test payload has no model name to alter")
		}
		env["payload"] = base64.StdEncoding.EncodeToString([]byte(altered))
		out, _ := json.Marshal(b)
		return out
	}

	for _, tc := range []struct {
		name   string
		files  map[string]string // nil: modelFiles
		bundle []byte
		want   error
		msg    string
	}{
		{name: "signed by another key", bundle: sign(t, other, payload(modelName, signedResources(),
			defaultSerialization())), want: ErrSignatureInvalid},
		{name: "payload altered after signing", bundle: tamperedPayload(), want: ErrSignatureInvalid},
		{name: "not a bundle", bundle: []byte(`{"nope":true}`), want: ErrSignatureInvalid},
		{name: "changed weights", files: withFiles(map[string]string{weightsFile: "evil"}), bundle: good, want: ErrModelMismatch, msg: "1 changed (" + weightsFile},
		{name: "unsigned extra file", files: withFiles(map[string]string{"pickle.bin": "x"}), bundle: good, want: ErrModelMismatch, msg: "1 unsigned (pickle.bin)"},
		{name: "missing file", files: withFiles(nil, weightsFile), bundle: good, want: ErrModelMismatch, msg: "1 missing (" + weightsFile},
		{name: "legacy predicate", bundle: sign(t, k, func() map[string]any {
			st := payload(modelName, signedResources(), defaultSerialization())
			st["predicateType"] = "https://model_signing/Digests/v0.1"
			return st
		}()), want: ErrUnsupported},
		{name: "blake3", bundle: withSer(func(s map[string]any) { s["hash_type"] = "blake3" }), want: ErrUnsupported},
		{name: "sharded", bundle: withSer(func(s map[string]any) { s["method"] = "shards" }), want: ErrUnsupported},
		{name: "root digest does not match files", bundle: sign(t, k, func() map[string]any {
			st := payload(modelName, signedResources(), defaultSerialization())
			st["subject"].([]map[string]any)[0]["digest"] = map[string]string{sha256Name: digestOf("other")}
			return st
		}()), want: ErrUnsupported},
		{name: "path escapes the model", bundle: withRes(func(r []resource) []resource {
			return append(r, resource{Name: "../etc/passwd", Algorithm: sha256Name, Digest: digestOf("x")})
		}), want: ErrUnsupported},
		{name: "file listed twice", bundle: withRes(func(r []resource) []resource {
			return append(r, r[0])
		}), want: ErrUnsupported},
		{name: "wrong payload type", bundle: ms.SignRaw(t, k, "text/plain", []byte("{}")), want: ErrUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := tc.files
			if files == nil {
				files = modelFiles
			}
			_, err := newVerifier(t, k).Verify(context.Background(), writeModel(t, files), tc.bundle)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Verify = %v, want %v", err, tc.want)
			}
			if tc.msg != "" && !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("Verify = %q, want it to mention %q", err, tc.msg)
			}
		})
	}
}

func TestVerifyIgnorePaths(t *testing.T) {
	k := ms.NewKey(t)
	files := map[string]string{"cache/blob": "unsigned", "cachefile": "signed"}
	dir := writeModel(t, files)
	res := []resource{{Name: "cachefile", Algorithm: sha256Name, Digest: digestOf("signed")}}
	ser := defaultSerialization()
	// "cache" covers cache/blob but not cachefile; paths outside the model
	// are dropped, as in the reference implementation.
	ser["ignore_paths"] = []string{"cache/", "../outside", "/abs"}
	if _, err := newVerifier(t, k).Verify(context.Background(), dir, sign(t, k, payload("m", res, ser))); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

func TestVerifySymlinks(t *testing.T) {
	k := ms.NewKey(t)
	const realName, linkName, data = "real", "link", "data"
	res := []resource{ms.File(realName, data), ms.File(linkName, data)}
	setup := func(t *testing.T, dirLink bool) string {
		dir := writeModel(t, map[string]string{realName: data})
		if dirLink {
			outside := writeModel(t, map[string]string{"hidden": "unsigned"})
			if err := os.Symlink(outside, filepath.Join(dir, linkName)); err != nil {
				t.Fatal(err)
			}
		} else if err := os.Symlink(realName, filepath.Join(dir, linkName)); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	allow := func(allowed bool) []byte {
		ser := defaultSerialization()
		ser["allow_symlinks"] = allowed
		return sign(t, k, payload("m", res, ser))
	}

	v := newVerifier(t, k)
	if _, err := v.Verify(context.Background(), setup(t, false), allow(true)); err != nil {
		t.Fatalf("allowed file symlink: %v", err)
	}
	if _, err := v.Verify(context.Background(), setup(t, false), allow(false)); !errors.Is(err, ErrModelMismatch) {
		t.Fatalf("symlink not allowed: Verify = %v, want %v", err, ErrModelMismatch)
	}
	if _, err := v.Verify(context.Background(), setup(t, true), allow(true)); !errors.Is(err, ErrModelMismatch) {
		t.Fatalf("directory symlink: Verify = %v, want %v", err, ErrModelMismatch)
	}
}

func TestVerifyOperationalErrors(t *testing.T) {
	k := ms.NewKey(t)
	v := newVerifier(t, k)
	good := sign(t, k, payload(modelName, signedResources(), defaultSerialization()))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := v.Verify(ctx, writeModel(t, modelFiles), good)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: Verify = %v, want %v", err, context.Canceled)
	}

	_, err = v.Verify(context.Background(), filepath.Join(t.TempDir(), "absent"), good)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("absent dir: Verify = %v, want %v", err, os.ErrNotExist)
	}

	big := make([]byte, MaxSignatureBytes+1)
	if _, err := v.Verify(context.Background(), writeModel(t, modelFiles), big); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("oversized bundle: Verify = %v, want %v", err, ErrUnsupported)
	}
}

func TestNewFromPEMRejectsGarbage(t *testing.T) {
	if _, err := NewFromPEM([]byte("not a key")); err == nil {
		t.Fatal("NewFromPEM accepted a non-key")
	}
}
