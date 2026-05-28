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
