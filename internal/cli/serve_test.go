package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gregmundy/llamactl/internal/config"
	"github.com/gregmundy/llamactl/internal/gguftest"
	"github.com/gregmundy/llamactl/internal/hardware"
	"github.com/gregmundy/llamactl/internal/launchd"
	"github.com/gregmundy/llamactl/internal/models"
	"github.com/gregmundy/llamactl/internal/safety"
	"github.com/gregmundy/llamactl/internal/server"
)

func makeServeDeps(t *testing.T) (*Deps, *fakeLaunchdService, *fakePortAllocator) {
	t.Helper()
	tmp := t.TempDir()
	store := newFakeModelStore()
	_ = store.Put(context.Background(), models.Metadata{
		ID:        "qwen2.5-7b-instruct",
		Repo:      "Qwen/Qwen2.5-7B-Instruct-GGUF",
		Quant:     models.Q4_K_M,
		SHA256:    "abc",
		GGUFPath:  filepath.Join(tmp, "model.gguf"),
		SizeBytes: 4_400_000_000,
		AddedAt:   time.Date(2026, 5, 11, 0, 0, 0, 0, time.UTC),
		ParamsB:   7,
		Arch:      models.ArchQwen25,
	})
	ld := &fakeLaunchdService{Services: map[string]launchd.ServiceInfo{}}
	alloc := &fakePortAllocator{Returns: map[int]int{}}
	d := &Deps{
		HardwareDetector: fakeHardwareDetector{Info: hardware.Info{RAMBytes: 64 * (1 << 30)}},
		HardwareJSONPath: filepath.Join(tmp, "hardware.json"),
		ServerResolver:   fakeResolverPhase3{Path: "/opt/homebrew/bin/llama-server"},
		ServerProber:     fakeProberPhase3{Version: server.Version{Build: 4500}, Caps: server.Capabilities{DraftCtx: true}},
		ModelStore:       store,
		LaunchdService:   ld,
		PortAllocator:    alloc,
		LaunchAgentsDir:  filepath.Join(tmp, "LaunchAgents"),
		LogsDir:          filepath.Join(tmp, "Logs"),
		Now:              fakeNow,
		FS:               OSFileSystem{},
		RunningSetProbe:  &fakeRunningSetProbe{}, // empty default; tests that exercise the gate override this
	}
	return d, ld, alloc
}

// fakeResolverPhase3 and fakeProberPhase3 satisfy the Phase 1 interfaces.
type fakeResolverPhase3 struct {
	Path   string
	Prefix []string
}

func (f fakeResolverPhase3) Resolve(_ context.Context) (server.Resolution, error) {
	return server.Resolution{Path: f.Path, Prefix: f.Prefix}, nil
}

type fakeProberPhase3 struct {
	Version server.Version
	Caps    server.Capabilities
	// ProbeErr makes Probe fail (a server command that can't report a version).
	ProbeErr error
	// Calls, when set, records every invocation probed (Probe and Capabilities).
	Calls *[]server.Invocation
}

func (f fakeProberPhase3) Probe(_ context.Context, inv server.Invocation) (server.Version, error) {
	if f.Calls != nil {
		*f.Calls = append(*f.Calls, inv)
	}
	if f.ProbeErr != nil {
		return server.Version{}, f.ProbeErr
	}
	return f.Version, nil
}

func (f fakeProberPhase3) Capabilities(_ context.Context, inv server.Invocation) (server.Capabilities, error) {
	if f.Calls != nil {
		*f.Calls = append(*f.Calls, inv)
	}
	return f.Caps, nil
}

// The detached poll loop must honor ctx cancellation. Previously a bare
// time.Sleep ignored SIGINT, so a launchd service that never reached PID>0
// would hang for the full detachPollDeadline (5s). With select-on-ctx-or-timer,
// canceling the parent context breaks the poll immediately.
func TestRunServeDetachedHonorsCtxCancel(t *testing.T) {
	d, ld, _ := makeServeDeps(t)
	// Service never starts — Print always returns PID 0. We need to
	// disable the fake's "auto-populate PID on Load" behavior or the
	// poll loop will succeed immediately and never exercise ctx cancel.
	ld.Services = map[string]launchd.ServiceInfo{}
	ld.NoAutoLoadPID = true

	ctx, cancel := context.WithCancel(context.Background())
	// Cancel shortly after we enter the poll loop.
	time.AfterFunc(50*time.Millisecond, cancel)

	start := time.Now()
	err := runServeDetached(ctx, d, "qwen2.5-7b-instruct",
		server.Invocation{Path: "/opt/homebrew/bin/llama-server"}, []string{"--port", "8080"},
		"http://localhost:8080", "balanced")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected error from cancelled ctx, got nil")
	}
	// A bare time.Sleep loop would have pinned for the full 5s deadline.
	// 1s is a generous upper bound that still proves we honored cancel.
	if elapsed > 1*time.Second {
		t.Fatalf("loop did not honor ctx cancel: took %s (expected <1s)", elapsed)
	}
	// Cause attribution: error chain must mention cancellation, not the
	// "didn't start within" deadline message.
	if !strings.Contains(err.Error(), context.Canceled.Error()) {
		t.Errorf("err = %v, want it to mention context canceled", err)
	}
}

func TestServeUnknownModel(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	_, _, err := runRoot(t, d, "serve", "nope")
	if err == nil || !strings.Contains(err.Error(), "is not installed") {
		t.Fatalf("err = %v, want 'is not installed'", err)
	}
}

func TestServeUnknownRecipe(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--recipe", "nope")
	if err == nil || !strings.Contains(err.Error(), "unknown recipe") {
		t.Fatalf("err = %v, want 'unknown recipe'", err)
	}
}

func TestServeDetachedWritesPlistAndLoads(t *testing.T) {
	d, ld, alloc := makeServeDeps(t)
	ld.Services["com.llamactl.qwen2.5-7b-instruct"] = launchd.ServiceInfo{
		Label: "com.llamactl.qwen2.5-7b-instruct",
		PID:   12345,
		State: "running",
	}
	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(ld.Loaded) != 1 {
		t.Errorf("Load called %d times, want 1", len(ld.Loaded))
	}
	plistPath := filepath.Join(d.LaunchAgentsDir, "com.llamactl.qwen2.5-7b-instruct.plist")
	if ld.Loaded[0] != plistPath {
		t.Errorf("plist path = %q, want %q", ld.Loaded[0], plistPath)
	}
	if len(alloc.Allocated) != 1 || alloc.Allocated[0] != 8080 {
		t.Errorf("port allocator calls = %v, want [8080]", alloc.Allocated)
	}
}

func TestServePortShiftLoggedToStderr(t *testing.T) {
	d, ld, alloc := makeServeDeps(t)
	alloc.Returns[8080] = 8081
	ld.Services["com.llamactl.qwen2.5-7b-instruct"] = launchd.ServiceInfo{
		Label: "com.llamactl.qwen2.5-7b-instruct",
		PID:   12345,
		State: "running",
	}
	_, stderr, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !strings.Contains(stderr, "8081") || !strings.Contains(stderr, "8080") {
		t.Errorf("stderr should mention both ports; got: %q", stderr)
	}
}

func TestServePortZeroEphemeralMessage(t *testing.T) {
	d, ld, alloc := makeServeDeps(t)
	alloc.Returns[0] = 51234
	ld.Services["com.llamactl.qwen2.5-7b-instruct"] = launchd.ServiceInfo{
		Label: "com.llamactl.qwen2.5-7b-instruct",
		PID:   12345,
		State: "running",
	}
	_, stderr, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--port", "0")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !strings.Contains(stderr, "bound to ephemeral :51234") {
		t.Errorf("stderr should mention 'bound to ephemeral :51234'; got: %q", stderr)
	}
	if strings.Contains(stderr, ":0 was in use") {
		t.Errorf("stderr must not say ':0 was in use'; got: %q", stderr)
	}
}

func TestServeDetachedBootsOutExistingService(t *testing.T) {
	d, ld, _ := makeServeDeps(t)
	// Initial Print: service already running. After Bootout it's "stopped".
	ld.Services["com.llamactl.qwen2.5-7b-instruct"] = launchd.ServiceInfo{
		Label: "com.llamactl.qwen2.5-7b-instruct",
		PID:   99999,
		State: "running",
	}
	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	// Verify Bootout was called for the existing service before Load.
	if len(ld.Booted) != 1 {
		t.Errorf("Bootout calls = %d, want 1", len(ld.Booted))
	}
}

// Reproducer for the v1.2.0 collision bug: a sibling com.llamactl.*.plist
// already claims port 8080. The new serve call must pass that port in
// the skip list so PortAllocator avoids it even though net.Listen on
// 8080 would succeed (the sibling's child llama-server is still loading
// and hasn't called bind() yet).
func TestServeDetachedSkipsSiblingPorts(t *testing.T) {
	d, ld, alloc := makeServeDeps(t)
	if err := os.MkdirAll(d.LaunchAgentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Write a sibling plist claiming port 8080.
	siblingPlist := `<plist><array><string>--port</string><string>8080</string></array></plist>`
	if err := os.WriteFile(
		filepath.Join(d.LaunchAgentsDir, "com.llamactl.other-model.plist"),
		[]byte(siblingPlist), 0o644); err != nil {
		t.Fatal(err)
	}
	ld.Services["com.llamactl.qwen2.5-7b-instruct"] = launchd.ServiceInfo{
		Label: "com.llamactl.qwen2.5-7b-instruct",
		PID:   12345,
		State: "running",
	}
	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(alloc.Skipped) != 1 {
		t.Fatalf("allocator called %d times, want 1", len(alloc.Skipped))
	}
	skip := alloc.Skipped[0]
	if len(skip) != 1 || skip[0] != 8080 {
		t.Errorf("skip = %v, want [8080] (sibling's port)", skip)
	}
}

// Re-serving the same model id must NOT skip its own current port —
// otherwise rapid restarts would needlessly walk forward by one each time.
func TestServeDetachedDoesNotSkipOwnPort(t *testing.T) {
	d, ld, alloc := makeServeDeps(t)
	if err := os.MkdirAll(d.LaunchAgentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-existing plist for THIS model id on port 8080.
	ownPlist := `<plist><array><string>--port</string><string>8080</string></array></plist>`
	if err := os.WriteFile(
		filepath.Join(d.LaunchAgentsDir, "com.llamactl.qwen2.5-7b-instruct.plist"),
		[]byte(ownPlist), 0o644); err != nil {
		t.Fatal(err)
	}
	ld.Services["com.llamactl.qwen2.5-7b-instruct"] = launchd.ServiceInfo{
		Label: "com.llamactl.qwen2.5-7b-instruct",
		PID:   12345,
		State: "running",
	}
	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	// The running service's own port is kept without probing (see
	// TestServeReserveKeepsItsOwnPort); if the allocator is consulted,
	// the port must not be in its skip list.
	for _, skip := range alloc.Skipped {
		for _, p := range skip {
			if p == 8080 {
				t.Errorf("own port 8080 should NOT be in skip list; got %v", skip)
			}
		}
	}
	if v, _ := flagValue(plistArgv(t, d, "qwen2.5-7b-instruct"), "--port"); v != "8080" {
		t.Errorf("--port = %s, want the service's own 8080", v)
	}
}

func TestServeUpdatesLastServedAt(t *testing.T) {
	d, ld, _ := makeServeDeps(t)
	ld.Services["com.llamactl.qwen2.5-7b-instruct"] = launchd.ServiceInfo{
		Label: "com.llamactl.qwen2.5-7b-instruct",
		PID:   12345,
		State: "running",
	}
	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	store := d.ModelStore.(*fakeModelStore)
	got, _ := store.Get(context.Background(), "qwen2.5-7b-instruct")
	if got.LastServedAt.IsZero() {
		t.Error("LastServedAt should be set after serve")
	}
}

// TestRunServeDetachedSleepSeam verifies that runServeDetached uses the
// injected Sleep seam rather than the real time.After. With a frozen clock
// (Now returns t0 then t0+10s) and an always-closed Sleep channel, the
// function must return a deadline error quickly — not hang waiting for a
// real 250ms timer.
// TestServeDetachedUsesInjectedUserHomeDir verifies that runServeDetached uses
// Deps.UserHomeDir (when non-nil) to populate the plist WorkingDirectory,
// rather than calling os.UserHomeDir() directly. This lets tests point the
// plist's WorkingDirectory at a tempDir-rooted fake home.
func TestServeDetachedUsesInjectedUserHomeDir(t *testing.T) {
	d, ld, _ := makeServeDeps(t)
	tempHome := t.TempDir()
	d.UserHomeDir = func() (string, error) { return tempHome, nil }

	ld.Services["com.llamactl.qwen2.5-7b-instruct"] = launchd.ServiceInfo{
		Label: "com.llamactl.qwen2.5-7b-instruct",
		PID:   12345,
		State: "running",
	}

	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if err != nil {
		t.Fatalf("err: %v", err)
	}

	plistPath := filepath.Join(d.LaunchAgentsDir, "com.llamactl.qwen2.5-7b-instruct.plist")
	data, readErr := os.ReadFile(plistPath)
	if readErr != nil {
		t.Fatalf("could not read plist: %v", readErr)
	}
	if !strings.Contains(string(data), tempHome) {
		t.Errorf("plist WorkingDirectory should contain injected tempHome %q; plist:\n%s", tempHome, data)
	}
}

// TestServeAppendsAPIKeyFromConfig verifies that when Config.APIKey is set and
// no LLAMACTL_API_KEY env var is present, runServe appends --api-key <token>
// to the llama-server argv (and therefore into the plist ProgramArguments).
func TestServeAppendsAPIKeyFromConfig(t *testing.T) {
	d, ld, _ := makeServeDeps(t)
	d.Config = &config.Config{APIKey: "sk-from-config"}
	d.Getenv = func(key string) string { return "" } // env empty → fallback to config
	ld.Services["com.llamactl.qwen2.5-7b-instruct"] = launchd.ServiceInfo{
		Label: "com.llamactl.qwen2.5-7b-instruct",
		PID:   12345,
		State: "running",
	}

	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if err != nil {
		t.Fatalf("err: %v", err)
	}

	plistPath := filepath.Join(d.LaunchAgentsDir, "com.llamactl.qwen2.5-7b-instruct.plist")
	data, readErr := os.ReadFile(plistPath)
	if readErr != nil {
		t.Fatalf("could not read plist: %v", readErr)
	}
	body := string(data)
	if !strings.Contains(body, "--api-key") {
		t.Errorf("plist should contain --api-key; got:\n%s", body)
	}
	if !strings.Contains(body, "sk-from-config") {
		t.Errorf("plist should contain sk-from-config; got:\n%s", body)
	}
}

// TestServeEnvAPIKeyBeatsConfig verifies that LLAMACTL_API_KEY env var takes
// precedence over Config.APIKey when both are set.
func TestServeEnvAPIKeyBeatsConfig(t *testing.T) {
	d, ld, _ := makeServeDeps(t)
	d.Config = &config.Config{APIKey: "sk-from-config"}
	d.Getenv = func(key string) string {
		if key == "LLAMACTL_API_KEY" {
			return "sk-from-env"
		}
		return ""
	}
	ld.Services["com.llamactl.qwen2.5-7b-instruct"] = launchd.ServiceInfo{
		Label: "com.llamactl.qwen2.5-7b-instruct",
		PID:   12345,
		State: "running",
	}

	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if err != nil {
		t.Fatalf("err: %v", err)
	}

	plistPath := filepath.Join(d.LaunchAgentsDir, "com.llamactl.qwen2.5-7b-instruct.plist")
	data, readErr := os.ReadFile(plistPath)
	if readErr != nil {
		t.Fatalf("could not read plist: %v", readErr)
	}
	body := string(data)
	if !strings.Contains(body, "sk-from-env") {
		t.Errorf("plist should contain sk-from-env; got:\n%s", body)
	}
	if strings.Contains(body, "sk-from-config") {
		t.Errorf("plist must NOT contain sk-from-config (env beats config); got:\n%s", body)
	}
}

// TestServeNoAPIKeyWhenUnset verifies that when neither env nor config provide
// an API key, --api-key is not present in the plist at all.
func TestServeNoAPIKeyWhenUnset(t *testing.T) {
	d, ld, _ := makeServeDeps(t)
	// Config nil + Getenv returning empty → no api key
	d.Config = nil
	d.Getenv = func(key string) string { return "" }
	ld.Services["com.llamactl.qwen2.5-7b-instruct"] = launchd.ServiceInfo{
		Label: "com.llamactl.qwen2.5-7b-instruct",
		PID:   12345,
		State: "running",
	}

	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if err != nil {
		t.Fatalf("err: %v", err)
	}

	plistPath := filepath.Join(d.LaunchAgentsDir, "com.llamactl.qwen2.5-7b-instruct.plist")
	data, readErr := os.ReadFile(plistPath)
	if readErr != nil {
		t.Fatalf("could not read plist: %v", readErr)
	}
	if strings.Contains(string(data), "--api-key") {
		t.Errorf("plist must NOT contain --api-key when unset; got:\n%s", string(data))
	}
}

func TestRunServeDetachedSleepSeam(t *testing.T) {
	d, ld, _ := makeServeDeps(t)

	t0 := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	callCount := 0
	d.Now = func() time.Time {
		callCount++
		if callCount == 1 {
			return t0
		}
		// Second call (inside the loop's deadline check): past the deadline.
		return t0.Add(10 * time.Second)
	}

	// Sleep returns an already-closed channel so the select never blocks.
	closed := make(chan time.Time)
	close(closed)
	d.Sleep = func(dur time.Duration) <-chan time.Time {
		return closed
	}

	// Service never starts (Print always returns PID=0). Need to disable
	// the fake's auto-populate-on-Load behavior or the poll exits
	// immediately with a "started" message instead of testing the deadline.
	ld.NoAutoLoadPID = true

	done := make(chan error, 1)
	go func() {
		err := runServeDetached(context.Background(), d,
			"qwen2.5-7b-instruct",
			server.Invocation{Path: "/opt/homebrew/bin/llama-server"},
			[]string{"--port", "8080"},
			"http://localhost:8080", "balanced")
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected a deadline error, got nil")
		}
		if !strings.Contains(err.Error(), "didn't start within") {
			t.Errorf("err = %v; want message containing \"didn't start within\"", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("runServeDetached did not return within 1s — Sleep seam not honoured")
	}
}

func TestServeWithDraftAppendsModelDraftFlag(t *testing.T) {
	d, ld, _ := makeServeDeps(t)
	// Seed an additional draft model (main is already seeded by makeServeDeps).
	store := d.ModelStore.(*fakeModelStore)
	if err := store.Put(context.Background(), models.Metadata{
		ID:        "qwen2.5-0.5b-instruct",
		Repo:      "Qwen/Qwen2.5-0.5B-Instruct-GGUF",
		Quant:     models.Q4_K_M,
		GGUFPath:  filepath.Join(t.TempDir(), "draft.gguf"),
		SizeBytes: 400_000_000,
		ParamsB:   0.5,
		Arch:      models.ArchQwen25,
	}); err != nil {
		t.Fatal(err)
	}
	ld.Services["com.llamactl.qwen2.5-7b-instruct"] = launchd.ServiceInfo{
		Label: "com.llamactl.qwen2.5-7b-instruct",
		PID:   12345,
		State: "running",
	}

	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--draft", "qwen2.5-0.5b-instruct")
	if err != nil {
		t.Fatalf("runRoot: %v", err)
	}

	plistPath := filepath.Join(d.LaunchAgentsDir, "com.llamactl.qwen2.5-7b-instruct.plist")
	data, err := os.ReadFile(plistPath)
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	if !strings.Contains(s, "<string>--model-draft</string>") {
		t.Errorf("plist missing --model-draft arg:\n%s", s)
	}
	if !strings.Contains(s, "<string>--ctx-size-draft</string>") {
		t.Errorf("plist missing --ctx-size-draft arg:\n%s", s)
	}
}

func TestServeDraftNotInstalled(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	// Main is installed; draft is not.

	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--draft", "missing-draft-id")
	if err == nil {
		t.Fatal("expected error for missing draft id")
	}
	if !errors.Is(err, ErrUserError) {
		t.Errorf("expected ErrUserError; got %v", err)
	}
	if !strings.Contains(err.Error(), "missing-draft-id") {
		t.Errorf("error should name missing draft id; got %v", err)
	}
	if !strings.Contains(err.Error(), "llamactl add") {
		t.Errorf("error should suggest `llamactl add`; got %v", err)
	}
}

func TestServeDraftArchMismatch(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	store := d.ModelStore.(*fakeModelStore)
	if err := store.Put(context.Background(), models.Metadata{
		ID:        "llama-3-1b-instruct",
		Repo:      "fake/llama-3-1b",
		Quant:     models.Q4_K_M,
		GGUFPath:  filepath.Join(t.TempDir(), "llama.gguf"),
		SizeBytes: 800_000_000,
		ParamsB:   1,
		Arch:      models.ArchLlama3,
	}); err != nil {
		t.Fatal(err)
	}

	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--draft", "llama-3-1b-instruct")
	if err == nil {
		t.Fatal("expected error for arch mismatch")
	}
	if !errors.Is(err, ErrUserError) {
		t.Errorf("expected ErrUserError; got %v", err)
	}
	if !strings.Contains(err.Error(), "arch") {
		t.Errorf("error should mention arch mismatch; got %v", err)
	}
}

func TestServeDraftCombinedRAMTooBig(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	// Override hardware to a tiny host.
	d.HardwareDetector = fakeHardwareDetector{Info: hardware.Info{RAMBytes: 8 * (1 << 30)}}

	store := d.ModelStore.(*fakeModelStore)
	// Add a 32B model (too big even before draft).
	if err := store.Put(context.Background(), models.Metadata{
		ID:        "qwen2.5-32b-instruct",
		Repo:      "Qwen/Qwen2.5-32B-Instruct-GGUF",
		Quant:     models.Q4_K_M,
		GGUFPath:  filepath.Join(t.TempDir(), "main.gguf"),
		SizeBytes: 20_000_000_000,
		ParamsB:   32,
		Arch:      models.ArchQwen25,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), models.Metadata{
		ID:        "qwen2.5-3b-instruct",
		Repo:      "Qwen/Qwen2.5-3B-Instruct-GGUF",
		Quant:     models.Q4_K_M,
		GGUFPath:  filepath.Join(t.TempDir(), "draft.gguf"),
		SizeBytes: 2_000_000_000,
		ParamsB:   3,
		Arch:      models.ArchQwen25,
	}); err != nil {
		t.Fatal(err)
	}

	_, _, err := runRoot(t, d, "serve", "qwen2.5-32b-instruct", "--detach", "--draft", "qwen2.5-3b-instruct")
	if err == nil {
		t.Fatal("expected error for RAM exhaustion")
	}
	if !errors.Is(err, ErrUserError) {
		t.Errorf("expected ErrUserError; got %v", err)
	}
	if !strings.Contains(err.Error(), "RAM") {
		t.Errorf("error should mention RAM; got %v", err)
	}
}

func TestServeDraftWarnsOnRatioOutsideRange(t *testing.T) {
	d, ld, _ := makeServeDeps(t)
	store := d.ModelStore.(*fakeModelStore)
	if err := store.Put(context.Background(), models.Metadata{
		ID:        "qwen2.5-32b-instruct",
		Repo:      "Qwen/Qwen2.5-32B-Instruct-GGUF",
		Quant:     models.Q4_K_M,
		GGUFPath:  filepath.Join(t.TempDir(), "main.gguf"),
		SizeBytes: 20_000_000_000,
		ParamsB:   32,
		Arch:      models.ArchQwen25,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), models.Metadata{
		ID:        "qwen2.5-0.5b-instruct",
		Repo:      "Qwen/Qwen2.5-0.5B-Instruct-GGUF",
		Quant:     models.Q4_K_M,
		GGUFPath:  filepath.Join(t.TempDir(), "draft.gguf"),
		SizeBytes: 400_000_000,
		ParamsB:   0.5,
		Arch:      models.ArchQwen25,
	}); err != nil {
		t.Fatal(err)
	}
	ld.Services["com.llamactl.qwen2.5-32b-instruct"] = launchd.ServiceInfo{
		Label: "com.llamactl.qwen2.5-32b-instruct",
		PID:   12345,
		State: "running",
	}

	// Ratio 32/0.5 = 64× — outside the 5-15× warning band.
	_, stderr, err := runRoot(t, d, "serve", "qwen2.5-32b-instruct", "--detach", "--draft", "qwen2.5-0.5b-instruct")
	if err != nil {
		t.Fatalf("expected no error (warning only); got %v", err)
	}
	if !strings.Contains(stderr, "warning") {
		t.Errorf("expected stderr warning at ratio 64×; got: %s", stderr)
	}
}

func TestServeDetachedDraftEmbedsInPlist(t *testing.T) {
	d, ld, _ := makeServeDeps(t)
	store := d.ModelStore.(*fakeModelStore)
	draftPath := filepath.Join(t.TempDir(), "draft.gguf")
	if err := store.Put(context.Background(), models.Metadata{
		ID:        "qwen2.5-0.5b-instruct",
		Repo:      "Qwen/Qwen2.5-0.5B-Instruct-GGUF",
		Quant:     models.Q4_K_M,
		GGUFPath:  draftPath,
		SizeBytes: 400_000_000,
		ParamsB:   0.5,
		Arch:      models.ArchQwen25,
	}); err != nil {
		t.Fatal(err)
	}
	ld.Services["com.llamactl.qwen2.5-7b-instruct"] = launchd.ServiceInfo{
		Label: "com.llamactl.qwen2.5-7b-instruct",
		PID:   12345,
		State: "running",
	}

	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--draft", "qwen2.5-0.5b-instruct")
	if err != nil {
		t.Fatal(err)
	}

	gotPath, ok := launchd.HasDraft(d.LaunchAgentsDir, "com.llamactl.qwen2.5-7b-instruct")
	if !ok {
		t.Fatalf("HasDraft returned ok=false for serve --draft")
	}
	if gotPath != draftPath {
		t.Errorf("HasDraft path=%q, want %q", gotPath, draftPath)
	}
}

// --- v1.5.0: run names + bootout race ---

// TestServeDefaultsNameToModelID confirms the single-instance UX is
// preserved: omitting --name uses model id, so plist and log paths
// match the pre-v1.5.0 convention. Anyone scripting against the old
// behavior keeps working.
func TestServeDefaultsNameToModelID(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	plistPath := filepath.Join(d.LaunchAgentsDir, "com.llamactl.qwen2.5-7b-instruct.plist")
	if _, err := os.Stat(plistPath); err != nil {
		t.Errorf("plist not at default-name path: %v", err)
	}
}

// TestServeWithExplicitNameWritesDistinctPlist is the primary v1.5.0
// feature test: --name foo derives label com.llamactl.foo, distinct
// from the model-id-named default.
func TestServeWithExplicitNameWritesDistinctPlist(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--name", "agent-1")
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	wantPath := filepath.Join(d.LaunchAgentsDir, "com.llamactl.agent-1.plist")
	if _, err := os.Stat(wantPath); err != nil {
		t.Errorf("plist not at --name path %s: %v", wantPath, err)
	}
	// The default-name path should NOT exist — the run uses agent-1.
	defaultPath := filepath.Join(d.LaunchAgentsDir, "com.llamactl.qwen2.5-7b-instruct.plist")
	if _, err := os.Stat(defaultPath); err == nil {
		t.Errorf("unexpected plist at default-name path %s", defaultPath)
	}
}

// TestServeTwoNamesSameModelCoexist verifies the multi-instance use
// case from the v1.5.0 user report: same model, two --name values,
// both run in parallel with distinct plists.
func TestServeTwoNamesSameModelCoexist(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--name", "chat-run"); err != nil {
		t.Fatalf("first serve: %v", err)
	}
	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--name", "agent-run"); err != nil {
		t.Fatalf("second serve: %v", err)
	}
	for _, name := range []string{"chat-run", "agent-run"} {
		p := filepath.Join(d.LaunchAgentsDir, "com.llamactl."+name+".plist")
		if _, err := os.Stat(p); err != nil {
			t.Errorf("plist for %s missing: %v", name, err)
		}
	}
}

// TestServeRejectsInvalidName: validation catches launchd-unsafe names.
func TestServeRejectsInvalidName(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	// Empty --name is intentionally treated as "no flag" and falls back
	// to the model id (which validates fine). The bad cases here all
	// fail the launchd-safe-charset / leading-alphanumeric rules.
	bad := []string{
		"has spaces",
		"slash/here",
		".dot-prefix",
		"-dash-prefix",
	}
	for _, name := range bad {
		_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--name", name)
		if err == nil {
			t.Errorf("name %q should have been rejected", name)
		}
	}
}

// TestServeSameNameSecondTimeReplacesAtomically pins the v1.5.0 bootout
// race fix: re-serving the same name booots out the existing service,
// waits for launchctl teardown, then re-bootstraps. Pre-v1.5.0 this
// exit-5'd on the bootstrap because Bootout was async.
func TestServeSameNameSecondTimeReplacesAtomically(t *testing.T) {
	d, ld, _ := makeServeDeps(t)
	// First serve.
	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach"); err != nil {
		t.Fatalf("first serve: %v", err)
	}
	beforeBooted := len(ld.Booted)
	// Second serve (same name; default = model id).
	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach"); err != nil {
		t.Fatalf("second serve: %v", err)
	}
	// Bootout must have been called exactly once between the two serves.
	if got := len(ld.Booted) - beforeBooted; got != 1 {
		t.Errorf("Booted growth = %d, want 1 (existing service should have been bootouted)", got)
	}
}

// TestServe_MemoryGate_Blocks: tiny RAM + large model → gate refuses with ErrUserError.
//
// Budget: MemoryBudget(8 GiB, 6 GiB) = 2 GiB.
// fileSize = 2 GiB sparse file → LoadEstimate(2 GiB, chat ctx=8192) = 3 GiB > 2 GiB → blocked.
func TestServe_MemoryGate_Blocks(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	d.HardwareDetector = fakeHardwareDetector{Info: hardware.Info{RAMBytes: 8 * (1 << 30)}}

	// Write a 2 GiB sparse file at the model path so os.Stat returns a real size.
	store := d.ModelStore.(*fakeModelStore)
	meta, _ := store.Get(context.Background(), "qwen2.5-7b-instruct")
	if err := os.MkdirAll(filepath.Dir(meta.GGUFPath), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(meta.GGUFPath)
	if err != nil {
		t.Fatal(err)
	}
	// Sparse truncate: allocates metadata only, not physical blocks.
	if err := f.Truncate(2 << 30); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	_, _, gotErr := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if gotErr == nil {
		t.Fatal("expected memory gate to refuse, got nil error")
	}
	if !errors.Is(gotErr, ErrUserError) {
		t.Errorf("expected ErrUserError; got %v", gotErr)
	}
	if !strings.Contains(gotErr.Error(), "would exceed your memory budget") {
		t.Errorf("error should mention 'would exceed your memory budget'; got: %v", gotErr)
	}
}

// TestServe_MemoryGate_ForceProceeds: same tight RAM/model setup with --force →
// gate warning is printed to stderr but serve is not refused by the gate.
// The call may fail downstream (no real plist bootstrap) but must not produce
// a "would exceed" ErrUserError.
func TestServe_MemoryGate_ForceProceeds(t *testing.T) {
	d, ld, _ := makeServeDeps(t)
	d.HardwareDetector = fakeHardwareDetector{Info: hardware.Info{RAMBytes: 8 * (1 << 30)}}

	// Same 2 GiB sparse file so the gate would normally block.
	store := d.ModelStore.(*fakeModelStore)
	meta, _ := store.Get(context.Background(), "qwen2.5-7b-instruct")
	if err := os.MkdirAll(filepath.Dir(meta.GGUFPath), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(meta.GGUFPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(2 << 30); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	// Let the detached path succeed by pre-populating the fake launchd service.
	ld.Services["com.llamactl.qwen2.5-7b-instruct"] = launchd.ServiceInfo{
		Label: "com.llamactl.qwen2.5-7b-instruct",
		PID:   12345,
		State: "running",
	}

	_, stderr, gotErr := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--force")
	// The gate must not have refused with "would exceed" — --force bypasses it.
	if gotErr != nil && strings.Contains(gotErr.Error(), "would exceed your memory budget") {
		t.Errorf("--force should bypass the gate; got: %v", gotErr)
	}
	// The force warning should appear on stderr (gate warned but allowed).
	if !strings.Contains(stderr, "would exceed your memory budget") {
		t.Errorf("expected gate warning on stderr with --force; got: %q", stderr)
	}
}

// TestServe_MemoryGate_AllowsWhenFits: large RAM host + default 4.4 GB model → gate passes.
//
// Budget: MemoryBudget(256 GiB, 6 GiB) = min(250 GiB, 0.85×256 GiB) ≈ 217.6 GiB.
// fileSize = 0 (model file absent in tmp) → LoadEstimate = 0 → trivially fits.
func TestServe_MemoryGate_AllowsWhenFits(t *testing.T) {
	d, ld, _ := makeServeDeps(t)
	d.HardwareDetector = fakeHardwareDetector{Info: hardware.Info{RAMBytes: 256 * (1 << 30)}}

	ld.Services["com.llamactl.qwen2.5-7b-instruct"] = launchd.ServiceInfo{
		Label: "com.llamactl.qwen2.5-7b-instruct",
		PID:   12345,
		State: "running",
	}

	_, _, gotErr := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if gotErr != nil {
		t.Fatalf("expected gate to pass on large-RAM host; got: %v", gotErr)
	}
}

// A KeepAlive service whose llama-server keeps exiting is registered with
// launchd but has no PID between restarts. `launchctl bootstrap` on a
// registered label fails with exit 5, so re-serving must bootout first
// even though nothing is running. Pre-fix, bootout only happened when
// PID != 0 and the re-serve died with "launchctl bootstrap: exit 5".
func TestServeDetachedBootsOutLoadedButNotRunningService(t *testing.T) {
	d, ld, _ := makeServeDeps(t)
	label := "com.llamactl.qwen2.5-7b-instruct"
	ld.Services[label] = launchd.ServiceInfo{
		Label: label, Loaded: true, PID: 0, State: "spawn scheduled", LastExit: 1,
	}

	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach"); err != nil {
		t.Fatalf("re-serve over a crash-looping service: %v", err)
	}
	if len(ld.Booted) != 1 || ld.Booted[0] != label {
		t.Errorf("Booted = %v, want [%s]", ld.Booted, label)
	}
}

func TestStatusReportsCrashLoopingService(t *testing.T) {
	d, ld, _ := makeServeDeps(t)
	label := "com.llamactl.qwen2.5-7b-instruct"
	plist := filepath.Join(d.LaunchAgentsDir, label+".plist")
	ld.ListResult = []launchd.ServiceInfo{{Label: label, PlistPath: plist}}
	ld.Services[label] = launchd.ServiceInfo{
		Label: label, Loaded: true, PID: 0, State: "spawn scheduled", LastExit: 1,
	}
	stdout, _, err := runRoot(t, d, "status")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if !strings.Contains(stdout, "restarting") {
		t.Errorf("status should say the service is restarting (launchd keeps relaunching it), got:\n%s", stdout)
	}
}

// --- bind host, ctx / reasoning overrides, passthrough args ---

// servedArgv runs `serve … --detach` and returns the ProgramArguments
// llamactl wrote into the plist (without the llama-server path).
func servedArgv(t *testing.T, d *Deps, args ...string) []string {
	t.Helper()
	if _, _, err := runRoot(t, d, args...); err != nil {
		t.Fatalf("serve: %v", err)
	}
	return plistArgv(t, d, "qwen2.5-7b-instruct")
}

func plistArgv(t *testing.T, d *Deps, name string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(d.LaunchAgentsDir, "com.llamactl."+name+".plist"))
	if err != nil {
		t.Fatalf("read plist: %v", err)
	}
	body := string(data)
	start := strings.Index(body, "<array>")
	end := strings.Index(body, "</array>")
	if start < 0 || end < 0 {
		t.Fatalf("no ProgramArguments array in plist:\n%s", body)
	}
	var argv []string
	for _, line := range strings.Split(body[start:end], "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "<string>") && strings.HasSuffix(line, "</string>") {
			argv = append(argv, strings.TrimSuffix(strings.TrimPrefix(line, "<string>"), "</string>"))
		}
	}
	if len(argv) == 0 {
		t.Fatalf("empty ProgramArguments in plist:\n%s", body)
	}
	return argv[1:]
}

func flagValue(argv []string, name string) (string, bool) {
	for i, a := range argv {
		if a == name && i+1 < len(argv) {
			return argv[i+1], true
		}
	}
	return "", false
}

func flagCount(argv []string, name string) int {
	n := 0
	for _, a := range argv {
		if a == name {
			n++
		}
	}
	return n
}

func TestServeHostDefaultsToAllInterfaces(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	argv := servedArgv(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if v, _ := flagValue(argv, "--host"); v != "0.0.0.0" {
		t.Errorf("--host = %q, want 0.0.0.0", v)
	}
}

func TestServeHostFlag(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	argv := servedArgv(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--host", "127.0.0.1")
	if v, _ := flagValue(argv, "--host"); v != "127.0.0.1" {
		t.Errorf("--host = %q, want 127.0.0.1", v)
	}
}

func TestServeHostFromConfig(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	d.Config = &config.Config{BindHost: "127.0.0.1"}
	argv := servedArgv(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if v, _ := flagValue(argv, "--host"); v != "127.0.0.1" {
		t.Errorf("--host = %q, want 127.0.0.1 from bind_host", v)
	}
}

func TestServeHostFlagBeatsConfig(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	d.Config = &config.Config{BindHost: "127.0.0.1"}
	argv := servedArgv(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--host", "127.0.0.1,100.64.0.7")
	if v, _ := flagValue(argv, "--host"); v != "127.0.0.1,100.64.0.7" {
		t.Errorf("--host = %q, want the flag value", v)
	}
}

func TestServeRejectsInvalidHost(t *testing.T) {
	for _, host := range []string{"not a host", "127.0.0.1,", "http://127.0.0.1", "-1"} {
		t.Run(host, func(t *testing.T) {
			d, _, _ := makeServeDeps(t)
			_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--host", host)
			if !errors.Is(err, ErrUserError) {
				t.Errorf("--host %q: err = %v, want ErrUserError", host, err)
			}
		})
	}
}

// A bind that leaves out loopback still serves, but `status` and the
// telemetry sidecar reach llama-server through localhost, so say so.
func TestServeWarnsWhenBindExcludesLoopback(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	_, stderr, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--host", "100.64.0.7")
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	if !strings.Contains(stderr, "127.0.0.1") {
		t.Errorf("expected a warning that the bind excludes loopback, got stderr:\n%s", stderr)
	}
}

// default_port has been a documented config key since v1.3.0 but serve
// never read it.
func TestServeUsesDefaultPortFromConfig(t *testing.T) {
	d, _, alloc := makeServeDeps(t)
	d.Config = &config.Config{DefaultPort: 9090}
	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach"); err != nil {
		t.Fatalf("serve: %v", err)
	}
	if len(alloc.Allocated) != 1 || alloc.Allocated[0] != 9090 {
		t.Errorf("port allocator asked for %v, want [9090] from default_port", alloc.Allocated)
	}
}

func TestServePortFlagBeatsDefaultPort(t *testing.T) {
	d, _, alloc := makeServeDeps(t)
	d.Config = &config.Config{DefaultPort: 9090}
	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--port", "8123"); err != nil {
		t.Fatalf("serve: %v", err)
	}
	if len(alloc.Allocated) != 1 || alloc.Allocated[0] != 8123 {
		t.Errorf("port allocator asked for %v, want [8123]", alloc.Allocated)
	}
}

func TestServeCtxFlagOverridesRecipe(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	argv := servedArgv(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--recipe", "agent", "--ctx", "16384")
	if v, _ := flagValue(argv, "--ctx-size"); v != "16384" {
		t.Errorf("--ctx-size = %q, want 16384", v)
	}
	// The rest of the agent recipe is untouched.
	if v, _ := flagValue(argv, "--temp"); v != "0" {
		t.Errorf("--temp = %q, want 0 (agent recipe)", v)
	}
}

func TestServeRejectsNonPositiveCtx(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--ctx", "-5")
	if !errors.Is(err, ErrUserError) {
		t.Errorf("err = %v, want ErrUserError", err)
	}
}

// The memory gate must judge the context llama-server will actually get.
// 8 GiB host → 2 GiB budget. A 1.2 GiB file passes at the chat recipe's
// 8K (×1.5 = 1.8 GiB) and must be refused at --ctx 16384 (×1.8 = 2.16).
func TestServeCtxFlagFeedsMemoryGate(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	d.HardwareDetector = fakeHardwareDetector{Info: hardware.Info{RAMBytes: 8 * (1 << 30)}}
	meta, _ := d.ModelStore.Get(context.Background(), "qwen2.5-7b-instruct")
	f, err := os.Create(meta.GGUFPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(12 << 30 / 10); err != nil {
		t.Fatal(err)
	}
	f.Close()

	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach"); err != nil {
		t.Fatalf("baseline serve at recipe ctx should pass the gate: %v", err)
	}
	_, _, err = runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--ctx", "16384")
	if err == nil || !strings.Contains(err.Error(), "would exceed your memory budget") {
		t.Errorf("--ctx 16384 should be refused by the memory gate, got: %v", err)
	}
}

// A --ctx above the model's trained context is clamped (as recipe values
// always were); with an explicit flag the user should be told.
func TestServeCtxFlagAboveModelMaxWarns(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	maxCtx := models.PreferredIDs["qwen2.5-7b-instruct"].MaxCtx
	if maxCtx <= 0 {
		t.Skip("qwen2.5-7b-instruct has no MaxCtx in PreferredIDs")
	}
	_, stderr, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--ctx", strconv.Itoa(maxCtx*2))
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	if v, _ := flagValue(plistArgv(t, d, "qwen2.5-7b-instruct"), "--ctx-size"); v != strconv.Itoa(maxCtx) {
		t.Errorf("--ctx-size = %q, want it clamped to %d", v, maxCtx)
	}
	if !strings.Contains(stderr, strconv.Itoa(maxCtx)) || !strings.Contains(stderr, "--ctx") {
		t.Errorf("expected a clamp warning naming --ctx and %d, got stderr:\n%s", maxCtx, stderr)
	}
}

func TestServeReasoningFlagOverridesRecipe(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	argv := servedArgv(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--recipe", "chat", "--reasoning", "off")
	if v, _ := flagValue(argv, "--reasoning"); v != "off" {
		t.Errorf("--reasoning = %q, want off", v)
	}
	if flagCount(argv, "--temp") != 0 {
		t.Errorf("chat recipe must not pin sampling just because reasoning was overridden: %v", argv)
	}
}

func TestServeReasoningFlagOverridesAgentRecipe(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	argv := servedArgv(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--recipe", "agent", "--reasoning", "on")
	if v, _ := flagValue(argv, "--reasoning"); v != "on" || flagCount(argv, "--reasoning") != 1 {
		t.Errorf("want exactly one --reasoning on, got %v", argv)
	}
}

func TestServeRejectsInvalidReasoning(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--reasoning", "maybe")
	if !errors.Is(err, ErrUserError) {
		t.Errorf("err = %v, want ErrUserError", err)
	}
}

func TestServePassthroughArgsAppendedLast(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	d.Config = &config.Config{APIKey: "sk-test"}
	argv := servedArgv(t, d, "serve", "qwen2.5-7b-instruct", "--detach",
		"--", "--cache-reuse", "256", "--parallel", "2")
	want := []string{"--cache-reuse", "256", "--parallel", "2"}
	if len(argv) < len(want) {
		t.Fatalf("argv too short: %v", argv)
	}
	tail := argv[len(argv)-len(want):]
	for i := range want {
		if tail[i] != want[i] {
			t.Fatalf("argv tail = %v, want %v (passthrough args go last so they win)", tail, want)
		}
	}
	// llamactl's own flags are still there.
	if _, ok := flagValue(argv, "--model"); !ok {
		t.Errorf("--model missing: %v", argv)
	}
	if v, _ := flagValue(argv, "--api-key"); v != "sk-test" {
		t.Errorf("--api-key = %q, want sk-test", v)
	}
}

// A passthrough flag that the recipe also emits replaces the recipe's
// copy, so the plist never carries two conflicting values.
func TestServePassthroughReplacesRecipeFlag(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	argv := servedArgv(t, d, "serve", "qwen2.5-7b-instruct", "--detach",
		"--", "--cache-type-k", "q8_0", "--threads", "4")
	if n := flagCount(argv, "--cache-type-k"); n != 1 {
		t.Errorf("--cache-type-k appears %d times, want 1: %v", n, argv)
	}
	if v, _ := flagValue(argv, "--cache-type-k"); v != "q8_0" {
		t.Errorf("--cache-type-k = %q, want q8_0", v)
	}
	if n := flagCount(argv, "--threads"); n != 1 {
		t.Errorf("--threads appears %d times, want 1: %v", n, argv)
	}
	if v, _ := flagValue(argv, "--threads"); v != "4" {
		t.Errorf("--threads = %q, want 4", v)
	}
}

// Flags llamactl manages (and reads back out of the plist for status,
// doctor and port allocation) can't be smuggled past it.
func TestServePassthroughRejectsOwnedFlags(t *testing.T) {
	cases := []struct {
		args []string
		hint string
	}{
		{[]string{"--port", "9999"}, "--port"},
		{[]string{"--host", "0.0.0.0"}, "--host"},
		{[]string{"--model", "/x.gguf"}, "model"},
		{[]string{"-m", "/x.gguf"}, "model"},
		{[]string{"--ctx-size", "4096"}, "--ctx"},
		{[]string{"-c", "4096"}, "--ctx"},
		{[]string{"--api-key", "sk"}, "api_key"},
		{[]string{"--api-key-file", "/k"}, "api_key"},
		{[]string{"--model-draft", "/d.gguf"}, "--draft"},
		{[]string{"--port=9999"}, "--port"},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			d, ld, _ := makeServeDeps(t)
			args := append([]string{"serve", "qwen2.5-7b-instruct", "--detach", "--"}, tc.args...)
			_, _, err := runRoot(t, d, args...)
			if !errors.Is(err, ErrUserError) {
				t.Fatalf("err = %v, want ErrUserError", err)
			}
			if !strings.Contains(err.Error(), tc.hint) {
				t.Errorf("error should point at %q, got: %v", tc.hint, err)
			}
			if len(ld.Loaded) != 0 {
				t.Errorf("service must not be loaded when passthrough args are rejected")
			}
		})
	}
}

func TestServeRequiresExactlyOneModelBeforeDash(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	if _, _, err := runRoot(t, d, "serve", "--detach", "--", "--parallel", "2"); err == nil {
		t.Errorf("serve with no model id before -- should fail")
	}
	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "extra", "--detach"); err == nil {
		t.Errorf("serve with two positionals and no -- should fail")
	}
}

// --- llamavm shim pinning ---

// useLlamavmShim points the serve deps at a llamavm shim inside a fake
// home whose active version is `active`, with `installed` tags present.
func useLlamavmShim(t *testing.T, d *Deps, active string, installed ...string) (home string) {
	t.Helper()
	home = t.TempDir()
	root := filepath.Join(home, ".llamavm")
	write := func(path, body string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	shim := filepath.Join(root, "shims", "llama-server")
	write(shim, "shim")
	for _, tag := range installed {
		write(filepath.Join(root, "versions", tag, "bin", "llama-server"), "real")
	}
	write(filepath.Join(root, "current"), active+"\n")
	d.ServerResolver = fakeResolverPhase3{Path: shim}
	d.UserHomeDir = func() (string, error) { return home, nil }
	return home
}

func plistProgram(t *testing.T, d *Deps, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(d.LaunchAgentsDir, "com.llamactl."+name+".plist"))
	if err != nil {
		t.Fatalf("read plist: %v", err)
	}
	body := string(data)
	start := strings.Index(body, "<array>")
	body = body[start:]
	open := strings.Index(body, "<string>")
	end := strings.Index(body, "</string>")
	return body[open+len("<string>") : end]
}

// A detached service must not run through the llamavm shim: the shim
// re-reads ~/.llamavm/current on every launchd restart, so `llamavm use`
// would silently change a running service's llama.cpp version.
func TestServeDetachedPinsLlamavmShimToConcreteBinary(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	home := useLlamavmShim(t, d, "v1.0.0", "v1.0.0")

	stdout, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	want := filepath.Join(home, ".llamavm", "versions", "v1.0.0", "bin", "llama-server")
	if got := plistProgram(t, d, "qwen2.5-7b-instruct"); got != want {
		t.Errorf("plist program = %q, want the concrete binary %q", got, want)
	}
	if !strings.Contains(stdout, "v1.0.0") {
		t.Errorf("serve should say which llamavm version it pinned, got:\n%s", stdout)
	}
}

func TestServeDetachedRefusesDanglingLlamavmVersion(t *testing.T) {
	d, ld, _ := makeServeDeps(t)
	useLlamavmShim(t, d, "b9222", "v1.0.0")

	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if !errors.Is(err, ErrUserError) {
		t.Fatalf("err = %v, want ErrUserError", err)
	}
	if !strings.Contains(err.Error(), "b9222") || !strings.Contains(err.Error(), "llamavm") {
		t.Errorf("error should name the missing version and llamavm: %v", err)
	}
	if len(ld.Loaded) != 0 {
		t.Errorf("no service may be loaded when the llama-server binary is missing")
	}
}

func TestServeDetachedLeavesNonShimPathAlone(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach"); err != nil {
		t.Fatalf("serve: %v", err)
	}
	if got := plistProgram(t, d, "qwen2.5-7b-instruct"); got != "/opt/homebrew/bin/llama-server" {
		t.Errorf("plist program = %q, want the resolved path unchanged", got)
	}
}

// --- memory gate sized from the model's GGUF header ---

// writeModelGGUF replaces the test model's file with a real GGUF header
// describing a dense transformer (layers × 8 KV heads × 128 dims), then
// extends it sparsely to sizeBytes so os.Stat reports a realistic size.
func writeModelGGUF(t *testing.T, d *Deps, layers uint32, sizeBytes int64) {
	t.Helper()
	writeContextGGUF(t, d, layers, sizeBytes, 0)
}

func writeContextGGUF(t *testing.T, d *Deps, layers uint32, sizeBytes int64, trained uint32, extra ...gguftest.KV) {
	t.Helper()
	meta, _ := d.ModelStore.Get(context.Background(), "qwen2.5-7b-instruct")
	u32 := func(k string, v uint32) gguftest.KV { return gguftest.KV{Key: k, Type: gguftest.TypeU32, Value: v} }
	kvs := []gguftest.KV{
		{Key: "general.architecture", Type: gguftest.TypeString, Value: "qwen2"},
		u32("qwen2.block_count", layers),
		u32("qwen2.embedding_length", 4096),
		u32("qwen2.attention.head_count", 32),
		u32("qwen2.attention.head_count_kv", 8),
	}
	if trained > 0 {
		kvs = append(kvs, u32("qwen2.context_length", trained))
	}
	body := gguftest.Build(t, 3, append(kvs, extra...)...)
	if err := os.MkdirAll(filepath.Dir(meta.GGUFPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(meta.GGUFPath, body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(meta.GGUFPath, sizeBytes); err != nil {
		t.Fatal(err)
	}
}

// The Mac mini case: 16 GiB host (10 GiB budget), a 6.6 GiB model, ctx
// 16384. The ctx-tier estimate (×1.8 = 11.9 GiB) refused it. Sized from
// the header — 28 layers → 1.75 GiB of f16 KV — it needs about 9.4 GiB.
func TestServe_MemoryGate_UsesHeaderGeometry(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	d.HardwareDetector = fakeHardwareDetector{Info: hardware.Info{RAMBytes: 16 * (1 << 30)}}
	writeModelGGUF(t, d, 28, 7_121_861_440)

	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--ctx", "16384"); err != nil {
		t.Fatalf("a 6.6 GiB model with 1.75 GiB of KV fits a 10 GiB budget; got: %v", err)
	}
}

// The KV cache type is part of the estimate: at ctx 32768 the same model
// needs 3.5 GiB of f16 KV (over budget) but 1.86 GiB at q8_0 (fits).
func TestServe_MemoryGate_HonorsCacheType(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	d.HardwareDetector = fakeHardwareDetector{Info: hardware.Info{RAMBytes: 16 * (1 << 30)}}
	writeModelGGUF(t, d, 28, 7_121_861_440)

	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--ctx", "32768")
	if err == nil || !strings.Contains(err.Error(), "KV cache") {
		t.Fatalf("chat recipe (f16 KV) at ctx 32768 should be refused with a KV breakdown, got: %v", err)
	}
	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--ctx", "32768",
		"--", "-ctk", "q8_0", "-ctv", "q8_0"); err != nil {
		t.Errorf("the same serve with a q8_0 KV cache fits; got: %v", err)
	}
	// long-context carries q8_0 in the recipe itself.
	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--recipe", "long-context"); err != nil {
		t.Errorf("long-context (q8_0 KV, ctx 32768) fits; got: %v", err)
	}
}

func TestPassthroughValue(t *testing.T) {
	extra := []string{"--cache-reuse", "256", "-ctk", "q8_0", "--parallel=2", "--mlock"}
	for _, tc := range []struct {
		spellings []string
		want      string
		ok        bool
	}{
		{[]string{"--cache-type-k", "-ctk"}, "q8_0", true},
		{[]string{"--parallel", "-np"}, "2", true},
		{[]string{"--cache-type-v", "-ctv"}, "", false},
		{[]string{"--mlock"}, "", false}, // present but has no value
	} {
		got, ok := passthroughValue(extra, tc.spellings...)
		if got != tc.want || ok != tc.ok {
			t.Errorf("passthroughValue(%v) = %q, %v; want %q, %v", tc.spellings, got, ok, tc.want, tc.ok)
		}
	}
}

// llama.cpp v1.x reports a semver; a release whose build counter happens
// to be absent (0) must not be refused as "below minimum build".
func TestServeAcceptsSemverLlamaServer(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	d.ServerProber = fakeProberPhase3{Version: server.Version{Semver: "1.2.3", SHA: "a1b2c3d"}}
	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach"); err != nil {
		t.Fatalf("serve with a semver llama-server: %v", err)
	}
}

func TestServeContextBudget(t *testing.T) {
	const id = "qwen2.5-7b-instruct"
	for _, tc := range []struct {
		name          string
		ram           int64
		trained       uint32
		request, want int
		note          string
	}{
		{"recipe", 24, 4096, 0, 4096, "GGUF"},
		{"explicit", 48, 8192, 65536, 8192, "GGUF"},
		{"smaller", 24, 16384, 2048, 2048, ""},
		{"catalog", 48, 131072, 65536, 32768, "catalog"},
		{"fallback", 24, 0, 65536, 32768, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _, _ := makeServeDeps(t)
			ram := tc.ram << 30
			d.HardwareDetector = fakeHardwareDetector{Info: hardware.Info{RAMBytes: uint64(ram)}}
			const size = 4 << 30
			writeContextGGUF(t, d, 32, size, tc.trained)
			// 32 layers x 8 heads x 128 dimensions x K and V x f16.
			kv := int64(tc.want) * 32 * 8 * 128 * 2 * 2
			used := safety.MemoryBudget(ram, safety.DefaultReserveBytes) - safety.LoadEstimateWithKV(size, kv)
			probe := &fakeRunningSetProbe{runs: []safety.Run{{RSS: used}}}
			d.RunningSetProbe = probe
			args := []string{"serve", id, "--detach"}
			if tc.request > 0 {
				args = append(args, "--ctx", strconv.Itoa(tc.request))
			}
			_, stderr, err := runRoot(t, d, args...)
			if err != nil {
				t.Fatalf("at budget: %v", err)
			}
			if v, _ := flagValue(plistArgv(t, d, id), "--ctx-size"); v != strconv.Itoa(tc.want) {
				t.Errorf("argv ctx %s, want %d", v, tc.want)
			}
			if !strings.Contains(stderr, tc.note) {
				t.Errorf("missing %q in %q", tc.note, stderr)
			}
			if tc.request == 0 && strings.Contains(stderr, "--ctx") {
				t.Errorf("recipe default reported as a --ctx request: %q", stderr)
			}
			probe.runs[0].RSS++
			if _, _, err := runRoot(t, d, args...); !errors.Is(err, ErrUserError) {
				t.Errorf("one byte over budget: %v", err)
			}
		})
	}
}

func TestServeContextDraft(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	draft := models.Metadata{ID: "tiny", GGUFPath: filepath.Join(t.TempDir(), "tiny.gguf"), Arch: models.ArchQwen25, ParamsB: 1}
	if err := d.ModelStore.Put(context.Background(), draft); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(draft.GGUFPath, gguftest.Build(t, 3,
		gguftest.KV{Key: "general.architecture", Type: gguftest.TypeString, Value: "qwen2"},
		gguftest.KV{Key: "qwen2.context_length", Type: gguftest.TypeU32, Value: uint32(2048)}), 0600); err != nil {
		t.Fatal(err)
	}
	for _, request := range []int{1024, 4096} {
		argv := servedArgv(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--draft", "tiny", "--ctx", strconv.Itoa(request))
		if v, _ := flagValue(argv, "--ctx-size-draft"); v != strconv.Itoa(min(request, 2048)) {
			t.Errorf("main %d draft %s", request, v)
		}
	}
}

func TestServeContextUnknown(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	meta := models.Metadata{ID: "custom", GGUFPath: filepath.Join(t.TempDir(), "custom.gguf"), ParamsB: 7}
	if err := d.ModelStore.Put(context.Background(), meta); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(meta.GGUFPath, gguftest.Build(t, 3,
		gguftest.KV{Key: "general.architecture", Type: gguftest.TypeString, Value: "future"},
		gguftest.KV{Key: "llama.context_length", Type: gguftest.TypeU32, Value: uint32(128)}), 0600); err != nil {
		t.Fatal(err)
	}
	_, stderr, err := runRoot(t, d, "serve", meta.ID, "--ctx", "16384", "--detach")
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := flagValue(plistArgv(t, d, meta.ID), "--ctx-size"); v != "16384" {
		t.Errorf("ctx %s", v)
	}
	if !strings.Contains(stderr, "unknown") || !strings.Contains(stderr, "estimate") {
		t.Errorf("missing fallback explanation: %s", stderr)
	}
}

func TestDiscoveryGeometryLimit(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	writeContextGGUF(t, d, 1025, 1<<30, 4096)
	meta, _ := d.ModelStore.Get(context.Background(), "qwen2.5-7b-instruct")
	ctx, layout := localContext(nil, meta, 8192, "--ctx")
	if ctx != 4096 || len(layout.Layers) != 0 {
		t.Errorf("discovery ctx=%d layers=%d", ctx, len(layout.Layers))
	}
	// Exercise speculative discovery with the same invalid geometry on both
	// sides. Main tier 1.5 GiB + draft 1 GiB weights and 2 GiB KV fallback.
	draft := meta
	draft.ID, draft.Repo, draft.ParamsB = "small", "", 1
	if err := d.ModelStore.Put(context.Background(), draft); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := runRoot(t, d, "fit", meta.ID, "--speculative", "--ctx", "8192")
	if err != nil || !strings.Contains(out, "4.5 GB") || !strings.Contains(stderr, "draft KV geometry unavailable") {
		t.Errorf("discovery fallback: %v %s %s", err, out, stderr)
	}
}

func TestDraftLaunchBudget(t *testing.T) {
	const id = "qwen2.5-7b-instruct"
	for _, ram := range []int64{24 << 30, 48 << 30} {
		d, _, ports := makeServeDeps(t)
		d.HardwareDetector = fakeHardwareDetector{Info: hardware.Info{RAMBytes: uint64(ram)}}
		writeContextGGUF(t, d, 32, 4<<30, 16384)
		other, _, _ := makeServeDeps(t)
		writeContextGGUF(t, other, 16, 1<<30, 4096)
		draft, _ := other.ModelStore.Get(context.Background(), id)
		draft.ID, draft.Repo, draft.ParamsB, draft.SizeBytes = "small", "", 1, 123
		if err := d.ModelStore.Put(context.Background(), draft); err != nil {
			t.Fatal(err)
		}
		// Main f16, draft f16 by default or explicit q8_0 keys and f32 values.
		args := []string{"serve", id, "--detach", "--ctx", "65536", "--draft", "small"}
		row := int64(4096)
		if ram == 48<<30 {
			args = append(args, "--", "--cache-type-k-draft", "q8_0", "-ctvd", "f32")
			row = 32*34 + 1024*4
		}
		main := safety.LoadEstimateWithKV(4<<30, 2<<30)
		pair := main + (1 << 30) + 4096*16*row
		probe := &fakeRunningSetProbe{runs: []safety.Run{{RSS: safety.MemoryBudget(ram, safety.DefaultReserveBytes) - pair + 1}}}
		d.RunningSetProbe = probe
		if _, _, err := runRoot(t, d, args[:5]...); err != nil {
			t.Fatal(err)
		}
		before := len(ports.Allocated)
		if _, _, err := runRoot(t, d, args...); !errors.Is(err, ErrUserError) || len(ports.Allocated) != before {
			t.Errorf("%d: pair one byte over reached launch: %v", ram, err)
		}
		probe.runs[0].RSS--
		argv := servedArgv(t, d, args...)
		flags := map[string]string{"--ctx-size": "16384", "--ctx-size-draft": "4096", "--model-draft": draft.GGUFPath}
		if ram == 48<<30 {
			flags["--cache-type-k-draft"] = "q8_0"
			flags["-ctvd"] = "f32"
		}
		for flag, want := range flags {
			if got, _ := flagValue(argv, flag); got != want {
				t.Errorf("%s=%s want %s", flag, got, want)
			}
		}
		// fit assumes f16 caches and reports weights + caches, excluding
		// runtime. It sizes the draft KV at the main context (16384), as
		// current llama.cpp runs it, not the draft's own 4096.
		if out, _, err := runRoot(t, d, "fit", id, "--speculative", "--ctx", "65536"); err != nil || !strings.Contains(out, "8.0 GB") {
			t.Errorf("fit %v %s", err, out)
		}
	}
}

func TestDraftLaunchFallback(t *testing.T) {
	d, _, ports := makeServeDeps(t)
	const id = "qwen2.5-7b-instruct"
	writeContextGGUF(t, d, 8, 1<<30, 32768)
	draft := models.Metadata{ID: "small", Arch: models.ArchQwen25, ParamsB: 1, GGUFPath: filepath.Join(t.TempDir(), "draft.gguf")}
	if err := d.ModelStore.Put(context.Background(), draft); err != nil {
		t.Fatal(err)
	}
	args := []string{"serve", id, "--detach", "--draft", "small", "--ctx", "32768"}
	if _, _, err := runRoot(t, d, args...); !errors.Is(err, ErrUserError) || len(ports.Allocated) != 0 {
		t.Errorf("unbounded draft: %v", err)
	}
	if err := os.WriteFile(draft.GGUFPath, []byte("unknown"), 0600); err != nil {
		t.Fatal(err)
	}
	_, stderr, err := runRoot(t, d, args...)
	if err != nil || !strings.Contains(stderr, "draft KV") {
		t.Errorf("missing fallback: %v %s", err, stderr)
	}
	if got, _ := flagValue(plistArgv(t, d, id), "--ctx-size-draft"); got != "8192" {
		t.Errorf("unknown draft ctx=%s", got)
	}
}

func TestFitSpeculativeArrayDepth(t *testing.T) {
	const id = "qwen2.5-7b-instruct"
	d, _, _ := makeServeDeps(t)
	writeContextGGUF(t, d, 32, 1024, 8192)
	for _, name := range []string{"nested", "peer"} {
		other, _, _ := makeServeDeps(t)
		a := gguftest.ArrayValue{ElemType: gguftest.TypeU32, Items: []any{uint32(1)}}
		if name == "nested" {
			for depth := 1; depth < 9; depth++ {
				a = gguftest.ArrayValue{ElemType: gguftest.TypeArray, Items: []any{a}}
			}
		}
		writeContextGGUF(t, other, 16, 1024, 4096, gguftest.KV{Key: "extra", Type: gguftest.TypeArray, Value: a})
		draft, _ := other.ModelStore.Get(context.Background(), id)
		draft.ID, draft.Repo, draft.ParamsB = name, "", 1
		if err := d.ModelStore.Put(context.Background(), draft); err != nil {
			t.Fatal(err)
		}
	}
	out, stderr, err := runRoot(t, d, "fit", id, "--speculative", "--ctx", "8192")
	if err != nil || !strings.Contains(stderr, "nested: draft KV geometry unavailable, conservative estimate") ||
		strings.Contains(stderr, "peer: draft KV geometry unavailable") {
		t.Errorf("want fallback for nested only, got %v, %s", err, stderr)
	}
	if !strings.Contains(out, "nested ") || !strings.Contains(out, "peer ") {
		t.Errorf("missing draft candidates: %s", out)
	}
}
