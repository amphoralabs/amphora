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

// Package imageverify checks that a model image is pinned by digest and signed
// with a trusted key before it is allowed to run.
//
// Signatures are Sigstore bundles attached to the image digest as OCI 1.1
// referrers, the format cosign v3 writes by default
// (`cosign sign --key cosign.key <image>@sha256:...`). Verification is
// key-based and works offline from the public Sigstore infrastructure:
// transparency-log entries in a bundle, if any, are not required.
package imageverify

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/sigstore/sigstore/pkg/signature"
)

// BundleArtifactType is the OCI artifact type of a Sigstore bundle.
const BundleArtifactType = "application/vnd.dev.sigstore.bundle.v0.3+json"

const (
	// maxBundles caps how many signature bundles are tried per image, so a
	// registry cannot make verification arbitrarily slow.
	maxBundles = 16
	// maxBundleBytes caps the size of one bundle read from a registry.
	maxBundleBytes = 1 << 20
)

// Permanent verification failures: retrying without a spec change or a new
// signature will not help. Anything else Verify returns (for example the
// registry being unreachable) is transient.
var (
	ErrNotPinned        = errors.New("image is not pinned by digest (expected <image>@sha256:<digest>)")
	ErrNoSignature      = errors.New("no signature bundle is attached to the image digest")
	ErrSignatureInvalid = errors.New("no signature on the image digest verifies against the trusted key")

	// errBadBundle marks a referrer whose content (not its download) is wrong.
	errBadBundle = errors.New("malformed signature bundle")
)

// Verifier verifies image signatures against one trusted public key.
type Verifier struct {
	verifier   *verify.Verifier
	remoteOpts []remote.Option
}

// NewFromPEM returns a Verifier trusting the PEM-encoded public key (ECDSA,
// RSA or Ed25519, as written by `cosign generate-key-pair`). Registry
// credentials come from the default keychain (the Docker config file named by
// $DOCKER_CONFIG, or ~/.docker/config.json); public registries need none.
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
	return &Verifier{
		verifier:   v,
		remoteOpts: []remote.Option{remote.WithAuthFromKeychain(authn.DefaultKeychain)},
	}, nil
}

// ParseDigest returns image's digest reference, or ErrNotPinned if image is
// not pinned by a sha256 digest. A tag next to the digest (repo:tag@sha256:...)
// is allowed; the digest is what runs.
func ParseDigest(image string, opts ...name.Option) (name.Digest, error) {
	at := strings.LastIndex(image, "@")
	if at < 0 || !strings.HasPrefix(image[at+1:], "sha256:") {
		return name.Digest{}, ErrNotPinned
	}
	repo, err := name.ParseReference(image[:at], opts...)
	if err != nil {
		return name.Digest{}, fmt.Errorf("%w: %w", ErrNotPinned, err)
	}
	d, err := name.NewDigest(repo.Context().Name()+image[at:], opts...)
	if err != nil {
		return name.Digest{}, fmt.Errorf("%w: %w", ErrNotPinned, err)
	}
	return d, nil
}

// Verify returns nil only if image is pinned by digest and at least one
// Sigstore bundle attached to that digest carries a valid signature by the
// trusted key over that exact digest.
func (v *Verifier) Verify(ctx context.Context, image string) error {
	d, err := ParseDigest(image)
	if err != nil {
		return err
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(d.DigestStr(), "sha256:"))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotPinned, err)
	}
	opts := append([]remote.Option{remote.WithContext(ctx)}, v.remoteOpts...)

	index, err := remote.Referrers(d, opts...)
	if err != nil {
		return fmt.Errorf("listing signatures of %s: %w", d, err)
	}
	manifest, err := index.IndexManifest()
	if err != nil {
		return fmt.Errorf("reading signature index of %s: %w", d, err)
	}

	policy := verify.NewPolicy(verify.WithArtifactDigest("sha256", raw), verify.WithKey())
	var tried int
	var fetchErr, verifyErr error
	for _, desc := range manifest.Manifests {
		if desc.ArtifactType != BundleArtifactType {
			continue
		}
		if tried == maxBundles {
			break
		}
		tried++
		b, err := fetchBundle(d.Context().Digest(desc.Digest.String()), opts)
		if errors.Is(err, errBadBundle) {
			verifyErr = err
			continue
		}
		if err != nil {
			fetchErr = err
			continue
		}
		if _, err := v.verifier.Verify(b, policy); err != nil {
			verifyErr = err
			continue
		}
		return nil
	}
	switch {
	case tried == 0:
		return ErrNoSignature
	case verifyErr != nil:
		return fmt.Errorf("%w: %w", ErrSignatureInvalid, verifyErr)
	default:
		// Every candidate failed to download: not proven bad, retry later.
		return fmt.Errorf("fetching signatures of %s: %w", d, fetchErr)
	}
}

// fetchBundle reads the Sigstore bundle stored in the referrer manifest ref.
func fetchBundle(ref name.Digest, opts []remote.Option) (*bundle.Bundle, error) {
	img, err := remote.Image(ref, opts...)
	if err != nil {
		return nil, err
	}
	layers, err := img.Layers()
	if err != nil {
		return nil, err
	}
	for _, layer := range layers {
		mt, err := layer.MediaType()
		if err != nil || string(mt) != BundleArtifactType {
			continue
		}
		rc, err := layer.Compressed()
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(rc, maxBundleBytes+1))
		_ = rc.Close()
		if err != nil {
			return nil, err
		}
		if len(data) > maxBundleBytes {
			return nil, fmt.Errorf("%w: %s exceeds %d bytes", errBadBundle, ref, maxBundleBytes)
		}
		var b bundle.Bundle
		if err := b.UnmarshalJSON(data); err != nil {
			return nil, fmt.Errorf("%w: %s: %w", errBadBundle, ref, err)
		}
		return &b, nil
	}
	return nil, fmt.Errorf("%w: %s holds no %s layer", errBadBundle, ref, BundleArtifactType)
}
