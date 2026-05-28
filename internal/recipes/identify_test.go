package recipes

import (
	"fmt"
	"testing"
)

func TestIdentifyFromArgv_AllRecipes(t *testing.T) {
	for name, r := range Recipes {
		argv := []string{
			"--ctx-size", fmt.Sprintf("%d", r.CtxSize),
			"--cache-type-k", r.CacheTypeK,
			"--cache-type-v", r.CacheTypeV,
		}
		if r.Reasoning != "" {
			argv = append(argv, "--reasoning", r.Reasoning)
		}
		got := IdentifyFromArgv(argv)
		if got != name {
			t.Errorf("recipe %q: IdentifyFromArgv = %q", name, got)
		}
	}
}

func TestIdentifyFromArgv_ClampedCtxSizeStillMatches(t *testing.T) {
	// long-context (32K) and xl-context (64K) both ship q8_0/q8_0, so
	// pass-2 finds two cache+reasoning matches when ctx is clamped.
	// The fallback picks the recipe whose CtxSize is the smallest one
	// still >= observed: for observed=4096 that's long-context (32768).
	argv := []string{
		"--ctx-size", "4096",
		"--cache-type-k", "q8_0",
		"--cache-type-v", "q8_0",
	}
	if got := IdentifyFromArgv(argv); got != "long-context" {
		t.Errorf("got %q, want long-context", got)
	}
}

// TestIdentifyFromArgv_ClampedXLContextMatches covers the case where a
// model with MaxCtx between long-context's 32K and xl-context's 64K is
// served with the xl-context recipe and gets clamped down. The smallest
// CtxSize >= observed is xl-context (65536), so the fallback should
// pick it over long-context.
func TestIdentifyFromArgv_ClampedXLContextMatches(t *testing.T) {
	argv := []string{
		"--ctx-size", "40000",
		"--cache-type-k", "q8_0",
		"--cache-type-v", "q8_0",
	}
	if got := IdentifyFromArgv(argv); got != "xl-context" {
		t.Errorf("got %q, want xl-context", got)
	}
}

func TestIdentifyFromArgv_NoMatchReturnsEmpty(t *testing.T) {
	argv := []string{
		"--ctx-size", "16384",
		"--cache-type-k", "iq4_nl",
		"--cache-type-v", "iq4_nl",
	}
	if got := IdentifyFromArgv(argv); got != "" {
		t.Errorf("got %q, want empty (no recipe matches)", got)
	}
}

func TestIdentifyFromArgv_DistinguishesAgentAndThinking(t *testing.T) {
	// agent and thinking share ctx/cache; --reasoning is the only
	// distinguishing flag.
	agentArgv := []string{
		"--ctx-size", "8192", "--cache-type-k", "f16", "--cache-type-v", "f16",
		"--reasoning", "off",
	}
	thinkingArgv := []string{
		"--ctx-size", "8192", "--cache-type-k", "f16", "--cache-type-v", "f16",
		"--reasoning", "on",
	}
	if got := IdentifyFromArgv(agentArgv); got != "agent" {
		t.Errorf("agent argv → %q", got)
	}
	if got := IdentifyFromArgv(thinkingArgv); got != "thinking" {
		t.Errorf("thinking argv → %q", got)
	}
}
