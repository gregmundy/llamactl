package safety

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type fakeDisk struct {
	free int64
	err  error
}

func (f fakeDisk) FreeBytes(dir string) (int64, error) { return f.free, f.err }

const GiB = int64(1) << 30

func TestCheckAdd_PlentyOfDisk(t *testing.T) {
	d := fakeDisk{free: 100 * GiB}
	got := CheckAdd(d, AddRequest{
		Filename: "model.gguf", DestDir: "/x", FileSize: 5 * GiB,
		HeadroomBytes: GiB,
	})
	if !got.Allow {
		t.Errorf("expected Allow=true, got %+v", got)
	}
	if got.Reason != "" {
		t.Errorf("expected empty Reason on happy path, got %q", got.Reason)
	}
}

func TestCheckAdd_OverByHeadroom(t *testing.T) {
	// 18 GiB free, 17.5 GiB file → 0.5 GiB remaining < 1 GiB headroom.
	d := fakeDisk{free: 18 * GiB}
	got := CheckAdd(d, AddRequest{
		Filename: "huge.gguf", DestDir: "/x", FileSize: int64(17.5 * float64(GiB)),
		HeadroomBytes: GiB,
	})
	if got.Allow {
		t.Errorf("expected Allow=false, got %+v", got)
	}
	if !strings.Contains(got.Reason, "shortfall") {
		t.Errorf("Reason missing shortfall: %q", got.Reason)
	}
}

func TestCheckAdd_OverByHeadroom_ForceProceeds(t *testing.T) {
	d := fakeDisk{free: 18 * GiB}
	got := CheckAdd(d, AddRequest{
		Filename: "huge.gguf", DestDir: "/x", FileSize: int64(17.5 * float64(GiB)),
		HeadroomBytes: GiB, Force: true,
	})
	if !got.Allow {
		t.Errorf("expected Allow=true under Force, got %+v", got)
	}
	if got.Reason == "" {
		t.Error("expected non-empty Reason under Force (for stderr warning)")
	}
}

func TestCheckAdd_FileLargerThanFree(t *testing.T) {
	d := fakeDisk{free: 10 * GiB}
	got := CheckAdd(d, AddRequest{
		Filename: "big.gguf", DestDir: "/x", FileSize: 20 * GiB,
		HeadroomBytes: GiB,
	})
	if got.Allow {
		t.Errorf("expected Allow=false, got %+v", got)
	}
	if !strings.Contains(got.Reason, "shortfall") {
		t.Errorf("Reason missing shortfall: %q", got.Reason)
	}
}

func TestCheckAdd_ProbeErrorFailsClosed(t *testing.T) {
	d := fakeDisk{err: errors.New("statfs failed")}
	got := CheckAdd(d, AddRequest{
		Filename: "m.gguf", DestDir: "/x", FileSize: 1 * GiB, HeadroomBytes: GiB,
	})
	if got.Allow {
		t.Errorf("expected Allow=false on probe error, got %+v", got)
	}
	if !strings.Contains(got.Reason, "could not check disk space") {
		t.Errorf("Reason should mention probe failure: %q", got.Reason)
	}
}

func TestCheckAdd_ProbeError_ForceProceeds(t *testing.T) {
	d := fakeDisk{err: errors.New("statfs failed")}
	got := CheckAdd(d, AddRequest{
		Filename: "m.gguf", DestDir: "/x", FileSize: 1 * GiB, HeadroomBytes: GiB, Force: true,
	})
	if !got.Allow {
		t.Errorf("Force should override probe error: %+v", got)
	}
	if got.Reason == "" {
		t.Error("Force should preserve Reason for stderr warning")
	}
}

type fakeRunning struct {
	runs []Run
	err  error
}

func (f fakeRunning) List(ctx context.Context) ([]Run, error) { return f.runs, f.err }

func mkServeReq(file int64, ctx int, force bool, mem, reserve int64) ServeRequest {
	return ServeRequest{
		ModelID:      "test-model",
		FileSize:     file,
		Arch:         "",
		Ctx:          ctx,
		Memsize:      mem,
		ReserveBytes: reserve,
		Force:        force,
	}
}

func TestCheckServe_SoloFits(t *testing.T) {
	// 24 GiB box, ctx=8K. budget = min(18, 20.4) = 18 GiB.
	// file=5 GiB × 1.5 = 7.5 GiB. 0 running. Total 7.5 GiB. Fits.
	r := fakeRunning{}
	got := CheckServe(context.Background(), r, mkServeReq(5*GiB, 8192, false, 24*GiB, 6*GiB))
	if !got.Allow {
		t.Errorf("expected Allow=true: %+v", got)
	}
	if got.Reason != "" {
		t.Errorf("expected empty Reason: %q", got.Reason)
	}
}

func TestCheckServe_SoloOvershoots(t *testing.T) {
	// 24 GiB box, ctx=32K. budget 18 GiB.
	// file=21 GiB × 1.8 = 37.8 GiB. Over by 19.8 GiB.
	r := fakeRunning{}
	got := CheckServe(context.Background(), r, mkServeReq(21*GiB, 32768, false, 24*GiB, 6*GiB))
	if got.Allow {
		t.Errorf("expected Allow=false: %+v", got)
	}
	if !strings.Contains(got.Reason, "over by") {
		t.Errorf("Reason missing 'over by': %q", got.Reason)
	}
}

func TestCheckServe_SoloOvershoot_ForceProceeds(t *testing.T) {
	r := fakeRunning{}
	got := CheckServe(context.Background(), r, mkServeReq(21*GiB, 32768, true, 24*GiB, 6*GiB))
	if !got.Allow {
		t.Errorf("Force should override: %+v", got)
	}
	if got.Reason == "" {
		t.Error("Reason must be preserved under Force")
	}
}

func TestCheckServe_RunningSetPushesOver(t *testing.T) {
	gib := GiB // assign to variable to force runtime evaluation of non-integer factor
	r := fakeRunning{runs: []Run{
		{ID: "gemma-4", PID: 100, RSS: 5 * GiB},
		{ID: "qwen3-1.7b", PID: 200, RSS: int64(2.2 * float64(gib))},
	}}
	// budget 18 GiB, in use 7.2 GiB, headroom 10.8 GiB.
	// new model: 6 GiB × 1.5 (ctx=8K) = 9 GiB. Fits headroom by 1.8 GiB.
	got := CheckServe(context.Background(), r, mkServeReq(6*GiB, 8192, false, 24*GiB, 6*GiB))
	if !got.Allow {
		t.Errorf("expected Allow=true: %+v", got)
	}
	// Bigger model: 10 GiB × 1.5 = 15 GiB. Over by 4.2 GiB.
	got = CheckServe(context.Background(), r, mkServeReq(10*GiB, 8192, false, 24*GiB, 6*GiB))
	if got.Allow {
		t.Errorf("expected Allow=false: %+v", got)
	}
	if !strings.Contains(got.Reason, "gemma-4") {
		t.Errorf("Reason should name running entries: %q", got.Reason)
	}
}

func TestCheckServe_ProbeErrorFailsClosed(t *testing.T) {
	r := fakeRunning{err: errors.New("launchctl failed")}
	got := CheckServe(context.Background(), r, mkServeReq(1*GiB, 8192, false, 24*GiB, 6*GiB))
	if got.Allow {
		t.Errorf("probe error should refuse: %+v", got)
	}
	if !strings.Contains(got.Reason, "could not enumerate running serves") {
		t.Errorf("Reason should mention enumeration failure: %q", got.Reason)
	}
}

func TestCheckServe_ProbeError_ForceProceeds(t *testing.T) {
	r := fakeRunning{err: errors.New("launchctl failed")}
	got := CheckServe(context.Background(), r, mkServeReq(1*GiB, 8192, true, 24*GiB, 6*GiB))
	if !got.Allow {
		t.Errorf("Force should override probe error: %+v", got)
	}
}

// The 16 GiB Mac mini case: budget 10 GiB, a 6.6 GiB model at ctx 16384
// with a q8_0 KV cache. The tier estimate (×1.8 = 11.9 GiB) refuses it;
// the real footprint is 8.5 GiB.
func TestCheckServe_KVBytesAdmitsWhatTierEstimateRefuses(t *testing.T) {
	const MiB = int64(1) << 20
	req := ServeRequest{
		ModelID: "gemma-4-12b-it", FileSize: 7_121_861_440, Ctx: 16384,
		Memsize: 16 * GiB, ReserveBytes: DefaultReserveBytes,
	}
	if got := CheckServe(context.Background(), fakeRunning{}, req); got.Allow {
		t.Fatalf("precondition: without KVBytes the tier estimate should refuse this, got Allow")
	}
	req.KVBytes = 901 * MiB
	if got := CheckServe(context.Background(), fakeRunning{}, req); !got.Allow {
		t.Errorf("with the measured KV size the model fits in 10 GiB; got refusal:\n%s", got.Reason)
	}
}

func TestCheckServe_KVBytesStillRefusesWhenOverBudget(t *testing.T) {
	const MiB = int64(1) << 20
	got := CheckServe(context.Background(), fakeRunning{}, ServeRequest{
		ModelID: "big", FileSize: 9 * GiB, Ctx: 32768, KVBytes: 2048 * MiB,
		Memsize: 16 * GiB, ReserveBytes: DefaultReserveBytes,
	})
	if got.Allow {
		t.Fatalf("9 GiB file + 2 GiB KV + runtime exceeds a 10 GiB budget; got Allow")
	}
	for _, want := range []string{"KV cache", "2.0 GiB", "ctx=32768"} {
		if !strings.Contains(got.Reason, want) {
			t.Errorf("Reason should break the estimate down (missing %q):\n%s", want, got.Reason)
		}
	}
}

// Companion weights (--ple/--shard tables, --mmproj projectors) load next
// to the model and count at their file size. A model that fits alone is
// refused once a companion pushes it over, on 24 and 48 GiB hosts, and
// --force still overrides with the breakdown preserved.
func TestCheckServe_CompanionBytes(t *testing.T) {
	const MiB = int64(1) << 20
	for _, mem := range []int64{24 * GiB, 48 * GiB} {
		budget := MemoryBudget(mem, DefaultReserveBytes)
		req := ServeRequest{
			ModelID: "qwen4-exp", FileSize: 6 * GiB, KVBytes: 1 * GiB, Ctx: 16384,
			Memsize: mem, ReserveBytes: DefaultReserveBytes,
		}
		est := LoadEstimateWithKV(req.FileSize, req.KVBytes)
		req.CompanionBytes = 3 * GiB
		running := fakeRunning{runs: []Run{{ID: "other", RSS: budget - est - req.CompanionBytes + 1}}}

		got := CheckServe(context.Background(), running, req)
		if got.Allow {
			t.Fatalf("%d GiB: companion one byte over budget was allowed", mem/GiB)
		}
		for _, want := range []string{"companions", "3.0 GiB", "this model"} {
			if !strings.Contains(got.Reason, want) {
				t.Errorf("%d GiB: Reason missing %q:\n%s", mem/GiB, want, got.Reason)
			}
		}
		// The "this model" line must not double-count the companion.
		if !strings.Contains(got.Reason, "6.0 GiB file") {
			t.Errorf("%d GiB: model line should still show its own file:\n%s", mem/GiB, got.Reason)
		}

		running.runs[0].RSS--
		if got := CheckServe(context.Background(), running, req); !got.Allow {
			t.Errorf("%d GiB: exactly at budget should be allowed:\n%s", mem/GiB, got.Reason)
		}
		running.runs[0].RSS += 1 + 512*MiB
		req.Force = true
		if got := CheckServe(context.Background(), running, req); !got.Allow || !strings.Contains(got.Reason, "companions") {
			t.Errorf("%d GiB: --force should allow with the breakdown, got %+v", mem/GiB, got)
		}
	}
	if got := CheckServe(context.Background(), fakeRunning{}, ServeRequest{FileSize: GiB, CompanionBytes: -1, Memsize: 48 * GiB}); got.Allow {
		t.Error("negative companion size must not be allowed")
	}
}
