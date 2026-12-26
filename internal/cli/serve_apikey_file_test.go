package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gregmundy/llamactl/internal/config"
	"github.com/gregmundy/llamactl/internal/launchd"
	"github.com/gregmundy/llamactl/internal/server"
)

// apiKeyFileDeps is a detached-serve setup on a build that accepts
// --api-key-file, with the config file in its own directory.
func apiKeyFileDeps(t *testing.T, key string) (*Deps, string) {
	t.Helper()
	d, ld, _ := makeServeDeps(t)
	d.ServerProber = fakeProberPhase3{Version: server.Version{Semver: "1.2.0"},
		Caps: server.Capabilities{FlashAttnTristate: true, LoadMode: true, APIKeyFile: true}}
	dir := filepath.Join(t.TempDir(), "llamactl")
	d.ConfigPath = filepath.Join(dir, "config.yaml")
	d.Config = &config.Config{APIKey: key}
	d.Getenv = func(string) string { return "" }
	ld.Services["com.llamactl.qwen2.5-7b-instruct"] = launchd.ServiceInfo{
		Label: "com.llamactl.qwen2.5-7b-instruct", PID: 12345, State: "running",
	}
	return d, dir
}

func TestServeAPIKeyGoesInAFileNotArgv(t *testing.T) {
	d, dir := apiKeyFileDeps(t, "sk-secret-value")
	argv := servedArgv(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if slices.Contains(argv, "--api-key") || slices.ContainsFunc(argv, func(a string) bool { return strings.Contains(a, "sk-secret-value") }) {
		t.Fatalf("API key on the command line: %v", argv)
	}
	path, ok := flagValue(argv, "--api-key-file")
	if !ok || path != filepath.Join(dir, "server-api-key") {
		t.Fatalf("--api-key-file = %q (%v)", path, ok)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "sk-secret-value\n" {
		t.Errorf("key file = %q, %v", data, err)
	}
	if fi, _ := os.Stat(path); fi == nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("key file mode = %v, want 0600", fi.Mode().Perm())
	}
	plist, _ := os.ReadFile(filepath.Join(d.LaunchAgentsDir, "com.llamactl.qwen2.5-7b-instruct.plist"))
	if strings.Contains(string(plist), "sk-secret-value") {
		t.Errorf("plist contains the key:\n%s", plist)
	}
	if !launchd.HasAPIKey(d.LaunchAgentsDir, "com.llamactl.qwen2.5-7b-instruct") {
		t.Error("doctor would report a public bind without an API key")
	}
}

func TestServeAPIKeyFileFollowsKeyChanges(t *testing.T) {
	d, dir := apiKeyFileDeps(t, "sk-old")
	servedArgv(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	d.Config.APIKey = "sk-new"
	servedArgv(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if data, _ := os.ReadFile(filepath.Join(dir, "server-api-key")); string(data) != "sk-new\n" {
		t.Errorf("key file = %q after the key changed", data)
	}
}

func TestServeAPIKeyStaysOnArgvForOldBuilds(t *testing.T) {
	d, dir := apiKeyFileDeps(t, "sk-old-build")
	d.ServerProber = fakeProberPhase3{Version: server.Version{Build: 4500}}
	argv := servedArgv(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
	if v, _ := flagValue(argv, "--api-key"); v != "sk-old-build" {
		t.Errorf("--api-key = %q", v)
	}
	if _, err := os.Stat(filepath.Join(dir, "server-api-key")); !os.IsNotExist(err) {
		t.Errorf("key file written for a build that can't read it: %v", err)
	}
}

// A key with a line break would be split into several keys, or a leading
// '#' would make llama-server skip it as a comment.
func TestServeAPIKeyThatCannotBeAFileLineStaysOnArgv(t *testing.T) {
	for _, key := range []string{"#starts-with-hash", "two\nlines"} {
		d, dir := apiKeyFileDeps(t, key)
		argv := servedArgv(t, d, "serve", "qwen2.5-7b-instruct", "--detach")
		// plistArgv reads one <string> per line, so check presence only.
		if !slices.Contains(argv, "--api-key") || slices.Contains(argv, "--api-key-file") {
			t.Errorf("%q: argv = %v", key, argv)
		}
		if _, err := os.Stat(filepath.Join(dir, "server-api-key")); !os.IsNotExist(err) {
			t.Errorf("%q: key file written: %v", key, err)
		}
	}
}
