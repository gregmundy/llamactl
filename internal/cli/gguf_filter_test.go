package cli

import (
	"testing"

	"github.com/gregmundy/llamactl/internal/hf"
	"github.com/gregmundy/llamactl/internal/models"
)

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

		// unsloth ships MTP drafts in a subdirectory, so the HF sibling
		// rfilename is a path. The prefix test must apply to the basename.
		{"MTP/mtp-gemma-4-12b-it-Q8_0.gguf", true, "mtp- draft inside MTP/ dir"},
		{"mtp/mtp-gemma-4-12b-it-Q8_0.gguf", true, "lowercase dir"},
		{"MTP/gemma-4-12b-it-draft-Q8_0.gguf", true, "anything under an MTP/ dir is auxiliary"},
		{"subdir/mmproj-F16.gguf", true, "mmproj inside a dir"},

		// Negatives — real model files. Must not be flagged auxiliary.
		{"Qwen_Qwen3.6-35B-A3B-Q8_0.gguf", false, "real Q8_0 weights"},
		{"Qwen2.5-3B-Instruct-Q4_K_M.gguf", false, "real Q4_K_M weights"},
		{"gemma-4-e4b-it-Q4_K_M.gguf", false, "real gemma weights"},

		// Careful negatives — names that contain "mtp" or "mmproj" as substrings
		// but are not auxiliary files. The mtp filter is anchored to the
		// "mtp-" prefix (case-insensitive) to avoid these false positives.
		{"empty-mtp-Q4_K_M.gguf", false, "mtp appears but not as a leading auxiliary marker"},
		{"some-model-with-tempo-Q8_0.gguf", false, "mtp is a substring of a longer word"},
		{"Q8_0/gemma-4-12b-it-Q8_0.gguf", false, "real weights inside a quant-named dir"},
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

// unsloth's Gemma 4 repos list MTP/mtp-…-Q8_0.gguf before the real Q8_0
// weights (uppercase sorts first). findQuantFile returns the first quant
// match, so the draft must be filtered or `add --quant Q8_0` installs a
// 0.47 GB draft that llama-server can't load standalone.
func TestFindQuantFile_SkipsMTPDraftInSubdirectory(t *testing.T) {
	repo := hf.Repo{
		ID: "unsloth/gemma-4-12b-it-GGUF",
		Siblings: []hf.File{
			{RFilename: "MTP/mtp-gemma-4-12b-it-Q8_0.gguf", LFS: &hf.LFSInfo{SHA256: "draft", Size: 465_109_248}},
			{RFilename: "gemma-4-12b-it-Q8_0.gguf", LFS: &hf.LFSInfo{SHA256: "real", Size: 12_669_647_680}},
		},
	}
	file, sha, size, err := findQuantFile(repo, models.Q8_0)
	if err != nil {
		t.Fatalf("findQuantFile: %v", err)
	}
	if file != "gemma-4-12b-it-Q8_0.gguf" || sha != "real" || size != 12_669_647_680 {
		t.Errorf("picked %q (sha %s, %d bytes), want the real 12.7 GB weights", file, sha, size)
	}
}
