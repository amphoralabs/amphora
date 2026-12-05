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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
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
)

// cosignSignPredicate is the predicate type cosign v3 uses for image signatures.
const cosignSignPredicate = "https://sigstore.dev/cosign/sign/v1"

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

func (f *fixture) verifier() *Verifier {
	f.t.Helper()
	pem, err := f.trusted.GetPublicKeyPem()
	if err != nil {
		f.t.Fatal(err)
	}
	v, err := NewFromPEM([]byte(pem))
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
	f.t.Helper()
	stmt, err := json.Marshal(map[string]any{
		"_type":         "https://in-toto.io/Statement/v1",
		"subject":       []map[string]any{{"name": "image", "digest": map[string]string{"sha256": subjectHex}}},
		"predicateType": cosignSignPredicate,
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
func (f *fixture) attach(subject name.Digest, content []byte, layerType types.MediaType) {
	f.t.Helper()
	subjectImg, err := remote.Image(subject)
	if err != nil {
		f.t.Fatal(err)
	}
	subjectDesc, err := partialDescriptor(subjectImg)
	if err != nil {
		f.t.Fatal(err)
	}
	img, err := mutate.AppendLayers(empty.Image, static.NewLayer(content, layerType))
	if err != nil {
		f.t.Fatal(err)
	}
	img = mutate.ConfigMediaType(img, BundleArtifactType)
	img = mutate.MediaType(img, types.OCIManifestSchema1)
	referrer, ok := mutate.Subject(img, *subjectDesc).(v1.Image)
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
	f.attach(d, f.bundleFor(f.trusted, hexOf(d)), BundleArtifactType)

	if err := f.verifier().Verify(context.Background(), d.String()); err != nil {
		t.Fatalf("Verify = %v, want nil", err)
	}
}

func TestVerifyAcceptsTagNextToDigest(t *testing.T) {
	f := newFixture(t)
	d := f.pushImage("models/tagged")
	f.attach(d, f.bundleFor(f.trusted, hexOf(d)), BundleArtifactType)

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
			f.attach(d, f.bundleFor(other, hexOf(d)), BundleArtifactType)
			return d.String()
		},
		want: ErrSignatureInvalid,
	}, {
		name: "trusted signature over a different digest",
		setup: func(f *fixture) string {
			d := f.pushImage("models/swapped")
			signed := f.pushImage("models/other")
			f.attach(d, f.bundleFor(f.trusted, hexOf(signed)), BundleArtifactType)
			return d.String()
		},
		want: ErrSignatureInvalid,
	}, {
		name: "malformed bundle",
		setup: func(f *fixture) string {
			d := f.pushImage("models/garbage")
			f.attach(d, []byte(`{"not":"a bundle"}`), BundleArtifactType)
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

func TestNewFromPEMRejectsGarbage(t *testing.T) {
	if _, err := NewFromPEM([]byte("not a key")); err == nil {
		t.Fatal("NewFromPEM accepted a non-PEM key")
	}
}
