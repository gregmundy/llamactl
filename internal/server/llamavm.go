package server

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// LlamavmPin is the concrete llama.cpp build behind a llamavm shim.
type LlamavmPin struct {
	Tag    string // e.g. "v1.0.0"
	Binary string // ~/.llamavm/versions/<Tag>/bin/<tool>
}

// ErrLlamavmNoVersion means the shim has no usable version to run:
// nothing is active, or the active tag isn't installed.
var ErrLlamavmNoVersion = errors.New("llamavm has no usable active version")

// PinLlamavmShim resolves a llamavm shim to the binary it would exec for
// a process whose working directory is home — which is how llamactl's
// detached services run.
//
// A shim picks its version every time it starts: ~/.llama-version if
// present, else ~/.llamavm/current. That is right for an interactive
// shell and wrong for a launchd service, where it means `llamavm use`
// changes the service's llama.cpp build at the next restart, and a
// `current` that points at an uninstalled tag turns KeepAlive into a
// crash loop. Callers write the returned Binary into the plist instead.
//
// Returns isShim=false (and no error) when path is not
// <home>/.llamavm/shims/<tool>.
func PinLlamavmShim(path, home string) (pin LlamavmPin, isShim bool, err error) {
	root := filepath.Join(home, ".llamavm")
	if home == "" || filepath.Dir(path) != filepath.Join(root, "shims") {
		return LlamavmPin{}, false, nil
	}
	tool := filepath.Base(path)

	tag, source := readTag(filepath.Join(home, ".llama-version")), "~/.llama-version"
	if tag == "" {
		tag, source = readTag(filepath.Join(root, "current")), "~/.llamavm/current"
	}
	if tag == "" {
		return LlamavmPin{}, true, fmt.Errorf("%w: no version is active", ErrLlamavmNoVersion)
	}
	bin := filepath.Join(root, "versions", tag, "bin", tool)
	if !exists(bin) {
		return LlamavmPin{}, true, fmt.Errorf("%w: %s names %s, which is not installed (%s is missing)",
			ErrLlamavmNoVersion, source, tag, bin)
	}
	return LlamavmPin{Tag: tag, Binary: bin}, true, nil
}

// readTag returns the trimmed contents of a llamavm tag file, or "" when
// it is missing, unreadable, or blank (llamavm treats all three as unset).
func readTag(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
