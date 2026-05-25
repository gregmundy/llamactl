package safety

import (
	"testing"
)

// TestStatfsProbe_RealDir hits the real filesystem under t.TempDir().
// The exact byte count is unknowable, but it must be > 0 and the call
// must succeed for an existing dir.
func TestStatfsProbe_RealDir(t *testing.T) {
	dir := t.TempDir()
	p := StatfsProbe{}
	got, err := p.FreeBytes(dir)
	if err != nil {
		t.Fatalf("FreeBytes(%q) error: %v", dir, err)
	}
	if got <= 0 {
		t.Errorf("FreeBytes(%q) = %d, want > 0", dir, got)
	}
}

func TestStatfsProbe_MissingDir(t *testing.T) {
	p := StatfsProbe{}
	_, err := p.FreeBytes("/this/path/should/not/exist/llamactl-test")
	if err == nil {
		t.Error("FreeBytes on missing path returned nil error, want non-nil")
	}
}
