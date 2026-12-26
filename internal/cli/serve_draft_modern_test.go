package cli

import (
	"context"
	"errors"
	"testing"

	"github.com/gregmundy/llamactl/internal/hardware"
	"github.com/gregmundy/llamactl/internal/safety"
	"github.com/gregmundy/llamactl/internal/server"
)

// modernProber is a llama.cpp build after b9109: --ctx-size-draft is gone and
// the draft model runs at the main context size.
var modernProber = fakeProberPhase3{
	Version: server.Version{Semver: "1.2.0"},
	Caps:    server.Capabilities{FlashAttnTristate: true, LoadMode: true},
}

func TestServeDraftModernBuildOmitsDraftCtx(t *testing.T) {
	const id = "qwen2.5-7b-instruct"
	d, _, _ := makeServeDeps(t)
	d.ServerProber = modernProber
	writeContextGGUF(t, d, 8, 1<<30, 32768)
	other, _, _ := makeServeDeps(t)
	writeContextGGUF(t, other, 8, 1<<30, 2048)
	draft, _ := other.ModelStore.Get(context.Background(), id)
	draft.ID, draft.Repo, draft.ParamsB = "small", "", 1
	if err := d.ModelStore.Put(context.Background(), draft); err != nil {
		t.Fatal(err)
	}
	argv := servedArgv(t, d, "serve", id, "--detach", "--draft", "small", "--ctx", "8192")
	if v, ok := flagValue(argv, "--ctx-size-draft"); ok {
		t.Errorf("--ctx-size-draft %s passed to a build that rejects it: %v", v, argv)
	}
	if v, _ := flagValue(argv, "--model-draft"); v != draft.GGUFPath {
		t.Errorf("--model-draft = %q", v)
	}
}

// The draft KV is sized at the main context on builds without
// --ctx-size-draft, even when the draft's trained context is smaller.
func TestDraftLaunchBudgetModernBuild(t *testing.T) {
	const id = "qwen2.5-7b-instruct"
	const ram = int64(24 << 30)
	d, _, ports := makeServeDeps(t)
	d.ServerProber = modernProber
	d.HardwareDetector = fakeHardwareDetector{Info: hardware.Info{RAMBytes: uint64(ram)}}
	writeContextGGUF(t, d, 32, 4<<30, 16384)
	other, _, _ := makeServeDeps(t)
	writeContextGGUF(t, other, 16, 1<<30, 4096)
	draft, _ := other.ModelStore.Get(context.Background(), id)
	draft.ID, draft.Repo, draft.ParamsB, draft.SizeBytes = "small", "", 1, 123
	if err := d.ModelStore.Put(context.Background(), draft); err != nil {
		t.Fatal(err)
	}
	args := []string{"serve", id, "--detach", "--ctx", "65536", "--draft", "small"}
	main := safety.LoadEstimateWithKV(4<<30, 2<<30)
	pair := main + (1 << 30) + 16384*16*4096 // draft KV at the main ctx 16384, not its own 4096
	probe := &fakeRunningSetProbe{runs: []safety.Run{{RSS: safety.MemoryBudget(ram, safety.DefaultReserveBytes) - pair + 1}}}
	d.RunningSetProbe = probe
	if _, _, err := runRoot(t, d, args...); !errors.Is(err, ErrUserError) || len(ports.Allocated) != 0 {
		t.Errorf("pair one byte over reached launch: %v", err)
	}
	probe.runs[0].RSS--
	if _, _, err := runRoot(t, d, args...); err != nil {
		t.Errorf("pair exactly at budget refused: %v", err)
	}
}
