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

Use a dedicated local Linux Engine in an isolated OS/network namespace or VM.
Do not point the runner at a shared daemon, a forwarded socket, or a daemon
using an external containerd. Provision the capture Engine with its own Unix
socket, PID file, data root, exec root, and temporary directory. Use the
classic `overlay2` store with `features.containerd-snapshotter: false` in an
explicit daemon config. The daemon must manage its own containerd; configure
no containerd endpoint. The built-in BuildKit builder uses this same Engine.

For example, provision in the isolated Linux environment, using its local
`dockerd` and a system-installed Docker Buildx plugin. Create the private
directories on clem-cache (filesystem UUID
`bdea9e5b-2aad-465b-bc28-9341cd97c078`) before starting the daemon.
Check the UUID, not the kernel device name. Resolve each destination
and check its deepest existing ancestor before creating files or directories:

```bash
set -e
cache=/mnt/clem-cache
root=$(realpath -m -- "$cache/omp-capture-docker")
require_capture_cache() {
  local path uuid
  path=$(realpath -m -- "$1")
  while [[ ! -e $path ]]; do path=$(dirname -- "$path"); done
  uuid=$(findmnt -rn -o UUID --target "$path")
  [[ $uuid == bdea9e5b-2aad-465b-bc28-9341cd97c078 ]]
}
require_capture_cache "$root"
for dir in "$root"/{data,exec,tmp,daemon.json}; do require_capture_cache "$dir"; done
mkdir -p -m 700 -- "$root"/{data,exec,tmp}
printf '%s\n' '{"features":{"containerd-snapshotter":false}}' >"$root/daemon.json"
DOCKER_TMPDIR="$root/tmp" dockerd --config-file "$root/daemon.json" \
  --host "unix://$root/docker.sock" --pidfile "$root/docker.pid" \
  --data-root "$root/data" --exec-root "$root/exec" \
  --storage-driver overlay2 --label com.kandev.omp-capture=isolated-overlay2-v1
```

Apply the label only to the isolated configuration above. The operator running
the capture needs access to the socket and enough directory access to verify
the Engine's storage paths. From this fixture directory, in that same isolated
environment:

```bash
set -e
cache=/mnt/clem-cache
output=$(realpath -m -- "$cache/omp-captures")
path=$output
while [[ ! -e $path ]]; do path=$(dirname -- "$path"); done
uuid=$(findmnt -rn -o UUID --target "$path")
[[ $uuid == bdea9e5b-2aad-465b-bc28-9341cd97c078 ]]
mkdir -p -m 700 -- "$output"
OMP_CAPTURE_DOCKER_ROOT="$cache/omp-capture-docker" \
  capture/run-capture.sh bash-complete "$cache/omp-capture-key.env" "$output"
```

The script builds `acpdbg` for linux, stages `omp` 19.0.0, the extension,
the isolated agent settings, and every steps file into a private build
context inside the verified output directory, independent of inherited
`TMPDIR`. It runs one capture in a container with no host mounts. It
atomically publishes `<fixture>.jsonl.unreviewed` outside the checkout
after a complete export. A failed capture can still leave a complete
diagnostic export and returns a nonzero exit status.

Review the artifact for secrets and host paths on the cache drive. For
`task-batch` and `task-mixed`, also strip `details.kandevCaptureReturn` and
add a header note that it was stripped. Copy only the reviewed, sanitized
fixture into this directory as `<fixture>.jsonl`.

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
