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

import "regexp"

// remoteCodeSetting matches a setting that turns on a model server's
// remote-code loading (vLLM, SGLang and TGI `--trust-remote-code`, TGI's
// TRUST_REMOTE_CODE, `"trust_remote_code": true` in a JSON setting), case
// and separators ignored. Group 1 is a "no-" prefix; group 2 is a value
// assigned right after it.
var remoteCodeSetting = regexp.MustCompile(
	`(?i)(no[-_])?trust[-_]?remote[-_]?code["']?(?:\s*[=:]\s*["']?([a-z0-9]*))?`)

// RemoteCodeSetting returns the first of values that turns on remote-code
// loading, or "" if none does. With it the model server runs Python code
// shipped beside the weights, which the verification step only checks for
// being signed, not for being safe to run. Only an explicit off value
// ("--no-trust-remote-code", "=false", "=0", "=no") is accepted; anything
// else naming the setting counts as on.
func RemoteCodeSetting(values ...string) string {
	for _, v := range values {
		for _, m := range remoteCodeSetting.FindAllStringSubmatch(v, -1) {
			if m[1] != "" {
				continue
			}
			switch m[2] {
			case "false", "False", "FALSE", "0", "no", "No", "NO":
				continue
			}
			return v
		}
	}
	return ""
}
