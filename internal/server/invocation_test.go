package server

import (
	"reflect"
	"testing"
)

func TestInvocationForChoosesPrefixByExecutableName(t *testing.T) {
	cases := []struct {
		path       string
		wantPrefix []string
	}{
		{"/opt/homebrew/bin/llama-server", nil},
		{"/Users/me/.llamavm/versions/b13718/bin/llama-server", nil},
		{"/opt/homebrew/bin/llama", []string{"serve-child"}},
		{"/Users/me/My Tools/llama.cpp/bin/llama", []string{"serve-child"}},
		// Only the exact unified name counts; other llama-* tools are not servers.
		{"/opt/homebrew/bin/llama-cli", nil},
		{"/opt/homebrew/bin/ollama", nil},
	}
	for _, c := range cases {
		inv := InvocationFor(c.path)
		if inv.Path != c.path {
			t.Errorf("InvocationFor(%q).Path = %q", c.path, inv.Path)
		}
		if !reflect.DeepEqual(inv.Prefix, c.wantPrefix) {
			t.Errorf("InvocationFor(%q).Prefix = %q, want %q", c.path, inv.Prefix, c.wantPrefix)
		}
		if inv.Unified() != (c.wantPrefix != nil) {
			t.Errorf("InvocationFor(%q).Unified() = %v", c.path, inv.Unified())
		}
	}
}

func TestInvocationArgsPutsPrefixFirstWithoutAliasing(t *testing.T) {
	inv := Invocation{Path: "/x/llama", Prefix: make([]string, 1, 8)}
	inv.Prefix[0] = "serve-child"
	a := inv.Args("--version")
	b := inv.Args("--help")
	if !reflect.DeepEqual(a, []string{"serve-child", "--version"}) {
		t.Errorf("Args(--version) = %q", a)
	}
	if !reflect.DeepEqual(b, []string{"serve-child", "--help"}) {
		t.Errorf("Args(--help) = %q (first result was overwritten: %q)", b, a)
	}

	legacy := Invocation{Path: "/x/llama-server"}
	if got := legacy.Args("--port", "8080"); !reflect.DeepEqual(got, []string{"--port", "8080"}) {
		t.Errorf("legacy Args = %q", got)
	}
}

func TestInvocationKeyIncludesPrefix(t *testing.T) {
	bare := Invocation{Path: "/x/llama"}
	serve := Invocation{Path: "/x/llama", Prefix: []string{"serve-child"}}
	if bare.Key() == serve.Key() {
		t.Errorf("Key() must differ when only the prefix differs: %q", bare.Key())
	}
	// A path with a space must not collide with path + prefix.
	spaced := Invocation{Path: "/x/llama serve-child"}
	if spaced.Key() == serve.Key() {
		t.Errorf("Key() collides for %q and %q + serve-child", spaced.Path, serve.Path)
	}
}

func TestInvocationDisplayNames(t *testing.T) {
	legacy := Invocation{Path: "/opt/homebrew/bin/llama-server"}
	unified := Invocation{Path: "/opt/homebrew/bin/llama", Prefix: []string{"serve-child"}}
	if legacy.Name() != "llama-server" || unified.Name() != "llama serve-child" {
		t.Errorf("Name() = %q / %q", legacy.Name(), unified.Name())
	}
	if legacy.String() != "/opt/homebrew/bin/llama-server" {
		t.Errorf("legacy String() = %q", legacy.String())
	}
	if unified.String() != "/opt/homebrew/bin/llama serve-child" {
		t.Errorf("unified String() = %q", unified.String())
	}
}

func TestSplitProgramArguments(t *testing.T) {
	cases := []struct {
		name      string
		argv      []string
		wantInv   Invocation
		wantFlags []string
	}{
		{
			name:      "legacy",
			argv:      []string{"/opt/homebrew/bin/llama-server", "--model", "/m.gguf", "--port", "8080"},
			wantInv:   Invocation{Path: "/opt/homebrew/bin/llama-server"},
			wantFlags: []string{"--model", "/m.gguf", "--port", "8080"},
		},
		{
			name:      "unified",
			argv:      []string{"/Users/me/.llamavm/versions/b13718/bin/llama", "serve-child", "--model", "/m.gguf", "--port", "8080"},
			wantInv:   Invocation{Path: "/Users/me/.llamavm/versions/b13718/bin/llama", Prefix: []string{"serve-child"}},
			wantFlags: []string{"--model", "/m.gguf", "--port", "8080"},
		},
		{
			name:      "unified path with spaces",
			argv:      []string{"/Users/me/My Tools/llama", "serve-child", "--port", "8080"},
			wantInv:   Invocation{Path: "/Users/me/My Tools/llama", Prefix: []string{"serve-child"}},
			wantFlags: []string{"--port", "8080"},
		},
		{
			name:      "llama without serve-child is not a server prefix",
			argv:      []string{"/x/llama", "--port", "8080"},
			wantInv:   Invocation{Path: "/x/llama"},
			wantFlags: []string{"--port", "8080"},
		},
		{
			name:      "program only",
			argv:      []string{"/x/llama-server"},
			wantInv:   Invocation{Path: "/x/llama-server"},
			wantFlags: nil,
		},
		{
			name:    "empty",
			argv:    nil,
			wantInv: Invocation{},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			inv, flags := SplitProgramArguments(c.argv)
			if !reflect.DeepEqual(inv, c.wantInv) {
				t.Errorf("inv = %#v, want %#v", inv, c.wantInv)
			}
			if !reflect.DeepEqual(flags, c.wantFlags) {
				t.Errorf("flags = %q, want %q", flags, c.wantFlags)
			}
		})
	}
}

// `llama serve` with a model hands it to a shared background router, so
// no invocation llamactl builds or accepts may use it.
func TestInvocationValidateRejectsRouterServe(t *testing.T) {
	ok := []Invocation{
		{Path: "/opt/homebrew/bin/llama-server"},
		{Path: "/Users/me/My Tools/llama", Prefix: []string{"serve-child"}},
		InvocationFor("/opt/homebrew/bin/llama"),
	}
	for _, inv := range ok {
		if err := inv.Validate(); err != nil {
			t.Errorf("Validate(%#v) = %v, want nil", inv, err)
		}
	}
	bad := []Invocation{
		{Path: "/opt/homebrew/bin/llama", Prefix: []string{"serve"}},
		{Path: "/opt/homebrew/bin/llama"}, // bare llama is the command front end
		{Path: "/opt/homebrew/bin/llama", Prefix: []string{"service", "run"}},
		{Path: "/x/llama-server", Prefix: []string{"serve"}},
		{},
	}
	for _, inv := range bad {
		if err := inv.Validate(); err == nil {
			t.Errorf("Validate(%#v) = nil, want an error", inv)
		}
	}
}

func TestSplitProgramArgumentsLeavesRouterServeAlone(t *testing.T) {
	inv, flags := SplitProgramArguments([]string{"/x/llama", "serve", "--port", "1"})
	if inv.Unified() || !reflect.DeepEqual(flags, []string{"serve", "--port", "1"}) {
		t.Errorf("got %#v %q; only serve-child is a server prefix", inv, flags)
	}
}
