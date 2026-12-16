package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/gregmundy/llamactl/internal/gguf"
	"github.com/gregmundy/llamactl/internal/models"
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
func localContext(w io.Writer, meta models.Metadata, request int) (int, gguf.KVLayout) {
	if w == nil {
		w = io.Discard
	}
	header, _ := gguf.ReadHeader(meta.GGUFPath)
	limit := lookupMaxCtx(meta, header)
	chosen := cappedContext(request, limit)
	if header.ContextLength == 0 {
		if limit > 0 {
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
		fmt.Fprintf(w, "llamactl: warning: %s: --ctx %d exceeds %s, using %d\n", meta.ID, request, source, chosen)
	}
	return chosen, header.KV
}
