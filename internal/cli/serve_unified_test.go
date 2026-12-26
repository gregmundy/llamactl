package cli

import (
	"encoding/xml"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gregmundy/llamactl/internal/launchd"
	"github.com/gregmundy/llamactl/internal/server"
)

// plistProgramArguments returns the full ProgramArguments array of a run's plist.
func plistProgramArguments(t *testing.T, d *Deps, name string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(d.LaunchAgentsDir, "com.llamactl."+name+".plist"))
	if err != nil {
		t.Fatalf("read plist: %v", err)
	}
	var doc struct {
		Dict struct {
			Arrays []struct {
				Strings []string `xml:"string"`
			} `xml:"array"`
		} `xml:"dict"`
	}
	if err := xml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("parse plist: %v", err)
	}
	if len(doc.Dict.Arrays) == 0 {
		t.Fatalf("plist has no ProgramArguments")
	}
	return doc.Dict.Arrays[0].Strings
}

// useUnifiedLlamavmShim lays out llamavm with the unified executable:
// ~/.llamavm/shims/llama plus versions/<tag>/bin/llama per installed tag.
func useUnifiedLlamavmShim(t *testing.T, d *Deps, active string, installed ...string) (home string) {
	t.Helper()
	home = filepath.Join(t.TempDir(), "Home With Spaces")
	root := filepath.Join(home, ".llamavm")
	write := func(path, body string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	shim := filepath.Join(root, "shims", "llama")
	write(shim, "shim")
	for _, tag := range installed {
		write(filepath.Join(root, "versions", tag, "bin", "llama"), "real")
	}
	write(filepath.Join(root, "current"), active+"\n")
	d.ServerResolver = fakeResolverPhase3{Path: shim, Prefix: []string{"serve-child"}}
	d.UserHomeDir = func() (string, error) { return home, nil }
	return home
}

// A detached `llama serve-child` service stores the executable and the serve-child
// subcommand as separate ProgramArguments, ahead of the server flags.
func TestServeDetachedUnifiedWritesServeSubcommand(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	var probed []server.Invocation
	d.ServerResolver = fakeResolverPhase3{Path: "/opt/homebrew/bin/llama", Prefix: []string{"serve-child"}}
	d.ServerProber = fakeProberPhase3{Version: server.Version{Semver: "1.2.0-dev"}, Calls: &probed}

	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach"); err != nil {
		t.Fatalf("serve: %v", err)
	}
	argv := plistProgramArguments(t, d, "qwen2.5-7b-instruct")
	if len(argv) < 3 || argv[0] != "/opt/homebrew/bin/llama" || argv[1] != "serve-child" || !strings.HasPrefix(argv[2], "--") {
		t.Fatalf("ProgramArguments = %q, want [/opt/homebrew/bin/llama serve-child --...]", argv)
	}
	if n := strings.Count(strings.Join(argv, "\x00"), "\x00serve-child\x00"); n != 1 {
		t.Errorf("serve-child appears %d times in %q", n, argv)
	}
	want := server.Invocation{Path: "/opt/homebrew/bin/llama", Prefix: []string{"serve-child"}}
	if len(probed) == 0 {
		t.Fatal("prober never called")
	}
	for _, inv := range probed {
		if !reflect.DeepEqual(inv, want) {
			t.Errorf("probed %#v, want %#v", inv, want)
		}
	}
}

// Legacy services keep the exact old shape: no subcommand element.
func TestServeDetachedLegacyHasNoSubcommand(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	var probed []server.Invocation
	d.ServerProber = fakeProberPhase3{Version: server.Version{Build: 4500}, Calls: &probed}
	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach"); err != nil {
		t.Fatalf("serve: %v", err)
	}
	argv := plistProgramArguments(t, d, "qwen2.5-7b-instruct")
	if argv[0] != "/opt/homebrew/bin/llama-server" || argv[1] != "--model" {
		t.Errorf("ProgramArguments = %q, want llama-server followed directly by --model", argv)
	}
	for _, inv := range probed {
		if inv.Unified() {
			t.Errorf("legacy server probed with prefix: %#v", inv)
		}
	}
}

// The llamavm unified shim is pinned to the concrete versioned `llama`,
// keeping the serve-child subcommand; the pinned binary is what gets probed;
// and switching llamavm's active version afterward leaves the service
// definition alone.
func TestServeDetachedPinsUnifiedLlamavmShim(t *testing.T) {
	d, _, _ := makeServeDeps(t)
	home := useUnifiedLlamavmShim(t, d, "b13718", "b13718", "b13800")
	var probed []server.Invocation
	d.ServerProber = fakeProberPhase3{Version: server.Version{Semver: "1.2.0-dev"}, Calls: &probed}

	stdout, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	pinned := filepath.Join(home, ".llamavm", "versions", "b13718", "bin", "llama")
	argv := plistProgramArguments(t, d, "qwen2.5-7b-instruct")
	if argv[0] != pinned || argv[1] != "serve-child" {
		t.Fatalf("ProgramArguments start %q, want [%s serve-child]", argv[:2], pinned)
	}
	if !strings.Contains(stdout, "llama serve-child pinned to llamavm b13718") {
		t.Errorf("stdout should name the pinned command and tag:\n%s", stdout)
	}
	want := server.Invocation{Path: pinned, Prefix: []string{"serve-child"}}
	for _, inv := range probed {
		if !reflect.DeepEqual(inv, want) {
			t.Errorf("probed %#v, want the pinned %#v", inv, want)
		}
	}

	// `llamavm use b13800` changes the shim's target, not the service.
	before, _ := os.ReadFile(filepath.Join(d.LaunchAgentsDir, "com.llamactl.qwen2.5-7b-instruct.plist"))
	if err := os.WriteFile(filepath.Join(home, ".llamavm", "current"), []byte("b13800\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runRoot(t, d, "status"); err != nil {
		t.Fatalf("status: %v", err)
	}
	after, _ := os.ReadFile(filepath.Join(d.LaunchAgentsDir, "com.llamactl.qwen2.5-7b-instruct.plist"))
	if string(before) != string(after) {
		t.Errorf("plist changed after switching the llamavm version")
	}
}

func TestServeDetachedUnifiedRefusesUninstalledLlamavmVersion(t *testing.T) {
	d, ld, _ := makeServeDeps(t)
	// b13718 is active, but only an old tag without the unified binary exists.
	useUnifiedLlamavmShim(t, d, "b13718")
	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if !errors.Is(err, ErrUserError) || !strings.Contains(err.Error(), "b13718") {
		t.Fatalf("err = %v, want ErrUserError naming b13718", err)
	}
	if len(ld.Loaded) != 0 {
		t.Errorf("nothing may be loaded when the pinned llama is missing")
	}
}

// A resolved command that can't report its version is refused before
// anything is written or loaded.
func TestServeUnifiedFailedProbeRefuses(t *testing.T) {
	d, ld, _ := makeServeDeps(t)
	d.ServerResolver = fakeResolverPhase3{Path: "/opt/homebrew/bin/llama", Prefix: []string{"serve-child"}}
	d.ServerProber = fakeProberPhase3{ProbeErr: errors.New("unrecognized llama-server --version output: \"Error: unknown command 'serve-child'\"")}
	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if err == nil || !strings.Contains(err.Error(), "llama serve-child") {
		t.Fatalf("err = %v, want a probe error naming llama serve-child", err)
	}
	if len(ld.Loaded) != 0 {
		t.Errorf("no service may be loaded after a failed probe")
	}
	if _, statErr := os.Stat(filepath.Join(d.LaunchAgentsDir, "com.llamactl.qwen2.5-7b-instruct.plist")); statErr == nil {
		t.Errorf("no plist may be written after a failed probe")
	}
}

// status and stop work on a `llama serve-child` service exactly as on a
// llama-server one: they go by launchd label and PID, read the port and
// model from the plist, and use the run-name log.
func TestStatusAndStopUnifiedService(t *testing.T) {
	d, ld, _ := makeServeDeps(t)
	d.ServerResolver = fakeResolverPhase3{Path: "/Users/me/My Tools/llama", Prefix: []string{"serve-child"}}
	d.ProcInspector = &fakeProcInspector{RSSByPID: map[int]int64{4242: 1 << 30}}
	d.TokRateReader = &fakeTokRateReader{}
	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--name", "uni", "--port", "8091"); err != nil {
		t.Fatalf("serve: %v", err)
	}
	plistPath := filepath.Join(d.LaunchAgentsDir, "com.llamactl.uni.plist")
	ld.ListResult = []launchd.ServiceInfo{{Label: "com.llamactl.uni", PlistPath: plistPath, PID: 4242, State: "running"}}

	out, _, err := runRoot(t, d, "status", "--json")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	for _, want := range []string{`"name": "uni"`, `"model_id"`, `"port": 8091`, `"state": "running"`, `"pid": 4242`} {
		if !strings.Contains(out, want) {
			t.Errorf("status missing %s:\n%s", want, out)
		}
	}

	if _, _, err := runRoot(t, d, "stop", "uni"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if _, err := os.Stat(plistPath); !os.IsNotExist(err) {
		t.Errorf("plist should be gone after stop; err=%v", err)
	}
	if len(ld.Booted) == 0 || ld.Booted[len(ld.Booted)-1] != "com.llamactl.uni" {
		t.Errorf("stop should boot out com.llamactl.uni, booted %q", ld.Booted)
	}
}

// doctor names the full command and probes it with its prefix.
func TestDoctorReportsUnifiedServeCommand(t *testing.T) {
	deps := healthyDoctorDeps(t)
	deps.ServerResolver = &fakeResolver{res: server.Resolution{
		Path: "/opt/homebrew/bin/llama", Prefix: []string{"serve-child"}, Source: server.SourceBrew,
	}}
	prober := &fakeProber{ver: server.Version{Semver: "1.2.0-dev", SHA: "5595b90"}}
	deps.ServerProber = prober
	out, _, _ := runRoot(t, deps, "doctor")
	if !strings.Contains(out, "/opt/homebrew/bin/llama serve-child (via brew --prefix llama.cpp)") {
		t.Errorf("doctor should show the llama serve-child command:\n%s", out)
	}
	if len(prober.seen) == 0 {
		t.Fatal("doctor never probed the version")
	}
	for _, inv := range prober.seen {
		if !inv.Unified() || inv.Path != "/opt/homebrew/bin/llama" {
			t.Errorf("doctor probed %#v, want llama with the serve-child prefix", inv)
		}
	}
}

// No code path may launch `llama serve`: with a model it hands the model
// to llama.cpp's shared background router, which outlives the launchd
// job and keeps the port after `llamactl stop`.
func TestServeRefusesRouterServeInvocation(t *testing.T) {
	for _, detach := range []bool{false, true} {
		d, ld, _ := makeServeDeps(t)
		d.ServerResolver = fakeResolverPhase3{Path: "/opt/homebrew/bin/llama", Prefix: []string{"serve"}}
		args := []string{"serve", "qwen2.5-7b-instruct"}
		if detach {
			args = append(args, "--detach")
		}
		_, _, err := runRoot(t, d, args...)
		if !errors.Is(err, ErrUserError) || !strings.Contains(err.Error(), "serve-child") {
			t.Errorf("detach=%v: err = %v, want ErrUserError pointing at serve-child", detach, err)
		}
		if len(ld.Loaded) != 0 {
			t.Errorf("detach=%v: nothing may be loaded", detach)
		}
	}
}
