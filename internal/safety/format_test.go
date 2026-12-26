package safety

import (
	"strings"
	"testing"
)

func TestFormatServeReason_RunningSet(t *testing.T) {
	gib := GiB
	runs := []Run{
		{ID: "gemma-4-e4b-it", RSS: 5 * GiB},
		{ID: "qwen3-1.7b", RSS: int64(2.2 * float64(gib))},
	}
	got := formatServeReason(
		"qwen3.6-35b-a3b",
		18*GiB,                   // budget
		int64(7.2*float64(gib)),  // used
		int64(37.8*float64(gib)), // est
		24*GiB,                   // memsize
		6*GiB,                    // reserve
		32768,                    // ctx
		21*GiB,                   // fileSize
		0,                        // kvBytes (tier estimate)
		runs,
		0, // draftBytes
		0, // companionBytes
		0, // promptCacheBytes
	)
	for _, want := range []string{
		"would exceed your memory budget",
		"budget", "in use", "this model", "total", "over by",
		"gemma-4-e4b-it", "qwen3-1.7b",
		"ctx=32768",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("formatServeReason missing %q\n---\n%s\n---", want, got)
		}
	}
}

func TestFormatServeReason_Solo(t *testing.T) {
	gib := GiB
	got := formatServeReason(
		"qwen3.6-35b-a3b",
		18*GiB, 0,
		int64(37.8*float64(gib)),
		24*GiB, 6*GiB, 32768, 21*GiB, 0,
		nil, // no running set
		0,   // draftBytes
		0,   // companionBytes
		0,   // promptCacheBytes
	)
	if !strings.Contains(got, "0 B") {
		t.Errorf("expected '0 B' for empty in-use line; got:\n%s", got)
	}
	for _, banned := range []string{"gemma", "qwen3-1.7b"} {
		if strings.Contains(got, banned) {
			t.Errorf("solo Reason should not name any running model: %q in:\n%s", banned, got)
		}
	}
}

func TestFormatAddReason(t *testing.T) {
	gib := GiB
	got := formatAddReason("Qwen3.6-35B-A3B-UD-Q4_K_M.gguf",
		"/Users/greg/.local/share/llama-models", 21*GiB, int64(18.3*float64(gib)), 1*GiB)
	for _, want := range []string{
		"would exceed available disk space",
		"download", "free", "headroom", "shortfall",
		"Qwen3.6-35B-A3B-UD-Q4_K_M.gguf",
		"/Users/greg/.local/share/llama-models",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("formatAddReason missing %q\n---\n%s\n---", want, got)
		}
	}
}

func TestFormatFitWarning(t *testing.T) {
	gib := GiB
	runs := []Run{
		{ID: "gemma-4-e4b-it", RSS: 5 * GiB},
		{ID: "qwen3-1.7b", RSS: int64(2.2 * float64(gib))},
	}
	got := FormatFitWarning(18*GiB, int64(7.2*float64(gib)), int64(12.3*float64(gib)), runs)
	for _, want := range []string{
		"warning",
		"would NOT start",
		"budget", "in use", "this model", "over by",
		"stop a running model",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("FormatFitWarning missing %q\n---\n%s\n---", want, got)
		}
	}
}
