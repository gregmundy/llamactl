package recipes

import (
	"strings"
	"testing"

	"github.com/gregmundy/llamactl/internal/hardware"
	"github.com/gregmundy/llamactl/internal/models"
	"github.com/gregmundy/llamactl/internal/server"
)

func TestRecipesMapWellFormed(t *testing.T) {
	want := []string{"chat", "code", "long-context", "xl-context", "low-memory", "agent", "thinking"}
	for _, name := range want {
		r, ok := Recipes[name]
		if !ok {
			t.Errorf("Recipes[%q] missing", name)
			continue
		}
		if r.Name != name {
			t.Errorf("Recipes[%q].Name = %q", name, r.Name)
		}
		if r.CtxSize <= 0 {
			t.Errorf("Recipes[%q].CtxSize = %d", name, r.CtxSize)
		}
	}
}

func argvFlag(args []string, name string) (string, bool) {
	for i, a := range args {
		if a == name && i+1 < len(args) {
			return args[i+1], true
		}
	}
	return "", false
}

func argvHasFlag(args []string, name string) bool {
	for _, a := range args {
		if a == name {
			return true
		}
	}
	return false
}

func mkModel(maxCtx int) models.Model {
	return models.Model{ID: "fake", HFRepo: "x/y", Arch: models.ArchLlama3, ParamsB: 7, MaxCtx: maxCtx}
}

func mkHW(ramGB int) hardware.Info {
	return hardware.Info{RAMBytes: uint64(ramGB) * (1 << 30)}
}

func mkVer(build int) server.Version {
	return server.Version{Build: build}
}

func TestFlagsFor_BaseArgvForChat(t *testing.T) {
	args := FlagsFor(Recipes["chat"], mkModel(32768), models.Q4_K_M, "/path/to.gguf", mkHW(64), mkVer(4500), server.Capabilities{FlashAttnTristate: true}, 4.4, 8080, 10)
	if v, _ := argvFlag(args, "--ctx-size"); v != "8192" {
		t.Errorf("--ctx-size = %q, want 8192", v)
	}
	if v, _ := argvFlag(args, "--cache-type-k"); v != "f16" {
		t.Errorf("--cache-type-k = %q, want f16", v)
	}
	if v, _ := argvFlag(args, "--host"); v != "0.0.0.0" {
		t.Errorf("--host = %q, want 0.0.0.0", v)
	}
	if v, _ := argvFlag(args, "--port"); v != "8080" {
		t.Errorf("--port = %q, want 8080", v)
	}
	if v, _ := argvFlag(args, "--n-gpu-layers"); v != "999" {
		t.Errorf("--n-gpu-layers = %q, want 999", v)
	}
}

// TestFlagsFor_XLContextRecipe verifies xl-context emits ctx=65536 with
// q8_0 KV cache. Quality at 64K varies by model — see docs/MANUAL.md.
func TestFlagsFor_XLContextRecipe(t *testing.T) {
	args := FlagsFor(Recipes["xl-context"], mkModel(131072), models.Q4_K_M, "/x",
		mkHW(64), mkVer(4500), server.Capabilities{FlashAttnTristate: true}, 4.4, 8080, 10)
	if v, _ := argvFlag(args, "--ctx-size"); v != "65536" {
		t.Errorf("--ctx-size = %q, want 65536", v)
	}
	if v, _ := argvFlag(args, "--cache-type-k"); v != "q8_0" {
		t.Errorf("--cache-type-k = %q, want q8_0", v)
	}
	if v, _ := argvFlag(args, "--cache-type-v"); v != "q8_0" {
		t.Errorf("--cache-type-v = %q, want q8_0", v)
	}
}

func TestFlagsFor_CtxSizeClampedToModelMaxCtx(t *testing.T) {
	args := FlagsFor(Recipes["long-context"], mkModel(4096), models.Q4_K_M, "/x", mkHW(64), mkVer(4500), server.Capabilities{FlashAttnTristate: true}, 4.4, 8080, 10)
	if v, _ := argvFlag(args, "--ctx-size"); v != "4096" {
		t.Errorf("--ctx-size = %q, want 4096 (clamped from 32768)", v)
	}
}

func TestFlagsFor_MlockOnLargeHost(t *testing.T) {
	args := FlagsFor(Recipes["chat"], mkModel(32768), models.Q4_K_M, "/x", mkHW(64), mkVer(4500), server.Capabilities{FlashAttnTristate: true}, 4.4, 8080, 10)
	if !argvHasFlag(args, "--mlock") {
		t.Error("expected --mlock on 64GB host serving 4.4GB model")
	}
}

func TestFlagsFor_MlockUsesLoadModeWhenSupported(t *testing.T) {
	// llama.cpp v1.x rejects --mlock ("invalid argument"); the same
	// behavior is spelled --load-mode mmap+mlock.
	caps := server.Capabilities{FlashAttnTristate: true, LoadMode: true}
	args := FlagsFor(Recipes["chat"], mkModel(32768), models.Q4_K_M, "/x", mkHW(64), mkVer(4500), caps, 4.4, 8080, 10)
	if argvHasFlag(args, "--mlock") {
		t.Error("--mlock emitted for a llama-server that takes --load-mode")
	}
	if v, _ := argvFlag(args, "--load-mode"); v != "mmap+mlock" {
		t.Errorf("--load-mode = %q, want mmap+mlock", v)
	}
}

func TestFlagsFor_NoLoadModeOnTightHost(t *testing.T) {
	caps := server.Capabilities{FlashAttnTristate: true, LoadMode: true}
	args := FlagsFor(Recipes["chat"], mkModel(32768), models.Q5_K_M, "/x", mkHW(16), mkVer(4500), caps, 10.4, 8080, 10)
	if argvHasFlag(args, "--load-mode") || argvHasFlag(args, "--mlock") {
		t.Error("expected no memory-lock flag on tight host")
	}
}

func TestFlagsFor_NoMlockOnTightHost(t *testing.T) {
	// 16 GB host serving a 14B Q5_K_M (10.4GB) — budget = 0.72, no mlock
	args := FlagsFor(Recipes["chat"], mkModel(32768), models.Q5_K_M, "/x", mkHW(16), mkVer(4500), server.Capabilities{FlashAttnTristate: true}, 10.4, 8080, 10)
	if argvHasFlag(args, "--mlock") {
		t.Error("expected NO --mlock on tight host")
	}
}

func TestFlagsFor_LowMemoryRecipeAlwaysNoMlock(t *testing.T) {
	args := FlagsFor(Recipes["low-memory"], mkModel(32768), models.Q4_K_M, "/x", mkHW(128), mkVer(4500), server.Capabilities{FlashAttnTristate: true}, 4.4, 8080, 10)
	if argvHasFlag(args, "--mlock") {
		t.Error("low-memory recipe must never set --mlock, even on huge host")
	}
	if v, _ := argvFlag(args, "--cache-type-k"); v != "q4_0" {
		t.Errorf("low-memory --cache-type-k = %q, want q4_0", v)
	}
}

func TestFlagsFor_FlashAttnOnModernBuild(t *testing.T) {
	args := FlagsFor(Recipes["chat"], mkModel(32768), models.Q4_K_M, "/x", mkHW(64), mkVer(4500), server.Capabilities{FlashAttnTristate: true}, 4.4, 8080, 10)
	if v, ok := argvFlag(args, "--flash-attn"); !ok || v != "on" {
		t.Errorf("--flash-attn = %q (ok=%v), want on", v, ok)
	}
}

func TestFlagsFor_FlashAttnSkippedOnOldHomebrew(t *testing.T) {
	args := FlagsFor(Recipes["chat"], mkModel(32768), models.Q4_K_M, "/x", mkHW(64), mkVer(1500), server.Capabilities{FlashAttnTristate: true}, 4.4, 8080, 10)
	if argvHasFlag(args, "--flash-attn") {
		t.Error("expected NO --flash-attn on build 1500")
	}
}

func TestFlagsFor_FlashAttnOnLlamavmCustom(t *testing.T) {
	// llamavm-managed builds use cmake counter (small numbers). Assume modern.
	args := FlagsFor(Recipes["chat"], mkModel(32768), models.Q4_K_M, "/x", mkHW(64), mkVer(3), server.Capabilities{FlashAttnTristate: true}, 4.4, 8080, 10)
	if v, ok := argvFlag(args, "--flash-attn"); !ok || v != "on" {
		t.Errorf("--flash-attn = %q (ok=%v), want on (llamavm build)", v, ok)
	}
}

func TestFlagsFor_ModelPathIncluded(t *testing.T) {
	args := FlagsFor(Recipes["chat"], mkModel(32768), models.Q4_K_M, "/path/to/model.gguf", mkHW(64), mkVer(4500), server.Capabilities{FlashAttnTristate: true}, 4.4, 8080, 10)
	v, _ := argvFlag(args, "--model")
	if v != "/path/to/model.gguf" {
		t.Errorf("--model = %q, want /path/to/model.gguf", v)
	}
	// And argv should never contain ; or & or other shell metachars from filenames
	for _, a := range args {
		if strings.ContainsAny(a, ";&|") {
			t.Errorf("argv entry %q contains shell metachars", a)
		}
	}
}

func TestFlagsFor_FlashAttnLegacySyntaxOnOldBuild(t *testing.T) {
	// Modern build threshold met, but caps report legacy (no tristate).
	args := FlagsFor(Recipes["chat"], mkModel(32768), models.Q4_K_M, "/x", mkHW(64),
		mkVer(4500), server.Capabilities{FlashAttnTristate: false}, 4.4, 8080, 10)
	// Should contain bare "--flash-attn" but NOT "--flash-attn", "on".
	if !argvHasFlag(args, "--flash-attn") {
		t.Error("expected --flash-attn (bare) when caps say not tristate")
	}
	for i, a := range args {
		if a == "--flash-attn" && i+1 < len(args) && args[i+1] == "on" {
			t.Errorf("argv[%d:%d] = [%q, %q] — should be bare --flash-attn, not tristate", i, i+2, a, args[i+1])
		}
	}
}

// TestFlagsFor_AgentRecipePinsSamplingAndReasoning verifies the agent
// recipe emits the five new flags with the documented defaults.
func TestFlagsFor_AgentRecipePinsSamplingAndReasoning(t *testing.T) {
	args := FlagsFor(Recipes["agent"], mkModel(32768), models.Q4_K_M, "/x",
		mkHW(64), mkVer(4500), server.Capabilities{FlashAttnTristate: true}, 4.4, 8080, 10)

	want := map[string]string{
		"--temp":      "0",
		"--top-p":     "1",
		"--top-k":     "0",
		"--predict":   "2048",
		"--reasoning": "off",
	}
	for flag, expected := range want {
		got, ok := argvFlag(args, flag)
		if !ok {
			t.Errorf("agent recipe missing %s flag", flag)
			continue
		}
		if got != expected {
			t.Errorf("%s = %q, want %q", flag, got, expected)
		}
	}
}

// TestFlagsFor_AgentRecipeBaseFlagsUnchanged verifies the agent recipe
// still emits the base argv (ctx, kv cache, gpu layers, flash-attn). The
// new fields are purely additive.
func TestFlagsFor_AgentRecipeBaseFlagsUnchanged(t *testing.T) {
	args := FlagsFor(Recipes["agent"], mkModel(32768), models.Q4_K_M, "/x",
		mkHW(64), mkVer(4500), server.Capabilities{FlashAttnTristate: true}, 4.4, 8080, 10)
	if v, _ := argvFlag(args, "--ctx-size"); v != "8192" {
		t.Errorf("--ctx-size = %q, want 8192", v)
	}
	if v, _ := argvFlag(args, "--cache-type-k"); v != "f16" {
		t.Errorf("--cache-type-k = %q, want f16", v)
	}
	if v, _ := argvFlag(args, "--n-gpu-layers"); v != "999" {
		t.Errorf("--n-gpu-layers = %q, want 999", v)
	}
	if !argvHasFlag(args, "--mlock") {
		t.Error("expected --mlock for agent on 64GB host with 4.4GB model")
	}
}

// TestFlagsFor_ThinkingRecipePinsSamplingAndReasoningOn mirrors the
// agent test but verifies the inverse reasoning state: same deterministic
// sampling, --predict bumped to 4096, --reasoning on so the model thinks
// before answering. Failing this test usually means the thinking entry
// drifted from agent's shape without intent — re-check both before
// "fixing."
func TestFlagsFor_ThinkingRecipePinsSamplingAndReasoningOn(t *testing.T) {
	args := FlagsFor(Recipes["thinking"], mkModel(32768), models.Q4_K_M, "/x",
		mkHW(64), mkVer(4500), server.Capabilities{FlashAttnTristate: true}, 4.4, 8080, 10)

	want := map[string]string{
		"--temp":      "0",
		"--top-p":     "1",
		"--top-k":     "0",
		"--predict":   "4096", // doubled vs agent — thinking eats budget
		"--reasoning": "on",
	}
	for flag, expected := range want {
		got, ok := argvFlag(args, flag)
		if !ok {
			t.Errorf("thinking recipe missing %s flag", flag)
			continue
		}
		if got != expected {
			t.Errorf("%s = %q, want %q", flag, got, expected)
		}
	}
}

// TestFlagsFor_AllRecipesIncludeMetrics — the telemetry sidecar reads
// /metrics on every backend; this regression guard ensures no recipe
// can quietly drop the flag.
func TestFlagsFor_AllRecipesIncludeMetrics(t *testing.T) {
	for name := range Recipes {
		args := FlagsFor(Recipes[name], mkModel(32768), models.Q4_K_M, "/x",
			mkHW(64), mkVer(4500), server.Capabilities{FlashAttnTristate: true}, 4.4, 8080, 10)
		if !argvHasFlag(args, "--metrics") {
			t.Errorf("recipe %q missing --metrics", name)
		}
	}
}

// TestFlagsFor_ExistingRecipesDoNotEmitNewFlags is the regression guard
// for chat/code/long-context/low-memory: none of them should suddenly
// inherit --temp/--top-p/--top-k/--predict/--reasoning flags. The new
// fields default to nil/empty in those entries.
func TestFlagsFor_ExistingRecipesDoNotEmitNewFlags(t *testing.T) {
	newFlags := []string{"--temp", "--top-p", "--top-k", "--predict", "--reasoning"}
	for _, name := range []string{"chat", "code", "long-context", "low-memory"} {
		args := FlagsFor(Recipes[name], mkModel(32768), models.Q4_K_M, "/x",
			mkHW(64), mkVer(4500), server.Capabilities{FlashAttnTristate: true}, 4.4, 8080, 10)
		for _, flag := range newFlags {
			if argvHasFlag(args, flag) {
				t.Errorf("recipe %q unexpectedly emitted %s — agent fields leaked into a non-agent recipe", name, flag)
			}
		}
	}
}

// Host is the bind address serve resolves from --host / bind_host. Empty
// keeps the historical default so existing callers are unaffected.
func TestFlagsFor_HostDefaultsToAllInterfaces(t *testing.T) {
	args := FlagsFor(Recipes["chat"], mkModel(32768), models.Q4_K_M, "/m.gguf", mkHW(64), mkVer(4500), server.Capabilities{}, 4.4, 8080, 10)
	if v, _ := argvFlag(args, "--host"); v != "0.0.0.0" {
		t.Errorf("--host = %q, want 0.0.0.0", v)
	}
}

func TestFlagsFor_HostOverride(t *testing.T) {
	r := Recipes["chat"]
	r.Host = "127.0.0.1"
	args := FlagsFor(r, mkModel(32768), models.Q4_K_M, "/m.gguf", mkHW(64), mkVer(4500), server.Capabilities{}, 4.4, 8080, 10)
	if v, _ := argvFlag(args, "--host"); v != "127.0.0.1" {
		t.Errorf("--host = %q, want 127.0.0.1", v)
	}
}

// A semver llama.cpp release is modern whatever its build counter says.
// Pre-fix, a counter between 100 and 2699 would have dropped --flash-attn.
func TestFlagsFor_FlashAttnOnSemverRelease(t *testing.T) {
	for _, ver := range []server.Version{
		{Semver: "1.0.0-dev", Build: 1},
		{Semver: "1.2.3", Build: 500},
		{Semver: "1.2.3"},
	} {
		args := FlagsFor(Recipes["chat"], mkModel(32768), models.Q4_K_M, "/m.gguf", mkHW(64), ver, server.Capabilities{FlashAttnTristate: true}, 4.4, 8080, 10)
		if v, _ := argvFlag(args, "--flash-attn"); v != "on" {
			t.Errorf("%+v: --flash-attn = %q, want on", ver, v)
		}
	}
}
