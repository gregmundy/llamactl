package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gregmundy/llamactl/internal/gguftest"
	"github.com/gregmundy/llamactl/internal/hardware"
	"github.com/gregmundy/llamactl/internal/hf"
	"github.com/gregmundy/llamactl/internal/models"
)

func makeDeps(t *testing.T) (*Deps, *fakeHFClient, *fakeDownloader, *fakeModelStore, string) {
	t.Helper()
	shared := t.TempDir()
	configDir := t.TempDir()
	body := []byte("fake gguf bytes for testing")
	sum := sha256.Sum256(body)
	shaHex := hex.EncodeToString(sum[:])

	hfc := &fakeHFClient{
		Repos: map[string]hf.Repo{
			"Qwen/Qwen2.5-7B-Instruct-GGUF": {
				ID: "Qwen/Qwen2.5-7B-Instruct-GGUF",
				Siblings: []hf.File{
					{RFilename: "qwen2.5-7b-instruct-q4_k_m.gguf", LFS: &hf.LFSInfo{SHA256: shaHex, Size: int64(len(body))}},
				},
			},
		},
		Bytes: map[string][]byte{
			"Qwen/Qwen2.5-7B-Instruct-GGUF/qwen2.5-7b-instruct-q4_k_m.gguf": body,
		},
	}
	dl := &fakeDownloader{HFClient: hfc}
	store := newFakeModelStore()

	d := &Deps{
		DiskProbe:        &fakeDiskProbe{free: 100 << 30}, // 100 GiB — generous default; tests that exercise the gate override this
		HardwareDetector: fakeHardwareDetector{Info: hardware.Info{RAMBytes: 16 * (1 << 30)}},
		HardwareJSONPath: filepath.Join(configDir, "hardware.json"),
		HFClient:         hfc,
		Downloader:       dl,
		QuantSelector:    SelectorAdapter{},
		ModelStore:       store,
		FS:               OSFileSystem{},
		ModelsConfigDir:  filepath.Join(configDir, "models"),
		SharedModelsDir:  shared,
		Now:              fakeNow,
	}
	return d, hfc, dl, store, shared
}

// runRoot signature is (t, deps, args...) -> (stdout, stderr, err). It
// overwrites deps.Stdout/Stderr internally, so tests don't pre-set them.

func TestAddHappyPath(t *testing.T) {
	d, _, dl, store, shared := makeDeps(t)
	if _, _, err := runRoot(t, d, "add", "qwen2.5-7b-instruct"); err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(dl.Calls) != 1 {
		t.Errorf("Downloader.Get call count = %d, want 1", len(dl.Calls))
	}
	if _, ok := store.M["qwen2.5-7b-instruct"]; !ok {
		t.Errorf("Metadata not persisted")
	}
	want := filepath.Join(shared, "qwen2.5-7b-instruct", "Q4_K_M.gguf")
	if dl.Calls[0].DestPath != want {
		t.Errorf("DestPath = %q, want %q", dl.Calls[0].DestPath, want)
	}
}

func TestAddDedupesIfFileAlreadyPresent(t *testing.T) {
	d, hfc, dl, _, shared := makeDeps(t)
	body := hfc.Bytes["Qwen/Qwen2.5-7B-Instruct-GGUF/qwen2.5-7b-instruct-q4_k_m.gguf"]
	dest := filepath.Join(shared, "qwen2.5-7b-instruct", "Q4_K_M.gguf")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, body, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runRoot(t, d, "add", "qwen2.5-7b-instruct"); err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(dl.Calls) != 0 {
		t.Errorf("Downloader should not be called when SHA matches; got %d calls", len(dl.Calls))
	}
}

// Dedupe path must print "already present" and NOT also print "installed".
// Before the fix, finishAdd printed both lines on the dedupe branch, which
// misled users into thinking a re-download had occurred.
func TestAddDedupeDoesNotPrintInstalled(t *testing.T) {
	d, hfc, _, _, shared := makeDeps(t)
	body := hfc.Bytes["Qwen/Qwen2.5-7B-Instruct-GGUF/qwen2.5-7b-instruct-q4_k_m.gguf"]
	dest := filepath.Join(shared, "qwen2.5-7b-instruct", "Q4_K_M.gguf")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, body, 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, _, err := runRoot(t, d, "add", "qwen2.5-7b-instruct")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !strings.Contains(stdout, "already present") {
		t.Errorf("stdout should contain 'already present'; got: %s", stdout)
	}
	if strings.Contains(stdout, "installed ") {
		t.Errorf("stdout should NOT contain 'installed ' on dedupe path; got: %s", stdout)
	}
}

func TestAddUnknownModelErrors(t *testing.T) {
	d, _, _, _, _ := makeDeps(t)
	_, _, err := runRoot(t, d, "add", "nope")
	if err == nil || !strings.Contains(err.Error(), "available") {
		t.Fatalf("err = %v", err)
	}
}

func TestAddQuantOverride(t *testing.T) {
	d, hfc, dl, _, _ := makeDeps(t)
	body := []byte("alt bytes")
	sum := sha256.Sum256(body)
	hfc.Repos["Qwen/Qwen2.5-7B-Instruct-GGUF"] = hf.Repo{
		ID: "Qwen/Qwen2.5-7B-Instruct-GGUF",
		Siblings: []hf.File{
			{RFilename: "qwen2.5-7b-instruct-q4_k_m.gguf", LFS: &hf.LFSInfo{SHA256: "0", Size: 1}},
			{RFilename: "qwen2.5-7b-instruct-q5_k_m.gguf", LFS: &hf.LFSInfo{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(body))}},
		},
	}
	hfc.Bytes["Qwen/Qwen2.5-7B-Instruct-GGUF/qwen2.5-7b-instruct-q5_k_m.gguf"] = body
	if _, _, err := runRoot(t, d, "add", "qwen2.5-7b-instruct", "--quant", "Q5_K_M"); err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(dl.Calls) != 1 || !strings.Contains(dl.Calls[0].File, "q5_k_m") {
		t.Errorf("expected Q5_K_M file; got calls=%+v", dl.Calls)
	}
}

func TestAddNoQuantFitsErrors(t *testing.T) {
	d, _, _, _, _ := makeDeps(t)
	d.HardwareDetector = fakeHardwareDetector{Info: hardware.Info{RAMBytes: 8 * (1 << 30)}}
	_, _, err := runRoot(t, d, "add", "llama3.3-70b")
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "quant") {
		t.Fatalf("err = %v", err)
	}
}

func TestAddBootstrapsHardwareJSON(t *testing.T) {
	d, _, _, _, _ := makeDeps(t)
	if _, err := os.Stat(d.HardwareJSONPath); err == nil {
		t.Fatal("precondition: hardware.json should not exist yet")
	}
	if _, _, err := runRoot(t, d, "add", "qwen2.5-7b-instruct"); err != nil {
		t.Fatalf("err: %v", err)
	}
	if _, err := os.Stat(d.HardwareJSONPath); err != nil {
		t.Errorf("hardware.json should be auto-written; err=%v", err)
	}
}

var _ = models.Q4_K_M // touch the package

// mustGGUFBody builds a synthetic GGUF body for HF-path tests, delegating
// to the shared internal/gguftest package.
func mustGGUFBody(t *testing.T, arch string, paramsCount uint64) []byte {
	t.Helper()
	var kvs []gguftest.KV
	if arch != "" {
		kvs = append(kvs, gguftest.KV{Key: "general.architecture", Type: gguftest.TypeString, Value: arch})
	}
	if paramsCount > 0 {
		kvs = append(kvs, gguftest.KV{Key: "general.parameter_count", Type: gguftest.TypeU64, Value: paramsCount})
	}
	return gguftest.Build(t, 3, kvs...)
}

func makeHFPathDeps(t *testing.T, body []byte) (*Deps, *fakeHFClient, *fakeDownloader, *fakeModelStore, string) {
	t.Helper()
	shared := t.TempDir()
	configDir := t.TempDir()
	sum := sha256.Sum256(body)
	shaHex := hex.EncodeToString(sum[:])

	hfc := &fakeHFClient{
		Repos: map[string]hf.Repo{
			"Qwen/Qwen3-8B-Instruct-GGUF": {
				ID: "Qwen/Qwen3-8B-Instruct-GGUF",
				Siblings: []hf.File{
					{RFilename: "qwen3-8b-instruct-q4_k_m.gguf", LFS: &hf.LFSInfo{SHA256: shaHex, Size: int64(len(body))}},
					{RFilename: "qwen3-8b-instruct-q5_k_m.gguf", LFS: &hf.LFSInfo{SHA256: "00", Size: 999}},
				},
			},
		},
		Bytes: map[string][]byte{
			"Qwen/Qwen3-8B-Instruct-GGUF/qwen3-8b-instruct-q4_k_m.gguf": body,
		},
	}
	dl := &fakeDownloader{HFClient: hfc}
	store := newFakeModelStore()
	d := &Deps{
		DiskProbe:        &fakeDiskProbe{free: 100 << 30}, // 100 GiB — generous default; tests that exercise the gate override this
		HardwareDetector: fakeHardwareDetector{Info: hardware.Info{RAMBytes: 16 * (1 << 30)}},
		HardwareJSONPath: filepath.Join(configDir, "hardware.json"),
		HFClient:         hfc,
		Downloader:       dl,
		QuantSelector:    SelectorAdapter{},
		ModelStore:       store,
		FS:               OSFileSystem{},
		ModelsConfigDir:  filepath.Join(configDir, "models"),
		SharedModelsDir:  shared,
		Now:              fakeNow,
	}
	return d, hfc, dl, store, shared
}

func TestAddHFPath_RequiresQuant(t *testing.T) {
	body := mustGGUFBody(t, "qwen3", 8_000_000_000)
	d, _, _, _, _ := makeHFPathDeps(t, body)
	_, _, err := runRoot(t, d, "add", "Qwen/Qwen3-8B-Instruct-GGUF")
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "requires --quant") {
		t.Errorf("err should mention 'requires --quant'; got: %v", err)
	}
	if !strings.Contains(err.Error(), "Q4_K_M") {
		t.Errorf("err should list available quants; got: %v", err)
	}
}

func TestAddHFPath_HappyPath(t *testing.T) {
	body := mustGGUFBody(t, "qwen3", 8_000_000_000)
	d, _, dl, store, shared := makeHFPathDeps(t, body)
	_, _, err := runRoot(t, d, "add", "Qwen/Qwen3-8B-Instruct-GGUF", "--quant", "Q4_K_M")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(dl.Calls) != 1 {
		t.Errorf("Downloader.Get call count = %d, want 1", len(dl.Calls))
	}
	got, ok := store.M["qwen3-8b-instruct"]
	if !ok {
		t.Fatalf("metadata not persisted under derived id; have: %v", keys(store.M))
	}
	if got.ParamsB != 8 {
		t.Errorf("ParamsB = %g, want 8", got.ParamsB)
	}
	if string(got.Arch) != "qwen3" {
		t.Errorf("Arch = %q, want qwen3", got.Arch)
	}
	if got.Quant != models.Q4_K_M {
		t.Errorf("Quant = %q, want Q4_K_M", got.Quant)
	}
	want := filepath.Join(shared, "qwen3-8b-instruct", "Q4_K_M.gguf")
	if got.GGUFPath != want {
		t.Errorf("GGUFPath = %q, want %q", got.GGUFPath, want)
	}
}

// TestAddHFPath_AcceptsCommunityDynamicQuant covers the v1.5.1 fix: --quant
// is a user-supplied filename hint, not a PreferenceOrder pick. Community
// repos (unsloth, MaziyarPanahi, etc.) publish dynamic quants like Q3_K_XL,
// Q8_K_XL, IQ3_XXS that `fit` happily recommends. Pre-v1.5.1 the add path
// rejected them with "unknown --quant" even when the file existed in the
// repo. The fix lets findQuantFile be the source of truth — only the
// filename check matters, not the PreferenceOrder allowlist.
func TestAddHFPath_AcceptsCommunityDynamicQuant(t *testing.T) {
	body := mustGGUFBody(t, "qwen3", 8_000_000_000)
	sum := sha256.Sum256(body)
	shaHex := hex.EncodeToString(sum[:])

	shared := t.TempDir()
	configDir := t.TempDir()
	hfc := &fakeHFClient{
		Repos: map[string]hf.Repo{
			"unsloth/Qwen3.5-9B-GGUF": {
				ID: "unsloth/Qwen3.5-9B-GGUF",
				Siblings: []hf.File{
					{RFilename: "qwen3.5-9b-q3_k_xl.gguf", LFS: &hf.LFSInfo{SHA256: shaHex, Size: int64(len(body))}},
				},
			},
		},
		Bytes: map[string][]byte{
			"unsloth/Qwen3.5-9B-GGUF/qwen3.5-9b-q3_k_xl.gguf": body,
		},
	}
	dl := &fakeDownloader{HFClient: hfc}
	store := newFakeModelStore()
	d := &Deps{
		DiskProbe:        &fakeDiskProbe{free: 100 << 30}, // 100 GiB — generous default; tests that exercise the gate override this
		HardwareDetector: fakeHardwareDetector{Info: hardware.Info{RAMBytes: 16 * (1 << 30)}},
		HardwareJSONPath: filepath.Join(configDir, "hardware.json"),
		HFClient:         hfc,
		Downloader:       dl,
		QuantSelector:    SelectorAdapter{},
		ModelStore:       store,
		FS:               OSFileSystem{},
		ModelsConfigDir:  filepath.Join(configDir, "models"),
		SharedModelsDir:  shared,
		Now:              fakeNow,
	}

	if _, _, err := runRoot(t, d, "add", "unsloth/Qwen3.5-9B-GGUF", "--quant", "Q3_K_XL"); err != nil {
		t.Fatalf("expected community dynamic quant to be accepted; got: %v", err)
	}
	got, ok := store.M["qwen3.5-9b"]
	if !ok {
		t.Fatalf("metadata not persisted; have: %v", keys(store.M))
	}
	if string(got.Quant) != "Q3_K_XL" {
		t.Errorf("Quant = %q, want Q3_K_XL", got.Quant)
	}
}

// TestAddHFPath_UnknownQuantErrorLists actual repo files, not a hardcoded
// PreferenceOrder list. v1.5.1 dropped the PreferenceOrder gate; the error
// message users see should reflect what's actually in the repo.
func TestAddHFPath_UnknownQuantListsRepoContents(t *testing.T) {
	body := mustGGUFBody(t, "qwen3", 8_000_000_000)
	d, _, _, _, _ := makeHFPathDeps(t, body)
	_, _, err := runRoot(t, d, "add", "Qwen/Qwen3-8B-Instruct-GGUF", "--quant", "Q9_FAKE")
	if err == nil {
		t.Fatal("expected error for nonexistent quant")
	}
	msg := err.Error()
	if !strings.Contains(msg, "Q9_FAKE") {
		t.Errorf("error should mention the requested quant; got: %v", err)
	}
	if !strings.Contains(msg, "available:") {
		t.Errorf("error should list what IS available; got: %v", err)
	}
	if !strings.Contains(msg, "q4_k_m") && !strings.Contains(msg, "Q4_K_M") {
		t.Errorf("error should list the real Q4_K_M sibling from the repo; got: %v", err)
	}
}

func TestAddHFPath_DerivedIDStripsGGUFSuffix(t *testing.T) {
	body := mustGGUFBody(t, "qwen3", 8_000_000_000)
	d, _, _, store, _ := makeHFPathDeps(t, body)
	_, _, err := runRoot(t, d, "add", "Qwen/Qwen3-8B-Instruct-GGUF", "--quant", "Q4_K_M")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if _, ok := store.M["qwen3-8b-instruct"]; !ok {
		t.Errorf("expected derived id 'qwen3-8b-instruct'; have: %v", keys(store.M))
	}
}

func TestAddHFPath_HeaderReadFailureWarnsAndProceeds(t *testing.T) {
	body := []byte("NOTAGGUFFILE...")
	d, _, _, store, _ := makeHFPathDeps(t, body)
	stdout, stderr, err := runRoot(t, d, "add", "Qwen/Qwen3-8B-Instruct-GGUF", "--quant", "Q4_K_M")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	got, ok := store.M["qwen3-8b-instruct"]
	if !ok {
		t.Fatalf("metadata not persisted")
	}
	if got.ParamsB != 0 || got.Arch != "" {
		t.Errorf("expected empty ParamsB/Arch on header failure, got %+v", got)
	}
	if !strings.Contains(stderr, "warning") {
		t.Errorf("stderr should contain 'warning'; got: %s", stderr)
	}
	_ = stdout
}

func TestAddHFPath_CollisionWithPreferredID(t *testing.T) {
	body := mustGGUFBody(t, "qwen2", 7615616512)
	sum := sha256.Sum256(body)
	shaHex := hex.EncodeToString(sum[:])

	shared := t.TempDir()
	configDir := t.TempDir()
	hfc := &fakeHFClient{
		Repos: map[string]hf.Repo{
			"Qwen/Qwen2.5-7B-Instruct-GGUF": {
				ID: "Qwen/Qwen2.5-7B-Instruct-GGUF",
				Siblings: []hf.File{
					{RFilename: "qwen2.5-7b-instruct-q4_k_m.gguf", LFS: &hf.LFSInfo{SHA256: shaHex, Size: int64(len(body))}},
				},
			},
		},
		Bytes: map[string][]byte{
			"Qwen/Qwen2.5-7B-Instruct-GGUF/qwen2.5-7b-instruct-q4_k_m.gguf": body,
		},
	}
	store := newFakeModelStore()
	d := &Deps{
		DiskProbe:        &fakeDiskProbe{free: 100 << 30}, // 100 GiB — generous default; tests that exercise the gate override this
		HardwareDetector: fakeHardwareDetector{Info: hardware.Info{RAMBytes: 16 * (1 << 30)}},
		HardwareJSONPath: filepath.Join(configDir, "hardware.json"),
		HFClient:         hfc,
		Downloader:       &fakeDownloader{HFClient: hfc},
		QuantSelector:    SelectorAdapter{},
		ModelStore:       store,
		FS:               OSFileSystem{},
		ModelsConfigDir:  filepath.Join(configDir, "models"),
		SharedModelsDir:  shared,
		Now:              fakeNow,
	}
	_, _, err := runRoot(t, d, "add", "Qwen/Qwen2.5-7B-Instruct-GGUF", "--quant", "Q4_K_M")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if _, ok := store.M["qwen2.5-7b-instruct"]; !ok {
		t.Errorf("expected metadata under 'qwen2.5-7b-instruct' (collision with preferred id)")
	}
}

// TestAdd_StorageGate_Blocks verifies that CheckAdd refuses the download when
// free disk space is insufficient, returning an ErrUserError with "shortfall"
// in the message.
func TestAdd_StorageGate_Blocks(t *testing.T) {
	d, _, _, _, _ := makeDeps(t)
	// The fake repo has a file with size len(body) = 26 bytes, but we want the
	// gate to fire. Set free bytes to 0 so any nonzero FileSize triggers it.
	d.DiskProbe = &fakeDiskProbe{free: 0}

	_, _, err := runRoot(t, d, "add", "qwen2.5-7b-instruct")
	if err == nil {
		t.Fatal("expected storage gate error, got nil")
	}
	if !errors.Is(err, ErrUserError) {
		t.Errorf("expected error to wrap ErrUserError; got: %v", err)
	}
	if !strings.Contains(err.Error(), "shortfall") {
		t.Errorf("expected 'shortfall' in error message; got: %v", err)
	}
}

// TestAdd_StorageGate_ForceProceeds verifies that --force bypasses the storage
// gate and the command succeeds end-to-end (fakeDownloader is deterministic).
func TestAdd_StorageGate_ForceProceeds(t *testing.T) {
	d, _, _, _, _ := makeDeps(t)
	d.DiskProbe = &fakeDiskProbe{free: 0}

	_, _, err := runRoot(t, d, "add", "--force", "qwen2.5-7b-instruct")
	// fakeDownloader always succeeds when the body is wired (it is in makeDeps),
	// so the entire command should succeed — not just avoid a "shortfall" error.
	if err != nil {
		t.Errorf("--force should bypass the storage gate and succeed; got: %v", err)
	}
}

// TestAdd_StorageGate_PlentyOfDisk verifies that the gate passes silently when
// free disk is well above the file size + headroom.
func TestAdd_StorageGate_PlentyOfDisk(t *testing.T) {
	d, _, _, _, _ := makeDeps(t)
	d.DiskProbe = &fakeDiskProbe{free: 100 << 30} // 100 GiB

	_, _, err := runRoot(t, d, "add", "qwen2.5-7b-instruct")
	if err != nil {
		t.Fatalf("expected no error with plenty of disk; got: %v", err)
	}
}

// TestAddHFPath_SkipsAuxiliaryMTPFile covers the v1.7.1 fix: bartowski
// (and similar) ship a multi-token-prediction speculative draft alongside
// the real Q8_0 weights — e.g., the repo contains both
//   - Qwen_Qwen3.6-35B-A3B-Q8_0.gguf      (37.8 GB, real weights)
//   - mtp-Qwen_Qwen3.6-35B-A3B-Q8_0.gguf  (1.99 GB, MTP draft)
//
// Pre-fix, findQuantFile's substring match on "q8_0" returned the first
// hit; mtp- sorts before Qwen_ lexically, so `add --quant Q8_0` would
// silently install a 2 GB draft that llama-server can't load standalone.
// The fix: isAuxiliaryGGUF skips mtp- prefixed files.
func TestAddHFPath_SkipsAuxiliaryMTPFile(t *testing.T) {
	body := mustGGUFBody(t, "qwen3", 35_000_000_000)
	sum := sha256.Sum256(body)
	shaHex := hex.EncodeToString(sum[:])

	shared := t.TempDir()
	configDir := t.TempDir()
	hfc := &fakeHFClient{
		Repos: map[string]hf.Repo{
			"bartowski/Qwen_Qwen3.6-35B-A3B-GGUF": {
				ID: "bartowski/Qwen_Qwen3.6-35B-A3B-GGUF",
				Siblings: []hf.File{
					// mtp- listed FIRST — without the auxiliary filter, the
					// substring match on q8_0 would pick this 2 GB draft.
					{RFilename: "mtp-Qwen_Qwen3.6-35B-A3B-Q8_0.gguf", LFS: &hf.LFSInfo{SHA256: "deadbeef", Size: 1_989_597_056}},
					// Real Q8_0 weights — this is what `add` must pick.
					{RFilename: "Qwen_Qwen3.6-35B-A3B-Q8_0.gguf", LFS: &hf.LFSInfo{SHA256: shaHex, Size: int64(len(body))}},
				},
			},
		},
		Bytes: map[string][]byte{
			"bartowski/Qwen_Qwen3.6-35B-A3B-GGUF/Qwen_Qwen3.6-35B-A3B-Q8_0.gguf": body,
		},
	}
	dl := &fakeDownloader{HFClient: hfc}
	store := newFakeModelStore()
	d := &Deps{
		DiskProbe:        &fakeDiskProbe{free: 200 << 30}, // 200 GiB — large enough for the 35B sparse body
		HardwareDetector: fakeHardwareDetector{Info: hardware.Info{RAMBytes: 64 * (1 << 30)}},
		HardwareJSONPath: filepath.Join(configDir, "hardware.json"),
		HFClient:         hfc,
		Downloader:       dl,
		QuantSelector:    SelectorAdapter{},
		ModelStore:       store,
		FS:               OSFileSystem{},
		ModelsConfigDir:  filepath.Join(configDir, "models"),
		SharedModelsDir:  shared,
		Now:              fakeNow,
	}

	if _, _, err := runRoot(t, d, "add", "bartowski/Qwen_Qwen3.6-35B-A3B-GGUF", "--quant", "Q8_0"); err != nil {
		t.Fatalf("expected add to succeed picking the real Q8_0 file; got: %v", err)
	}

	got, ok := store.M["qwen_qwen3.6-35b-a3b"]
	if !ok {
		t.Fatalf("metadata not persisted; have: %v", keys(store.M))
	}
	// The recorded SHA must be the REAL weights' SHA, not the mtp draft's.
	if got.SHA256 != shaHex {
		t.Errorf("recorded SHA = %q, want real-weights SHA %q (mtp draft was picked)",
			got.SHA256, shaHex)
	}
}

// keys returns the map keys for friendlier error messages.
func keys(m map[string]models.Metadata) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
