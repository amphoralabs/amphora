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
		{name: "keyless", flags: modelSigningFlags{issuer: issuer, identity: "stefanb@us.ibm.com",
			trustedRoot: trustedRoot, verifierImage: image}, wantOn: true},
		{name: "signer without image", flags: modelSigningFlags{certificateRoots: roots}, wantErr: true},
		{name: "image without signer", flags: modelSigningFlags{verifierImage: image}, wantErr: true},
		{name: "keyless without trusted root", flags: modelSigningFlags{issuer: issuer,
			identity: "stefanb@us.ibm.com", verifierImage: image}, wantErr: true},
		{name: "keyless without identity", flags: modelSigningFlags{issuer: issuer, trustedRoot: trustedRoot,
			verifierImage: image}, wantErr: true},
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
