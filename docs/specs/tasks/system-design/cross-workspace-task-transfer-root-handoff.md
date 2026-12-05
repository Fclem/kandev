---
status: draft
system: tasks
requirements:
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-001
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-005
---

# Root ownership during cross-workspace task transfer

The [repository bindings design](cross-workspace-task-transfer-repository-bindings.md) owns repository remaps and transfer conflicts. This design defines the filesystem ownership and restore boundary for retained task roots.

## Verify retained roots

Inventory semantic and preparation roots from the task's worktree and
environment identities, plus any task-scoped scratch root from the retained
locator, execution inventory or canonical scratch resolver. Do not infer
ownership from a directory name. Pin each existing root with
`OpenDirectoryNoFollow`; verify its restart-stable physical identity, managed
path, task ID, task-dir name, layout and exact marker against source placement.
Bind identity to a managed-storage anchor reopened no-follow. Use a
Kandev-owned anchor nonce validated against its held directory file ID
and birth time, or a persistent filesystem object handle. Within that
anchor, require a root file ID with birth time or equivalent incarnation
evidence. Neither `st_dev` nor `statfs.f_fsid` is a durable volume ID.
Before commitment, refuse when this proof is unavailable; even a
repository-free task must have verifiable ownership of a root it retains.
After commitment, the expected volume is available only when the anchor
reopens and matches its recorded identity. Rotate copied anchor identity
records on independent storage restores; a path match alone is not proof.

An unmarked legacy root qualifies only at the exact owned path: UUID
`tasks/<sourceWorkspaceID>/<taskID>` for scratch, or the semantic root
identified by the task-owned environment's recorded `task_dir_name`.
Verify the no-follow anchor, actual root identity and absence of another
owner; name-pattern recognition alone is not proof. Record the expected
marker as absent. An absent root that never materialized needs no handoff.
A valid semantic marker with matching task ID, task-dir name and layout
but empty `WorkspaceID` is source-compatible only with the same canonical
ownership proof. Restore/recreate can write this form. Capture the exact
bytes and replace that marker through the normal CAS, not the absent-marker
create path. A nonempty foreign workspace ID never matches.
Reject foreign, ambiguous, symlinked, invalid, or unverifiable roots. For
repository-free tasks use `workspace_relation_unmapped`, not a
repository-specific rejection. An operational I/O error is not proof
of an unsafe root. Capture the task's root mutation epoch before filesystem
inspection. Re-read it under the transfer reservation and refuse stale proof
or an unfinished mutation; all root writers advance the epoch on admission,
including for first creation. Do not do filesystem I/O in the reservation.

Store the epoch in `task_root_mutations`, keyed by `task_id` and present
independently of transfer. Keep the epoch after release. Active rows hold
the exact attempt ID, expected placement, operation kind/reference,
expected root and backend boot ID plus held ownership-target nonce. Advance on admission
before any root I/O; release by exact CAS only after the writer stops.
Include this relation and `task_transfer_root_bindings` in the SQLite
writer and PostgreSQL `NOWAIT` transfer reservations. An active mutation
is retryably busy; a stale epoch retries proof without a terminal barrier.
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

Use a bounded, cancellation-independent cleanup context. Clear the
child record only after the whole tree is proven closed; on timeout
retain it and the exact attempt, return retryable preparation error and
let background reconciliation observe the same anchor/job. Do not make
a new writer or start the agent. The live owner relinquishes write
authority by CAS to `stopping`; only the cleanup reconciler can settle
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

Setup, cleanup and prepare commands are foreground work. Background
descendants in the same session or job are stopped with the command.
A service intended to outlive setup must use a separate service or dev
script lifecycle, outside the owned session/job. Stop independently
detached workspace writers before attempting a move; command
containment does not supervise them.

## Recover ordinary root mutations

The active durable attempt serializes root work for one task, from
first root effect through materialization and its configured setup.
Same-incarnation root waiters observe an in-process completion signal
keyed by the exact root attempt. They wait without a SQL lock, task
mutex or repository lock, then reload placement, environment, epoch
and attempt before admitting work. A root-settled result is not yet a
reusable environment. For start/resume that needs a ready environment,
follow the exact materialization launch signal described below instead
of reusing after root completion. Acquire task admission before
`repoLocks`; nested preparation uses the admitted token. Register
signals before exposing their claims and close them only after the
corresponding durable transition. Stop waiting at caller cancellation
or the workspace-preparation deadline, whichever comes first. The
shared execution path carries that deadline explicitly when it detaches
caller cancellation; expiry returns typed preparing and does not
cancel the owner.
Include a carried root attempt ID in `coalescedExecutionKey`, separate
from the recovery-claim ID. Transfer does not wait: it returns
`cleanup_active` for an active mutation. End the attempt before agent
start or prompt delivery; longer-lived runtime admission is separate.

Record a bounded intent before filesystem effects: operation kind, task and
placement, planned root/child and their prior identity or absence. Before
worktree creation also record repository, expected environment and slot,
clone and resolved branch/HEAD, and any branch rollback identity. Reserve
the task-owned environment and its assigned slot in the existing inventory
as preparing before creating its first checkout; do not make a second
environment when runtime publication later persists the launch result.
Pin the existing checkout for reuse, or create an exclusive empty
destination and persist its identity before giving that path to Git.
Record each child's preparation independently under the same attempt
for multiple repositories. Do not expose a preparing slot as ready to
Files, Changes or launch. Publish the verified checkout to that slot
before configured copies or scripts can change it, but keep the attempt
active until preparation finishes. For each configured copy, repository
setup, and task-level prepare step, persist `not_started`, `started`
or a completed outcome at its existing scope. Use the environment scope
for local and scratch preparation, which have no worktree slot. Record
`started` before the first copy effect or before releasing the corresponding child permit.
After closing the child tree, the exact settlement transaction marks
an indeterminate `started` step interrupted, preserving output and a
nonfatal warning. Interrupted and completed steps are terminal and
are never replayed. Keep `task_environment_prepare_ledgers` keyed by
`task_environments.id` and reserve it with the task inventory. Bind its
proof to the exact environment and slots. When the writer has not
handed off its live launch, leave the environment `creating`
with that launch's `materialization_session_id`. Settle root work and
the ledger without publishing `ready`. `persistTaskEnvironment` may
publish it only through the token-checked
`FinalizeTaskEnvironmentMaterialization`, which clears the materializer
and active launch token in that transaction,
including after nonfatal setup failure or a script timeout whose tree
has been proven closed.

The ledger tracks the exact materialization launch token (not just
session ID) and backend owner from root admission through final
environment publication. Bind the token to the session, placement and
root attempt. The launch's finalization checks that token and its
refreshed `creating` claim after election as well as the verified
inventory. It cannot publish for a replacement launch of the same session.
The abandonment clock or a session-state change cannot steal this
claim. Recovery or the cleanup reconciler may settle in place only
after proving the backend owner stopped or the exact live launch has
irrevocably relinquished finalization. A late start, failure or
finalization from that launch can no longer update the claim.

Under that recovery fence, if all required inventory is verified and
all steps are terminal, publish `ready` and clear
`materialization_session_id` and the launch token in the same transaction
that settles the attempt. Otherwise, when verified inventory has
`not_started` steps, keep the same row `creating`, clear the stale
materializer and launch token, and mark its ledger suspended with the
exact outstanding steps. Do not mark
unverified inventory ready or resumable; use the existing recovery
and artifact guards. The ledger protection and cleared claim commit
together so no binding sees an empty, unprotected creating claim.

Ordinary session binding may link to the suspended environment but
does not elect a materializer or expose a ready checkout.
`settleWorkspaceMaterializationClaim`, abandoned/failed re-election,
and launch/resume failure handlers recognize the protected ledger
before the legacy empty-inventory re-election and failed/reset-required
paths. A suspended or live-owned verified preparation must not enter
those paths. On abort after claim election, the exact launch either
relinquishes finalization for recovery, or settles its verified result
under the same rule; it must not mark the preserved environment failed
just because launch stopped.

While the ledger is suspended or owns a `creating` claim, only its
token-checked finalizer or fenced recovery settlement may leave
`creating` or clear the materializer or token. The successor election
only installs a new owner on the unowned suspended claim. Reject
generic persistence, including the non-materializer branch of
`persistTaskEnvironment`, `UpdateTaskEnvironment` and
`PersistTaskEnvironmentTransition`, with the typed workspace preparing
error. Guard persisted state, not the incoming environment snapshot.
In both generic repository transactions take the existing task cleanup
barrier and environment materialization lock in finalizer order, then
re-read the environment and ledger before changing the environment or
its repository rows. Use the same transaction fence for other claim
writers; no unguarded update by environment ID may promote a sibling
or discard its claim. Preparation's inventory writes use the exact
claim, not the generic persistence path.

Only an authorized session start or resume in the current workspace
can take a suspended claim. Under the successor root admission, CAS
the exact environment/ledger, placement, slot identities and empty
materializer to the same environment with the requesting session and
its new launch token. Revalidate physical proof outside the SQL lock.
Start and resume consult the ledger before `workspaceReuseAllowed`,
request assembly, retained-runtime reuse or a replacement of the
environment. Only the elected launch may proceed while it owns a
protected `creating` claim. A same-incarnation sibling encountering
that claim, including a loser of election, waits on a second local
signal keyed by the exact materialization launch token (not the root
attempt or session). Register the signal before committing token
issuance, at first root admission or successor election. Close it
after any committed transition that ends that token's ownership:
ready publication, self-settlement to suspended, relinquishment,
failed or artifact settlement, or reconciler settlement. An abort
can end both claims in one transaction; close both signals after
commit. Root settlement that leaves a live finalizer does not close
its launch signal. A failed claim transaction cannot leave a signal
registered for an uncommitted token.

Attach to the exact observed token, then reload on wake. Reuse a ready
environment; elect a suspended one only if authorized; route a failed
one to existing re-election/reset handling; honor artifact protection
and return busy for relinquished but unsettled cleanup. A legacy
`waitForTaskEnvironmentReady` iteration, including the binding retry,
re-reads the ledger with the environment state and switches to this
path as soon as the claim is protected. If no matching local signal
exists, reload once for a racing commit and apply the same state
rules. If it is still protected and owned by another incarnation, the
deadline elapsed, or its signal is unavailable, return typed preparing
without polling. Keep the original wait budget and hold no locks
across either wait.
The winner reloads its claim and carries outstanding-step authority
past existing-runtime fast paths; neither start nor resume may skip
to attach or replace the verified preparing environment.
`shouldPrepareEnvironment` must admit this case even with an ACP resume
token and no worktree/repository path. Force `WorkspaceReuseRequired`
for the elected recovery launch even when it is the materializer,
before any fresh checkout logic. Both preparers run the outstanding
steps after validating the retained workspace instead of returning
early. Keep checkout reuse validation: preparation cannot rematerialize,
switch branches or rerun completed work. Worktree
slot reuse still runs the outstanding per-repo copies/setup through the
ledger before it is considered ready. Setup and publication precede agent
start or native load. Apply the same rule to local repositories,
repository-free scratch, and worktree environments.

Startup, passive Files/Changes and transfer checks do not run setup on
the user's behalf. While an attempt still owns cleanup, return
`cleanup_active`. Once that attempt has settled and the ledger is
suspended with unstarted steps, return the retryable
`workspace_preparation_required` with session start/resume guidance.
While its materialization launch still owns finalization, the environment
is not transferable. Verified inventory with only terminal steps becomes
ready at orphan settlement and does not receive the preparation refusal.
After dead-owner proof, settle by kind:

| Mutation | Recovery of its exact attempt |
| --- | --- |
| Scratch ensure / marker initialization | Reuse the canonical scratch root if the task and no-follow ownership checks still match. If it is absent, clear the attempt and let ordinary destination launch create it. For an incomplete ensure on the exact owned root, finish the idempotent marker/initialization using the same checks as a normal ensure. Do not create a repository over foreign contents. |
| Worktree create, including the first materialization and each multi-repository slot | After the recorded writers stop, reuse a checkout if the pinned root/child, marker, Git registration/common directory, expected slot and intended branch/HEAD lineage match. Adopt it into the exact preparing slot if Git finished but publication did not. Local changes, including setup output, are not a mismatch. Preserve them; report interrupted setup through the existing nonfatal setup warning, without automatically rerunning a possibly started command. An exact unchanged partial creation that cannot be reused can use the existing safe compensation checks (including branch CAS and no forced removal). Preserve unknown, mismatched and changed-but-unproved results. |
| Recreate, restore, adoption and destructive cleanup | Delegate to their existing durable operation or intent when present. A committed result is reusable only with matching inventory and physical proof. For non-journaled paths, apply the same bounded inspection and preserve any changed or unprovable artifacts for recovery instead of adopting, replaying, or cleaning them implicitly. |

Clear the active attempt by CAS once absence, a committed result, or
compensation is proven. For preserved artifacts, write a terminal
`task_root_mutation_artifacts` record (attempt, task, expected slot/path
and known physical identity) in the same transaction that clears the
active attempt. Project it through task retention and cleanup inventory
while unattended, not as a live workspace association. Task deletion must
carry that protection to its retained-resource inventory before cascading
the task's rows. Startup and the next admission use these same rules after
offline owner attestation.
Report a typed ownership error on a conflicting slot or its owning
root. Do not create a replacement checkout for that slot or use the
occupant implicitly. An unmapped artifact is an inventory conflict for
transfer, not an active mutation. For a slot that already qualifies
for explicit inventory recovery/adoption, that operation may bind the
exact checkout under root admission and clear the matching artifact in
the same publication transaction. Do not relax adoption's existing
ready-environment and waiting-session requirements. An unprovable
artifact from first preparation cannot use that path; maintenance
verification is its only disposition.
For maintenance disposition the operator preserves or removes the
occupant and resolves its Git registration outside Kandev, then requests
exact verification through maintenance. Under root admission the backend must prove the
recorded path is absent on the expected anchor and no matching Git
registration or live slot still points there before it clears the
record; a foreign replacement, unavailable store/volume or ambiguous
Git state does not settle it. Neither path authorizes deletion, lease
theft or automatic adoption. After settlement ordinary admission and a
new reviewed transfer are available.

## Commit and reconcile the root handoff

Commit a task-owned `task_transfer_root_bindings` row per retained root,
keyed by task and managed-root-relative path, with placement and the transfer
receipt. Store root kind, managed storage anchor, pinned identity, exact
source and destination marker, operation ID and handoff state. States are
`pending`, `replacing`, `completed` and `root_lost`.
Reserve it with the task inventory. It is not audit or authorization data.
Multiple plausible scratch roots reject; never choose one by timestamp. Retain the completed
scratch locator across stopped sessions and further moves. `scratchWorkspacePath`
normally derives `<home>/tasks/<workspaceID>/<taskID>`; for a retained root,
resolve the stored physical locator first. Do not create a second scratch
directory, copy data, or fall back to launching without a workspace because
its handoff is pending. Quick-chat and run-owned directories are not task
scratch roots.

After commit, first try the handoff in post-commit reconciliation. Startup
and any admitted root consumer retry the same pending record before use.
In a short task-writer transaction, compare and set `pending` to `replacing`
for the exact operation, recording an attempt token and backend owner. Both
states block new transfers, ordinary root admissions and destructive cleanup.
Only the admitted owner performs the no-follow reopen, pinned proof and
handle-relative replacement **outside** the transaction. Atomically replace
the exact source marker's workspace ID, or create the destination marker
without replacement when the expected source marker was absent. Do not write
to a symlink, overwrite a newly appeared foreign marker or truncate a marker
in place. Sync the replacement and then CAS completion in a new transaction
using the exact replacing attempt and current placement. An exact synced
destination marker on the same root completes replay after the rename/commit
gap. On a replacement error return to `pending` only after that attempt
has stopped. Startup may reclaim a `replacing` attempt only after the
same durable backend ownership proof used for dispatch recovery, not on
timeout or a changed boot ID alone. Concurrent consumers cannot steal it.

Marker initialization, replacement and ownership-dependent cleanup acquire
durable task/root admission before filesystem effects and verify current
placement under the task fence. Release SQL locks before any filesystem I/O.
Keep that admission until the mutation ends. It serializes pre-commit proof
with backend writers; outside modification is detected by the reopened
no-follow path and identity checks. Replay of a completed transfer never
rewrites a successor's marker.
Do not stop a repository-free running session just to change its marker.
Gate new launch, Add Branch, workspace attachment and
adoption on completion; offline inventory repair reports a pending handoff
and requires normal backend reconciliation before inspecting or writing
that root. Storage inventory and workspace removal use the retained
root binding, including pending handoffs, instead of treating a source
scratch directory prefix as ownership. Source cleanup must not remove
those roots or their parent containers. Actual task deletion captures the
retained locator in cleanup inventory before the binding row cascades.

With the expected storage volume confirmed available, a definitively
missing root or a proven different directory settles the record as
`root_lost` without touching disk, releasing the handoff fence. Before
clearing matching scratch environment/session launch-path projections,
persist a typed `root_restore_origin_json` value on each affected
`task_sessions` row in that same transaction. Only the root-loss and
harness-generation transactions write it. Bind it to the current
incarnation and native conversation (use the same legacy incarnation
fallback as delivery identity). Preserve a matching value on later loss.
Store either the original CWD or explicit
`lost_original`. Precedence for that conversation is a nonempty committed
delivery generation `OriginalWorkspace`, then the preserved origin/flag,
then existing `OriginalWorkspacePath` and the old session `WorkspacePath`.
Do not use the target as the original when the flag is set; an adapter
requiring a stable CWD gets the typed restore error. Preserve native
tokens and worktree history. None of these original-CWD values is a
launch locator.

Both explicit launch and workspace-only admission check the current root
binding before accepting cached environment/session `WorkspacePath`,
runtime launch paths or fallback resume candidates. A lost binding cannot
supply a launch path or fall through to a stale candidate. Repo-free
resume derives a new scratch path in the destination; worktree resume uses
only the existing missing-checkout path. A replacement at the candidate
path still fails normal collision and identity checks. Evaluation of the
new agent-visible CWD uses the same precedence in resume construction
and lifecycle restore. Carry a typed original through `LaunchAgentRequest`,
the lifecycle launch request, `AgentExecution`, `RestoreIdentity`, and
the running row's `original_workspace_kind` and `original_workspace_path`
metadata: `known` (path), `lost` (no path), or `legacy_unknown` (old rows
without evidence). Only `legacy_unknown` may take legacy defaults.
Every runtime fallback, including `manager_lifecycle.go` reconstruction,
preserves `lost` rather than substituting the current path. A
directory-bound adapter follows typed RestoreRequired/explicit recovery
for `lost` or a changed CWD; a move-capable adapter may load natively when
its native state is present. Workspace-only successor registration cannot
replace or clear the session record.

After checking generation ownership, the generation-commit transaction
uses the preserved origin instead of any caller-supplied original for
the same native conversation: carry the known path or store an empty
`OriginalWorkspace` alongside the still-present `lost_original` record.
Only a committed new native conversation retires that record and seeds
its own original; a process or runtime replacement does not. Do not copy
lost-origin execution metadata into a different native conversation.
Retain the lost-path guard until an admitted creation/restore registers
a verified successor; never route a stale session projection directly to it.
An inaccessible volume, lookup error or unverifiable identity is not `root_lost`.

Post-commit I/O failure leaves the move committed and the root fenced;
surface workspace initialization failure on use, never a transfer rejection
or empty-path fallback. Retry after storage is available. Scan pending
and replacing records at startup before ownership-based cleanup; consumer
retry covers incomplete startup reconciliation. Do not scan unrelated drift.

For permanent loss, an unprovable old owner or an unresolved artifact, use
`kandev maintenance root-handoff`. Follow the provider-dispatch maintenance
conventions: bounded read-only listing of pending/replacing handoffs,
unfinished root mutations and unresolved artifacts, opaque exact ref, `--home-dir`
and `--json`, raw existing-store access, no schema migration, version and
schema checks. `--settle <ref> --confirm-dispatchers-stopped` requires the
operator to stop and prevent restart of all relevant backend/root writers.
Under ownership locks and the exact operation/attempt CAS, return an
abandoned `replacing` attempt to `pending`. With explicit
`--declare-root-lost`, the operator instead attests that the root is no
longer usable and applies the same lost-locator transaction. Neither
operation opens or changes the root or uses a foreign directory. The
workspace-initialization error directs an authorized operator to this
procedure without disclosing paths or claim IDs in transfer errors.
The same maintenance mode can attest an abandoned `task_root_mutations`
owner stopped. Record that attestation against the exact attempt so normal
startup can reconcile persisted effects. Do not clear the mutation or
permit `--declare-root-lost` on a mutation reference.

For an artifact, use
`--settle <ref> --confirm-dispatchers-stopped --verify-artifact-removed`.
This only records a verification request against
that exact record. The CLI does not open the root, change Git, or release
protection; startup or next admission reports the result of the absence
and registration checks above. A stale ref or mismatched physical identity
cannot release another artifact. A failed verification leaves the artifact
listed with its reason and permits another review.

