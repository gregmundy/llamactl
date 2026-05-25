package cli

import "testing"

func TestIsAuxiliaryGGUF(t *testing.T) {
	cases := []struct {
		filename string
		want     bool
		why      string
	}{
		// Multimodal projector (CLIP / vision component).
		{"mmproj-Qwen-7B-Q8_0.gguf", true, "mmproj prefix"},
		{"MMPROJ-Qwen-7B-Q8_0.gguf", true, "case-insensitive"},
		{"Qwen-7B-mmproj.gguf", true, "mmproj anywhere in name"},

		// Multi-token-prediction speculative auxiliary (bartowski packs these).
		{"mtp-Qwen_Qwen3.6-35B-A3B-Q8_0.gguf", true, "mtp- prefix"},
		{"MTP-Qwen-7B-Q4_K_M.gguf", true, "uppercase mtp- prefix"},

		// Negatives — real model files. Must not be flagged auxiliary.
		{"Qwen_Qwen3.6-35B-A3B-Q8_0.gguf", false, "real Q8_0 weights"},
		{"Qwen2.5-3B-Instruct-Q4_K_M.gguf", false, "real Q4_K_M weights"},
		{"gemma-4-e4b-it-Q4_K_M.gguf", false, "real gemma weights"},

		// Careful negatives — names that contain "mtp" or "mmproj" as substrings
		// but are not auxiliary files. The mtp filter is anchored to the
		// "mtp-" prefix (case-insensitive) to avoid these false positives.
		{"empty-mtp-Q4_K_M.gguf", false, "mtp appears but not as a leading auxiliary marker"},
		{"some-model-with-tempo-Q8_0.gguf", false, "mtp is a substring of a longer word"},
	}

	for _, tc := range cases {
		t.Run(tc.filename, func(t *testing.T) {
			got := isAuxiliaryGGUF(tc.filename)
			if got != tc.want {
				t.Errorf("isAuxiliaryGGUF(%q) = %v, want %v (%s)", tc.filename, got, tc.want, tc.why)
			}
		})
	}
}
