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

import "testing"

func TestRemoteCodeSetting(t *testing.T) {
	for value, on := range map[string]bool{
		"--trust-remote-code":                          true,
		"--trust_remote_code":                          true,
		"--TRUST-REMOTE-CODE":                          true,
		"--trust-remote-code=true":                     true,
		"--trust-remote-code=1":                        true,
		"TRUST_REMOTE_CODE=true":                       true,
		"TRUST_REMOTE_CODE=":                           true,
		"HF_TRUST_REMOTE_CODE=yes":                     true,
		`{"trust_remote_code": true}`:                  true,
		"vllm serve /models --trust-remote-code":       true,
		"trust_remote_code=False, --trust-remote-code": true,
		"--no-trust-remote-code":                       false,
		"--trust-remote-code=false":                    false,
		"TRUST_REMOTE_CODE=0":                          false,
		"TRUST_REMOTE_CODE=no":                         false,
		`{"trust_remote_code": false}`:                 false,
		"trust_remote_code=False":                      false,
		"--model=/models/llama":                        false,
		"":                                             false,
	} {
		if got := RemoteCodeSetting(value) != ""; got != on {
			t.Errorf("RemoteCodeSetting(%q) on = %v, want %v", value, got, on)
		}
	}
	if got := RemoteCodeSetting("--port=8000", "--trust-remote-code"); got != "--trust-remote-code" {
		t.Errorf("RemoteCodeSetting returned %q, want the value that turns it on", got)
	}
}
