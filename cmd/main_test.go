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

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestModelSigningFlags(t *testing.T) {
	const (
		image   = "registry.example/modelverify:v1"
		testdat = "../internal/modelverify/testdata/"
		issuer  = "https://sigstore.verify.ibm.com/oauth2"
	)
	roots := testdat + "ngc/nvidia-model-signing-root.pem"
	trustedRoot := testdat + "reference/sigstore-trusted-root.json"

	for _, tc := range []struct {
		name    string
		flags   modelSigningFlags
		wantErr bool
		wantOn  bool
	}{
		{name: "off", flags: modelSigningFlags{}},
		{name: "certificate roots", flags: modelSigningFlags{certificateRoots: roots, verifierImage: image},
			wantOn: true},
		{name: "keyless", flags: modelSigningFlags{keyless: keylessFlags{issuer: issuer,
			identity: "stefanb@us.ibm.com", trustedRoot: trustedRoot}, verifierImage: image}, wantOn: true},
		{name: "signer without image", flags: modelSigningFlags{certificateRoots: roots}, wantErr: true},
		{name: "image without signer", flags: modelSigningFlags{verifierImage: image}, wantErr: true},
		{name: "keyless without trusted root", flags: modelSigningFlags{keyless: keylessFlags{issuer: issuer,
			identity: "stefanb@us.ibm.com"}, verifierImage: image}, wantErr: true},
		{name: "keyless without identity", flags: modelSigningFlags{keyless: keylessFlags{issuer: issuer,
			trustedRoot: trustedRoot}, verifierImage: image}, wantErr: true},
		{name: "roots that are not certificates", flags: modelSigningFlags{certificateRoots: trustedRoot,
			verifierImage: image}, wantErr: true},
		{name: "missing file", flags: modelSigningFlags{certificateRoots: testdat + "absent.pem",
			verifierImage: image}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := tc.flags.config()
			if (err != nil) != tc.wantErr {
				t.Fatalf("error %v, want error %v", err, tc.wantErr)
			}
			if (cfg != nil) != tc.wantOn {
				t.Fatalf("config %+v, want verification on: %v", cfg, tc.wantOn)
			}
			if cfg != nil && cfg.Image != image {
				t.Fatalf("image %q", cfg.Image)
			}
		})
	}
}

// TestImageSigningFlags: a setting that cannot be used stops the manager, so
// a mistake never turns image verification off.
func TestImageSigningFlags(t *testing.T) {
	const (
		trustedRoot = "../internal/imageverify/testdata/trusted-root.json"
		issuer      = "https://token.actions.githubusercontent.com"
		identity    = "https://github.com/example/images/.github/workflows/sign.yml@refs/heads/main"
	)
	empty := filepath.Join(t.TempDir(), "empty.pub")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		flags   imageSigningFlags
		wantErr bool
		wantOn  bool
	}{
		{name: "off"},
		{name: "keyless", flags: imageSigningFlags{keyless: keylessFlags{issuer: issuer, identity: identity,
			trustedRoot: trustedRoot}}, wantOn: true},
		{name: "keyless without trusted root", flags: imageSigningFlags{keyless: keylessFlags{issuer: issuer,
			identity: identity}}, wantErr: true},
		{name: "keyless without identity", flags: imageSigningFlags{keyless: keylessFlags{issuer: issuer,
			trustedRoot: trustedRoot}}, wantErr: true},
		{name: "only a trusted root", flags: imageSigningFlags{keyless: keylessFlags{trustedRoot: trustedRoot}},
			wantErr: true},
		{name: "empty key file", flags: imageSigningFlags{publicKey: empty}, wantErr: true},
		{name: "missing key file", flags: imageSigningFlags{publicKey: empty + ".absent"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, err := tc.flags.verifier()
			if (err != nil) != tc.wantErr || (v != nil) != tc.wantOn {
				t.Fatalf("verifier on: %v, error %v; want on %v, error %v", v != nil, err, tc.wantOn, tc.wantErr)
			}
		})
	}
}
