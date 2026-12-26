// Package server resolves and probes llama.cpp's HTTP server command:
// legacy `llama-server`, or `llama serve-child` from the unified
// executable. The resolver follows PRD §4 discovery order; the probe runs
// `--version` once per invocation and caches the parsed output. Both are
// constructed in main.go and passed to cli via narrow interfaces.
package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// Source identifies which discovery step produced the resolved path. Useful
// for `doctor` to tell the user where the binary came from.
type Source int

const (
	SourceUnknown Source = iota
	SourceEnv
	SourceConfig
	SourcePATH
	SourceLlamavmShim
	SourceBrew
)

func (s Source) String() string {
	switch s {
	case SourceEnv:
		return "LLAMACTL_LLAMA_SERVER_PATH"
	case SourceConfig:
		return "config.yaml (llama_server_path)"
	case SourcePATH:
		return "$PATH"
	case SourceLlamavmShim:
		return "~/.llamavm/shims"
	case SourceBrew:
		return "brew --prefix llama.cpp"
	}
	return "unknown"
}

// Resolution is the outcome of a successful Resolve. Path is the
// executable; Prefix is what goes before server flags (nil for
// llama-server, ["serve-child"] for the unified llama executable).
type Resolution struct {
	Path   string
	Prefix []string
	Source Source
}

// Invocation returns the resolved server command.
func (r Resolution) Invocation() Invocation {
	return Invocation{Path: r.Path, Prefix: r.Prefix}
}

// ErrNotFound is returned by Resolve when none of the discovery steps locate
// a llama-server binary or a unified llama executable that can serve.
var ErrNotFound = errors.New("no llama-server (or llama with a working serve-child command) found")

// ErrUnifiedUnsupported is returned when the server path is explicitly
// configured as the unified llama executable but `llama serve-child
// --version` doesn't answer with a llama.cpp version. Resolve does not
// fall back to another server in that case.
var ErrUnifiedUnsupported = errors.New("configured llama executable can't run serve-child")

// CommandRunner is the runner.CommandRunner shape, redeclared here so this
// package has no dependency on internal/runner.
type CommandRunner interface {
	Run(ctx context.Context, name string, args []string, dir string, stdout, stderr io.Writer) error
}

// Resolver finds the server command using the PRD §4 priority order,
// falling back to a verified unified `llama serve-child` only when no
// llama-server is installed. All
// dependencies are injectable so tests don't touch the real filesystem
// outside their TempDir.
//
// Resolve memoizes successful resolutions; mu/cached are internal state.
// Use a pointer (*Resolver) at call sites that need the cache to be
// shared across calls (the production wiring does).
type Resolver struct {
	Getenv     func(string) string
	LookPath   func(string) (string, error)
	HomeDir    string // typically os.UserHomeDir() at startup
	ConfigPath string // typically config.Paths{}.ConfigFile()
	Runner     CommandRunner

	mu     sync.Mutex
	cached *Resolution
}

// Resolve walks the discovery order and returns the first match. A path
// counts as a match only if it points to an existing file (except for
// LookPath, which already guarantees the file exists and is executable).
//
// Successful resolutions are cached; failed resolutions (ErrNotFound) are
// not, so a transient install can be picked up on a later call. Mirrors
// the Prober memoization pattern — doctor's resolvable + version-floor
// checks each invoke Resolve and would otherwise pay 2x the discovery cost.
func (r *Resolver) Resolve(ctx context.Context) (Resolution, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cached != nil {
		return *r.cached, nil
	}
	res, err := r.resolveUncached(ctx)
	if err != nil {
		return Resolution{}, err
	}
	r.cached = &res
	return res, nil
}

// unifiedProbeTimeout bounds `llama serve-child --version` during discovery,
// in case an unrelated program named llama does something else with it.
const unifiedProbeTimeout = 10 * time.Second

func (r *Resolver) resolveUncached(ctx context.Context) (Resolution, error) {
	// Explicit paths are used as given: a path to the unified llama
	// executable runs as `llama serve-child` once that subcommand is
	// verified, anything else as llama-server.
	explicit := func(p string, src Source) (Resolution, error) {
		inv := InvocationFor(p)
		res := Resolution{Path: inv.Path, Prefix: inv.Prefix, Source: src}
		if inv.Unified() {
			if err := r.verifyUnified(ctx, inv); err != nil {
				return Resolution{}, fmt.Errorf("%w: %s points at %s, but `%s --version` failed (%v); use a llama.cpp build that has it, or point %s at llama-server",
					ErrUnifiedUnsupported, src, p, inv, err, src)
			}
		}
		return res, nil
	}

	// Step 1: LLAMACTL_LLAMA_SERVER_PATH env var.
	if p := r.Getenv("LLAMACTL_LLAMA_SERVER_PATH"); p != "" {
		if exists(p) {
			return explicit(p, SourceEnv)
		}
	}

	// Step 2: llama_server_path field in config.yaml
	if p := r.fromConfig(); p != "" && exists(p) {
		return explicit(p, SourceConfig)
	}

	// Steps 3-5 find a legacy llama-server, which stays the default
	// whenever one is installed.

	// Step 3: llama-server on $PATH — LookPath already verifies existence
	if p, err := r.LookPath("llama-server"); err == nil {
		return Resolution{Path: p, Source: SourcePATH}, nil
	}

	// Step 4: ~/.llamavm/shims/llama-server (llamavm-managed)
	shim := filepath.Join(r.HomeDir, ".llamavm", "shims", "llama-server")
	if exists(shim) {
		return Resolution{Path: shim, Source: SourceLlamavmShim}, nil
	}

	// Step 5: $(brew --prefix llama.cpp)/bin/llama-server
	brewPrefix, brewOK := r.brewPrefix(ctx)
	if p := filepath.Join(brewPrefix, "bin", "llama-server"); brewOK && exists(p) {
		return Resolution{Path: p, Source: SourceBrew}, nil
	}

	// Step 6: no llama-server anywhere. Try the unified llama executable
	// in the same places, and take one only if `llama serve-child
	// --version` answers with a llama.cpp version.
	var candidates []Resolution
	if p, err := r.LookPath(UnifiedExecutable); err == nil {
		candidates = append(candidates, Resolution{Path: p, Source: SourcePATH})
	}
	if p := filepath.Join(r.HomeDir, ".llamavm", "shims", UnifiedExecutable); exists(p) {
		candidates = append(candidates, Resolution{Path: p, Source: SourceLlamavmShim})
	}
	if p := filepath.Join(brewPrefix, "bin", UnifiedExecutable); brewOK && exists(p) {
		candidates = append(candidates, Resolution{Path: p, Source: SourceBrew})
	}
	for _, c := range candidates {
		c.Prefix = []string{UnifiedServeCommand}
		if r.verifyUnified(ctx, c.Invocation()) == nil {
			return c, nil
		}
	}

	return Resolution{}, ErrNotFound
}

// verifyUnified checks that inv answers `serve-child --version` with a
// parseable llama.cpp version.
func (r *Resolver) verifyUnified(ctx context.Context, inv Invocation) error {
	ctx, cancel := context.WithTimeout(ctx, unifiedProbeTimeout)
	defer cancel()
	_, err := runVersion(ctx, r.Runner, inv)
	return err
}

func (r *Resolver) fromConfig() string {
	b, err := os.ReadFile(r.ConfigPath)
	if err != nil {
		return ""
	}
	var doc struct {
		LlamaServerPath string `yaml:"llama_server_path"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return ""
	}
	return doc.LlamaServerPath
}

// brewPrefix returns `brew --prefix llama.cpp`, or ok=false when brew
// isn't installed or doesn't know the formula.
func (r *Resolver) brewPrefix(ctx context.Context) (string, bool) {
	var stdout bytes.Buffer
	if err := r.Runner.Run(ctx, "brew", []string{"--prefix", "llama.cpp"}, "", &stdout, io.Discard); err != nil {
		return "", false
	}
	prefix := strings.TrimSpace(stdout.String())
	if prefix == "" {
		return "", false
	}
	return prefix, true
}

func exists(p string) bool {
	if p == "" {
		return false
	}
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}
