package cli

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/gregmundy/llamactl/internal/hardware"
	"github.com/gregmundy/llamactl/internal/launchd"
	"github.com/gregmundy/llamactl/internal/safety"
)

const reserveLabel = "com.llamactl.qwen2.5-7b-instruct"

// reserveDeps registers a running service for the model on port 8080
// whose llama-server still holds the port, as it does until serve boots
// it out.
func reserveDeps(t *testing.T, running bool) (*Deps, *fakePortAllocator) {
	t.Helper()
	d, ld, alloc := makeServeDeps(t)
	if err := os.MkdirAll(d.LaunchAgentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	own := `<plist><array><string>--port</string><string>8080</string></array></plist>`
	if err := os.WriteFile(filepath.Join(d.LaunchAgentsDir, reserveLabel+".plist"), []byte(own), 0o644); err != nil {
		t.Fatal(err)
	}
	pid := 0
	if running {
		pid = 12345
	}
	ld.Services[reserveLabel] = launchd.ServiceInfo{Label: reserveLabel, PID: pid, State: "running"}
	alloc.Returns = map[int]int{8080: 8081} // a probe sees 8080 taken
	return d, alloc
}

// On the Mac mini, `serve --detach --port 8080` of its running service
// moved it to 8081: the old llama-server still held 8080 when the port
// was probed, and was booted out right after.
func TestServeReserveKeepsItsOwnPort(t *testing.T) {
	for _, args := range [][]string{
		{"serve", "qwen2.5-7b-instruct", "--detach"},
		{"serve", "qwen2.5-7b-instruct", "--detach", "--port", "8080"},
	} {
		d, alloc := reserveDeps(t, true)
		argv := servedArgv(t, d, args...)
		if v, _ := flagValue(argv, "--port"); v != "8080" {
			t.Errorf("%v: --port = %s, want the service's own 8080", args, v)
		}
		if len(alloc.Allocated) != 0 {
			t.Errorf("%v: probed for a port although the service's own is being replaced: %v", args, alloc.Allocated)
		}
	}
}

// A registered service that isn't running doesn't hold its port, so a
// port that probes busy belongs to something else and is skipped.
func TestServeReserveOfStoppedServiceStillProbes(t *testing.T) {
	d, _ := reserveDeps(t, false)
	argv := servedArgv(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if v, _ := flagValue(argv, "--port"); v != "8081" {
		t.Errorf("--port = %s, want 8081", v)
	}
}

// A different requested port is probed as usual.
func TestServeReserveOnAnotherPortProbes(t *testing.T) {
	d, alloc := reserveDeps(t, true)
	servedArgv(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--port", "9000")
	if len(alloc.Allocated) != 1 || alloc.Allocated[0] != 9000 {
		t.Errorf("allocated %v, want one probe of 9000", alloc.Allocated)
	}
}

// The memory gate counted the running copy of the service it was about
// to replace: on the Mac mini, a 7.6 GiB Gemma refused its own restart
// (7.6 in use + 8.5 new > 10 GiB budget).
func TestServeReserveLeavesTheReplacedRunOutOfTheGate(t *testing.T) {
	d, _ := reserveDeps(t, true)
	d.HardwareDetector = fakeHardwareDetector{Info: hardware.Info{RAMBytes: 16 << 30}}
	writeModelGGUF(t, d, 28, 7_121_861_440)
	self := safety.Run{ID: "qwen2.5-7b-instruct", PID: 12345, RSS: 7 << 30}
	d.RunningSetProbe = &fakeRunningSetProbe{runs: []safety.Run{self}}
	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--ctx", "16384"); err != nil {
		t.Errorf("re-serve refused because of its own running copy: %v", err)
	}
	// Another run of the same size still counts.
	other := safety.Run{ID: "other", PID: 999, RSS: 7 << 30}
	d.RunningSetProbe = &fakeRunningSetProbe{runs: []safety.Run{self, other}}
	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--ctx", "16384"); !errors.Is(err, ErrUserError) {
		t.Errorf("another 7 GiB run should still be counted: %v", err)
	}
	// A foreground serve doesn't replace the detached service, so it counts.
	d.RunningSetProbe = &fakeRunningSetProbe{runs: []safety.Run{self}}
	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--ctx", "16384"); !errors.Is(err, ErrUserError) {
		t.Errorf("foreground serve next to the running service should be refused: %v", err)
	}
}
