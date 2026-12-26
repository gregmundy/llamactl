package server

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gregmundy/llamactl/internal/testutil"
)

func TestParseHelpForCaps_Tristate(t *testing.T) {
	// Recent llama-server help output (b1 d05fe1d, late 2026).
	help := `usage: llama-server [options]

-fa,   --flash-attn [on|off|auto]       set Flash Attention use ('on', 'off', or 'auto', default: 'auto')
                                        (env: LLAMA_ARG_FLASH_ATTN)
`
	caps := parseHelpForCaps(help)
	if !caps.FlashAttnTristate {
		t.Errorf("FlashAttnTristate = false, want true")
	}
}

func TestParseHelpForCaps_LegacyBoolean(t *testing.T) {
	// Pre-tristate llama-server help (Homebrew b4500 era).
	help := `usage: llama-server [options]

  -fa, --flash-attn                       enable Flash Attention (default: disabled)
`
	caps := parseHelpForCaps(help)
	if caps.FlashAttnTristate {
		t.Errorf("FlashAttnTristate = true, want false (legacy bare-flag syntax)")
	}
}

func TestParseHelpForCaps_FlashAttnAbsent(t *testing.T) {
	// Hypothetical build with no flash-attn flag at all.
	help := `usage: llama-server [options]

  -h, --help                              print usage
`
	caps := parseHelpForCaps(help)
	if caps.FlashAttnTristate {
		t.Errorf("FlashAttnTristate = true on help with no flash-attn line at all")
	}
}

func TestProberCapabilitiesParsesAndCaches(t *testing.T) {
	const path = "/x/llama-server"
	r := &testutil.FakeRunner{Outputs: map[string]string{
		path + " --help": "--flash-attn [on|off|auto] do thing\n",
	}}
	p := &Prober{Runner: r}

	caps, err := p.Capabilities(context.Background(), Invocation{Path: path})
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if !caps.FlashAttnTristate {
		t.Errorf("FlashAttnTristate = false, want true")
	}
	if len(r.Calls) != 1 {
		t.Errorf("calls = %d, want 1", len(r.Calls))
	}

	// Second call: should be cached, no extra runner invocation.
	_, _ = p.Capabilities(context.Background(), Invocation{Path: path})
	if len(r.Calls) != 1 {
		t.Errorf("after 2nd call, calls = %d, want 1 (cache miss)", len(r.Calls))
	}
}

func TestProberCapabilitiesRunnerError(t *testing.T) {
	const path = "/x/llama-server"
	r := &testutil.FakeRunner{Errs: map[string]error{
		path + " --help": errors.New("boom"),
	}}
	p := &Prober{Runner: r}
	_, err := p.Capabilities(context.Background(), Invocation{Path: path})
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("err = %v, want wraps 'boom'", err)
	}
}

// loadModeHelp is copied from `llama-server --help` of llama.cpp v1.0.0
// (b1b770d), which removed --mlock in favor of --load-mode.
const loadModeHelp = `--rpc SERVERS                           comma-separated list of RPC servers (host:port)
                                        (env: LLAMA_ARG_RPC)
-lm,   --load-mode MODE                 model loading mode (default: auto)
                                        - auto: mmap, unless a device does not support it
                                        - none: no special loading mode
                                        - mmap: memory-map model (if mmap disabled, slower load but may reduce
                                        pageouts if not using mlock)
                                        - mlock: force system to keep model in RAM rather than swapping or
                                        compressing
                                        - mmap+mlock: mmap + force system to keep model in RAM rather than
                                        swapping or compressing
                                        - dio: use DirectIO if available
                                        (env: LLAMA_ARG_LOAD_MODE)
`

func TestParseHelpForCaps_LoadMode(t *testing.T) {
	if caps := parseHelpForCaps(loadModeHelp); !caps.LoadMode {
		t.Errorf("LoadMode = false, want true for help that lists --load-mode")
	}
}

func TestParseHelpForCaps_LegacyMlock(t *testing.T) {
	help := `--mlock                                 force system to keep model in RAM rather than swapping or compressing
                                        (env: LLAMA_ARG_MLOCK)
--no-mmap                               do not memory-map model
`
	if caps := parseHelpForCaps(help); caps.LoadMode {
		t.Errorf("LoadMode = true, want false for help that only lists --mlock")
	}
}

// Pinned to llama.cpp b13718 `llama-server --help`. --ple is an alias for
// --shard; both load extra GGUF files (a per-layer embedding table, more
// shards) next to the model.
func TestParseHelpForCaps_Shard(t *testing.T) {
	help := `-m,    --model FNAME                    model path to load
                                        (env: LLAMA_ARG_MODEL)
--ple, --shard FNAME,...                extra GGUF shards for the model, comma separated; may be given more
                                        than once
                                        paths may live anywhere, including on different drives; --ple is an
                                        alias for --shard
                                        (env: LLAMA_ARG_SHARD)
-mu,   --model-url MODEL_URL            model download url (default: unused)
`
	if !parseHelpForCaps(help).Shard {
		t.Error("Shard = false on a build that lists --ple, --shard")
	}
	// Mentioned only inside another flag's description: not supported.
	older := `-m,    --model FNAME                    model path to load
                                        see also --shard in newer builds
`
	if parseHelpForCaps(older).Shard {
		t.Error("Shard = true on a build without a --shard definition line")
	}
}

func TestParseHelpForCaps_DraftCtx(t *testing.T) {
	// Help lines as printed by builds before and after b9109.
	older := "-cd,   --ctx-size-draft N               size of the prompt context for the draft model (default: 0, 0 = loaded\n" +
		"                                        from model)\n"
	if !parseHelpForCaps(older).DraftCtx {
		t.Error("DraftCtx = false on a build that lists -cd, --ctx-size-draft")
	}
	aliased := "--spec-draft-ctx-size, -cd, --ctx-size-draft N size of the prompt context for the draft model\n"
	if !parseHelpForCaps(aliased).DraftCtx {
		t.Error("DraftCtx = false on a build that lists --spec-draft-ctx-size, -cd, --ctx-size-draft")
	}
	current := "--spec-draft-n-ubatch N                 physical maximum batch size of the draft context\n" +
		"-md,   --model-draft FNAME              draft model for speculative decoding\n"
	if parseHelpForCaps(current).DraftCtx {
		t.Error("DraftCtx = true on a build without --ctx-size-draft")
	}
}

func TestParseHelpForCaps_APIKeyFile(t *testing.T) {
	help := "--api-key KEY                           API key to use for authentication, multiple keys can be provided as a\n" +
		"--api-key-file FNAME                    path to file containing API keys, one per line\n"
	if !parseHelpForCaps(help).APIKeyFile {
		t.Error("APIKeyFile = false on a build that lists --api-key-file")
	}
	if parseHelpForCaps("--api-key KEY                           API key\n").APIKeyFile {
		t.Error("APIKeyFile = true on a build without --api-key-file")
	}
}

func TestParseHelpForCaps_LazyMode(t *testing.T) {
	help := "-lzm,  --lazy-mode MODE                 on-demand reading of certain tensors, for example per-layer embeddings\n"
	if !parseHelpForCaps(help).LazyMode {
		t.Error("LazyMode = false on a build that lists -lzm, --lazy-mode")
	}
	if parseHelpForCaps("                                        (the --lazy-mode docs)\n").LazyMode {
		t.Error("LazyMode = true from a description line")
	}
}

func TestParseHelpForCaps_CacheRAM(t *testing.T) {
	help := "-cram, --cache-ram N                    set the maximum cache size in MiB (default: 8192, 0 for decision\n"
	if !parseHelpForCaps(help).CacheRAM {
		t.Error("CacheRAM = false on a build that lists -cram, --cache-ram")
	}
	if parseHelpForCaps("                                        (see --cache-ram)\n").CacheRAM {
		t.Error("CacheRAM = true from a description line")
	}
}
