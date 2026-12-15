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

func TestRemoteModelSource(t *testing.T) {
	for value, want := range map[string]string{
		"s3://bucket/model":           "s3://",
		"--model=s3a://bucket/model":  "s3a://",
		"GS://bucket/model":           "gs://",
		"gcs://bucket/model":          "gcs://",
		"az://container/model":        "az://",
		"abfss://c@acct/model":        "abfss://",
		"wasbs://c@acct/model":        "wasbs://",
		"load s3://b/m then serve":    "s3://",
		"/models/llama":               "",
		"https://hub.example/model":   "",
		streamer:                      "",
		"mys3://not-a-known-scheme/m": "",
		"":                            "",
	} {
		if got := RemoteModelSource(value); got != want {
			t.Errorf("RemoteModelSource(%q) = %q, want %q", value, got, want)
		}
	}
}
