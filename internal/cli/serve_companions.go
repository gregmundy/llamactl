package cli

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/gregmundy/llamactl/internal/gguf"
	"github.com/gregmundy/llamactl/internal/server"
)

// Passthrough flags that make llama-server load more weights next to the
// model. --ple is an alias for --shard (llama.cpp b13718): extra GGUF
// files, comma separated, repeatable, typically a per-layer embedding
// table. --mmproj loads a multimodal projector.
var (
	shardSpellings     = []string{"--ple", "--shard"}
	mmprojSpellings    = []string{"--mmproj", "-mm"}
	mmprojURLSpellings = []string{"--mmproj-url", "-mmu"}
)

// companionBytes sizes the extra GGUFs a passthrough command line loads
// next to the model, so the memory gate sees them. Each file must exist,
// be a regular file and parse as GGUF; a --ple/--shard file that names an
// architecture must match the model's. A file is counted once, at its
// size on disk. That over-counts a PLE table that replaces one already
// inside the model, which errs on the safe side.
//
// Files that can't be sized are refused rather than counted as zero, as
// are --ple/--shard on a llama-server whose --help doesn't list them.
// argv is never changed here: a passthrough flag reaches llama-server
// as typed or the serve is refused.
func companionBytes(extra []string, modelPath, serverPath string, caps server.Capabilities, detach bool) (int64, error) {
	for _, tok := range extra {
		for _, s := range mmprojURLSpellings {
			if flagName(tok) == s {
				return 0, fmt.Errorf("%w: %s downloads the projector when llama-server starts, so the memory gate can't size it; download the file and pass --mmproj <path>",
					ErrUserError, s)
			}
		}
	}
	shards, err := passthroughFiles(extra, true, shardSpellings...)
	if err != nil {
		return 0, err
	}
	projectors, err := passthroughFiles(extra, false, mmprojSpellings...)
	if err != nil {
		return 0, err
	}
	if len(shards) > 0 && !caps.Shard {
		return 0, fmt.Errorf("%w: llama-server at %s doesn't list --ple/--shard in its --help, so it can't load extra GGUF files; install a newer build (`llamavm install latest`) or drop the flag",
			ErrUserError, serverPath)
	}

	var modelArch string
	if len(shards) > 0 {
		if h, err := gguf.ReadHeader(modelPath); err == nil {
			modelArch = h.Architecture
		}
	}
	seen := map[string]bool{}
	var total int64
	add := func(f passthroughFile, checkArch bool) error {
		if detach && !filepath.IsAbs(f.path) {
			return fmt.Errorf("%w: %s %s: use an absolute path; a detached service starts in your home directory",
				ErrUserError, f.flag, f.path)
		}
		key := filepath.Clean(f.path)
		if seen[key] {
			return nil
		}
		seen[key] = true
		fi, err := os.Stat(f.path)
		if err != nil {
			return fmt.Errorf("%w: %s %s: %v", ErrUserError, f.flag, f.path, err)
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("%w: %s %s is not a regular file", ErrUserError, f.flag, f.path)
		}
		h, err := gguf.ReadHeader(f.path)
		if err != nil {
			return fmt.Errorf("%w: %s %s is not a readable GGUF file: %v", ErrUserError, f.flag, f.path, err)
		}
		if checkArch && modelArch != "" && h.Architecture != "" && h.Architecture != modelArch {
			return fmt.Errorf("%w: %s %s is for architecture %q but the model is %q",
				ErrUserError, f.flag, f.path, h.Architecture, modelArch)
		}
		if fi.Size() > math.MaxInt64-total {
			return fmt.Errorf("%w: companion weight sizes overflow", ErrUserError)
		}
		total += fi.Size()
		return nil
	}
	for _, f := range shards {
		if err := add(f, true); err != nil {
			return 0, err
		}
	}
	for _, f := range projectors {
		if err := add(f, false); err != nil {
			return 0, err
		}
	}
	return total, nil
}

type passthroughFile struct {
	flag string // spelling as typed, for messages
	path string
}

// passthroughFiles returns every file named by the given flags, in
// "--flag a", "--flag=a" and repeated forms; with csv, a value is a
// comma-separated list (--shard), otherwise one path (--mmproj). A flag
// with no value or an empty list entry is an error: llama-server would
// reject or misread it, and the memory gate can't size it.
func passthroughFiles(extra []string, csv bool, spellings ...string) ([]passthroughFile, error) {
	want := map[string]bool{}
	for _, s := range spellings {
		want[s] = true
	}
	var out []passthroughFile
	for i, tok := range extra {
		name := flagName(tok)
		if !want[name] {
			continue
		}
		value, ok := "", false
		if _, v, eq := strings.Cut(tok, "="); eq {
			value, ok = v, true
		} else if i+1 < len(extra) && flagName(extra[i+1]) == "" {
			value, ok = extra[i+1], true
		}
		if !ok {
			return nil, fmt.Errorf("%w: %s needs a file path", ErrUserError, name)
		}
		paths := []string{value}
		if csv {
			paths = strings.Split(value, ",")
		}
		for _, p := range paths {
			if p == "" {
				return nil, fmt.Errorf("%w: %s %q has an empty file entry", ErrUserError, name, value)
			}
			out = append(out, passthroughFile{flag: name, path: p})
		}
	}
	return out, nil
}
