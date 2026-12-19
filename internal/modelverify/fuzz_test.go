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
package modelverify

import (
	"errors"
	"path"
	"slices"
	"strings"
	"testing"
)

// FuzzCheckLoadable checks the model folder rule for any file names: a
// Python file is refused unless code is allowed (and then counted), and
// pickle weights are refused whenever safetensors sit beside them.
func FuzzCheckLoadable(f *testing.F) {
	f.Add("model.safetensors\nconfig.json", false)
	f.Add("model.safetensors\npytorch_model.bin", true)
	f.Add("modeling_qwen.py\nmodel.safetensors", true)
	f.Add("sub/dir/X.PY\nweights.PT", false)
	f.Add("a.pyc\n.py\npy", false)
	f.Fuzz(func(t *testing.T, names string, allowCode bool) {
		files := strings.Split(names, "\n")
		var code int
		var pickle, safetensors bool
		for _, f := range files {
			ext := strings.ToLower(path.Ext(f))
			switch {
			case slices.Contains(codeExts, ext):
				code++
			case slices.Contains(pickleExts, ext):
				pickle = true
			case ext == ".safetensors":
				safetensors = true
			}
		}
		wantRefused := (code > 0 && !allowCode) || (pickle && safetensors)
		n, err := checkLoadable(files, allowCode)
		switch {
		case wantRefused && !errors.Is(err, ErrUnsafeFiles):
			t.Fatalf("%q (allowCode=%v) not refused: %v", files, allowCode, err)
		case !wantRefused && err != nil:
			t.Fatalf("%q (allowCode=%v) refused: %v", files, allowCode, err)
		case !wantRefused && n != code:
			t.Fatalf("%q: %d code files counted, want %d", files, n, code)
		}
	})
}
