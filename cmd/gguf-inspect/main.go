// gguf-inspect dumps the top-level metadata of a GGUF file via the
// existing internal/gguf parser. Used as a one-shot diagnostic when a
// model in `llamactl list` shows blank PARAMS.
//
// Usage:
//
//	go run ./cmd/gguf-inspect <path-to-gguf>
package main

import (
	"fmt"
	"os"

	"github.com/gregmundy/llamactl/internal/gguf"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: gguf-inspect <file.gguf>")
		os.Exit(2)
	}
	h0, err := gguf.ReadHeader(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	h, err := gguf.ReadHeaderWithTensors(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	fmt.Printf("GGUF version:    %d\n", h.Version)
	fmt.Printf("Tensor count:    %d\n", h.TensorCount)
	fmt.Printf("Architecture:    %s\n", h.Architecture)

	// Branch on whether the kv-block produced 0 but the walk recovered a value
	if h0.ParamsCount == 0 && h.ParamsCount != 0 {
		fmt.Printf("ParamsCount:     %d (via tensor-shape fallback)\n", h.ParamsCount)
	} else {
		fmt.Printf("ParamsCount:     %d\n", h.ParamsCount)
	}

	fmt.Printf("ContextLength:   %d\n", h.ContextLength)

	// KV-cache geometry, as the serve memory gate sees it.
	if len(h0.KV.Layers) == 0 {
		fmt.Println("KV layout:       unknown (header lacks attention geometry)")
		return
	}
	sliding := 0
	for _, l := range h0.KV.Layers {
		if l.Sliding {
			sliding++
		}
	}
	fmt.Printf("KV layout:       %d layers (%d sliding, window %d)\n", len(h0.KV.Layers), sliding, h0.KV.SlidingWindow)
	for _, ctx := range []int{8192, 16384, 32768} {
		fmt.Printf("KV cache @%-6d f16 %7.1f MiB   q8_0 %7.1f MiB\n", ctx,
			float64(h0.KV.Bytes(ctx, 4, "f16", "f16"))/(1<<20),
			float64(h0.KV.Bytes(ctx, 4, "q8_0", "q8_0"))/(1<<20))
	}
}
