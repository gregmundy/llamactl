package safety

import (
	"context"
	"fmt"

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

// formatAddReason is a temporary stub. Task 7 replaces it with the
// full multi-line diagnostic from spec §6.3. The "shortfall" wording
// is preserved here so gate_test.go contract assertions still apply.
func formatAddReason(filename, _ string, fileSize, free, headroom int64) string {
	shortfall := fileSize + headroom - free
	remaining := max(free-fileSize, int64(0))
	return fmt.Sprintf("downloading %s would leave only %d bytes free (shortfall %d bytes, headroom %d bytes)",
		filename, remaining, shortfall, headroom)
}

// ServeRequest is the input to CheckServe.
type ServeRequest struct {
	ModelID      string
	FileSize     int64
	Arch         models.Arch // currently unused by LoadEstimate; plumbed for future per-arch tuning
	Ctx          int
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
	est := LoadEstimate(req.FileSize, req.Arch, req.Ctx)

	runs, err := p.List(ctx)
	if err != nil {
		reason := fmt.Sprintf("could not enumerate running serves: %v", err)
		return decide(req.Force, reason, "fix the launchctl error or pass --force.")
	}

	var used int64
	for _, r := range runs {
		used += r.RSS
	}

	if used+est <= budget {
		return Decision{Allow: true}
	}

	reason := formatServeReason(req.ModelID, budget, used, est, runs)
	var suggestion string
	if len(runs) == 0 {
		suggestion = "try a smaller quant (`llamactl fit " + req.ModelID + "`), lower --ctx,\nor pass --force."
	} else {
		suggestion = "stop a running model with `llamactl stop <id>`, lower --ctx,\nor pass --force to override (you've been warned)."
	}
	return decide(req.Force, reason, suggestion)
}

// formatServeReason is a temporary stub. Task 7 replaces it with the
// full multi-line diagnostic from spec §6.3. The "over by" wording and
// named running entries are preserved here so gate_test.go assertions hold.
func formatServeReason(modelID string, budget, used, est int64, runs []Run) string {
	over := used + est - budget
	var runList string
	for _, r := range runs {
		runList += " " + r.ID
	}
	return fmt.Sprintf("serving %s would exceed your memory budget — over by %d bytes (running set:%s)",
		modelID, over, runList)
}
