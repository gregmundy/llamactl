# llamactl Safety Gates — Design Spec

**Status:** Approved 2026-05-25
**Ships as:** `v1.7.0`
**Branch:** `safety-gates`
**Covers:** pre-flight memory + storage gates on `llamactl serve` and `llamactl add`, plus an advisory warning on `llamactl fit`, to prevent users from running model combinations that exceed available RAM (macOS hangs / APFS corruption) or downloading GGUFs that exceed free disk space.

---

## 1. Goal

The user has twice rendered an Apple Silicon Mac unusable by running multi-model combinations that exceeded available memory. One incident required a full reinstall. The root cause:

- `llamactl list` shows GGUF file size on disk, but runtime footprint is larger (weights + KV cache + Metal driver + activations).
- `llamactl serve` accepts any model that exists on disk without checking whether it fits — alone or alongside other running serves.
- macOS does not aggressively OOM-kill processes. Instead it compresses memory, then swaps to disk, then thrashes. When swap fills the boot volume, APFS can wedge into an unrecoverable state.

This spec adds two pre-flight gates and one advisory warning:

1. **Memory gate on `serve`** — refuse to start a model whose estimated runtime footprint, plus currently-running serves' RSS, exceeds the system's safe memory budget. Override via `--force`.
2. **Storage gate on `add`** — refuse to start a download whose target file size exceeds free disk space minus a headroom buffer. Override via `--force`.
3. **`fit` warning** — `llamactl fit` continues to recommend the best quant as if the model would run solo, but emits a stderr warning when the current running-state would prevent the recommended model from starting.

Ships as `v1.7.0` — minor bump because behavior changes (new refusal path) but no breaking API.

Out of scope: hot model swap, automatic eviction of running models, GGUF conversion from safetensors, per-model memory recommendations, ctx-size auto-tuning.

---

## 2. Architecture overview

All gate logic lives in a new leaf package `internal/safety/`. Pure functions where possible (budget math, load estimation); the two I/O-bound primitives (running-set probe, disk-free probe) are interfaces with production adapters.

```
internal/safety/                  NEW package
├── budget.go      Pure. MemoryBudget(memsize int64) int64
├── estimate.go    Pure. LoadEstimate(fileSize int64, arch, ctx) int64
├── running.go     RunningSetProbe interface + LaunchdProbe adapter
├── storage.go     DiskProbe interface + StatfsProbe adapter
└── gate.go        Orchestrator. CheckServe / CheckAdd → Decision
```

Two new fields are added to `cli.Deps`:

- `RunningSetProbe`
- `DiskProbe`

`MemoryBudget` is a pure function — tests call it directly with synthetic memsize values, so it does not need a Deps slot.

`serve.go`, `add.go`, and `fit.go` in `internal/cli/` call into `safety.CheckServe`, `safety.CheckAdd`, and a small inline `fit`-warning helper.

`cmd/llamactl/main.go` constructs the production adapters (`LaunchdProbe`, `StatfsProbe`) and wires them into `Deps`. No changes to existing interfaces' signatures — purely additive.

**Why a new package, not extending `internal/hardware`:** `hardware` today is a clean probe of immutable facts (memsize, GPU info). Adding a running-set probe — which shells out to `launchctl` and reads `/proc`-equivalent state — mixes two abstraction levels. `safety` is the right home for "compute a Decision given current state."

---

## 3. Components

### 3.1 `budget.go`

```go
// MemoryBudget returns the safe memory ceiling in bytes, given physical RAM.
// Formula: min(memsize - 6 GiB, memsize × 0.85), floored at 0.
//
// Rationale: 6 GiB fixed reserve protects small machines (16 GB → 10 GB budget,
// not 13.6 GB); 85% cap protects large machines from wasting headroom on a
// now-trivial 6 GiB carve-out (256 GB → 217 GB, not 250 GB).
func MemoryBudget(memsize int64) int64
```

Pure. No interface needed. Constants `osReserveBytes = 6 << 30` and `safetyFraction = 0.85` are package-private.

### 3.2 `estimate.go`

```go
// LoadEstimate returns expected RSS for a llama-server instance loading
// the given GGUF at the given context size.
//
//   total = fileSize × ctxMultiplier(ctx)
//
// ctxMultiplier scales the on-disk file size by an empirically-derived
// factor that absorbs weights (mmap'd, counts as pressure), KV cache,
// attention scratch, request activations, Metal driver overhead, and
// per-process runtime. Tiers:
//
//   ctx ≤ 8192    → 1.5×
//   ctx ≤ 32768   → 1.8×
//   ctx ≤ 131072  → 2.5×
//   ctx >  131072 → 3.0×
//
// Tiers derived from telemetry RSS captured on Apple M5 across
// gemma-4-e4b-it (≈1.78× at 8K), qwen2.5-3b (≈1.35× at 8K), and
// qwen3-1.7b (≈2.2× at 8K). Tiers round UP from observed ratios to
// keep the gate biased toward refusal in ambiguous cases. The 32K
// tier extrapolates KV-cache growth (KV scales roughly linearly with
// ctx, weights are constant). 128K+ is conservative for the long-
// context recipe.
//
// arch is accepted for forward compatibility (so a future per-arch KV
// refinement is non-breaking) but is currently unused.
func LoadEstimate(fileSize int64, arch models.Arch, ctx int) int64
```

`arch` is plumbed through but unused in v1.7.0. Reasoning: when telemetry data shows per-arch deviations large enough to matter, we can add a small lookup table without changing the call sites. The `safety → models` dependency is one-way and safe (`models` is a leaf with no upward deps).

### 3.3 `running.go`

```go
// Run is one currently-loaded llama-server instance (launchd label form
// com.llamactl.<id>).
type Run struct {
    ID  string
    PID int
    RSS int64 // bytes
}

// RunningSetProbe enumerates current llamactl-managed serves with their RSS.
type RunningSetProbe interface {
    List(ctx context.Context) ([]Run, error)
}

// LaunchdProbe is the production adapter. Reuses three existing
// primitives from v1.6.0:
//   - launchd.ListRunningServices(plistDir)        (plist scan)
//   - launchd.Service.Print(ctx, label) → PID      (live launchctl state)
//   - proc.Inspector.RSS(pid)                      (kernel RSS)
// The Resolver indirection is necessary because RunningService carries
// Port and Args but not PID — PID lives in launchctl state, not in the
// plist file. No telemetryd dependency.
type LaunchdProbe struct {
    Lister    LaunchdLister
    Resolver  PIDResolver
    Inspector ProcInspector
    PlistDir  string
}
```

`LaunchdLister`, `PIDResolver`, and `ProcInspector` are narrow structural interfaces local to `safety` (matching CLAUDE.md convention #3). Production constructs them with the existing v1.6.0 adapters (`launchd.LaunchdLister{}`, `&launchd.Service{Runner, UID}`, `&proc.Inspector{Runner}`) from `cmd/llamactl/main.go`.

### 3.4 `storage.go`

```go
type DiskProbe interface {
    FreeBytes(dir string) (int64, error)
}

// StatfsProbe is the production adapter. Wraps unix.Statfs_t.
// Returns ENOENT if dir does not exist — caller is responsible for
// MkdirAll'ing before probing (the existing add path already does this).
type StatfsProbe struct{}
```

### 3.5 `gate.go`

```go
type ServeRequest struct {
    ModelID  string
    FileSize int64
    Arch     models.Arch
    Ctx      int
    Memsize  int64  // physical RAM, from hardware probe
    Force    bool
}

type AddRequest struct {
    Filename string  // for error message
    DestDir  string  // dir whose free space we measure
    FileSize int64
    Force    bool
}

type Decision struct {
    Allow      bool
    Reason     string  // multi-line user-facing diagnostic (the table)
    Suggestion string  // one-line "what to do" hint
}

// CheckServe runs the memory gate.
//   1. probe running set
//   2. budget = MemoryBudget(req.Memsize)
//   3. used   = sum(run.RSS for run in runningSet)
//   4. est    = LoadEstimate(req.FileSize, req.Arch, req.Ctx)
//   5. if used + est <= budget → Allow=true
//   6. if Force                → Allow=true (still emit Reason to stderr in caller)
//   7. else                    → Allow=false
func CheckServe(ctx context.Context, p RunningSetProbe, req ServeRequest) Decision

// CheckAdd runs the storage gate.
//   headroom = 1 GiB
//   if req.FileSize + headroom <= free → Allow=true
//   if Force                            → Allow=true
//   else                                → Allow=false
func CheckAdd(p DiskProbe, req AddRequest) Decision
```

`Decision.Reason` is the multi-line block from §6 (Error UX). `Suggestion` is a single trailing line.

**Semantic note:** `Allow=true` with a non-empty `Reason` means "gate would have refused but `Force` overrode." The caller is expected to print `Reason` to stderr in this case (see §4.1 step "warned but proceeding"). `Allow=true` with empty `Reason` is the normal happy path — nothing to print.

---

## 4. Data flow

### 4.1 `serve` flow

```
llamactl serve <id> [--ctx N] [--force] [--detach]
  │
  ├─ existing: resolve model metadata, port, plist path
  ├─ existing: ensureHardware → hw.Memsize
  │
  ├─ NEW: req := safety.ServeRequest{
  │         ModelID: meta.ID, FileSize: stat(modelPath).Size,
  │         Arch: meta.Arch, Ctx: effectiveCtx,
  │         Memsize: hw.Memsize, Force: forceFlag,
  │       }
  ├─ NEW: decision := safety.CheckServe(ctx, deps.RunningSetProbe, req)
  ├─ NEW: if !decision.Allow → return wrap(ErrUserError, decision.Reason+decision.Suggestion)
  ├─ NEW: if decision.Allow && forceFlag && decision.Reason != "" →
  │         fmt.Fprintln(stderr, decision.Reason)  // warned but proceeding
  │
  └─ existing: render plist / exec llama-server
```

`effectiveCtx` = `--ctx` flag value if set, else the recipe default (`internal/recipes` already resolves this), else the model metadata default (8192). The existing code already computes this value before plist render — gate consumes it.

Foreground and `--detach` paths both gate identically. Same hazard in both cases.

### 4.2 `add` flow

```
llamactl add <repo> --quant Q [--force]
  │
  ├─ existing: HFClient.RepoInfo → totalSize from LFS metadata
  ├─ existing: findQuantFile resolves sibling filename
  ├─ existing: destDir = ~/.local/share/llama-models/<id>/
  ├─ existing: MkdirAll(destDir)
  │
  ├─ NEW: req := safety.AddRequest{
  │         Filename: file, DestDir: destDir,
  │         FileSize: totalSize, Force: forceFlag,
  │       }
  ├─ NEW: decision := safety.CheckAdd(deps.DiskProbe, req)
  ├─ NEW: if !decision.Allow → return wrap(ErrUserError, decision.Reason+decision.Suggestion)
  ├─ NEW: if decision.Allow && forceFlag && decision.Reason != "" →
  │         fmt.Fprintln(stderr, decision.Reason)
  │
  └─ existing: Downloader.Get
```

Gate runs after HF metadata fetch (need `totalSize`) but before bytes move. `statfs` is microseconds.

### 4.3 `fit` flow (warning only)

```
llamactl fit <id> [--ctx N]
  │
  ├─ existing: QuantSelector.Select → recommended Quant
  ├─ existing: fmt.Fprintln(stdout, recommendation)
  │
  └─ NEW: post-recommendation warning probe
        ├─ runningSet, _ := deps.RunningSetProbe.List(ctx)
        ├─ if len(runningSet) == 0 → return (skip warning)
        ├─ recommendedSize := QuantSizeTable[paramsB][recommendedQuant]
        ├─ budget   := safety.MemoryBudget(hw.Memsize)
        ├─ used     := sum(run.RSS)
        ├─ estimate := safety.LoadEstimate(recommendedSize, arch, ctx)
        └─ if used + estimate > budget:
              fmt.Fprintln(stderr, formatFitWarning(budget, used, estimate, runningSet))
```

`fit` never fails, never changes its recommendation, never returns non-zero. Warning is informational only. Probe errors are silently swallowed (a probe failure shouldn't break `fit`).

### 4.4 State sources

| Need | Source | New code? |
|---|---|---|
| `hw.Memsize` | `internal/hardware` | no |
| Running set (id, pid) | `launchd.ListRunningServices` | no |
| Per-PID RSS | `proc.Inspector.RSS` | no |
| Model file size on disk | `os.Stat(modelPath)` | no |
| HF `totalSize` for add | `hf.RepoInfo` sibling LFS metadata | no |
| Disk free | `syscall.Statfs` | new wrapper in `safety/storage.go` |
| Arch + per-arch KV formula | `models.Arch` + `params_arch.go` | no |

No new external dependencies. No new sysctls. No new file paths.

---

## 5. Override semantics

`--force` is a per-command boolean flag added to `serve` and `add`. No global config setting (rejected during brainstorming — invisible state causes future surprise).

Behavior:

| Gate fires | `--force` | Exit | Stderr |
|---|---|---|---|
| Memory gate refuses | absent | 2 (`ErrUserError`) | full diagnostic block |
| Memory gate refuses | present | 0 | full diagnostic block (warned, proceeded) |
| Storage gate refuses | absent | 2 (`ErrUserError`) | full diagnostic block |
| Storage gate refuses | present | 0 | full diagnostic block |
| `fit` warning | n/a | 0 | warning block |

`--force` does NOT silence the diagnostic. The user always sees the math so that when the machine hangs, the message is in the shell history.

---

## 6. Error UX

All numbers in GiB (binary), one decimal place. Matches existing `llamactl list` / `llamactl doctor` formatting.

### 6.1 Memory gate — running set + new model overshoots

Example on a 24 GiB Mac, ctx=32K, qwen3.6-35B Q4_K_M (21 GiB file):

```
llamactl: serving qwen3.6-35b-a3b would exceed your memory budget.

  budget       18.0 GiB  (min of 24.0 − 6.0 GiB reserve, 24.0 × 0.85)
  in use        7.2 GiB  (gemma-4-e4b-it: 5.0 GiB, qwen3-1.7b: 2.2 GiB)
  this model   37.8 GiB  (21.0 GiB × 1.8 at ctx=32768)
  ─────────
  total        45.0 GiB  → over by 27.0 GiB

stop a running model with `llamactl stop <id>`, lower --ctx,
or pass --force to override (you've been warned).
```

### 6.2 Memory gate — solo overshoot

Identical layout; `in use` line reads `0 B`:

```
llamactl: serving qwen3.6-35b-a3b would exceed your memory budget.

  budget       18.0 GiB
  in use        0 B
  this model   37.8 GiB  (21.0 GiB × 1.8 at ctx=32768)
  ─────────
  total        37.8 GiB  → over by 19.8 GiB

try a smaller quant (`llamactl fit qwen3.6-35b-a3b`), lower --ctx,
or pass --force.
```

### 6.3 Storage gate

```
llamactl: downloading Qwen3.6-35B-A3B-UD-Q4_K_M.gguf would exceed available disk space.

  download      21.0 GiB
  free          18.3 GiB  (on /Users/greg/.local/share/llama-models)
  headroom       1.0 GiB
  ─────────
  shortfall      3.7 GiB

free up space or pass --force.
```

### 6.4 `fit` warning (to stderr; stdout still parseable)

```
recommended: Q4_K_M   (5.5 GiB on disk, fits comfortably solo)

warning: this would NOT start with your current running set
  budget 18.0 GiB, in use 7.2 GiB, this model 8.3 GiB → over by 0.5 GiB
  stop a running model or use a smaller quant
```

(`5.5 × 1.5 = 8.3` at ctx=8K.)

Stdout contains only the existing recommendation line. Existing scripts that parse `fit` output keep working.

---

## 7. Error handling

| Failure | Behavior |
|---|---|
| `LaunchdProbe.List` returns error | `serve` gate fails closed: treat running set as unknown, refuse with `decision.Reason` "could not enumerate running serves: <err>". `--force` overrides. Rationale: better to ask than to ignore. |
| `proc.RSS` returns error for one PID | Skip that entry; sum remaining. Log to stderr at debug level. Don't fail the whole gate. |
| `StatfsProbe.FreeBytes` returns error | `add` gate fails closed: refuse with reason "could not check disk space: <err>". `--force` overrides. |
| `LoadEstimate` for any arch | Single ctx-tier formula; arch is plumbed but unused in v1.7.0. No special error path. |
| `fit` warning probe error | Silently swallow. `fit` never fails. |
| User passes `--force` and gate would have allowed anyway | No-op; flag is harmless. |

---

## 8. Configuration

Two new config keys, both optional (defaults match the formulas in §3):

| Key | Type | Default | Purpose |
|---|---|---|---|
| `memory_reserve_gib` | int | 6 | Override the OS reserve in the budget formula. |
| `storage_headroom_gib` | int | 1 | Override the storage-gate headroom. |

Validation:
- `memory_reserve_gib` must be 0–64.
- `storage_headroom_gib` must be 0–64.

Both clamped to `[0, 64]`; out-of-range → `ErrUserError`. No env-var equivalents (low-frequency tuning, no precedence ladder needed).

These knobs exist so a user can tune for their specific risk tolerance without recompiling — e.g., a headless Mac mini with nothing else running can lower the reserve to 4 GiB. They are NOT for routinely disabling the gate; `--force` is for that.

---

## 9. Testing

### 9.1 Unit tests — `internal/safety/`

Pure functions, table-driven.

- `budget_test.go` — `TestMemoryBudget`: table covering 8/16/24/64/256 GiB inputs against expected budget values (verifies which side of the min wins).
- `estimate_test.go`:
  - `TestLoadEstimate_BaseTier` — ctx=8192 → 1.5×.
  - `TestLoadEstimate_MidTier` — ctx=32768 → 1.8×.
  - `TestLoadEstimate_LongCtxTier` — ctx=131072 → 2.5×.
  - `TestLoadEstimate_ExtremeCtxTier` — ctx=200000 → 3.0×.
  - `TestLoadEstimate_TierBoundaries` — table covering exact-boundary inputs (ctx=8192 → 1.5×, ctx=8193 → 1.8×).
  - `TestLoadEstimate_ArchUnused` — both `ArchQwen3` and `Arch("qwen3_5_moe")` produce identical output for the same fileSize/ctx (documents that arch is a no-op in v1.7.0).

### 9.2 Gate tests — `internal/safety/gate_test.go`

Fake `RunningSetProbe` + fake `DiskProbe`. Table-driven over `Decision` matrix.

`TestCheckServe`:
- solo, fits → `Allow=true`, `Reason==""`.
- solo, overshoot → `Allow=false`, `Reason` includes "over by".
- solo, overshoot + `Force` → `Allow=true`, `Reason != ""` (preserved for stderr).
- running set + new fits → `Allow=true`.
- running set pushes over → `Allow=false`, `Reason` names each running entry.
- probe error → `Allow=false`, `Reason` mentions "could not enumerate".

`TestCheckAdd`:
- plenty of disk → `Allow=true`.
- tight but within headroom (`free - fileSize < 1 GiB`) → `Allow=false`.
- tight + `Force` → `Allow=true`.
- probe error → `Allow=false`.

### 9.3 Integration tests — `internal/cli/`

Existing `Deps`-with-fakes pattern. New cases:

- `serve_test.go` — `TestServe_GateBlocks`, `TestServe_GateForceProceeds`.
- `add_test.go` — `TestAdd_StorageGateBlocks`, `TestAdd_StorageGateForceProceeds`.
- `fit_test.go` — `TestFit_WarnsWhenRunningSetWouldBlock` (stderr contains warning, stdout still has recommendation), `TestFit_QuietWhenNothingRunning`.

Fakes return canned `Decision`s — don't re-test the gate math through the CLI layer.

### 9.4 Out of scope for tests

- Real-world macOS OOM behavior — unreproducible in CI. Covered by live smoke.
- `launchctl print` parsing — existing v1.6.0 `launchd` package tests.
- `proc.RSS` accuracy — existing v1.6.0 `proc` package tests.

### 9.5 Live smoke (pre-tag, per CLAUDE.md)

1. Fresh install via `brew upgrade llamactl`.
2. `llamactl serve <model-that-exceeds-budget>` → must refuse with full diagnostic, exit 2.
3. `llamactl serve <model-that-exceeds-budget> --force` → must proceed, diagnostic on stderr.
4. `llamactl add <repo> --quant <huge-quant>` (force free space to be tight first) → storage gate fires.
5. With gemma + qwen3 already serving: `llamactl fit qwen3.6-35b-a3b` → warning on stderr, recommendation on stdout.
6. `llamactl doctor` → still 15/15 (no new checks added in v1.7.0).

---

## 10. Compatibility

- No breaking changes to existing flags, exit codes (within current `ErrUserError → 2` contract), or output formats on the happy path.
- `--force` is additive on `serve` and `add`. Pre-v1.7.0 invocations without `--force` keep working until they hit a gate; users get a clear diagnostic naming the new flag.
- Plist format unchanged.
- Telemetry response shape unchanged.
- Config file is forward-compatible: pre-v1.7.0 binaries ignore the two new keys.

---

## 11. Release plan

Branch: `safety-gates`
Tag: `v1.7.0`
Cask: published via the existing GoReleaser flow (no `.goreleaser.yml` changes — no new binaries added; existing `llamactl` and `llamactl-telemetryd` artifacts only).
Manual: version stamp, version-table row, new "Safety gates" section under Configuration.
Memory: `project_state.md` updated post-release.

---

## 12. Open questions

None at design time. All decisions in this document are final.
