package safety

import "github.com/gregmundy/llamactl/internal/models"

// LoadEstimate returns the expected RSS in bytes for a llama-server
// instance loading the given GGUF at the given context size.
//
// Formula: fileSize × ctxMultiplier(ctx), where ctxMultiplier is a
// step function chosen empirically from Apple M5 telemetry:
//
//	ctx ≤   8192 → 1.5× (gemma-4-e4b-it: 1.78×, qwen2.5-3b: 1.35×, rounded up)
//	ctx ≤  32768 → 1.8× (KV growth, weights constant)
//	ctx ≤ 131072 → 2.5× (long-context recipe headroom)
//	ctx >  131072 → 3.0× (paranoid ceiling for very-long contexts)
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
	case ctx <= 131072:
		multiplier = 2.5
	default:
		multiplier = 3.0
	}
	return int64(float64(fileSize) * multiplier)
}
