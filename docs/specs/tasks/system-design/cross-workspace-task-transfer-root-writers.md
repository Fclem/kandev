---
status: draft
system: tasks
requirements:
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-001
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-005
  - REQ-TASKS-HOST-SETUP-PROCESS-LIFETIME-001
---

# Supervise task root writers

The [root handoff design](cross-workspace-task-transfer-root-handoff.md) owns task admission and recovery. This design defines how a root attempt launches and closes host subprocesses.

The [host setup process lifetime decision](../../../decisions/2026-12-06-host-setup-owns-process-tree.md)
applies this supervision to host commands for all tasks, not just transfers
(see [host setup process lifetime](../requirements/host-setup-process-lifetime.md)).

## Child permits and cleanup

At startup recover dead owners before reconciling handoffs or starting
ownership cleanup. The dispatch ownership proof covers the backend, not
its subprocesses. While holding a root mutation, start host-side writers
through a gated child launcher: mutating Git operations (including
`git init` and any hooks they run), repository setup/cleanup, and
task-level prepare commands, including the no-message paths. Bounded
inspection commands are not writers and never acquire a child permit.
Keep the existing adoption commit-time proof, but allow only explicit
read-only Git subcommands with optional locks, hooks, lazy fetch and
external helpers disabled. A probe that needs mutations or network I/O
cannot run in the adoption transaction.

On Unix the gated helper starts as a dedicated OS session leader and
stays alive as its anchor; it does not `exec` the workload. It waits on
a private backend control pipe and spawns the workload only after a
permit. Capture the helper's PID, SID, birth and OS boot evidence via
`common/processidentity` and commit it on the exact attempt first.
The helper is the control pipe's only reader and the backend its only
writer. A second private pipe carries the helper's final status to the
backend. Neither pipe is inherited by the workload. EOF on the control
pipe before a permit causes no workload to run; EOF after a permit tells
the helper to cancel, clean up its session and exit if the backend is
gone. On Windows use the existing suspended-child pattern, assigning a
named kill-on-close Job Object and persisting its identity before resuming
the child. Failed or uncertain registration does not authorize a command.

On Linux also persist the observer's PID namespace device/inode from
`/proc/self/ns/pid` and that namespace init's start token from
`/proc/1/stat` with the OS boot ID. Validate the procfs mount by reading
`/proc/self/status`: `NSpid` must have one value equal to `getpid()`;
`NSsid` must have one value equal to `getsid(0)` (not necessarily PID).
The fields start at the namespace of the procfs mount. Verify the helper
against `/proc/<helper-pid>/ns/pid` while it still waits for the permit.
Never read `/proc/1/ns/pid`; an unprivileged user need not have ptrace
access to init. Namespace inode alone is insufficient because it can be
reused. If procfs is mismounted, hides `/proc/1/stat`, or otherwise
cannot supply matching evidence, do not inspect or signal numeric PID/SID
values during recovery.

On workload exit, timeout or cancellation, stop its whole owned OS
session or job, not just its leader or initial process group. Do not
wait for output-pipe EOF first. The live Unix helper observes workload
completion independently of output, cancels its directly owned child
as needed, and stops remaining session members through checked
containment while its own recorded session leader still pins that
incarnation. The backend requests cancellation on the control pipe; it
does not kill or reap the anchor to cancel a command.

After cleanup, the helper sends one bounded terminal status record on
the status pipe: exact attempt and child identity, workload exit or
signal status, and confirmation that no other live session members
remain. It stays alive awaiting acknowledgement and cannot spawn more
work. Before acknowledging, the backend validates the record, confirms
the exact anchor is still live, and independently checks the recorded
session has no other live members. This live handshake pins the session
without requiring a delayed reap after exit. Only after acknowledgement
and clean helper exit/reap may the backend use the reported workload
status and clear the record. A missing, malformed or negative status,
an unexpected helper exit (even exit zero), or an incomplete handshake
enters recovery. Never interpret the helper exit code as workload exit
or cleanup proof. On Windows terminate and wait on the held Job Object.

Use a cancellation-independent cleanup context bounded by 30 seconds and,
for launch preparation, by the remaining launch phase deadline. It runs
after the command's execution budget, within the existing launch allowance
when applicable. Clear the child record only after the whole tree is
proven closed. On timeout, retain the exact child and attempt, return a
retryable preparation error and let reconciliation observe the same
anchor/job, including after restart. Do not start the agent, admit a new
writer, or remove that workspace while closure is unconfirmed. Propagate
this distinct retryable error through setup, launch and cleanup; do not
convert it into a nonfatal script warning or a successful removal.
The live owner relinquishes write authority by CAS to `stopping`;
only the cleanup reconciler can settle
that exact attempt in this boot. After a crash require the normal
backend-owner proof instead.

On recovery check termination of each recorded OS session or job. A
matching live Unix anchor continues cleanup after control-pipe EOF; wait
for it instead of sending a signal to an unpinned numeric SID. A proven
OS reboot on the same host ends the old local writers. A new backend
boot ID does not. On Linux require matching PID namespace and init
incarnation before inspection, session enumeration or signaling. Actual
reuse of the recorded session leader PID by a different birth token
within that namespace and OS boot proves the old session ended, because
the kernel reserves the PID while it is a session ID. Do not infer this
from `Inspect`'s `StateReused` alone. Once the anchor is reaped, use
numeric SID membership only to block or wait, never to signal orphaned
members. Darwin has no Linux PID reuse shortcut. If the namespace
differs, or dead-anchor containment/termination cannot be proved, wait
for positive evidence or require offline attestation. Do not infer
death from a different host or PID namespace. No SQL lock spans a
gated command or its cleanup.

Mutating Git commands on task roots and their hooks, setup, cleanup and
prepare commands are foreground work. Background descendants in the
same session or job are stopped with the command. A service intended to
outlive a command must use a separate service or dev-script lifecycle,
outside the owned session/job. Stop independently
detached workspace writers before attempting a move; command
containment does not supervise them.

