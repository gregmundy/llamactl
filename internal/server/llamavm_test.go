package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// llamavmHome builds a fake home with a llamavm layout: shims for
// llama-server, the given installed tags, and `current` set to active
// ("" leaves it absent).
func llamavmHome(t *testing.T, active string, installed ...string) (home, shim string) {
	t.Helper()
	home = t.TempDir()
	root := filepath.Join(home, ".llamavm")
	shim = filepath.Join(root, "shims", "llama-server")
	mustWrite(t, shim, "shim")
	for _, tag := range installed {
		mustWrite(t, filepath.Join(root, "versions", tag, "bin", "llama-server"), "real "+tag)
	}
	if active != "" {
		mustWrite(t, filepath.Join(root, "current"), active+"\n")
	}
	return home, shim
}

func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestPinLlamavmShim_NotAShim(t *testing.T) {
	home, _ := llamavmHome(t, "v1.0.0", "v1.0.0")
	pin, isShim, err := PinLlamavmShim("/opt/homebrew/bin/llama-server", home)
	if err != nil || isShim || pin != (LlamavmPin{}) {
		t.Errorf("non-shim path: pin=%+v isShim=%v err=%v, want zero/false/nil", pin, isShim, err)
	}
}

func TestPinLlamavmShim_ResolvesCurrent(t *testing.T) {
	home, shim := llamavmHome(t, "v1.0.0", "b9222", "v1.0.0")
	pin, isShim, err := PinLlamavmShim(shim, home)
	if err != nil || !isShim {
		t.Fatalf("isShim=%v err=%v", isShim, err)
	}
	want := filepath.Join(home, ".llamavm", "versions", "v1.0.0", "bin", "llama-server")
	if pin.Tag != "v1.0.0" || pin.Binary != want {
		t.Errorf("pin = %+v, want tag v1.0.0 binary %s", pin, want)
	}
}

// A detached service runs with the home directory as its working dir,
// so the shim would honor ~/.llama-version over ~/.llamavm/current.
func TestPinLlamavmShim_HomePinFileBeatsCurrent(t *testing.T) {
	home, shim := llamavmHome(t, "v1.0.0", "b9222", "v1.0.0")
	mustWrite(t, filepath.Join(home, ".llama-version"), "b9222\n")
	pin, _, err := PinLlamavmShim(shim, home)
	if err != nil {
		t.Fatal(err)
	}
	if pin.Tag != "b9222" {
		t.Errorf("tag = %q, want b9222 from ~/.llama-version", pin.Tag)
	}
}

func TestPinLlamavmShim_EmptyPinFileFallsBackToCurrent(t *testing.T) {
	home, shim := llamavmHome(t, "v1.0.0", "v1.0.0")
	mustWrite(t, filepath.Join(home, ".llama-version"), "  \n")
	pin, _, err := PinLlamavmShim(shim, home)
	if err != nil || pin.Tag != "v1.0.0" {
		t.Errorf("pin=%+v err=%v, want v1.0.0", pin, err)
	}
}

// The spike's failure: `current` names a version that isn't installed.
// Writing the shim into a KeepAlive plist would crash-loop forever.
func TestPinLlamavmShim_ActiveVersionNotInstalled(t *testing.T) {
	home, shim := llamavmHome(t, "b9222", "v1.0.0")
	_, isShim, err := PinLlamavmShim(shim, home)
	if !isShim || err == nil {
		t.Fatalf("isShim=%v err=%v, want true and an error", isShim, err)
	}
	if !strings.Contains(err.Error(), "b9222") {
		t.Errorf("error should name the missing version: %v", err)
	}
}

func TestPinLlamavmShim_NoActiveVersion(t *testing.T) {
	home, shim := llamavmHome(t, "", "v1.0.0")
	_, isShim, err := PinLlamavmShim(shim, home)
	if !isShim || err == nil {
		t.Fatalf("isShim=%v err=%v, want true and an error", isShim, err)
	}
}
