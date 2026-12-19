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
	"strings"
	"testing"
	"unicode"

	corev1 "k8s.io/api/core/v1"

	"github.com/amphoralabs/amphora/internal/scheduler"
)

// FuzzRemoteCodeSetting checks that a remote-code flag at the end of a
// setting is always found, whatever comes before it and however it is
// cased, and that the check never panics.
func FuzzRemoteCodeSetting(f *testing.F) {
	f.Add("--model=/models/qwen", uint64(0))
	f.Add("--no-trust-remote-code", uint64(3))
	f.Add(`{"trust_remote_code": false,`, uint64(0xff))
	f.Add("TRUST_REMOTE_CODE=", uint64(0))
	f.Fuzz(func(t *testing.T, prefix string, caseMask uint64) {
		RemoteCodeSetting(prefix) // must not panic
		for _, flag := range []string{remoteCodeFlag, "TRUST_REMOTE_CODE=true", "trust_remote_code: 1"} {
			setting := prefix + " " + recase(flag, caseMask)
			if RemoteCodeSetting(setting) == "" {
				t.Fatalf("remote code not found in %q", setting)
			}
		}
	})
}

// recase upper-cases the letters of s whose position is set in mask.
func recase(s string, mask uint64) string {
	r := []rune(s)
	for i := range r {
		if mask&(1<<(uint(i)%64)) != 0 {
			r[i] = unicode.ToUpper(r[i])
		} else {
			r[i] = unicode.ToLower(r[i])
		}
	}
	return string(r)
}

// FuzzCanaries parses a canary file a tenant could write and matches an
// answer a model could return against it: neither may panic, and a parsed
// set must be usable as validated.
func FuzzCanaries(f *testing.F) {
	for _, s := range []string{
		`[{"prompt":"2+2?","expected":"4"}]`,
		`[{"prompt":"p","expected":"4","match":"number","tolerance":0.5}]`,
		`[{"prompt":"p","expected":"[a-z]+","match":"regex"}]`,
		`[{"prompt":"p","expected_json":{"a":[1,2,{"b":null}]},"match":"json","tolerance":0.1}]`,
		`{"canaries":[{"prompt":"p","any_of":["Paris","paris."],"match":"normalized"}],"min_passing":1}`,
		`[{"prompt":"p","expected":"x","match":"contains"}]`,
	} {
		f.Add(s, "4")
		f.Add(s, "```json\n{\"a\":[1,2,{\"b\":null}]}\n```")
	}
	f.Fuzz(func(t *testing.T, file, answer string) {
		set, err := parseCanaries(&corev1.ConfigMap{Data: map[string]string{canaryConfigKey: file}})
		if err != nil {
			return
		}
		n := len(set.Canaries)
		if n == 0 || n > maxCanaries || set.MinPassing < 1 || set.MinPassing > n {
			t.Fatalf("parsed %d canaries with min_passing %d from %q", n, set.MinPassing, file)
		}
		for i := range set.Canaries {
			c := &set.Canaries[i]
			c.matches(answer)
			c.describeExpected()
			if c.Match == matchExact {
				for _, e := range c.alternatives() {
					if !c.matches(e) {
						t.Fatalf("exact canary %q does not match its own expected answer", e)
					}
				}
			}
		}
	})
}

// FuzzGPUFraction checks that a gpuFraction is either refused or gives a
// positive VRAM size, and that every value accepted as a MIG slice has one.
func FuzzGPUFraction(f *testing.F) {
	for _, s := range []string{"", "timeslice", "1g.10gb", "4g.48gb-me", "2g.24gb+gfx", "1g.12gb+me.all",
		"7g.80gb", "1g.0gb", "1g.9007199254740993gb", "x"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		mb, vramErr := ParseGPUFractionVRAMMB(s)
		if vramErr == nil && mb <= 0 {
			t.Fatalf("gpuFraction %q gives %d MiB", s, mb)
		}
		mode, modeErr := GPUFractionToPackingMode(s)
		if modeErr == nil && mode == scheduler.PackingModeMIG && vramErr != nil {
			t.Fatalf("gpuFraction %q is a MIG slice without a VRAM size: %v", s, vramErr)
		}
		if strings.TrimSpace(s) == "" && s != "" && modeErr == nil {
			t.Fatalf("blank gpuFraction %q accepted", s)
		}
	})
}
