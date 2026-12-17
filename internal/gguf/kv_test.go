package gguf

import (
	"bytes"
	"testing"

	"github.com/gregmundy/llamactl/internal/gguftest"
)

const MiB = int64(1) << 20

func u32(key string, v uint32) gguftest.KV {
	return gguftest.KV{Key: key, Type: gguftest.TypeU32, Value: v}
}

func u32Array(key string, vs ...uint32) gguftest.KV {
	items := make([]any, len(vs))
	for i, v := range vs {
		items[i] = v
	}
	return gguftest.KV{Key: key, Type: gguftest.TypeArray, Value: gguftest.ArrayValue{ElemType: gguftest.TypeU32, Items: items}}
}

func boolArray(key string, vs ...bool) gguftest.KV {
	items := make([]any, len(vs))
	for i, v := range vs {
		items[i] = v
	}
	return gguftest.KV{Key: key, Type: gguftest.TypeArray, Value: gguftest.ArrayValue{ElemType: gguftest.TypeBool, Items: items}}
}

func parse(t *testing.T, kvs ...gguftest.KV) Header {
	t.Helper()
	h, err := parseHeader(bytes.NewReader(gguftest.Build(t, 3, kvs...)))
	if err != nil {
		t.Fatalf("parseHeader: %v", err)
	}
	return h
}

func arch(name string) gguftest.KV {
	return gguftest.KV{Key: "general.architecture", Type: gguftest.TypeString, Value: name}
}

// A plain GQA transformer: every layer keeps the whole context, with
// head_count_kv heads of embedding_length/head_count dims each.
func TestKVLayout_DenseModelFromScalars(t *testing.T) {
	h := parse(t,
		arch("qwen3"),
		u32("qwen3.block_count", 36),
		u32("qwen3.embedding_length", 4096),
		u32("qwen3.attention.head_count", 32),
		u32("qwen3.attention.head_count_kv", 8),
	)
	if len(h.KV.Layers) != 36 {
		t.Fatalf("layers = %d, want 36", len(h.KV.Layers))
	}
	for i, l := range h.KV.Layers {
		if l.HeadsKV != 8 || l.KeyLen != 128 || l.ValueLen != 128 || l.Sliding {
			t.Fatalf("layer %d = %+v, want 8 heads × 128 dims, dense", i, l)
		}
	}
	// K and V: 36 layers × 16384 cells × 8 heads × 128 dims × 2 bytes each.
	want := int64(2) * 36 * 16384 * 8 * 128 * 2
	if got := h.KV.Bytes(16384, 4, "f16", "f16"); got != want {
		t.Errorf("Bytes(16384, f16) = %d, want %d", got, want)
	}
}

func TestKVLayout_ExplicitKeyLengthBeatsDerived(t *testing.T) {
	h := parse(t,
		arch("llama"),
		u32("llama.block_count", 2),
		u32("llama.embedding_length", 4096),
		u32("llama.attention.head_count", 32),
		u32("llama.attention.head_count_kv", 8),
		u32("llama.attention.key_length", 256),
		u32("llama.attention.value_length", 64),
	)
	l := h.KV.Layers[0]
	if l.KeyLen != 256 || l.ValueLen != 64 {
		t.Errorf("layer = %+v, want key 256 / value 64 from the explicit keys", l)
	}
}

func TestKVLayout_HeadCountKVDefaultsToHeadCount(t *testing.T) {
	h := parse(t,
		arch("llama"),
		u32("llama.block_count", 4),
		u32("llama.embedding_length", 1024),
		u32("llama.attention.head_count", 16),
	)
	if got := h.KV.Layers[0].HeadsKV; got != 16 {
		t.Errorf("HeadsKV = %d, want 16 (no GQA key means every head keeps K/V)", got)
	}
}

// gemma4Kvs reproduces the attention keys of unsloth/gemma-4-12b-it-GGUF
// (read from the real file): 48 layers, every sixth one a global layer
// with 1 KV head of 512 dims, the rest sliding-window layers with 8 KV
// heads of 256 dims and a 1024-token window.
func gemma4Kvs() []gguftest.KV {
	heads := make([]uint32, 48)
	sliding := make([]bool, 48)
	for i := range heads {
		if i%6 == 5 {
			heads[i], sliding[i] = 1, false
		} else {
			heads[i], sliding[i] = 8, true
		}
	}
	return []gguftest.KV{
		arch("gemma4"),
		u32("gemma4.block_count", 48),
		u32("gemma4.embedding_length", 3840),
		u32("gemma4.attention.head_count", 16),
		u32Array("gemma4.attention.head_count_kv", heads...),
		u32("gemma4.attention.key_length", 512),
		u32("gemma4.attention.value_length", 512),
		u32("gemma4.attention.sliding_window", 1024),
		boolArray("gemma4.attention.sliding_window_pattern", sliding...),
		u32("gemma4.attention.key_length_swa", 256),
		u32("gemma4.attention.value_length_swa", 256),
	}
}

// Pinned to llama-server's own log for gemma-4-12b-it Q4_K_M (llama.cpp
// v1.0.0, Apple M5, 4 slots, unified KV):
//
//	ctx 8192  f16:  non-SWA 128.00 MiB + SWA 1440.00 MiB
//	ctx 16384 f16:  non-SWA 256.00 MiB + SWA 1440.00 MiB
//	ctx 16384 q8_0: non-SWA 136.00 MiB + SWA  765.00 MiB
//
// Sliding-window layers hold window×slots+512 cells however large the
// context is, which is why doubling ctx adds only 128 MiB.
func TestKVLayout_Gemma4MatchesLlamaServerLog(t *testing.T) {
	h := parse(t, gemma4Kvs()...)
	cases := []struct {
		ctx  int
		kind string
		want int64
	}{
		{8192, "f16", (128 + 1440) * MiB},
		{16384, "f16", (256 + 1440) * MiB},
		{16384, "q8_0", (136 + 765) * MiB},
	}
	for _, tc := range cases {
		if got := h.KV.Bytes(tc.ctx, 4, tc.kind, tc.kind); got != tc.want {
			t.Errorf("Bytes(ctx=%d, %s) = %d MiB, want %d MiB", tc.ctx, tc.kind, got/MiB, tc.want/MiB)
		}
	}
}

// A sliding-window layer never holds more cells than the context.
func TestKVLayout_SlidingLayersCappedAtContext(t *testing.T) {
	h := parse(t, gemma4Kvs()...)
	// At ctx 2048 every layer holds 2048 cells.
	want := int64(2) * 2048 * 2 * (40*8*256 + 8*1*512)
	if got := h.KV.Bytes(2048, 4, "f16", "f16"); got != want {
		t.Errorf("Bytes(2048) = %d, want %d", got, want)
	}
}

// Gemma 3 files carry sliding_window but no pattern; llama.cpp hardcodes
// "five sliding layers, then one global".
func TestKVLayout_Gemma3ImpliedPattern(t *testing.T) {
	h := parse(t,
		arch("gemma3"),
		u32("gemma3.block_count", 12),
		u32("gemma3.embedding_length", 1024),
		u32("gemma3.attention.head_count", 8),
		u32("gemma3.attention.head_count_kv", 4),
		u32("gemma3.attention.sliding_window", 1024),
	)
	var sliding int
	for i, l := range h.KV.Layers {
		if l.Sliding {
			sliding++
		}
		if want := i%6 != 5; l.Sliding != want {
			t.Errorf("layer %d Sliding = %v, want %v", i, l.Sliding, want)
		}
	}
	if sliding != 10 {
		t.Errorf("sliding layers = %d, want 10 of 12", sliding)
	}
}

// An unknown architecture with a window but no pattern is sized as if
// every layer kept the whole context: over-estimating is the safe side
// for a memory gate.
func TestKVLayout_UnknownArchWithWindowIsTreatedAsDense(t *testing.T) {
	h := parse(t,
		arch("mystery"),
		u32("mystery.block_count", 6),
		u32("mystery.embedding_length", 1024),
		u32("mystery.attention.head_count", 8),
		u32("mystery.attention.sliding_window", 512),
	)
	for i, l := range h.KV.Layers {
		if l.Sliding {
			t.Errorf("layer %d marked sliding with no pattern to go on", i)
		}
	}
}

func TestKVLayout_UnknownWhenGeometryMissing(t *testing.T) {
	for name, kvs := range map[string][]gguftest.KV{
		"no block_count":      {arch("llama"), u32("llama.embedding_length", 4096), u32("llama.attention.head_count", 32)},
		"no head_count":       {arch("llama"), u32("llama.block_count", 32), u32("llama.embedding_length", 4096)},
		"no embedding_length": {arch("llama"), u32("llama.block_count", 32), u32("llama.attention.head_count", 32)},
		"no architecture":     {u32("llama.block_count", 32)},
	} {
		t.Run(name, func(t *testing.T) {
			h := parse(t, kvs...)
			if got := h.KV.Bytes(8192, 4, "f16", "f16"); got != 0 {
				t.Errorf("Bytes = %d, want 0 so callers fall back to their coarse estimate", got)
			}
		})
	}
}

func TestKVLayout_PerLayerArrayOfWrongLengthIsUnknown(t *testing.T) {
	h := parse(t,
		arch("gemma4"),
		u32("gemma4.block_count", 6),
		u32("gemma4.embedding_length", 1024),
		u32("gemma4.attention.head_count", 8),
		u32Array("gemma4.attention.head_count_kv", 8, 8, 8),
	)
	if got := h.KV.Bytes(8192, 4, "f16", "f16"); got != 0 {
		t.Errorf("Bytes = %d, want 0 for a per-layer array that doesn't cover every layer", got)
	}
}

func TestKVBytesPerElement(t *testing.T) {
	// One layer, one head, 32 dims, 1 cell → 32 elements each for K and V.
	l := KVLayout{Layers: []KVLayer{{HeadsKV: 1, KeyLen: 32, ValueLen: 32}}}
	for kind, wantPerSide := range map[string]int64{
		"f32": 128, "f16": 64, "bf16": 64,
		"q8_0": 34, "q5_1": 24, "q5_0": 22, "q4_1": 20, "q4_0": 18,
		"something-new": 64, // unknown types are sized as f16
	} {
		if got := l.Bytes(1, 1, kind, kind); got != 2*wantPerSide {
			t.Errorf("%s: Bytes = %d, want %d", kind, got, 2*wantPerSide)
		}
	}
}

// A second architecture, pinned to llama-server's log for
// Qwen/Qwen3-0.6B-GGUF Q8_0 (llama.cpp v1.0.0, Apple M5):
//
//	ctx 8192  f16:  896.00 MiB (8192 cells, 28 layers)
//	ctx 16384 q8_0: 952.00 MiB
//
// The file's explicit key_length (128) is twice embedding_length /
// head_count (64), so deriving the head size would halve the estimate.
func TestKVLayout_Qwen3MatchesLlamaServerLog(t *testing.T) {
	h := parse(t,
		arch("qwen3"),
		u32("qwen3.block_count", 28),
		u32("qwen3.embedding_length", 1024),
		u32("qwen3.attention.head_count", 16),
		u32("qwen3.attention.head_count_kv", 8),
		u32("qwen3.attention.key_length", 128),
		u32("qwen3.attention.value_length", 128),
	)
	if got := h.KV.Bytes(8192, 4, "f16", "f16"); got != 896*MiB {
		t.Errorf("ctx 8192 f16 = %d MiB, want 896", got/MiB)
	}
	if got := h.KV.Bytes(16384, 4, "q8_0", "q8_0"); got != 952*MiB {
		t.Errorf("ctx 16384 q8_0 = %d MiB, want 952", got/MiB)
	}
}

func TestKVGeometryLimit(t *testing.T) {
	for _, tc := range []struct {
		blocks, heads uint32
		want          int
	}{{1024, 8, 1024}, {1025, 8, 0}, {1, 8, 1}, {1, 0, 0}, {1, 9, 0}} {
		h := parse(t, arch("test"), u32("test.context_length", 4096), u32("test.block_count", tc.blocks), u32("test.embedding_length", 1024), u32("test.attention.head_count", 8), u32("test.attention.head_count_kv", tc.heads))
		if len(h.KV.Layers) != tc.want || h.ContextLength != 4096 {
			t.Errorf("%+v: layers=%d trained=%d", tc, len(h.KV.Layers), h.ContextLength)
		}
	}
}

func TestKVInvalidDimensions(t *testing.T) {
	for _, blocks := range []gguftest.KV{u32("test.block_count", 1), {Key: "test.block_count", Type: gguftest.TypeBool, Value: true}} {
		width := uint32(1024)
		if blocks.Type == gguftest.TypeU32 {
			width++
		}
		h := parse(t, arch("test"), blocks, u32("test.embedding_length", width), u32("test.attention.head_count", 8))
		if len(h.KV.Layers) != 0 {
			t.Errorf("accepted invalid block count or fractional head width: %+v", h.KV)
		}
	}
}
