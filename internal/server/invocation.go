package server

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// UnifiedExecutable is the base name of llama.cpp's multi-command binary.
// Builds that ship it still ship the standalone llama-server too.
const UnifiedExecutable = "llama"

// UnifiedServeCommand is the subcommand that makes UnifiedExecutable run
// a standalone HTTP server in its own process, like llama-server.
//
// It is NOT `serve`: given a model, `llama serve` hands it to a shared
// background router (`llama service run --detached`), starting one if
// needed, and only follows its logs. The router outlives the launchd job,
// keeps the port after `llamactl stop`, and needs a "model" field in every
// request, which breaks llamactl's one-process-per-service model. The
// router itself starts its children with `serve-child`, which always runs
// the server directly. It is an upstream internal subcommand, so a legacy
// llama-server stays preferred whenever one is installed.
const UnifiedServeCommand = "serve-child"

// routerServeCommand is the unified subcommand llamactl must never run.
const routerServeCommand = "serve"

// Invocation is how to start llama.cpp's HTTP server: an executable plus
// the arguments that go before any server flag. Legacy llama-server has
// no prefix; the unified llama executable needs ["serve-child"].
//
// The parts are kept separate and passed to exec / launchd as distinct
// argv elements, never joined into a shell string, so paths with spaces
// survive intact.
type Invocation struct {
	Path   string
	Prefix []string
}

// InvocationFor returns the invocation for an executable chosen by path:
// the unified llama binary gets the serve-child prefix, anything else
// (normally llama-server) runs as-is.
func InvocationFor(path string) Invocation {
	if filepath.Base(path) == UnifiedExecutable {
		return Invocation{Path: path, Prefix: []string{UnifiedServeCommand}}
	}
	return Invocation{Path: path}
}

// Unified reports whether this is the `llama serve-child` shape.
func (i Invocation) Unified() bool { return len(i.Prefix) > 0 }

// Args returns the argv to pass after the executable: the prefix
// followed by flags. The result never shares storage with Prefix.
func (i Invocation) Args(flags ...string) []string {
	out := make([]string, 0, len(i.Prefix)+len(flags))
	out = append(out, i.Prefix...)
	return append(out, flags...)
}

// Key identifies the invocation for caches. Distinct executables or
// prefixes never share a key, whatever characters the path contains.
func (i Invocation) Key() string {
	return strings.Join(append([]string{i.Path}, i.Prefix...), "\x00")
}

// Name is the short human name of the server command: "llama-server" or
// "llama serve-child".
func (i Invocation) Name() string {
	if i.Unified() {
		return strings.Join(append([]string{filepath.Base(i.Path)}, i.Prefix...), " ")
	}
	return "llama-server"
}

// String is for display only (messages, doctor); it is not shell-quoted
// and must never be executed.
func (i Invocation) String() string {
	return strings.Join(append([]string{i.Path}, i.Prefix...), " ")
}

// Validate reports whether llamactl may launch inv: llama-server with no
// prefix, or the unified llama with exactly the serve-child prefix. In
// particular it refuses `llama serve`, which would hand the model to the
// shared background router (see UnifiedServeCommand).
func (i Invocation) Validate() error {
	if i.Path == "" {
		return fmt.Errorf("no server executable")
	}
	if slices.Contains(i.Prefix, routerServeCommand) {
		return fmt.Errorf("%s would hand the model to llama.cpp's shared background router; llamactl runs `%s %s` instead",
			i, UnifiedExecutable, UnifiedServeCommand)
	}
	if filepath.Base(i.Path) == UnifiedExecutable {
		if !slices.Equal(i.Prefix, []string{UnifiedServeCommand}) {
			return fmt.Errorf("%s is not a server command; the unified llama runs as `%s %s`",
				i, UnifiedExecutable, UnifiedServeCommand)
		}
		return nil
	}
	if len(i.Prefix) > 0 {
		return fmt.Errorf("%s: unexpected arguments before the server flags", i)
	}
	return nil
}

// SplitProgramArguments splits a stored command line (a LaunchAgent's
// ProgramArguments) into the server invocation and the server flags that
// follow it. A unified executable counts as `llama serve-child` only
// when that subcommand is actually there.
func SplitProgramArguments(argv []string) (Invocation, []string) {
	if len(argv) == 0 {
		return Invocation{}, nil
	}
	inv := Invocation{Path: argv[0]}
	rest := argv[1:]
	if filepath.Base(argv[0]) == UnifiedExecutable && len(rest) > 0 && rest[0] == UnifiedServeCommand {
		inv.Prefix = []string{UnifiedServeCommand}
		rest = rest[1:]
	}
	if len(rest) == 0 {
		return inv, nil
	}
	return inv, rest
}
