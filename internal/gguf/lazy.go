package gguf

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"sort"
)

// lazyTensorNames are the tensors llama.cpp creates with TENSOR_READ_LAZY,
// by architecture (b13718: src/models/{gemma4,qwen4exp,deepseek41,
// hy-v4-flash}.cpp). With --lazy-mode on, llama-server reads their rows
// from the mapped file on demand instead of keeping them resident, and
// --load-mode mlock skips them. Other architectures (gemma3n among them)
// keep the same tensor resident, so they are not listed.
var lazyTensorNames = map[string][]string{
	"gemma4":      {"per_layer_token_embd.weight"},
	"qwen4exp":    {"per_layer_token_embd.weight"},
	"deepseek41":  {"per_layer_token_embd.weight"},
	"hy_v4_flash": {"per_layer_token_embd.weight"},
}

// LazyTensor is a tensor llama-server can read on demand, with its size
// in the file.
type LazyTensor struct {
	Name  string
	Bytes int64
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// LazyTensors returns the tensors of the GGUF at path that llama-server
// can read lazily, sized from the gap to the next tensor's data (or the
// end of the file), so no quantization table is needed. A file whose
// architecture reads nothing lazily returns none. An error means the
// sizes can't be trusted, and callers should count the whole file.
func LazyTensors(path string) ([]LazyTensor, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	cr := &countingReader{r: io.LimitReader(f, readLimit)}
	br := bufio.NewReader(cr)
	h, err := parseHeader(br)
	if err != nil {
		return nil, err
	}
	names := lazyTensorNames[h.Architecture]
	if len(names) == 0 {
		return nil, nil
	}
	const maxTensors = 100_000
	if h.TensorCount > maxTensors {
		return nil, fmt.Errorf("%s: %d tensors exceeds the walk limit", path, h.TensorCount)
	}
	type info struct {
		name   string
		offset uint64
	}
	tensors := make([]info, 0, h.TensorCount)
	for i := uint64(0); i < h.TensorCount; i++ {
		name, err := readString(br)
		if err != nil {
			return nil, err
		}
		var nDims uint32
		if err := binary.Read(br, binary.LittleEndian, &nDims); err != nil {
			return nil, err
		}
		if nDims > 8 {
			return nil, fmt.Errorf("%s: tensor %q has %d dimensions", path, name, nDims)
		}
		if _, err := br.Discard(int(nDims) * 8); err != nil {
			return nil, err
		}
		var typ uint32
		var offset uint64
		if err := binary.Read(br, binary.LittleEndian, &typ); err != nil {
			return nil, err
		}
		if err := binary.Read(br, binary.LittleEndian, &offset); err != nil {
			return nil, err
		}
		tensors = append(tensors, info{name, offset})
	}
	// The data section starts at the next 32-byte boundary (GGUF's default
	// general.alignment) after the tensor infos.
	consumed := cr.n - int64(br.Buffered())
	dataStart := (consumed + 31) / 32 * 32
	dataSize := fi.Size() - dataStart
	sort.Slice(tensors, func(i, j int) bool { return tensors[i].offset < tensors[j].offset })

	var out []LazyTensor
	for i, t := range tensors {
		if !contains(names, t.name) {
			continue
		}
		end := uint64(dataSize)
		if i+1 < len(tensors) {
			end = tensors[i+1].offset
		}
		if dataSize < 0 || t.offset > uint64(dataSize) || end > uint64(dataSize) || end < t.offset {
			return nil, fmt.Errorf("%s: tensor %q lies outside the file's data", path, t.name)
		}
		out = append(out, LazyTensor{Name: t.name, Bytes: int64(end - t.offset)})
	}
	return out, nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
