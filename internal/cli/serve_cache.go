package cli

import (
	"fmt"
	"io"
	"strconv"

	"github.com/gregmundy/llamactl/internal/server"
)

const (
	// llamaCacheRAMDefaultMiB is llama-server's --cache-ram default.
	llamaCacheRAMDefaultMiB = 8192
	// cacheRAMStepMiB rounds the cap llamactl picks; below one step the
	// cache is turned off.
	cacheRAMStepMiB = 256
)

// promptCachePlan is how serve handles llama-server's host-memory prompt
// cache (--cache-ram): the saved KV state of earlier conversations, which
// grows as clients talk to the server and is held outside the KV cache.
// Left at llama.cpp's 8 GiB default it can take half of a 16 GiB Mac.
type promptCachePlan struct {
	args  []string // flags to add; nil when the user set --cache-ram or the build lacks it
	bytes int64    // memory to count in the gate
	note  string   // what llamactl decided, for stderr
}

// planPromptCache caps the prompt cache at the room left in the memory
// budget (room, from safety.PromptCacheRoom), rounded down to 256 MiB and
// at most llama.cpp's default. A --cache-ram passed after `--` wins and is
// counted as given; -1 (no limit) can't be counted.
func planPromptCache(extra []string, caps server.Capabilities, room int64) promptCachePlan {
	if v, ok := passthroughValue(extra, "--cache-ram", "-cram"); ok {
		mib, err := strconv.ParseInt(v, 10, 64)
		switch {
		case err != nil:
			return promptCachePlan{} // llama-server reports the bad value
		case mib < 0:
			return promptCachePlan{note: fmt.Sprintf("--cache-ram %s lets the prompt cache grow without limit; it isn't counted in the memory estimate", v)}
		default:
			return promptCachePlan{bytes: mib << 20}
		}
	}
	if !caps.CacheRAM {
		return promptCachePlan{}
	}
	mib := min(room>>20/cacheRAMStepMiB*cacheRAMStepMiB, llamaCacheRAMDefaultMiB)
	p := promptCachePlan{args: []string{"--cache-ram", strconv.FormatInt(mib, 10)}, bytes: mib << 20}
	switch {
	case mib == 0:
		p.note = "prompt cache off (--cache-ram 0): no room left in the memory budget, so earlier conversations are reprocessed when clients switch between them"
	case mib < llamaCacheRAMDefaultMiB:
		p.note = fmt.Sprintf("prompt cache capped at %s (--cache-ram %d) to stay within the memory budget; llama.cpp's default is 8 GiB", humanMiB(mib), mib)
	}
	return p
}

func (p promptCachePlan) report(w io.Writer) {
	if p.note != "" {
		fmt.Fprintf(w, "llamactl: %s\n", p.note)
	}
}

func humanMiB(mib int64) string {
	return strconv.FormatFloat(float64(mib)/1024, 'f', -1, 64) + " GiB"
}
