package safety

import "github.com/gregmundy/llamactl/internal/models"

// LoadEstimate returns the expected RSS in bytes for a llama-server
// instance loading the given GGUF at the given context size.
//
// Formula: fileSize × ctxMultiplier(ctx), where ctxMultiplier is a
// step function chosen empirically from Apple M5 telemetry. The
// 32K–128K range was originally a single 2.5× tier; v1.8.0 split it
// because KV cache scales linearly with ctx but the model weights
// stay constant — a single band over a 4× ctx range over-refuses at
// the low end and under-refuses at the top:
//
//	ctx ≤   8192 → 1.5× (gemma-4-e4b-it: 1.78×, qwen2.5-3b: 1.35×, rounded up)
//	ctx ≤  32768 → 1.8× (KV growth, weights constant)
//	ctx ≤  65536 → 2.0× (xl-context recipe)
//	ctx ≤ 131072 → 3.0× (KV starts dominating; 14B @ 128K lands ≈2.5×)
//	ctx >  131072 → 3.5× (paranoid ceiling for very-long contexts)
//
// The arch parameter is accepted for future per-architecture tuning but
// is currently unused; all architectures share the same multiplier table.
//
// Returns 0 when fileSize ≤ 0. Negative ctx is treated as the base tier.
func LoadEstimate(fileSize int64, _ models.Arch, ctx int) int64 {
	if fileSize <= 0 {
		return 0
	}
	var multiplier float64
	switch {
	case ctx <= 8192:
		multiplier = 1.5
	case ctx <= 32768:
		multiplier = 1.8
	case ctx <= 65536:
		multiplier = 2.0
	case ctx <= 131072:
		multiplier = 3.0
	default:
		multiplier = 3.5
	}
	return int64(float64(fileSize) * multiplier)
}

// LoadEstimateWithKV returns the expected footprint of a llama-server
// whose KV cache has been sized from the model's GGUF header:
//
//	file + KV cache + runtime overhead
//
// Runtime overhead covers what llama-server holds beyond the weights and
// the cache: compute buffers (~320–390 MiB at 8K–16K ctx) and a host-side
// copy of some tensors (~8% of the file), measured against llama-server's
// own memory breakdown. It is max(512 MiB, 8% of file) + 512 MiB.
//
// Unlike LoadEstimate's ctx tiers this follows the model's real geometry
// and the cache type, so a q8_0 cache or a sliding-window model is not
// charged for memory it never allocates.
func LoadEstimateWithKV(fileSize, kvBytes int64) int64 {
	if fileSize <= 0 {
		return 0
	}
	if kvBytes < 0 {
		kvBytes = 0
	}
	return fileSize + kvBytes + runtimeOverhead(fileSize)
}

func runtimeOverhead(fileSize int64) int64 {
	const half = int64(512) << 20
	hostCopy := fileSize * 8 / 100
	if hostCopy < half {
		hostCopy = half
	}
	return hostCopy + half
}
