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

// Package modelsigntest signs model directories in tests, in the format
// `model_signing sign key` and `model_signing sign certificate` (OpenSSF
// Model Signing v1.x) write: a Sigstore v0.3 bundle with a public-key hint or
// a certificate chain, no transparency-log entry, and a DSSE envelope over an
// in-toto statement listing every file's SHA-256.
package modelsigntest

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"

	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	protodsse "github.com/sigstore/protobuf-specs/gen/pb-go/dsse"
	"google.golang.org/protobuf/encoding/protojson"
)

const (
	// PayloadType is the DSSE payload type of an in-toto statement.
	PayloadType   = "application/vnd.in-toto+json"
	statementType = "https://in-toto.io/Statement/v1"
	predicateType = "https://model_signing/signature/v1.0"
	bundleType    = "application/vnd.dev.sigstore.bundle.v0.3+json"
	sha256Name    = "sha256"
)

// TB is the part of testing.TB the helpers use, so Ginkgo's GinkgoT() works too.
type TB interface {
	Helper()
	Fatal(args ...any)
	TempDir() string
}

// Key is an ECDSA signing key and its PEM public key.
type Key struct {
	Priv      *ecdsa.PrivateKey
	PublicPEM []byte
	hash      crypto.Hash
}

// NewKey returns a P-256 key, the curve the reference tool's examples use.
func NewKey(t TB) Key {
	return NewKeyOn(t, elliptic.P256())
}

// NewKeyOn returns a key on curve, hashing as the reference tool does for it.
func NewKeyOn(t TB, curve elliptic.Curve) Key {
	t.Helper()
	hash := map[int]crypto.Hash{256: crypto.SHA256, 384: crypto.SHA384, 521: crypto.SHA512}[curve.Params().BitSize]
	priv, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return Key{Priv: priv, PublicPEM: pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), hash: hash}
}

// Resource is one signed file.
type Resource struct {
	Name      string `json:"name"`
	Algorithm string `json:"algorithm"`
	Digest    string `json:"digest"`
}

// File returns the Resource for a file with the given contents.
func File(name, data string) Resource {
	d := sha256.Sum256([]byte(data))
	return Resource{Name: name, Algorithm: sha256Name, Digest: hex.EncodeToString(d[:])}
}

// DefaultSerialization is what the reference tool records by default.
func DefaultSerialization() map[string]any {
	return map[string]any{
		"method": "files", "hash_type": sha256Name, "allow_symlinks": false,
		"ignore_paths": []string{".git/", ".gitattributes", ".github/", ".gitignore"},
	}
}

// Statement returns the in-toto statement for a model, with the subject's
// root digest computed over res in order.
func Statement(name string, res []Resource, serialization map[string]any) map[string]any {
	root := sha256.New()
	for _, r := range res {
		d, _ := hex.DecodeString(r.Digest)
		root.Write(d)
	}
	return map[string]any{
		"_type": statementType,
		"subject": []map[string]any{{
			"name":   name,
			"digest": map[string]string{sha256Name: hex.EncodeToString(root.Sum(nil))},
		}},
		"predicateType": predicateType,
		"predicate":     map[string]any{"serialization": serialization, "resources": res},
	}
}

// Sign returns a bundle signing statement with k.
func Sign(t TB, k Key, statement any) []byte {
	t.Helper()
	body, err := json.MarshalIndent(statement, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return SignRaw(t, k, PayloadType, body)
}

// SignRaw returns a bundle signing body as payloadType with k.
func SignRaw(t TB, k Key, payloadType string, body []byte) []byte {
	t.Helper()
	hint := sha256.Sum256(k.PublicPEM)
	return signBundle(t, k, payloadType, body, &protobundle.VerificationMaterial{
		Content: &protobundle.VerificationMaterial_PublicKey{
			PublicKey: &protocommon.PublicKeyIdentifier{Hint: hex.EncodeToString(hint[:])},
		},
	})
}

// SignWithChain returns a bundle signing statement with k, carrying chain
// (DER, signing certificate first), as `model_signing sign certificate`
// writes it.
func SignWithChain(t TB, k Key, chain [][]byte, statement any) []byte {
	t.Helper()
	body, err := json.MarshalIndent(statement, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	certs := make([]*protocommon.X509Certificate, len(chain))
	for i, der := range chain {
		certs[i] = &protocommon.X509Certificate{RawBytes: der}
	}
	return signBundle(t, k, PayloadType, body, &protobundle.VerificationMaterial{
		Content: &protobundle.VerificationMaterial_X509CertificateChain{
			X509CertificateChain: &protocommon.X509CertificateChain{Certificates: certs},
		},
	})
}

func signBundle(t TB, k Key, payloadType string, body []byte, material *protobundle.VerificationMaterial) []byte {
	t.Helper()
	h := k.hash.New()
	// DSSE v1 pre-authentication encoding.
	h.Write(fmt.Appendf(nil, "DSSEv1 %d %s %d %s", len(payloadType), payloadType, len(body), body))
	sig, err := ecdsa.SignASN1(rand.Reader, k.Priv, h.Sum(nil))
	if err != nil {
		t.Fatal(err)
	}
	out, err := protojson.Marshal(&protobundle.Bundle{
		MediaType:            bundleType,
		VerificationMaterial: material,
		Content: &protobundle.Bundle_DsseEnvelope{DsseEnvelope: &protodsse.Envelope{
			Payload:     body,
			PayloadType: payloadType,
			Signatures:  []*protodsse.Signature{{Sig: sig}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// SignDir signs every regular file under dir with the default serialization,
// as `model_signing sign key dir` would (no git files in dir).
func SignDir(t TB, k Key, name, dir string) []byte {
	t.Helper()
	var res []Resource
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		res = append(res, File(filepath.ToSlash(rel), string(data)))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(res, func(i, j int) bool { return res[i].Name < res[j].Name })
	return Sign(t, k, Statement(name, res, DefaultSerialization()))
}

// WriteFiles writes files (slash paths to contents) under a new temporary
// directory and returns it.
func WriteFiles(t TB, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, data := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// Safetensors returns the content of a safetensors file with one tensor
// holding data.
func Safetensors(data string) string {
	header := fmt.Sprintf(`{"t":{"dtype":"U8","shape":[%[1]d],"data_offsets":[0,%[1]d]}}`, len(data))
	return string(binary.LittleEndian.AppendUint64(nil, uint64(len(header)))) + header + data
}
