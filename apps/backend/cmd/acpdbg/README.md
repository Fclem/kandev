# acpdbg

Headless CLI that speaks raw ACP JSON-RPC to any registered kandev agent (or an arbitrary binary) and records every wire frame to a JSONL file. Useful for answering "what models/modes does this agent advertise?", "does `session/load` work?", or "what does the prompt stream actually look like?" without spinning up the full kandev backend.

## Build

```bash
make acpdbg ARGS=list              # from repo root
make -C apps/backend build-acpdbg  # just build
```

Binary lands at `apps/backend/bin/acpdbg`.

## Usage

```bash
make acpdbg ARGS="<subcommand> [flags]"
```

Or invoke the binary directly: `apps/backend/bin/acpdbg <subcommand> [flags]`.

### Sub-commands

| Command | Purpose |
|---|---|
| `list` | Enumerate registered ACP agents with their spawn command |
| `probe [flags] <agent>` | `initialize` → `session/new` → close. Shows models, modes, auth methods. |
| `probe --exec "<cmd> [args...]"` | Same but against an arbitrary binary not in the registry |
| `mcp-probe [flags] <agent>` | Inject a temporary HTTP MCP sentinel into `session/new` and report delivery separately from observed initialize, `tools/list`, and tool use. |
| `prompt --prompt "..." [--model M] [--mode M] <agent>` | Full prompt round-trip, collects text chunks from `session/update` |
| `session-load --session-id <id> [--prompt "..."] <agent>` | Load an existing session in `--workdir`, then optionally verify it with a prompt |
| `script --steps <file.json> [--scratch DIR] <agent>` | Run a steps file of scripted actions against one session and record every frame |
| `matrix` | Probe every registered ACP agent in parallel, write one JSONL per agent + `matrix-summary.json` |

> **Flags go before the agent name.** Parsing uses the standard library `flag`
> package, which stops at the first non-flag argument — so
> `session-load opencode-acp --session-id X` silently drops `--session-id` and
> fails with `--session-id is required`.

### Shared flags

- `--out DIR` — JSONL output directory (default `./acp-debug/`)
- `--file PATH` — exact JSONL path, overrides `--out`
- `--timeout DUR` — overall run timeout (default `30s`; use `60s+` for `matrix` since `npx`-spawned agents are slow to cold-start)
- `--workdir PATH` — child cwd (default: fresh `/tmp/kandev-acpdbg-<pid>-*`)
- `--verbose` — mirror frames to stderr as they're sent/received
- `--stderr` — capture child stderr into the JSONL (useful when an agent crashes before the handshake completes)
- `--protocol-version 1|2` requests an ACP wire version. The default is 1.
- `--client-capabilities JSON` supplies capabilities in the format for the requested version. In v1, nested values merge with the debugger defaults.
- `--air-capabilities LIST` advertises comma-separated AIR capabilities in `_meta.jetbrains.air` for v1.

For example, advertise the ACP 1.28 notice and compaction capabilities:

```bash
apps/backend/bin/acpdbg probe --client-capabilities '{"session":{"notices":{},"compaction":{}}}' --out /tmp/acpdbg-check claude-acp
```

`prompt --model` uses a `model` category config option when the session advertises one. It falls
back to the legacy `session/set_model` request when that option is absent or the agent does not
implement `session/set_config_option`.

### Probe ACP v2

```bash
apps/backend/bin/acpdbg probe --protocol-version 2 --timeout 45s claude-acp
```

The capture records the requested version, the selected version, and the
session setup result. A v2 probe stops before session setup if the agent
selects v1 or returns a legacy initialization response.

In v2, `prompt` waits for the prompt acknowledgement and the terminal
foreground state. Model and mode changes use the session's config options.
`session-load` requests replay from the start with `session/resume` and waits
for `replay_complete`. `mcp-probe` requires the agent to advertise HTTP MCP.

### Verify resume under a different working directory

Create a session in one directory, then load it from another and ask the agent
to report its working directory:

```bash
apps/backend/bin/acpdbg prompt \
  --workdir /tmp/folder-a \
  --prompt "Reply with pwd only" \
  --file /tmp/codex-new.jsonl \
  codex-acp

apps/backend/bin/acpdbg session-load \
  --session-id <session-id-from-first-run> \
  --workdir /tmp/folder-b \
  --prompt "Reply with pwd only" \
  --file /tmp/codex-load.jsonl \
  codex-acp
```

`session-load` sends the selected `--workdir` as the ACP `cwd` parameter. The
JSONL wire frames are authoritative when a provider replays earlier session
messages during load.

### Probe MCP attachment

```bash
apps/backend/bin/acpdbg mcp-probe --timeout 45s auggie
```

The summary lists the agent's advertised HTTP/SSE capability and the sentinel
milestones separately. `sentinel_delivered: true` means `session/new` accepted
the injected configuration. `initialize_observed` and `tools_list_observed`
are direct traffic seen by the sentinel. If the result is `unobserved`, the
agent did not contact the temporary endpoint during the bounded probe window;
that is not a portable failure because agents may attach lazily or use a
different transport. Sentinel JSONL metadata includes only opaque connection
IDs and timestamps, while ordinary raw frames remain available because this is
an explicit developer command.

### Scripted captures

`script` runs `initialize` and `session/new`, then the steps in a JSON file,
in order. It records every frame to the JSONL file. The start entry carries
the whole steps file, and an `agent_info` entry records the agent version.
Each step also writes a `script_step` meta entry with its result.

```bash
apps/backend/bin/acpdbg script --steps steps.json --scratch /capture \
  --workdir /work --timeout 120s omp-acp
```

`--check` validates the steps file and exits without starting an agent.
`--agent-version 1.2.3` stops the run before the first step unless the agent
reports exactly that version.

A steps file has `steps` and, optionally, `settings` and `metadata` (recorded
only), `permissions`, and `invalid_if_files`. Actions:

| Action | Fields | Behavior |
| --- | --- | --- |
| `prompt` | `text`, `name`, `wait` (default `true`), `timeout` | Sends `session/prompt`. With `"wait": false` it continues at once; a non-blocking prompt needs a `name`. |
| `ext` | `method`, `params`, `expect_outcome` | Sends an extension request (`sessionId` is added) and checks `result.outcome`. |
| `cancel` | | Sends the `session/cancel` notification. |
| `await_frame` | `match`, `since`, `capture`, `save`, `timeout` | Waits for a notification whose JSON paths equal the given values. It scans every frame recorded since the named `since` step started, buffered frames included. |
| `await_result` | `prompt`, `expect_stop_reason` | Waits for a named prompt's response. |
| `await_file` / `write_file` / `read_file` | `file`, `content`, `capture_as`, `record` | Wait for, create, or read a file in `--scratch`. Paths cannot leave it. `"record": true` copies the content into the JSONL as a `file_record` meta entry. |
| `assert_reply_contains` | `prompt`, `contains` | Checks the named prompt's assistant text. |
| `assert_frame_contains` | `frame`, `path`, `contains` | Checks the string at one exact path of a saved frame. An object or array value fails. |
| `await_text_contains` | `prompt`, `since`, `contains` | Accumulates the prompt's text deltas from the `since` step on, so a value split across chunks matches. |
| `sleep` | `duration` | Bounded delay, only where no frame or file can serve as a barrier. |

JSON paths are dotted with array indexes, such as
`params.update.rawOutput.content[0].text`. A `capture` stores a string from
the matched frame, optionally through a `regex` with exactly one group and
bounded repetition (`([0-9a-f]{24})`). Each capture name is used once,
and an empty value fails the step. Later `match` values and `contains`
entries refer to it as `${name}`. Captures stay in the harness: a `prompt`
text or `ext` params that reference one are rejected when the file loads.

Waiting steps accept `fail_if_files`, which fails the step as soon as a
named record exists. `invalid_if_files` applies to the whole run, for
example to an extension's own failure record. The error quotes its content.

Permission requests are serviced while any step waits. A request whose
`toolCall.rawInput` exactly equals a rule's `input` (and whose `kind`
matches, when given) is approved with its `allow_once` option. Each rule
approves one request, so repeat a rule to allow a second one. Any other
request is rejected with `reject_once`, or cancelled, and the run fails.
`allow_always` is never sent. Other agent requests get method-not-found.

The OMP background-work fixtures and their isolated capture container live in
`internal/agentctl/server/adapter/transport/acp/testdata/omp/`.

## JSONL format

One JSON object per line, chronologically ordered. `direction` is one of:

| `direction` | Meaning |
|---|---|
| `meta` | acpdbg marker (`event: start` with agent/command/workdir, `event: close` with exit_code/reason) |
| `sent` | Frame written to child stdin |
| `received` | Frame read from child stdout |
| `stderr` | Child stderr line (only with `--stderr`) |

### jq recipes

```bash
# Full initialize response
jq -c 'select(.direction == "received" and .frame.id == 1)' acp-debug/<file>.jsonl

# Just the advertised models
jq -r 'select(.direction == "received") | .frame.result.models.availableModels[]?.modelId' acp-debug/<file>.jsonl

# Close event (exit code + reason)
jq -c 'select(.direction == "meta" and .event == "close")' acp-debug/<file>.jsonl
```

## Design notes

- **Agent registry is the source of truth.** `acpdbg` imports `internal/agent/registry` directly, so adding/removing agents in `internal/agent/agents/*.go` automatically updates the CLI. No parallel config file.
- **Raw JSON-RPC, not the SDK.** Uses a custom line-delimited framer (`internal/agent/acpdbg/framer.go`) so the recorded frames are authoritative wire bytes, not SDK-parsed events.
- **Env inheritance.** The child process inherits the parent shell's env and credential files — if it works in kandev it works here. Auth failures are captured in the JSONL.
- **Agent-initiated requests** (`fs/read_text_file`, `session/request_permission`, etc.) are auto-replied to with `-32601 method not found` so sessions don't hang. For real permission flows, use the full kandev backend.

See `.agents/skills/acp-debug/SKILL.md` for the agent-facing usage guide.
