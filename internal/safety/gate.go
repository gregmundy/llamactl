package safety

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/gregmundy/llamactl/internal/models"
)

// Decision is the result of CheckServe or CheckAdd.
//
// Semantics:
//
//   - Allow=true,  Reason="":  happy path. Caller proceeds silently.
//   - Allow=true,  Reason!="": Force overrode a refusal. Caller prints
//     Reason to stderr and proceeds.
//   - Allow=false, Reason!="": gate refused. Caller returns ErrUserError
//     wrapping Reason + "\n" + Suggestion.
type Decision struct {
	Allow      bool
	Reason     string // multi-line user-facing diagnostic
	Suggestion string // single-line "what to do" hint
}

// AddRequest is the input to CheckAdd.
type AddRequest struct {
	Filename      string // for error message
	DestDir       string // dir whose FreeBytes we measure
	FileSize      int64
	HeadroomBytes int64 // typically 1 GiB
	Force         bool
}

// CheckAdd runs the storage gate. Refuses when FileSize + HeadroomBytes
// exceeds free disk space on the filesystem containing DestDir.
//
// On probe error, the gate fails closed (refuses) unless Force is set.
func CheckAdd(p DiskProbe, req AddRequest) Decision {
	free, err := p.FreeBytes(req.DestDir)
	if err != nil {
		reason := fmt.Sprintf("could not check disk space for %s: %v", req.DestDir, err)
		return decide(req.Force, reason, "free disk space or pass --force.")
	}
	margin := free - req.FileSize - req.HeadroomBytes
	if margin >= 0 {
		return Decision{Allow: true}
	}
	reason := formatAddReason(req.Filename, req.DestDir, req.FileSize, free, req.HeadroomBytes)
	return decide(req.Force, reason, "free up space or pass --force.")
}

// decide encodes the Force semantics: refused (Allow=false) absent
// Force; warned-but-allowed (Allow=true, Reason preserved) under Force.
func decide(force bool, reason, suggestion string) Decision {
	if force {
		return Decision{Allow: true, Reason: reason, Suggestion: suggestion}
	}
	return Decision{Allow: false, Reason: reason, Suggestion: suggestion}
}

// ServeRequest is the input to CheckServe.
type ServeRequest struct {
	ModelID  string
	FileSize int64
	Arch     models.Arch // currently unused by LoadEstimate; plumbed for future per-arch tuning
	Ctx      int
	// KVBytes is the KV-cache size computed from the model's GGUF header
	// for this ctx and cache type (gguf.KVLayout.Bytes). When > 0 the
	// estimate is file + KV + runtime overhead; when 0 (header unreadable
	// or lacking attention geometry) the coarse ctx-tier multiplier is used.
	KVBytes    int64
	DraftBytes int64 // additional weights and cache sharing this server
	// CompanionBytes is the on-disk size of extra GGUFs loaded next to
	// the model (--ple/--shard tables and shards, --mmproj projectors).
	CompanionBytes int64
	// PromptCacheBytes is the host-memory prompt cache llama-server may
	// fill (llama.cpp's --cache-ram, 8 GiB by default on v1.x builds):
	// saved KV state of earlier conversations, outside the KV cache.
	PromptCacheBytes int64
	// Replacing is the run ID this serve replaces (a detached re-serve of
	// the same name). Its running copy is booted out before the new one
	// loads, so it isn't counted as in use.
	Replacing    string
	Memsize      int64 // physical RAM bytes
	ReserveBytes int64 // OS reserve; pass DefaultReserveBytes for the default
	Force        bool
}

// CheckServe runs the memory gate. Refuses when sum(running RSS) +
// LoadEstimate(this model) > MemoryBudget(memsize, reserve).
//
// On probe error the gate fails closed (refuses) unless Force is set.
func CheckServe(ctx context.Context, p RunningSetProbe, req ServeRequest) Decision {
	budget := MemoryBudget(req.Memsize, req.ReserveBytes)
	overflow := Decision{Reason: "cannot bound serve memory estimate", Suggestion: "check model sizes and context."}
	est, ok := serveEstimate(req)
	if !ok {
		return overflow
	}
	runs, used, err := othersInUse(ctx, p, req, est)
	if errors.Is(err, errOverflow) {
		return overflow
	}
	if err != nil {
		reason := fmt.Sprintf("could not enumerate running serves: %v", err)
		return decide(req.Force, reason, "fix the launchctl error or pass --force.")
	}

	if used+est <= budget {
		return Decision{Allow: true}
	}

	reason := formatServeReason(req.ModelID, budget, used, est, req.Memsize, req.ReserveBytes, req.Ctx, req.FileSize, req.KVBytes, runs, req.DraftBytes, req.CompanionBytes, req.PromptCacheBytes)
	var suggestion string
	if len(runs) == 0 {
		suggestion = "try a smaller quant (`llamactl fit " + req.ModelID + "`), lower --ctx,\nor pass --force."
	} else {
		suggestion = "stop a running model with `llamactl stop <id>`, lower --ctx,\nor pass --force to override (you've been warned)."
	}
	return decide(req.Force, reason, suggestion)
}

var errOverflow = errors.New("memory estimate overflow")

// serveEstimate is the memory this serve adds: weights, KV cache and
// runtime, plus draft, companion files and the prompt cache. ok is false
// when the inputs can't be summed without overflowing.
func serveEstimate(req ServeRequest) (est int64, ok bool) {
	if req.FileSize > math.MaxInt64/8 || req.KVBytes > math.MaxInt64/2 ||
		req.DraftBytes < 0 || req.CompanionBytes < 0 || req.PromptCacheBytes < 0 {
		return 0, false
	}
	est = LoadEstimate(req.FileSize, req.Arch, req.Ctx)
	if req.KVBytes > 0 {
		est = LoadEstimateWithKV(req.FileSize, req.KVBytes)
	}
	for _, b := range []int64{req.DraftBytes, req.CompanionBytes, req.PromptCacheBytes} {
		if b > math.MaxInt64-est {
			return 0, false
		}
		est += b
	}
	return est, true
}

// othersInUse lists the running serves this one doesn't replace and sums
// their RSS. est bounds the sum against overflow.
func othersInUse(ctx context.Context, p RunningSetProbe, req ServeRequest, est int64) ([]Run, int64, error) {
	listed, err := p.List(ctx)
	if err != nil {
		return nil, 0, err
	}
	runs := make([]Run, 0, len(listed))
	var used int64
	for _, r := range listed {
		if req.Replacing != "" && r.ID == req.Replacing {
			continue
		}
		if r.RSS < 0 || r.RSS > math.MaxInt64-est-used {
			return nil, 0, errOverflow
		}
		runs = append(runs, r)
		used += r.RSS
	}
	return runs, used, nil
}

// PromptCacheRoom is how much of the memory budget is left for a prompt
// cache once this serve (without one) and the other running serves are
// counted. It is 0 when there is none, or when the running set can't be
// listed.
func PromptCacheRoom(ctx context.Context, p RunningSetProbe, req ServeRequest) int64 {
	req.PromptCacheBytes = 0
	est, ok := serveEstimate(req)
	if !ok || p == nil {
		return 0
	}
	_, used, err := othersInUse(ctx, p, req, est)
	if err != nil {
		return 0
	}
	return max(MemoryBudget(req.Memsize, req.ReserveBytes)-used-est, 0)
}
