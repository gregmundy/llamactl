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
// for any MkdirAll. Result is Bavail × Bsize; overflow only matters
// for filesystems > 8 EiB, which is not a practical concern.
func (StatfsProbe) FreeBytes(dir string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", dir, err)
	}
	// Bsize is uint32 on darwin, int64 on linux; both widen safely to
	// int64. The body-level overflow caveat is documented above.
	return int64(st.Bsize) * int64(st.Bavail), nil
}
