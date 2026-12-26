package cli

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/gregmundy/llamactl/internal/gguf"
	"github.com/gregmundy/llamactl/internal/server"
)

// lazyAutoMinBytes is the size above which llama.cpp's --lazy-mode auto
// (its default) reads a tensor on demand; smaller ones stay resident.
const lazyAutoMinBytes = int64(4) << 30

// lazyPlan is what llama-server will read on demand instead of keeping
// resident, and the flag llamactl adds to make it so.
type lazyPlan struct {
	args       []string // added to argv; empty when the user set --lazy-mode
	mode       string   // the --lazy-mode llama-server runs with
	model      int64    // bytes of the model GGUF left out of the estimate
	companions int64    // bytes of --ple/--shard files left out
	tensors    []string // names, for the message
	unlocked   bool     // the recipe's mmap+mlock was changed to mmap
}

func (p lazyPlan) total() int64 { return p.model + p.companions }

// planLazy works out which tensors llama-server reads on demand. Gemma 4
// and other PLE models carry a per-layer embedding table of 2–3 GiB that
// llama.cpp's default (auto) keeps resident because it is under 4 GiB.
// When the server lists --lazy-mode and the user didn't set it, llamactl
// passes --lazy-mode on: the table is read from the mapped file as rows
// are needed, and mlock skips it. A --lazy-mode passed after `--` wins,
// and the estimate follows it. Files whose tensors can't be measured are
// counted in full.
//
// mlock defeats it: llama.cpp (b13718) locks one range from the start of
// each file to the end of every locked tensor, so a lazy table with other
// weights after it (Gemma 4's) is pinned anyway. On an M5 with Gemma 4 E2B
// Q8_0, mmap+mlock kept 4.9 GiB resident with or without --lazy-mode on,
// and mmap with it kept 2.6 GiB. So a --load-mode with mlock passed after
// `--` means nothing is left out, and serve replaces the recipe's
// mmap+mlock with mmap (unlockRecipe). On Apple Silicon, Metal wires the
// GPU-mapped weights either way.
func planLazy(extra []string, caps server.Capabilities, modelPath string) lazyPlan {
	var p lazyPlan
	if lm, ok := passthroughValue(extra, "--load-mode", "-lm"); ok && strings.Contains(lm, "mlock") {
		return p
	}
	for _, tok := range extra {
		if flagName(tok) == "--mlock" {
			return p
		}
	}
	userMode, userSet := passthroughValue(extra, "--lazy-mode", "-lzm")
	switch {
	case userSet:
		p.mode = userMode
	case caps.LazyMode:
		p.mode = "on"
	default:
		return p // the server reads nothing lazily
	}
	lazy := func(b int64) bool {
		return p.mode == "on" || (p.mode == "auto" && b > lazyAutoMinBytes)
	}
	measure := func(path string) (int64, []string) {
		tensors, err := gguf.LazyTensors(path)
		if err != nil {
			return 0, nil
		}
		var sum int64
		var names []string
		for _, t := range tensors {
			if lazy(t.Bytes) {
				sum += t.Bytes
				names = append(names, t.Name)
			}
		}
		return sum, names
	}
	var names []string
	p.model, names = measure(modelPath)
	p.tensors = append(p.tensors, names...)
	shards, _ := passthroughFiles(extra, true, shardSpellings...) // companionBytes already refused bad ones
	seen := map[string]bool{filepath.Clean(modelPath): true}
	for _, f := range shards {
		key := filepath.Clean(f.path)
		if seen[key] {
			continue
		}
		seen[key] = true
		b, names := measure(f.path)
		p.companions += b
		for _, n := range names {
			p.tensors = append(p.tensors, filepath.Base(f.path)+":"+n)
		}
	}
	if !userSet && p.total() > 0 {
		p.args = []string{"--lazy-mode", "on"}
	}
	return p
}

// unlockRecipe replaces the recipe's --load-mode mmap+mlock with mmap when
// a table is read on demand, so mlock doesn't pin it (see planLazy). A
// --load-mode passed after `--` is left alone: planLazy already counts
// the table when it asks for mlock.
func (p *lazyPlan) unlockRecipe(argv, extra []string) {
	if p.total() == 0 {
		return
	}
	if _, ok := passthroughValue(extra, "--load-mode", "-lm"); ok {
		return
	}
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == "--load-mode" && argv[i+1] == "mmap+mlock" {
			argv[i+1] = "mmap"
			p.unlocked = true
		}
	}
}

// report says what is left out of the memory estimate, if anything.
func (p lazyPlan) report(w io.Writer, id string) {
	if p.total() == 0 {
		return
	}
	how := "--lazy-mode " + p.mode
	if p.unlocked {
		how += "; --load-mode mmap instead of mmap+mlock, which would pin it"
	}
	fmt.Fprintf(w, "llamactl: %s: %s (%.1f GiB) read on demand (%s), not counted as resident memory\n",
		id, strings.Join(p.tensors, ", "), float64(p.total())/(1<<30), how)
}
