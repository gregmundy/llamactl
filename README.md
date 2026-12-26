# llamactl

A single-binary Go CLI for running llama.cpp on Apple Silicon. Manages model downloads with hardware-aware quantization selection, recipe-based `llama-server` invocation, launchd lifecycle, and a doctor that catches the configuration mistakes people actually make.

**Requirements:** Apple Silicon M-series Mac. macOS only. Linux and Intel are out of scope for v1.

## Why llamactl

`llama.cpp` is excellent. The orchestration around it is the bottleneck:

- Picking the right quantization for your RAM is guesswork.
- `llama-server` flags need tuning per workload (context, KV cache, flash-attn).
- Running it persistently means hand-writing launchd plists.
- Diagnosing why it won't bind, won't start, or runs slow means digging through llama.cpp's logs.

llamactl handles all of that with one command per intent. `add` downloads and picks a quant. `serve` runs `llama-server` with sensible defaults. `doctor` tells you what's wrong with your config.

## Install

```sh
brew install gregmundy/tap/llamactl
```

llamactl is a Homebrew Cask (prebuilt unsigned binary, ~3 MB). It does NOT bundle `llama-server`. Install one of:

```sh
brew install llama.cpp                 # the simple option
brew install gregmundy/tap/llamavm     # manages multiple llama.cpp builds
```

Then verify your environment:

```sh
llamactl doctor
```

### Which server llamactl runs

Newer llama.cpp builds ship a unified `llama` executable alongside the standalone `llama-server`. With the unified executable, llamactl runs its standalone server, `llama serve-child`, not `llama serve`. Given a model, `llama serve` hands it to a shared background router (and starts one if needed). That router outlives the service, keeps the port after `llamactl stop`, and expects a `model` field in every request, which doesn't fit llamactl's one process per service. `serve-child` is the subcommand the router itself uses for its servers; it runs one server in its own process. It is an upstream internal subcommand, so llamactl prefers `llama-server` whenever one is installed.

llamactl looks for a server in this order:

1. `LLAMACTL_LLAMA_SERVER_PATH`, then `llama_server_path` in `~/.config/llamactl/config.yaml`. Point either at `llama-server`, or at the `llama` executable to run it as `llama serve-child`. Give the executable's path only, without a subcommand. For a `llama` path, llamactl first checks that `llama serve-child --version` reports a llama.cpp version, and refuses with an error if it doesn't, rather than switching to another server.
2. `llama-server` on `$PATH`, then `~/.llamavm/shims/llama-server`, then Homebrew's `llama.cpp`. If one exists, it is used, even when `llama` is also installed.
3. Only when no `llama-server` exists: `llama` in the same three places, used if `llama serve-child --version` reports a llama.cpp version.

`llamactl doctor` shows the command it found, e.g. `/opt/homebrew/bin/llama serve-child (via brew --prefix llama.cpp)`.

## Quick start

```sh
llamactl add qwen2.5-3b-instruct          # downloads, picks the best quant for your RAM
llamactl serve qwen2.5-3b-instruct --detach
curl http://localhost:8080/v1/chat/completions \
  -d '{"model":"llamactl","messages":[{"role":"user","content":"hello"}]}'

llamactl status                           # MEM, UPTIME, TOK/S
llamactl stop qwen2.5-3b-instruct
```

## Commands

| Command | What it does |
| --- | --- |
| `hardware` | Detect chip, RAM, GPU memory, OS version; cache to `hardware.json` |
| `doctor` | Run 14 health checks; exits 2 on any failure |
| `search` | Search HuggingFace for GGUF repos (preferred IDs marked `*`) |
| `fit` | Rank HF GGUF variants by fit on this host; `--install` picks top ✓ |
| `add` | Download a preferred short-id or any HF GGUF repo |
| `list` | List installed models with PARAMS, SIZE, ADDED, LAST-SERVED |
| `remove` | Remove metadata (use `--purge` to also delete the GGUF) |
| `serve` | Run `llama-server` (foreground, or `--detach` to launchd) |
| `status` | Show running detached services (table or `--json`) |
| `stop` | Stop a service (or all services if no id) |
| `cache` | `cache prune [--all]`: clear stale HuggingFace API cache |
| `config` | `config get/set/list <key> [<value>]`: manage llamactl settings |
| `update` | Upgrade llamactl via Homebrew (`--refresh` bypasses 24h cache) |

## Recipes

`serve` flags are assembled from a named recipe. Default is `chat`. `--ctx` and `--reasoning` override one setting of a recipe, and flags after `--` go straight to `llama-server` (see [Always-on serving](#always-on-serving)).

| Recipe | Context | KV cache | Notes |
| --- | --- | --- | --- |
| `chat` | 8 K | f16 | Default |
| `code` | 16 K | f16 | Longer context for code work |
| `long-context` | 32 K | q8_0 | Memory-efficient large context |
| `low-memory` | 4 K | q4_0 | Minimal footprint |

### Trained context and memory estimates

`serve` never asks for more context than the model was trained on. It takes your `--ctx` (or the recipe default) and caps it at the lower of the model's trained context in the GGUF header and llamactl's catalog value, printing a warning when it does. If neither is known, your request stands. A `--draft` model gets its own cap, starting from the main model's context.

The memory gate sizes the KV cache from the context the server will actually get, the model's attention geometry, the cache types and the number of slots. When the GGUF header lacks geometry, it falls back to a file-size estimate.

Gemma 4 E2B/E4B and other models with a per-layer embedding (PLE) table (architectures `gemma4`, `qwen4exp`, `deepseek41`, `hy_v4_flash`) can have that table read from disk on demand instead of held in memory. When `llama-server` lists `--lazy-mode`, `serve` passes `--lazy-mode on` and leaves the table out of the memory gate. It also uses `--load-mode mmap` instead of the recipe's `mmap+mlock`, because llama.cpp's mlock pins the table anyway when other weights follow it in the file. On an M5 with Gemma 4 E2B Q8_0 (4.6 GiB, 2.3 GiB of it the table), resident memory went from 4.9 GiB to 2.6 GiB with no change in generation or prompt speed. Pass `-- --lazy-mode off` (or a `--load-mode` with mlock) to keep the table resident; the gate then counts it. `fit` doesn't probe the server, so it still counts the whole file.

llama.cpp builds that list `--cache-ram` keep earlier conversations' KV state in memory so a client returning to one doesn't reprocess its prompt. That prompt cache grows as clients talk to the server, outside the KV cache, up to 8 GiB by default: on a 16 GB Mac, a chat client grew a Gemma 4 12B server by 3 GB and pushed the machine into swap. `serve` caps it at what the memory budget has left after the model (rounded down to 256 MiB, at most the 8 GiB default; off when nothing is left), says so when it caps it, and counts it in the gate. A passthrough `--cache-ram N` wins and is counted as given; `-1` (no limit) can't be counted.

`fit` works before download, so it has no GGUF header. It estimates at `--ctx` (default 8192), capped by the catalog where the repo is known, and uses a fixed 1 GB KV estimate for unknown architectures, which can be low at long contexts.

## Speculative decoding

llamactl can wire `llama-server`'s `--model-draft` flag for assisted decoding, where a smaller draft model proposes tokens that the main model verifies in parallel. Typical speedup: 1.5-3× depending on workload and draft quality.

### Finding draft candidates

```sh
llamactl fit --speculative <main-model>
```

Lists installed models that share the main's architecture, sorted by closest fit to the ideal 5-15× size ratio:

```
Draft candidates for qwen2.5-32b-instruct (32 B, qwen2.5):

DRAFT ID                ARCH     PARAMSB  RATIO   COMBINED RAM   VERDICT
qwen2.5-3b-instruct     qwen2.5  3 B      10.7×   24.1 GB        ✓ ok
qwen2.5-0.5b-instruct   qwen2.5  0.5 B    64.0×   22.3 GB        ⚠ ratio-high
```

### Serving with a draft

```sh
llamactl serve qwen2.5-32b-instruct --draft qwen2.5-3b-instruct
```

The draft must already be installed. Mismatched architectures are refused (tokenizers diverge across families). Size ratios outside 5-15× warn but proceed.

Detached serves (`--detach`) embed `--model-draft` in the LaunchAgent plist, so the pairing persists across reboots. Re-running `serve --detach` without `--draft` clears the pairing. llama.cpp b9109 and later (every v1.x release) run the draft at the main context size, so llamactl sizes the draft's KV cache there; on older builds that still accept `--ctx-size-draft`, llamactl also passes a draft context capped at the draft's trained length.

### Caveats

- Both models must be installed via `add`. llamactl does not auto-download a draft.
- The draft's context window is capped at `min(main_ctx, draft.MaxCtx)`. Exceeding the draft's training context degrades alignment.
- Speedup is workload-dependent. Batch size, temperature, and prompt structure all matter. The ratio heuristic is informational.

## Using the API

`llama-server` exposes an OpenAI-compatible API. Any client that accepts a base URL works.

### Python

```python
from openai import OpenAI

client = OpenAI(base_url="http://localhost:8080/v1", api_key="not-needed")
resp = client.chat.completions.create(
    model="llamactl",
    messages=[{"role": "user", "content": "hello"}],
)
print(resp.choices[0].message.content)
```

### JavaScript

```js
import OpenAI from "openai";

const client = new OpenAI({ baseURL: "http://localhost:8080/v1", apiKey: "not-needed" });
const resp = await client.chat.completions.create({
  model: "llamactl",
  messages: [{ role: "user", content: "hello" }],
});
```

### Editor integrations

Aider, Continue, Cursor, and Zed all accept a custom OpenAI base URL. Set the provider to OpenAI-compatible and the base URL to `http://localhost:8080/v1` (or whichever port `llamactl status` reports).

### Remote access

By default `llama-server` binds to `0.0.0.0`, so any host on your Tailnet can reach it:

```
base_url=http://llm-mini.tailnet.ts.net:8080/v1
```

`0.0.0.0` also means every other network the Mac is on. To narrow it, set the bind address per serve or once in config:

```sh
llamactl serve <id> --detach --host 127.0.0.1,100.64.0.7   # loopback + this Mac's Tailnet IP
llamactl config set bind_host 127.0.0.1                    # default for every serve
```

`--host` takes what `llama-server --host` takes: an IP, a hostname, or a comma-separated list. Keep `127.0.0.1` in the list, because `llamactl status` and the telemetry daemon reach the server through localhost. With `bind_host 127.0.0.1` you can put `tailscale serve --bg 8080` in front for Tailnet-only HTTPS.

## Always-on serving

`serve --detach` registers a LaunchAgent with `KeepAlive`, so the server restarts if it exits and starts again at login. Things worth knowing for a box you leave running:

```sh
llamactl serve <id> --detach --recipe agent --ctx 16384 --host 127.0.0.1,<tailnet-ip> \
  -- --cache-reuse 256
```

- **One setting at a time.** `--ctx N` and `--reasoning on|off|auto` override the recipe's context size and thinking mode without changing the rest of it.
- **Anything else goes after `--`.** Those flags are passed to `llama-server` last, so they win, and they are stored in the LaunchAgent so restarts keep them. A recipe flag you repeat there is replaced, not duplicated. Flags llamactl manages itself (`--model`, `--host`, `--port`, `--ctx-size`, `--api-key`, `--model-draft`) are refused with a pointer to the llamactl way to set them.
- **`--parallel N` splits the context.** With an explicit `--parallel`, each slot gets `ctx / N` tokens. Leave it off unless you need concurrent requests.
- **The llama.cpp build is pinned.** If `llama-server` comes from llamavm, the LaunchAgent gets the concrete binary (`~/.llamavm/versions/<tag>/bin/llama-server`), not the shim. The same goes for the unified executable (`~/.llamavm/versions/<tag>/bin/llama` followed by `serve-child`). `llamavm use` won't change a running service; run `serve --detach` again to move it to the new build. If you `llamavm uninstall` that tag, `llamactl doctor` flags the stale plist.
- **A server that keeps dying shows as `restarting (exit N)`** in `llamactl status`. The reason is in `~/Library/Logs/llamactl/<name>.log`. Serving the same name again replaces it.
- **LaunchAgents need a logged-in user.** After a reboot nothing runs until that user logs in; with FileVault on, automatic login is unavailable.

## Authentication

By default, llamactl serves unauthenticated. Anyone on your Tailnet can reach the endpoint. Enable opt-in token authentication:

```sh
llamactl config set api_key sk-your-token-here    # persisted
export LLAMACTL_API_KEY=sk-your-token-here        # or env var (takes precedence)
llamactl serve qwen2.5-3b-instruct --detach       # server reads the key from a file
```

llamactl writes the key to `~/.config/llamactl/server-api-key` (mode 0600) and starts the server with `--api-key-file`, so the key doesn't show up in `ps` output or in the LaunchAgent plist. Serving again rewrites the file, so a changed key takes effect once each service is served again. Builds too old to have `--api-key-file` (before January 2024), and keys with a line break or a leading `#`, are still passed as `--api-key`. Services you served with an earlier llamactl keep `--api-key` in their plist until you serve them again.

Clients then pass `Authorization: Bearer sk-your-token-here`:

```sh
curl -H "Authorization: Bearer sk-your-token-here" \
  http://localhost:8080/v1/chat/completions \
  -d '{"model":"llamactl","messages":[{"role":"user","content":"hello"}]}'
```

`llamactl doctor` warns when a service binds publicly (`0.0.0.0`) without an `api_key` configured. `llamactl config list` redacts `api_key` and `hf_token` as `********`.

## Telemetry API

`llamactl-telemetryd` is an optional sidecar daemon that exposes a JSON endpoint summarizing installed and running models. Useful for personal dashboards, status widgets, or any external API that wants visibility into what the host is doing.

### Enabling the daemon

The daemon defaults to binding `0.0.0.0:18080` so any host on your Tailnet can reach it. Override per-key with `telemetry_host`, `telemetry_port`, `telemetry_interval`.

```sh
llamactl telemetry enable      # writes plist, starts launchd service
llamactl telemetry status      # show pid/host/port
llamactl telemetry disable     # stop and remove the plist
```

### Authentication

The telemetry endpoint reuses the same `api_key` as the chat endpoint (see [Authentication](#authentication) above). Behavior:

- **Public bind (`0.0.0.0`, the default):** `api_key` is **required**. `telemetry enable` refuses to start the daemon without one; the error message points at `llamactl config set api_key <token>` or switching to a local-only bind.
- **Local-only bind (`127.0.0.1`):** `api_key` is optional. If unset, the endpoint is unauthenticated (only reachable from the same host).
- **Precedence:** `LLAMACTL_API_KEY` env var > `api_key` in `config.yaml`. The env var is read by the launchd-managed daemon at startup; setting it in your shell doesn't propagate unless you add it to the plist via `EnvironmentVariables`.

Choose a token yourself — any string works; the convention `sk-...` is borrowed from OpenAI but is not enforced.

Three setup recipes:

```sh
# 1. Public bind on Tailnet, persistent token in config
llamactl config set api_key sk-your-token-here
llamactl telemetry enable

# 2. Local-only, no auth — for development on the same host
llamactl config set telemetry_host 127.0.0.1
llamactl telemetry enable

# 3. Public bind with env-var token (useful in CI / ephemeral contexts)
LLAMACTL_API_KEY=sk-ephemeral-xyz llamactl telemetry enable
# Note: the launchd-managed process inherits its environment from launchctl,
# not your shell. For persistent env-var auth, edit the plist or just use (1).
```

`llamactl doctor` warns when the telemetry plist exists, binds publicly, and `api_key` is unset; and when the plist exists but the port is unreachable.

### Calling the endpoint

```sh
curl -H "Authorization: Bearer sk-your-token-here" \
  http://llm-mini.tailnet.ts.net:18080/v1/telemetry
```

A missing or wrong `Authorization` header against an auth-enabled daemon returns `401 {"error":"unauthorized"}`.

`/health` is always unauthenticated (mirrors `llama-server`'s `/health`) for use as an external healthcheck.

Response shape:

```json
{
  "generated_at": "2026-05-16T14:23:11Z",
  "installed": [
    {"id":"qwen2.5-3b-instruct","params_b":3.0,"quant":"Q5_K_M","size_bytes":2469606195}
  ],
  "running": [
    {
      "id":"qwen2.5-3b-instruct",
      "port":8082,
      "recipe":"chat",
      "size_bytes":2469606195,
      "memory_bytes":695894016,
      "state":"idle",
      "tokens_per_second":0.0,
      "tokens_predicted_total":1280,
      "uptime_seconds":3621
    }
  ]
}
```

`tokens_per_second` is a rolling rate computed over the most recent `telemetry_interval` (default 2 s). It is `null` immediately after enable (no prior sample to delta against), and `0.0` when no generation has happened between two polls.

`state` enumerates `idle | active | loading | metrics_disabled | unreachable`.

## Reference

### Storage paths

| Path | Contents |
| --- | --- |
| `~/.local/share/llama-models/<id>/<quant>.gguf` | Model weights (shared with llamavm) |
| `~/.config/llamactl/models/<id>.json` | Per-model metadata (llamactl-specific) |
| `~/.cache/llamactl/hf-*` | HuggingFace API cache |
| `~/Library/LaunchAgents/com.llamactl.<id>.plist` | Detached-service plists |
| `~/Library/Logs/llamactl/<id>.log` | Per-model server logs |

### Environment variables

| Variable | Effect |
| --- | --- |
| `LLAMACTL_LLAMA_SERVER_PATH` | Override server discovery: a `llama-server` path, or a `llama` path to run `llama serve-child` |
| `LLAMACTL_ALLOW_VM` | Permit running in a VM without Metal passthrough (not recommended) |
| `LLAMACTL_API_KEY` | API token for the server; takes precedence over `config set api_key` |
| `HF_TOKEN` / `LLAMACTL_HF_TOKEN` | HuggingFace bearer token. Useful if you hit anonymous rate limits. |

### Build from source

```sh
git clone https://github.com/gregmundy/llamactl
cd llamactl
go build -o llamactl ./cmd/llamactl
./llamactl --help
```

## Tips

- Default port is 8080. If it's busy, `serve` shifts to the next free port in `[8080, 8180)`. `status` shows the actual port.
- Per-model logs live at `~/Library/Logs/llamactl/<id>.log`. `tail -f` for live debugging. Rotated automatically at 10 MiB (3 generations kept).
- Detached services survive reboot (launchd `RunAtLoad` + `KeepAlive`). Run `stop` to free GPU memory; `serve --detach` to bring it back.
- `llamactl fit <query>` ranks new HuggingFace models against your host before download.
- `llamactl cache prune` clears stale HuggingFace API cache (auto-pruned at 30 days, but the command lets you force it).

## Troubleshooting

When `list` shows `?` for `ParamsB`, the model's GGUF is missing both `general.parameter_count` and `general.size_label`. The tensor-shape fallback handles most cases for `llama`, `qwen2`, `qwen3`, `gemma3`, and `mistral` architectures automatically on the next `list` invocation. Unknown architectures still display `?`.
