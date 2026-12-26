package server

import "strings"

// Capabilities is the per-binary feature surface detected from
// `llama-server --help`. Each field gates a recipe-emission decision.
type Capabilities struct {
	// FlashAttnTristate is true when --help shows the modern tristate
	// signature `--flash-attn [on|off|auto]`. Pre-tristate llama.cpp
	// builds accept a bare `--flash-attn` flag and would error with
	// "expected value" if we passed `--flash-attn on`.
	FlashAttnTristate bool
	// LoadMode is true when --help lists `--load-mode MODE`. llama.cpp
	// v1.x folded --mlock and --no-mmap into it and rejects the old
	// flags with "invalid argument".
	LoadMode bool
	// Shard is true when --help lists `--ple, --shard FNAME,...`, which
	// loads extra GGUF files (a per-layer embedding table, more shards)
	// next to the model.
	Shard bool
	// DraftCtx is true when --help lists `--ctx-size-draft`. llama.cpp
	// removed it in b9109 (May 2026, "parallel drafting support"): newer
	// builds give the draft model the main context size and reject the
	// flag with "invalid argument".
	DraftCtx bool
	// APIKeyFile is true when --help lists `--api-key-file FNAME` (llama.cpp
	// since January 2024). llamactl then passes the key in a file so it
	// doesn't appear in `ps` output or the plist.
	APIKeyFile bool
	// LazyMode is true when --help lists `--lazy-mode MODE` (llama.cpp
	// v1.x): tensors marked for it, such as Gemma 4 per-layer embedding
	// tables, can be read from the mapped file on demand.
	LazyMode bool
	// CacheRAM is true when --help lists `--cache-ram N` (llama.cpp since
	// October 2025): the server keeps earlier conversations' KV state in
	// host memory, up to 8 GiB unless capped.
	CacheRAM bool
}

// parseHelpForCaps extracts capability flags from the combined
// stdout+stderr of `llama-server --help`. Best-effort: any field whose
// signal isn't found stays at its zero value.
func parseHelpForCaps(help string) Capabilities {
	var c Capabilities
	// Look for the tristate signature anywhere in the help text.
	// Pre-tristate help shows just "--flash-attn" followed by description.
	// Modern help shows "--flash-attn [on|off|auto]".
	for _, line := range strings.Split(help, "\n") {
		if !strings.Contains(line, "--flash-attn") {
			continue
		}
		if strings.Contains(line, "[on|off|auto]") || strings.Contains(line, "[on") {
			c.FlashAttnTristate = true
			break
		}
	}
	for _, line := range strings.Split(help, "\n") {
		if hasHelpFlag(line, "--load-mode") {
			c.LoadMode = true
		}
		if hasHelpFlag(line, "--shard") {
			c.Shard = true
		}
		if hasHelpFlag(line, "--ctx-size-draft") {
			c.DraftCtx = true
		}
		if hasHelpFlag(line, "--api-key-file") {
			c.APIKeyFile = true
		}
		if hasHelpFlag(line, "--lazy-mode") {
			c.LazyMode = true
		}
		if hasHelpFlag(line, "--cache-ram") {
			c.CacheRAM = true
		}
	}
	return c
}

// hasHelpFlag reports whether a --help line defines flag, as opposed to
// mentioning it in another flag's description. Definition lines start at
// column 0 with the flag spellings, comma-separated.
func hasHelpFlag(line, flag string) bool {
	if line == "" || line[0] != '-' {
		return false
	}
	for _, f := range strings.Fields(line) {
		if strings.TrimSuffix(f, ",") == flag {
			return true
		}
	}
	return false
}
