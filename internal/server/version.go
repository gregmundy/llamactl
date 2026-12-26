// Package server resolves and probes llama.cpp's HTTP server command:
// legacy `llama-server`, or `llama serve-child` from the unified
// executable. The resolver follows PRD §4 discovery order; the probe runs
// `--version` once per invocation and caches the parsed output. Both are
// constructed in main.go and passed to cli via narrow interfaces.
package server

import (
	"fmt"
	"regexp"
	"strconv"
)

// Version is the parsed output of `llama-server --version`.
type Version struct {
	Build int    // monotonically increasing release counter
	SHA   string // upstream git short SHA
	Raw   string // first line of output, verbatim — useful for printing

	// Semver is set for llama.cpp's semver releases ("1.0.0-dev"), which
	// replaced build-number tags (b9222). Empty for the older scheme.
	// Build still carries the "(build N, …)" counter when one is printed,
	// but it restarts per build tree and says nothing about how new the
	// release is; use AtLeast rather than comparing Build directly.
	Semver string
}

func (v Version) String() string {
	if v.Semver != "" {
		return fmt.Sprintf("v%s (%s)", v.Semver, v.SHA)
	}
	if v.Build == 0 && v.SHA == "" {
		return v.Raw
	}
	return fmt.Sprintf("b%d (%s)", v.Build, v.SHA)
}

// AtLeast reports whether this llama.cpp is at least build minBuild in
// the old build-number scheme. Every semver release postdates every
// build-number release, so a semver version clears any floor. Used to
// gate flags like --flash-attn and the minimum supported build.
func (v Version) AtLeast(minBuild int) bool {
	if v.Semver != "" {
		return true
	}
	return v.Build >= minBuild
}

// versionLineRe matches the build-number scheme: "version: 4567
// (a1b2c3d4)", with an optional "b" prefix.
var versionLineRe = regexp.MustCompile(`version:\s+b?(\d+)\s+\(([^)]+)\)`)

// semverLineRe matches the semver scheme llama.cpp moved to at v1.0.0:
// "version: 1.0.0-dev (build 1, commit b1b770d)". The "build N," and
// "commit" parts are optional so a reworded parenthetical still parses.
var semverLineRe = regexp.MustCompile(`version:\s+v?(\d+\.\d+\.\d+[^\s(]*)\s+\((?:build\s+(\d+)\s*,\s*)?(?:commit\s+)?([0-9A-Za-z]+)\)`)

// ParseVersion extracts the version and SHA from `llama-server --version`
// output, in either scheme. Only the first matching line is used.
func ParseVersion(s string) (Version, error) {
	if m := semverLineRe.FindStringSubmatch(s); m != nil {
		v := Version{Semver: m[1], SHA: m[3], Raw: s}
		if m[2] != "" {
			build, err := strconv.Atoi(m[2])
			if err != nil {
				return Version{}, fmt.Errorf("parse build %q: %w", m[2], err)
			}
			v.Build = build
		}
		return v, nil
	}
	m := versionLineRe.FindStringSubmatch(s)
	if len(m) != 3 {
		return Version{}, fmt.Errorf("unrecognized llama-server --version output: %q", s)
	}
	build, err := strconv.Atoi(m[1])
	if err != nil {
		return Version{}, fmt.Errorf("parse build %q: %w", m[1], err)
	}
	return Version{Build: build, SHA: m[2], Raw: s}, nil
}
