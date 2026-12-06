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
its subprocesses. While holding a root mutation, use the gated child
launcher for every subprocess that can change the task root or backing
Git state for the admitted operation. This includes scratch `git init`
and its initial commit, worktree add/remove, checkout, restore,
recreate, adoption, managed-clone relocation, recursive submodule
updates, git-crypt config/checkout/reset, repository setup/cleanup and
task-level prepare, including the no-message paths. This also covers
hooks, filters and other helpers those commands invoke. Classify by
effects, not by helper name: move relocation's `worktree move`, `fetch`
and `update-ref` out of `runBoundedGitInspect` to the gated writer path.
Reset's backend `PushEnvironmentBranch` is also a gated writer: it
can update backing refs and invoke hooks and credential helpers. Keep
hooks and noninteractive credential behavior unchanged. The object-free
`detectBranchRemote` config read can use the permit-free profile.

Only allowlisted local Git inspection that cannot invoke helpers or
write state may bypass a permit. Share the profile across
`runBoundedGitInspect` and `gitBytes`: `GIT_OPTIONAL_LOCKS=0`,
`core.fsmonitor=false`, disabled hooks, `GIT_NO_LAZY_FETCH=1`, no
external diff or textconv, and no explicit recursive fetch or network
transport. This is the only profile permitted in adoption's commit-time
proof. Never suppress submodule dirtiness: when checking cleanliness use
`--ignore-submodules=none` even when fetch recursion is disabled.

Worktree `status` and diff can invoke clean/process filters. A global
or system driver definition alone is not evidence that a command will
invoke it. Inspect effective config for the checkout and each populated
nested submodule. Where a driver is defined, prove whether it applies
to the exact paths the command may read: for index paths pipe
`git ls-files -z` to `git check-attr -z --stdin filter`, using the same
working-tree attribute view as the command. Do not select an alternate
attribute tree (`--source`, `GIT_ATTR_SOURCE` or `attr.tree`); if the
requested view uses one, the permit-free proof is unavailable.
Before trusting `check-attr`, prove the relevant attribute sources
are available. Enumerate stages and skip-worktree state with
`ls-files -t --stage --sparse -z`, keeping sparse directories visible.
On Git versions without `--sparse`, omit it only for a proven ordinary
index. A sparse directory hiding relevant sources makes the proof
unavailable. For each
relevant indexed `.gitattributes` whose worktree file is absent,
unusable as an attribute source, or skip-worktree, verify the indexed
blob exists with `git cat-file --batch-check` under the permit-free
profile. Apply the promisor guard below before object or attribute
reads. Without lazy fetch, Git can report `unspecified` for a missing
attribute blob rather than returning an error; never treat that result
as proof a driver is inert. An applicable clean/process or required
driver, incomplete path set or unproved lookup requires a permit.
Route those cases through the gated path for cleanup,
registration-failure compensation, archive manifests and relocation,
outside SQL. Do not disable filters to alter the cleanliness result.
Adoption's commit-time proof and transfer
preflight have no permit path; refuse an unprovable read.
Task-delete preflight and admission use the same permit-free proof:
`InspectDirtyWorktrees` returns a recoverable `CleanupInspectionError`
without running unsafe status. Preflight reports `unknown` and requires
discard consent. Without the existing `AllowUnverifiedWorkspaceChanges`
acknowledgment, admission returns the retryable inspection failure, not
dirty or clean.

Before any permit-free object read, check effective
`extensions.partialClone` and `remote.*.promisor` using config reads
that need no objects. With a promisor (including in a Git child such as
submodule status), require verified no-lazy-fetch support in the actual
Git executable. Accept upstream versions known to contain the change
or an explicit capability proof for a backport; an unrecognized version
or merely setting the variable is not proof.
Keep object-free identity/config reads available. For a potentially
fetching read without proof, use a permit outside SQL where allowed;
otherwise return an unproved inspection without starting the read.
Run explicit network inspection such as `ls-remote` before root
admission or through the gated launcher outside SQL.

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

Use a cancellation-independent cleanup context of at most 30 seconds
starting when the command exits, reaches its own budget or is canceled.
It does not consume the command budget or the runtime phase's own timer.
The next phase starts only after verified closure and remains subject to
its caller's remaining deadline. End-to-end callers such as MCP
auto-start and Office handoff still count containment against their
existing wall-clock ceilings; there is no additive allowance for
sequential commands. Waiter expiry or reservation backstop expiry
does not prove the writer stopped or clear the root fence.
Clear the child record only after the whole tree is proven closed.
On timeout, retain the exact child and attempt, return a
retryable preparation error and let reconciliation observe the same
anchor/job, including after restart. Do not start the agent, admit a new
writer, or remove that workspace while closure is unconfirmed. Propagate
this distinct retryable error through setup, launch and cleanup; do not
convert it into a nonfatal script warning or a successful removal.
The live owner relinquishes write and finalization authority by CAS
to `stopping`, retaining the exact child and recording containment
pending on the attempt. Apply the root-handoff admission and wake rules
to later callers and in-flight waiters. Only the cleanup reconciler
can settle that exact attempt in this boot; after a crash require the
normal backend-owner proof instead.

Use a distinct `ProcessContainmentPendingError` with reason
`process_containment_pending` and an internal exact attempt reference.
Do not wrap `ErrWorkspacePreparing`: the legacy ready wait is not a
containment check. Error text and public responses contain no paths,
process IDs or internal attempt references. Web start/resume and MCP
`spawn_session` surface a recoverable conflict; MCP `create_task` records
the safe reason in its asynchronous auto-start diagnostic. Guide users
to wait for cleanup or contact the operator if identity is unprovable,
not to reset the workspace.

Office direct and routed launches use a `process_containment_pending`
routing status with an exact-attempt block reference. Apply the same
generic-release exclusions and CAS principle as the preparation park.
Only verified settlement of that attempt (checked in the lift pass and
at startup as well as on settlement) returns the run to normal dispatch.
The run header shows localized containment guidance without the block
reference. Do not retry on a timer, charge a retry or escalate to the
CEO while the attempt owns the fence.

## Capture quiescent inventory

Use one read-only database snapshot (SQLite read transaction, PostgreSQL
`REPEATABLE READ READ ONLY`) for the canonical task's root epoch, active
or stopping attempt, unfinished removal checkpoints, and the environment
and repository inventory those rows protect. Refuse busy at capture
if any attempt or checkpoint is unsettled, even if it later settles
without changing the epoch. Do not retain the snapshot during Git or
filesystem inspection. Recheck epoch and blockers in the write reservation.
At either check, reset returns `process_containment_pending` for a
stopping attempt with unconfirmed containment and `cleanup_active` for
other unsettled work. Transfer deliberately projects both as retryable
`cleanup_active`; its generic guidance includes contacting the operator
if cleanup remains blocked, without disclosing any attempt.

## Durable removal checkpoint

Use `task_worktree_removal_checkpoints`, separate from
`resource_snapshot`, keyed by cleanup operation ID, worktree ID and
pinned incarnation. For a durable continuation, use the job ID or
other durable originating operation ID. Only a retry with that exact
durable identity can look up and reuse its unfinished intent. For a
synchronous invocation, the operation ID is a fresh server-issued
caller token. Stamp the token and its backend ownership on the
checkpoint; a new request never looks up an intent by task,
environment or operation kind. Create the checkpoint at the common
audited removal entry point before any gated audit or script, recording
owning task and placement, caller or durable owner, and cleanup policy.
Reserve this relation with root mutations for SQLite and PostgreSQL
`NOWAIT`. Unfinished removal blocks transfer as `cleanup_active`.

Record continuation ownership explicitly. A durable owner can finish
the originating operation and its inventory effects after restart:
cleanup jobs dispatched by the job runner, automation retention
intents, and reconciler-owned operations with a durable parent. These
owners persist a waiting checkpoint on the exact active checkpoint
before returning or yielding. Jobs park without spending bounded retries.
Keep the claim generation monotonic; if a claim counted toward the
budget, credit it once in the exact park transaction, separate from the
generation used by CAS. No waiter dispatches while blocked. Do not merge
authority or overwrite the predecessor's policy or evidence.

A synchronous owner that returns busy or fails does not authorize
later removal. If a distinct request already owns the worktree
incarnation, return `cleanup_active` or `process_containment_pending`
according to the existing attempt state. Do not edit that request's
checkpoint or inherit its script state, audit or discard consent.
Close only the new request's own checkpoint as `superseded_by_caller`
before responding, rather than installing a runnable dependency. A
reset job used as a synchronous fence is not a continuation just because
it has a job ID. Apply the same rule to synchronous destructive delete,
handoff and rollback callers unless they explicitly transfer all
remaining effects to a durable owner and return an accepted outcome.
Use the per-invocation reset operation ID as its caller token. Under
the task cleanup barrier, reserve the canonical owner's root attempt
with the reset claim in the same transaction, checking for competing
root attempts and unfinished removal checkpoints. Either reservation
refusing rolls back both.

Use the quiescent inventory capture above for reset. Recheck epoch,
environment identity and ownership generation under the claim transaction
before exposing either claim. If the environment is gone return
`ErrNoEnvironment`; a replacement, ownership change or stale epoch is
retryable `cleanup_active`. Derive the push target, planned children and
teardown only from the admitted inventory.
Hold admission before push and through teardown and removal; nested
writers use that token. Release only this
caller's reset claim. A push whose tree is not confirmed closed returns
`ProcessContainmentPendingError` before teardown. Retain the reset
claim and exact root attempt/child for reconciliation, not ordinary
failure release. Transfer stays `cleanup_active` until settlement.
Bind the prepared reset job ID and caller token to the root attempt.
Startup cannot cancel that barrier before the attempt settles. After
verified closure, atomically settle the exact child/attempt and CAS
that exact prepared job to failed, without resuming reset. Resolve an
uncertain commit with fenced read-back of both records; never release
a successor's claim.

The reset HTTP handler maps typed containment and cleanup conflicts
to 409 with closed codes `process_containment_pending` and `cleanup_active`.
`task.launch.recover` maps both reset and relaunch refusals as specified
in the [launch recovery contract](task-launch-failure-recovery.md#recovery-action-contract).
On desktop and phone, explain to wait for cleanup or contact the operator
if closure cannot be verified. Do not expose paths, PIDs or internal
attempt references, or suggest repeating reset while still blocked.

Reconciliation must never promote a synchronous checkpoint. Match the
exact caller token, backend ownership and checkpoint on busy close,
irrevocable handoff and reconciler supersession. If the live caller
cannot commit its close, hand that exact request to the cleanup
reconciler and stop work. Startup and ongoing reconciliation settle
it as `superseded_by_caller` only after proving that caller ended or
handed off, and verifying under the owner fence that the request has no
unresolved child. Do not use proof for a competing attempt. Close by CAS
without initiating removal on its behalf, then resolve durable waiters below.
Only a fresh authorized request may act for the synchronous caller.

Retain the predecessor's terminal disposition until waiters consume it.
On settlement and at startup, resolve the exact dependency under the owner
fence. If removal and inventory finalization were verified, settle the
waiter as already removed, without touching a replacement. Otherwise
when the predecessor is terminal (including superseded), revalidate
waiting requests with their own authority and audit. Admit one eligible
successor for the same incarnation in persisted registration order with
an ID tie-break, and bind remaining waiters to it. Do not infer completion
from absence of a checkpoint. Promote or close waiters by exact CAS so a
restart cannot lose a removal request or start two writers.

This applies to both `RemoveByID` and `RemoveByIDWithReceipt` and to
batch removal. Wire automation retention, environment reset/destroy,
single- and multi-repo handoff cleanup, workspace-source materializer
rollback, the stored-worktree path of preparation rollback, and
task/workspace deletion and archive cleanup that arrive without a
cleanup job. Paths lacking durable cleanup storage cannot run the
script. Startup and the existing cleanup reconciliation pass resume
runnable intents with a durable owner after exact owner/child recovery,
even when the in-memory retry queue is gone. Check the originating
operation's authority (including retention, borrowers, placement and
discard consent); an unavailable proof defers, a verified superseded
operation closes without deletion. Resumption authorizes only the
recorded worktree, not a parent resource or a replacement checkout.
Keep unfinished evidence across task/environment deletion via retained
cleanup inventory; it must not disappear with the live worktree row.

Commit `started`, its root attempt and child ID, and the pre-script
audit decision (path and registration identity, adoption mode, branch
ref/OID and branch-deletion decision) with child registration, before
releasing the permit. An uncertain commit does not release the permit.
Commit `settled` with child clearance after verified tree closure,
by exact checkpoint/attempt/child CAS even for a retry-wait or orphaned
running job. Whole-blob progress writes cannot touch either transition.
Keep the row until physical removal and inventory finalization or a
verified terminal disposition.

Only a retry of the same durable operation can reuse its script
checkpoint and pre-script cleanliness decision. Wait for closure if
`started`; skip a `settled` script, reopen the no-follow path, and verify
incarnation, adoption authority, Git registration and branch identity.
Do not treat the script's own changes as a new pre-script dirty refusal.
A new synchronous request authorizes and audits from scratch after prior
work settles. Preserve ref CAS and existing branch safety checks; a
changed identity or authority never inherits permission.
Ordinary script failure remains best-effort after closure, even when
proven late. Record a missing result as interrupted, not replayable.

Propagate `ProcessContainmentPendingError` through best-effort cleanup.
For a durable owner, park on the exact child without spending normal
retries. On settlement the next claim resumes the audit if no script
started, or continues removal without replay if the script settled.
For an exited synchronous owner, keep process evidence and the root
fence until closure is verified. Record terminal supersession without
removing on its behalf, and reconcile only effects already proved.
Then resolve independently authorized durable waiters as above.

## Restart proof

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

Git writers under task-root admission and their hooks and filters, setup, cleanup and
prepare commands are foreground work. Background descendants in the
same session or job are stopped with the command. A service intended to
outlive a command must use a separate service or dev-script lifecycle,
outside the owned session/job. Stop independently
detached workspace writers before attempting a move; command
containment does not supervise them.
Agentctl Git actions, turn checkpoints and branch renames while a runtime
is live retain the existing command behavior in `common/subproc`; this
design does not put them under task-root admission. Repository transfer
requires runtime quiescence rather than supervising those actions.

