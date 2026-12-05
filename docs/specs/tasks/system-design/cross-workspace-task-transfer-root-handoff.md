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
ownership cleanup. Prove the backend and its filesystem writers have
stopped: the dispatch ownership proof covers the backend, not a surviving
Git child. Use the existing Git process identity/lifetime controls or
offline operator attestation when termination cannot be verified.

## Recover ordinary root mutations

Live operations for one task serialize behind a context-bounded in-process
gate. Wait for a live same-incarnation writer without holding SQL locks.
Nested helpers inherit the outer attempt instead of reacquiring the gate.
Keep durable CAS as the cross-incarnation fence. Transfer does not wait:
it returns `cleanup_active` for an active mutation. Do not hold the gate
across agent execution, prompt delivery or setup scripts.

Record a bounded intent before filesystem effects: operation kind, task and
placement, planned root/child and their prior identity or absence. Before
worktree creation also record repository, expected slot (or initial
preparation identity), clone and resolved branch/HEAD, and any branch
rollback identity. Record whether the operation is allowed to create
the path or use a pre-existing one; capture the resulting pinned
identity before publishing it. A target path is not proof of ownership.
After dead-owner proof, settle by kind:

| Mutation | Recovery of its exact attempt |
| --- | --- |
| Scratch ensure / marker initialization | Reuse the canonical scratch root if the task and no-follow ownership checks still match. If it is absent, clear the attempt and let ordinary destination launch create it. For an incomplete ensure on the exact owned root, finish the idempotent marker/initialization using the same checks as a normal ensure. Do not create a repository over foreign contents. |
| Worktree create, including initial preparation before an environment is persisted | When the durable inventory row exists, adopt it only if the pinned root, marker, Git registration and slot match. Otherwise, a clean, unpublished checkout proved to belong to the exact attempt can use the existing safe compensation checks (including branch CAS and no forced removal); persist that recovery outcome before release. Leave a changed or unprovable checkout untouched and record its path in existing recovery/retention inventory for operator review. Do not publish it as an active worktree. |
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
Report a typed ownership error for an affected slot until verified
recovery; that record is not an active writer. Transfer with an unmapped
artifact fails the ordinary inventory guard, not a stale busy claim.
An unavailable store or volume is not a settled outcome.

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
retain restore provenance: `OriginalWorkspacePath` and the delivery
generation's `OriginalWorkspace` describe the original agent-visible CWD.
When the old session `WorkspacePath` was the only source of that provenance,
save it as the restore original before invalidating it. Preserve native
tokens and worktree history. If the original is unavailable, keep an
explicit lost-original flag. A provider that requires a stable CWD gets
the typed restore error, not an equality check against a fabricated
original. `OriginalWorkspacePath` is restore data, never a launch locator.

Both explicit launch and workspace-only admission check the current root
binding before accepting cached environment/session `WorkspacePath`,
runtime launch paths or fallback resume candidates. A lost binding cannot
supply a launch path or fall through to a stale candidate. Repo-free
resume derives a new scratch path in the destination; worktree resume uses
only the existing missing-checkout path. A replacement at the candidate
path still fails normal collision and identity checks. Evaluation of the
new agent-visible CWD uses the preserved original: an adapter requiring
the original directory follows typed RestoreRequired/explicit recovery
rather than native load at a changed CWD. A directory-move-capable adapter
may load natively when its state is present. Retain the lost-path guard
until an admitted creation/restore registers a verified successor; never
route a stale session projection directly to it. An inaccessible volume,
lookup error or unverifiable identity is not `root_lost`.

Post-commit I/O failure leaves the move committed and the root fenced;
surface workspace initialization failure on use, never a transfer rejection
or empty-path fallback. Retry after storage is available. Scan pending
and replacing records at startup before ownership-based cleanup; consumer
retry covers incomplete startup reconciliation. Do not scan unrelated drift.

For permanent loss or an unprovable old owner, use
`kandev maintenance root-handoff`. Follow the provider-dispatch maintenance
conventions: bounded read-only listing of pending/replacing handoffs and
unfinished root mutations, opaque exact ref, `--home-dir`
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

