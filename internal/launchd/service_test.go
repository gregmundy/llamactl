package launchd

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/gregmundy/llamactl/internal/testutil"
)

func TestServiceLoadInvokesBootstrap(t *testing.T) {
	r := &testutil.FakeRunner{}
	s := &Service{Runner: r, UID: 501}
	if err := s.Load(context.Background(), "/tmp/foo.plist"); err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := "launchctl bootstrap gui/501 /tmp/foo.plist"
	if len(r.Calls) != 1 || r.Calls[0] != want {
		t.Errorf("calls = %v, want [%q]", r.Calls, want)
	}
}

func TestServiceBootoutInvokesBootout(t *testing.T) {
	r := &testutil.FakeRunner{}
	s := &Service{Runner: r, UID: 501}
	if err := s.Bootout(context.Background(), "com.llamactl.foo"); err != nil {
		t.Fatalf("Bootout: %v", err)
	}
	want := "launchctl bootout gui/501/com.llamactl.foo"
	if len(r.Calls) != 1 || r.Calls[0] != want {
		t.Errorf("calls = %v, want [%q]", r.Calls, want)
	}
}

func TestServicePrintParsesLaunchctlOutput(t *testing.T) {
	output := `com.llamactl.qwen = {
	state = running
	pid = 12345
	last exit code = 0
	domain = gui/501
}
`
	r := &testutil.FakeRunner{
		Outputs: map[string]string{
			"launchctl print gui/501/com.llamactl.qwen": output,
		},
	}
	s := &Service{Runner: r, UID: 501}
	info, err := s.Print(context.Background(), "com.llamactl.qwen")
	if err != nil {
		t.Fatalf("Print: %v", err)
	}
	if info.PID != 12345 {
		t.Errorf("PID = %d, want 12345", info.PID)
	}
	if info.State != "running" {
		t.Errorf("State = %q, want running", info.State)
	}
	if info.LastExit != 0 {
		t.Errorf("LastExit = %d, want 0", info.LastExit)
	}
	if info.Label != "com.llamactl.qwen" {
		t.Errorf("Label = %q", info.Label)
	}
}

func TestServicePrintReturnsZeroPIDOnNonZeroExit(t *testing.T) {
	r := &testutil.FakeRunner{
		Errs: map[string]error{
			"launchctl print gui/501/com.llamactl.nope": errors.New("service does not exist"),
		},
	}
	s := &Service{Runner: r, UID: 501}
	info, err := s.Print(context.Background(), "com.llamactl.nope")
	if err != nil {
		t.Fatalf("Print should NOT return error for unloaded service: %v", err)
	}
	if info.PID != 0 {
		t.Errorf("PID = %d, want 0 for unloaded service", info.PID)
	}
	if info.Label != "com.llamactl.nope" {
		t.Errorf("Label = %q", info.Label)
	}
}

func TestServicePrintPartialOutput(t *testing.T) {
	// Service is loaded but spawning; no PID yet.
	output := `com.llamactl.qwen = {
	state = spawning
	domain = gui/501
}
`
	r := &testutil.FakeRunner{
		Outputs: map[string]string{
			"launchctl print gui/501/com.llamactl.qwen": output,
		},
	}
	s := &Service{Runner: r, UID: 501}
	info, err := s.Print(context.Background(), "com.llamactl.qwen")
	if err != nil {
		t.Fatalf("Print: %v", err)
	}
	if info.PID != 0 {
		t.Errorf("PID = %d, want 0", info.PID)
	}
	if info.State != "spawning" {
		t.Errorf("State = %q, want spawning", info.State)
	}
}

// reference imports so the file compiles
var _ = bytes.NewBuffer

// Captured from macOS 27 for a KeepAlive job whose program exits non-zero:
// launchd keeps the label registered between restarts, there is no pid
// line, and nested blocks carry their own "state = active" lines.
const crashLoopPrintOutput = `gui/501/com.llamactl.qwen = {
	active count = 0
	path = /Users/x/Library/LaunchAgents/com.llamactl.qwen.plist
	type = LaunchAgent
	state = spawn scheduled

	program = /bin/sh
	runs = 4
	last exit code = 3

	endpoints = {
		"com.example.a" = {
			state = active
		}
	}
}
`

func TestServicePrintCrashLoopIsLoadedWithoutPID(t *testing.T) {
	r := &testutil.FakeRunner{
		Outputs: map[string]string{
			"launchctl print gui/501/com.llamactl.qwen": crashLoopPrintOutput,
		},
	}
	s := &Service{Runner: r, UID: 501}
	info, err := s.Print(context.Background(), "com.llamactl.qwen")
	if err != nil {
		t.Fatalf("Print: %v", err)
	}
	if !info.Loaded {
		t.Errorf("Loaded = false, want true: launchctl print succeeded, so the label is registered")
	}
	if info.PID != 0 {
		t.Errorf("PID = %d, want 0", info.PID)
	}
	if info.State != "spawn scheduled" {
		t.Errorf("State = %q, want the job's own state %q, not a nested block's", info.State, "spawn scheduled")
	}
	if info.LastExit != 3 {
		t.Errorf("LastExit = %d, want 3", info.LastExit)
	}
}

func TestServicePrintUnloadedIsNotLoaded(t *testing.T) {
	r := &testutil.FakeRunner{
		Errs: map[string]error{
			"launchctl print gui/501/com.llamactl.nope": errors.New("exit status 113"),
		},
	}
	s := &Service{Runner: r, UID: 501}
	info, _ := s.Print(context.Background(), "com.llamactl.nope")
	if info.Loaded {
		t.Errorf("Loaded = true for a label launchctl doesn't know")
	}
}
