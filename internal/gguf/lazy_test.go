package gguf

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gregmundy/llamactl/internal/gguftest"
)

func writeLazyGGUF(t *testing.T, arch string, tensors []gguftest.Tensor, dataBytes int) string {
	t.Helper()
	hdr := gguftest.BuildWithTensors(t, 3, tensors,
		gguftest.KV{Key: "general.architecture", Type: gguftest.TypeString, Value: arch})
	start := (len(hdr) + 31) / 32 * 32
	data := make([]byte, start-len(hdr)+dataBytes)
	path := filepath.Join(t.TempDir(), "m.gguf")
	if err := os.WriteFile(path, append(hdr, data...), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLazyTensorsSizesPLEFromTheNextOffset(t *testing.T) {
	path := writeLazyGGUF(t, "gemma4", []gguftest.Tensor{
		{Name: "blk.0.attn_q.weight", Dims: []uint64{4, 4}, Offset: 5000},
		{Name: "token_embd.weight", Dims: []uint64{4, 4}, Offset: 0},
		{Name: "per_layer_token_embd.weight", Dims: []uint64{4, 4}, Offset: 1024},
	}, 6000)
	got, err := LazyTensors(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "per_layer_token_embd.weight" || got[0].Bytes != 5000-1024 {
		t.Errorf("lazy = %+v", got)
	}
}

func TestLazyTensorsSizesTheLastTensorFromTheFileEnd(t *testing.T) {
	path := writeLazyGGUF(t, "qwen4exp", []gguftest.Tensor{
		{Name: "blk.0.attn_q.weight", Dims: []uint64{4, 4}, Offset: 0},
		{Name: "per_layer_token_embd.weight", Dims: []uint64{4, 4}, Offset: 512},
	}, 512+3000)
	got, err := LazyTensors(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Bytes != 3000 {
		t.Errorf("lazy = %+v", got)
	}
}

// gemma3n has per_layer_token_embd too, but llama.cpp keeps it resident.
func TestLazyTensorsOnlyForArchitecturesThatReadThemLazily(t *testing.T) {
	for _, arch := range []string{"gemma3n", "llama", ""} {
		path := writeLazyGGUF(t, arch, []gguftest.Tensor{
			{Name: "per_layer_token_embd.weight", Dims: []uint64{4, 4}, Offset: 0},
			{Name: "blk.0.attn_q.weight", Dims: []uint64{4, 4}, Offset: 2048},
		}, 4096)
		if got, err := LazyTensors(path); err != nil || len(got) != 0 {
			t.Errorf("%q: lazy = %+v, %v", arch, got, err)
		}
	}
}

func TestLazyTensorsNoneWithoutPLE(t *testing.T) {
	path := writeLazyGGUF(t, "gemma4", []gguftest.Tensor{
		{Name: "token_embd.weight", Dims: []uint64{4, 4}, Offset: 0},
		{Name: "blk.0.attn_q.weight", Dims: []uint64{4, 4}, Offset: 2048},
	}, 4096)
	if got, err := LazyTensors(path); err != nil || len(got) != 0 {
		t.Errorf("lazy = %+v, %v", got, err)
	}
}

// A size that can't be trusted is reported as an error, so callers count
// the whole file rather than subtracting a wrong number.
func TestLazyTensorsRejectsImpossibleOffsets(t *testing.T) {
	path := writeLazyGGUF(t, "gemma4", []gguftest.Tensor{
		{Name: "blk.0.attn_q.weight", Dims: []uint64{4, 4}, Offset: 0},
		{Name: "per_layer_token_embd.weight", Dims: []uint64{4, 4}, Offset: 1 << 40},
	}, 4096)
	if got, err := LazyTensors(path); err == nil {
		t.Errorf("lazy = %+v, want an error for an offset past the end of the file", got)
	}
}
