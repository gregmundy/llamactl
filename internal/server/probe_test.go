package server

import (
	"context"
	"errors"
	"io"
	"reflect"
	"testing"
)

// countingRunner counts how many times Run is called and returns canned
// stdout. Used to verify caching behavior in the prober.
type countingRunner struct {
	calls int
	out   string
	err   error
}

func (c *countingRunner) Run(_ context.Context, _ string, _ []string, _ string, stdout, _ io.Writer) error {
	c.calls++
	if c.err != nil {
		return c.err
	}
	_, _ = io.WriteString(stdout, c.out)
	return nil
}

func TestProbe_RunsOnceAndCaches(t *testing.T) {
	r := &countingRunner{out: "version: 4567 (a1b2c3d4)\n"}
	p := &Prober{Runner: r}

	v1, err := p.Probe(context.Background(), Invocation{Path: "/bin/llama-server"})
	if err != nil {
		t.Fatal(err)
	}
	v2, err := p.Probe(context.Background(), Invocation{Path: "/bin/llama-server"})
	if err != nil {
		t.Fatal(err)
	}
	if v1 != v2 {
		t.Fatalf("cache mismatch: %v vs %v", v1, v2)
	}
	if r.calls != 1 {
		t.Fatalf("expected one runner call, got %d", r.calls)
	}
}

func TestProbe_BinaryError(t *testing.T) {
	p := &Prober{Runner: &countingRunner{err: errors.New("exec failed")}}
	if _, err := p.Probe(context.Background(), Invocation{Path: "/bin/llama-server"}); err == nil {
		t.Fatal("expected error")
	}
}

func TestProbe_PathChangeInvalidatesCache(t *testing.T) {
	r := &countingRunner{out: "version: 4567 (a1b2c3d4)\n"}
	p := &Prober{Runner: r}
	if _, err := p.Probe(context.Background(), Invocation{Path: "/path/a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Probe(context.Background(), Invocation{Path: "/path/b"}); err != nil {
		t.Fatal(err)
	}
	if r.calls != 2 {
		t.Fatalf("expected two runner calls after path change, got %d", r.calls)
	}
}

// argvRunner records each call's executable and argv separately, so a
// path with spaces can't be confused with extra arguments.
type argvRunner struct {
	out   map[string]string // keyed by the last argument
	names []string
	argvs [][]string
}

func (a *argvRunner) Run(_ context.Context, name string, args []string, _ string, stdout, _ io.Writer) error {
	a.names = append(a.names, name)
	a.argvs = append(a.argvs, append([]string(nil), args...))
	if len(args) > 0 {
		_, _ = io.WriteString(stdout, a.out[args[len(args)-1]])
	}
	return nil
}

func TestProbe_UnifiedRunsServeVersion(t *testing.T) {
	const bin = "/Users/me/My Tools/llama"
	r := &argvRunner{out: map[string]string{"--version": unifiedServeVersion}}
	p := &Prober{Runner: r}
	v, err := p.Probe(context.Background(), Invocation{Path: bin, Prefix: []string{"serve-child"}})
	if err != nil {
		t.Fatal(err)
	}
	if v.Semver != "1.2.0-dev" || v.SHA != "5595b90" {
		t.Errorf("version = %+v", v)
	}
	if len(r.names) != 1 || r.names[0] != bin || !reflect.DeepEqual(r.argvs[0], []string{"serve-child", "--version"}) {
		t.Errorf("ran %q %q, want %q [serve-child --version]", r.names, r.argvs, bin)
	}
}

// The cache is keyed by executable AND prefix: probing bare `llama` (the
// multi-command front end) must not answer for `llama serve-child`.
func TestProbe_CacheKeyIncludesPrefix(t *testing.T) {
	r := &argvRunner{out: map[string]string{"--version": unifiedServeVersion}}
	p := &Prober{Runner: r}
	if _, err := p.Probe(context.Background(), Invocation{Path: "/x/llama"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Probe(context.Background(), Invocation{Path: "/x/llama", Prefix: []string{"serve-child"}}); err != nil {
		t.Fatal(err)
	}
	if len(r.argvs) != 2 {
		t.Fatalf("runner calls = %d, want 2 (prefix change must miss the cache)", len(r.argvs))
	}
}

// unifiedTopLevelHelp is real `llama --help` output (b13718): a command
// list with no server flags. Capabilities must ask `llama serve-child --help`.
const unifiedTopLevelHelp = `Usage: /x/llama <command> [options]

Available commands:
  serve           HTTP API server
  cli             Command-line interactive interface
  download        Download a model
  service         Manage the background server
  version         Show version
  licenses        Show third-party licenses
  help            Show available commands
`

// unifiedServeHelp is an excerpt of real `llama serve-child --help` output
// (b13718); it is the same server help `llama serve --help` prints.
const unifiedServeHelp = `----- common params -----

-h,    --help, --usage                  print usage and exit
--version                               show version and build info
-fa,   --flash-attn [on|off|auto]       set Flash Attention use ('on', 'off', or 'auto', default: 'auto')
                                        (env: LLAMA_ARG_FLASH_ATTN)
--rpc SERVERS                           comma-separated list of RPC servers (host:port)
                                        (env: LLAMA_ARG_RPC)
-lm,   --load-mode MODE                 model loading mode (default: auto)
                                        - auto: mmap, unless a device does not support it
`

func TestCapabilities_UnifiedRunsServeHelp(t *testing.T) {
	r := &argvRunner{}
	r.out = map[string]string{"--help": unifiedServeHelp}
	p := &Prober{Runner: r}
	caps, err := p.Capabilities(context.Background(), Invocation{Path: "/x/llama", Prefix: []string{"serve-child"}})
	if err != nil {
		t.Fatal(err)
	}
	if !caps.FlashAttnTristate || !caps.LoadMode {
		t.Errorf("caps = %+v, want tristate flash-attn and load-mode from serve-child --help", caps)
	}
	if !reflect.DeepEqual(r.argvs[0], []string{"serve-child", "--help"}) {
		t.Errorf("argv = %q, want [serve-child --help]", r.argvs[0])
	}
	if c := parseHelpForCaps(unifiedTopLevelHelp); c.FlashAttnTristate || c.LoadMode {
		t.Errorf("top-level llama --help should carry no server capabilities, got %+v", c)
	}
}
