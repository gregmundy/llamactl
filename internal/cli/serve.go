package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gregmundy/llamactl/internal/gguf"
	"github.com/gregmundy/llamactl/internal/launchd"
	"github.com/gregmundy/llamactl/internal/models"
	"github.com/gregmundy/llamactl/internal/platform"
	"github.com/gregmundy/llamactl/internal/recipes"
	"github.com/gregmundy/llamactl/internal/safety"
	"github.com/gregmundy/llamactl/internal/server"
	"github.com/spf13/cobra"
)

const detachPollInterval = 250 * time.Millisecond
const detachPollDeadline = 5 * time.Second

// bootoutSettleDeadline caps how long runServeDetached waits for
// `launchctl bootout` to actually tear down the prior instance before
// it retries `launchctl bootstrap`. launchctl bootout returns before
// launchd finishes — bootstrap exit-5s if the label is still registered.
const bootoutSettleDeadline = 3 * time.Second

// runNameRe limits --name to a charset that's safe for launchd labels,
// plist filenames, log filenames, and shell display. Same shape model
// ids already use (qwen2.5-0.5b-instruct, llama3.1-8b, etc.). Must
// start with an alphanumeric so labels never begin with a dot or dash.
var runNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func validateRunName(name string) error {
	if !runNameRe.MatchString(name) {
		return fmt.Errorf("%w: run name %q invalid (must match %s)",
			ErrUserError, name, runNameRe.String())
	}
	return nil
}

// serveOpts carries everything `serve` resolves from its flags.
type serveOpts struct {
	ID      string // installed model id
	Name    string // run name; the launchd label is com.llamactl.<Name>
	Port    int
	Recipe  string
	Detach  bool
	DraftID string
	Force   bool

	// Host is the bind address ("" = recipes.DefaultHost).
	Host string
	// Ctx overrides the recipe's context size when > 0.
	Ctx int
	// Reasoning overrides the recipe's --reasoning value when non-empty.
	Reasoning string
	// Extra is appended to llama-server's argv after everything else.
	Extra []string
}

func newServeCmd(d *Deps) *cobra.Command {
	var port int
	var recipe string
	var detach bool
	var draftID string
	var runName string
	var forceFlag bool
	var host string
	var ctxSize int
	var reasoning string
	cmd := &cobra.Command{
		Use:   "serve <model-id> [flags] [-- <llama-server flags>]",
		Short: "Start llama-server for an installed model",
		Long: `Start llama-server for an installed model.

Flags come from the recipe (--recipe). --ctx, --reasoning and --host
override single settings without changing the rest of the recipe.

Anything after "--" is passed to llama-server as-is and goes last, so it
wins over the recipe:

  llamactl serve qwen3-8b --recipe agent --ctx 16384 --detach -- --cache-reuse 256 --parallel 2

With --detach the full command line is stored in the LaunchAgent, so the
service restarts with the same flags.`,
		Args: func(cmd *cobra.Command, args []string) error {
			n := len(args)
			if dash := cmd.ArgsLenAtDash(); dash >= 0 {
				n = dash
			}
			if n != 1 {
				return fmt.Errorf("%w: serve takes exactly one <model-id>, got %d (llama-server flags go after \"--\")", ErrUserError, n)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			// Default name = model id. Lets single-instance users see no
			// surprise and lets multi-instance users disambiguate
			// (e.g. same model at different recipes / ports).
			name := runName
			if name == "" {
				name = args[0]
			}
			if err := validateRunName(name); err != nil {
				return err
			}
			// Config supplies defaults for flags the user didn't pass.
			if d.Config != nil {
				if !cmd.Flags().Changed("port") && d.Config.DefaultPort > 0 {
					port = d.Config.DefaultPort
				}
				if !cmd.Flags().Changed("host") {
					host = d.Config.BindHost
				}
			}
			if cmd.Flags().Changed("ctx") && ctxSize <= 0 {
				return fmt.Errorf("%w: --ctx must be a positive token count, got %d", ErrUserError, ctxSize)
			}
			return runServe(cmd.Context(), d, serveOpts{
				ID: args[0], Name: name, Port: port, Recipe: recipe,
				Detach: detach, DraftID: draftID, Force: forceFlag,
				Host: host, Ctx: ctxSize, Reasoning: reasoning,
				Extra: args[1:],
			})
		},
	}
	cmd.Flags().IntVar(&port, "port", 8080, "TCP port for the OpenAI-compatible endpoint (default from config default_port, else 8080)")
	cmd.Flags().StringVar(&recipe, "recipe", recipes.DefaultRecipe, "chat | code | long-context | xl-context | low-memory | agent | thinking")
	cmd.Flags().BoolVar(&detach, "detach", false, "register a launchd LaunchAgent and return")
	cmd.Flags().StringVar(&draftID, "draft", "", "draft model id for speculative decoding (must be installed)")
	cmd.Flags().StringVar(&runName, "name", "", "run name (defaults to <model-id>; lets you run the same model multiple times in parallel)")
	cmd.Flags().BoolVar(&forceFlag, "force", false, "bypass the memory gate (you've been warned)")
	cmd.Flags().StringVar(&host, "host", "", "address to listen on, e.g. 127.0.0.1 or 127.0.0.1,<tailnet-ip> (default from config bind_host, else 0.0.0.0)")
	cmd.Flags().IntVar(&ctxSize, "ctx", 0, "context size in tokens (default: the recipe's)")
	cmd.Flags().StringVar(&reasoning, "reasoning", "", "on | off | auto: thinking for reasoning-capable models (default: the recipe's)")

	// Tab completion: positional is an installed model id; --recipe is a
	// small static set; --draft is also an installed id but filters out
	// whatever the positional already chose (a model can't draft itself).
	cmd.ValidArgsFunction = completeInstalledModels(d)
	_ = cmd.RegisterFlagCompletionFunc("recipe", completeRecipeNames)
	_ = cmd.RegisterFlagCompletionFunc("draft", func(c *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		var mainID string
		if len(args) > 0 {
			mainID = args[0]
		}
		return completeInstalledModels(d, mainID)(c, args, toComplete)
	})
	return cmd
}

func runServe(ctx context.Context, d *Deps, o serveOpts) error {
	id, name, requestedPort, recipeName := o.ID, o.Name, o.Port, o.Recipe
	detach, draftID, force := o.Detach, o.DraftID, o.Force

	// Validate everything the user typed before touching hardware, the
	// model store, or launchd.
	if o.Host != "" {
		if err := validateBindHost(o.Host); err != nil {
			return err
		}
	}
	switch o.Reasoning {
	case "", "on", "off", "auto":
	default:
		return fmt.Errorf("%w: --reasoning must be on, off, or auto, got %q", ErrUserError, o.Reasoning)
	}
	if err := validatePassthrough(o.Extra); err != nil {
		return err
	}

	meta, err := d.ModelStore.Get(ctx, id)
	if err != nil {
		return fmt.Errorf("%w: model %q is not installed; run `llamactl add %s`", ErrUserError, id, id)
	}

	hw, err := ensureHardware(ctx, d)
	if err != nil {
		return err
	}

	resolution, err := d.ServerResolver.Resolve(ctx)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUserError, err)
	}
	// inv is the server command: llama-server, or the unified `llama
	// serve-child`. Its executable and prefix stay separate argv elements
	// all the way to exec and the plist.
	inv := resolution.Invocation()
	// A detached service must run a fixed binary, not a llamavm shim
	// that re-picks its version on every launchd restart. Pinning swaps
	// the executable and keeps the prefix.
	if detach {
		home, err := userHome(d)
		if err != nil {
			return fmt.Errorf("home dir: %w", err)
		}
		pin, isShim, err := server.PinLlamavmShim(inv.Path, home)
		if err != nil {
			return fmt.Errorf("%w: %v; run `llamavm use <installed tag>` or `llamavm install latest`, then serve again",
				ErrUserError, err)
		}
		if isShim {
			inv.Path = pin.Binary
			fmt.Fprintf(d.Stdout, "%s pinned to llamavm %s; `llamavm use` won't change this service until you serve it again\n", inv.Name(), pin.Tag)
		}
	}
	// Never launch `llama serve`: it hands the model to llama.cpp's shared
	// background router, which outlives the service (see
	// server.UnifiedServeCommand).
	if err := inv.Validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrUserError, err)
	}
	ver, err := d.ServerProber.Probe(ctx, inv)
	if err != nil {
		return fmt.Errorf("probe %s: %w", inv.Name(), err)
	}
	if !ver.AtLeast(MinLlamaServerBuild) {
		return fmt.Errorf("%w: %s (build %d) below minimum supported build %d",
			ErrUserError, inv, ver.Build, MinLlamaServerBuild)
	}

	caps, err := d.ServerProber.Capabilities(ctx, inv)
	if err != nil {
		// Capabilities probe failed — log and assume legacy syntax.
		fmt.Fprintf(d.Stderr, "llamactl: warning: capability probe failed (%v); assuming legacy syntax\n", err)
		caps = server.Capabilities{}
	}

	recipe, ok := recipes.Recipes[recipeName]
	if !ok {
		valid := make([]string, 0, len(recipes.Recipes))
		for k := range recipes.Recipes {
			valid = append(valid, k)
		}
		sort.Strings(valid)
		return fmt.Errorf("%w: unknown recipe %q (valid: %s)", ErrUserError, recipeName, strings.Join(valid, ", "))
	}
	// Per-run overrides. recipe is a copy, so the shared table is untouched.
	recipe.Host = o.Host
	if o.Ctx > 0 {
		recipe.CtxSize = o.Ctx
	}
	if o.Reasoning != "" {
		recipe.Reasoning = o.Reasoning
	}
	bindHost := recipe.Host
	if bindHost == "" {
		bindHost = recipes.DefaultHost
	}
	if !bindReachesLoopback(bindHost) {
		fmt.Fprintf(d.Stderr, "llamactl: warning: --host %s doesn't include 127.0.0.1; `llamactl status` and the telemetry sidecar reach llama-server through localhost (use e.g. --host 127.0.0.1,%s)\n", bindHost, bindHost)
	}

	ctxLabel := "recipe context"
	if o.Ctx > 0 {
		ctxLabel = "--ctx"
	}
	effectiveCtx, layout := localContext(d.Stderr, meta, recipe.CtxSize, ctxLabel)
	recipe.CtxSize = effectiveCtx
	model := models.Model{
		ID: meta.ID, HFRepo: meta.Repo, Arch: meta.Arch,
		ParamsB: meta.ParamsB,
	}
	sizeGB := float64(meta.SizeBytes) / (1 << 30)

	// Phase 6b: speculative decoding via --draft.
	var verdict models.PairVerdict
	var draftMeta models.Metadata
	var draftCtx int
	var draftBytes int64
	hasDraft := draftID != ""
	if hasDraft {
		var err error
		draftMeta, err = d.ModelStore.Get(ctx, draftID)
		if err != nil {
			return fmt.Errorf("%w: draft model %q is not installed; run `llamactl add %s` first",
				ErrUserError, draftID, draftID)
		}
		var draftLayout gguf.KVLayout
		draftCtx, draftLayout = draftContext(d.Stderr, draftMeta, effectiveCtx, caps.DraftCtx)
		draftModel := models.Model{
			ID: draftMeta.ID, HFRepo: draftMeta.Repo, Arch: draftMeta.Arch,
			ParamsB: draftMeta.ParamsB,
		}
		verdict = models.SpeculativePairAtContext(model, draftModel, hw, effectiveCtx, draftCtx)
		if !verdict.Ok {
			return fmt.Errorf("%w: %s", ErrUserError, verdict.Reason)
		}
		draftBytes, err = draftLoad(d.Stderr, draftMeta, draftCtx, draftLayout, o.Extra)
		if err != nil {
			return err
		}
		if verdict.Reason != "" {
			// Warning band (Ok=true but Reason non-empty): print to stderr, continue.
			fmt.Fprintf(d.Stderr, "llamactl: warning: %s\n", verdict.Reason)
		}
	}

	// Memory gate: refuse to start if load estimate + running RSS exceeds budget.
	// Runs after model, hardware, and recipe are resolved — all four inputs
	// (fileSize, arch, effectiveCtx, memsize) are in scope here. Runs before
	// port allocation and before any plist/exec branch.
	fileSize := int64(0)
	if fi, err := os.Stat(meta.GGUFPath); err == nil {
		fileSize = fi.Size()
	}
	if hasDraft && fileSize <= 0 {
		fileSize = meta.SizeBytes
		if fileSize <= 0 {
			return fmt.Errorf("%w: cannot estimate main model weight size", ErrUserError)
		}
	}
	// Companion weights passed through (--ple/--shard, --mmproj) load
	// next to the model; size them or refuse before the gate runs.
	companions, err := companionBytes(o.Extra, meta.GGUFPath, resolution.Path, caps, detach)
	if err != nil {
		return err
	}
	// Tensors read on demand (--lazy-mode) aren't resident; leave them
	// out of the gate and of the mlock headroom check below.
	lazy := planLazy(o.Extra, caps, meta.GGUFPath)
	fileSize = max(fileSize-lazy.model, 0)
	companions = max(companions-lazy.companions, 0)
	sizeGB = max(sizeGB-float64(lazy.model)/(1<<30), 0)
	reserve := safety.DefaultReserveBytes
	if d.Config != nil && d.Config.MemoryReserveGiB > 0 {
		reserve = int64(d.Config.MemoryReserveGiB) << 30
	}
	kvBytes := kvCacheBytes(layout, effectiveCtx, recipe, o.Extra)
	if kvBytes == 0 && fileSize > 0 {
		fmt.Fprintf(d.Stderr, "llamactl: KV geometry unavailable, using file-size estimate at ctx=%d\n", effectiveCtx)
	}
	// A detached serve replaces the running service of the same name, so
	// that copy's memory is freed before the new one loads.
	replacing := ""
	if detach {
		replacing = name
	}
	gateReq := safety.ServeRequest{
		ModelID:        meta.ID,
		DraftBytes:     draftBytes,
		CompanionBytes: companions,
		Replacing:      replacing,
		FileSize:       fileSize,
		Arch:           meta.Arch,
		Ctx:            effectiveCtx,
		KVBytes:        kvBytes,
		Memsize:        int64(hw.RAMBytes),
		ReserveBytes:   reserve,
		Force:          force,
	}
	// llama-server's prompt cache (--cache-ram) grows in host memory as
	// clients talk to it; cap it at what the budget has left and count it.
	var cacheRoom int64
	if caps.CacheRAM {
		cacheRoom = safety.PromptCacheRoom(ctx, d.RunningSetProbe, gateReq)
	}
	promptCache := planPromptCache(o.Extra, caps, cacheRoom)
	gateReq.PromptCacheBytes = promptCache.bytes
	decision := safety.CheckServe(ctx, d.RunningSetProbe, gateReq)
	if !decision.Allow {
		return fmt.Errorf("%w: %s\n%s", ErrUserError, decision.Reason, decision.Suggestion)
	}
	if decision.Reason != "" {
		fmt.Fprintln(d.Stderr, decision.Reason)
	}

	// Build the skip list of ports already claimed by sibling
	// com.llamactl.* services. Without this, two `serve --detach`
	// invocations on different models within a few seconds can both
	// pick the same port: the first service's child llama-server
	// hasn't called bind() yet (it's still loading the model into RAM)
	// so net.Listen sees the port as free.
	//
	// If we're re-serving an existing run with the same name (the
	// default-named "atomic replace" path, or an explicit --name
	// re-serve), drop our own port from skip so we keep using it.
	skipPorts, _ := launchd.PortsInUse(d.LaunchAgentsDir)
	ownLabel := "com.llamactl." + name
	ownPort := launchd.PortFor(d.LaunchAgentsDir, ownLabel)
	if ownPort > 0 {
		filtered := skipPorts[:0]
		for _, p := range skipPorts {
			if p != ownPort {
				filtered = append(filtered, p)
			}
		}
		skipPorts = filtered
	}
	// A detached re-serve on the running service's own port keeps it: the
	// old llama-server still holds the port when it would be probed, and
	// is booted out before the new one binds. Probing would move the
	// service to the next port.
	var chosen int
	if info, _ := d.LaunchdService.Print(ctx, ownLabel); detach && ownPort > 0 && ownPort == requestedPort && info.PID > 0 {
		chosen = ownPort
	} else {
		var err error
		chosen, err = d.PortAllocator.Free(requestedPort, skipPorts)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrUserError, err)
		}
	}
	switch {
	case requestedPort == 0:
		fmt.Fprintf(d.Stderr, "bound to ephemeral :%d\n", chosen)
	case chosen != requestedPort:
		fmt.Fprintf(d.Stderr, "bound to :%d (:%d was in use)\n", chosen, requestedPort)
	}

	argv := recipes.FlagsFor(recipe, model, meta.Quant, meta.GGUFPath, hw, ver, caps, sizeGB, chosen, platform.Default{}.Cores())

	// Resolve API key: env var takes precedence over config file.
	apiKey := ""
	if d.Getenv != nil {
		apiKey = d.Getenv("LLAMACTL_API_KEY")
	}
	if apiKey == "" && d.Config != nil {
		apiKey = d.Config.APIKey
	}
	lazy.unlockRecipe(argv, o.Extra)
	lazy.report(d.Stderr, meta.ID)
	argv = append(argv, lazy.args...)
	promptCache.report(d.Stderr)
	argv = append(argv, promptCache.args...)
	if apiKey != "" {
		keyArgs, err := apiKeyArgs(d, caps, apiKey)
		if err != nil {
			return err
		}
		argv = append(argv, keyArgs...)
	}

	// Phase 6b: append speculative-decoding args when --draft was set + validated.
	if hasDraft {
		argv = append(argv, "--model-draft", draftMeta.GGUFPath)
		if caps.DraftCtx {
			argv = append(argv, "--ctx-size-draft", fmt.Sprintf("%d", draftCtx))
		}
	}

	if hasDraft {
		fmt.Fprintf(d.Stdout, "speculative decoding enabled (draft=%s, ratio=%.1f×)\n",
			draftMeta.ID, verdict.SizeRatio)
	}

	// Passthrough args go last so they win; a recipe flag they repeat is
	// dropped rather than left to llama-server's last-one-wins parsing.
	argv = mergePassthrough(argv, o.Extra)

	// Update metadata.LastServedAt before launching. If launch fails the
	// timestamp is slightly inaccurate; acceptable for v1.
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	meta.LastServedAt = now()
	if err := d.ModelStore.Put(ctx, meta); err != nil {
		fmt.Fprintf(d.Stderr, "llamactl: warning: could not persist LastServedAt: %v\n", err)
	}

	endpoint := fmt.Sprintf("http://%s:%d", endpointHost(bindHost), chosen)
	if detach {
		return runServeDetached(ctx, d, name, inv, argv, endpoint, recipe.Name)
	}
	return runServeForeground(ctx, d, name, inv, argv, endpoint, recipe.Name)
}

// defaultServerSlots is llama-server's slot count when --parallel isn't
// given ("auto"). Sliding-window KV caches scale with it.
const defaultServerSlots = 4

// kvCacheBytes sizes the KV cache llama-server will allocate for this
// serve from the model's GGUF header, using the cache types and slot
// count the final command line will carry (recipe values unless a
// passthrough flag replaces them). Returns 0 when the header can't be
// read or lacks attention geometry; the gate then falls back to its
// coarse ctx-tier estimate.
func kvCacheBytes(layout gguf.KVLayout, ctx int, recipe recipes.Recipe, extra []string) int64 {
	kType, vType := recipe.CacheTypeK, recipe.CacheTypeV
	if v, ok := passthroughValue(extra, "--cache-type-k", "-ctk"); ok {
		kType = v
	}
	if v, ok := passthroughValue(extra, "--cache-type-v", "-ctv"); ok {
		vType = v
	}
	return layout.Bytes(ctx, serverSlots(extra), kType, vType)
}

func serverSlots(extra []string) int {
	slots := defaultServerSlots
	if v, ok := passthroughValue(extra, "--parallel", "-np"); ok {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			slots = n
		}
	}
	return slots
}

// userHome returns the user's home directory through the Deps seam.
func userHome(d *Deps) (string, error) {
	if d.UserHomeDir != nil {
		return d.UserHomeDir()
	}
	return os.UserHomeDir()
}

// runServeForeground runs the server command in the foreground. argv is
// the server flags; the invocation's prefix (serve-child, for the unified
// llama) goes before them as separate arguments.
func runServeForeground(ctx context.Context, d *Deps, name string, inv server.Invocation, argv []string, endpoint, recipeName string) error {
	if err := inv.Validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrUserError, err)
	}
	if err := os.MkdirAll(d.LogsDir, 0o755); err != nil {
		return fmt.Errorf("mkdir logs: %w", err)
	}
	logPath := filepath.Join(d.LogsDir, name+".log")
	if _, err := RotateIfLarge(logPath, 10<<20, 3); err != nil {
		fmt.Fprintf(d.Stderr, "llamactl: warning: log rotation failed: %v\n", err)
		// Continue: serving > rotation hygiene.
	}
	logFile, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("open log %s: %w", logPath, err)
	}
	defer logFile.Close()

	fmt.Fprintf(d.Stdout, "starting %s (recipe=%s, endpoint %s)…\n", inv.Name(), recipeName, endpoint)

	cmd := exec.CommandContext(ctx, inv.Path, inv.Args(argv...)...)
	// Override the default Cancel (SIGKILL) with SIGTERM + 5s grace.
	// llama-server flushes Metal state on SIGTERM in well under that.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	cmd.Stdout = io.MultiWriter(logFile, d.Stdout)
	cmd.Stderr = io.MultiWriter(logFile, d.Stderr)
	return cmd.Run()
}

func runServeDetached(ctx context.Context, d *Deps, name string, inv server.Invocation, argv []string, endpoint, recipeName string) error {
	if err := inv.Validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrUserError, err)
	}
	label := "com.llamactl." + name
	if err := os.MkdirAll(d.LaunchAgentsDir, 0o755); err != nil {
		return fmt.Errorf("mkdir LaunchAgents: %w", err)
	}
	if err := os.MkdirAll(d.LogsDir, 0o755); err != nil {
		return fmt.Errorf("mkdir Logs: %w", err)
	}
	logPath := filepath.Join(d.LogsDir, name+".log")
	if _, err := RotateIfLarge(logPath, 10<<20, 3); err != nil {
		fmt.Fprintf(d.Stderr, "llamactl: warning: log rotation failed: %v\n", err)
		// Continue: serving > rotation hygiene.
	}
	plistPath := filepath.Join(d.LaunchAgentsDir, label+".plist")

	home, err := userHome(d)
	if err != nil {
		return fmt.Errorf("home dir: %w", err)
	}
	spec := launchd.PlistSpec{
		Label:       label,
		LlamaServer: inv.Path,
		Prefix:      inv.Prefix,
		Args:        argv,
		LogPath:     logPath,
		WorkingDir:  home,
	}
	body, err := launchd.Render(spec)
	if err != nil {
		return fmt.Errorf("render plist: %w", err)
	}
	tmp := plistPath + ".tmp"
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		return fmt.Errorf("write plist tmp: %w", err)
	}
	if err := os.Rename(tmp, plistPath); err != nil {
		return fmt.Errorf("rename plist: %w", err)
	}

	// If an old instance is loaded, bootout AND wait for launchd to
	// actually finish teardown before bootstrap. launchctl bootout
	// returns asynchronously — bootstrap-immediately-after exit-5s
	// because the label is still registered. Pre-v1.5.0 this bug
	// surfaced as "second `serve` for the same name fails."
	//
	// "Loaded" rather than "has a PID": a KeepAlive service whose
	// llama-server keeps exiting is registered with no PID between
	// restarts, and bootstrap fails on it just the same.
	if existing, _ := d.LaunchdService.Print(ctx, label); existing.Loaded || existing.PID != 0 {
		_ = d.LaunchdService.Bootout(ctx, label)
		if err := waitForLabelGone(ctx, d, label); err != nil {
			return fmt.Errorf("bootout existing %s: %w", label, err)
		}
	}

	if err := d.LaunchdService.Load(ctx, plistPath); err != nil {
		return fmt.Errorf("launchctl bootstrap: %w", err)
	}

	// Poll for PID up to detachPollDeadline.
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	sleep := time.After
	if d.Sleep != nil {
		sleep = d.Sleep
	}
	deadline := now().Add(detachPollDeadline)
	for {
		info, _ := d.LaunchdService.Print(ctx, label)
		if info.PID > 0 {
			fmt.Fprintf(d.Stdout, "service %s started (pid=%d, recipe=%s); endpoint %s\n",
				name, info.PID, recipeName, endpoint)
			return nil
		}
		if now().After(deadline) {
			return fmt.Errorf("%w: service didn't start within %s; see %s",
				ErrUserError, detachPollDeadline, logPath)
		}
		// select-on-ctx-or-timer instead of bare time.Sleep so SIGINT
		// (and any other ctx cancellation) breaks the poll immediately.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-sleep(detachPollInterval):
		}
	}
}

// waitForLabelGone polls launchctl print until the label is no longer
// registered or bootoutSettleDeadline elapses. launchctl bootout returns before
// launchd actually unloads the job; without this wait, an immediate
// bootstrap of the same label exit-5s on macOS.
//
// Returns nil on successful teardown (or if the label was never up),
// context error on ctx cancel, or a deadline error if launchd hasn't
// torn down within the cap — in which case the caller's bootstrap will
// likely also fail, but with a clearer error surface than a silent
// timeout deeper in the flow.
func waitForLabelGone(ctx context.Context, d *Deps, label string) error {
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	sleep := time.After
	if d.Sleep != nil {
		sleep = d.Sleep
	}
	deadline := now().Add(bootoutSettleDeadline)
	for {
		info, _ := d.LaunchdService.Print(ctx, label)
		if !info.Loaded && info.PID == 0 {
			return nil
		}
		if now().After(deadline) {
			return fmt.Errorf("launchctl still has the label registered (pid=%d) after %s",
				info.PID, bootoutSettleDeadline)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-sleep(detachPollInterval):
		}
	}
}
