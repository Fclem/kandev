---
status: draft
system: tasks
requirements:
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-001
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-005
---

# Provider dispatch during cross-workspace task transfer

The [repository bindings design](cross-workspace-task-transfer-repository-bindings.md) owns inventory, provider row remapping, and transfer reservation. This design defines dispatch admission and recovery for AC-TASKS-CROSS-WORKSPACE-TRANSFER-001.8.

## Dispatch admission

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
into the HTTP mutation primitive. The primitive performs
`requireGitHubOperationCurrent` after request preparation and rate admission,
then compares and sets attempt and owner from `reserved` to `dispatching`
under the placement/policy fence. After the CAS commits, call the
redirect-bounded `http.Client.Do` without another local rejection step.
An error before the CAS keeps the claim `reserved` and permits exact
release and later retry. A lost CAS sends nothing and touches no claim;
an indeterminate commit requires exact-state reconciliation, not release
or send. Once `Do` starts, classify from the provider result or record
unknown delivery; arming alone never proves acceptance.
Deleting a never-sent fork-CI reservation requires `claimed`, `reserved`
and the exact attempt. A pre-migration `claimed` row missing phase or
owner is possibly sent and offline-only; never delete it as a reservation.
Reserve both claim relations for transfer; an unsettled claim is busy.

After an external provider mutation, write the existing accepted or failed
result with the claim transition in one short transaction under the task
lock. A lost response records unknown delivery, not proof nothing was sent.
For GitHub/GitLab merge and provider queue mutations,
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

Give `task_repository_action_claims.task_id` a task foreign key with
`ON DELETE CASCADE`, and register the claim relation for workspace deletion
through task ownership. After deletion, retained results for those claims
fail stale without invoking task-owned result helpers.

Fork-CI suppression is workspace-owned and survives deletion of the
attributed task. If the task or its exact PR association no longer exists,
settle only the claim using the workspace run-attempt key, exact attempt,
owner and phase (or the legacy fingerprint). Read task/association state
first under the existing task/writer fence when the task exists; then lock
and re-read the exact claim. A missing task is not a failure of claim-only
settlement. Preserve suppression for approved, failed and possibly sent
attempts; release only an exact never-sent reservation. Do not write task
options, provider results or events on this path. No settlement may
recreate provider rows pruned by deletion.

Extract transaction-taking result helpers in the owning GitHub and GitLab
store packages; preserve GitHub's CI options-version bump in the same
transaction as its result. The task repository owns generic claim SQL and
GitHub owns fork-CI claim SQL. Keep pool-based methods as transaction
entry points where still needed, delegating to the same SQL helpers. The
coordinator invokes only helpers that use its supplied transaction; no
nested transaction, pool write, schema initialization, or parallel
maintenance copy of the SQL.

## Local prompt admission and recovery

For **queued auto-fix**, the existing provider attempt/result is the
acceptance record. In the lifecycle coalesce/insert transaction, record the
GitHub `queued` attempt with its exact queue entry, session and signature,
or GitLab's `RecordTaskMRFixAttempt` result, and settle the exact dispatch
claim. Use transaction-taking helpers under the existing task-before-session
lock order. Replace `OnQueued`'s post-insert transaction and compensating
snapshot restore for this path. Commit all three changes before queue drain
or any acceptance event. Give the queue transaction the actual insert vs
replace outcome and a separate typed `roundChargedAtDirectAdmission` flag.
Remove `ci_automation_dispatch.go`'s capacity fallback wrapper that forces
`replaced=true`. Charge iff this writes a new entry and the direct attempt
has not already charged. On rollback there is no queue admission or provider
result; recovery releases an orphaned queue-only claim without creating one.

For **GitHub direct auto-fix**, at `OnDirectAdmission` atomically arm the
exact claim and write the existing `running` attempt with its turn ID,
session, signature and one round charge, before `promptTask`. Bind an
accepted turn through the existing `OnAccepted` path. If direct admission
refuses on capacity, write the fallback `queued` attempt and settle the
same claim in the queue transaction, without another round charge.
Live settlement, restart and offline maintenance do not rewrite an
already booked attempt or charge again. An unknown direct send closes only
the send-window claim; leave the booked attempt to the existing turn
reconciler and result protocol. Keep retryable re-arm for an
undispositioned turn. It is a new admission with fresh ownership, not
replay of the orphaned send.

**GitLab direct auto-fix** does not book a round before acceptance. At
`OnDirectAdmission`, arm the exact claim with session incarnation and
pre-created turn ID, and write a provisional signature marker on
`gitlab_task_mr_state` in the same transaction. Store the attempt ID,
signature, session ID and arm time separately from the last confirmed fix
and checkpoint. Check the marker for the same feedback signature before
empty-delta handling or any new admission, and re-read it under the writer
fence. It uses the existing recent-attempt delay for auto-merge and does
not bypass current readiness checks.

The agentctl ACK is process-local. In `promptTask`'s `onAccepted` callback,
use a bounded, cancellation-independent context and the exact claim CAS
(attempt, owner, phase, session incarnation, pre-created turn and observed
turn ID). In one transaction record `RecordTaskMRFixAttempt` with one
round charge, consume that attempt's provisional marker if present, and
settle the claim. The claim, not the marker, is the acceptance CAS guard.
A transcript message or pre-created turn is not proof of acceptance.
The same feedback stays suppressed after unknown delivery without charging
a round. New feedback remains eligible under the round cap; a new committed
admission supersedes the older marker. Elapsed time and missing turn state
do not prove no send. External GitLab merge retries keep their existing policy.

### Settle direct auto-fix on the live return path

For both providers, `dispatchCIAutomationPromptToIdleSession` must settle
the exact claim when `promptTask` returns, under `settleProviderDispatchTx`
with a bounded, cancellation-independent context. Never use any non-nil
`promptErr` as a no-send signal; remove the unconditional `OnRejected`
call before capacity fallback.

Add process-local delivery evidence to `promptTaskOptions`, alongside ACK
tracking. Carry it through normal executor dispatch, missing-execution
fresh-launch fallback and model-switch relaunch. Mark possible delivery
immediately before a path hands this prompt to the executor or a launch
that carries it; promptless startup and admission checks do not mark it.
`lifecycle.ErrPromptNotDispatched` proves that a specific call did not
reach transport; it cannot erase evidence from an earlier possible send.
In `manager_interaction.go`, mark refusals before `SessionManager.Send*`
in both `PromptAgentWithDispatchCallback*` and
`PromptAgentWithAdmissionCallback*`, and in `SteerAgentWithDispatchCallback`.
The dispatch-callback family used by Legacy direct auto-fix has the
retired-idle guard. The admission-callback family reached from V1
`dispatchPreparedPrompt` checks missing execution, selection compatibility,
activity admission and context-reset admission; do not add Legacy's
retired-idle or restore-required checks to V1 as part of this change.
A retired V1 runtime that reaches `triggerPrompt` without typed no-send
proof is unknown delivery, not a local refusal.

Preserve underlying error identities. In `executor_interaction.go`, mark
its own pre-dispatch refusals and preserve the no-send marker when
translating `lifecycle.ErrExecutionNotFound` to `executor.ErrExecutionNotFound`
so fallback still matches via `errors.Is`.

Mark local passthrough refusals in both the executor and
`manager_passthrough.go` before `interactiveRunner.WriteStdin`. Propagate
the Manager's no-send marker only if the first chunk was refused without a
write. A failed write that may have delivered bytes, or any refusal after
a chunk succeeded, leaves the whole prompt possibly sent.
At return, no-send means a failed call with no observed ACK, no
`acceptedPromptDispatchError`, and all attempted delivery paths proven
unsent (or no delivery path entered). Do not maintain a list of early
error strings. A nil error or an ACK whose identity check failed cannot
prove no send.

| What the exact attempt proves | Return-path action |
| --- | --- |
| `onAccepted` already committed settlement | No-op; do not write another result or charge again. A late callback or return cannot change a successor's claim. |
| `IsMessageTurnCapacityRefusal` with no-send proof | Keep the claim and marker through the fallback queue transaction. Success settles there. A confirmed rollback or refusal settles as not sent; use the existing GitHub fallback-failure turn handling and clear only this attempt's GitLab marker. Resolve a lost queue commit response from the exact claim/result; do not enqueue again. |
| Other failed return with no-send proof | Settle as not sent, clearing only this GitLab marker and making GitHub's exact booked turn retryable without waiting for restart. This includes ordinary pre-delivery profile, ceiling, ownership and foreground admission failures. `OnRejected` cannot infer no send from an error alone. |
| No committed acceptance or proof of no send | Settle unknown delivery, including `acceptedPromptDispatchError` without a recorded ACK and a successful return whose identity guard skipped `onAccepted`. Preserve GitHub's booked attempt for its reconciler; retain GitLab's marker and charge no round. |

If the identity-validated ACK was observed but the result write failed,
retry the same exact settlement with that ACK in the live return path.
If the database remains unavailable, hand the exact outcome to the
orchestrator settlement worker below. A crash can lose an uncommitted ACK;
startup then relies on durable evidence and otherwise uses unknown delivery.
Remove the post-dispatch `RecordTaskMRFixAttempt` from
`handleTaskMRCIAutoFix`. Only the queue transaction or confirmed ACK
settlement records a GitLab accepted fix and charges its round.

GitLab's `resetMRAutoFixState` keeps its existing checkpoint and round reset.
Under the task writer fence, re-enabling clears a settled unknown-delivery
marker as explicit user re-arm; it preserves a marker bound to an
unsettled claim. An ACK after that reset can still settle the exact claim
and charges one round against the reset count. Reset neither cancels nor
acknowledges the in-flight prompt.

**PR/MR lifecycle prompts** already use `queueAndDrainLifecyclePrompt`,
even for idle sessions; there is no separate direct-send admission.
Move `RecordTaskPRLifecyclePrompt` or `RecordTaskMRLifecyclePrompt`
into the queue insert/replacement transaction with exact claim settlement,
before status publication or immediate drain. Use the existing lifecycle
checkpoint as the acceptance record; a crash before commit leaves neither
entry nor checkpoint, and a crash after commit must not requeue the event.
No new direct-turn acceptance table or extra copy of a prompt is needed.

Run provider claim settlement before `reconcileCIAutoFixAttemptsOnStartup`
and before provider polling or queue drain. Restrict destructive orphan
queue cleanup to pre-cutover GitHub auto-fix entries written without
atomic attempt recording; distinguish the new entries by a durable
version marker. Leave the existing binding, outcome, and running-turn
reconciliation intact. A recovery that cannot settle an exact claim
does not authorize a fresh dispatch for its key.

## Recover unfinished provider settlements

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

The orchestrator owns live settlement retries. Retain the result and
settlement inputs by exact claim ref, without retaining prompt bodies or
credentials. For active tasks, try due settlement in
`handleTaskPRCIAutomationWithRefresh` and
`handleTaskMRLifecycleAutomationWithObservation` after verifying the task
is present and not archived, before loading or gating on options.
Archived and deleted tasks rely on the timer under
`Service.startBackgroundRecovery`, which also covers missing provider events.
Bound each attempt by a timeout and retry with capped exponential backoff
until commit, stale CAS or shutdown. Cancel and join the worker at shutdown.
Serialize competing retries of the same ref.
Drop the retained result only on commit or stale CAS. Retry only
`settleProviderDispatchTx`, never a dispatch path or provider send.

Startup reconciles durable claims before pollers and queue drain; it
cannot recover a lost process-local result. Within the same incarnation,
synchronize with the exact attempt owner. After restart, holding the same
target under a new boot ID proves that the old backend cannot start
another local send, including on a recreated container using the same volume.
It does not prove a provider stopped processing a request it already received.
No old PID check is needed.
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
proven, otherwise record unknown delivery under the action's rules above.
Never resend during recovery itself; ordinary retries use fresh admission.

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

