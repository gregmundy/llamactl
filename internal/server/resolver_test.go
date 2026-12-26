package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gregmundy/llamactl/internal/testutil"
)

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestResolve_EnvVarWins(t *testing.T) {
	tmp := t.TempDir()
	envPath := filepath.Join(tmp, "from-env", "llama-server")
	touch(t, envPath)
	r := Resolver{
		Getenv: func(k string) string {
			if k == "LLAMACTL_LLAMA_SERVER_PATH" {
				return envPath
			}
			return ""
		},
		LookPath:   func(string) (string, error) { return "", errors.New("nope") },
		HomeDir:    tmp,
		ConfigPath: "/does/not/exist/config.yaml",
		Runner:     &testutil.FakeRunner{Errs: map[string]error{"brew --prefix llama.cpp": errors.New("nope")}},
	}
	res, err := r.Resolve(context.Background())
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.Path != envPath {
		t.Errorf("Path = %q, want %q", res.Path, envPath)
	}
	if res.Source != SourceEnv {
		t.Errorf("Source = %v, want SourceEnv", res.Source)
	}
}

func TestResolve_ConfigPathSecond(t *testing.T) {
	tmp := t.TempDir()
	cfgServer := filepath.Join(tmp, "from-cfg", "llama-server")
	touch(t, cfgServer)
	cfgFile := filepath.Join(tmp, "config.yaml")
	if err := os.WriteFile(cfgFile, []byte("llama_server_path: "+cfgServer+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := Resolver{
		Getenv:     func(string) string { return "" },
		LookPath:   func(string) (string, error) { return "", errors.New("nope") },
		HomeDir:    tmp,
		ConfigPath: cfgFile,
		Runner:     &testutil.FakeRunner{Errs: map[string]error{"brew --prefix llama.cpp": errors.New("nope")}},
	}
	res, err := r.Resolve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != cfgServer || res.Source != SourceConfig {
		t.Errorf("got Path=%q Source=%v", res.Path, res.Source)
	}
}

func TestResolve_PATHThird(t *testing.T) {
	r := Resolver{
		Getenv: func(string) string { return "" },
		LookPath: func(name string) (string, error) {
			if name == "llama-server" {
				return "/usr/local/bin/llama-server", nil
			}
			return "", errors.New("nope")
		},
		HomeDir:    "/no/such/home",
		ConfigPath: "/no/such/config",
		Runner:     &testutil.FakeRunner{Errs: map[string]error{"brew --prefix llama.cpp": errors.New("nope")}},
	}
	res, err := r.Resolve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != "/usr/local/bin/llama-server" || res.Source != SourcePATH {
		t.Errorf("got Path=%q Source=%v", res.Path, res.Source)
	}
}

func TestResolve_LlamavmShimFourth(t *testing.T) {
	tmp := t.TempDir()
	shim := filepath.Join(tmp, ".llamavm", "shims", "llama-server")
	touch(t, shim)
	r := Resolver{
		Getenv:     func(string) string { return "" },
		LookPath:   func(string) (string, error) { return "", errors.New("nope") },
		HomeDir:    tmp,
		ConfigPath: "/no/such",
		Runner:     &testutil.FakeRunner{Errs: map[string]error{"brew --prefix llama.cpp": errors.New("nope")}},
	}
	res, err := r.Resolve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != shim || res.Source != SourceLlamavmShim {
		t.Errorf("got Path=%q Source=%v", res.Path, res.Source)
	}
}

func TestResolve_BrewFifth(t *testing.T) {
	tmp := t.TempDir()
	brewPrefix := filepath.Join(tmp, "homebrew", "opt", "llama.cpp")
	brewBin := filepath.Join(brewPrefix, "bin", "llama-server")
	touch(t, brewBin)
	r := Resolver{
		Getenv:     func(string) string { return "" },
		LookPath:   func(string) (string, error) { return "", errors.New("nope") },
		HomeDir:    "/no/such",
		ConfigPath: "/no/such",
		Runner: &testutil.FakeRunner{Outputs: map[string]string{
			"brew --prefix llama.cpp": brewPrefix + "\n",
		}},
	}
	res, err := r.Resolve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != brewBin || res.Source != SourceBrew {
		t.Errorf("got Path=%q Source=%v", res.Path, res.Source)
	}
}

// Resolve must memoize successful results so back-to-back doctor checks
// (resolvable + version floor) don't repeat the LookPath/Stat work.
func TestResolverMemoizes(t *testing.T) {
	tmp := t.TempDir()
	envPath := filepath.Join(tmp, "from-env", "llama-server")
	touch(t, envPath)

	calls := 0
	r := &Resolver{
		Getenv: func(k string) string {
			if k == "LLAMACTL_LLAMA_SERVER_PATH" {
				calls++
				return envPath
			}
			return ""
		},
		LookPath:   func(string) (string, error) { return "", errors.New("nope") },
		HomeDir:    tmp,
		ConfigPath: "/does/not/exist/config.yaml",
		Runner:     &testutil.FakeRunner{Errs: map[string]error{"brew --prefix llama.cpp": errors.New("nope")}},
	}
	if _, err := r.Resolve(context.Background()); err != nil {
		t.Fatalf("first Resolve: %v", err)
	}
	if _, err := r.Resolve(context.Background()); err != nil {
		t.Fatalf("second Resolve: %v", err)
	}
	if calls != 1 {
		t.Fatalf("Getenv (LLAMACTL_LLAMA_SERVER_PATH) called %d times, want 1 (memoization missed)", calls)
	}
}

// Failed Resolves stay re-tryable — only successes are cached.
func TestResolverDoesNotCacheFailures(t *testing.T) {
	tmp := t.TempDir()
	envPath := filepath.Join(tmp, "from-env", "llama-server")

	lookups := 0
	r := &Resolver{
		Getenv: func(string) string { return "" },
		LookPath: func(string) (string, error) {
			lookups++
			return "", errors.New("nope")
		},
		HomeDir:    "/no/such",
		ConfigPath: "/no/such",
		Runner:     &testutil.FakeRunner{Errs: map[string]error{"brew --prefix llama.cpp": errors.New("not installed")}},
	}
	if _, err := r.Resolve(context.Background()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("first: want ErrNotFound, got %v", err)
	}
	// Now make it succeed.
	touch(t, envPath)
	r.Getenv = func(k string) string {
		if k == "LLAMACTL_LLAMA_SERVER_PATH" {
			return envPath
		}
		return ""
	}
	res, err := r.Resolve(context.Background())
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if res.Path != envPath {
		t.Errorf("Path = %q, want %q (failure was cached!)", res.Path, envPath)
	}
	if lookups < 1 {
		t.Errorf("LookPath calls = %d; expected at least 1 on the first (failing) Resolve", lookups)
	}
}

func TestResolve_NoneReturnsErrNotFound(t *testing.T) {
	r := Resolver{
		Getenv:     func(string) string { return "" },
		LookPath:   func(string) (string, error) { return "", errors.New("nope") },
		HomeDir:    "/no/such",
		ConfigPath: "/no/such",
		Runner:     &testutil.FakeRunner{Errs: map[string]error{"brew --prefix llama.cpp": errors.New("not installed")}},
	}
	_, err := r.Resolve(context.Background())
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

// unifiedServeVersion is real `llama serve-child --version` output from the
// unified executable in llama.cpp nightly b13718 (printed on stderr).
const unifiedServeVersion = "version: 1.2.0-dev (build 1, commit 5595b90)\nbuilt with AppleClang 21.0.0.21000503 for Darwin arm64\n"

// unknownCommandOutput is what that same `llama` prints for a subcommand
// it doesn't have (`llama nonsense --version`, exit 1).
const unknownCommandOutput = "Error: unknown command 'nonsense'\n"

func noBrew() *testutil.FakeRunner {
	return &testutil.FakeRunner{Errs: map[string]error{"brew --prefix llama.cpp": errors.New("nope")}}
}

// When both shapes are installed, the legacy llama-server stays the
// default and the unified binary is never even probed.
func TestResolve_LegacyWinsWhenBothPresent(t *testing.T) {
	r := noBrew()
	r.Outputs = map[string]string{"/usr/local/bin/llama serve-child --version": unifiedServeVersion}
	res, err := (&Resolver{
		Getenv: func(string) string { return "" },
		LookPath: func(name string) (string, error) {
			switch name {
			case "llama-server":
				return "/usr/local/bin/llama-server", nil
			case "llama":
				return "/usr/local/bin/llama", nil
			}
			return "", errors.New("nope")
		},
		HomeDir:    t.TempDir(),
		ConfigPath: "/no/such",
		Runner:     r,
	}).Resolve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != "/usr/local/bin/llama-server" || res.Prefix != nil || res.Source != SourcePATH {
		t.Errorf("got Path=%q Prefix=%q Source=%v, want the legacy llama-server", res.Path, res.Prefix, res.Source)
	}
	for _, c := range r.Calls {
		if strings.Contains(c, "serve-child --version") {
			t.Errorf("unified binary probed although legacy was found: %q", c)
		}
	}
}

// A legacy llamavm shim also beats a unified binary on $PATH.
func TestResolve_LegacyShimWinsOverUnifiedOnPATH(t *testing.T) {
	tmp := t.TempDir()
	shim := filepath.Join(tmp, ".llamavm", "shims", "llama-server")
	touch(t, shim)
	r := noBrew()
	r.Outputs = map[string]string{"/usr/local/bin/llama serve-child --version": unifiedServeVersion}
	res, err := (&Resolver{
		Getenv: func(string) string { return "" },
		LookPath: func(name string) (string, error) {
			if name == "llama" {
				return "/usr/local/bin/llama", nil
			}
			return "", errors.New("nope")
		},
		HomeDir:    tmp,
		ConfigPath: "/no/such",
		Runner:     r,
	}).Resolve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != shim || res.Prefix != nil {
		t.Errorf("got Path=%q Prefix=%q, want legacy shim %q", res.Path, res.Prefix, shim)
	}
}

func TestResolve_UnifiedOnPATHWhenNoLegacy(t *testing.T) {
	r := noBrew()
	r.Outputs = map[string]string{"/usr/local/bin/llama serve-child --version": unifiedServeVersion}
	res, err := (&Resolver{
		Getenv: func(string) string { return "" },
		LookPath: func(name string) (string, error) {
			if name == "llama" {
				return "/usr/local/bin/llama", nil
			}
			return "", errors.New("nope")
		},
		HomeDir:    t.TempDir(),
		ConfigPath: "/no/such",
		Runner:     r,
	}).Resolve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != "/usr/local/bin/llama" || !reflect.DeepEqual(res.Prefix, []string{"serve-child"}) || res.Source != SourcePATH {
		t.Errorf("got Path=%q Prefix=%q Source=%v", res.Path, res.Prefix, res.Source)
	}
	if got := res.Invocation(); got.Path != res.Path || !reflect.DeepEqual(got.Prefix, res.Prefix) {
		t.Errorf("Invocation() = %#v", got)
	}
}

func TestResolve_UnifiedLlamavmShimWhenNoLegacy(t *testing.T) {
	tmp := t.TempDir()
	shim := filepath.Join(tmp, ".llamavm", "shims", "llama")
	touch(t, shim)
	r := noBrew()
	r.Outputs = map[string]string{shim + " serve-child --version": unifiedServeVersion}
	res, err := (&Resolver{
		Getenv:     func(string) string { return "" },
		LookPath:   func(string) (string, error) { return "", errors.New("nope") },
		HomeDir:    tmp,
		ConfigPath: "/no/such",
		Runner:     r,
	}).Resolve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != shim || !reflect.DeepEqual(res.Prefix, []string{"serve-child"}) || res.Source != SourceLlamavmShim {
		t.Errorf("got Path=%q Prefix=%q Source=%v", res.Path, res.Prefix, res.Source)
	}
}

func TestResolve_UnifiedBrewWhenNoLegacy(t *testing.T) {
	tmp := t.TempDir()
	brewPrefix := filepath.Join(tmp, "Homebrew Cellar", "llama.cpp")
	brewBin := filepath.Join(brewPrefix, "bin", "llama")
	touch(t, brewBin)
	r := &testutil.FakeRunner{Outputs: map[string]string{
		"brew --prefix llama.cpp":          brewPrefix + "\n",
		brewBin + " serve-child --version": unifiedServeVersion,
	}}
	res, err := (&Resolver{
		Getenv:     func(string) string { return "" },
		LookPath:   func(string) (string, error) { return "", errors.New("nope") },
		HomeDir:    "/no/such",
		ConfigPath: "/no/such",
		Runner:     r,
	}).Resolve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != brewBin || !reflect.DeepEqual(res.Prefix, []string{"serve-child"}) || res.Source != SourceBrew {
		t.Errorf("got Path=%q Prefix=%q Source=%v", res.Path, res.Prefix, res.Source)
	}
	brewCalls := 0
	for _, c := range r.Calls {
		if c == "brew --prefix llama.cpp" {
			brewCalls++
		}
	}
	if brewCalls != 1 {
		t.Errorf("brew --prefix ran %d times, want 1 (reuse it for both shapes)", brewCalls)
	}
}

// A `llama` that can't verify `serve-child` (some other tool, an old build, a
// crash) is never chosen; with nothing else found, Resolve fails.
func TestResolve_UnverifiedUnifiedIsNotFound(t *testing.T) {
	cases := map[string]*testutil.FakeRunner{
		"unknown command": {Outputs: map[string]string{"/usr/local/bin/llama serve-child --version": unknownCommandOutput}},
		"exec error":      {Errs: map[string]error{"/usr/local/bin/llama serve-child --version": errors.New("exit status 1")}},
		"silent":          {},
	}
	for name, r := range cases {
		t.Run(name, func(t *testing.T) {
			if r.Errs == nil {
				r.Errs = map[string]error{}
			}
			r.Errs["brew --prefix llama.cpp"] = errors.New("nope")
			_, err := (&Resolver{
				Getenv: func(string) string { return "" },
				LookPath: func(name string) (string, error) {
					if name == "llama" {
						return "/usr/local/bin/llama", nil
					}
					return "", errors.New("nope")
				},
				HomeDir:    t.TempDir(),
				ConfigPath: "/no/such",
				Runner:     r,
			}).Resolve(context.Background())
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("err = %v, want ErrNotFound", err)
			}
		})
	}
}

// Explicitly configured unified executables run as `llama serve-child`,
// including paths with spaces, once `serve-child --version` answers.
func TestResolve_ExplicitUnifiedEnvAndConfig(t *testing.T) {
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "My Tools", "llama.cpp", "bin", "llama")
	touch(t, bin)

	r := noBrew()
	r.Outputs = map[string]string{bin + " serve-child --version": unifiedServeVersion}
	res, err := (&Resolver{
		Getenv: func(k string) string {
			if k == "LLAMACTL_LLAMA_SERVER_PATH" {
				return bin
			}
			return ""
		},
		LookPath:   func(string) (string, error) { return "/usr/local/bin/llama-server", nil },
		HomeDir:    tmp,
		ConfigPath: "/no/such",
		Runner:     r,
	}).Resolve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != bin || !reflect.DeepEqual(res.Prefix, []string{"serve-child"}) || res.Source != SourceEnv {
		t.Errorf("env: got Path=%q Prefix=%q Source=%v", res.Path, res.Prefix, res.Source)
	}
	if want := []string{bin + " serve-child --version"}; !reflect.DeepEqual(r.Calls, want) {
		t.Errorf("calls = %q, want only %q", r.Calls, want)
	}

	cfgFile := filepath.Join(tmp, "config.yaml")
	if err := os.WriteFile(cfgFile, []byte("llama_server_path: \""+bin+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r2 := noBrew()
	r2.Outputs = map[string]string{bin + " serve-child --version": unifiedServeVersion}
	res, err = (&Resolver{
		Getenv:     func(string) string { return "" },
		LookPath:   func(string) (string, error) { return "/usr/local/bin/llama-server", nil },
		HomeDir:    tmp,
		ConfigPath: cfgFile,
		Runner:     r2,
	}).Resolve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != bin || !reflect.DeepEqual(res.Prefix, []string{"serve-child"}) || res.Source != SourceConfig {
		t.Errorf("config: got Path=%q Prefix=%q Source=%v", res.Path, res.Prefix, res.Source)
	}
}

// An explicitly configured `llama` that can't run serve-child is refused
// with a clear error; Resolve must not quietly fall back to another
// server (here a llama-server on PATH).
func TestResolve_ExplicitUnifiedWithoutServeChildIsRefused(t *testing.T) {
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "My Tools", "llama")
	touch(t, bin)
	cases := map[string]*testutil.FakeRunner{
		"unknown command": {Outputs: map[string]string{bin + " serve-child --version": "Error: unknown command 'serve-child'\n"}},
		"exec error":      {Errs: map[string]error{bin + " serve-child --version": errors.New("exit status 1")}},
	}
	for name, r := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := (&Resolver{
				Getenv: func(k string) string {
					if k == "LLAMACTL_LLAMA_SERVER_PATH" {
						return bin
					}
					return ""
				},
				LookPath:   func(string) (string, error) { return "/usr/local/bin/llama-server", nil },
				HomeDir:    tmp,
				ConfigPath: "/no/such",
				Runner:     r,
			}).Resolve(context.Background())
			if !errors.Is(err, ErrUnifiedUnsupported) {
				t.Fatalf("err = %v, want ErrUnifiedUnsupported", err)
			}
			if errors.Is(err, ErrNotFound) {
				t.Errorf("must not look like not-found: %v", err)
			}
			for _, want := range []string{bin, "serve-child", "LLAMACTL_LLAMA_SERVER_PATH"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q should mention %q", err, want)
				}
			}
		})
	}
}

// An explicit legacy path keeps an empty prefix.
func TestResolve_ExplicitLegacyHasNoPrefix(t *testing.T) {
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "llama-server")
	touch(t, bin)
	res, err := (&Resolver{
		Getenv: func(k string) string {
			if k == "LLAMACTL_LLAMA_SERVER_PATH" {
				return bin
			}
			return ""
		},
		LookPath:   func(string) (string, error) { return "", errors.New("nope") },
		HomeDir:    tmp,
		ConfigPath: "/no/such",
		Runner:     noBrew(),
	}).Resolve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Prefix != nil || res.Invocation().Unified() {
		t.Errorf("Prefix = %q, want none for llama-server", res.Prefix)
	}
}
