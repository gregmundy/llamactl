# Safety Gates Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add pre-flight memory + storage gates to `llamactl serve` and `llamactl add`, plus an advisory warning to `llamactl fit`, so users cannot accidentally trigger macOS swap-thrash by over-committing RAM or fill the disk with a download.

**Architecture:** All gate logic in a new `internal/safety/` leaf package. Pure functions for budget + load-estimate math; interface seams for the launchd-running-set probe and the statfs disk probe (wired via `cli.Deps`). Hooks into `add`, `serve`, and `fit` add a single `--force` flag (on `add` and `serve` only) and a few new lines each.

**Tech Stack:** Go 1.26.2, `golang.org/x/sys/unix.Statfs_t`, existing `launchd` + `proc` + `models` + `hardware` packages, cobra flags, `testing` standard package.

**Spec:** `docs/superpowers/specs/2026-05-25-safety-gates-design.md`

**Branch:** `safety-gates`. Every implementer prompt MUST include this primer:

> "You are on branch `safety-gates`. Do NOT `git checkout`, `git switch`, `git stash`, `git reset`, or any branch-changing operation. If `git status` shows unexpected files, stop and ask. Your task is exactly Task N below; do not start Task N+1."

---

## File Structure

```
internal/safety/                 NEW package
├── budget.go                    Pure. MemoryBudget(memsize, reserveBytes int64) int64
├── budget_test.go               Table-driven tests for the formula
├── estimate.go                  Pure. LoadEstimate(fileSize int64, arch, ctx) int64
├── estimate_test.go             Table-driven tier tests
├── storage.go                   DiskProbe interface + StatfsProbe adapter
├── storage_test.go              StatfsProbe against t.TempDir()
├── running.go                   RunningSetProbe interface + LaunchdProbe adapter
├── running_test.go              LaunchdProbe with fake lister + inspector
├── gate.go                      Decision type, CheckAdd, CheckServe
├── gate_test.go                 Table-driven Decision matrix
├── format.go                    formatServeReason, formatAddReason, formatFitWarning
└── format_test.go               Golden-string tests

internal/config/config.go        MODIFY: add MemoryReserveGiB + StorageHeadroomGiB
internal/config/config_test.go   MODIFY: cover defaults + zero-value behavior

internal/cli/config.go           MODIFY: validation for the two new keys
internal/cli/config_test.go      MODIFY: cover validation errors

internal/cli/deps.go             MODIFY: add RunningSetProbe + DiskProbe fields
internal/cli/fakes_test.go       MODIFY: add fakes for the two new interfaces

cmd/llamactl/main.go             MODIFY: construct production adapters

internal/cli/add.go              MODIFY: --force flag + storage-gate call
internal/cli/add_test.go         MODIFY: gate-block / gate-force / gate-allow cases

internal/cli/serve.go            MODIFY: --force flag + memory-gate call
internal/cli/serve_test.go       MODIFY: gate-block / gate-force / gate-allow cases

internal/cli/fit.go              MODIFY: post-recommendation warning probe
internal/cli/fit_test.go         MODIFY: warn-on-stderr / quiet-when-empty cases

docs/MANUAL.md                   MODIFY: version stamp v1.7.0 + Safety gates section
```

---

## Task 1: `MemoryBudget` pure function

**Files:**
- Create: `internal/safety/budget.go`
- Create: `internal/safety/budget_test.go`

- [ ] **Step 1: Write the failing test**

```go
// internal/safety/budget_test.go
package safety

import "testing"

func TestMemoryBudget(t *testing.T) {
	const GiB = int64(1) << 30
	cases := []struct {
		name    string
		memsize int64
		reserve int64
		want    int64
	}{
		{"8 GiB box, default reserve → fraction wins", 8 * GiB, 6 * GiB, int64(float64(8*GiB) * 0.85)},
		{"16 GiB box, default reserve → reserve wins", 16 * GiB, 6 * GiB, 10 * GiB},
		{"24 GiB box, default reserve → reserve wins", 24 * GiB, 6 * GiB, 18 * GiB},
		{"64 GiB box, default reserve → fraction wins", 64 * GiB, 6 * GiB, int64(float64(64*GiB) * 0.85)},
		{"256 GiB box, default reserve → fraction wins", 256 * GiB, 6 * GiB, int64(float64(256*GiB) * 0.85)},
		{"4 GiB box, default reserve → floored at 0", 4 * GiB, 6 * GiB, 0},
		{"custom reserve smaller than default", 24 * GiB, 2 * GiB, 22 * GiB},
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
```

- [ ] **Step 2: Run test, verify it fails for the right reason**

Run: `go test ./internal/safety/ -run TestMemoryBudget -v`
Expected: FAIL — package or symbol not defined.

- [ ] **Step 3: Implement**

```go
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
```

- [ ] **Step 4: Run tests, verify pass**

Run: `go test ./internal/safety/ -race -v`
Expected: PASS — all cases including DefaultReserveBytes.

- [ ] **Step 5: gofmt + vet**

Run: `gofmt -l internal/safety/ && go vet ./internal/safety/...`
Expected: no output, exit 0.

- [ ] **Step 6: Commit**

```bash
git add internal/safety/budget.go internal/safety/budget_test.go
git commit -m "$(cat <<'EOF'
feat(safety): MemoryBudget pure formula

min(memsize - reserve, memsize × 0.85), floored at 0. Reserve
defaults to 6 GiB; tunable via config in a later task.

Co-Authored-By: Claude Opus 4.7 (1M context) <noreply@anthropic.com>
EOF
)"
```

---

## Task 2: `LoadEstimate` pure function

**Files:**
- Create: `internal/safety/estimate.go`
- Create: `internal/safety/estimate_test.go`

- [ ] **Step 1: Write the failing test**

```go
// internal/safety/estimate_test.go
package safety

import (
	"testing"

	"github.com/gregmundy/llamactl/internal/models"
)

func TestLoadEstimate_Tiers(t *testing.T) {
	const GiB = int64(1) << 30
	file := 10 * GiB

	cases := []struct {
		name string
		ctx  int
		want int64 // file × multiplier
	}{
		{"base tier ctx=4096", 4096, int64(float64(file) * 1.5)},
		{"base tier ctx=8192 boundary", 8192, int64(float64(file) * 1.5)},
		{"mid tier ctx=8193", 8193, int64(float64(file) * 1.8)},
		{"mid tier ctx=32768 boundary", 32768, int64(float64(file) * 1.8)},
		{"long tier ctx=32769", 32769, int64(float64(file) * 2.5)},
		{"long tier ctx=131072 boundary", 131072, int64(float64(file) * 2.5)},
		{"extreme tier ctx=131073", 131073, int64(float64(file) * 3.0)},
		{"extreme tier ctx=1_000_000", 1_000_000, int64(float64(file) * 3.0)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := LoadEstimate(file, models.ArchQwen3, tc.ctx)
			if got != tc.want {
				t.Errorf("LoadEstimate(%d, qwen3, %d) = %d, want %d", file, tc.ctx, got, tc.want)
			}
		})
	}
}

func TestLoadEstimate_ArchUnused(t *testing.T) {
	const GiB = int64(1) << 30
	file := 5 * GiB
	ctx := 32768
	known := LoadEstimate(file, models.ArchQwen3, ctx)
	unknown := LoadEstimate(file, models.Arch("qwen3_5_moe"), ctx)
	empty := LoadEstimate(file, models.Arch(""), ctx)
	if known != unknown || known != empty {
		t.Errorf("expected arch to be a no-op in v1.7.0; got known=%d unknown=%d empty=%d", known, unknown, empty)
	}
}

func TestLoadEstimate_ZeroFileSize(t *testing.T) {
	got := LoadEstimate(0, models.ArchLlama3, 8192)
	if got != 0 {
		t.Errorf("LoadEstimate(0, ...) = %d, want 0", got)
	}
}

func TestLoadEstimate_NegativeCtxTreatedAsBase(t *testing.T) {
	const GiB = int64(1) << 30
	file := 1 * GiB
	got := LoadEstimate(file, models.ArchLlama3, -1)
	want := int64(float64(file) * 1.5)
	if got != want {
		t.Errorf("LoadEstimate(%d, ..., -1) = %d, want %d (base tier)", file, got, want)
	}
}
```

- [ ] **Step 2: Run test, verify it fails**

Run: `go test ./internal/safety/ -run TestLoadEstimate -v`
Expected: FAIL — `LoadEstimate` undefined.

- [ ] **Step 3: Implement**

```go
// internal/safety/estimate.go

package safety

import "github.com/gregmundy/llamactl/internal/models"

// LoadEstimate returns the expected RSS in bytes for a llama-server
// instance loading the given GGUF at the given context size.
//
// Formula: fileSize × ctxMultiplier(ctx), where ctxMultiplier is a
// step function chosen empirically from Apple M5 telemetry:
//
//	ctx ≤   8192 → 1.5× (gemma-4-e4b-it: 1.78×, qwen2.5-3b: 1.35×, rounded up)
//	ctx ≤  32768 → 1.8× (KV growth, weights constant)
//	ctx ≤ 131072 → 2.5× (long-context recipe headroom)
//	ctx >  131072 → 3.0× (paranoid for niche very-long ctx)
//
// arch is plumbed for forward compatibility (so a future per-arch
// refinement is non-breaking) but is currently unused.
func LoadEstimate(fileSize int64, _ models.Arch, ctx int) int64 {
	if fileSize <= 0 {
		return 0
	}
	mult := ctxMultiplier(ctx)
	return int64(float64(fileSize) * mult)
}

func ctxMultiplier(ctx int) float64 {
	switch {
	case ctx <= 8192:
		return 1.5
	case ctx <= 32768:
		return 1.8
	case ctx <= 131072:
		return 2.5
	default:
		return 3.0
	}
}
```

- [ ] **Step 4: Run tests, verify pass**

Run: `go test ./internal/safety/ -race -v`
Expected: PASS — all `LoadEstimate` cases plus prior `MemoryBudget` cases.

- [ ] **Step 5: gofmt + vet**

Run: `gofmt -l internal/safety/ && go vet ./internal/safety/...`
Expected: no output.

- [ ] **Step 6: Commit**

```bash
git add internal/safety/estimate.go internal/safety/estimate_test.go
git commit -m "$(cat <<'EOF'
feat(safety): LoadEstimate ctx-tier multiplier

fileSize × {1.5,1.8,2.5,3.0} by ctx threshold. Multipliers
derived from M5 telemetry RSS observations across gemma-4,
qwen2.5, qwen3, rounded up to bias the gate toward refusal.

Co-Authored-By: Claude Opus 4.7 (1M context) <noreply@anthropic.com>
EOF
)"
```

---

## Task 3: `DiskProbe` interface + `StatfsProbe` adapter

**Files:**
- Create: `internal/safety/storage.go`
- Create: `internal/safety/storage_test.go`

- [ ] **Step 1: Write the failing test**

```go
// internal/safety/storage_test.go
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
```

- [ ] **Step 2: Run test, verify it fails**

Run: `go test ./internal/safety/ -run TestStatfsProbe -v`
Expected: FAIL — `StatfsProbe` undefined.

- [ ] **Step 3: Implement**

```go
// internal/safety/storage.go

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
```

- [ ] **Step 4: Run tests, verify pass**

Run: `go test ./internal/safety/ -race -v`
Expected: PASS.

- [ ] **Step 5: gofmt + vet**

Run: `gofmt -l internal/safety/ && go vet ./internal/safety/...`
Expected: no output.

- [ ] **Step 6: Verify go.mod**

`golang.org/x/sys` is already a transitive dependency (used by Cobra and other libs). Verify:

Run: `grep golang.org/x/sys go.sum | head -1`
Expected: a line like `golang.org/x/sys v0.x.x/go.mod h1:...`. If absent, run `go mod tidy` and include the change in the commit.

- [ ] **Step 7: Commit**

```bash
git add internal/safety/storage.go internal/safety/storage_test.go
git add go.mod go.sum 2>/dev/null || true
git commit -m "$(cat <<'EOF'
feat(safety): StatfsProbe wraps unix.Statfs_t

DiskProbe interface + production adapter. Returns Bavail × Bsize
(bytes available to a non-root process).

Co-Authored-By: Claude Opus 4.7 (1M context) <noreply@anthropic.com>
EOF
)"
```

---

## Task 4: `RunningSetProbe` interface + `LaunchdProbe` adapter

**Files:**
- Create: `internal/safety/running.go`
- Create: `internal/safety/running_test.go`

The probe enumerates llamactl-managed launchd serves and samples each one's RSS. Reuses `launchd.ListRunningServices` (added in v1.6.0 for telemetryd) and the existing `proc.Inspector.RSS` method.

- [ ] **Step 1: Write the failing test**

```go
// internal/safety/running_test.go
package safety

import (
	"context"
	"errors"
	"testing"

	"github.com/gregmundy/llamactl/internal/launchd"
)

type fakeLister struct {
	out []launchd.RunningService
	err error
}

func (f fakeLister) ListRunningServices(dir string) ([]launchd.RunningService, error) {
	return f.out, f.err
}

type fakeInspector struct {
	rssByPID map[int]int64
	errByPID map[int]error
}

func (f fakeInspector) RSS(pid int) (int64, error) {
	if err, ok := f.errByPID[pid]; ok {
		return 0, err
	}
	return f.rssByPID[pid], nil
}

func TestLaunchdProbe_List_HappyPath(t *testing.T) {
	probe := &LaunchdProbe{
		Lister: fakeLister{out: []launchd.RunningService{
			{ID: "gemma-4", PID: 100, Port: 8082},
			{ID: "qwen3-1.7b", PID: 200, Port: 8083},
		}},
		Inspector: fakeInspector{rssByPID: map[int]int64{
			100: 5_000_000_000,
			200: 2_200_000_000,
		}},
		PlistDir: "/fake",
	}

	got, err := probe.List(context.Background())
	if err != nil {
		t.Fatalf("List error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d runs, want 2", len(got))
	}
	if got[0].ID != "gemma-4" || got[0].PID != 100 || got[0].RSS != 5_000_000_000 {
		t.Errorf("Run[0] = %+v, want gemma-4/100/5GB", got[0])
	}
	if got[1].ID != "qwen3-1.7b" || got[1].PID != 200 || got[1].RSS != 2_200_000_000 {
		t.Errorf("Run[1] = %+v, want qwen3-1.7b/200/2.2GB", got[1])
	}
}

func TestLaunchdProbe_List_ListerError(t *testing.T) {
	probe := &LaunchdProbe{
		Lister:    fakeLister{err: errors.New("boom")},
		Inspector: fakeInspector{},
	}
	_, err := probe.List(context.Background())
	if err == nil {
		t.Fatal("expected error from List, got nil")
	}
}

func TestLaunchdProbe_List_RSSErrorSkipsEntry(t *testing.T) {
	probe := &LaunchdProbe{
		Lister: fakeLister{out: []launchd.RunningService{
			{ID: "good", PID: 100, Port: 8082},
			{ID: "bad", PID: 200, Port: 8083},
		}},
		Inspector: fakeInspector{
			rssByPID: map[int]int64{100: 5_000_000_000},
			errByPID: map[int]error{200: errors.New("ps failed")},
		},
	}
	got, err := probe.List(context.Background())
	if err != nil {
		t.Fatalf("List error: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d runs, want 1 (bad PID skipped)", len(got))
	}
	if got[0].ID != "good" {
		t.Errorf("kept %q, want good", got[0].ID)
	}
}
```

- [ ] **Step 2: Run test, verify it fails**

Run: `go test ./internal/safety/ -run TestLaunchdProbe -v`
Expected: FAIL — symbols undefined.

- [ ] **Step 3: Implement**

```go
// internal/safety/running.go

package safety

import (
	"context"

	"github.com/gregmundy/llamactl/internal/launchd"
)

// Run is one currently-loaded llama-server (launchd label
// com.llamactl.<id>) with its kernel-reported RSS at probe time.
type Run struct {
	ID  string
	PID int
	RSS int64 // bytes
}

// RunningSetProbe enumerates current llamactl-managed serves.
type RunningSetProbe interface {
	List(ctx context.Context) ([]Run, error)
}

// LaunchdLister is the seam over launchd.ListRunningServices.
// Local interface (Go structural typing) keeps the dep narrow.
type LaunchdLister interface {
	ListRunningServices(dir string) ([]launchd.RunningService, error)
}

// ProcInspector is the seam over proc.Inspector.RSS.
type ProcInspector interface {
	RSS(pid int) (int64, error)
}

// LaunchdProbe is the production adapter. PlistDir is typically
// ~/Library/LaunchAgents; Lister and Inspector are real adapters
// in production and fakes in tests.
type LaunchdProbe struct {
	Lister    LaunchdLister
	Inspector ProcInspector
	PlistDir  string
}

// List enumerates running llamactl serves and samples each RSS.
// Entries whose RSS lookup fails are silently skipped — better to
// undercount than to refuse the gate over a transient ps error.
// A lister-level error is returned to the caller.
func (p *LaunchdProbe) List(ctx context.Context) ([]Run, error) {
	services, err := p.Lister.ListRunningServices(p.PlistDir)
	if err != nil {
		return nil, err
	}
	runs := make([]Run, 0, len(services))
	for _, svc := range services {
		rss, err := p.Inspector.RSS(svc.PID)
		if err != nil {
			continue // skip; don't fail the whole probe
		}
		runs = append(runs, Run{ID: svc.ID, PID: svc.PID, RSS: rss})
	}
	return runs, nil
}
```

Note: `launchd.RunningService` needs to have `PID` populated. Check `internal/launchd/services_list.go` — if the existing struct does not carry PID, this task expands to add it. The telemetry poller in v1.6.0 looks PID up separately via `launchd.Service.Print(label)`. Confirm with:

```
grep -n "type RunningService" internal/launchd/services_list.go
```

If `RunningService` does not have a `PID` field, the implementer should:

1. Check whether `launchd.ListRunningServices` could trivially populate it (it parses plist contents but launchd-state lookup of PID requires `launchctl print`).
2. If non-trivial, change `LaunchdProbe` to take a `PIDResolver` (matching telemetry's pattern) and resolve PID per label.

For this plan, assume the PIDResolver path is needed and adjust:

```go
// Updated LaunchdProbe (if PID is not on RunningService)

type PIDResolver interface {
	Print(ctx context.Context, label string) (launchd.ServiceInfo, error)
}

type LaunchdProbe struct {
	Lister    LaunchdLister
	Resolver  PIDResolver
	Inspector ProcInspector
	PlistDir  string
}

func (p *LaunchdProbe) List(ctx context.Context) ([]Run, error) {
	services, err := p.Lister.ListRunningServices(p.PlistDir)
	if err != nil {
		return nil, err
	}
	runs := make([]Run, 0, len(services))
	for _, svc := range services {
		label := "com.llamactl." + svc.ID
		info, err := p.Resolver.Print(ctx, label)
		if err != nil || info.PID <= 0 {
			continue
		}
		rss, err := p.Inspector.RSS(info.PID)
		if err != nil {
			continue
		}
		runs = append(runs, Run{ID: svc.ID, PID: info.PID, RSS: rss})
	}
	return runs, nil
}
```

The fakes in the test grow to include a `fakeResolver`. Update before running tests.

- [ ] **Step 4: Run tests, verify pass**

Run: `go test ./internal/safety/ -race -v`
Expected: PASS.

- [ ] **Step 5: gofmt + vet**

Run: `gofmt -l internal/safety/ && go vet ./internal/safety/...`
Expected: no output.

- [ ] **Step 6: Commit**

```bash
git add internal/safety/running.go internal/safety/running_test.go
git commit -m "$(cat <<'EOF'
feat(safety): LaunchdProbe enumerates running serves with RSS

Reuses launchd.ListRunningServices + proc.Inspector.RSS. RSS
lookup errors silently skip an entry; lister errors propagate.

Co-Authored-By: Claude Opus 4.7 (1M context) <noreply@anthropic.com>
EOF
)"
```

---

## Task 5: `Decision` type + `CheckAdd`

**Files:**
- Create: `internal/safety/gate.go`
- Create: `internal/safety/gate_test.go`

- [ ] **Step 1: Write the failing test**

```go
// internal/safety/gate_test.go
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
}
```

- [ ] **Step 2: Run test, verify it fails**

Run: `go test ./internal/safety/ -run TestCheckAdd -v`
Expected: FAIL — undefined symbols.

- [ ] **Step 3: Implement**

```go
// internal/safety/gate.go

package safety

import "fmt"

// Decision is the result of CheckServe or CheckAdd.
//
// Semantics:
//
//   - Allow=true,  Reason="":  happy path. Caller proceeds silently.
//   - Allow=true,  Reason!="": Force overrode a refusal. Caller prints
//     Reason to stderr and proceeds.
//   - Allow=false, Reason!="": gate refused. Caller returns ErrUserError
//     wrapping Reason + "\n" + Suggestion.
type Decision struct {
	Allow      bool
	Reason     string
	Suggestion string
}

// AddRequest is the input to CheckAdd.
type AddRequest struct {
	Filename      string // for error message
	DestDir       string // dir whose FreeBytes we measure
	FileSize      int64
	HeadroomBytes int64 // typically 1 GiB
	Force         bool
}

// CheckAdd runs the storage gate. Refuses when FileSize + headroom
// exceeds free disk space.
func CheckAdd(p DiskProbe, req AddRequest) Decision {
	free, err := p.FreeBytes(req.DestDir)
	if err != nil {
		reason := fmt.Sprintf("could not check disk space for %s: %v", req.DestDir, err)
		return decide(req.Force, reason, "free disk space or pass --force.")
	}
	margin := free - req.FileSize - req.HeadroomBytes
	if margin >= 0 {
		return Decision{Allow: true}
	}
	reason := formatAddReason(req.Filename, req.DestDir, req.FileSize, free, req.HeadroomBytes)
	return decide(req.Force, reason, "free up space or pass --force.")
}

// decide encodes the Force semantics: refused (Allow=false) absent
// Force; warned-but-allowed (Allow=true, Reason preserved) under Force.
func decide(force bool, reason, suggestion string) Decision {
	if force {
		return Decision{Allow: true, Reason: reason, Suggestion: suggestion}
	}
	return Decision{Allow: false, Reason: reason, Suggestion: suggestion}
}
```

`formatAddReason` is defined in Task 7. For now, stub it so the tests compile:

```go
// internal/safety/gate.go (temporary stub at end of file — replaced in Task 7)

func formatAddReason(filename, destDir string, fileSize, free, headroom int64) string {
	shortfall := fileSize + headroom - free
	return fmt.Sprintf("downloading %s would leave only %d bytes free (shortfall %d bytes, headroom %d bytes)",
		filename, free-fileSize, shortfall, headroom)
}
```

- [ ] **Step 4: Run tests, verify pass**

Run: `go test ./internal/safety/ -race -v`
Expected: PASS.

- [ ] **Step 5: gofmt + vet**

Run: `gofmt -l internal/safety/ && go vet ./internal/safety/...`
Expected: no output.

- [ ] **Step 6: Commit**

```bash
git add internal/safety/gate.go internal/safety/gate_test.go
git commit -m "$(cat <<'EOF'
feat(safety): Decision type + CheckAdd

Storage gate. Refuses when file_size + headroom > free disk.
--force overrides while preserving the Reason for stderr.

Co-Authored-By: Claude Opus 4.7 (1M context) <noreply@anthropic.com>
EOF
)"
```

---

## Task 6: `CheckServe`

**Files:**
- Modify: `internal/safety/gate.go`
- Modify: `internal/safety/gate_test.go`

- [ ] **Step 1: Add the failing tests**

Append to `internal/safety/gate_test.go`:

```go
type fakeRunning struct {
	runs []Run
	err  error
}

func (f fakeRunning) List(ctx context.Context) ([]Run, error) { return f.runs, f.err }

func mkServeReq(file int64, ctx int, force bool, mem, reserve int64) ServeRequest {
	return ServeRequest{
		ModelID:       "test-model",
		FileSize:      file,
		Arch:          "",
		Ctx:           ctx,
		Memsize:       mem,
		ReserveBytes:  reserve,
		Force:         force,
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
	r := fakeRunning{runs: []Run{
		{ID: "gemma-4", PID: 100, RSS: 5 * GiB},
		{ID: "qwen3-1.7b", PID: 200, RSS: int64(2.2 * float64(GiB))},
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
```

Add the missing import to `gate_test.go`:

```go
import "context"
```

- [ ] **Step 2: Run test, verify it fails**

Run: `go test ./internal/safety/ -run TestCheckServe -v`
Expected: FAIL — `CheckServe`, `ServeRequest`, fields undefined.

- [ ] **Step 3: Implement**

Append to `internal/safety/gate.go`:

```go
import "context"  // add to imports block

// ServeRequest is the input to CheckServe.
type ServeRequest struct {
	ModelID      string
	FileSize     int64
	Arch         models.Arch  // currently unused, see LoadEstimate
	Ctx          int
	Memsize      int64        // physical RAM
	ReserveBytes int64        // OS reserve override; pass DefaultReserveBytes for default
	Force        bool
}

// CheckServe runs the memory gate. Refuses when sum(running RSS) +
// LoadEstimate(this) > MemoryBudget(memsize, reserve).
func CheckServe(ctx context.Context, p RunningSetProbe, req ServeRequest) Decision {
	budget := MemoryBudget(req.Memsize, req.ReserveBytes)
	est := LoadEstimate(req.FileSize, req.Arch, req.Ctx)

	runs, err := p.List(ctx)
	if err != nil {
		reason := fmt.Sprintf("could not enumerate running serves: %v", err)
		return decide(req.Force, reason, "fix the launchctl error or pass --force.")
	}
	var used int64
	for _, r := range runs {
		used += r.RSS
	}
	if used+est <= budget {
		return Decision{Allow: true}
	}
	reason := formatServeReason(req.ModelID, budget, used, est, req.Memsize, req.ReserveBytes, req.Ctx, req.FileSize, runs)
	suggestion := "stop a running model with `llamactl stop <id>`, lower --ctx,\nor pass --force to override (you've been warned)."
	if len(runs) == 0 {
		suggestion = "try a smaller quant (`llamactl fit " + req.ModelID + "`), lower --ctx,\nor pass --force."
	}
	return decide(req.Force, reason, suggestion)
}
```

Also `gate.go` needs to import `"github.com/gregmundy/llamactl/internal/models"` for the `Arch` field type. Stub `formatServeReason` for now (Task 7 replaces it):

```go
// stub — replaced in Task 7
func formatServeReason(modelID string, budget, used, est, mem, reserve int64, ctx int, fileSize int64, runs []Run) string {
	over := used + est - budget
	runList := ""
	for _, r := range runs {
		runList += " " + r.ID
	}
	return fmt.Sprintf("serving %s would exceed your memory budget by %d bytes (running set:%s)",
		modelID, over, runList)
}
```

- [ ] **Step 4: Run tests, verify pass**

Run: `go test ./internal/safety/ -race -v`
Expected: PASS — all `CheckServe` cases plus prior tests.

- [ ] **Step 5: gofmt + vet**

Run: `gofmt -l internal/safety/ && go vet ./internal/safety/...`
Expected: no output.

- [ ] **Step 6: Commit**

```bash
git add internal/safety/gate.go internal/safety/gate_test.go
git commit -m "$(cat <<'EOF'
feat(safety): CheckServe memory gate

Sum(running RSS) + LoadEstimate vs MemoryBudget. Probe-error
fails closed. --force preserves Reason for stderr warning.

Co-Authored-By: Claude Opus 4.7 (1M context) <noreply@anthropic.com>
EOF
)"
```

---

## Task 7: `Reason` and `Suggestion` formatters

Replace the temporary `formatAddReason` and `formatServeReason` stubs with the user-facing diagnostic blocks from spec §6, plus add `formatFitWarning`.

**Files:**
- Create: `internal/safety/format.go`
- Create: `internal/safety/format_test.go`
- Modify: `internal/safety/gate.go` (remove the two stubs)

- [ ] **Step 1: Write the failing test**

```go
// internal/safety/format_test.go
package safety

import (
	"strings"
	"testing"
)

func TestFormatServeReason_RunningSet(t *testing.T) {
	runs := []Run{
		{ID: "gemma-4-e4b-it", RSS: 5 * GiB},
		{ID: "qwen3-1.7b", RSS: int64(2.2 * float64(GiB))},
	}
	got := formatServeReason(
		"qwen3.6-35b-a3b",
		18*GiB,                       // budget
		int64(7.2*float64(GiB)),      // used
		int64(37.8*float64(GiB)),     // est
		24*GiB,                       // memsize
		6*GiB,                        // reserve
		32768,                        // ctx
		21*GiB,                       // fileSize
		runs,
	)
	// Must include the section headers, each entry by name, and the over-by line.
	for _, want := range []string{
		"would exceed your memory budget",
		"budget", "in use", "this model", "total", "over by",
		"gemma-4-e4b-it", "qwen3-1.7b",
		"24.0 GiB physical", "ctx=32768",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("formatServeReason missing %q\n---\n%s\n---", want, got)
		}
	}
}

func TestFormatServeReason_Solo(t *testing.T) {
	got := formatServeReason(
		"qwen3.6-35b-a3b",
		18*GiB, 0,
		int64(37.8*float64(GiB)),
		24*GiB, 6*GiB, 32768, 21*GiB,
		nil, // no running set
	)
	if !strings.Contains(got, "0 B") {
		t.Errorf("expected '0 B' for empty in-use line; got:\n%s", got)
	}
	for _, banned := range []string{"gemma", "qwen3-1.7b"} {
		if strings.Contains(got, banned) {
			t.Errorf("solo Reason should not name any running model: %q in:\n%s", banned, got)
		}
	}
}

func TestFormatAddReason(t *testing.T) {
	got := formatAddReason("Qwen3.6-35B-A3B-UD-Q4_K_M.gguf",
		"/Users/greg/.local/share/llama-models", 21*GiB, int64(18.3*float64(GiB)), 1*GiB)
	for _, want := range []string{
		"would exceed available disk space",
		"download", "free", "headroom", "shortfall",
		"Qwen3.6-35B-A3B-UD-Q4_K_M.gguf",
		"/Users/greg/.local/share/llama-models",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("formatAddReason missing %q\n---\n%s\n---", want, got)
		}
	}
}

func TestFormatFitWarning(t *testing.T) {
	runs := []Run{
		{ID: "gemma-4-e4b-it", RSS: 5 * GiB},
		{ID: "qwen3-1.7b", RSS: int64(2.2 * float64(GiB))},
	}
	got := FormatFitWarning(18*GiB, int64(7.2*float64(GiB)), int64(8.3*float64(GiB)), runs)
	for _, want := range []string{
		"warning",
		"would NOT start",
		"budget", "in use", "this model", "over by",
		"stop a running model",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("FormatFitWarning missing %q\n---\n%s\n---", want, got)
		}
	}
}
```

- [ ] **Step 2: Run test, verify it fails**

Run: `go test ./internal/safety/ -run TestFormat -v`
Expected: FAIL — symbols undefined or stub output mismatches asserted substrings.

- [ ] **Step 3: Implement**

```go
// internal/safety/format.go

package safety

import (
	"fmt"
	"sort"
	"strings"
)

// humanGiB renders bytes as e.g. "18.0 GiB" (one decimal place).
// 0 bytes is "0 B" so the in-use line reads naturally when no
// models are running.
func humanGiB(b int64) string {
	if b == 0 {
		return "0 B"
	}
	const GiB = float64(int64(1) << 30)
	return fmt.Sprintf("%.1f GiB", float64(b)/GiB)
}

func formatServeReason(modelID string, budget, used, est, mem, reserve int64, ctx int, fileSize int64, runs []Run) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "llamactl: serving %s would exceed your memory budget.\n\n", modelID)
	fmt.Fprintf(&sb, "  budget     %9s  (min of %s − %s reserve, %s × 0.85)\n",
		humanGiB(budget), humanGiB(mem), humanGiB(reserve), humanGiB(mem))
	if len(runs) == 0 {
		fmt.Fprintf(&sb, "  in use     %9s\n", "0 B")
	} else {
		sorted := append([]Run(nil), runs...)
		sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].RSS > sorted[j].RSS })
		parts := make([]string, 0, len(sorted))
		for _, r := range sorted {
			parts = append(parts, fmt.Sprintf("%s: %s", r.ID, humanGiB(r.RSS)))
		}
		fmt.Fprintf(&sb, "  in use     %9s  (%s)\n", humanGiB(used), strings.Join(parts, ", "))
	}
	fmt.Fprintf(&sb, "  this model %9s  (%s × %.1f at ctx=%d)\n",
		humanGiB(est), humanGiB(fileSize), float64(est)/float64(fileSize), ctx)
	fmt.Fprintln(&sb, "  ─────────")
	fmt.Fprintf(&sb, "  total      %9s  → over by %s\n", humanGiB(used+est), humanGiB(used+est-budget))
	return sb.String()
}

func formatAddReason(filename, destDir string, fileSize, free, headroom int64) string {
	shortfall := fileSize + headroom - free
	var sb strings.Builder
	fmt.Fprintf(&sb, "llamactl: downloading %s would exceed available disk space.\n\n", filename)
	fmt.Fprintf(&sb, "  download   %9s\n", humanGiB(fileSize))
	fmt.Fprintf(&sb, "  free       %9s  (on %s)\n", humanGiB(free), destDir)
	fmt.Fprintf(&sb, "  headroom   %9s\n", humanGiB(headroom))
	fmt.Fprintln(&sb, "  ─────────")
	fmt.Fprintf(&sb, "  shortfall  %9s\n", humanGiB(shortfall))
	return sb.String()
}

// FormatFitWarning is exported because internal/cli/fit.go writes it
// directly to stderr (the warning is not gated through a Decision).
func FormatFitWarning(budget, used, est int64, runs []Run) string {
	over := used + est - budget
	var sb strings.Builder
	fmt.Fprintln(&sb, "warning: this would NOT start with your current running set")
	fmt.Fprintf(&sb, "  budget %s, in use %s, this model %s → over by %s\n",
		humanGiB(budget), humanGiB(used), humanGiB(est), humanGiB(over))
	fmt.Fprintln(&sb, "  stop a running model or use a smaller quant")
	return sb.String()
}
```

Now remove the two stubs from `gate.go` (the `formatAddReason` and `formatServeReason` definitions added in Tasks 5 and 6).

- [ ] **Step 4: Run tests, verify pass**

Run: `go test ./internal/safety/ -race -v`
Expected: PASS — all package tests.

- [ ] **Step 5: gofmt + vet**

Run: `gofmt -l internal/safety/ && go vet ./internal/safety/...`
Expected: no output.

- [ ] **Step 6: Commit**

```bash
git add internal/safety/format.go internal/safety/format_test.go internal/safety/gate.go
git commit -m "$(cat <<'EOF'
feat(safety): user-facing diagnostic formatters

Spec §6 blocks for serve / add / fit. Sorts running-set by RSS
desc so the heaviest entry is named first. Replaces the
temporary stubs in gate.go.

Co-Authored-By: Claude Opus 4.7 (1M context) <noreply@anthropic.com>
EOF
)"
```

---

## Task 8: Config keys `memory_reserve_gib` + `storage_headroom_gib`

**Files:**
- Modify: `internal/config/config.go`
- Modify: `internal/config/config_test.go`
- Modify: `internal/cli/config.go` (validation)
- Modify: `internal/cli/config_test.go`

- [ ] **Step 1: Read the existing config struct**

```bash
grep -n "type Config" internal/config/config.go
```

Find the field order; the new keys go at the end. Add the YAML tags exactly:

- `MemoryReserveGiB  int  \`yaml:"memory_reserve_gib"\``
- `StorageHeadroomGiB int \`yaml:"storage_headroom_gib"\``

- [ ] **Step 2: Write the failing test**

Add to `internal/config/config_test.go`:

```go
func TestConfig_NewKeysDefaults(t *testing.T) {
	// Unset keys must zero-value (caller substitutes defaults).
	cfg := Config{}
	if cfg.MemoryReserveGiB != 0 {
		t.Errorf("MemoryReserveGiB default = %d, want 0 (zero means caller picks default)", cfg.MemoryReserveGiB)
	}
	if cfg.StorageHeadroomGiB != 0 {
		t.Errorf("StorageHeadroomGiB default = %d, want 0", cfg.StorageHeadroomGiB)
	}
}

func TestConfig_NewKeysRoundTrip(t *testing.T) {
	// Save → Load preserves the values.
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	in := Config{MemoryReserveGiB: 4, StorageHeadroomGiB: 2}
	if err := Save(path, in); err != nil {
		t.Fatalf("Save: %v", err)
	}
	out, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if out.MemoryReserveGiB != 4 {
		t.Errorf("MemoryReserveGiB roundtrip = %d, want 4", out.MemoryReserveGiB)
	}
	if out.StorageHeadroomGiB != 2 {
		t.Errorf("StorageHeadroomGiB roundtrip = %d, want 2", out.StorageHeadroomGiB)
	}
}
```

Add to `internal/cli/config_test.go`:

```go
func TestConfigSet_MemoryReserveGiB_Validation(t *testing.T) {
	cases := []struct {
		val     string
		wantErr bool
	}{
		{"0", false},
		{"6", false},
		{"64", false},
		{"-1", true},
		{"65", true},
		{"not-a-number", true},
	}
	for _, tc := range cases {
		t.Run(tc.val, func(t *testing.T) {
			d := newTestDeps(t)
			err := runConfigSet(d, []string{"memory_reserve_gib", tc.val})
			if (err != nil) != tc.wantErr {
				t.Errorf("set memory_reserve_gib %q: err=%v, wantErr=%v", tc.val, err, tc.wantErr)
			}
		})
	}
}

func TestConfigSet_StorageHeadroomGiB_Validation(t *testing.T) {
	// Same matrix as above.
	cases := []struct {
		val     string
		wantErr bool
	}{
		{"0", false},
		{"1", false},
		{"64", false},
		{"-1", true},
		{"65", true},
		{"x", true},
	}
	for _, tc := range cases {
		t.Run(tc.val, func(t *testing.T) {
			d := newTestDeps(t)
			err := runConfigSet(d, []string{"storage_headroom_gib", tc.val})
			if (err != nil) != tc.wantErr {
				t.Errorf("set storage_headroom_gib %q: err=%v, wantErr=%v", tc.val, err, tc.wantErr)
			}
		})
	}
}
```

(`newTestDeps` and `runConfigSet` already exist in the test file from prior tasks — reuse them. If `newTestDeps` is not the helper name, grep the existing tests for the local pattern.)

- [ ] **Step 3: Run tests, verify they fail**

Run: `go test ./internal/config/ ./internal/cli/ -run "TestConfig_NewKeys|TestConfigSet_MemoryReserve|TestConfigSet_StorageHeadroom" -v`
Expected: FAIL — fields/keys undefined.

- [ ] **Step 4: Implement**

Edit `internal/config/config.go` — append fields to the `Config` struct:

```go
type Config struct {
	// ... existing fields ...

	MemoryReserveGiB   int `yaml:"memory_reserve_gib,omitempty"`
	StorageHeadroomGiB int `yaml:"storage_headroom_gib,omitempty"`
}
```

Edit `internal/cli/config.go` — extend `runConfigSet` (or whichever the dispatch function is). Find the existing switch on the key name and add cases:

```go
case "memory_reserve_gib":
	n, err := strconv.Atoi(value)
	if err != nil {
		return fmt.Errorf("%w: memory_reserve_gib must be an integer", ErrUserError)
	}
	if n < 0 || n > 64 {
		return fmt.Errorf("%w: memory_reserve_gib must be 0..64", ErrUserError)
	}
	cfg.MemoryReserveGiB = n

case "storage_headroom_gib":
	n, err := strconv.Atoi(value)
	if err != nil {
		return fmt.Errorf("%w: storage_headroom_gib must be an integer", ErrUserError)
	}
	if n < 0 || n > 64 {
		return fmt.Errorf("%w: storage_headroom_gib must be 0..64", ErrUserError)
	}
	cfg.StorageHeadroomGiB = n
```

Also add `memory_reserve_gib` and `storage_headroom_gib` to the `config list` output so `llamactl config list` shows the current values. Grep for where the existing keys are listed and follow the pattern.

- [ ] **Step 5: Run tests, verify pass**

Run: `go test ./internal/config/ ./internal/cli/ -race -v`
Expected: PASS.

- [ ] **Step 6: gofmt + vet**

Run: `gofmt -l . && go vet ./...`
Expected: no output.

- [ ] **Step 7: Commit**

```bash
git add internal/config/ internal/cli/config.go internal/cli/config_test.go
git commit -m "$(cat <<'EOF'
feat(config): memory_reserve_gib + storage_headroom_gib

Two optional knobs (range 0..64 GiB each) for tuning safety
gate thresholds. Zero/omitted falls back to defaults at the
gate call site.

Co-Authored-By: Claude Opus 4.7 (1M context) <noreply@anthropic.com>
EOF
)"
```

---

## Task 9: Deps wiring + main.go construction

**Files:**
- Modify: `internal/cli/deps.go`
- Modify: `internal/cli/fakes_test.go`
- Modify: `cmd/llamactl/main.go`

- [ ] **Step 1: Inspect the existing fakes_test.go to know the pattern**

```bash
grep -n "fakeProcInspector\|fakeLaunchdService\|fakeHardware" internal/cli/fakes_test.go | head
```

This shows the local convention for fake names and method shape.

- [ ] **Step 2: Add the imports + new types to deps.go**

Edit `internal/cli/deps.go`:

```go
import (
	// ... existing imports ...
	"github.com/gregmundy/llamactl/internal/safety"
)
```

Append to the file:

```go
// SafetyRunningSetProbe is the cli-layer alias for safety.RunningSetProbe,
// kept local so future signature changes don't ripple through callers.
type SafetyRunningSetProbe = safety.RunningSetProbe

// SafetyDiskProbe is the cli-layer alias for safety.DiskProbe.
type SafetyDiskProbe = safety.DiskProbe
```

In the `Deps` struct, add two fields next to `ProcInspector`:

```go
RunningSetProbe SafetyRunningSetProbe
DiskProbe       SafetyDiskProbe
```

- [ ] **Step 3: Add fakes to fakes_test.go**

Append:

```go
type fakeRunningSetProbe struct {
	runs []safety.Run
	err  error
}

func (f *fakeRunningSetProbe) List(ctx context.Context) ([]safety.Run, error) {
	return f.runs, f.err
}

type fakeDiskProbe struct {
	free int64
	err  error
}

func (f *fakeDiskProbe) FreeBytes(dir string) (int64, error) { return f.free, f.err }
```

If `fakes_test.go` does not yet import `"github.com/gregmundy/llamactl/internal/safety"` or `"context"`, add them.

- [ ] **Step 4: Wire the production adapters in main.go**

Edit `cmd/llamactl/main.go`. Find the existing Deps construction (search for `Deps{`). Add:

```go
deps := &cli.Deps{
	// ... existing fields ...

	RunningSetProbe: &safety.LaunchdProbe{
		Lister:    launchd.LaunchdLister{},   // exists from v1.6.0 — verify with grep
		Resolver:  &launchd.Service{Runner: run, UID: os.Getuid()},
		Inspector: &proc.Inspector{Runner: run},
		PlistDir:  launchAgentsDir,
	},
	DiskProbe: safety.StatfsProbe{},
}
```

Add import: `"github.com/gregmundy/llamactl/internal/safety"`.

**Verification:** confirm `launchd.LaunchdLister` exists:

```bash
grep -n "type LaunchdLister" internal/launchd/*.go
```

If it does not exist (telemetry's `LaunchdLister` may be package-private to `internal/telemetry/`), promote it: add a `LaunchdLister` struct to `internal/launchd/services_list.go` with the same `ListRunningServices` method, and update telemetry's `Poller.Lister` field to use the now-public type (or leave the duplicate — they implement the same structural interface). Promotion is the cleaner path.

- [ ] **Step 5: Run all package tests**

Run: `go test ./... -race`
Expected: PASS. No existing tests should break — the new Deps fields are additive.

- [ ] **Step 6: gofmt + vet**

Run: `gofmt -l . && go vet ./...`
Expected: no output.

- [ ] **Step 7: Commit**

```bash
git add internal/cli/deps.go internal/cli/fakes_test.go cmd/llamactl/main.go internal/launchd/
git commit -m "$(cat <<'EOF'
feat(cli): wire RunningSetProbe + DiskProbe into Deps

Adds production adapters in main.go (LaunchdProbe + StatfsProbe)
and test fakes. Additive — no existing signatures change.

Co-Authored-By: Claude Opus 4.7 (1M context) <noreply@anthropic.com>
EOF
)"
```

---

## Task 10: Plumb the storage gate into `add`

**Files:**
- Modify: `internal/cli/add.go`
- Modify: `internal/cli/add_test.go`

- [ ] **Step 1: Write the failing tests**

Append to `internal/cli/add_test.go`:

```go
func TestAdd_StorageGate_Blocks(t *testing.T) {
	d := newTestDepsForAdd(t)              // existing helper; see add_test.go
	d.DiskProbe = &fakeDiskProbe{free: 1 * (1 << 30)} // 1 GiB free
	// existing HFClient fake already returns totalSize=10 GiB for the
	// test repo; check the helper. If not, set it.
	err := runAddHFPath(context.Background(), d, "fake/Test-GGUF", "Q4_K_M")
	if err == nil {
		t.Fatal("expected gate to refuse, got nil error")
	}
	if !errors.Is(err, ErrUserError) {
		t.Errorf("expected ErrUserError, got %v", err)
	}
	if !strings.Contains(err.Error(), "would exceed available disk space") {
		t.Errorf("error missing gate diagnostic: %v", err)
	}
}

func TestAdd_StorageGate_ForceProceeds(t *testing.T) {
	d := newTestDepsForAdd(t)
	d.DiskProbe = &fakeDiskProbe{free: 1 * (1 << 30)}
	// new path: a --force flag forwarded via the cobra cmd. Test the
	// underlying function rather than the cobra surface — pass force=true.
	err := runAddHFPathForce(context.Background(), d, "fake/Test-GGUF", "Q4_K_M", true)
	if err != nil {
		t.Errorf("Force should bypass gate, got: %v", err)
	}
}

func TestAdd_StorageGate_PlentyFree_Allows(t *testing.T) {
	d := newTestDepsForAdd(t)
	d.DiskProbe = &fakeDiskProbe{free: 100 * (1 << 30)}
	err := runAddHFPath(context.Background(), d, "fake/Test-GGUF", "Q4_K_M")
	if err != nil {
		t.Errorf("plenty of disk; expected no gate error: %v", err)
	}
}
```

- [ ] **Step 2: Run tests, verify they fail**

Run: `go test ./internal/cli/ -run TestAdd_StorageGate -v`
Expected: FAIL — symbols undefined, gate not wired.

- [ ] **Step 3: Implement**

Edit `internal/cli/add.go`. Find the cobra flag registration and add `--force`:

```go
var forceFlag bool
// ... existing flags ...
cmd.Flags().BoolVar(&forceFlag, "force", false, "bypass the storage gate (you've been warned)")
```

Pass `forceFlag` through the call chain into both `runAddPreferred` and `runAddHFPath`. New signatures:

```go
func runAddPreferred(ctx context.Context, d *Deps, id, quantOverride string, targetCtx int, force bool) error
func runAddHFPath(ctx context.Context, d *Deps, repoID, quantOverride string) error          // keep for back-compat
func runAddHFPathForce(ctx context.Context, d *Deps, repoID, quantOverride string, force bool) error
```

Simpler approach: collapse to a single `force` parameter on the existing functions. The plan's listed signatures are illustrative — choose the lower-churn change.

In `finishAdd` (the convergence point identified in CLI add.go:123), after `findQuantFile` returns `totalSize` and before `Downloader.Get`:

```go
// Ensure destDir exists so statfs works.
if err := os.MkdirAll(destDir, 0o755); err != nil {
	return fmt.Errorf("mkdir %s: %w", destDir, err)
}

headroomGiB := 1
if d.Config != nil && d.Config.StorageHeadroomGiB > 0 {
	headroomGiB = d.Config.StorageHeadroomGiB
}
decision := safety.CheckAdd(d.DiskProbe, safety.AddRequest{
	Filename:      file,
	DestDir:       destDir,
	FileSize:      totalSize,
	HeadroomBytes: int64(headroomGiB) << 30,
	Force:         force,
})
if !decision.Allow {
	return fmt.Errorf("%w: %s\n%s", ErrUserError, decision.Reason, decision.Suggestion)
}
if decision.Allow && decision.Reason != "" {
	// --force path: warn but proceed.
	fmt.Fprintln(d.Stderr, decision.Reason)
}
```

Add import: `"github.com/gregmundy/llamactl/internal/safety"`.

- [ ] **Step 4: Run tests, verify pass**

Run: `go test ./internal/cli/ -race -run TestAdd -v`
Expected: PASS — new gate cases plus existing ones.

- [ ] **Step 5: gofmt + vet**

Run: `gofmt -l . && go vet ./...`
Expected: no output.

- [ ] **Step 6: Commit**

```bash
git add internal/cli/add.go internal/cli/add_test.go
git commit -m "$(cat <<'EOF'
feat(add): storage gate + --force

Refuses downloads whose totalSize + 1 GiB headroom exceeds free
disk space on the destination dir. --force overrides and emits
the diagnostic to stderr.

Co-Authored-By: Claude Opus 4.7 (1M context) <noreply@anthropic.com>
EOF
)"
```

---

## Task 11: Plumb the memory gate into `serve`

**Files:**
- Modify: `internal/cli/serve.go`
- Modify: `internal/cli/serve_test.go`

- [ ] **Step 1: Write the failing tests**

Append to `internal/cli/serve_test.go`:

```go
func TestServe_MemoryGate_Blocks(t *testing.T) {
	d := newTestDepsForServe(t) // existing helper
	d.RunningSetProbe = &fakeRunningSetProbe{}
	d.HardwareDetector = &fakeHW{memsize: 8 * (1 << 30)} // 8 GiB
	// Existing test model file is large enough that 8 GiB budget refuses it.
	// If not, fixture-set the model size — see helper to inject.
	err := runServe(context.Background(), d, "test-large", "test-large", 0, "chat", false, "")
	if err == nil {
		t.Fatal("expected gate to refuse")
	}
	if !errors.Is(err, ErrUserError) {
		t.Errorf("want ErrUserError, got %v", err)
	}
	if !strings.Contains(err.Error(), "would exceed your memory budget") {
		t.Errorf("missing diagnostic: %v", err)
	}
}

func TestServe_MemoryGate_ForceProceeds(t *testing.T) {
	d := newTestDepsForServe(t)
	d.RunningSetProbe = &fakeRunningSetProbe{}
	d.HardwareDetector = &fakeHW{memsize: 8 * (1 << 30)}
	// Pass force=true into the under-the-hood function (test the seam
	// not the cobra flag wiring).
	err := runServeForce(context.Background(), d, "test-large", "test-large", 0, "chat", false, "", true)
	if err != nil {
		// Acceptable failures: post-gate (no llama-server binary in test).
		// But the gate-specific error must not appear.
		if strings.Contains(err.Error(), "would exceed your memory budget") {
			t.Errorf("Force did not bypass gate: %v", err)
		}
	}
}

func TestServe_MemoryGate_AllowsWhenFits(t *testing.T) {
	d := newTestDepsForServe(t)
	d.RunningSetProbe = &fakeRunningSetProbe{}
	d.HardwareDetector = &fakeHW{memsize: 256 * (1 << 30)} // huge box
	err := runServe(context.Background(), d, "test-small", "test-small", 0, "chat", false, "")
	if err != nil && strings.Contains(err.Error(), "would exceed") {
		t.Errorf("256 GiB box; gate must not refuse: %v", err)
	}
}
```

- [ ] **Step 2: Run tests, verify they fail**

Run: `go test ./internal/cli/ -run TestServe_MemoryGate -v`
Expected: FAIL — gate not wired.

- [ ] **Step 3: Implement**

Edit `internal/cli/serve.go`. Add `--force` to the flag block:

```go
var forceFlag bool
cmd.Flags().BoolVar(&forceFlag, "force", false, "bypass the memory gate (you've been warned)")
```

Thread `forceFlag` into `runServe` (or via a new `runServeForce` wrapping the existing). In `runServe`, after metadata is resolved + the model file path is known + ctx is computed, but before the plist/exec branch:

```go
// existing code resolves modelPath, effectiveCtx, hw, meta
fileSize := int64(0)
if fi, err := os.Stat(modelPath); err == nil {
	fileSize = fi.Size()
}
reserve := safety.DefaultReserveBytes
if d.Config != nil && d.Config.MemoryReserveGiB > 0 {
	reserve = int64(d.Config.MemoryReserveGiB) << 30
}
decision := safety.CheckServe(ctx, d.RunningSetProbe, safety.ServeRequest{
	ModelID:      meta.ID,
	FileSize:     fileSize,
	Arch:         meta.Arch,
	Ctx:          effectiveCtx,
	Memsize:      hw.MemorySize,         // verify exact field name in internal/hardware
	ReserveBytes: reserve,
	Force:        force,
})
if !decision.Allow {
	return fmt.Errorf("%w: %s\n%s", ErrUserError, decision.Reason, decision.Suggestion)
}
if decision.Allow && decision.Reason != "" {
	fmt.Fprintln(d.Stderr, decision.Reason)
}
```

Confirm the `hardware.Info` field name:

```bash
grep -n "MemorySize\|Memsize\|MemBytes" internal/hardware/*.go | head
```

Use whichever the existing code uses.

Add import: `"github.com/gregmundy/llamactl/internal/safety"`.

- [ ] **Step 4: Run tests, verify pass**

Run: `go test ./internal/cli/ -race -run TestServe -v`
Expected: PASS.

- [ ] **Step 5: gofmt + vet**

Run: `gofmt -l . && go vet ./...`
Expected: no output.

- [ ] **Step 6: Commit**

```bash
git add internal/cli/serve.go internal/cli/serve_test.go
git commit -m "$(cat <<'EOF'
feat(serve): memory gate + --force

Refuses serves whose load estimate plus currently-running RSS
exceeds the memory budget. --force overrides and emits the
diagnostic to stderr.

Co-Authored-By: Claude Opus 4.7 (1M context) <noreply@anthropic.com>
EOF
)"
```

---

## Task 12: Plumb the advisory warning into `fit`

**Files:**
- Modify: `internal/cli/fit.go`
- Modify: `internal/cli/fit_test.go`

- [ ] **Step 1: Write the failing tests**

Append to `internal/cli/fit_test.go`:

```go
func TestFit_WarnsWhenRunningSetOverflows(t *testing.T) {
	d := newTestDepsForFit(t) // existing helper
	d.RunningSetProbe = &fakeRunningSetProbe{runs: []safety.Run{
		{ID: "gemma-4-e4b-it", RSS: 5 * (1 << 30)},
		{ID: "qwen3-1.7b", RSS: int64(2.2 * float64(1<<30))},
	}}
	d.HardwareDetector = &fakeHW{memsize: 24 * (1 << 30)}
	// Recommend will return some quant; size + multiplier must push over.
	// Use an existing test helper that pins the recommended quant size.
	stderr := &bytes.Buffer{}
	d.Stderr = stderr
	err := runFit(context.Background(), d, "qwen3-7b", false, 8192, 5, false)
	if err != nil {
		t.Fatalf("fit must not fail: %v", err)
	}
	if !strings.Contains(stderr.String(), "would NOT start") {
		t.Errorf("expected stderr warning, got: %q", stderr.String())
	}
}

func TestFit_QuietWhenNoRunning(t *testing.T) {
	d := newTestDepsForFit(t)
	d.RunningSetProbe = &fakeRunningSetProbe{} // empty
	stderr := &bytes.Buffer{}
	d.Stderr = stderr
	err := runFit(context.Background(), d, "qwen3-7b", false, 8192, 5, false)
	if err != nil {
		t.Fatalf("fit error: %v", err)
	}
	if strings.Contains(stderr.String(), "would NOT start") {
		t.Errorf("no warning expected when nothing is running; got: %q", stderr.String())
	}
}

func TestFit_QuietWhenProbeErrors(t *testing.T) {
	d := newTestDepsForFit(t)
	d.RunningSetProbe = &fakeRunningSetProbe{err: errors.New("launchctl boom")}
	stderr := &bytes.Buffer{}
	d.Stderr = stderr
	err := runFit(context.Background(), d, "qwen3-7b", false, 8192, 5, false)
	if err != nil {
		t.Fatalf("fit must not fail even on probe error: %v", err)
	}
	if strings.Contains(stderr.String(), "would NOT start") {
		t.Errorf("no warning expected on probe error; got: %q", stderr.String())
	}
}
```

- [ ] **Step 2: Run tests, verify they fail**

Run: `go test ./internal/cli/ -run TestFit_Warn -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

Edit `internal/cli/fit.go`. After the existing recommendation print (find `runFit` and the line that writes to `d.Stdout`), add:

```go
// Post-recommendation: probe running state and warn (don't refuse).
if d.RunningSetProbe == nil {
	return nil
}
runs, err := d.RunningSetProbe.List(ctx)
if err != nil || len(runs) == 0 {
	return nil
}
var used int64
for _, r := range runs {
	used += r.RSS
}
reserve := safety.DefaultReserveBytes
if d.Config != nil && d.Config.MemoryReserveGiB > 0 {
	reserve = int64(d.Config.MemoryReserveGiB) << 30
}
budget := safety.MemoryBudget(hw.MemorySize, reserve)
// recommendedSize comes from the existing computation — wire it from the
// row that won the recommendation. The fit code already has this value
// when it picks the winning quant; expose it as a local.
est := safety.LoadEstimate(recommendedSize, meta.Arch, ctxSize)
if used+est > budget {
	fmt.Fprint(d.Stderr, "\n"+safety.FormatFitWarning(budget, used, est, runs))
}
```

`recommendedSize` is the on-disk byte size of the recommended quant. The existing `fit` code computes this (it's the same value already displayed in the recommendation line). If it is not in a local, hoist it.

Add imports: `"github.com/gregmundy/llamactl/internal/safety"`.

- [ ] **Step 4: Run tests, verify pass**

Run: `go test ./internal/cli/ -race -run TestFit -v`
Expected: PASS.

- [ ] **Step 5: gofmt + vet**

Run: `gofmt -l . && go vet ./...`
Expected: no output.

- [ ] **Step 6: Commit**

```bash
git add internal/cli/fit.go internal/cli/fit_test.go
git commit -m "$(cat <<'EOF'
feat(fit): warn when running set would block the recommendation

Writes an advisory block to stderr when sum(running RSS) +
LoadEstimate(recommendation) > MemoryBudget. Stdout unchanged.
Probe errors and empty running sets stay quiet.

Co-Authored-By: Claude Opus 4.7 (1M context) <noreply@anthropic.com>
EOF
)"
```

---

## Task 13: MANUAL.md update

**Files:**
- Modify: `docs/MANUAL.md`

- [ ] **Step 1: Locate the version table + version stamp**

```bash
grep -n "v1.6.1\|version-table\|## Configuration" docs/MANUAL.md | head
```

- [ ] **Step 2: Update**

1. Bump the version stamp at the top of the file from `v1.6.1` to `v1.7.0`.
2. Add a row to the version table:

```
| v1.7.0 | 2026-05-DD | Pre-flight memory + storage gates on `serve` and `add`; `fit` advisory warning. `--force` to override. New config keys `memory_reserve_gib`, `storage_headroom_gib`. |
```

Replace `DD` with the actual release date.

3. Add a new subsection under `## Configuration` documenting the two new keys. Match the style of existing keys (key name, type, default, description, example `llamactl config set` invocation).

4. Add a new top-level section `## Safety gates` between existing sections (find a logical home — probably after the running-models section). One paragraph each on the memory gate, storage gate, fit warning, and `--force`. Show one example of a refusal diagnostic (copy from spec §6.1).

- [ ] **Step 3: Commit**

```bash
git add docs/MANUAL.md
git commit -m "$(cat <<'EOF'
docs(manual): v1.7.0 — safety gates section + version row

Co-Authored-By: Claude Opus 4.7 (1M context) <noreply@anthropic.com>
EOF
)"
```

---

## Task 14: Live smoke + release

This task is performed by the human, not an implementer subagent. It's listed here so the plan is complete.

- [ ] **Step 1: Merge to main**

```bash
git checkout main
git merge --no-ff safety-gates -m "Merge safety-gates: memory + storage gates (v1.7.0)"
```

- [ ] **Step 2: Local build + sanity**

```bash
go install ./cmd/llamactl
~/go/bin/llamactl --version    # should print "dev"
~/go/bin/llamactl doctor       # 15/15 still
```

- [ ] **Step 3: Live smoke checklist (from spec §9.5)**

Document each step's actual output by hand or in a scratch file. Required:

1. `llamactl serve <oversized-model>` → refusal diagnostic, exit 2.
2. `llamactl serve <oversized-model> --force` → proceeds, diagnostic on stderr.
3. Tighten free disk (e.g. via a large dummy file) then `llamactl add <repo> --quant <big>` → storage refusal.
4. With gemma + qwen3 already serving, `llamactl fit qwen3.6-35b-a3b` → stderr warning, stdout recommendation.
5. `llamactl doctor` → 15/15.

- [ ] **Step 4: Tag + push**

```bash
git tag -a v1.7.0 -m "v1.7.0: safety gates"
git push origin main
git push origin v1.7.0
```

- [ ] **Step 5: Watch CI**

```bash
gh run watch <release-run-id> --exit-status
gh run list --workflow=CI --limit 3   # confirm CI green too
```

- [ ] **Step 6: Verify brew upgrade**

```bash
brew update && time brew upgrade llamactl
/opt/homebrew/bin/llamactl --version    # should print v1.7.0
/opt/homebrew/bin/llamactl doctor       # 15/15
```

- [ ] **Step 7: Update project memory**

Update `~/.claude/projects/-Users-greg-Development-llamactl/memory/project_state.md` with what shipped + any new deferred concerns. Update `MEMORY.md` index pointer if needed.

---

## Self-review

(Run mentally before declaring the plan ready.)

1. **Spec coverage:**
   - §3.1 budget → Task 1 ✓
   - §3.2 estimate → Task 2 ✓
   - §3.3 running probe → Task 4 ✓
   - §3.4 disk probe → Task 3 ✓
   - §3.5 Decision/CheckAdd/CheckServe → Tasks 5, 6 ✓
   - §4 data flow → Tasks 10, 11, 12 ✓
   - §5 override → Tasks 10, 11 ✓
   - §6 error UX → Task 7 ✓
   - §7 error handling → covered in Tasks 5, 6 (probe-error fails closed) ✓
   - §8 config → Task 8 ✓
   - §9 testing → distributed across all tasks ✓
   - §10 compatibility → no breaking changes; additive ✓
   - §11 release → Task 14 ✓

2. **Placeholder scan:** None. Every step has code, command, or explicit instruction.

3. **Type consistency:** `Run`, `Decision`, `ServeRequest`, `AddRequest`, `RunningSetProbe`, `DiskProbe`, `LaunchdProbe`, `StatfsProbe`, `FormatFitWarning` (exported), `formatServeReason` / `formatAddReason` (unexported) — referenced consistently across tasks. `MemoryBudget` takes `(memsize, reserveBytes int64)` — used consistently in Tasks 1, 6, 11, 12. `LoadEstimate` takes `(fileSize int64, arch models.Arch, ctx int)` — used consistently.

4. **Unverified field names flagged:** `hw.MemorySize` (Task 11), `launchd.RunningService.PID` (Task 4) — both call out the verification step. The implementer is told to grep and adjust.

Plan is ready.
