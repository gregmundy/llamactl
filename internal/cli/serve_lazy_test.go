package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gregmundy/llamactl/internal/gguftest"
	"github.com/gregmundy/llamactl/internal/hardware"
	"github.com/gregmundy/llamactl/internal/models"
	"github.com/gregmundy/llamactl/internal/server"
)

const (
	lazyModelID = "gemma-4-e4b-it"
	gib         = int64(1) << 30
)

// writeGGUFWithPLE writes a sparse GGUF of arch with a per_layer_token_embd
// table of pleBytes among weights totaling about fileBytes.
func writeGGUFWithPLE(t *testing.T, path, arch string, fileBytes, pleBytes int64) {
	t.Helper()
	other := uint64(fileBytes - pleBytes - (1 << 20))
	hdr := gguftest.BuildWithTensors(t, 3, []gguftest.Tensor{
		{Name: "token_embd.weight", Dims: []uint64{4, 4}, Offset: 0},
		{Name: "per_layer_token_embd.weight", Dims: []uint64{4, 4}, Offset: other},
		{Name: "blk.0.attn_q.weight", Dims: []uint64{4, 4}, Offset: other + uint64(pleBytes)},
	}, gguftest.KV{Key: "general.architecture", Type: gguftest.TypeString, Value: arch})
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, hdr, 0o644); err != nil {
		t.Fatal(err)
	}
	start := (int64(len(hdr)) + 31) / 32 * 32
	if err := os.Truncate(path, start+fileBytes); err != nil {
		t.Fatal(err)
	}
}

// lazyDeps serves a 7.5 GiB Gemma 4 model whose PLE table is 2.8 GiB on a
// 16 GiB Mac (10 GiB budget). The header has no KV geometry, so the gate
// uses 1.5× the weights at ctx 8192: 11.25 GiB with the table resident,
// 7.05 GiB without it.
func lazyDeps(t *testing.T, caps server.Capabilities) *Deps {
	t.Helper()
	d, _, _ := makeServeDeps(t)
	d.HardwareDetector = fakeHardwareDetector{Info: hardware.Info{RAMBytes: uint64(16 * gib)}}
	d.ServerProber = fakeProberPhase3{Version: server.Version{Semver: "1.2.0"}, Caps: caps}
	meta := models.Metadata{ID: lazyModelID, Arch: models.ArchGemma4, ParamsB: 8, Quant: models.Q8_0,
		GGUFPath: filepath.Join(t.TempDir(), "gemma-4-E4B-it-Q8_0.gguf"), SizeBytes: 7_500 << 20}
	writeGGUFWithPLE(t, meta.GGUFPath, "gemma4", 7_500<<20, 2_800<<20)
	if err := d.ModelStore.Put(context.Background(), meta); err != nil {
		t.Fatal(err)
	}
	return d
}

var lazyCaps = server.Capabilities{FlashAttnTristate: true, LoadMode: true, LazyMode: true, Shard: true}

func TestServeReadsPLELazilyAndLeavesItOutOfTheGate(t *testing.T) {
	d := lazyDeps(t, lazyCaps)
	_, stderr, err := runRoot(t, d, "serve", lazyModelID, "--detach", "--ctx", "8192")
	if err != nil {
		t.Fatalf("with the PLE table read on demand the model fits: %v", err)
	}
	argv := plistArgv(t, d, lazyModelID)
	if v, _ := flagValue(argv, "--lazy-mode"); v != "on" {
		t.Errorf("--lazy-mode = %q, want on: %v", v, argv)
	}
	if !strings.Contains(stderr, "per_layer_token_embd.weight") || !strings.Contains(stderr, "2.7 GiB") {
		t.Errorf("stderr should say what is read on demand: %s", stderr)
	}
}

func TestServeLazyModeOffCountsThePLETable(t *testing.T) {
	for _, extra := range [][]string{{"--lazy-mode", "off"}, {"-lzm", "off"}, {"--lazy-mode=off"}, {"--lazy-mode", "auto"}} {
		d := lazyDeps(t, lazyCaps)
		args := append([]string{"serve", lazyModelID, "--detach", "--ctx", "8192", "--"}, extra...)
		if _, _, err := runRoot(t, d, args...); err == nil {
			t.Errorf("%v: a resident 2.8 GiB table (auto reads only tensors over 4 GiB lazily) should not fit", extra)
		}
	}
}

func TestServeLazyModeOnPassthroughIsNotDuplicated(t *testing.T) {
	d := lazyDeps(t, lazyCaps)
	if _, _, err := runRoot(t, d, "serve", lazyModelID, "--detach", "--ctx", "8192", "--", "-lzm", "on"); err != nil {
		t.Fatal(err)
	}
	argv := plistArgv(t, d, lazyModelID)
	if n := flagCount(argv, "--lazy-mode") + flagCount(argv, "-lzm"); n != 1 {
		t.Errorf("lazy mode set %d times: %v", n, argv)
	}
}

func TestServeWithoutLazyModeSupportCountsThePLETable(t *testing.T) {
	caps := lazyCaps
	caps.LazyMode = false
	d := lazyDeps(t, caps)
	if _, _, err := runRoot(t, d, "serve", lazyModelID, "--detach", "--ctx", "8192"); err == nil {
		t.Fatal("a server without --lazy-mode keeps the table resident; the serve should be refused")
	}
}

func TestServeModelWithoutPLEGetsNoLazyFlag(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	d.ServerProber = fakeProberPhase3{Version: server.Version{Semver: "1.2.0"}, Caps: lazyCaps}
	argv := servedArgv(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if slices.Contains(argv, "--lazy-mode") {
		t.Errorf("--lazy-mode passed for a model with nothing to read lazily: %v", argv)
	}
}

// A --ple companion of a lazy architecture is read on demand too.
func TestServeLazyPLECompanionIsLeftOutOfTheGate(t *testing.T) {
	d := lazyDeps(t, lazyCaps)
	meta, _ := d.ModelStore.Get(context.Background(), lazyModelID)
	meta.Arch = ""
	writeGGUFWithPLE(t, meta.GGUFPath, "qwen4exp", 5_500<<20, 0) // no table inside the model: 8.06 GiB at 1.5×
	if err := d.ModelStore.Put(context.Background(), meta); err != nil {
		t.Fatal(err)
	}
	ple := filepath.Join(t.TempDir(), "ple.gguf")
	writeGGUFWithPLE(t, ple, "qwen4exp", 2_800<<20, 2_790<<20)
	if _, _, err := runRoot(t, d, "serve", lazyModelID, "--detach", "--ctx", "8192", "--", "--ple", ple); err != nil {
		t.Fatalf("the companion's table is read on demand, so it fits: %v", err)
	}
	if _, _, err := runRoot(t, d, "serve", lazyModelID, "--detach", "--ctx", "8192", "--", "--ple", ple, "--lazy-mode", "off"); err == nil {
		t.Error("with --lazy-mode off the companion table is resident and should not fit")
	}
}

// llama.cpp b13718 locks one range from the start of the file to the end
// of each locked tensor, so mlock also pins a lazy table that sits before
// other weights (as Gemma 4's does). Measured on an M5 with E2B Q8_0:
// mmap+mlock kept 4.9 GiB resident with or without --lazy-mode on; mmap
// with it on kept 2.6 GiB.
func TestServeLazyPLEDropsMlock(t *testing.T) {
	d := lazyDeps(t, lazyCaps)
	d.HardwareDetector = fakeHardwareDetector{Info: hardware.Info{RAMBytes: uint64(64 * gib)}}
	_, stderr, err := runRoot(t, d, "serve", lazyModelID, "--detach", "--ctx", "8192")
	if err != nil {
		t.Fatal(err)
	}
	argv := plistArgv(t, d, lazyModelID)
	if v, _ := flagValue(argv, "--load-mode"); v != "mmap" {
		t.Errorf("--load-mode = %q, want mmap so the table isn't pinned: %v", v, argv)
	}
	if !strings.Contains(stderr, "--load-mode mmap") {
		t.Errorf("stderr should explain the load mode: %s", stderr)
	}
	// The same model with nothing lazy keeps the recipe's mlock.
	argv = servedArgv(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if v, _ := flagValue(argv, "--load-mode"); v != "mmap+mlock" {
		t.Errorf("model without PLE: --load-mode = %q, want mmap+mlock", v)
	}
}

func TestServeUserMlockPinsThePLETable(t *testing.T) {
	for _, extra := range [][]string{{"--load-mode", "mmap+mlock"}, {"-lm", "mlock"}} {
		d := lazyDeps(t, lazyCaps)
		args := append([]string{"serve", lazyModelID, "--detach", "--ctx", "8192", "--"}, extra...)
		if _, _, err := runRoot(t, d, args...); err == nil {
			t.Errorf("%v: mlock pins the table, so it must be counted and the serve refused", extra)
		}
	}
}
