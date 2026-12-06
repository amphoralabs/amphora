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
// the format `model_signing sign key` writes.
//
// The signature is a Sigstore bundle holding a DSSE envelope over an in-toto
// statement whose predicate lists the SHA-256 digest of every model file.
// Verification is key-based and offline. It is strict: every file in the
// directory must be listed with a matching digest and every listed file must
// exist, apart from the paths the signature itself says to ignore.
package modelverify

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	"sort"
	"strings"
	"time"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/sigstore/sigstore/pkg/signature"
	"golang.org/x/sync/errgroup"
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
	ErrSignatureInvalid = errors.New("model signature does not verify against the trusted key")
	ErrUnsupported      = errors.New("unsupported model signature")
	ErrModelMismatch    = errors.New("model files do not match the signature")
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
}

// Verifier verifies model signatures against one trusted public key.
type Verifier struct {
	verifier *verify.Verifier
	workers  int
}

// NewFromPEM returns a Verifier trusting the PEM-encoded public key (ECDSA
// P-256/P-384/P-521, as `model_signing sign key` uses).
func NewFromPEM(publicKeyPEM []byte) (*Verifier, error) {
	pub, err := cryptoutils.UnmarshalPEMToPublicKey(publicKeyPEM)
	if err != nil {
		return nil, fmt.Errorf("parsing public key: %w", err)
	}
	sv, err := signature.LoadDefaultVerifier(pub)
	if err != nil {
		return nil, fmt.Errorf("loading public key: %w", err)
	}
	trusted := root.NewTrustedPublicKeyMaterial(func(string) (root.TimeConstrainedVerifier, error) {
		return root.NewExpiringKey(sv, time.Time{}, time.Time{}), nil
	})
	v, err := verify.NewVerifier(trusted, verify.WithNoObserverTimestamps())
	if err != nil {
		return nil, fmt.Errorf("building verifier: %w", err)
	}
	return &Verifier{verifier: v, workers: min(runtime.NumCPU(), 8)}, nil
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
			AllowSymlinks bool     `json:"allow_symlinks"`
			IgnorePaths   []string `json:"ignore_paths"`
		} `json:"serialization"`
		Resources []struct {
			Name      string `json:"name"`
			Algorithm string `json:"algorithm"`
			Digest    string `json:"digest"`
		} `json:"resources"`
	} `json:"predicate"`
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
	m, err := v.verifySignature(bundleJSON)
	if err != nil {
		return nil, err
	}
	actual, err := v.hashDir(ctx, modelDir, m)
	if err != nil {
		return nil, err
	}
	if err := compare(m.files, actual); err != nil {
		return nil, err
	}
	return &Result{Name: m.name, Digest: m.rootDigest, Files: len(actual)}, nil
}

// verifySignature checks the bundle's signature and returns the manifest it
// carries. The policy skips sigstore-go's artifact check on purpose: the
// subject is a digest over per-file digests, which Verify checks itself
// against the files on disk.
func (v *Verifier) verifySignature(bundleJSON []byte) (*manifest, error) {
	if len(bundleJSON) > MaxSignatureBytes {
		return nil, fmt.Errorf("%w: signature exceeds %d bytes", ErrUnsupported, MaxSignatureBytes)
	}
	var b bundle.Bundle
	if err := b.UnmarshalJSON(bundleJSON); err != nil {
		return nil, fmt.Errorf("%w: parsing bundle: %w", ErrSignatureInvalid, err)
	}
	env, err := b.Envelope()
	if err != nil {
		return nil, fmt.Errorf("%w: bundle holds no DSSE envelope: %w", ErrUnsupported, err)
	}
	raw := env.RawEnvelope()
	if raw.PayloadType != inTotoPayloadType {
		return nil, fmt.Errorf("%w: payload type %q", ErrUnsupported, raw.PayloadType)
	}
	policy := verify.NewPolicy(verify.WithoutArtifactUnsafe(), verify.WithKey())
	if _, err := v.verifier.Verify(&b, policy); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSignatureInvalid, err)
	}
	payload, err := raw.DecodeB64Payload()
	if err != nil {
		return nil, fmt.Errorf("%w: decoding payload: %w", ErrSignatureInvalid, err)
	}
	return parseStatement(payload)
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
		allowSymlinks: ser.AllowSymlinks,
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
// not ignore, keyed by slash path relative to root. Like the reference
// implementation it refuses symlinks unless the signature allows them, and
// special files always. A symlink to a directory is always refused: its
// contents would be readable by the model server but not covered by the
// signature.
func (v *Verifier) hashDir(ctx context.Context, root string, m *manifest) (map[string]string, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("model path %s is not a directory", root)
	}

	var files []string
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
		if !m.ignored(rel) {
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		return nil, err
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
		return nil, err
	}
	out := make(map[string]string, len(files))
	for i, rel := range files {
		out[rel] = digests[i]
	}
	return out, nil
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
