# OMP background-work replay fixtures

Steps files and capture tools for recording OMP 19.8.11 background work over
ACP. Each `<fixture>.steps.json` is run by `acpdbg script` inside the isolated
capture image in `capture/`, and records `<fixture>.jsonl`. The recipes are
specific to 19.8.11: every tool refuses another OMP version.

## Status

No fixture is recorded yet.

| Fixture | Recording | What the trace must show |
| --- | --- | --- |
| `bash-complete` | missing | A promoted command completes, and its result reaches a later prompt |
| `bash-failed` | missing | A promoted command exits with status 3 |
| `job-cancelled` | missing | One of two promoted commands is cancelled through its job ID |
| `eval-auto-background` | missing | A promoted cell completes |
| `eval-failed` | missing | A promoted cell raises an error |
| `task-batch` | missing | Two detached children, with a running frame before the call returns |
| `task-mixed` | missing | The call returns its inline result while the detached child still runs |
| `cancel-wait` | missing | A cancelled wait, then a result carried into the next prompt |
| `cancel-then-prompt` | missing | A job of cancelled prompt A that settles under prompt B |

Tests that need these shapes build synthetic frames and say so. Never edit or
write a recording by hand. `steering-during-wait` belongs to work order 03.

## How a case works

OMP 19.8.11 has no input that starts a background job. A `bash` or `eval` call
moves to the background when it outlasts the foreground window: 60 s, or one
second less than the call's own timeout when that is shorter. Every command
waits for a gate file, and the harness opens the gate only after OMP has
returned the job ID and paused the run. So a case lasts little longer than the
window. The `eval` cases pass `timeout: 180`, because the default 30 s timeout
would promote the cell at 29 s and kill it at 30 s.

OMP chooses job IDs at run time. The steps file gives each launch a role, such
as `target`. The capture extension binds the role to the job ID in that exact
call's result, and names its records by role. A missing, malformed, or repeated
job ID writes `capture-invalid.json`, which fails the case at once. The kill
input is written as `proc://${job:target}/kill` and is allowed only with the
bound ID.

`settings.guard` is the extension's allowlist. Each call in `calls` runs once,
from the agent it names, with exactly that input. Any other tool call is blocked
and fails the case. `permissions` allows each ACP permission request once.

## Rehearsal

`capture/rehearse.sh` needs no Docker, provider key, or network. It runs the
installed `omp` in a bubblewrap sandbox with the capture's command line, sends
no prompt, and checks for every fixture:

- the OMP version, the steps files, and the exact inputs repeated in them
- the effective value of every setting in `capture/config.yml`, and the active
  tools
- that the extension and the child agent definitions load
- every guard, job binding, and record decision, from synthetic events

```bash
apps/backend/internal/agentctl/server/adapter/transport/acp/testdata/omp/capture/rehearse.sh
```

`run-capture.sh` repeats this inside the image, without a key or a network,
before it starts the first real case.

## Recording

Run these from the repository root. The Engine commands need `sudo`.

1. Start the separate Engine. The script refuses any path that is not on the
   cache drive (filesystem UUID `bdea9e5b-2aad-465b-bc28-9341cd97c078`).

   ```bash
   capture=$PWD/apps/backend/internal/agentctl/server/adapter/transport/acp/testdata/omp/capture
   sudo "$capture/capture-engine.sh" start
   ```

2. Rehearse in the image. This builds it and costs nothing.

   ```bash
   sudo "$capture/capture-engine.sh" capture all rehearse
   ```

3. Create the key file. Use a dedicated key with a spend limit. The file holds
   one line without quotes. The tools never print it, and an export that
   contains the key is not published.

   ```bash
   key_file=/mnt/clem-cache/omp-capture-key.env
   sudo install -m 600 -o "$USER" -g "$(id -gn)" /dev/null "$key_file"
   read -rsp 'Anthropic API key: ' key && printf 'ANTHROPIC_API_KEY=%s\n' "$key" >"$key_file"; unset key
   ```

4. Record all nine fixtures.

   ```bash
   sudo "$capture/capture-engine.sh" capture all "$key_file"
   ```

   The run stops at the first failed case. The same command then continues with
   the fixtures that have no recording. Use a fixture name instead of `all` to
   record one case again.

5. Stop and remove the Engine, delete the key file, and revoke the key.

   ```bash
   sudo "$capture/capture-engine.sh" remove
   sudo rm /mnt/clem-cache/omp-capture-key.env
   ```

Results go to `/mnt/clem-cache/omp-captures`. A complete case is
`<fixture>.jsonl.unreviewed`. `<fixture>.jsonl.failed` is a diagnostic trace of
a failed case and is never a fixture.

Review each recording for secrets and host paths on the cache drive. For the
`task` fixtures, also strip `details.kandevCaptureReturn` and add a header note
that it was stripped. Copy only the reviewed fixture into this directory as
`<fixture>.jsonl`, and update the status table.

`capture/config.yml` pins the model and stops a case after USD 0.50. The key's
own spend limit is the outer bound.

## The capture Engine

`capture-engine.sh` runs `dockerd` in its own network and mount namespaces. In
the host's namespaces, a second `dockerd` would use the shared containerd,
rewrite Docker's firewall chains, and share `docker0`. The script hides the
shared containerd socket, so the new daemon starts its own containerd below
`/mnt/clem-cache/omp-capture-docker`. It uses the classic `overlay2` store.
Containers reach the internet and the DNS server, but not this host or the
private networks. On the host, it adds one veth pair (`ompcap0`), the
`OMP-CAPTURE` firewall chain with its jumps, one input rule, and one NAT rule.
`stop` removes them. `start` fails if the shared Engine or containerd restarts
meanwhile.

`capture-engine.sh check` proves the storage locations and prints when the
shared Engine started. `verify-daemon-storage.py` holds the exact daemon
arguments, environment, and containerd settings that it accepts.

## Layout

- `/work` is the agent workspace. It starts empty.
- `/capture` holds the gates, markers, and extension records (`--scratch`).
- `/opt/capture` holds the staged tools, settings, and steps files.
- `capture/run-capture.test.sh` tests the runner with a stubbed Docker.
