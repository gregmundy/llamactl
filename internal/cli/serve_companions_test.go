package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gregmundy/llamactl/internal/gguftest"
	"github.com/gregmundy/llamactl/internal/hardware"
	"github.com/gregmundy/llamactl/internal/safety"
	"github.com/gregmundy/llamactl/internal/server"
)

// writeCompanion writes a GGUF holding one tensor, the shape of a
// --ple-only export, and extends it sparsely to size bytes.
func writeCompanion(t *testing.T, dir, name, arch string, tensor string, size int64) string {
	t.Helper()
	body := gguftest.BuildWithTensors(t, 3,
		[]gguftest.Tensor{{Name: tensor, Dims: []uint64{4096, 1024}}},
		gguftest.KV{Key: "general.architecture", Type: gguftest.TypeString, Value: arch})
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(p, size); err != nil {
		t.Fatal(err)
	}
	return p
}

func withShardSupport(d *Deps) {
	d.ServerProber = fakeProberPhase3{Version: server.Version{Build: 4500}, Caps: server.Capabilities{Shard: true}}
}

// Companion weights passed through to llama-server load next to the model
// and sit in the same unified memory. The gate counts each file at its
// size on disk, before the port is allocated or a plist is written, on
// 24 and 48 GiB hosts, and --force still overrides.
func TestServeCompanionsCountInMemoryGate(t *testing.T) {
	const id = "qwen2.5-7b-instruct"
	for _, ram := range []int64{24 << 30, 48 << 30} {
		dir := t.TempDir()
		ple := writeCompanion(t, dir, "ple-qwen-Q8_0.gguf", "qwen2", "per_layer_token_embd.weight", 2<<30)
		shard := writeCompanion(t, dir, "token-embd.gguf", "qwen2", "token_embd.weight", 1<<30)
		mmproj := writeCompanion(t, dir, "mmproj-F16.gguf", "clip", "v.patch_embd.weight", 1<<30)
		for _, tc := range []struct {
			name  string
			extra []string
			total int64
		}{
			{"--ple and --mmproj", []string{"--ple", ple, "--mmproj", mmproj}, 3 << 30},
			{"--shard= comma list", []string{"--shard=" + ple + "," + shard}, 3 << 30},
			{"repeated, short -mm", []string{"--ple", ple, "--shard", shard, "-mm", mmproj}, 4 << 30},
			{"same file twice counts once", []string{"--ple", ple, "--shard", ple}, 2 << 30},
		} {
			d, _, ports := makeServeDeps(t)
			withShardSupport(d)
			d.HardwareDetector = fakeHardwareDetector{Info: hardware.Info{RAMBytes: uint64(ram)}}
			writeContextGGUF(t, d, 32, 4<<30, 16384)

			// Main model alone: 4 GiB file + 2 GiB f16 KV at 16384.
			main := safety.LoadEstimateWithKV(4<<30, 2<<30)
			probe := &fakeRunningSetProbe{runs: []safety.Run{{ID: "other", RSS: safety.MemoryBudget(ram, safety.DefaultReserveBytes) - main - tc.total + 1}}}
			d.RunningSetProbe = probe
			args := append([]string{"serve", id, "--detach", "--ctx", "16384", "--"}, tc.extra...)

			_, _, err := runRoot(t, d, args...)
			if !errors.Is(err, ErrUserError) || !strings.Contains(err.Error(), "companions") {
				t.Errorf("%d GiB %s: one byte over with companions should be refused with a breakdown; got %v", ram>>30, tc.name, err)
			}
			if len(ports.Allocated) != 0 {
				t.Errorf("%d GiB %s: refused serve reached port allocation", ram>>30, tc.name)
			}
			if _, err := os.Stat(filepath.Join(d.LaunchAgentsDir, "com.llamactl."+id+".plist")); err == nil {
				t.Errorf("%d GiB %s: refused serve wrote a plist", ram>>30, tc.name)
			}

			// Without the companions the model alone fits.
			if _, _, err := runRoot(t, d, "serve", id, "--detach", "--ctx", "16384"); err != nil {
				t.Errorf("%d GiB %s: the model alone fits; got %v", ram>>30, tc.name, err)
			}

			// --force overrides and prints the breakdown.
			_, stderr, err := runRoot(t, d, append(args[:5:5], append([]string{"--force", "--"}, tc.extra...)...)...)
			if err != nil || !strings.Contains(stderr, "companions") {
				t.Errorf("%d GiB %s: --force should proceed with a warning; err=%v stderr=%q", ram>>30, tc.name, err, stderr)
			}

			// Exactly at budget: allowed, and the flags reach llama-server
			// unchanged, after llamactl's own.
			probe.runs[0].RSS--
			argv := servedArgv(t, d, args...)
			if got := strings.Join(argv[len(argv)-len(tc.extra):], " "); got != strings.Join(tc.extra, " ") {
				t.Errorf("%d GiB %s: argv tail = %q, want %q", ram>>30, tc.name, got, strings.Join(tc.extra, " "))
			}
		}
	}
}

// Companions that can't be sized or won't load are refused before the
// port is allocated or a plist is written, rather than estimated as zero.
func TestServeCompanionsRejected(t *testing.T) {
	const id = "qwen2.5-7b-instruct"
	dir := t.TempDir()
	ple := writeCompanion(t, dir, "ple-qwen-Q8_0.gguf", "qwen2", "per_layer_token_embd.weight", 2<<30)
	wrongArch := writeCompanion(t, dir, "ple-llama-Q8_0.gguf", "llama", "per_layer_token_embd.weight", 1<<30)
	garbage := filepath.Join(dir, "garbage.gguf")
	if err := os.WriteFile(garbage, []byte("not a gguf at all"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		extra    []string
		noShard  bool
		wantErrs []string
	}{
		{"missing file", []string{"--ple", filepath.Join(dir, "absent.gguf")}, false, []string{"absent.gguf"}},
		{"missing projector", []string{"--mmproj", filepath.Join(dir, "mmproj-absent.gguf")}, false, []string{"mmproj-absent.gguf"}},
		{"not a GGUF", []string{"--shard", garbage}, false, []string{"garbage.gguf", "GGUF"}},
		{"directory", []string{"-mm", dir}, false, []string{dir}},
		{"different architecture", []string{"--ple", wrongArch}, false, []string{"llama", "qwen2"}},
		{"server without --ple", []string{"--ple", ple}, true, []string{"--ple", "llamavm"}},
		{"server without --shard", []string{"--shard=" + ple}, true, []string{"--shard"}},
		{"projector by URL", []string{"--mmproj-url", "https://example.invalid/mmproj.gguf"}, false, []string{"--mmproj-url", "--mmproj"}},
		{"flag without a file", []string{"--ple"}, false, []string{"--ple"}},
		{"empty list entry", []string{"--ple=" + ple + ","}, false, []string{"--ple"}},
		{"relative path detached", []string{"--ple", "ple-qwen-Q8_0.gguf"}, false, []string{"absolute path"}},
	} {
		d, _, ports := makeServeDeps(t)
		if !tc.noShard {
			withShardSupport(d)
		}
		writeContextGGUF(t, d, 32, 4<<30, 16384)
		_, _, err := runRoot(t, d, append([]string{"serve", id, "--detach", "--"}, tc.extra...)...)
		if !errors.Is(err, ErrUserError) {
			t.Errorf("%s: want ErrUserError, got %v", tc.name, err)
			continue
		}
		for _, want := range tc.wantErrs {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error should mention %q; got: %v", tc.name, want, err)
			}
		}
		if len(ports.Allocated) != 0 {
			t.Errorf("%s: rejected serve reached port allocation", tc.name)
		}
		if _, err := os.Stat(filepath.Join(d.LaunchAgentsDir, "com.llamactl."+id+".plist")); err == nil {
			t.Errorf("%s: rejected serve wrote a plist", tc.name)
		}
	}
}

// The foreground path runs the same gate before exec. The resolver points
// at a path that doesn't exist, so a regression fails to exec rather than
// starting a real llama-server.
func TestServeForegroundCompanionsCountInMemoryGate(t *testing.T) {
	const id = "qwen2.5-7b-instruct"
	d, _, ports := makeServeDeps(t)
	withShardSupport(d)
	d.ServerResolver = fakeResolverPhase3{Path: filepath.Join(t.TempDir(), "no-such-llama-server")}
	d.HardwareDetector = fakeHardwareDetector{Info: hardware.Info{RAMBytes: 24 << 30}}
	writeContextGGUF(t, d, 32, 4<<30, 16384)
	ple := writeCompanion(t, t.TempDir(), "ple-qwen-Q8_0.gguf", "qwen2", "per_layer_token_embd.weight", 2<<30)
	main := safety.LoadEstimateWithKV(4<<30, 2<<30)
	d.RunningSetProbe = &fakeRunningSetProbe{runs: []safety.Run{{ID: "other", RSS: safety.MemoryBudget(24<<30, safety.DefaultReserveBytes) - main - (2 << 30) + 1}}}

	_, _, err := runRoot(t, d, "serve", id, "--ctx", "16384", "--", "--ple", ple)
	if !errors.Is(err, ErrUserError) || !strings.Contains(err.Error(), "companions") {
		t.Errorf("foreground serve one byte over with a PLE table should be refused; got %v", err)
	}
	if len(ports.Allocated) != 0 {
		t.Error("refused foreground serve reached port allocation")
	}
}
