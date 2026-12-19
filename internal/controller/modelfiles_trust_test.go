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

package controller

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/amphoralabs/amphora/internal/modelverify"
)

func TestVerificationStepTrust(t *testing.T) {
	const image, volume, model, sig = "registry.example/modelverify@sha256:33", "models", "llm", "llm.sig"
	const key = "public key"

	// One key keeps the step exactly as it was before signer policies, so
	// pods gated by an earlier manager still match it.
	keyOnly := &ModelVerifyConfig{Image: image, Policy: modelverify.Policy{PublicKeys: []string{key}}}
	c := keyOnly.InitContainer(volume, model, sig)
	if !slices.Contains(c.Args, "-public-key-env") || len(c.Env) != 1 || c.Env[0].Name != modelSigningKeyEnv ||
		c.Env[0].Value != key {
		t.Fatalf("single key step: args %v env %v", c.Args, c.Env)
	}

	policy := modelverify.Policy{
		PublicKeys:       []string{key},
		CertificateRoots: "roots",
		Keyless: &modelverify.Keyless{Issuer: "https://issuer.example", Identity: "ci@example.com",
			TrustedRoot: json.RawMessage(`{"mediaType": "x"}`)},
	}
	mixed := &ModelVerifyConfig{Image: image, Policy: policy}
	c = mixed.InitContainer(volume, model, sig)
	if !slices.Contains(c.Args, "-policy-env") || len(c.Env) != 1 || c.Env[0].Name != modelSigningPolicy {
		t.Fatalf("policy step: args %v env %v", c.Args, c.Env)
	}
	var got modelverify.Policy
	if err := json.Unmarshal([]byte(c.Env[0].Value), &got); err != nil {
		t.Fatal(err)
	}
	got.Keyless.TrustedRoot, policy.Keyless.TrustedRoot = nil, nil
	if !reflect.DeepEqual(got, policy) {
		t.Fatalf("policy %+v, want %+v", got, policy)
	}

	if !mixed.MatchesInitContainer(mixed.InitContainer(volume, model, sig), volume, model, sig) {
		t.Fatal("a step does not match itself")
	}
	if keyOnly.MatchesInitContainer(c, volume, model, sig) {
		t.Fatal("a step trusting other signers matches")
	}
}

func TestVerifiedMessageNamesSigner(t *testing.T) {
	rep := verifyReport{Model: "llm", Files: 4, Signer: "certificate CN=NVIDIA Model Signing Issuer NGC 001,O=NVIDIA"}
	if got, want := verifiedMessage(rep, "sha256:ab"), `4 files of model "llm" match the signature (sha256:ab), `+
		"signed by certificate CN=NVIDIA Model Signing Issuer NGC 001,O=NVIDIA"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	rep.Signer = ""
	if got := verifiedMessage(rep, "sha256:ab"); got != `4 files of model "llm" match the signature (sha256:ab)` {
		t.Fatalf("without signer: %q", got)
	}
}
