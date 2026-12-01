package safety

import (
	"testing"

	"github.com/gregmundy/llamactl/internal/models"
)

func TestLoadEstimate_Tiers(t *testing.T) {
	const GiB = int64(1) << 30
	file := 10 * GiB

	cases := []struct {
		name string
		ctx  int
		want int64 // file × multiplier
	}{
		{"base tier ctx=4096", 4096, int64(float64(file) * 1.5)},
		{"base tier ctx=8192 boundary", 8192, int64(float64(file) * 1.5)},
		{"mid tier ctx=8193", 8193, int64(float64(file) * 1.8)},
		{"mid tier ctx=32768 boundary", 32768, int64(float64(file) * 1.8)},
		{"xl tier ctx=32769", 32769, int64(float64(file) * 2.0)},
		{"xl tier ctx=65536 boundary", 65536, int64(float64(file) * 2.0)},
		{"long tier ctx=65537", 65537, int64(float64(file) * 3.0)},
		{"long tier ctx=131072 boundary", 131072, int64(float64(file) * 3.0)},
		{"extreme tier ctx=131073", 131073, int64(float64(file) * 3.5)},
		{"extreme tier ctx=1_000_000", 1_000_000, int64(float64(file) * 3.5)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := LoadEstimate(file, models.ArchQwen3, tc.ctx)
			if got != tc.want {
				t.Errorf("LoadEstimate(%d, qwen3, %d) = %d, want %d", file, tc.ctx, got, tc.want)
			}
		})
	}
}

func TestLoadEstimate_ArchUnused(t *testing.T) {
	const GiB = int64(1) << 30
	file := 5 * GiB
	ctx := 32768
	known := LoadEstimate(file, models.ArchQwen3, ctx)
	unknown := LoadEstimate(file, models.Arch("qwen3_5_moe"), ctx)
	empty := LoadEstimate(file, models.Arch(""), ctx)
	if known != unknown || known != empty {
		t.Errorf("expected arch to be a no-op in v1.7.0; got known=%d unknown=%d empty=%d", known, unknown, empty)
	}
}

func TestLoadEstimate_ZeroFileSize(t *testing.T) {
	got := LoadEstimate(0, models.ArchLlama3, 8192)
	if got != 0 {
		t.Errorf("LoadEstimate(0, ...) = %d, want 0", got)
	}
}

func TestLoadEstimate_NegativeCtxTreatedAsBase(t *testing.T) {
	const GiB = int64(1) << 30
	file := 1 * GiB
	got := LoadEstimate(file, models.ArchLlama3, -1)
	want := int64(float64(file) * 1.5)
	if got != want {
		t.Errorf("LoadEstimate(%d, ..., -1) = %d, want %d (base tier)", file, got, want)
	}
}

// Measured on Apple M5 with llama.cpp v1.0.0, gemma-4-12b-it Q4_K_M
// (7,121,861,440 bytes), from llama-server's memory breakdown: Metal
// (model + context + compute) plus host. The estimate must never come in
// under what the server uses, and should stay within 5% above it.
func TestLoadEstimateWithKV_MatchesMeasuredServer(t *testing.T) {
	const MiB = int64(1) << 20
	const file = int64(7_121_861_440)
	cases := []struct {
		name     string
		kvMiB    int64
		measured int64 // MiB
	}{
		{"ctx 8192, f16 KV", 1568, 8664 + 582},
		{"ctx 16384, f16 KV", 1696, 8860 + 590},
		{"ctx 16384, q8_0 KV", 901, 8068 + 641},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := LoadEstimateWithKV(file, tc.kvMiB*MiB) / MiB
			if got < tc.measured {
				t.Errorf("estimate %d MiB is under the measured %d MiB", got, tc.measured)
			}
			if limit := tc.measured * 105 / 100; got > limit {
				t.Errorf("estimate %d MiB is more than 5%% over the measured %d MiB", got, tc.measured)
			}
		})
	}
}

// The old ×1.8 tier put the same model at 11.9 GiB for ctx 16384 — 3 GiB
// over what it uses, and over a 16 GiB Mac's 10 GiB budget.
func TestLoadEstimateWithKV_BelowTierMultiplierForRealModel(t *testing.T) {
	const MiB = int64(1) << 20
	const file = int64(7_121_861_440)
	withKV := LoadEstimateWithKV(file, 901*MiB)
	tier := LoadEstimate(file, models.ArchGemma4, 16384)
	if withKV >= tier {
		t.Errorf("KV-based estimate %d should be below the tier estimate %d", withKV, tier)
	}
}

func TestLoadEstimateWithKV_SmallModelKeepsRuntimeFloor(t *testing.T) {
	const MiB = int64(1) << 20
	// A 400 MiB model still needs compute buffers and host-side overhead.
	got := LoadEstimateWithKV(400*MiB, 100*MiB)
	if got < (400+100+1024)*MiB {
		t.Errorf("estimate %d MiB lacks the 1 GiB runtime floor", got/MiB)
	}
}

func TestLoadEstimateWithKV_ZeroFile(t *testing.T) {
	if got := LoadEstimateWithKV(0, 1<<30); got != 0 {
		t.Errorf("LoadEstimateWithKV(0, …) = %d, want 0", got)
	}
}
