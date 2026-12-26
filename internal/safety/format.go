// Package safety contains pre-flight checks ("gates") used by llamactl
// commands to refuse operations that would push the host over its memory
// or storage budget. This file holds the user-facing diagnostic formatters
// called when a gate refuses (or force-overrides) a request.
package safety

import (
	"fmt"
	"sort"
	"strings"
)

// humanGiB renders bytes as e.g. "18.0 GiB" (one decimal place).
// 0 bytes is "0 B" so the in-use line reads naturally when no
// models are running.
func humanGiB(b int64) string {
	if b == 0 {
		return "0 B"
	}
	const gib = float64(int64(1) << 30)
	return fmt.Sprintf("%.1f GiB", float64(b)/gib)
}

// memGiB renders bytes as "X.Y" (one decimal, no unit) for use in
// formula displays where the unit appears once on a sibling term.
func memGiB(b int64) string {
	const GiB = float64(int64(1) << 30)
	return fmt.Sprintf("%.1f", float64(b)/GiB)
}

// formatServeReason builds the multi-line memory-gate diagnostic block
// shown when serving modelID would exceed the memory budget.
//
// Spec §6.1/§6.2. Running entries are sorted by RSS desc so the heaviest
// model is named first.
func formatServeReason(modelID string, budget, used, est, mem, reserve int64, ctx int, fileSize, kvBytes int64, runs []Run, draftBytes, companionBytes, promptCacheBytes int64) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "llamactl: serving %s would exceed your memory budget.\n\n", modelID)
	if len(runs) == 0 {
		fmt.Fprintf(&sb, "  budget     %9s\n", humanGiB(budget))
	} else {
		fmt.Fprintf(&sb, "  budget     %9s  (min of %s − %s reserve, %s × 0.85)\n",
			humanGiB(budget), memGiB(mem), humanGiB(reserve), memGiB(mem))
	}

	if len(runs) == 0 {
		fmt.Fprintf(&sb, "  in use     %9s\n", "0 B")
	} else {
		sorted := make([]Run, len(runs))
		copy(sorted, runs)
		sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].RSS > sorted[j].RSS })
		parts := make([]string, 0, len(sorted))
		for _, r := range sorted {
			parts = append(parts, fmt.Sprintf("%s: %s", r.ID, humanGiB(r.RSS)))
		}
		fmt.Fprintf(&sb, "  in use     %9s  (%s)\n", humanGiB(used), strings.Join(parts, ", "))
	}

	total := used + est
	if draftBytes > 0 {
		fmt.Fprintf(&sb, "  draft      %9s  (weights + KV cache)\n", humanGiB(draftBytes))
		est -= draftBytes
	}
	if companionBytes > 0 {
		fmt.Fprintf(&sb, "  companions %9s  (--ple/--shard/--mmproj files)\n", humanGiB(companionBytes))
		est -= companionBytes
	}
	if promptCacheBytes > 0 {
		fmt.Fprintf(&sb, "  prompt cache %7s  (--cache-ram: earlier conversations kept in memory)\n", humanGiB(promptCacheBytes))
		est -= promptCacheBytes
	}
	if kvBytes > 0 {
		// Estimate built from the model's own geometry.
		fmt.Fprintf(&sb, "  this model %9s  (%s file + %s KV cache at ctx=%d + %s runtime)\n",
			humanGiB(est), humanGiB(fileSize), humanGiB(kvBytes), ctx, humanGiB(est-fileSize-kvBytes))
	} else {
		var multiplier float64
		if fileSize > 0 {
			multiplier = float64(est) / float64(fileSize)
		}
		fmt.Fprintf(&sb, "  this model %9s  (%s × %.1f at ctx=%d)\n",
			humanGiB(est), humanGiB(fileSize), multiplier, ctx)
	}
	fmt.Fprintln(&sb, "  ─────────")
	fmt.Fprintf(&sb, "  total      %9s  → over by %s\n", humanGiB(total), humanGiB(total-budget))
	return sb.String()
}

// formatAddReason builds the multi-line storage-gate diagnostic block
// shown when downloading filename to destDir would exceed available
// disk space.
//
// Spec §6.3.
func formatAddReason(filename, destDir string, fileSize, free, headroom int64) string {
	shortfall := fileSize + headroom - free
	var sb strings.Builder
	fmt.Fprintf(&sb, "llamactl: downloading %s would exceed available disk space.\n\n", filename)
	fmt.Fprintf(&sb, "  download   %9s\n", humanGiB(fileSize))
	fmt.Fprintf(&sb, "  free       %9s  (on %s)\n", humanGiB(free), destDir)
	fmt.Fprintf(&sb, "  headroom   %9s\n", humanGiB(headroom))
	fmt.Fprintln(&sb, "  ─────────")
	fmt.Fprintf(&sb, "  shortfall  %9s\n", humanGiB(shortfall))
	return sb.String()
}

// FormatFitWarning is exported because internal/cli/fit.go writes it
// directly to stderr (the warning is not gated through a Decision).
//
// Spec §6.4. Called when a fit recommendation would not actually start
// given the currently running model set.
//
// runs is currently unused inside the warning text but is plumbed so a
// future revision can name a specific entry to stop (e.g., "stop
// gemma-4-e4b-it to free 5.0 GiB").
func FormatFitWarning(budget, used, est int64, runs []Run) string {
	over := used + est - budget
	var sb strings.Builder
	fmt.Fprintln(&sb, "warning: this would NOT start with your current running set")
	fmt.Fprintf(&sb, "  budget %s, in use %s, this model %s → over by %s\n",
		humanGiB(budget), humanGiB(used), humanGiB(est), humanGiB(over))
	fmt.Fprintln(&sb, "  stop a running model or use a smaller quant")
	return sb.String()
}
