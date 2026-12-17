package gguf

import "math"

// KVLayer is one transformer block's contribution to the KV cache.
type KVLayer struct {
	HeadsKV  int  // key/value heads kept (fewer than attention heads under GQA)
	KeyLen   int  // dims per key head
	ValueLen int  // dims per value head
	Sliding  bool // sliding-window layer: keeps a window, not the whole context
}

// KVLayout is the attention geometry that sizes llama.cpp's KV cache,
// read from the <arch>.attention.* header keys. Layers is empty when the
// header doesn't carry enough to work it out.
type KVLayout struct {
	Layers []KVLayer
	// SlidingWindow is the window, in tokens, of the Sliding layers.
	SlidingWindow int
}

const (
	// Generous bound for header dimensions and flattened KV rows.
	maxKVDimension = 1 << 24
	// llama.cpp sizes a sliding-window cache as window×sequences plus one
	// micro-batch (n_ubatch, default 512), rounded up to its cell padding.
	kvUBatch  = 512
	kvCellPad = 256
)

// kvRowBytes returns the bytes one cell of n values takes in ggml type
// kind. Quantized types pack 32 values per block.
func kvRowBytes(n int, kind string) int64 {
	blocks := int64((n + 31) / 32)
	switch kind {
	case "f32":
		return int64(n) * 4
	case "q8_0":
		return blocks * 34
	case "q5_1":
		return blocks * 24
	case "q5_0":
		return blocks * 22
	case "q4_1":
		return blocks * 20
	case "q4_0":
		return blocks * 18
	default: // f16, bf16, and anything newer
		return int64(n) * 2
	}
}

// Bytes returns the KV cache size llama.cpp allocates for a context of
// ctx tokens shared by seqs server slots (llama-server defaults to 4,
// with one unified cache), with K and V stored as kType / vType
// (--cache-type-k / --cache-type-v values such as "f16" or "q8_0").
// Returns 0 when the layout is unknown.
func (l KVLayout) Bytes(ctx, seqs int, kType, vType string) int64 {
	if len(l.Layers) == 0 || ctx <= 0 {
		return 0
	}
	if seqs < 1 {
		seqs = 1
	}
	slidingCells := ctx
	if l.SlidingWindow > 0 && seqs <= (math.MaxInt-kvUBatch-kvCellPad)/l.SlidingWindow {
		c := l.SlidingWindow*seqs + kvUBatch
		c = (c + kvCellPad - 1) / kvCellPad * kvCellPad
		if c < slidingCells {
			slidingCells = c
		}
	}
	var total int64
	for _, layer := range l.Layers {
		cells := int64(ctx)
		if layer.Sliding {
			cells = int64(slidingCells)
		}
		row := kvRowBytes(layer.HeadsKV*layer.KeyLen, kType) + kvRowBytes(layer.HeadsKV*layer.ValueLen, vType)
		if row <= 0 || cells > (math.MaxInt64-total)/row {
			return math.MaxInt64
		}
		total += cells * row
	}
	return total
}

// gemma3SlidingPattern: Gemma 3 files carry attention.sliding_window but
// no pattern key; llama.cpp hardcodes five sliding layers then one global.
const gemma3SlidingPattern = 6

// kvLayoutFrom builds the layout from the header's key/value pairs.
// scalar looks up an integer key; array looks up a per-layer integer
// array (bools read as 0/1). Any missing essential yields the zero layout.
func kvLayoutFrom(arch string, blocks int, scalar func(key string) (int, bool), array func(key string) ([]int64, bool)) KVLayout {
	// Scalar layouts must obey the same 1024-layer limit as per-layer arrays.
	if arch == "" || blocks <= 0 || blocks > maxKeptArrayLen {
		return KVLayout{}
	}
	p := arch + ".attention."

	heads, haveHeads := scalar(p + "head_count")
	embd, haveEmbd := scalar(arch + ".embedding_length")

	if (haveHeads && heads <= 0) || (haveEmbd && embd <= 0) {
		return KVLayout{}
	}
	// Per-head dims: explicit key_length/value_length, else embd/heads.
	derived := 0
	if haveHeads && haveEmbd && embd%heads == 0 {
		derived = embd / heads
	}
	keyLen, ok := scalar(p + "key_length")
	if !ok {
		keyLen = derived
	}
	valueLen, ok := scalar(p + "value_length")
	if !ok {
		valueLen = derived
	}
	if keyLen <= 0 || valueLen <= 0 {
		return KVLayout{}
	}

	// KV heads per layer: an array, a scalar, or (no GQA) every head.
	headsKV := make([]int, blocks)
	if perLayer, isArray := array(p + "head_count_kv"); isArray {
		if len(perLayer) != blocks {
			return KVLayout{}
		}
		for i, v := range perLayer {
			if v <= 0 || v > maxKVDimension {
				return KVLayout{}
			}
			headsKV[i] = int(v)
		}
	} else {
		n, ok := scalar(p + "head_count_kv")
		if !ok {
			if !haveHeads {
				return KVLayout{}
			}
			n = heads
		}
		for i := range headsKV {
			headsKV[i] = n
		}
	}

	// Which layers slide.
	window, _ := scalar(p + "sliding_window")
	sliding := make([]bool, blocks)
	if window > 0 {
		if perLayer, isArray := array(p + "sliding_window_pattern"); isArray {
			if len(perLayer) != blocks {
				return KVLayout{}
			}
			for i, v := range perLayer {
				sliding[i] = v != 0
			}
		} else {
			period, ok := scalar(p + "sliding_window_pattern")
			if !ok && arch == "gemma3" {
				period, ok = gemma3SlidingPattern, true
			}
			// llama.cpp: layer il slides iff il % period < period-1.
			// With no pattern to go on, leave every layer dense: an
			// over-estimate is the safe side for a memory gate.
			if ok && period > 1 {
				for i := range sliding {
					sliding[i] = i%period < period-1
				}
			}
		}
	}
	keyLenSWA, ok := scalar(p + "key_length_swa")
	if !ok {
		keyLenSWA = keyLen
	}
	valueLenSWA, ok := scalar(p + "value_length_swa")
	if !ok {
		valueLenSWA = valueLen
	}

	layout := KVLayout{Layers: make([]KVLayer, blocks), SlidingWindow: window}
	for i := range layout.Layers {
		if headsKV[i] <= 0 || (haveHeads && headsKV[i] > heads) {
			return KVLayout{}
		}
		layer := KVLayer{HeadsKV: headsKV[i], KeyLen: keyLen, ValueLen: valueLen, Sliding: sliding[i]}
		if layer.Sliding {
			layer.KeyLen, layer.ValueLen = keyLenSWA, valueLenSWA
		}
		if layer.KeyLen <= 0 || layer.ValueLen <= 0 || layer.HeadsKV > maxKVDimension/max(layer.KeyLen, layer.ValueLen) {
			return KVLayout{}
		}
		layout.Layers[i] = layer
	}
	return layout
}
