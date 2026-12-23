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

package imageverify

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/sigstore/sigstore-go/pkg/sign"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/amphoralabs/amphora/internal/modelverify"
)

const sha256Name = "sha256"

type fixture struct {
	t       *testing.T
	host    string
	trusted *sign.EphemeralKeypair
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	srv := httptest.NewServer(quietRegistry())
	t.Cleanup(srv.Close)
	kp, err := sign.NewEphemeralKeypair(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, host: strings.TrimPrefix(srv.URL, "http://"), trusted: kp}
}

func quietRegistry() http.Handler { return registry.New(registry.Logger(log.New(io.Discard, "", 0))) }

func (f *fixture) publicKey() []byte {
	f.t.Helper()
	pem, err := f.trusted.GetPublicKeyPem()
	if err != nil {
		f.t.Fatal(err)
	}
	return []byte(pem)
}

func (f *fixture) verifier() *Verifier {
	f.t.Helper()
	v, err := New(Policy{PublicKey: f.publicKey()})
	if err != nil {
		f.t.Fatal(err)
	}
	return v
}

// pushImage pushes a random image and returns its digest reference.
func (f *fixture) pushImage(repo string) name.Digest {
	f.t.Helper()
	img, err := random.Image(256, 1)
	if err != nil {
		f.t.Fatal(err)
	}
	tag, err := name.NewTag(f.host + "/" + repo + ":v1")
	if err != nil {
		f.t.Fatal(err)
	}
	if err := remote.Write(tag, img); err != nil {
		f.t.Fatal(err)
	}
	h, err := img.Digest()
	if err != nil {
		f.t.Fatal(err)
	}
	return tag.Context().Digest(h.String())
}

// bundleFor returns a Sigstore bundle, signed by kp, over an in-toto
// statement whose subject is subjectHex: what cosign v3 attaches to an image.
func (f *fixture) bundleFor(kp *sign.EphemeralKeypair, subjectHex string) []byte {
	return f.statementFor(kp, subjectHex, signPredicateType)
}

func (f *fixture) statementFor(kp *sign.EphemeralKeypair, subjectHex, predicateType string) []byte {
	f.t.Helper()
	stmt, err := json.Marshal(map[string]any{
		"_type":         "https://in-toto.io/Statement/v1",
		"subject":       []map[string]any{{"name": "image", "digest": map[string]string{sha256Name: subjectHex}}},
		"predicateType": predicateType,
		"predicate":     map[string]any{},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	pb, err := sign.Bundle(&sign.DSSEData{Data: stmt, PayloadType: "application/vnd.in-toto+json"}, kp, sign.BundleOptions{})
	if err != nil {
		f.t.Fatal(err)
	}
	out, err := protojson.Marshal(pb)
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

// attach stores content as a referrer of subject, with the bundle artifact type.
func (f *fixture) attach(subject name.Digest, content []byte) {
	f.t.Helper()
	subjectImg, err := remote.Image(subject)
	if err != nil {
		f.t.Fatal(err)
	}
	subjectDesc, err := partialDescriptor(subjectImg)
	if err != nil {
		f.t.Fatal(err)
	}
	f.attachTo(subject, *subjectDesc, content)
}

// attachTo stores content as a referrer of the manifest desc describes, which
// need not exist in the registry.
func (f *fixture) attachTo(subject name.Digest, desc v1.Descriptor, content []byte) {
	f.t.Helper()
	img, err := mutate.AppendLayers(empty.Image, static.NewLayer(content, BundleArtifactType))
	if err != nil {
		f.t.Fatal(err)
	}
	img = mutate.ConfigMediaType(img, BundleArtifactType)
	img = mutate.MediaType(img, types.OCIManifestSchema1)
	referrer, ok := mutate.Subject(img, desc).(v1.Image)
	if !ok {
		f.t.Fatal("subject did not return an image")
	}
	h, err := referrer.Digest()
	if err != nil {
		f.t.Fatal(err)
	}
	if err := remote.Write(subject.Context().Digest(h.String()), referrer); err != nil {
		f.t.Fatal(err)
	}
}

func partialDescriptor(img v1.Image) (*v1.Descriptor, error) {
	h, err := img.Digest()
	if err != nil {
		return nil, err
	}
	size, err := img.Size()
	if err != nil {
		return nil, err
	}
	mt, err := img.MediaType()
	if err != nil {
		return nil, err
	}
	return &v1.Descriptor{MediaType: mt, Size: size, Digest: h}, nil
}

func hexOf(d name.Digest) string { return strings.TrimPrefix(d.DigestStr(), "sha256:") }

func TestVerifyAcceptsBundleSignedByTrustedKey(t *testing.T) {
	f := newFixture(t)
	d := f.pushImage("models/good")
	f.attach(d, f.bundleFor(f.trusted, hexOf(d)))

	if err := f.verifier().Verify(context.Background(), d.String()); err != nil {
		t.Fatalf("Verify = %v, want nil", err)
	}
}

func TestVerifyAcceptsTagNextToDigest(t *testing.T) {
	f := newFixture(t)
	d := f.pushImage("models/tagged")
	f.attach(d, f.bundleFor(f.trusted, hexOf(d)))

	image := d.Context().Name() + ":v1@" + d.DigestStr()
	if err := f.verifier().Verify(context.Background(), image); err != nil {
		t.Fatalf("Verify(%s) = %v, want nil", image, err)
	}
}

func TestVerifyRejects(t *testing.T) {
	other, err := sign.NewEphemeralKeypair(nil)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		setup func(f *fixture) string
		want  error
	}{{
		name:  "image referenced by tag only",
		setup: func(f *fixture) string { return f.pushImage("models/tag").Context().Name() + ":v1" },
		want:  ErrNotPinned,
	}, {
		name:  "no signature attached",
		setup: func(f *fixture) string { return f.pushImage("models/unsigned").String() },
		want:  ErrNoSignature,
	}, {
		name: "signed by an untrusted key",
		setup: func(f *fixture) string {
			d := f.pushImage("models/foreign")
			f.attach(d, f.bundleFor(other, hexOf(d)))
			return d.String()
		},
		want: ErrSignatureInvalid,
	}, {
		name: "trusted signature over a different digest",
		setup: func(f *fixture) string {
			d := f.pushImage("models/swapped")
			signed := f.pushImage("models/other")
			f.attach(d, f.bundleFor(f.trusted, hexOf(signed)))
			return d.String()
		},
		want: ErrSignatureInvalid,
	}, {
		name: "malformed bundle",
		setup: func(f *fixture) string {
			d := f.pushImage("models/garbage")
			f.attach(d, []byte(`{"not":"a bundle"}`))
			return d.String()
		},
		want: ErrSignatureInvalid,
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			image := tc.setup(f)
			err := f.verifier().Verify(context.Background(), image)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Verify(%s) = %v, want %v", image, err, tc.want)
			}
		})
	}
}

func TestVerifyUnreachableRegistryIsTransient(t *testing.T) {
	srv := httptest.NewServer(quietRegistry())
	host := strings.TrimPrefix(srv.URL, "http://")
	srv.Close()
	f := newFixture(t)

	image := fmt.Sprintf("%s/models/gone@sha256:%s", host, strings.Repeat("a", 64))
	err := f.verifier().Verify(context.Background(), image)
	if err == nil {
		t.Fatal("Verify succeeded against an unreachable registry")
	}
	for _, permanent := range []error{ErrNotPinned, ErrNoSignature, ErrSignatureInvalid} {
		if errors.Is(err, permanent) {
			t.Fatalf("Verify = %v, want a transient error, not %v", err, permanent)
		}
	}
}

func TestParseDigest(t *testing.T) {
	const sum = "sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, image := range []string{"registry.example/m@" + sum, "registry.example/m:v1@" + sum, "m@" + sum} {
		if _, err := ParseDigest(image); err != nil {
			t.Errorf("ParseDigest(%q) = %v, want nil", image, err)
		}
	}
	for _, image := range []string{"registry.example/m", "registry.example/m:v1", "m@md5:abc", "m@sha256:short"} {
		if _, err := ParseDigest(image); !errors.Is(err, ErrNotPinned) {
			t.Errorf("ParseDigest(%q) = %v, want ErrNotPinned", image, err)
		}
	}
}

const (
	// chartDigest is the digest of the chart published with v0.1.0-beta.1. The
	// release workflow signed it keylessly with cosign v3 and also attached
	// build provenance, signed by the same identity over the same digest.
	chartDigest   = "2c5e69910a15ee9bba854f7240a3d5e57009af759cc709acbc532f3029862f50"
	chartIssuer   = "https://token.actions.githubusercontent.com"
	chartIdentity = "https://github.com/amphoralabs/amphora/.github/workflows/release.yml@refs/tags/v0.1.0-beta.1"
	signatureFile = "chart-signature.sigstore.json"
)

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func chartSigner(t *testing.T, identity, identityRegexp, issuer string) *modelverify.Keyless {
	t.Helper()
	return &modelverify.Keyless{Issuer: issuer, Identity: identity, IdentityRegexp: identityRegexp,
		TrustedRoot: readTestdata(t, "trusted-root.json")}
}

func TestVerifyKeyless(t *testing.T) {
	const signature, provenance = signatureFile, "chart-provenance.sigstore.json"
	trusted := func(t *testing.T) *modelverify.Keyless { return chartSigner(t, chartIdentity, "", chartIssuer) }
	cases := []struct {
		name    string
		keyless func(*testing.T) *modelverify.Keyless
		withKey bool // also trust a key that signed nothing here
		digest  string
		bundles []string
		want    error
	}{
		{name: "trusted identity", keyless: trusted, bundles: []string{signature}},
		{name: "identity pattern", bundles: []string{signature}, keyless: func(t *testing.T) *modelverify.Keyless {
			return chartSigner(t, "", `^https://github\.com/amphoralabs/amphora/\.github/workflows/release\.yml@refs/tags/v.*$`,
				chartIssuer)
		}},
		{name: "beside a key", keyless: trusted, withKey: true, bundles: []string{signature}},
		{name: "signature after an attestation", keyless: trusted, bundles: []string{provenance, signature}},
		{name: "provenance by the trusted identity is no signature", keyless: trusted, bundles: []string{provenance},
			want: ErrNoSignature},
		{name: "another identity", bundles: []string{signature}, want: ErrSignatureInvalid,
			keyless: func(t *testing.T) *modelverify.Keyless {
				return chartSigner(t, strings.Replace(chartIdentity, "amphoralabs", "someone", 1), "", chartIssuer)
			}},
		{name: "another issuer", bundles: []string{signature}, want: ErrSignatureInvalid,
			keyless: func(t *testing.T) *modelverify.Keyless {
				return chartSigner(t, chartIdentity, "", "https://accounts.google.com")
			}},
		{name: "attached to another image", keyless: trusted, digest: strings.Repeat("a", 64),
			bundles: []string{signature}, want: ErrSignatureInvalid},
		{name: "only a key trusted", withKey: true, bundles: []string{signature}, want: ErrSignatureInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			var p Policy
			if tc.keyless != nil {
				p.Keyless = tc.keyless(t)
			}
			if tc.withKey {
				p.PublicKey = f.publicKey()
			}
			v, err := New(p)
			if err != nil {
				t.Fatal(err)
			}
			if tc.digest == "" {
				tc.digest = chartDigest
			}
			repo, err := name.NewRepository(f.host + "/models/keyless")
			if err != nil {
				t.Fatal(err)
			}
			d := repo.Digest("sha256:" + tc.digest)
			for _, b := range tc.bundles {
				f.attachTo(d, v1.Descriptor{MediaType: types.OCIManifestSchema1, Size: 1,
					Digest: v1.Hash{Algorithm: sha256Name, Hex: tc.digest}}, readTestdata(t, b))
			}
			if err := v.Verify(context.Background(), d.String()); !errors.Is(err, tc.want) {
				t.Fatalf("Verify = %v, want %v", err, tc.want)
			}
		})
	}
}

// TestVerifyKeylessTampered: changing the signed statement, or removing the
// transparency-log entry, breaks a keyless signature.
func TestVerifyKeylessTampered(t *testing.T) {
	v, err := New(Policy{Keyless: chartSigner(t, chartIdentity, "", chartIssuer)})
	if err != nil {
		t.Fatal(err)
	}
	const other = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for tcName, edit := range map[string]func(map[string]any) string{
		"statement moved to another digest": func(b map[string]any) string {
			env := b["dsseEnvelope"].(map[string]any)
			body, _ := base64.StdEncoding.DecodeString(env["payload"].(string))
			env["payload"] = base64.StdEncoding.EncodeToString([]byte(strings.Replace(string(body), chartDigest, other, 1)))
			return other
		},
		"no transparency-log entry": func(b map[string]any) string {
			delete(b["verificationMaterial"].(map[string]any), "tlogEntries")
			return chartDigest
		},
	} {
		t.Run(tcName, func(t *testing.T) {
			var b map[string]any
			if err := json.Unmarshal(readTestdata(t, signatureFile), &b); err != nil {
				t.Fatal(err)
			}
			digest := edit(b)
			content, _ := json.Marshal(b)
			f := newFixture(t)
			repo, err := name.NewRepository(f.host + "/models/tampered")
			if err != nil {
				t.Fatal(err)
			}
			d := repo.Digest("sha256:" + digest)
			f.attachTo(d, v1.Descriptor{MediaType: types.OCIManifestSchema1, Size: 1,
				Digest: v1.Hash{Algorithm: sha256Name, Hex: digest}}, content)
			if err := v.Verify(context.Background(), d.String()); !errors.Is(err, ErrSignatureInvalid) {
				t.Fatalf("Verify = %v, want %v", err, ErrSignatureInvalid)
			}
		})
	}
}

// TestVerifyKeyAttestationIsNoSignature: an attestation by the trusted key is
// not a signature either.
func TestVerifyKeyAttestationIsNoSignature(t *testing.T) {
	f := newFixture(t)
	d := f.pushImage("models/attested")
	f.attach(d, f.statementFor(f.trusted, hexOf(d), "https://slsa.dev/provenance/v1"))
	if err := f.verifier().Verify(context.Background(), d.String()); !errors.Is(err, ErrNoSignature) {
		t.Fatalf("Verify = %v, want %v", err, ErrNoSignature)
	}
}

func TestNewRefusesBadPolicies(t *testing.T) {
	noRoot := chartSigner(t, chartIdentity, "", chartIssuer)
	noRoot.TrustedRoot = []byte("{}")
	for tcName, p := range map[string]Policy{
		"no signer":                {},
		"garbage key":              {PublicKey: []byte("not a key")},
		"keyless without identity": {Keyless: chartSigner(t, "", "", chartIssuer)},
		"keyless without issuer":   {Keyless: chartSigner(t, chartIdentity, "", "")},
		"keyless bad root":         {Keyless: noRoot},
	} {
		if _, err := New(p); err == nil {
			t.Errorf("%s: accepted", tcName)
		}
	}
}
