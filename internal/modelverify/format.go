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
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
)

// format is what a file's content says it is, whatever its name.
type format int

const (
	// formatOther is anything not recognised. It does not mean harmless: a
	// pickle of protocol 0 or 1 has no marker to recognise it by.
	formatOther format = iota
	formatSafetensors
	formatPickle
)

// modelFile is a file of the model folder: its slash path relative to the
// folder and the format of its content.
type modelFile struct {
	name   string
	format format
}

// maxSafetensorsHeader is the largest header the safetensors library reads.
const maxSafetensorsHeader = 100_000_000

// maxHeaderDepth is well above the 3 levels a safetensors header has.
const maxHeaderDepth = 8

// fileFormat reads as much of the file as it takes to tell its format.
func fileFormat(p string) (format, error) {
	f, err := os.Open(p)
	if err != nil {
		return formatOther, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return formatOther, err
	}
	return readFormat(f, info.Size())
}

func readFormat(r io.ReaderAt, size int64) (format, error) {
	head := make([]byte, min(size, 8))
	if _, err := r.ReadAt(head, 0); err != nil && !errors.Is(err, io.EOF) {
		return formatOther, err
	}
	// Pickle first: a file can be made that is both, and it must count as the
	// dangerous one.
	if startsLikePickle(head) || (strings.HasPrefix(string(head), "PK\x03\x04") && zipHoldsPickle(r, size)) {
		return formatPickle, nil
	}
	ok, err := isSafetensors(r, head, size)
	if err != nil || !ok {
		return formatOther, err
	}
	return formatSafetensors, nil
}

// startsLikePickle reports whether a file starts with a pickle's protocol
// marker and an instruction, as PyTorch files older than its zip format also
// do. No pickle instruction has a value below '(', and the third byte of a
// safetensors file is below it unless the header is over 2.6 MB, so ordinary
// safetensors files whose first two bytes look like the marker do not match.
func startsLikePickle(head []byte) bool {
	return len(head) > 2 && head[0] == 0x80 && head[1] <= 5 && head[2] >= '('
}

// isSafetensors reports whether the file starts as a safetensors file does: a
// little-endian length and that many bytes of JSON holding one object. It does
// not check the tensors the header describes.
func isSafetensors(r io.ReaderAt, head []byte, size int64) (bool, error) {
	if len(head) < 8 {
		return false, nil
	}
	n := binary.LittleEndian.Uint64(head)
	if n < 2 || n > maxSafetensorsHeader || int64(n) > size-8 {
		return false, nil
	}
	first := make([]byte, 1)
	if _, err := r.ReadAt(first, 8); err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	if first[0] != '{' {
		return false, nil
	}
	src := &readErr{r: io.NewSectionReader(r, 8, int64(n))}
	dec := json.NewDecoder(src)
	// Token by token, to keep memory low: the verification step has little.
	for depth, started := 0, false; ; {
		tok, err := dec.Token()
		if src.err != nil {
			return false, src.err
		}
		if errors.Is(err, io.EOF) {
			return started && depth == 0, nil
		}
		if err != nil || (started && depth == 0) {
			return false, nil // not JSON, or more than one value
		}
		started = true
		if d, ok := tok.(json.Delim); ok {
			if d == '{' || d == '[' {
				if depth++; depth > maxHeaderDepth {
					return false, nil
				}
			} else {
				depth--
			}
		}
	}
}

// readErr keeps a read error apart from the JSON errors it would cause: a
// file that cannot be read is not a file of the wrong format.
type readErr struct {
	r   io.Reader
	err error
}

func (e *readErr) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		e.err = err
	}
	return n, err
}

// zipHoldsPickle reports whether a zip archive holds a pickle, as PyTorch
// files do (data.pkl). An archive that cannot be listed counts as one.
func zipHoldsPickle(r io.ReaderAt, size int64) bool {
	z, err := zip.NewReader(r, size)
	if err != nil {
		return true
	}
	for _, f := range z.File {
		if strings.HasSuffix(strings.ToLower(f.Name), ".pkl") {
			return true
		}
	}
	return false
}
