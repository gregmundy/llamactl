package cli

import (
	"strings"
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

		// Per-layer embedding (PLE) tables: llama.cpp's converter names a
		// --ple-only export "ple-<name>.gguf" (conversion/base.py). They
		// hold one tensor and only load next to a backbone via --ple.
		{"ple-gemma-4-e4b-it-Q8_0.gguf", true, "ple- table prefix"},
		{"PLE-Qwen4-Exp-Q8_0.gguf", true, "uppercase ple- prefix"},
		{"PLE/ple-gemma-4-e4b-it-BF16.gguf", true, "ple- table inside a dir"},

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

		// "ple" is a common substring; only the leading "ple-" marks a table.
		{"apple-7b-Q4_K_M.gguf", false, "ple inside a longer word"},
		{"people-chat-Q4_K_M.gguf", false, "ple inside a longer word"},
		{"model-ple-Q4_K_M.gguf", false, "ple- not leading"},
		// A --no-ple backbone is the primary weights (it needs a table
		// next to it, see needsPLECompanion), not an auxiliary file.
		{"no-ple-gemma-4-e4b-it-Q4_K_M.gguf", false, "no-ple- backbone is primary weights"},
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

func TestNeedsPLECompanion(t *testing.T) {
	for _, tc := range []struct {
		filename string
		want     bool
	}{
		{"no-ple-gemma-4-e4b-it-Q4_K_M.gguf", true},
		{"NO-PLE-Qwen4-Exp-Q4_K_M.gguf", true},
		{"backbone/no-ple-gemma-4-e4b-it-Q4_K_M.gguf", true},
		{"gemma-4-e4b-it-Q4_K_M.gguf", false},
		{"ple-gemma-4-e4b-it-Q8_0.gguf", false},
		{"piano-ple-Q4_K_M.gguf", false},
		{"no-plex-Q4_K_M.gguf", false},
	} {
		if got := needsPLECompanion(tc.filename); got != tc.want {
			t.Errorf("needsPLECompanion(%q) = %v, want %v", tc.filename, got, tc.want)
		}
	}
}

// A PLE table carries the quant in its name ("ple-…-Q8_0.gguf"). Listed
// before the real Q8_0 weights, the substring match would pick it, and
// the installed "model" would be one embedding table.
func TestFindQuantFile_SkipsPLETableListedFirst(t *testing.T) {
	repo := hf.Repo{
		ID: "org/Qwen4-Exp-GGUF",
		Siblings: []hf.File{
			{RFilename: "ple-Qwen4-Exp-Q8_0.gguf", LFS: &hf.LFSInfo{SHA256: "ple", Size: 3_000_000_000}},
			{RFilename: "Qwen4-Exp-Q8_0.gguf", LFS: &hf.LFSInfo{SHA256: "real", Size: 9_000_000_000}},
		},
	}
	file, sha, size, err := findQuantFile(repo, models.Q8_0)
	if err != nil {
		t.Fatalf("findQuantFile: %v", err)
	}
	if file != "Qwen4-Exp-Q8_0.gguf" || sha != "real" || size != 9_000_000_000 {
		t.Errorf("picked %q (sha %s, %d bytes), want the real weights", file, sha, size)
	}
}

// A self-contained file and a --no-ple backbone of the same quant: only
// the self-contained file is a standalone model, wherever it's listed.
func TestFindQuantFile_PrefersSelfContainedOverBackbone(t *testing.T) {
	repo := hf.Repo{
		ID: "org/gemma-GGUF",
		Siblings: []hf.File{
			{RFilename: "gemma-Q4_K_M.gguf", LFS: &hf.LFSInfo{SHA256: "full", Size: 5_000_000_000}},
			{RFilename: "no-ple-gemma-Q4_K_M.gguf", LFS: &hf.LFSInfo{SHA256: "backbone", Size: 3_000_000_000}},
		},
	}
	// Order must not matter.
	for _, siblings := range [][]hf.File{repo.Siblings, {repo.Siblings[1], repo.Siblings[0]}} {
		repo.Siblings = siblings
		file, sha, _, err := findQuantFile(repo, models.Q4_K_M)
		if err != nil || file != "gemma-Q4_K_M.gguf" || sha != "full" {
			t.Errorf("findQuantFile = %q, %q, %v; want the self-contained file", file, sha, err)
		}
	}
}

// When the only match is a backbone without its PLE table, add can't
// install a working model from one file. Refuse and name the tables
// rather than install weights llama-server won't load on their own.
func TestFindQuantFile_RefusesBackboneThatNeedsPLE(t *testing.T) {
	repo := hf.Repo{
		ID: "org/Qwen4-Exp-GGUF",
		Siblings: []hf.File{
			{RFilename: "no-ple-Qwen4-Exp-Q4_K_M.gguf", LFS: &hf.LFSInfo{SHA256: "backbone", Size: 3_000_000_000}},
			{RFilename: "ple-Qwen4-Exp-Q8_0.gguf", LFS: &hf.LFSInfo{SHA256: "ple", Size: 2_000_000_000}},
		},
	}
	_, _, _, err := findQuantFile(repo, models.Q4_K_M)
	if err == nil {
		t.Fatal("expected an error for a backbone that needs a PLE table")
	}
	for _, want := range []string{"no-ple-Qwen4-Exp-Q4_K_M.gguf", "per-layer embedding", "ple-Qwen4-Exp-Q8_0.gguf", "--ple"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %q; got: %v", want, err)
		}
	}
}
