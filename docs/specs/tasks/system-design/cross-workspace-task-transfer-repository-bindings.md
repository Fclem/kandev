---
status: draft
system: tasks
requirements:
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-001
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-005
---

# Repository bindings during cross-workspace task transfer

This design implements AC-TASKS-CROSS-WORKSPACE-TRANSFER-001.7–001.9. The [transfer design](cross-workspace-task-transfer.md) owns authorization, transaction ordering, receipts, and replay. The [workspace system](../../workspaces/README.md) remains the owner of repository registrations and physical checkouts.

## Destination resolution

Reuse new-task repository identity normalization and destination validation, not the task initializer, default-branch calculation, or `FindOrCreate` path. `GetRepositoryByProviderIdentity` chooses the oldest duplicate for task setup; transfer instead needs the full cardinality of active, authorized matches. Match by canonical provider/scope and immutable provider repository ID where known, otherwise by verified origin and full namespace/name for a legacy provider that supports that identity. Never fall back from a mismatched or incomplete authoritative identity. For local registrations use verified physical Git identity, not display name or textual path equality. Require a one-to-one mapping for all distinct source registrations. Resolve existing destination registrations only; do not copy source policies or config.

Preflight in the task service after access and committed-outcome checks. Require every live registration referenced by the task to be active and owned by the expected **source** workspace before resolving any destination. Enforce the same predicate again under reservation, including if the destination happens to own an already-mismatched reference. Transfer is not a repair for historical ownership drift.

## Repository reference catalog

The repository shares one explicit reference catalog between inventory, reservation, and remap. For each present relation, use the paths below to identify rows that actually belong to the moving task. A blank optional repository ID is not a registered repository. A required ID that is blank, missing, or foreign rejects; do not hide it with an inner join to `repositories`.

| Relation and task reachability | Treatment |
| --- | --- |
| `task_repositories` and `task_sessions` by `task_id`; `task_environment_repos` via task-owned environments and sessions' `task_environment_id` | Rebind the live `repository_id` in place. Reject borrowed environments or environments referenced by sessions of another task. A nonempty `task_repositories.branch_policy_id` or live remote-contribution credential binding blocks transfer: neither is destination-owned. Do not clear the ID, relabel the frozen snapshot, or recompute branch selection from destination defaults. |
| `task_environment_recovery_claims`, `task_environment_recovery_operations`, `task_environment_recovery_artifacts` via `task_environment_id`, `owner_task_id` or `session_id` | Active claims/operations block as busy. Do not rewrite operation IDs, `selected_repository_ids_json`, or artifact ownership. An ended operation without a claim or registered artifacts is historical status only and remains unchanged. A remaining artifact registration blocks even without an active claim; later recovery/cleanup can still consume its source identity. |
| `turn_repository_changes` via `turn_change_sets.task_id` through `change_set_id`; `turn_history_cleanup_intents` by `change_set_id` | Unsettled turn capture/resumable preservation that still needs a source execution blocks as busy. Settled rows retain snapshot provenance; `task/changes.ContentService` and the history compactor use the recorded checkout, source Git directory or archive key, not destination repository registration. Keep `repository_id`, checkpoint IDs, and archive keys unchanged. Independent cleanup intents can outlive their parent change set; leave their already-owned archive/physical cleanup identity alone. Test that settled history is still readable after transfer. |
| `task_review_findings` by `task_id` | Rebind nonempty `repository_id` for diff anchoring and supersession only when the reviewed checkout is preserved. An active review capture blocks until it settles; preserve run IDs and diff anchors. |
| `task_delivery_ledger` by `task_id` | Rebind `repository_id` and `workspace_id` with placement. Preserve row ID, evidence rank, timestamps, sequence and `reached_default_*`; the next sweep may refresh using the destination binding. Reject a destination key collision, not the mere existence of a ledger row. |
| `github_pr_watches`, `github_task_prs`; `gitlab_task_mrs`, `gitlab_mr_watches`, by task/session | Rebind the existing observation and association IDs, repository ID, and workspace ID where stored. Require the exact provider resource origin and repository identity plus a destination provider configuration for the same host. For a local registered checkout derive origin using the same provider resolver as the watch writer; for legacy rows accept only that resolver's unambiguous canonical host. Preserve branch, PR/MR number, state, and watch retirement. A missing matching provider configuration is retryable; verified identity mismatch is not. |
| `github_task_pr_automation_options`, `github_task_ci_pr_state`; `gitlab_task_mr_automation_options`, `gitlab_task_mr_state`, by task and provider association key | Rebind keys only through verified linked PR/MR mappings. Preserve options, counters, `last_fix_checkpoint_json`, settled GitLab unknown-delivery signature markers, `last_*_session_id` references to preserved sessions, and settled `fork_ci_approval_*` run/error identifiers. These are configuration or dedup history, not authority to dispatch. Unfinished local queue/turn reservations or an active provider admission block temporarily. Reauthorize new actions in the destination. |
| `github_fork_ci_approval_claims` by mapped PR and workspace run-attempt key; `task_id` only for attribution | Preserve settled suppression in the source and install it under the destination key even if a sibling task claimed it. The selection, active claim check, and collision rules are below. |
| `task_repository_action_claims` by `task_id` and stable association key | An unsettled send window blocks as busy. Do not copy or rebind the admission. |
| `plugin_instances`, `workspace_inventory_recovery_receipts`, by task/session or environment | Reject repository-bound rows rather than rewrite plugin grants or inventory recovery receipts. Existing workspace-owned relation guards still apply. |
| `.kandev-workspace.json` on retained task and scratch roots | Rebind the `OwnershipMarker.WorkspaceID` in place through the committed root handoff below. A foreign or invalid marker is not a source root. Paths, task identity and layout do not change. |

Extend discovery to flag a row with an unclassified nonempty `repository_id` (including an actual FK to `repositories.id` under another name) reachable by `task_id`, `owner_task_id`, `task_environment_id`, `session_id`, or `change_set_id`. Use fixed join predicates, not arbitrary graph traversal or guessed JSON keys. Declare known operational references embedded in JSON in the catalog; do not scan immutable transcripts or history blobs for ID strings. Register other task ownership paths explicitly when introducing them. Include present candidate relations and the required join tables in the same reservation set before validating or mutating; do not treat an unclassified table as safe because it was not in the old task-keyed census. Check a synthetic task-keyed and an indirect environment-keyed relation with another task's row as a negative control.

## Checkout and runtime admission

For retained checkouts, reuse the read-only worktree identity checks from [managed clone relocation](managed-clone-relocation.md). Verify the repository, branch registration, actual common directory, and ownership and cleanup scope. The worktree must be usable from the destination in place and survive removal of the source registration. A same-remote workspace-managed checkout does not meet that test: `WorkspaceProviderRepositoryPath` includes the workspace ID. Unmaterialized attachments can map, as can local checkouts with independently verified, stable shared backing. Do not treat legacy managed paths as shareable based only on equal paths. The relocation writer creates and publishes a replacement checkout; do not call it or copy files to make a task eligible.

Repo-backed sessions must have quiesced, including retained agentctl/executors, prompt/launch reservations, workspace mutations, and cleanup or recovery claims. A terminal session label or empty in-memory execution store does not establish quiescence. Evaluate persisted runtime identity and any unfinished runtime admission, including session-, environment-, and task-keyed workspace-only reconstruction (`GetOrEnsureExecution*`, `EnsureWorkspaceExecutionForSession`). Files, Changes, shells and other passive access must use the same boundary as launch/resume because they can reconstruct a retained executor.

Distinguish a stopped conversation record from retained compute:

- `repository_runtime_busy`: an unfinished admission, running or stopping row,
  active agent or workspace-only execution, verified per-session bootstrap
  handle, or unresolved liveness of a *claimed per-session* process.
  `Unknown` on such a process is not proof of teardown.
- **Stopped host resume handle:** `runtime=standalone`, Local or Worktree
  executor identity, `status=stopped`, `local_pid=0`, no active execution for
  the session or environment, no matching agentctl instance in the authoritative
  standalone inventory, and no unfinished admission. The standalone
  `agentctl_url`, `agentctl_port` and `pid` describe the shared control server,
  not a session process. Do not pass an already-repaired stopped row to
  `RowProcessLiveness`: no PID there is intentional, including after restart.
  Keep the row, prior `agent_execution_id`, `resume_token` and provider/profile
  provenance. A started session must still support native continuation.
- `repository_context_unsupported`: a stopped row or environment still bound
  to a remote/container runtime or a sandbox/control handle whose reuse or
  teardown cannot preserve the conversation and checkout in place, including
  Docker, Sprites, SSH and Kubernetes compute. Do not copy or retire it during
  transfer. A provider whose conversation can only be loaded by reattaching
  the old runtime is unsupported even if the old process has stopped.

The orchestrator owns release of an idle workspace-only execution through
`reclaimIdleSessionsOnce` → `reclaimIdleSession` → lifecycle
`CleanupStaleExecutionBySessionIDIfCurrent`. Close active shells/Files/Changes
access and wait for the existing idle cutoff plus the next eligible reaper
tick. Cleanup runs only when consumers and active turns have released ownership.
Extend the existing idle-reclaim admission if the workspace-only path is not
classified there; do not make a move stop a process. Tests use an observable
release or a controlled clock, not a sleep. Inventory ambiguity remains busy.

### Retained root ownership markers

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
At startup recover dead owners with the dispatch ownership proof before
reconciling handoffs or starting ownership cleanup. Reconcile linked
durable worktree/cleanup operations through their existing recovery path;
do not release protection for unresolved physical effects. For a marker-only
write, re-read the exact path and marker with no-follow ownership checks
before clearing the dead attempt. Never steal on elapsed time alone.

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
`root_lost` without touching disk, releasing the handoff fence. The same CAS invalidates
matching scratch environment and resume path projections; preserve
conversation tokens and worktree history. Both explicit launch and
workspace-only admission check the current root binding before using any
cached environment `WorkspacePath`, `OriginalWorkspacePath`, or runtime
path. A `root_lost` binding cannot supply a launch path or fall through
to a stale resume candidate. Repo-free resume derives a new scratch path
in the destination; worktree resume uses only the existing
missing-checkout path. A replacement at the candidate path still fails
the normal collision/identity checks. Retain the lost-path guard until
an admitted creation/restore registers a verified successor; never route
a stale session projection directly to it. An inaccessible volume,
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

## Commit and replay

Bind preflight to the exact source/destination placement, ordered repository inventory, registration identity and revision, environment ownership generation, worktree handles, and runtime admission. Revalidate under the existing workspace-first transfer reservation. `repositories`, `task_environment_repos`, `executors_running`, recovery claim/operation/artifact relations, and all repository catalog query targets enter the existing PostgreSQL `NOWAIT` set, even when they have no direct `task_id`. Use SQLite's existing writer reservation. Atomically update the mapped IDs and placement; retain row identities. Keep Git/provider I/O outside the database transaction.

Use the shared task-row/writer fence on both sides. A writer inserting, upserting, changing or reparenting a live repository binding must re-read the captured task/workspace and check the active registration's workspace in its own transaction before it can persist. For environment slots, lock and check through `task_environments.task_id` and the expected owner generation. In `worktree.SQLiteStore.CreateWorktree`, checking slot uniqueness is insufficient: after remap, the old ID can insert a different `(environment, repository, branch)` key. Apply the same fence to adoption/dedup/repair and pending repository-backed integration writes rather than trusting a previously prepared payload. Reads and historical cleanup that do not grant, create, or change bindings are not writers of this contract.

Fence producers as well as manual association changes: delivery `Sweep` → `Repository.Upsert`, GitHub `Poller.reconcileWatches`/branch refresh → `EnsurePRWatchForWorkspace`/`Store.CreatePRWatch` and task PR association, and GitLab `EnsureMRWatch` and `Store.UpsertTaskMR`. Under the task-row lock, issue a fresh read of task placement and active registration/association ownership before writing, including on conflict-update and watch refresh. Do not create a new destination binding from a stale source snapshot or write its workspace ID back. A PostgreSQL read in an upsert evaluated before it waited on the lock is not a substitute for re-reading after acquiring it. Any provider action that publishes or mutates external state must hold the matching durable admission until it settles; purely read-only observation can run ahead, but cannot publish stale results.

### Fork-CI suppression

Select relevant source rows by the verified PR's canonical provider host,
base repository, PR number and run-attempt identity under the source
workspace, not by the task that originally won the claim. Use the claim's
recorded PR and head with the provider's run-to-PR binding when needed.
Verify host from the scoped association; use exact provider evidence for
ambiguous legacy rows, not an owner/repo string match across hosts. Bind that
proof to the PR and claim keys re-read under the reservation.

A matching `claimed` row at either workspace key blocks as busy, including
one owned by a sibling. For `approved` or `failed`, retain the source key,
detach task and registration attribution only if it names the moved task,
and install a settled destination marker with the remapped association.
Keep an existing settled destination marker on collision. Do not copy raw
error text or grant authority to retry the same run attempt.

The [provider dispatch design](cross-workspace-task-transfer-provider-dispatch.md)
owns live action admission and recovery for the two reserved claim relations.

### Runtime handoff and outcome handling

Runtime admission persists its task/workspace ownership fence **before** resolving source environment values, obtaining credentials, or starting/reusing an executor. Keep that admission visible to transfer until the attempt either owns a durable `executors_running` row or has proved launch/reconstruction ended and all pre-commit resources were torn down. No gap between the claim and the runtime record. When an existing durable launch claim already proves this contract, reuse it; if workspace-only reconstruction has none, add a narrow durable task-scoped claim keyed by the exact attempt and expected workspace. Release on exact completion/cleanup or startup reconciliation of that attempt, never on a timeout or missing in-memory state alone. An old request losing the race must fail before resolving the old environment; a new request rereads destination state. Do not hold database locks across external execution.

A preflight refusal is not a settled Web response. Preserve receipt precedence and the established denial rules; revalidate before a serialized rejection. An out-of-transaction proof that became stale must be repeated by a new attempt, not silently used or promoted to an unsupported-context decision.

| Observed cause | Web outcome | Durable barrier |
| --- | --- | --- |
| No unique active identity match in the destination (missing, deleted, wrong identity, duplicate, or changed candidate set), or missing destination configuration for the required provider host | `repository_mapping_required`; re-resolve all candidates on an exact retry | No |
| Admitted repository launch or reconstruction, live runtime or unproven host quiescence, in-flight provider action, queued/in-flight work, pending repository mutation, active review or unfinished capture | `repository_runtime_busy` | No |
| Cleanup, recovery, relocation, active root mutation or pending/replacing root handoff | `cleanup_active`, including repository-free tasks | No |
| Invalid source ownership/identity, bound branch policy or unsupported binding (including source-only provider operation state), shared/foreign environment, verified different checkout backing, provider row origin inconsistent with the mapped repository identity, retained remote compute, or slot collision | `repository_context_unsupported` | Yes |
| Task placement or caller generation changed | Existing `source_changed` path | Yes |
| Reservation contention | Existing `relations_busy` path | No |
| Operational Git/filesystem/provider/DB error, cancellation, or proof invalidated without a classified domain refusal | Existing infrastructure/cancellation path; uncertainty, not a 409 claiming a verified mismatch | No |

The request binds a destination, not a previewed registration ID, so a corrected destination mapping can complete the same request. `repository_mapping_required` and `repository_runtime_busy` are explicit additions to the non-terminal switch. A direct, definitive Web rejection may ask for a new reviewed submission; **Check result** retains the old exact key and treats neither retryable reason as proof of terminal failure.

In the transfer transaction, write a typed, predecessor-scoped handoff
marker on the stopped host row, bound to the transfer operation ID,
destination workspace and retained `agent_execution_id`. This row holds
conversation identity but not reusable compute. After verified teardown,
clear runtime handles and retain only allowlisted conversation provenance.
Clear equivalent source-scoped state from any other persisted resume input, or
reject when it cannot be separated from a required continuation handle.
`executor_resume.go` retains `PreviousExecutionID` as predecessor provenance
so `resumesSession()` and its consumers keep existing behavior, including
non-replay of the initial prompt and resume-only push-preflight tolerance.
Pass the handoff in the typed executor request, not carry-forward metadata.
Enforce it in both workspace-only and agent launch/reconnect: it applies
only while the row still names that predecessor. The predecessor cannot be
adopted; another same-session instance may be adopted only if it has current
destination admission, otherwise treat it as an ownership conflict. Do not
stop an admitted destination owner by matching session ID alone.

Consume the marker when the first admitted destination successor with a
different execution ID durably replaces that exact row. Update ownership
and clear the marker together; do not inherit it via
`buildRunningFromExecution` or consume it before durable registration,
on a stale write, or on transfer receipt replay. A Files/Changes successor
can take ownership without consuming the native resume token. Subsequent
launch and startup recovery treat that successor normally.

Do not carry `ShouldPersistMetadataKey` runtime fields from the stopped
source row. The next agent launch obtains `resume_token` through the same
provider/profile validation and calls `session/load` on destination compute.
It must not substitute `session/new` for a valid preserved conversation. Build
repository environment, `env_secret_id_*`, proxy/MCP configuration and broker
scope from the destination. Existing broker `Issue`, `Redeem`, and `Reissue`
authorization must reject source scope after the switch; no credential token or
source secret is carried forward. Exact transfer receipt replay never scrubs
metadata again, changes admission, or touches a successor runtime.
