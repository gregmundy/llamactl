package safety

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// DiskProbe reports free bytes for the filesystem containing dir.
type DiskProbe interface {
	FreeBytes(dir string) (int64, error)
}

// StatfsProbe is the production adapter. Wraps unix.Statfs_t.
// Returns the available-to-non-root byte count (Bavail × Bsize).
type StatfsProbe struct{}

// FreeBytes returns bytes available to a non-root process on the
// filesystem containing dir. dir must exist; caller is responsible
// for any MkdirAll.
func (StatfsProbe) FreeBytes(dir string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", dir, err)
	}
	// Bsize is signed int32 on darwin, int64 on linux; both safely
	// widen to int64. Bavail is uint64; we accept potential overflow
	// only for filesystems > 8 ExB, which is not a real concern.
	return int64(st.Bsize) * int64(st.Bavail), nil
}
