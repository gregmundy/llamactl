package recipes

import (
	"fmt"
	"strconv"
)

// IdentifyFromArgv returns the recipe Name whose recipe-defining flags
// match args, or "" when no recipe can be unambiguously identified.
//
// Two-pass match strategy:
//  1. Exact match on CtxSize + CacheTypeK + CacheTypeV + Reasoning.
//     Handles all stock recipes when ctx isn't clamped.
//  2. Fallback on CacheTypeK + CacheTypeV + Reasoning when ctx was
//     clamped down by MaxCtx. When several recipes share the same
//     cache combo (long-context and xl-context both use q8_0/q8_0),
//     pick the one whose CtxSize is the smallest value still >=
//     observed — that's the most likely intent, since clamping only
//     reduces ctx and never raises it. Ties below the smallest CtxSize
//     return "" (genuinely ambiguous).
//
// Used by the telemetry sidecar to populate the `recipe` field per
// running service. Best-effort by design — customized recipes return "".
func IdentifyFromArgv(args []string) string {
	var ctxSize, ctk, ctv, reasoning string
	for i := 0; i < len(args)-1; i++ {
		switch args[i] {
		case "--ctx-size":
			ctxSize = args[i+1]
		case "--cache-type-k":
			ctk = args[i+1]
		case "--cache-type-v":
			ctv = args[i+1]
		case "--reasoning":
			reasoning = args[i+1]
		}
	}
	// Pass 1: exact match.
	for name, r := range Recipes {
		if fmt.Sprintf("%d", r.CtxSize) == ctxSize &&
			r.CacheTypeK == ctk && r.CacheTypeV == ctv && r.Reasoning == reasoning {
			return name
		}
	}
	// Pass 2: smallest-CtxSize-not-below-observed fallback.
	observed, _ := strconv.Atoi(ctxSize)
	bestName, bestCtx := "", 0
	for name, r := range Recipes {
		if r.CacheTypeK != ctk || r.CacheTypeV != ctv || r.Reasoning != reasoning {
			continue
		}
		if r.CtxSize < observed {
			continue
		}
		if bestName == "" || r.CtxSize < bestCtx {
			bestName, bestCtx = name, r.CtxSize
		}
	}
	return bestName
}
