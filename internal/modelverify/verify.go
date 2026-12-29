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

// Package modelverify checks a directory of model files against an OpenSSF
// Model Signing signature (https://github.com/sigstore/model-transparency),
// the format `model_signing sign` writes.
//
// The signature is a Sigstore bundle holding a DSSE envelope over an in-toto
// statement whose predicate lists the SHA-256 digest of every model file.
// It may be made in any of the three ways the reference tool offers, each
// checked offline against a Policy:
//
//   - with a key (`model_signing sign key`): the trusted public keys;
//   - with a certificate (`model_signing sign certificate`, as NVIDIA signs
//     its NGC models): the bundle's certificate chain must lead to one of the
//     trusted CA certificates, checked as of the signing certificate's start
//     date, as the reference tool does;
//   - keylessly with Sigstore (`model_signing sign sigstore`): the
//     certificate identity and issuer, the transparency log entry and the
//     signed timestamps, against a Sigstore trusted root.
//
// Verification is strict: every file in the directory must be listed with a
// matching digest and every listed file must exist, apart from the paths the
// signature itself says to ignore.
//
// A signed folder is also refused when it holds files a model server would
// run as code: Python files (unless the Verifier allows code files), or
// pickle files beside safetensors ones, where a server choosing a format by
// itself could load the pickle files. Pickle files are recognised by name and
// by content, and a file named .safetensors must start as one does.
package modelverify

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protodsse "github.com/sigstore/protobuf-specs/gen/pb-go/dsse"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/sigstore/sigstore/pkg/signature"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/encoding/protojson"
)

const (
	inTotoPayloadType   = "application/vnd.in-toto+json"
	inTotoStatementType = "https://in-toto.io/Statement/v1"
	sha256Name          = "sha256"
	// PredicateType is the only predicate accepted. The pre-v1.0
	// "https://model_signing/Digests/v0.1" format records no serialization
	// parameters and is refused.
	PredicateType = "https://model_signing/signature/v1.0"

	// MaxSignatureBytes caps the size of a signature bundle. A bundle lists
	// every file, roughly 150 bytes each.
	MaxSignatureBytes = 32 << 20

	// maxReported caps how many file names a mismatch error lists.
	maxReported = 5
)

// Failures that mean the model must not load. Anything else Verify returns
// (an unreadable file, a cancelled context) is an operational error.
var (
	ErrSignatureInvalid = errors.New("model signature does not verify against a trusted signer")
	ErrUnsupported      = errors.New("unsupported model signature")
	ErrModelMismatch    = errors.New("model files do not match the signature")
	ErrUnsafeFiles      = errors.New("model folder holds files that run code when loaded")
)

// Result describes a verified model.
type Result struct {
	// Name is the model name recorded in the signature.
	Name string
	// Digest is the hex SHA-256 root digest over all file digests, as
	// recorded in the signature's subject.
	Digest string
	// Files is the number of files verified.
	Files int
	// Signer says who signed: "key sha256:<fingerprint>", "certificate
	// <subject>" or "keyless <identity> (<issuer>)".
	Signer string
	// CodeFiles is the number of Python files in the folder. It can only be
	// non-zero when the Verifier allows code files.
	CodeFiles int
}

// Policy names the signers whose model signatures are trusted. Each part
// that is set is an alternative: a signature is accepted when one of them
// verifies it. It is JSON so the manager can hand it to the verification
// step in one environment variable.
type Policy struct {
	// PublicKeys are PEM public keys (ECDSA P-256/P-384/P-521, as
	// `model_signing sign key` uses).
	PublicKeys []string `json:"publicKeys,omitempty"`
	// CertificateRoots is a PEM bundle of CA certificates. A signature made
	// with a certificate is accepted when its chain leads to one of them.
	// Use a CA dedicated to model signing, such as NVIDIA's; a Sigstore
	// (Fulcio) certificate is never accepted this way.
	CertificateRoots string `json:"certificateRoots,omitempty"`
	// Keyless accepts Sigstore keyless signatures by one identity.
	Keyless *Keyless `json:"keyless,omitempty"`
}

// Keyless is the identity a Sigstore keyless signature must carry, and the
// trusted root it is checked against.
type Keyless struct {
	// Issuer is the OIDC issuer that vouched for the signer.
	Issuer string `json:"issuer"`
	// Identity is the signer's exact identity (an email address or a
	// workflow URI); IdentityRegexp matches it instead. Exactly one is set.
	Identity       string `json:"identity,omitempty"`
	IdentityRegexp string `json:"identityRegexp,omitempty"`
	// TrustedRoot is a Sigstore trusted root (trusted_root.json): the
	// certificate authority, transparency log and timestamp keys.
	TrustedRoot json.RawMessage `json:"trustedRoot"`
}

// Verifier verifies model signatures against a Policy.
type Verifier struct {
	// AllowCodeFiles accepts Python files in the model folder, for servers
	// the operator lets run code shipped with a model. Off, they are refused.
	AllowCodeFiles bool

	keys      []keyVerifier
	certRoots *x509.CertPool
	keyless   *keylessVerifier
	workers   int
}

type keyVerifier struct {
	verifier    *verify.Verifier
	fingerprint string
}

type keylessVerifier struct {
	verifier *verify.Verifier
	policy   verify.PolicyBuilder
	issuer   string
}

// NewFromPEM returns a Verifier trusting one PEM-encoded public key.
func NewFromPEM(publicKeyPEM []byte) (*Verifier, error) {
	return New(Policy{PublicKeys: []string{string(publicKeyPEM)}})
}

// New returns a Verifier for p, which must trust at least one signer.
func New(p Policy) (*Verifier, error) {
	v := &Verifier{workers: min(runtime.NumCPU(), 8)}
	for i, k := range p.PublicKeys {
		kv, err := newKeyVerifier([]byte(k))
		if err != nil {
			return nil, fmt.Errorf("public key %d: %w", i+1, err)
		}
		v.keys = append(v.keys, kv)
	}
	if p.CertificateRoots != "" {
		certs, err := cryptoutils.UnmarshalCertificatesFromPEM([]byte(p.CertificateRoots))
		if err != nil {
			return nil, fmt.Errorf("parsing certificate roots: %w", err)
		}
		if len(certs) == 0 {
			return nil, errors.New("certificate roots hold no certificate")
		}
		v.certRoots = x509.NewCertPool()
		for _, c := range certs {
			v.certRoots.AddCert(c)
		}
	}
	if p.Keyless != nil {
		kv, err := newKeylessVerifier(p.Keyless)
		if err != nil {
			return nil, fmt.Errorf("keyless: %w", err)
		}
		v.keyless = kv
	}
	if len(v.keys) == 0 && v.certRoots == nil && v.keyless == nil {
		return nil, errors.New("the policy trusts no signer")
	}
	return v, nil
}

func newKeyVerifier(publicKeyPEM []byte) (keyVerifier, error) {
	pub, err := cryptoutils.UnmarshalPEMToPublicKey(publicKeyPEM)
	if err != nil {
		return keyVerifier{}, fmt.Errorf("parsing public key: %w", err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return keyVerifier{}, fmt.Errorf("encoding public key: %w", err)
	}
	sv, err := signature.LoadDefaultVerifier(pub)
	if err != nil {
		return keyVerifier{}, fmt.Errorf("loading public key: %w", err)
	}
	trusted := root.NewTrustedPublicKeyMaterial(func(string) (root.TimeConstrainedVerifier, error) {
		return root.NewExpiringKey(sv, time.Time{}, time.Time{}), nil
	})
	v, err := verify.NewVerifier(trusted, verify.WithNoObserverTimestamps())
	if err != nil {
		return keyVerifier{}, fmt.Errorf("building verifier: %w", err)
	}
	sum := sha256.Sum256(der)
	return keyVerifier{verifier: v, fingerprint: "sha256:" + hex.EncodeToString(sum[:])}, nil
}

func newKeylessVerifier(k *Keyless) (*keylessVerifier, error) {
	v, id, err := k.Verifier()
	if err != nil {
		return nil, err
	}
	return &keylessVerifier{
		verifier: v,
		policy:   verify.NewPolicy(verify.WithoutArtifactUnsafe(), id),
		issuer:   k.Issuer,
	}, nil
}

// Verifier returns a verifier of Sigstore keyless signatures against k's
// trusted root, and the policy option that requires k's identity. Both are
// needed: the verifier alone accepts any Sigstore identity.
func (k *Keyless) Verifier() (*verify.Verifier, verify.PolicyOption, error) {
	if k.Issuer == "" {
		return nil, nil, errors.New("the OIDC issuer is required")
	}
	if (k.Identity == "") == (k.IdentityRegexp == "") {
		return nil, nil, errors.New("exactly one of the identity and the identity pattern is required")
	}
	tr, err := root.NewTrustedRootFromJSON(k.TrustedRoot)
	if err != nil {
		return nil, nil, fmt.Errorf("parsing the trusted root: %w", err)
	}
	// As cosign and the reference tool: the certificate must carry a signed
	// certificate timestamp, and the signature must be in the transparency
	// log and have a trusted time (log entry or signed timestamp).
	v, err := verify.NewVerifier(tr, verify.WithSignedCertificateTimestamps(1), verify.WithTransparencyLog(1),
		verify.WithObserverTimestamps(1))
	if err != nil {
		return nil, nil, fmt.Errorf("building verifier: %w", err)
	}
	id, err := verify.NewShortCertificateIdentity(k.Issuer, "", k.Identity, k.IdentityRegexp)
	if err != nil {
		return nil, nil, err
	}
	return v, verify.WithCertificateIdentity(id), nil
}

type statement struct {
	Type          string `json:"_type"`
	PredicateType string `json:"predicateType"`
	Subject       []struct {
		Name   string            `json:"name"`
		Digest map[string]string `json:"digest"`
	} `json:"subject"`
	Predicate struct {
		Serialization struct {
			Method        string   `json:"method"`
			HashType      string   `json:"hash_type"`
			AllowSymlinks jsonBool `json:"allow_symlinks"`
			IgnorePaths   []string `json:"ignore_paths"`
		} `json:"serialization"`
		Resources []struct {
			Name      string `json:"name"`
			Algorithm string `json:"algorithm"`
			Digest    string `json:"digest"`
		} `json:"resources"`
	} `json:"predicate"`
}

// jsonBool is a JSON boolean that may also be written as the string "true" or
// "false" (any case), as NVIDIA's NGC signatures write allow_symlinks. Any
// other value is refused.
type jsonBool bool

func (b *jsonBool) UnmarshalJSON(data []byte) error {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	switch x := v.(type) {
	case bool:
		*b = jsonBool(x)
	case string:
		switch {
		case strings.EqualFold(x, "true"):
			*b = true
		case strings.EqualFold(x, "false"):
			*b = false
		default:
			return fmt.Errorf("%q is not a boolean", x)
		}
	default:
		return fmt.Errorf("%s is not a boolean", data)
	}
	return nil
}

// manifest is what a verified signature says the model directory holds.
type manifest struct {
	name          string
	rootDigest    string
	files         map[string]string // slash path relative to the root -> hex sha256
	allowSymlinks bool
	ignore        []string // cleaned slash paths relative to the root
}

// Verify returns nil only if bundleJSON is a valid signature by the trusted
// key and the files under modelDir are exactly the files it lists.
func (v *Verifier) Verify(ctx context.Context, modelDir string, bundleJSON []byte) (*Result, error) {
	m, signer, err := v.verifySignature(bundleJSON)
	if err != nil {
		return nil, err
	}
	actual, all, err := v.hashDir(ctx, modelDir, m)
	if err != nil {
		return nil, err
	}
	if err := compare(m.files, actual); err != nil {
		return nil, err
	}
	files := make([]modelFile, len(all))
	for i, rel := range all {
		f, err := fileFormat(filepath.Join(modelDir, filepath.FromSlash(rel)))
		if err != nil {
			return nil, fmt.Errorf("reading the format of %s: %w", rel, err)
		}
		files[i] = modelFile{name: rel, format: f}
	}
	code, err := checkLoadable(files, v.AllowCodeFiles)
	if err != nil {
		return nil, err
	}
	return &Result{Name: m.name, Digest: m.rootDigest, Files: len(actual), Signer: signer, CodeFiles: code}, nil
}

// Extensions, lower-cased, of files a model server runs as code: Python
// (remote code) and pickle-format weights, which execute code when loaded.
var (
	codeExts   = []string{".py", ".pyc"}
	pickleExts = []string{".bin", ".pt", ".pth", ".pkl", ".pickle", ".ckpt"}
)

// checkLoadable refuses a folder holding Python files (unless allowCode),
// pickle files beside safetensors ones, or files named .safetensors that are
// something else, and returns how many Python files it holds. files are every
// file under the folder, ignored ones included: a server reads those too.
//
// A file with a pickle extension counts as pickle whatever its content: not
// every pickle can be recognised, so an unknown content proves nothing.
func checkLoadable(files []modelFile, allowCode bool) (int, error) {
	var code, pickle, disguised []string
	safetensors := false
	for _, f := range files {
		ext := strings.ToLower(path.Ext(f.name))
		if slices.Contains(codeExts, ext) {
			code = append(code, f.name)
		}
		if ext == ".safetensors" {
			safetensors = true
			if f.format != formatSafetensors {
				disguised = append(disguised, f.name)
			}
		} else if slices.Contains(pickleExts, ext) || f.format == formatPickle {
			pickle = append(pickle, f.name)
		}
	}
	var problems []string
	if len(code) > 0 && !allowCode {
		problems = append(problems, fmt.Sprintf("%d Python files (%s), which a server with remote code on would run",
			len(code), listed(code)))
	}
	if len(disguised) > 0 {
		problems = append(problems, fmt.Sprintf("%d files named .safetensors that are not safetensors files (%s)",
			len(disguised), listed(disguised)))
	}
	if len(pickle) > 0 && safetensors {
		problems = append(problems, fmt.Sprintf("%d pickle-format weight files beside safetensors ones (%s); "+
			"remove them before signing so the server loads only the safetensors", len(pickle), listed(pickle)))
	}
	if len(problems) > 0 {
		return 0, fmt.Errorf("%w: %s", ErrUnsafeFiles, strings.Join(problems, "; "))
	}
	return len(code), nil
}

// listed is up to maxReported of names, sorted, for an error message.
func listed(names []string) string {
	sort.Strings(names)
	out := strings.Join(names[:min(len(names), maxReported)], ", ")
	if len(names) > maxReported {
		out += ", ..."
	}
	return out
}

// verifySignature checks the bundle's signature and returns the manifest it
// carries and who signed it. The sigstore-go policies skip the artifact check
// on purpose: the subject is a digest over per-file digests, which Verify
// checks itself against the files on disk.
func (v *Verifier) verifySignature(bundleJSON []byte) (*manifest, string, error) {
	if len(bundleJSON) > MaxSignatureBytes {
		return nil, "", fmt.Errorf("%w: signature exceeds %d bytes", ErrUnsupported, MaxSignatureBytes)
	}
	// Parsed without sigstore-go's bundle checks first: the reference tool
	// (and NVIDIA) write a certificate chain into v0.3 bundles, which those
	// checks refuse. The key and keyless paths still go through them.
	var pb protobundle.Bundle
	if err := protojson.Unmarshal(bundleJSON, &pb); err != nil {
		return nil, "", fmt.Errorf("%w: parsing bundle: %w", ErrSignatureInvalid, err)
	}
	env := pb.GetDsseEnvelope()
	if env == nil {
		return nil, "", fmt.Errorf("%w: bundle holds no DSSE envelope", ErrUnsupported)
	}
	if env.GetPayloadType() != inTotoPayloadType {
		return nil, "", fmt.Errorf("%w: payload type %q", ErrUnsupported, env.GetPayloadType())
	}

	var signer string
	var err error
	switch material := pb.GetVerificationMaterial().GetContent().(type) {
	case *protobundle.VerificationMaterial_PublicKey:
		signer, err = v.verifyWithKeys(&pb)
	case *protobundle.VerificationMaterial_X509CertificateChain:
		var chain [][]byte
		for _, c := range material.X509CertificateChain.GetCertificates() {
			chain = append(chain, c.GetRawBytes())
		}
		signer, err = v.verifyWithCertificate(&pb, chain)
	case *protobundle.VerificationMaterial_Certificate:
		signer, err = v.verifyWithCertificate(&pb, [][]byte{material.Certificate.GetRawBytes()})
	default:
		err = errors.New("the bundle holds no key hint or certificate")
	}
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrSignatureInvalid, err)
	}
	m, err := parseStatement(env.GetPayload())
	return m, signer, err
}

func (v *Verifier) verifyWithKeys(pb *protobundle.Bundle) (string, error) {
	if len(v.keys) == 0 {
		return "", errors.New("the signature was made with a key, and no key is trusted")
	}
	b, err := bundle.NewBundle(pb)
	if err != nil {
		return "", err
	}
	var errs []error
	policy := verify.NewPolicy(verify.WithoutArtifactUnsafe(), verify.WithKey())
	for _, k := range v.keys {
		if _, err := k.verifier.Verify(b, policy); err != nil {
			errs = append(errs, err)
			continue
		}
		return "key " + k.fingerprint, nil
	}
	if len(errs) == 1 {
		return "", errs[0]
	}
	return "", fmt.Errorf("no trusted key verifies it: %w", errors.Join(errs...))
}

// verifyWithCertificate accepts a signature made with a certificate (chain
// holds it first) when the trusted certificate roots or the keyless identity
// accept it.
func (v *Verifier) verifyWithCertificate(pb *protobundle.Bundle, chain [][]byte) (string, error) {
	if v.certRoots == nil && v.keyless == nil {
		return "", errors.New("the signature was made with a certificate, and no certificate root or keyless " +
			"identity is trusted")
	}
	var errs []error
	if v.certRoots != nil {
		signer, err := v.verifyCertificateChain(chain, pb.GetDsseEnvelope())
		if err == nil {
			return signer, nil
		}
		errs = append(errs, fmt.Errorf("certificate roots: %w", err))
	}
	if v.keyless != nil {
		signer, err := v.verifyKeyless(pb)
		if err == nil {
			return signer, nil
		}
		errs = append(errs, fmt.Errorf("keyless: %w", err))
	}
	return "", errors.Join(errs...)
}

func (v *Verifier) verifyKeyless(pb *protobundle.Bundle) (string, error) {
	b, err := bundle.NewBundle(pb)
	if err != nil {
		return "", err
	}
	res, err := v.keyless.verifier.Verify(b, v.keyless.policy)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("keyless %s (%s)", res.Signature.Certificate.SubjectAlternativeName, v.keyless.issuer), nil
}

// fulcioIssuerOIDs mark a Sigstore (Fulcio) certificate. Such a certificate
// is only trusted keylessly, where its identity and the transparency log are
// checked; never through the certificate roots.
var fulcioIssuerOIDs = []asn1.ObjectIdentifier{
	{1, 3, 6, 1, 4, 1, 57264, 1, 1},
	{1, 3, 6, 1, 4, 1, 57264, 1, 8},
}

// verifyCertificateChain checks a signature made with a certificate, as the
// reference tool does: the chain (signing certificate first) must lead to a
// trusted root as of the signing certificate's start date, the signing
// certificate must allow digital signatures or code signing, and the DSSE
// signature must verify with its ECDSA key. There is no transparency log or
// revocation check in this mode.
func (v *Verifier) verifyCertificateChain(chain [][]byte, env *protodsse.Envelope) (string, error) {
	if len(chain) == 0 {
		return "", errors.New("the bundle holds no certificate")
	}
	certs := make([]*x509.Certificate, len(chain))
	for i, der := range chain {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return "", fmt.Errorf("parsing certificate %d: %w", i+1, err)
		}
		certs[i] = c
	}
	leaf := certs[0]
	for _, ext := range leaf.Extensions {
		for _, oid := range fulcioIssuerOIDs {
			if ext.Id.Equal(oid) {
				return "", errors.New("the signing certificate is a Sigstore certificate; it can only be " +
					"trusted keylessly")
			}
		}
	}
	intermediates := x509.NewCertPool()
	for _, c := range certs[1:] {
		intermediates.AddCert(c)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:         v.certRoots,
		Intermediates: intermediates,
		CurrentTime:   leaf.NotBefore,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}); err != nil {
		return "", err
	}
	if leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 &&
		!slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageCodeSigning) {
		return "", errors.New("the signing certificate may not be used for signing")
	}
	pub, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		return "", fmt.Errorf("the signing certificate's key is %T, not ECDSA", leaf.PublicKey)
	}
	sv, err := signature.LoadDefaultVerifier(pub)
	if err != nil {
		return "", err
	}
	if n := len(env.GetSignatures()); n != 1 {
		return "", fmt.Errorf("the envelope holds %d signatures (want 1)", n)
	}
	payload := env.GetPayload()
	pae := fmt.Appendf(nil, "DSSEv1 %d %s %d %s", len(inTotoPayloadType), inTotoPayloadType, len(payload), payload)
	if err := sv.VerifySignature(bytes.NewReader(env.GetSignatures()[0].GetSig()), bytes.NewReader(pae)); err != nil {
		return "", err
	}
	return "certificate " + leaf.Subject.String(), nil
}

func parseStatement(payload []byte) (*manifest, error) {
	var st statement
	if err := json.Unmarshal(payload, &st); err != nil {
		return nil, fmt.Errorf("%w: parsing statement: %w", ErrUnsupported, err)
	}
	if st.Type != inTotoStatementType {
		return nil, fmt.Errorf("%w: statement type %q", ErrUnsupported, st.Type)
	}
	if st.PredicateType != PredicateType {
		return nil, fmt.Errorf("%w: predicate type %q (want %q)", ErrUnsupported, st.PredicateType, PredicateType)
	}
	if len(st.Subject) != 1 {
		return nil, fmt.Errorf("%w: %d subjects (want 1)", ErrUnsupported, len(st.Subject))
	}
	ser := st.Predicate.Serialization
	if ser.Method != "files" || ser.HashType != sha256Name {
		return nil, fmt.Errorf("%w: serialization %q with %q (want \"files\" with \"sha256\")",
			ErrUnsupported, ser.Method, ser.HashType)
	}

	m := &manifest{
		name:          st.Subject[0].Name,
		rootDigest:    st.Subject[0].Digest[sha256Name],
		files:         make(map[string]string, len(st.Predicate.Resources)),
		allowSymlinks: bool(ser.AllowSymlinks),
	}
	// The root digest is SHA-256 over the raw file digests in the order the
	// predicate lists them.
	root := sha256.New()
	for _, r := range st.Predicate.Resources {
		if r.Algorithm != sha256Name {
			return nil, fmt.Errorf("%w: %s hashed with %q", ErrUnsupported, r.Name, r.Algorithm)
		}
		d, err := hex.DecodeString(r.Digest)
		if err != nil || len(d) != sha256.Size {
			return nil, fmt.Errorf("%w: %s has a malformed digest", ErrUnsupported, r.Name)
		}
		if !validRelPath(r.Name) {
			return nil, fmt.Errorf("%w: file name %q is not a clean relative path", ErrUnsupported, r.Name)
		}
		if _, dup := m.files[r.Name]; dup {
			return nil, fmt.Errorf("%w: %s is listed twice", ErrUnsupported, r.Name)
		}
		m.files[r.Name] = hex.EncodeToString(d)
		root.Write(d)
	}
	if got := hex.EncodeToString(root.Sum(nil)); !strings.EqualFold(got, m.rootDigest) {
		return nil, fmt.Errorf("%w: root digest %q does not match the listed files", ErrUnsupported, m.rootDigest)
	}
	for _, p := range ser.IgnorePaths {
		c := path.Clean(filepath.ToSlash(p))
		// An ignore path outside the model directory can never match a
		// file in it, as in the reference implementation.
		if c == "." || c == ".." || strings.HasPrefix(c, "../") || path.IsAbs(c) {
			continue
		}
		m.ignore = append(m.ignore, c)
	}
	return m, nil
}

func validRelPath(p string) bool {
	return p != "" && !path.IsAbs(p) && path.Clean(p) == p && p != "." &&
		p != ".." && !strings.HasPrefix(p, "../") && !strings.Contains(p, "\\")
}

func (m *manifest) ignored(rel string) bool {
	for _, p := range m.ignore {
		if rel == p || strings.HasPrefix(rel, p+"/") {
			return true
		}
	}
	return false
}

// hashDir returns the SHA-256 of every file under root that the manifest does
// not ignore, keyed by slash path relative to root, and the paths of all
// files under root, ignored ones included. Like the reference
// implementation it refuses symlinks unless the signature allows them, and
// special files always. A symlink to a directory is always refused: its
// contents would be readable by the model server but not covered by the
// signature.
func (v *Verifier) hashDir(ctx context.Context, root string, m *manifest) (map[string]string, []string, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, nil, err
	}
	if !info.IsDir() {
		return nil, nil, fmt.Errorf("model path %s is not a directory", root)
	}

	var files, all []string
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch t := d.Type(); {
		case t.IsDir():
			return nil
		case t&fs.ModeSymlink != 0:
			if !m.allowSymlinks {
				return fmt.Errorf("%w: %s is a symlink and the signature does not allow symlinks",
					ErrModelMismatch, rel)
			}
			target, err := os.Stat(p)
			if err != nil {
				return fmt.Errorf("%w: %s: %w", ErrModelMismatch, rel, err)
			}
			if !target.Mode().IsRegular() {
				return fmt.Errorf("%w: %s is a symlink to something other than a regular file",
					ErrModelMismatch, rel)
			}
		case !t.IsRegular():
			return fmt.Errorf("%w: %s is not a regular file or directory", ErrModelMismatch, rel)
		}
		all = append(all, rel)
		if !m.ignored(rel) {
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	digests := make([]string, len(files))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(v.workers)
	for i, rel := range files {
		g.Go(func() error {
			d, err := hashFile(gctx, filepath.Join(root, filepath.FromSlash(rel)))
			if err != nil {
				return fmt.Errorf("hashing %s: %w", rel, err)
			}
			digests[i] = d
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, nil, err
	}
	out := make(map[string]string, len(files))
	for i, rel := range files {
		out[rel] = digests[i]
	}
	return out, all, nil
}

func hashFile(ctx context.Context, p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, ctxReader{ctx: ctx, r: f}); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ctxReader stops a long file read once ctx is done.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// compare reports every way the files on disk differ from the signature.
func compare(want, got map[string]string) error {
	var missing, extra, changed []string
	for name, d := range want {
		g, ok := got[name]
		switch {
		case !ok:
			missing = append(missing, name)
		case g != d:
			changed = append(changed, name)
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			extra = append(extra, name)
		}
	}
	if len(missing)+len(extra)+len(changed) == 0 {
		return nil
	}
	var msg bytes.Buffer
	for _, part := range []struct {
		what  string
		names []string
	}{{"changed", changed}, {"missing", missing}, {"unsigned", extra}} {
		if len(part.names) == 0 {
			continue
		}
		sort.Strings(part.names)
		shown := part.names[:min(len(part.names), maxReported)]
		if msg.Len() > 0 {
			msg.WriteString("; ")
		}
		fmt.Fprintf(&msg, "%d %s (%s", len(part.names), part.what, strings.Join(shown, ", "))
		if len(part.names) > len(shown) {
			msg.WriteString(", ...")
		}
		msg.WriteString(")")
	}
	return fmt.Errorf("%w: %s", ErrModelMismatch, msg.String())
}
