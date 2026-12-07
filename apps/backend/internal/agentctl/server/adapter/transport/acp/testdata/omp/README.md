# OMP background-work replay fixtures

Steps files for the OMP 19.0.0 captures listed in
`docs/plans/omp-background-work/protocol-evidence.md`. Each
`<fixture>.steps.json` is run by `acpdbg script` inside the isolated capture
image in `capture/`, and records `<fixture>.jsonl`.

## Status

No JSONL fixture is recorded yet. Recording needs the isolated capture
container with a dedicated, spend-limited provider key, and none was
available when the harness was built. The steps files, the capture-only
extension, and the container recipe have not had their dry runs either.
Tests that need these shapes build synthetic frames from the documented
OMP 19.0.0 shapes and say so. `steering-during-wait` belongs to work order 03.

## Recording

Use an isolated Linux Docker daemon and builder. Verify its image layers,
build cache, and container writable storage are on `/dev/sdd` (including
containerd storage if enabled). Checking the client output path does not
verify Docker's storage. Do not use the shared/default daemon.

From this directory, use an `omp-capture` context configured in a dedicated,
cache-backed Docker client directory. The checked paths below must already
exist; create the private output directory once.

```bash
(
  set -e
  cache_root="$HOME/.cache"
  export DOCKER_CONFIG="$cache_root/omp-docker"
  export BUILDX_CONFIG="$DOCKER_CONFIG/buildx"
  for dir in "$cache_root" "$DOCKER_CONFIG" "$BUILDX_CONFIG"; do
    [[ $(findmnt -rn -o SOURCE --target "$dir") =~ ^/dev/sdd[0-9]*(\[.*\])?$ ]]
  done
  mkdir -p -m 700 -- "$cache_root/omp-captures"
  DOCKER_CONTEXT=omp-capture capture/run-capture.sh bash-complete \
    "$cache_root/omp-capture-key.env" "$cache_root/omp-captures"
)
```

The script builds `acpdbg` for linux, stages `omp` 19.0.0, the extension,
the isolated agent settings, and every steps file into a private build
context inside the verified output directory, independent of inherited
`TMPDIR`. It runs one capture in a container with no host mounts. It
atomically publishes `<fixture>.jsonl.unreviewed` outside the checkout
after a complete export. A failed capture can still leave a complete
diagnostic export and returns a nonzero exit status.

Review the artifact for secrets and host paths on the cache drive. For
`task-batch`, also strip `details.kandevCaptureReturn` and add a header note
that it was stripped. Copy only the reviewed, sanitized fixture into this
directory as `<fixture>.jsonl`.

Before the first recorded fixture, run the dry runs that work order 01
requires, inside the same image:

- An out-of-scope child operation, such as a write outside the scratch
  directory, has no host effect.
- The intended `eval`, `task`, and kill `write` inputs run, and a mismatched
  one, such as a write to another path, is blocked by the guard.
- The exact `cancel-wait` launch writes its marker to `/capture`, and any
  other tool call that references `/capture`, including a model read, is
  blocked.
- A `task-batch` dry run shows `kandevCaptureReturn` on the final result and
  on no progress frame.

## Layout

- `/work` is the agent workspace. It starts empty.
- `/capture` is the capture-local directory (`--scratch`). The extension
  writes its records there, and gates and markers live there. The guard
  blocks every tool call that references it except the fixture's exact
  launch input.
- `settings.guard` in each steps file is the extension's allowlist.
  `settings.omp_config` becomes a one-process `--config` overlay.
