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
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ms "github.com/ramin-fazli/amphora/internal/modelverify/modelsigntest"
)

const (
	modelingFile = "modeling_tiny.py"
	pickleFile   = "pytorch_model.bin"
	pickleData   = "pickle"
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
		{"pickle weights beside safetensors", withFiles(map[string]string{pickleFile: pickleData}),
			"1 pickle-format weight files beside safetensors ones (pytorch_model.bin)"},
		{"a pickle checkpoint in a subfolder", withFiles(map[string]string{"original/consolidated.00.pth": "p"}),
			"pickle-format"},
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
	// Allowing code does not allow pickle weights beside safetensors.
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
