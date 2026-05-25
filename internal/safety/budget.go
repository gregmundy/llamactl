// internal/safety/budget.go

// Package safety contains pre-flight checks ("gates") used by llamactl
// commands to refuse operations that would push the host over its memory
// or storage budget. The package has two responsibilities: pure formulas
// (budget math, load estimation) and thin I/O wrappers (running-set
// enumeration, disk-free probe).
//
// All exported functions in this file are pure: no I/O, no clocks, no
// env reads.
package safety

// DefaultReserveBytes is the OS-headroom reserve subtracted from
// physical RAM when computing the memory budget. 6 GiB covers macOS
// itself, WindowServer, Spotlight, the user's shell, and a small
// foreground app. Override via config.memory_reserve_gib.
const DefaultReserveBytes int64 = 6 << 30

// safetyFraction caps the budget at 85% of physical RAM regardless of
// the absolute reserve. This protects large boxes where 6 GiB is a
// trivial fraction — a 256 GiB box should not have a 250 GiB budget.
const safetyFraction = 0.85

// MemoryBudget returns the safe memory ceiling in bytes given physical
// RAM and a reserve. Formula:
//
//	min(memsize - reserveBytes, memsize × 0.85), floored at 0.
//
// The 0 floor prevents negative budgets on tiny boxes when reserveBytes
// exceeds memsize.
func MemoryBudget(memsize, reserveBytes int64) int64 {
	if memsize <= 0 {
		return 0
	}
	absolute := memsize - reserveBytes
	fractional := int64(float64(memsize) * safetyFraction)
	min := absolute
	if fractional < min {
		min = fractional
	}
	if min < 0 {
		return 0
	}
	return min
}
