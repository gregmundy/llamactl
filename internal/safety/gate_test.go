package safety

import (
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
