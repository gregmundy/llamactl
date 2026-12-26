package cli

import (
	"fmt"
	"net"
	"regexp"
	"strings"
)

// ownedFlags are llama-server flags llamactl sets itself and reads back
// out of the plist (status, doctor, port allocation, the memory gate).
// Passing one after `--` would leave llamactl's view of the service
// wrong, so each is refused with a pointer to the llamactl way to set it.
var ownedFlags = map[string]string{
	"--model":          "the model is the <model-id> argument",
	"-m":               "the model is the <model-id> argument",
	"--model-url":      "the model is the <model-id> argument (install it with `llamactl add`)",
	"-mu":              "the model is the <model-id> argument (install it with `llamactl add`)",
	"--hf-repo":        "the model is the <model-id> argument (install it with `llamactl add`)",
	"-hf":              "the model is the <model-id> argument (install it with `llamactl add`)",
	"-hfr":             "the model is the <model-id> argument (install it with `llamactl add`)",
	"--host":           "use `serve --host` or `llamactl config set bind_host`",
	"--port":           "use `serve --port` or `llamactl config set default_port`",
	"--ctx-size":       "use `serve --ctx` so the memory gate sees the same value",
	"-c":               "use `serve --ctx` so the memory gate sees the same value",
	"--api-key":        "use `llamactl config set api_key` or LLAMACTL_API_KEY",
	"--api-key-file":   "use `llamactl config set api_key` or LLAMACTL_API_KEY",
	"--model-draft":    "use `serve --draft <model-id>`",
	"-md":              "use `serve --draft <model-id>`",
	"--ctx-size-draft": "use `serve --draft <model-id>`",
	"-cd":              "use `serve --draft <model-id>`",
}

// recipeFlagSpellings maps every spelling llama-server accepts for a
// flag recipes.FlagsFor emits to the spelling FlagsFor uses. When a
// passthrough arg names one of these, the recipe's copy is dropped so
// the plist carries a single value.
var recipeFlagSpellings = map[string]string{
	"--n-gpu-layers": "--n-gpu-layers",
	"--gpu-layers":   "--n-gpu-layers",
	"-ngl":           "--n-gpu-layers",
	"--cache-type-k": "--cache-type-k",
	"-ctk":           "--cache-type-k",
	"--cache-type-v": "--cache-type-v",
	"-ctv":           "--cache-type-v",
	"--threads":      "--threads",
	"-t":             "--threads",
	"--mlock":        "--mlock",
	"--load-mode":    "--load-mode",
	"-lm":            "--load-mode",
	"--lazy-mode":    "--lazy-mode",
	"-lzm":           "--lazy-mode",
	"--flash-attn":   "--flash-attn",
	"-fa":            "--flash-attn",
	"--metrics":      "--metrics",
	"--temp":         "--temp",
	"--temperature":  "--temp",
	"--top-p":        "--top-p",
	"--top-k":        "--top-k",
	"--predict":      "--predict",
	"--n-predict":    "--predict",
	"-n":             "--predict",
	"--reasoning":    "--reasoning",
	"-rea":           "--reasoning",
}

// flagName returns the flag part of a passthrough token: "--port=9" →
// "--port". Tokens that aren't flags (values, negative numbers) return "".
func flagName(tok string) string {
	if len(tok) < 2 || tok[0] != '-' {
		return ""
	}
	if tok[1] >= '0' && tok[1] <= '9' || tok[1] == '.' {
		return "" // negative number, e.g. the value of --predict -1
	}
	if i := strings.IndexByte(tok, '='); i >= 0 {
		return tok[:i]
	}
	return tok
}

// validatePassthrough refuses passthrough args that set a flag llamactl
// owns.
func validatePassthrough(extra []string) error {
	for _, tok := range extra {
		name := flagName(tok)
		if hint, owned := ownedFlags[name]; owned {
			return fmt.Errorf("%w: %s can't be passed through to llama-server: %s",
				ErrUserError, name, hint)
		}
	}
	return nil
}

// mergePassthrough appends extra to argv, first dropping any flag in
// argv that extra sets again (in any spelling). argv must be the output
// of recipes.FlagsFor plus llamactl's own additions: its values never
// start with "-", which is how a flag's value is told from the next flag.
func mergePassthrough(argv, extra []string) []string {
	if len(extra) == 0 {
		return argv
	}
	override := map[string]bool{}
	for _, tok := range extra {
		if canonical, ok := recipeFlagSpellings[flagName(tok)]; ok {
			override[canonical] = true
		}
	}
	out := make([]string, 0, len(argv)+len(extra))
	for i := 0; i < len(argv); i++ {
		if override[argv[i]] {
			if i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "-") {
				i++ // skip the dropped flag's value
			}
			continue
		}
		out = append(out, argv[i])
	}
	return append(out, extra...)
}

var hostnameRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$`)

// validateBindHost checks a llama-server --host value: one or more
// comma-separated IPs, hostnames, or UNIX socket paths ending in .sock.
func validateBindHost(host string) error {
	for _, part := range strings.Split(host, ",") {
		switch {
		case part == "":
			return fmt.Errorf("%w: bind host %q has an empty entry", ErrUserError, host)
		case strings.HasSuffix(part, ".sock") && !strings.ContainsAny(part, " \t"):
		case net.ParseIP(part) != nil:
		case hostnameRe.MatchString(part):
		default:
			return fmt.Errorf("%w: bind host %q is not an IP address, hostname, or .sock path (examples: 127.0.0.1, 0.0.0.0, 127.0.0.1,100.64.0.7)",
				ErrUserError, part)
		}
	}
	return nil
}

// bindReachesLoopback reports whether a --host value accepts connections
// to localhost, which is how status and the telemetry sidecar reach
// llama-server.
func bindReachesLoopback(host string) bool {
	for _, part := range strings.Split(host, ",") {
		if part == "localhost" {
			return true
		}
		if ip := net.ParseIP(part); ip != nil && (ip.IsLoopback() || ip.IsUnspecified()) {
			return true
		}
	}
	return false
}

// endpointHost picks the host to print in the "endpoint http://…" line.
func endpointHost(host string) string {
	if bindReachesLoopback(host) {
		return "localhost"
	}
	first, _, _ := strings.Cut(host, ",")
	if ip := net.ParseIP(first); ip != nil && ip.To4() == nil {
		return "[" + first + "]"
	}
	return first
}

// passthroughValue returns the value a passthrough flag was given, in
// either "--flag value" or "--flag=value" form, trying each spelling.
// The last occurrence wins, as it does in llama-server.
func passthroughValue(extra []string, spellings ...string) (string, bool) {
	want := map[string]bool{}
	for _, s := range spellings {
		want[s] = true
	}
	value, found := "", false
	for i, tok := range extra {
		if !want[flagName(tok)] {
			continue
		}
		if _, v, ok := strings.Cut(tok, "="); ok {
			value, found = v, true
		} else if i+1 < len(extra) && flagName(extra[i+1]) == "" {
			value, found = extra[i+1], true
		}
	}
	return value, found
}
