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
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ms "github.com/amphoralabs/amphora/internal/modelverify/modelsigntest"
)

const (
	modelingFile = "modeling_tiny.py"
	pickleFile   = "pytorch_model.bin"
	// notSafetensors is part of the message about a disguised file.
	notSafetensors = "not safetensors files"
	// pickleData is an empty dict in pickle protocol 4.
	pickleData = "\x80\x04}."
)

// verifySigned signs files as they are and verifies them, with code files
// allowed or not.
func verifySigned(t *testing.T, files map[string]string, allowCode bool) (*Result, error) {
	t.Helper()
	k := ms.NewKey(t)
	dir := writeModel(t, files)
	sig := ms.SignDir(t, k, modelName, dir)
	v := newVerifier(t, k)
	v.AllowCodeFiles = allowCode
	return v.Verify(context.Background(), dir, sig)
}

func TestVerifyRefusesSignedFilesThatRunCode(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"remote code beside the weights", withFiles(map[string]string{modelingFile: "import os"}),
			"1 Python files (modeling_tiny.py)"},
		{"compiled Python", withFiles(map[string]string{"code/__pycache__/m.cpython-312.pyc": "x"}), "1 Python files"},
		{"upper-case extension", withFiles(map[string]string{"Modeling.PY": "x"}), "1 Python files"},
		{"a pickle named .py, without safetensors", withFiles(map[string]string{modelingFile: pickleData}, weightsFile),
			"Python files (modeling_tiny.py)"},
		{"pickle weights beside safetensors", withFiles(map[string]string{pickleFile: pickleData}),
			"1 pickle-format weight files beside safetensors ones (pytorch_model.bin)"},
		{"a pickle checkpoint in a subfolder", withFiles(map[string]string{"original/consolidated.00.pth": "p"}),
			"pickle-format"},
		{"a pickle under another name", withFiles(map[string]string{"notes.txt": pickleData}),
			"1 pickle-format weight files beside safetensors ones (notes.txt)"},
		{"a PyTorch file under another name", withFiles(map[string]string{"extra.dat": zipWith(t, "archive/data.pkl")}),
			"1 pickle-format weight files beside safetensors ones (extra.dat)"},
		{"a file that is both pickle and safetensors, under a neutral name",
			withFiles(map[string]string{"data.dat": pickleAndSafetensors()}), "beside safetensors ones (data.dat)"},
		{"a file that is both, named .safetensors", withFiles(map[string]string{weightsFile: pickleAndSafetensors()}),
			notSafetensors},
		{"a pickle named .safetensors", withFiles(map[string]string{"model.safetensors": pickleData}),
			"1 files named .safetensors that are not safetensors files (model.safetensors)"},
		{"a pickle named .safetensors as the only weights",
			withFiles(map[string]string{"model.SAFETENSORS": pickleData}, weightsFile), "model.SAFETENSORS"},
		{"a PyTorch file named .safetensors",
			withFiles(map[string]string{weightsFile: zipWith(t, "archive/data.pkl")}), notSafetensors},
		{"an empty .safetensors file", withFiles(map[string]string{weightsFile: ""}), notSafetensors},
		// Unknown content does not clear a file with a pickle extension: a
		// protocol 0 pickle has no marker.
		{"an old pickle with no marker", withFiles(map[string]string{pickleFile: "cos\nsystem\n(S'id'\ntR."}),
			"1 pickle-format"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := verifySigned(t, tc.files, false)
			if !errors.Is(err, ErrUnsafeFiles) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want ErrUnsafeFiles mentioning %q", err, tc.want)
			}
		})
	}
}

func TestVerifyAcceptsPickleWeightsWhenTheyAreTheOnlyFormat(t *testing.T) {
	res, err := verifySigned(t, withFiles(map[string]string{pickleFile: pickleData}, weightsFile), false)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.CodeFiles != 0 {
		t.Fatalf("CodeFiles = %d, want 0", res.CodeFiles)
	}
}

func TestVerifyAllowsCodeFilesWhenTheOperatorDoes(t *testing.T) {
	files := withFiles(map[string]string{modelingFile: "import os", "configuration_tiny.py": "x"})
	res, err := verifySigned(t, files, true)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.CodeFiles != 2 {
		t.Fatalf("CodeFiles = %d, want 2", res.CodeFiles)
	}
	// Allowing code does not allow a pickle that calls itself Python, nor
	// pickle weights beside safetensors.
	disguised := withFiles(map[string]string{modelingFile: pickleData})
	if _, err := verifySigned(t, disguised, true); !errors.Is(err, ErrUnsafeFiles) {
		t.Fatalf("err = %v, want ErrUnsafeFiles for a pickle named .py", err)
	}
	files[pickleFile] = pickleData
	if _, err := verifySigned(t, files, true); !errors.Is(err, ErrUnsafeFiles) {
		t.Fatalf("err = %v, want ErrUnsafeFiles for pickle beside safetensors", err)
	}
}

// A file the signature ignores is not covered by it, but the server can
// still read it: the rules apply to it too.
func TestVerifyRefusesCodeInIgnoredPaths(t *testing.T) {
	k := ms.NewKey(t)
	dir := writeModel(t, modelFiles)
	sig := ms.SignDir(t, k, modelName, dir)
	p := filepath.Join(dir, ".git", "hooks", "run.py")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("import os"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := newVerifier(t, k).Verify(context.Background(), dir, sig)
	if !errors.Is(err, ErrUnsafeFiles) || !strings.Contains(err.Error(), ".git/hooks/run.py") {
		t.Fatalf("err = %v, want ErrUnsafeFiles naming the ignored Python file", err)
	}
}

func TestVerifyReportsMismatchBeforeUnsafeFiles(t *testing.T) {
	k := ms.NewKey(t)
	dir := writeModel(t, modelFiles)
	sig := ms.SignDir(t, k, modelName, dir)
	if err := os.WriteFile(filepath.Join(dir, modelingFile), []byte("import os"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := newVerifier(t, k).Verify(context.Background(), dir, sig); !errors.Is(err, ErrModelMismatch) {
		t.Fatalf("err = %v, want ErrModelMismatch for an unsigned file", err)
	}
}

func TestVerifyAcceptsOtherFilesBesideSafetensors(t *testing.T) {
	files := withFiles(map[string]string{"tokenizer.model": "\x0a\x0e", "arrays.npz": zipWith(t, "weights.npy"), "no-content": ""})
	if _, err := verifySigned(t, files, false); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

// A file whose format cannot be read is an error, not a pass and not a
// refusal: the step fails and nothing starts.
func TestReadFormatReportsReadErrors(t *testing.T) {
	whole := ms.Safetensors("x")
	for _, ok := range []int64{0, 8, 9, 20} {
		_, err := readFormat(failingReader{data: whole, after: ok}, int64(len(whole)))
		if !errors.Is(err, errDisk) {
			t.Errorf("read failing after %d bytes: err = %v, want %v", ok, err, errDisk)
		}
	}
}

func TestReadFormat(t *testing.T) {
	st := ms.Safetensors("x")
	for _, tc := range []struct {
		name, data string
		want       format
	}{
		{"safetensors", st, formatSafetensors},
		// 0x0480 bytes of header: the file starts with the bytes of a pickle.
		{"safetensors starting like a pickle", header(0x0480), formatSafetensors},
		{"header longer than the file", st[:20], formatOther},
		{"header not JSON", "\x03\x00\x00\x00\x00\x00\x00\x00{a}", formatOther},
		{"two JSON values", "\x04\x00\x00\x00\x00\x00\x00\x00{}{}", formatOther},
		{"pickle that is also a safetensors file", pickleAndSafetensors(), formatPickle},
		{"pickle protocol byte 0", "\x80\x00}.", formatPickle},
		{"pickle protocol 2", "\x80\x02}q\x00.", formatPickle},
		{"pickle protocol 5", "\x80\x05}.", formatPickle},
		{"zip that cannot be listed", "PK\x03\x04 cut off", formatPickle},
		{"GGUF", "GGUF\x03\x00\x00\x00", formatOther},
		{"empty", "", formatOther},
	} {
		got, err := readFormat(strings.NewReader(tc.data), int64(len(tc.data)))
		if err != nil || got != tc.want {
			t.Errorf("%s: format = %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
}

// header is a safetensors file whose header is n bytes long.
func header(n int) string {
	h := `{"__metadata__":{"k":"v"}}`
	return string(binary.LittleEndian.AppendUint64(nil, uint64(n))) + h + strings.Repeat(" ", n-len(h))
}

// pickleAndSafetensors is both: a header length whose bytes are a pickle's
// marker and a float instruction (0x470280), and a header that is valid JSON.
func pickleAndSafetensors() string {
	const n = 0x470280
	h := `{"__metadata__":{"k":"`
	h += strings.Repeat("N", n-len(h)-len(`"}}`)) + `"}}`
	return string(binary.LittleEndian.AppendUint64(nil, n)) + h
}

func zipWith(t *testing.T, name string) string {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	if _, err := w.Create(name); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

var errDisk = errors.New("disk error")

// failingReader fails for every read past the first after bytes.
type failingReader struct {
	data  string
	after int64
}

func (r failingReader) ReadAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) > r.after {
		return 0, errDisk
	}
	return copy(p, r.data[off:]), nil
}
