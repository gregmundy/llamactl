package safety

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// promptCacheReq is a 16 GiB Mac (10 GiB budget) serving a 6 GiB model
// with a 1 GiB KV cache.
func promptCacheReq() ServeRequest {
	return ServeRequest{ModelID: "m", FileSize: 6 * GiB, KVBytes: 1 * GiB, Ctx: 16384,
		Memsize: 16 * GiB, ReserveBytes: DefaultReserveBytes}
}

func TestPromptCacheRoom(t *testing.T) {
	req := promptCacheReq()
	est, _ := serveEstimate(req)
	budget := MemoryBudget(req.Memsize, req.ReserveBytes)
	ctx := context.Background()

	if got := PromptCacheRoom(ctx, fakeRunning{}, req); got != budget-est {
		t.Errorf("alone: room = %d, want budget − estimate = %d", got, budget-est)
	}
	other := Run{ID: "other", PID: 2, RSS: 1 * GiB}
	if got := PromptCacheRoom(ctx, fakeRunning{runs: []Run{other}}, req); got != budget-est-GiB {
		t.Errorf("next to a 1 GiB run: room = %d, want %d", got, budget-est-GiB)
	}
	// The run being replaced is freed first, so it doesn't take room.
	req.Replacing = "m"
	self := Run{ID: "m", PID: 3, RSS: 7 * GiB}
	if got := PromptCacheRoom(ctx, fakeRunning{runs: []Run{self}}, req); got != budget-est {
		t.Errorf("replacing its own run: room = %d, want %d", got, budget-est)
	}
	// An already-set cache doesn't shrink the room it is sized from.
	req.PromptCacheBytes = 4 * GiB
	if got := PromptCacheRoom(ctx, fakeRunning{}, req); got != budget-est {
		t.Errorf("with PromptCacheBytes set: room = %d, want %d", got, budget-est)
	}
	big := Run{ID: "big", PID: 4, RSS: 9 * GiB}
	if got := PromptCacheRoom(ctx, fakeRunning{runs: []Run{big}}, promptCacheReq()); got != 0 {
		t.Errorf("over budget: room = %d, want 0", got)
	}
	if got := PromptCacheRoom(ctx, fakeRunning{err: errors.New("launchctl")}, promptCacheReq()); got != 0 {
		t.Errorf("probe error: room = %d, want 0", got)
	}
	if got := PromptCacheRoom(ctx, nil, promptCacheReq()); got != 0 {
		t.Errorf("nil probe: room = %d, want 0", got)
	}
}

func TestCheckServeCountsThePromptCache(t *testing.T) {
	ctx := context.Background()
	req := promptCacheReq()
	room := PromptCacheRoom(ctx, fakeRunning{}, req)

	req.PromptCacheBytes = room
	if d := CheckServe(ctx, fakeRunning{}, req); !d.Allow {
		t.Fatalf("a cache that fills the room should fit: %s", d.Reason)
	}
	req.PromptCacheBytes = room + 256<<20
	d := CheckServe(ctx, fakeRunning{}, req)
	if d.Allow {
		t.Fatal("a cache past the room should be refused")
	}
	if !strings.Contains(d.Reason, "prompt cache") || !strings.Contains(d.Reason, "--cache-ram") {
		t.Errorf("refusal should list the prompt cache:\n%s", d.Reason)
	}
	// The model line still shows the model alone.
	if !strings.Contains(d.Reason, "6.0 GiB file + 1.0 GiB KV cache") {
		t.Errorf("model line changed:\n%s", d.Reason)
	}
}
