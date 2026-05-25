// internal/safety/budget_test.go
package safety

import "testing"

func TestMemoryBudget(t *testing.T) {
	const GiB = int64(1) << 30
	gib := GiB // variable copy so float64 conversions are non-constant
	cases := []struct {
		name    string
		memsize int64
		reserve int64
		want    int64
	}{
		{"8 GiB box, default reserve → reserve wins", 8 * GiB, 6 * GiB, 2 * GiB},
		{"16 GiB box, default reserve → reserve wins", 16 * GiB, 6 * GiB, 10 * GiB},
		{"24 GiB box, default reserve → reserve wins", 24 * GiB, 6 * GiB, 18 * GiB},
		{"64 GiB box, default reserve → fraction wins", 64 * GiB, 6 * GiB, int64(float64(64*gib) * 0.85)},
		{"256 GiB box, default reserve → fraction wins", 256 * GiB, 6 * GiB, int64(float64(256*gib) * 0.85)},
		{"4 GiB box, default reserve → floored at 0", 4 * GiB, 6 * GiB, 0},
		{"custom reserve smaller than default", 24 * GiB, 2 * GiB, int64(float64(24*gib) * 0.85)},
		{"zero memsize → zero budget", 0, 6 * GiB, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := MemoryBudget(tc.memsize, tc.reserve)
			if got != tc.want {
				t.Errorf("MemoryBudget(%d, %d) = %d, want %d", tc.memsize, tc.reserve, got, tc.want)
			}
		})
	}
}

func TestDefaultReserveBytes(t *testing.T) {
	const GiB = int64(1) << 30
	if DefaultReserveBytes != 6*GiB {
		t.Errorf("DefaultReserveBytes = %d, want %d", DefaultReserveBytes, 6*GiB)
	}
}
