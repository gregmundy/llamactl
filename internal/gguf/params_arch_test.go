package gguf_test

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/gregmundy/llamactl/internal/gguf"
	"github.com/gregmundy/llamactl/internal/gguftest"
)

func TestParamsArchLlama3_8B(t *testing.T) {
	raw := gguftest.BuildWithTensors(t, 3,
		[]gguftest.Tensor{
			{Name: "token_embd.weight", Dims: []uint64{4096, 128256}, Type: 0, Offset: 0},
		},
		gguftest.KV{Key: "general.architecture", Type: gguftest.TypeString, Value: "llama"},
		gguftest.KV{Key: "llama.block_count", Type: gguftest.TypeU32, Value: uint32(32)},
	)
	path := filepath.Join(t.TempDir(), "llama-8b.gguf")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := gguf.ReadHeaderWithTensors(path)
	if err != nil {
		t.Fatal(err)
	}
	paramsB := float64(h.ParamsCount) / 1e9
	if paramsB < 8.03*0.85 || paramsB > 8.03*1.15 {
		t.Errorf("Llama-3-8B: paramsB=%.2f, want 8.03 ± 15%%", paramsB)
	}
}

func TestParamsArchLlama3_70B(t *testing.T) {
	raw := gguftest.BuildWithTensors(t, 3,
		[]gguftest.Tensor{
			{Name: "token_embd.weight", Dims: []uint64{8192, 128256}, Type: 0, Offset: 0},
		},
		gguftest.KV{Key: "general.architecture", Type: gguftest.TypeString, Value: "llama"},
		gguftest.KV{Key: "llama.block_count", Type: gguftest.TypeU32, Value: uint32(80)},
	)
	path := filepath.Join(t.TempDir(), "llama-70b.gguf")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := gguf.ReadHeaderWithTensors(path)
	if err != nil {
		t.Fatal(err)
	}
	paramsB := float64(h.ParamsCount) / 1e9
	if paramsB < 70.6*0.85 || paramsB > 70.6*1.15 {
		t.Errorf("Llama-3-70B: paramsB=%.2f, want 70.6 ± 15%%", paramsB)
	}
}

func TestParamsArchQwen2_5_7B(t *testing.T) {
	paramsB := paramsBFor(t, "qwen2",
		[]uint64{3584, 152064}, 28)
	if paramsB < 7.62*0.85 || paramsB > 7.62*1.15 {
		t.Errorf("Qwen2.5-7B: paramsB=%.2f, want 7.62 ± 15%%", paramsB)
	}
}

func TestParamsArchQwen2_5_32B(t *testing.T) {
	paramsB := paramsBFor(t, "qwen2",
		[]uint64{5120, 152064}, 64)
	if paramsB < 32.76*0.85 || paramsB > 32.76*1.15 {
		t.Errorf("Qwen2.5-32B: paramsB=%.2f, want 32.76 ± 15%%", paramsB)
	}
}

func TestParamsArchQwen3_1_7B(t *testing.T) {
	paramsB := paramsBFor(t, "qwen3",
		[]uint64{2048, 151936}, 28)
	if paramsB < 1.72*0.85 || paramsB > 1.72*1.15 {
		t.Errorf("Qwen3-1.7B: paramsB=%.2f, want 1.72 ± 15%%", paramsB)
	}
}

func TestParamsArchQwen3_0_6B(t *testing.T) {
	paramsB := paramsBFor(t, "qwen3",
		[]uint64{1024, 151936}, 28)
	if paramsB < 0.6*0.85 || paramsB > 0.6*1.15 {
		t.Errorf("Qwen3-0.6B: paramsB=%.2f, want 0.6 ± 15%%", paramsB)
	}
}

func TestParamsArchGemma3_4B(t *testing.T) {
	paramsB := paramsBFor(t, "gemma3",
		[]uint64{2560, 262144}, 34)
	if paramsB < 4.30*0.85 || paramsB > 4.30*1.15 {
		t.Errorf("Gemma-3-4B: paramsB=%.2f, want 4.30 ± 15%%", paramsB)
	}
}

func TestParamsArchGemma3_27B(t *testing.T) {
	paramsB := paramsBFor(t, "gemma3",
		[]uint64{5376, 262144}, 62)
	if paramsB < 27.0*0.85 || paramsB > 27.0*1.15 {
		t.Errorf("Gemma-3-27B: paramsB=%.2f, want 27.0 ± 15%%", paramsB)
	}
}

func TestParamsArchMistral7B(t *testing.T) {
	paramsB := paramsBFor(t, "mistral",
		[]uint64{4096, 32000}, 32)
	if paramsB < 7.24*0.85 || paramsB > 7.24*1.15 {
		t.Errorf("Mistral-7B: paramsB=%.2f, want 7.24 ± 15%%", paramsB)
	}
}

// paramsBFor builds a synthetic fixture and runs ReadHeaderWithTensors
// Gemma 4 aliases to gemma3Params until calibration data lands. Asserts
// the alias is wired — a gemma4-arch GGUF lacking parameter_count + size_label
// should still recover a non-zero paramsB via the formula table.
func TestParamsArchGemma4Alias(t *testing.T) {
	// Same dims as Gemma-3-4B; expect the gemma3Params formula to return ~4.3 B.
	paramsB := paramsBFor(t, "gemma4",
		[]uint64{2560, 262144}, 34)
	if paramsB < 4.30*0.85 || paramsB > 4.30*1.15 {
		t.Errorf("Gemma-4 (gemma3 alias) at 2560/262144/34: paramsB=%.2f, want 4.30 ± 15%%", paramsB)
	}
}

// against it, returning paramsB. Test helper shared across arch tests.
func paramsBFor(t *testing.T, arch string, tokenEmbdDims []uint64, blocks uint32) float64 {
	t.Helper()
	raw := gguftest.BuildWithTensors(t, 3,
		[]gguftest.Tensor{
			{Name: "token_embd.weight", Dims: tokenEmbdDims, Type: 0, Offset: 0},
		},
		gguftest.KV{Key: "general.architecture", Type: gguftest.TypeString, Value: arch},
		gguftest.KV{Key: arch + ".block_count", Type: gguftest.TypeU32, Value: blocks},
	)
	path := filepath.Join(t.TempDir(), arch+".gguf")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := gguf.ReadHeaderWithTensors(path)
	if err != nil {
		t.Fatal(err)
	}
	return float64(h.ParamsCount) / 1e9
}

// A complete tensor table is summed exactly, so mixture-of-experts weights
// (3D expert tensors) count. Gemma 4 26B-A4B shapes: 30 blocks, hidden 2816,
// 128 experts of width 704. The dense token_embd formula alone gives ~4.6 B.
func TestParamsMoETensorSum(t *testing.T) {
	const hidden, vocab, blocks, experts, expertFF = 2816, 262144, 30, 128, 704
	tensors := []gguftest.Tensor{{Name: "token_embd.weight", Dims: []uint64{hidden, vocab}}}
	want := uint64(hidden * vocab)
	for b := 0; b < blocks; b++ {
		for _, name := range []string{"ffn_gate_exps", "ffn_up_exps"} {
			tensors = append(tensors, gguftest.Tensor{Name: blkName(b, name), Dims: []uint64{hidden, expertFF, experts}})
			want += hidden * expertFF * experts
		}
		tensors = append(tensors, gguftest.Tensor{Name: blkName(b, "ffn_down_exps"), Dims: []uint64{expertFF, hidden, experts}})
		want += expertFF * hidden * experts
		tensors = append(tensors, gguftest.Tensor{Name: blkName(b, "attn_q"), Dims: []uint64{hidden, hidden}})
		want += hidden * hidden
	}
	raw := gguftest.BuildWithTensors(t, 3, tensors,
		gguftest.KV{Key: "general.architecture", Type: gguftest.TypeString, Value: "gemma4"},
		gguftest.KV{Key: "gemma4.block_count", Type: gguftest.TypeU32, Value: uint32(blocks)},
	)
	path := filepath.Join(t.TempDir(), "gemma4-moe.gguf")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := gguf.ReadHeaderWithTensors(path)
	if err != nil {
		t.Fatal(err)
	}
	if h.ParamsCount != want {
		t.Errorf("ParamsCount=%d (%.2f B), want exact tensor sum %d (%.2f B)", h.ParamsCount, float64(h.ParamsCount)/1e9, want, float64(want)/1e9)
	}
}

func blkName(b int, name string) string {
	return "blk." + strconv.Itoa(b) + "." + name + ".weight"
}
