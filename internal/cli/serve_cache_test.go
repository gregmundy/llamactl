package cli

import (
	"strconv"
	"strings"
	"testing"

	"github.com/gregmundy/llamactl/internal/hardware"
	"github.com/gregmundy/llamactl/internal/server"
)

var cacheCaps = server.Capabilities{FlashAttnTristate: true, LoadMode: true, CacheRAM: true}

func TestPlanPromptCache(t *testing.T) {
	const mib = int64(1) << 20
	for _, tc := range []struct {
		name     string
		extra    []string
		caps     server.Capabilities
		room     int64
		wantArgs string // "" = no flag added
		wantMiB  int64  // counted in the gate
		wantNote string // substring; "" = no note
	}{
		{"capped at the room", nil, cacheCaps, 1600 * mib, "--cache-ram 1536", 1536, "capped at 1.5 GiB (--cache-ram 1536)"},
		{"rounded down to 256 MiB", nil, cacheCaps, 1279 * mib, "--cache-ram 1024", 1024, "capped at 1 GiB"},
		{"no more than llama.cpp's default", nil, cacheCaps, 40 * gib, "--cache-ram 8192", 8192, ""},
		{"off below one step", nil, cacheCaps, 200 * mib, "--cache-ram 0", 0, "prompt cache off"},
		{"build without --cache-ram", nil, server.Capabilities{}, 4 * gib, "", 0, ""},
		{"user value counted", []string{"--cache-ram", "1024"}, cacheCaps, 200 * mib, "", 1024, ""},
		{"user short spelling", []string{"-cram=512"}, cacheCaps, 4 * gib, "", 512, ""},
		{"user value on an older build", []string{"--cache-ram", "2048"}, server.Capabilities{}, 0, "", 2048, ""},
		{"user disables it", []string{"--cache-ram", "0"}, cacheCaps, 4 * gib, "", 0, ""},
		{"user unlimited isn't counted", []string{"--cache-ram", "-1"}, cacheCaps, 4 * gib, "", 0, "grow without limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := planPromptCache(tc.extra, tc.caps, tc.room)
			if got := strings.Join(p.args, " "); got != tc.wantArgs {
				t.Errorf("args = %q, want %q", got, tc.wantArgs)
			}
			if p.bytes != tc.wantMiB*mib {
				t.Errorf("counted %d MiB, want %d", p.bytes/mib, tc.wantMiB)
			}
			if tc.wantNote == "" && p.note != "" || tc.wantNote != "" && !strings.Contains(p.note, tc.wantNote) {
				t.Errorf("note = %q, want %q", p.note, tc.wantNote)
			}
		})
	}
}

func cacheServeDeps(t *testing.T, ramGiB uint64, caps server.Capabilities) *Deps {
	t.Helper()
	d, _, _ := makeServeDeps(t)
	d.HardwareDetector = fakeHardwareDetector{Info: hardware.Info{RAMBytes: ramGiB << 30}}
	d.ServerProber = fakeProberPhase3{Version: server.Version{Semver: "1.2.0"}, Caps: caps}
	writeModelGGUF(t, d, 28, 6<<30)
	return d
}

// On the Mac mini, llama.cpp v1.2.0's 8 GiB default prompt cache grew a
// chat-driven Gemma server by 3 GB and pushed a 16 GB Mac into swap.
func TestServeCapsThePromptCacheOnASmallMac(t *testing.T) {
	d := cacheServeDeps(t, 16, cacheCaps)
	_, stderr, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--ctx", "8192")
	if err != nil {
		t.Fatal(err)
	}
	argv := plistArgv(t, d, "qwen2.5-7b-instruct")
	v, ok := flagValue(argv, "--cache-ram")
	n, err := strconv.Atoi(v)
	if !ok || err != nil || n%256 != 0 || n >= 8192 {
		t.Fatalf("--cache-ram = %q, want a 256 MiB multiple under the 8 GiB default: %v", v, argv)
	}
	if !strings.Contains(stderr, "prompt cache") {
		t.Errorf("stderr should explain the cap: %s", stderr)
	}
}

func TestServeLeavesTheDefaultCacheWhereItFits(t *testing.T) {
	d := cacheServeDeps(t, 64, cacheCaps)
	_, stderr, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--ctx", "8192")
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := flagValue(plistArgv(t, d, "qwen2.5-7b-instruct"), "--cache-ram"); v != "8192" {
		t.Errorf("--cache-ram = %q, want 8192", v)
	}
	if strings.Contains(stderr, "prompt cache") {
		t.Errorf("no note when nothing is capped: %s", stderr)
	}
}

func TestServeKeepsAUserCacheRAMAndCountsIt(t *testing.T) {
	d := cacheServeDeps(t, 16, cacheCaps)
	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--ctx", "8192", "--", "--cache-ram", "512"); err != nil {
		t.Fatal(err)
	}
	argv := plistArgv(t, d, "qwen2.5-7b-instruct")
	if n := flagCount(argv, "--cache-ram"); n != 1 {
		t.Errorf("--cache-ram set %d times: %v", n, argv)
	}
	if v, _ := flagValue(argv, "--cache-ram"); v != "512" {
		t.Errorf("--cache-ram = %q, want the user's 512", v)
	}
	// A cache that doesn't fit is refused like any other memory.
	d = cacheServeDeps(t, 16, cacheCaps)
	_, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--ctx", "8192", "--", "--cache-ram", "8192")
	if err == nil || !strings.Contains(err.Error(), "prompt cache") {
		t.Errorf("an 8 GiB cache on a 16 GiB Mac should be refused, listing the cache: %v", err)
	}
}

func TestServeWithoutCacheRAMSupportAddsNothing(t *testing.T) {
	d := cacheServeDeps(t, 16, server.Capabilities{FlashAttnTristate: true, LoadMode: true})
	if _, _, err := runRoot(t, d, "serve", "qwen2.5-7b-instruct", "--detach", "--ctx", "8192"); err != nil {
		t.Fatal(err)
	}
	if n := flagCount(plistArgv(t, d, "qwen2.5-7b-instruct"), "--cache-ram"); n != 0 {
		t.Errorf("--cache-ram added for a build without it")
	}
}
