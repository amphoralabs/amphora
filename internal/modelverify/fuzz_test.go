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
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"path"
	"slices"
	"strings"
	"testing"

	ms "github.com/amphoralabs/amphora/internal/modelverify/modelsigntest"
)

// FuzzCheckLoadable checks the model folder rule for any file names: a
// Python file is refused unless code is allowed (and then counted), and
// pickle files, by name or content, are refused whenever safetensors sit
// beside them, and so is a .safetensors file that is something else.
func FuzzCheckLoadable(f *testing.F) {
	f.Add("model.safetensors\nconfig.json", false)
	f.Add("model.safetensors\npytorch_model.bin", true)
	f.Add("modeling_qwen.py\nmodel.safetensors", true)
	f.Add("sub/dir/X.PY\nweights.PT", false)
	f.Add("a.pyc\n.py\npy", false)
	f.Add("model.safetensors\nnotes.txt!", false)
	f.Add("model.safetensors!", true)
	f.Add("modeling.py!", false)
	f.Add("weights.dat!\nmodel.SAFETENSORS~", false)
	f.Fuzz(func(t *testing.T, names string, allowCode bool) {
		list := strings.Split(names, "\n")
		files := make([]modelFile, 0, len(list))
		for _, n := range list {
			// A trailing "!" stands for pickle content, "~" for unknown content.
			f := modelFile{name: strings.TrimRight(n, "!~")}
			switch {
			case strings.HasSuffix(n, "!"):
				f.format = formatPickle
			case strings.HasSuffix(n, "~"):
				f.format = formatOther
			case strings.EqualFold(path.Ext(n), ".safetensors"):
				f.format = formatSafetensors
			}
			files = append(files, f)
		}
		var code int
		var pickle, safetensors, disguised bool
		for _, f := range files {
			ext := strings.ToLower(path.Ext(f.name))
			if slices.Contains(codeExts, ext) {
				code++
			}
			switch {
			case ext == ".safetensors":
				safetensors = true
				disguised = disguised || f.format != formatSafetensors
			case slices.Contains(pickleExts, ext) || f.format == formatPickle:
				pickle = true
			}
		}
		wantRefused := (code > 0 && !allowCode) || (pickle && safetensors) || disguised
		n, err := checkLoadable(files, allowCode)
		switch {
		case wantRefused && !errors.Is(err, ErrUnsafeFiles):
			t.Fatalf("%q (allowCode=%v) not refused: %v", names, allowCode, err)
		case !wantRefused && err != nil:
			t.Fatalf("%q (allowCode=%v) refused: %v", names, allowCode, err)
		case !wantRefused && n != code:
			t.Fatalf("%q: %d code files counted, want %d", names, n, code)
		}
	})
}

// FuzzReadFormat checks that no content makes the format check fail, and
// that whatever it calls safetensors has a header that is one JSON object.
func FuzzReadFormat(f *testing.F) {
	f.Add([]byte(ms.Safetensors("x")))
	f.Add([]byte(pickleData))
	f.Add([]byte("PK\x03\x04"))
	f.Add([]byte("\x02\x00\x00\x00\x00\x00\x00\x00{}"))
	f.Fuzz(func(t *testing.T, data []byte) {
		got, err := readFormat(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatalf("%q: %v", data, err)
		}
		if got != formatSafetensors {
			return
		}
		var header map[string]any
		n := binary.LittleEndian.Uint64(data)
		if err := json.Unmarshal(data[8:8+n], &header); err != nil {
			t.Fatalf("%q called safetensors, but its header is not a JSON object: %v", data, err)
		}
	})
}
