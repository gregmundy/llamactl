package server

import (
	"bytes"
	"context"
	"fmt"
	"sync"
)

// Prober caches `--version` and `--help` output of the server command,
// keyed by Invocation.Key (executable plus prefix), so `llama-server
// --version` and `llama serve-child --version` never answer for each other.
// Used by doctor, recipe-flag gating, and capability-aware argv emission.
type Prober struct {
	Runner CommandRunner

	mu        sync.Mutex
	versions  map[string]Version
	capsCache map[string]Capabilities
}

// Probe runs `<path> [prefix...] --version` (only on first call per
// invocation) and returns the parsed Version.
func (p *Prober) Probe(ctx context.Context, inv Invocation) (Version, error) {
	key := inv.Key()
	p.mu.Lock()
	if v, ok := p.versions[key]; ok {
		p.mu.Unlock()
		return v, nil
	}
	p.mu.Unlock()

	v, err := runVersion(ctx, p.Runner, inv)
	if err != nil {
		return Version{}, err
	}
	p.mu.Lock()
	if p.versions == nil {
		p.versions = make(map[string]Version)
	}
	p.versions[key] = v
	p.mu.Unlock()
	return v, nil
}

// runVersion runs the invocation's --version and parses it. Real builds
// print the version on stderr, so both streams are captured.
func runVersion(ctx context.Context, r CommandRunner, inv Invocation) (Version, error) {
	var combined bytes.Buffer
	if err := r.Run(ctx, inv.Path, inv.Args("--version"), "", &combined, &combined); err != nil {
		return Version{}, fmt.Errorf("run %s --version: %w", inv, err)
	}
	return ParseVersion(combined.String())
}

// Capabilities runs `<path> [prefix...] --help` (only on first call per
// invocation) and returns capability flags parsed from the help text.
// Returns the zero Capabilities (and a wrapped error) if the subprocess
// fails — callers should treat that as "assume legacy syntax."
func (p *Prober) Capabilities(ctx context.Context, inv Invocation) (Capabilities, error) {
	key := inv.Key()
	p.mu.Lock()
	if c, ok := p.capsCache[key]; ok {
		p.mu.Unlock()
		return c, nil
	}
	p.mu.Unlock()

	var combined bytes.Buffer
	if err := p.Runner.Run(ctx, inv.Path, inv.Args("--help"), "", &combined, &combined); err != nil {
		return Capabilities{}, fmt.Errorf("run %s --help: %w", inv, err)
	}
	c := parseHelpForCaps(combined.String())
	p.mu.Lock()
	if p.capsCache == nil {
		p.capsCache = make(map[string]Capabilities)
	}
	p.capsCache[key] = c
	p.mu.Unlock()
	return c, nil
}
