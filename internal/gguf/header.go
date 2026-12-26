// Package gguf reads the metadata header of a GGUF file. It does NOT parse
// tensor data — only the leading kv_count section, which contains the
// three keys we care about: general.architecture,
// general.parameter_count, and <arch>.context_length.
package gguf

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
)

var (
	ErrBadMagic            = errors.New("GGUF magic not present")
	ErrUnsupportedVersion  = errors.New("unsupported GGUF version")
	ErrUnsupportedGGUFType = errors.New("unsupported GGUF value type")
)

// Header is the subset of GGUF metadata that llamactl needs.
type Header struct {
	Version       uint32
	TensorCount   uint64
	Architecture  string // general.architecture
	ParamsCount   uint64 // general.parameter_count
	ContextLength uint64 // trained tokens (1..2^24), 0 if unknown
	BlockCount    int    // <arch>.block_count; 0 if absent

	// KV is the attention geometry that sizes the KV cache; its Layers
	// are empty when the header doesn't carry enough to work it out.
	KV KVLayout
}

// GGUF value type codes (subset). Source: GGUF v3 spec.
const (
	typeU8     uint32 = 0
	typeI8     uint32 = 1
	typeU16    uint32 = 2
	typeI16    uint32 = 3
	typeU32    uint32 = 4
	typeI32    uint32 = 5
	typeF32    uint32 = 6
	typeBool   uint32 = 7
	typeString uint32 = 8
	typeArray  uint32 = 9
	typeU64    uint32 = 10
	typeI64    uint32 = 11
	typeF64    uint32 = 12
)

// readLimit caps the number of bytes ReadHeader will pull from disk. Real
// GGUFs embed the full tokenizer vocabulary in the header; Qwen-class
// tokenizers (150k+ tokens) easily span 5-10 MiB. 64 MiB covers any
// reasonable tokenizer and still protects against pathological inputs.
const readLimit = 64 << 20

// ReadHeader opens path and parses the GGUF metadata header. Returns
// typed errors for bad magic, unsupported version, and unsupported
// value types.
func ReadHeader(path string) (Header, error) {
	f, err := os.Open(path)
	if err != nil {
		return Header{}, err
	}
	defer f.Close()
	return parseHeader(io.LimitReader(f, readLimit))
}

func parseHeader(r io.Reader) (Header, error) {
	br := bufio.NewReader(r)

	magic := make([]byte, 4)
	if _, err := io.ReadFull(br, magic); err != nil {
		return Header{}, fmt.Errorf("read magic: %w", err)
	}
	if string(magic) != "GGUF" {
		return Header{}, fmt.Errorf("%w: got %q", ErrBadMagic, magic)
	}

	var h Header
	if err := binary.Read(br, binary.LittleEndian, &h.Version); err != nil {
		return Header{}, fmt.Errorf("read version: %w", err)
	}
	if h.Version != 2 && h.Version != 3 {
		return Header{}, fmt.Errorf("%w: %d", ErrUnsupportedVersion, h.Version)
	}
	if err := binary.Read(br, binary.LittleEndian, &h.TensorCount); err != nil {
		return Header{}, fmt.Errorf("read tensor_count: %w", err)
	}
	var kvCount uint64
	if err := binary.Read(br, binary.LittleEndian, &kvCount); err != nil {
		return Header{}, fmt.Errorf("read kv_count: %w", err)
	}

	// Collect all KVs first because <arch>.context_length depends on
	// the value of general.architecture, and the spec doesn't guarantee
	// the order keys appear in.
	type kvEntry struct {
		key   string
		value any
	}
	const maxKVCount = 10_000
	if kvCount > maxKVCount {
		return Header{}, fmt.Errorf("implausible kv_count %d (exceeds %d)", kvCount, maxKVCount)
	}
	entries := make([]kvEntry, 0, kvCount)
	var sizeLabel string
	for i := uint64(0); i < kvCount; i++ {
		key, err := readString(br)
		if err != nil {
			return Header{}, fmt.Errorf("kv[%d] key: %w", i, err)
		}
		var kind uint32
		if err := binary.Read(br, binary.LittleEndian, &kind); err != nil {
			return Header{}, fmt.Errorf("kv[%d] type: %w", i, err)
		}
		value, err := readValue(br, kind, 0)
		if err != nil {
			return Header{}, fmt.Errorf("kv[%d] value (key=%q): %w", i, key, err)
		}
		entries = append(entries, kvEntry{key: key, value: value})

		switch key {
		case "general.architecture":
			if s, ok := value.(string); ok {
				h.Architecture = s
			}
		case "general.parameter_count":
			switch v := value.(type) {
			case uint64:
				h.ParamsCount = v
			case int64:
				if v >= 0 {
					h.ParamsCount = uint64(v)
				}
			case uint32:
				h.ParamsCount = uint64(v)
			case int32:
				if v >= 0 {
					h.ParamsCount = uint64(v)
				}
			}
		case "general.size_label":
			if s, ok := value.(string); ok {
				sizeLabel = s
			}
		}
	}

	// Fallback: derive ParamsCount from general.size_label when
	// parameter_count was absent or unparseable. Phase 5 finding:
	// Unsloth/community quants for Gemma 4 and Qwen 2.5 omit
	// general.parameter_count but carry size_label as a string ("3.4B").
	if h.ParamsCount == 0 && sizeLabel != "" {
		h.ParamsCount = parseSizeLabel(sizeLabel)
	}

	if h.Architecture != "" {
		wantKey := h.Architecture + ".context_length"
		for _, kv := range entries {
			if kv.key != wantKey {
				continue
			}
			// Reject bools (toInt64 also handles flag arrays). Unsigned
			// values beyond MaxInt64 convert to negative and fail the range check.
			const maxTrainedContext = 1 << 24
			if _, flag := kv.value.(bool); !flag {
				if n := toInt64(kv.value); n > 0 && n <= maxTrainedContext {
					h.ContextLength = uint64(n)
				}
			}
			break
		}
	}

	scalar := func(key string) (int, bool) {
		for _, kv := range entries {
			if kv.key != key {
				continue
			}
			switch kv.value.(type) {
			case uint8, uint16, uint32, uint64, int8, int16, int32, int64:
				n := toInt64(kv.value)
				if n < 0 || n > maxKVDimension {
					return -1, true
				}
				return int(n), true
			}
			return 0, false
		}
		return 0, false
	}
	// Bound scalar block counts by the same limit as per-layer arrays.
	if h.Architecture != "" {
		if n, ok := scalar(h.Architecture + ".block_count"); ok && n > 0 && n <= maxKeptArrayLen {
			h.BlockCount = n
		}
	}
	array := func(key string) ([]int64, bool) {
		for _, kv := range entries {
			if kv.key == key {
				a, ok := kv.value.([]int64)
				return a, ok
			}
		}
		return nil, false
	}
	h.KV = kvLayoutFrom(h.Architecture, h.BlockCount, scalar, array)

	return h, nil
}

// parseSizeLabel converts strings like "3.4B", "7.5B", "650M", "31B", "1.2T",
// "500K" into a raw parameter count. Suffix is K/M/B/T (case-insensitive).
// Returns 0 if the input doesn't match the expected shape; callers treat 0
// as "unparseable, leave fallback alone".
func parseSizeLabel(s string) uint64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	// Last char is the multiplier suffix.
	last := s[len(s)-1]
	var mult float64
	switch last {
	case 'K', 'k':
		mult = 1e3
	case 'M', 'm':
		mult = 1e6
	case 'B', 'b':
		mult = 1e9
	case 'T', 't':
		mult = 1e12
	default:
		return 0
	}
	n, err := strconv.ParseFloat(s[:len(s)-1], 64)
	if err != nil || n < 0 {
		return 0
	}
	return uint64(n * mult)
}

// ReadHeaderWithTensors is ReadHeader plus a best-effort tensor-info walk
// when the kv-block paths leave ParamsCount=0. Walks tensor descriptors
// looking for "token_embd.weight"; on hit, computes paramsB via
// paramsBFromTokenEmbd[arch] (defined in params_arch.go) and updates
// ParamsCount. Returns early after the hit. On any walk error, returns the
// kv-block-derived header unchanged — never aborts.
func ReadHeaderWithTensors(path string) (Header, error) {
	f, err := os.Open(path)
	if err != nil {
		return Header{}, err
	}
	defer f.Close()
	return parseHeaderWithTensors(io.LimitReader(f, readLimit))
}

func parseHeaderWithTensors(r io.Reader) (Header, error) {
	br := bufio.NewReader(r)
	h, err := parseHeader(br)
	if err != nil {
		return h, err
	}
	if h.ParamsCount > 0 {
		return h, nil // kv-block already filled it; skip the walk
	}
	if h.TensorCount == 0 {
		return h, nil // nothing to walk
	}
	// Cap the walk so a corrupted tensor_count doesn't drive us off a cliff.
	const maxTensors = 100_000
	walkCount := h.TensorCount
	if walkCount > maxTensors {
		walkCount = maxTensors
	}
	// Sum every tensor's element count: exact, and it counts 3D expert
	// tensors that the per-arch token_embd formulas know nothing about
	// (Gemma 4 26B-A4B read as 4.6 B). The formula remains the fallback
	// for truncated walks and synthetic files with no block tensors.
	var sum uint64
	sumOK, sawBlock := true, false
	hiddenDim, vocabSize := 0, 0
	estimate := func() Header {
		if sumOK && sawBlock && sum > 0 {
			h.ParamsCount = sum
			return h
		}
		if formula, ok := paramsBFromTokenEmbd[h.Architecture]; ok && formula != nil && hiddenDim > 0 {
			if paramsB := formula(hiddenDim, vocabSize, h.BlockCount); paramsB > 0 {
				h.ParamsCount = uint64(paramsB * 1e9)
			}
		}
		return h
	}
	for i := uint64(0); i < walkCount; i++ {
		name, err := readString(br)
		if err != nil {
			sumOK = false
			return estimate(), nil
		}
		var nDims uint32
		if err := binary.Read(br, binary.LittleEndian, &nDims); err != nil || nDims > 8 {
			sumOK = false
			return estimate(), nil
		}
		dims := make([]uint64, nDims)
		for j := range dims {
			if err := binary.Read(br, binary.LittleEndian, &dims[j]); err != nil {
				sumOK = false
				return estimate(), nil
			}
		}
		var tensorType uint32
		var offset uint64
		if binary.Read(br, binary.LittleEndian, &tensorType) != nil || binary.Read(br, binary.LittleEndian, &offset) != nil {
			sumOK = false
			return estimate(), nil
		}
		if name == "token_embd.weight" && len(dims) >= 2 {
			// GGUF stores token_embd.weight as [hidden_dim, vocab_size].
			hiddenDim, vocabSize = int(dims[0]), int(dims[1])
		}
		if strings.HasPrefix(name, "blk.") {
			sawBlock = true
		}
		n := uint64(1)
		for _, d := range dims {
			if d != 0 && n > math.MaxUint64/d {
				sumOK = false
				break
			}
			n *= d
		}
		if sumOK && sum <= math.MaxUint64-n {
			sum += n
		} else {
			sumOK = false
		}
	}
	if walkCount < h.TensorCount {
		sumOK = false // capped walk: the sum would be partial
	}
	return estimate(), nil
}

func readString(r io.Reader) (string, error) {
	var n uint64
	if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
		return "", err
	}
	if n > readLimit {
		return "", fmt.Errorf("string length %d exceeds limit", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return "", err
	}
	return string(buf), nil
}

func readValue(r io.Reader, kind uint32, depth int) (any, error) {
	switch kind {
	case typeU8:
		var v uint8
		err := binary.Read(r, binary.LittleEndian, &v)
		return v, err
	case typeI8:
		var v int8
		err := binary.Read(r, binary.LittleEndian, &v)
		return v, err
	case typeU16:
		var v uint16
		err := binary.Read(r, binary.LittleEndian, &v)
		return v, err
	case typeI16:
		var v int16
		err := binary.Read(r, binary.LittleEndian, &v)
		return v, err
	case typeU32:
		var v uint32
		err := binary.Read(r, binary.LittleEndian, &v)
		return v, err
	case typeI32:
		var v int32
		err := binary.Read(r, binary.LittleEndian, &v)
		return v, err
	case typeF32:
		var v float32
		err := binary.Read(r, binary.LittleEndian, &v)
		return v, err
	case typeBool:
		var v uint8
		err := binary.Read(r, binary.LittleEndian, &v)
		return v != 0, err
	case typeString:
		return readString(r)
	case typeU64:
		var v uint64
		err := binary.Read(r, binary.LittleEndian, &v)
		return v, err
	case typeI64:
		var v int64
		err := binary.Read(r, binary.LittleEndian, &v)
		return v, err
	case typeF64:
		var v float64
		err := binary.Read(r, binary.LittleEndian, &v)
		return v, err
	case typeArray:
		// Arrays appear in every real-world GGUF (tokenizer vocabularies,
		// merges, etc.). We don't need their contents — we just need to
		// advance the cursor past them so subsequent KVs parse correctly.
		var elemType uint32
		if err := binary.Read(r, binary.LittleEndian, &elemType); err != nil {
			return nil, fmt.Errorf("array elem type: %w", err)
		}
		var arrayLen uint64
		if err := binary.Read(r, binary.LittleEndian, &arrayLen); err != nil {
			return nil, fmt.Errorf("array length: %w", err)
		}
		// Count this array even when its contents will be discarded.
		const maxArrayDepth = 8
		depth++
		if depth >= maxArrayDepth && elemType == typeArray && arrayLen > 0 {
			return nil, fmt.Errorf("array nesting exceeds %d levels", maxArrayDepth)
		}
		// Short integer/bool arrays are per-layer attention settings
		// (head_count_kv, sliding_window_pattern) and are kept as []int64.
		// Everything else — tokenizer vocabularies, merges, scores — is
		// read past and dropped.
		keep := arrayLen <= maxKeptArrayLen && isIntegerType(elemType)
		var kept []int64
		if keep {
			kept = make([]int64, 0, arrayLen)
		}
		for i := uint64(0); i < arrayLen; i++ {
			v, err := readValue(r, elemType, depth)
			if err != nil {
				return nil, fmt.Errorf("array[%d]: %w", i, err)
			}
			if keep {
				kept = append(kept, toInt64(v))
			}
		}
		if keep {
			return kept, nil
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("%w: %d", ErrUnsupportedGGUFType, kind)
	}
}

// maxKeptArrayLen bounds the per-layer arrays readValue keeps. No model
// has anywhere near this many layers; tokenizer arrays are far longer.
const maxKeptArrayLen = 1024

func isIntegerType(kind uint32) bool {
	switch kind {
	case typeU8, typeI8, typeU16, typeI16, typeU32, typeI32, typeU64, typeI64, typeBool:
		return true
	}
	return false
}

// toInt64 widens an integer or bool GGUF value; anything else is 0.
func toInt64(v any) int64 {
	switch x := v.(type) {
	case uint8:
		return int64(x)
	case int8:
		return int64(x)
	case uint16:
		return int64(x)
	case int16:
		return int64(x)
	case uint32:
		return int64(x)
	case int32:
		return int64(x)
	case uint64:
		return int64(x)
	case int64:
		return x
	case bool:
		if x {
			return 1
		}
	}
	return 0
}
