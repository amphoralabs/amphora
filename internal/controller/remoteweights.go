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
	"regexp"
	"strings"
)

// objectStorageURI matches an object storage address anywhere in a value
// ("s3://b/m", "--model=gs://b/m"), case ignored. Streaming loaders (vLLM's
// runai_streamer, for one) read weights straight from such an address, past
// the model files the verification step checked.
var objectStorageURI = regexp.MustCompile(`(?i)(?:^|[^a-z0-9+.-])((?:s3[an]?|gs|gcs|az|abfss?|wasbs?)://)`)

// RemoteModelSource returns the object storage scheme ("s3://", ...) the
// first of values names, or "" if none does. A model server whose files are
// verified must not be given one: it could load unverified weights from
// there.
func RemoteModelSource(values ...string) string {
	for _, v := range values {
		if m := objectStorageURI.FindStringSubmatch(v); m != nil {
			return strings.ToLower(m[1])
		}
	}
	return ""
}
