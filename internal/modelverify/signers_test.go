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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ms "github.com/amphoralabs/amphora/internal/modelverify/modelsigntest"
)

const (
	refDir         = "testdata/reference"
	refIdentity    = "stefanb@us.ibm.com"
	refIssuer      = "https://sigstore.verify.ibm.com/oauth2"
	ngcDir         = "testdata/ngc"
	ngcSigner      = "certificate CN=NVIDIA Model Signing Issuer NGC 001,O=NVIDIA"
	refCertSigner  = "certificate CN=intermediate-ca"
	modelSignature = "model.sig"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustNew(t *testing.T, p Policy) *Verifier {
	t.Helper()
	v, err := New(p)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func refKeyless(identity, identityRegexp, issuer string, trustedRoot []byte) *Keyless {
	return &Keyless{Issuer: issuer, Identity: identity, IdentityRegexp: identityRegexp, TrustedRoot: trustedRoot}
}

// TestReferenceCertificateSignature verifies a signature the reference tool
// made with a certificate, trusting the root its own test trusts.
func TestReferenceCertificateSignature(t *testing.T) {
	dir := filepath.Join(refDir, "certificate")
	sig := readFixture(t, filepath.Join(dir, modelSignature))
	v := mustNew(t, Policy{CertificateRoots: string(readFixture(t, filepath.Join(refDir, "ca-cert.pem")))})
	res, err := v.Verify(context.Background(), dir, sig)
	if err != nil {
		t.Fatal(err)
	}
	if res.Files != 2 || res.Signer != refCertSigner {
		t.Fatalf("got %d files signed by %q", res.Files, res.Signer)
	}

	nvidia := mustNew(t, Policy{CertificateRoots: string(readFixture(t, filepath.Join(ngcDir,
		"nvidia-model-signing-root.pem")))})
	if _, err := nvidia.Verify(context.Background(), dir, sig); !errors.Is(err, ErrSignatureInvalid) {
		t.Fatalf("a chain to another root: got %v", err)
	}
}

// TestReferenceKeylessSignature verifies a signature the reference tool made
// keylessly on the public Sigstore instance.
func TestReferenceKeylessSignature(t *testing.T) {
	dir := filepath.Join(refDir, "sigstore")
	sig := readFixture(t, filepath.Join(dir, modelSignature))
	tr := readFixture(t, filepath.Join(refDir, "sigstore-trusted-root.json"))

	for _, k := range []*Keyless{
		refKeyless(refIdentity, "", refIssuer, tr),
		refKeyless("", `^[a-z]+@us\.ibm\.com$`, refIssuer, tr),
	} {
		res, err := mustNew(t, Policy{Keyless: k}).Verify(context.Background(), dir, sig)
		if err != nil {
			t.Fatal(err)
		}
		if want := "keyless " + refIdentity + " (" + refIssuer + ")"; res.Signer != want || res.Files != 2 {
			t.Fatalf("got %d files signed by %q, want %q", res.Files, res.Signer, want)
		}
	}

	for name, k := range map[string]*Keyless{
		"other identity": refKeyless("someone@us.ibm.com", "", refIssuer, tr),
		"other issuer":   refKeyless(refIdentity, "", "https://accounts.google.com", tr),
	} {
		if _, err := mustNew(t, Policy{Keyless: k}).Verify(context.Background(), dir, sig); !errors.Is(err,
			ErrSignatureInvalid) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

// TestSigstoreCertificateNeverTrustedAsRoot: an operator who puts the
// Sigstore CA among the certificate roots must not accept any Sigstore
// signature without its identity and transparency-log checks.
func TestSigstoreCertificateNeverTrustedAsRoot(t *testing.T) {
	dir := filepath.Join(refDir, "sigstore")
	var tr struct {
		CertificateAuthorities []struct {
			CertChain struct {
				Certificates []struct {
					RawBytes string `json:"rawBytes"`
				} `json:"certificates"`
			} `json:"certChain"`
		} `json:"certificateAuthorities"`
	}
	if err := json.Unmarshal(readFixture(t, filepath.Join(refDir, "sigstore-trusted-root.json")), &tr); err != nil {
		t.Fatal(err)
	}
	var roots []byte
	for _, ca := range tr.CertificateAuthorities {
		for _, c := range ca.CertChain.Certificates {
			der, err := base64.StdEncoding.DecodeString(c.RawBytes)
			if err != nil {
				t.Fatal(err)
			}
			roots = append(roots, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
		}
	}
	v := mustNew(t, Policy{CertificateRoots: string(roots)})
	_, err := v.Verify(context.Background(), dir, readFixture(t, filepath.Join(dir, modelSignature)))
	if !errors.Is(err, ErrSignatureInvalid) || !strings.Contains(err.Error(), "Sigstore certificate") {
		t.Fatalf("got %v", err)
	}
}

// TestNGCSignature checks the signature NVIDIA publishes for an NGC model
// against NVIDIA's root. NGC writes allow_symlinks as the string "false".
// With AMPHORA_NGC_MODEL_DIR set to the downloaded model, the files are
// verified as well.
func TestNGCSignature(t *testing.T) {
	sig := readFixture(t, filepath.Join(ngcDir, "result.sigstore"))
	v := mustNew(t, Policy{CertificateRoots: string(readFixture(t, filepath.Join(ngcDir,
		"nvidia-model-signing-root.pem")))})
	m, signer, err := v.verifySignature(sig)
	if err != nil {
		t.Fatal(err)
	}
	if signer != ngcSigner || len(m.files) != 4 || m.allowSymlinks {
		t.Fatalf("signer %q, %d files, symlinks %v", signer, len(m.files), m.allowSymlinks)
	}

	// Any change to the signed statement breaks NVIDIA's signature.
	var b map[string]any
	if err := json.Unmarshal(sig, &b); err != nil {
		t.Fatal(err)
	}
	env := b["dsseEnvelope"].(map[string]any)
	body, _ := base64.StdEncoding.DecodeString(env["payload"].(string))
	env["payload"] = base64.StdEncoding.EncodeToString([]byte(strings.Replace(string(body), "labels.txt",
		"labels.TXT", 1)))
	tampered, _ := json.Marshal(b)
	if _, _, err := v.verifySignature(tampered); !errors.Is(err, ErrSignatureInvalid) {
		t.Fatalf("tampered statement: got %v", err)
	}

	if dir := os.Getenv("AMPHORA_NGC_MODEL_DIR"); dir != "" {
		res, err := v.Verify(context.Background(), dir, sig)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("verified %d NGC files, digest %s, signed by %s", res.Files, res.Digest, res.Signer)
	}
}

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newTestCA(t *testing.T, name string, parent *testCA) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: time.Now().Add(48 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	signer, signerCert := key, tmpl
	if parent != nil {
		signer, signerCert = parent.key, parent.cert
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, signerCert, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return testCA{cert: c, key: key}
}

func (ca testCA) pem() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw}))
}

// issue returns a signing key and its certificate from ca.
func (ca testCA) issue(t *testing.T, edit func(*x509.Certificate)) (ms.Key, []byte) {
	t.Helper()
	k := ms.NewKey(t)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "model signer"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature,
	}
	if edit != nil {
		edit(tmpl)
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &k.Priv.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return k, der
}

// TestCertificateSignatures covers what the reference fixtures cannot: the
// signing certificate's purpose and dates, the chain, and the policy mix.
func TestCertificateSignatures(t *testing.T) {
	files := map[string]string{configFile: `{"a":1}`, weightsFile: ms.Safetensors("weights")}
	dir := writeModel(t, files)
	st := payload(modelName, []resource{ms.File(configFile, files[configFile]),
		ms.File(weightsFile, files[weightsFile])}, defaultSerialization())
	rootCA := newTestCA(t, "root", nil)
	inter := newTestCA(t, "intermediate", &rootCA)
	other := newTestCA(t, "other root", nil)
	trustRoot := Policy{CertificateRoots: rootCA.pem()}

	cases := []struct {
		name   string
		policy Policy
		edit   func(*x509.Certificate)
		chain  func(leaf []byte) [][]byte
		ok     bool
	}{
		{name: "chain to the root", policy: trustRoot, ok: true},
		{name: "code-signing purpose only", policy: trustRoot, ok: true, edit: func(c *x509.Certificate) {
			c.KeyUsage, c.ExtKeyUsage = 0, []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning}
		}},
		// As the reference tool: the chain is checked as of the signing
		// certificate's start, so a signature outlives a short-lived certificate.
		{name: "expired signing certificate", policy: trustRoot, ok: true, edit: func(c *x509.Certificate) {
			c.NotBefore, c.NotAfter = time.Now().Add(-47*time.Hour), time.Now().Add(-46*time.Hour)
		}},
		{name: "trusting the intermediate", policy: Policy{CertificateRoots: inter.pem()}, ok: true},
		{name: "alongside a key", policy: Policy{PublicKeys: []string{string(ms.NewKey(t).PublicPEM)},
			CertificateRoots: rootCA.pem()}, ok: true},
		{name: "other root", policy: Policy{CertificateRoots: other.pem()}},
		{name: "key only", policy: Policy{PublicKeys: []string{string(ms.NewKey(t).PublicPEM)}}},
		{name: "not for signing", policy: trustRoot, edit: func(c *x509.Certificate) {
			c.KeyUsage = x509.KeyUsageKeyEncipherment
		}},
		{name: "signing certificate before the CA existed", policy: trustRoot, edit: func(c *x509.Certificate) {
			c.NotBefore = time.Now().Add(-72 * time.Hour)
		}},
		{name: "intermediate missing from the bundle", policy: trustRoot,
			chain: func(leaf []byte) [][]byte { return [][]byte{leaf} }},
		{name: "no certificate", policy: trustRoot, chain: func([]byte) [][]byte { return nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			k, leaf := inter.issue(t, tc.edit)
			chain := [][]byte{leaf, inter.cert.Raw}
			if tc.chain != nil {
				chain = tc.chain(leaf)
			}
			res, err := mustNew(t, tc.policy).Verify(context.Background(), dir, ms.SignWithChain(t, k, chain, st))
			switch {
			case tc.ok && err != nil:
				t.Fatal(err)
			case tc.ok && res.Signer != "certificate CN=model signer":
				t.Fatalf("signer %q", res.Signer)
			case !tc.ok && !errors.Is(err, ErrSignatureInvalid):
				t.Fatalf("got %v, want %v", err, ErrSignatureInvalid)
			}
		})
	}

	// A certificate from the trusted chain does not make a signature by
	// another key valid.
	_, leaf := inter.issue(t, nil)
	forged := ms.SignWithChain(t, ms.NewKey(t), [][]byte{leaf, inter.cert.Raw}, st)
	if _, err := mustNew(t, trustRoot).Verify(context.Background(), dir, forged); !errors.Is(err,
		ErrSignatureInvalid) {
		t.Fatalf("signature by another key: got %v", err)
	}
}

func TestKeySignerIsNamed(t *testing.T) {
	files := map[string]string{configFile: "{}"}
	dir := writeModel(t, files)
	k1, k2 := ms.NewKey(t), ms.NewKey(t)
	sig := ms.SignDir(t, k2, modelName, dir)
	v := mustNew(t, Policy{PublicKeys: []string{string(k1.PublicPEM), string(k2.PublicPEM)}})
	res, err := v.Verify(context.Background(), dir, sig)
	if err != nil {
		t.Fatal(err)
	}
	if res.Signer != "key "+v.keys[1].fingerprint || v.keys[0].fingerprint == v.keys[1].fingerprint {
		t.Fatalf("signer %q", res.Signer)
	}
}

func TestAllowSymlinksAsString(t *testing.T) {
	files := map[string]string{configFile: "{}"}
	dir := writeModel(t, files)
	if err := os.Symlink(configFile, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	k := ms.NewKey(t)
	v := mustNew(t, Policy{PublicKeys: []string{string(k.PublicPEM)}})
	res := []resource{ms.File(configFile, files[configFile]), ms.File("link", files[configFile])}
	for value, want := range map[any]error{"TRUE": nil, "false": ErrModelMismatch, "maybe": ErrUnsupported,
		1: ErrUnsupported} {
		ser := defaultSerialization()
		ser["allow_symlinks"] = value
		_, err := v.Verify(context.Background(), dir, ms.Sign(t, k, payload(modelName, res, ser)))
		if (want == nil && err != nil) || (want != nil && !errors.Is(err, want)) {
			t.Errorf("allow_symlinks %v: got %v, want %v", value, err, want)
		}
	}
}

func TestNewRefusesBadPolicies(t *testing.T) {
	tr := readFixture(t, filepath.Join(refDir, "sigstore-trusted-root.json"))
	for name, p := range map[string]Policy{
		"empty":                    {},
		"garbage key":              {PublicKeys: []string{"not a key"}},
		"no certificate":           {CertificateRoots: "not a certificate"},
		"keyless without issuer":   {Keyless: refKeyless(refIdentity, "", "", tr)},
		"keyless without identity": {Keyless: refKeyless("", "", refIssuer, tr)},
		"keyless with both":        {Keyless: refKeyless(refIdentity, ".*", refIssuer, tr)},
		"keyless bad pattern":      {Keyless: refKeyless("", "(", refIssuer, tr)},
		"keyless bad root":         {Keyless: refKeyless(refIdentity, "", refIssuer, []byte("{}"))},
	} {
		if _, err := New(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
