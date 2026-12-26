package cli

import (
	"fmt"
	"io"
	"math"
	"os"
	"strings"

	"github.com/gregmundy/llamactl/internal/gguf"
	"github.com/gregmundy/llamactl/internal/models"
	"github.com/gregmundy/llamactl/internal/safety"
)

func catalogRepo(repo string) models.Model {
	for _, m := range models.PreferredIDs {
		if strings.EqualFold(m.HFRepo, repo) {
			return m
		}
	}
	return models.Model{}
}

// cappedContext takes the smaller positive value. Zero denotes an unknown limit.
func cappedContext(request, ceiling int) int {
	if ceiling > 0 && (request == 0 || ceiling < request) {
		return ceiling
	}
	return request
}

// lookupMaxCtx combines ceilings only. A zero result means neither is known.
func lookupMaxCtx(meta models.Metadata, header gguf.Header) int {
	catalog := cappedContext(models.PreferredIDs[meta.ID].MaxCtx, catalogRepo(meta.Repo).MaxCtx)
	return cappedContext(catalog, int(header.ContextLength))
}

// localContext reads one snapshot for both the trained limit and KV geometry.
// label names where request came from ("--ctx", "recipe context") in warnings.
func localContext(w io.Writer, meta models.Metadata, request int, label string) (int, gguf.KVLayout) {
	return selectLocalContext(w, meta, request, false, label)
}

func selectLocalContext(w io.Writer, meta models.Metadata, request int, draft bool, label string) (int, gguf.KVLayout) {
	if w == nil {
		w = io.Discard
	}
	header, _ := gguf.ReadHeader(meta.GGUFPath)
	limit := lookupMaxCtx(meta, header)
	chosen := cappedContext(request, limit)
	if header.ContextLength == 0 {
		if draft && limit == 0 {
			chosen = min(request, 8192)
			fmt.Fprintf(w, "llamactl: %s: trained context unknown, no catalog ceiling, using draft fallback ctx=%d\n", meta.ID, chosen)
			return chosen, header.KV
		} else if limit > 0 {
			fmt.Fprintf(w, "llamactl: %s: GGUF trained context unknown, using catalog ceiling %d\n", meta.ID, limit)
		} else {
			fmt.Fprintf(w, "llamactl: %s: trained context unknown, no catalog ceiling, keeping %d\n", meta.ID, chosen)
		}
	}
	if chosen < request {
		source := "catalog ceiling"
		if chosen == int(header.ContextLength) {
			source = "GGUF trained context"
		}
		fmt.Fprintf(w, "llamactl: warning: %s: %s %d exceeds %s, using %d\n", meta.ID, label, request, source, chosen)
	}
	return chosen, header.KV
}

// draftContext returns the context the server gives a draft model. Builds
// that still list --ctx-size-draft (before llama.cpp b9109) take a separate
// draft context, capped like the main one. Later builds always run the draft
// at the main context, so the draft KV is sized there.
func draftContext(w io.Writer, meta models.Metadata, mainCtx int, separate bool) (int, gguf.KVLayout) {
	if separate {
		return selectLocalContext(w, meta, mainCtx, true, "draft context")
	}
	header, _ := gguf.ReadHeader(meta.GGUFPath)
	return mainCtx, header.KV
}

// installedSize prefers the actual weights over potentially stale store metadata.
func installedSize(meta models.Metadata) int64 {
	if fi, err := os.Stat(meta.GGUFPath); err == nil {
		return fi.Size()
	}
	return meta.SizeBytes
}

// draftLoad adds only weights and KV. The main estimate covers the server runtime.
func draftLoad(w io.Writer, meta models.Metadata, ctx int, layout gguf.KVLayout, extra []string) (int64, error) {
	size := installedSize(meta)
	if size <= 0 || size > math.MaxInt64/4 || ctx <= 0 {
		return 0, fmt.Errorf("%w: cannot estimate draft %s weight size or context", ErrUserError, meta.ID)
	}
	// Draft caches default to f16 independently of the main recipe.
	k, _ := passthroughValue(extra, "--cache-type-k-draft", "-ctkd", "--spec-draft-type-k")
	v, _ := passthroughValue(extra, "--cache-type-v-draft", "-ctvd", "--spec-draft-type-v")
	kv := layout.Bytes(ctx, serverSlots(extra), k, v)
	if kv == 0 {
		// Reserve at least a dense 32-layer, 4096-wide f16 cache, or the
		// file-size tier if larger. Allow double width for f32.
		perToken := int64(32 * 4096 * 2 * 2)
		if k == "f32" || v == "f32" {
			perToken *= 2
		}
		if int64(ctx) > math.MaxInt64/perToken {
			return 0, fmt.Errorf("%w: draft KV estimate overflow", ErrUserError)
		}
		kv = max(perToken*int64(ctx), safety.LoadEstimate(size, meta.Arch, ctx)-size)
		if w != nil {
			fmt.Fprintf(w, "llamactl: %s: draft KV geometry unavailable, conservative estimate %d bytes at ctx=%d\n", meta.ID, kv, ctx)
		}
	}
	if kv > math.MaxInt64-size {
		return 0, fmt.Errorf("%w: draft memory estimate overflow", ErrUserError)
	}
	return size + kv, nil
}
