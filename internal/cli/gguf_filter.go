package cli

import (
	"path"
	"strings"
)

// isAuxiliaryGGUF reports whether filename is an auxiliary GGUF that
// happens to ship in the same HF repo as the real model weights. These
// include:
//
//   - mmproj: multimodal vision projector (CLIP-side weights). Recognized
//     via substring because real models occasionally embed "mmproj" in
//     a non-leading position (e.g., a model-mmproj-Q4_K_M.gguf pair where
//     the mmproj is still auxiliary).
//   - mtp-: multi-token-prediction speculative draft (bartowski ships these
//     alongside Q8_0 weights). Recognized via prefix only, because "mtp"
//     is a short substring that could collide with real model names.
//     HF sibling names are repo-relative paths, and unsloth ships these
//     under an MTP/ directory, so the prefix is tested against the
//     basename and any file under an mtp/ directory counts too.
//   - ple-: per-layer embedding table (see isPLETable), passed to
//     llama-server with --ple next to a backbone.
//
// llamactl serves real model weights, not auxiliaries. Both fit and add
// must skip these so a substring quant match like "Q8_0" doesn't return
// a 2 GB draft when the real 37 GB weights are sitting next to it.
func isAuxiliaryGGUF(filename string) bool {
	lower := strings.ToLower(filename)
	if strings.Contains(lower, "mmproj") {
		return true
	}
	if strings.HasPrefix(path.Base(lower), "mtp-") || isPLETable(lower) {
		return true
	}
	for _, dir := range strings.Split(path.Dir(lower), "/") {
		if dir == "mtp" {
			return true
		}
	}
	return false
}

// Per-layer embedding (PLE) files. llama.cpp's converter can split a
// model with a PLE table (Gemma 4, Qwen4-Exp) into a backbone exported
// with --no-ple and the table exported with --ple-only; its default
// output names carry a "no-ple-" or "ple-" prefix (conversion/base.py).
// llama-server loads the pair with `-m backbone --ple table`. A PLE-only
// GGUF holds exactly one tensor, per_layer_token_embd.weight
// (src/llama-model-loader.cpp).
const (
	pleTablePrefix    = "ple-"
	pleBackbonePrefix = "no-ple-"
)

// isPLETable reports whether filename is a PLE-only table. Anchored to
// the basename prefix: "ple" alone is a substring of ordinary names.
func isPLETable(filename string) bool {
	return strings.HasPrefix(path.Base(strings.ToLower(filename)), pleTablePrefix)
}

// needsPLECompanion reports whether filename is a backbone exported
// without its PLE table. Its own size understates the load, and
// llama-server can't run it without the table, so it is not a
// standalone model either.
func needsPLECompanion(filename string) bool {
	return strings.HasPrefix(path.Base(strings.ToLower(filename)), pleBackbonePrefix)
}
