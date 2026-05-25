package cli

import "strings"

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
//
// llamactl serves real model weights, not auxiliaries. Both fit and add
// must skip these so a substring quant match like "Q8_0" doesn't return
// a 2 GB draft when the real 37 GB weights are sitting next to it.
func isAuxiliaryGGUF(filename string) bool {
	lower := strings.ToLower(filename)
	if strings.Contains(lower, "mmproj") {
		return true
	}
	if strings.HasPrefix(lower, "mtp-") {
		return true
	}
	return false
}
