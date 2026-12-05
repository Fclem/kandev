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
| `github_task_pr_automation_options`, `github_task_ci_pr_state`; `gitlab_task_mr_automation_options`, `gitlab_task_mr_state`, by task and provider association key | Rebind keys only through verified linked PR/MR mappings. Preserve options, counters, `last_fix_checkpoint_json` feedback signatures, `last_*_session_id` references to preserved sessions, and settled `fork_ci_approval_*` run/error identifiers. These are configuration or dedup history, not authority to dispatch. Unfinished local queue/turn reservations or an active provider admission block temporarily. Reauthorize new actions in the destination. |
| `github_fork_ci_approval_claims` by mapped PR and workspace run-attempt key; `task_id` only for attribution | Preserve settled suppression in the source and install it under the destination key even if a sibling task claimed it. The selection, active claim check, and collision rules are below. |
| `task_repository_action_claims` by `task_id` and stable association key | An unsettled send window blocks as busy. Do not copy or rebind the admission. |
| `plugin_instances`, `workspace_inventory_recovery_receipts`, by task/session or environment | Reject repository-bound rows rather than rewrite plugin grants or inventory recovery receipts. Existing workspace-owned relation guards still apply. |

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

### Provider dispatch admission

Fence GitHub `handleTaskPRCIAutoMerge` (including queue mutation and manual
retry), GitLab `handleTaskMRCIAutoMerge`, auto-fix enqueue and lifecycle prompt
dispatch in both providers, and GitHub `ClaimForkCIApproval`. Name the final
write/dispatch seams, including manual paths sharing those task associations.
Do not treat merge retry flags or last-attempt time as admission.

The backend process must perform each claimed external mutation itself.
Use the existing host-bound HTTP clients for GitHub merge/queue and
fork-CI approval and GitLab merge. Reuse the resolved workspace
credential, operation capabilities, rate admission and request contracts
(expected head, merge method, run attempt and result decoding).
Workspace GH CLI auth already resolves to a host-bound token client;
convert legacy `GHClient` writes through the same account-specific token
resolution before arming the claim. A credential lookup may use `gh auth token`;
no `gh api`, `glab`, delegated agent or detached subprocess may send the
claimed mutation. If that scoped credential cannot be resolved, use
the existing authorization/error path rather than switching identities
or falling back to a subprocess. For auto-fix and lifecycle prompts keep
the claim through the durable queue entry or direct turn-admission result,
not the later agent turn. Reconcile from the exact entry or turn identity.

Reuse the fork-CI claim under the placement/association check. For final
dispatch paths without a durable admission, store the send window in
`task_repository_action_claims`: primary key
`(task_id, action_kind, association_key)` with an exact `attempt_id`, backend
boot ID and held ownership target, `workspace_id`, `repository_id`, normalized provider
host/target identity, exact operation evidence (such as head or queue entry
identity), phase (`reserved` or `dispatching`), and timestamps. The
association key binds the stable PR/MR link, not the PR/MR number alone.
No tokens or prompt bodies. Add `dispatch_phase` (nullable for legacy
rows), exact `attempt_id`, boot/ownership target and verified host to
`github_fork_ci_approval_claims`; retain its workspace dedup key and
`claimed`/`approved`/`failed` state. New `claimed` rows start `reserved`.
Commit admission under the shared task lock after checking exact placement,
association and current provider policy, before allowing a send or enqueue.
Durably transition the exact reservation to `dispatching` before sending.
For fork-CI pass an exact-attempt arming callback from `approveOneForkCIRun`
to the HTTP send boundary. After the second placement/policy check and
local request preparation and rate admission, compare-and-set attempt and
owner from `reserved` to `dispatching` before the first send. A deferred
pre-send check leaves the claim `reserved`, preserving the existing release
and later eligible retry. No provider I/O runs while arming holds the lock.
Deleting a never-sent fork-CI reservation requires `claimed`, `reserved`
and the exact attempt. A pre-migration `claimed` row missing phase or
owner is possibly sent and offline-only; never delete it as a reservation.
Reserve both claim relations for transfer; an unsettled claim is busy.

On return from dispatch, record the existing accepted or failed automation
result and settle the exact claim in one short transaction under the task
lock. A lost response records failure with an unknown-delivery diagnostic,
not a claim that nothing was sent. For GitHub/GitLab merge and queue actions
use their existing attempt/error records; for fork-CI transition `claimed`
to `approved`/`failed` and retain suppression. Keep existing GitHub manual
retry and GitLab next-pass evaluation; do not make a returned error wait
for restart. Use a cancellation-independent, bounded settlement context.
If the result write fails, leave the claim visible until settlement succeeds.
Read-only polling does not claim.

Use one settlement coordinator called by live dispatch, startup recovery
and maintenance. The caller opens the transaction and takes the existing
task/writer fence. `settleProviderDispatchTx(ctx, tx, exactRef, outcome)`
then re-reads the exact claim, including expected phase, owner and
association, and applies the result and claim transition on that same
`*sqlx.Tx`. A stale claim or failed write rolls back both. Commit before
publishing any live automation update.

Extract transaction-taking result helpers in the owning GitHub and GitLab
store packages; preserve GitHub's CI options-version bump in the same
transaction as its result. The task repository owns generic claim SQL and
GitHub owns fork-CI claim SQL. Keep pool-based methods as transaction
entry points where still needed, delegating to the same SQL helpers. The
coordinator invokes only helpers that use its supplied transaction; no
nested transaction, pool write, schema initialization, or parallel
maintenance copy of the SQL.

### Recover local prompt admission from durable evidence

For auto-fix and lifecycle prompts, write a local acceptance receipt on
the exact claim in the transaction that admits the queue insert/replacement
or records authoritative direct-turn acceptance. Bind the receipt to the
attempt, task, session incarnation, queue entry or turn ID, durable
acceptance time, and the inputs for the existing result writer (including
the feedback checkpoint and whether this admission consumed a round).
Use the existing typed result fields; never persist an extra copy of the
prompt or credentials. Queue coalescing can reuse a row ID and the queue
can drain before recovery, so neither the row ID by itself nor the absence
of a current queue row proves delivery. Keep the receipt on the unsettled
claim until settlement. Do not write it in the current post-insert
callback's separate transaction. For direct prompts, a transcript user
message alone does not establish that the turn was accepted.

The shared settlement coordinator reads this evidence in its transaction,
whether called online, at startup or offline. A confirmed local acceptance
writes the existing accepted result exactly once, including the dedup
signature and correct round charge; recovery does not enqueue a prompt.
Release when the exact attempt is proven not admitted. For a queue-only
write, the atomic receipt contract makes missing receipt proof that the
queue transaction did not commit. An unconfirmed direct send is unknown,
not proof that no prompt reached the agent. Do not replay it.

### Recover unfinished provider settlements

Use the one backend incarnation from `system/info.NewBootID`, shared with
`RuntimeOwner`. Stamp the claim with the ownership target actually held by
`backendapp/ownershiplock`: the external SQLite database sidecar if present,
otherwise the home sidecar. While holding the lock, create or validate a
separate `<lock>.id` record containing a random target nonce and the locked
file's identity. Publish a new record atomically; do not put the nonce in
the owner record, which `writeOwner` truncates on every acquire. Compare
the file ID and birth time obtained from the held handle (Windows:
volume serial and `FileIdInfo`, with creation time). Do not use `st_dev`
or a mount-local identifier as evidence. Rotate the nonce if the file
identity changed. An unavailable identity is unproven, not a match.
Persist the nonce with the claim when proven; a matching path on an
independent volume or a copied sidecar is not ownership proof.
When provisioning an independent home or SQLite volume from a block
snapshot, omit copied `.id` records so the new target gets a fresh nonce.
Opening the same PostgreSQL store from two active homes is not supported.
Copying an entire volume is not a way to transfer lock ownership.
The lock spans admission, dispatch and worker drain, including shutdown.

On startup and during normal operation, retry known result writes without
sending again. Within the same incarnation, synchronize with the exact
attempt owner. After restart, holding the same target under a new boot ID
proves that the old backend cannot start another local send, including on
a recreated container using the same volume. It does not prove a provider
stopped processing a request it already received. No old PID check is needed.
Use `processidentity` only for supplementary same-host diagnostics; an empty
cache, host label, database reconnect or elapsed timeout proves nothing.
Do not treat PostgreSQL's home lock as exclusivity over the database.
An ownerless `claimed` fork-CI row has no recoverable ownership proof.
Settle it only through the offline procedure, preserving run suppression.

For a proven orphan, `reserved` means no send. For `dispatching`,
apply the shared local admission rules to queue and prompt actions.
Startup can also read provider evidence for external mutations outside
the settlement transaction and recheck the exact claim inside it. Settle
as accepted when confirmed, release only when no send or admission is
proven, otherwise record the existing failed result with unknown delivery.
Never resend during recovery.

If ownership cannot be proved (for example a PostgreSQL backend restarted
with a different home), skip subsequent dispatch for that key. Surface
the existing integration error with an opaque claim reference and point
the operator to offline recovery; the move remains retryably busy. Do not
reveal host paths, connection details, or claim IDs in transfer errors.

Use `kandev maintenance provider-dispatch` with the launcher's existing
`--home-dir` and `--json` conventions, not a Web or MCP bypass. Default to
a read-only list of unsettled claim references with bounded pagination.
Only `--settle <ref> --confirm-dispatchers-stopped` may mutate. The deployment
operator must stop and prevent restart of **all** backends and legacy
provider subprocesses that can send for the configured database. Execution
takes the configured ownership locks as well as that explicit attestation;
a local lock alone cannot verify foreign PostgreSQL homes.

Open the existing SQLite or PostgreSQL store directly, without repository
initialization, migrations, upgrade snapshots, or service startup. Use a
read-only connection for preview. Before settlement, require the stored
`kandev_meta.kandev_version` to match the command's build version and
verify that the expected claim/result schema exists. Refuse missing or
incompatible state; don't initialize it. The maintenance caller supplies
the raw connection's transaction to the shared settlement coordinator.
Use `sqlite.NewWithInitializedDB` for task-repository access when needed;
the provider result helpers need only their transaction, not `NewStore`.
For SQLite, open the configured path with `OpenSQLiteReader` and verify
version and schema **before** acquiring locks that might create a home
directory or sidecar. Execute with an existing-file writer (`mode=rw`,
no `ensureSQLiteDir`/`ensureSQLiteFile`), and recheck version and schema
on the connection used for settlement under ownership. Do not use the
`mode=rwc` opener. A missing path does not create a directory or database.

The ref binds the exact pending attempt, boot ID and phase; for a legacy
fork-CI row bind the workspace run-attempt primary key, `state='claimed'`,
`task_id`, `head_sha`, `created_at` and `updated_at`. Reject stale or missing
selections without writes. Since the operator has stopped all dispatchers,
a matching `reserved` claim is released as never sent, with no failed
result, options-version change, or fork-CI suppression. A `dispatching`
local action uses the same durable admission evidence as startup.
An external mutation with no locally recorded result, or an ownerless
legacy fork-CI claim, records unknown delivery and retains its normal
dedup semantics. Never treat missing provider evidence as proof of no send.
After commit, print the opaque ref, action kind, phase and outcome in the
CLI result (`--json` supported); omit paths, credentials and prompt data.
This is an operator receipt, not a durable audit record. Never retain an
otherwise released claim just to record the operation.
The command never calls a provider or changes task placement.

### Runtime handoff and outcome handling

Runtime admission persists its task/workspace ownership fence **before** resolving source environment values, obtaining credentials, or starting/reusing an executor. Keep that admission visible to transfer until the attempt either owns a durable `executors_running` row or has proved launch/reconstruction ended and all pre-commit resources were torn down. No gap between the claim and the runtime record. When an existing durable launch claim already proves this contract, reuse it; if workspace-only reconstruction has none, add a narrow durable task-scoped claim keyed by the exact attempt and expected workspace. Release on exact completion/cleanup or startup reconciliation of that attempt, never on a timeout or missing in-memory state alone. An old request losing the race must fail before resolving the old environment; a new request rereads destination state. Do not hold database locks across external execution.

A preflight refusal is not a settled Web response. Preserve receipt precedence and the established denial rules; revalidate before a serialized rejection. An out-of-transaction proof that became stale must be repeated by a new attempt, not silently used or promoted to an unsupported-context decision.

| Observed cause | Web outcome | Durable barrier |
| --- | --- | --- |
| No unique active identity match in the destination (missing, deleted, wrong identity, duplicate, or changed candidate set), or missing destination configuration for the required provider host | `repository_mapping_required`; re-resolve all candidates on an exact retry | No |
| Admitted launch or reconstruction, live runtime or unproven host quiescence, in-flight provider action, queued/in-flight work, pending binding mutation, active review or unfinished capture | `repository_runtime_busy` | No |
| Cleanup, recovery or relocation claim still active | `cleanup_active` | No |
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
