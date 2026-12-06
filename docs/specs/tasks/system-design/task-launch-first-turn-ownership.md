---
status: draft
system: tasks
requirements:
  - REQ-TASKS-TASK-LAUNCH-FAILURE-RECOVERY-001
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-001
---

# First-turn ownership across queue changes

The [initial brief design](task-launch-initial-brief.md) defines selection,
delivery, and settlement. These rules cover operations that would replace
or move the queue holding a first-turn owner.

## Snapshot replacement

Whole-session replacement is also an ownership writer.
`RestoreSession[ForIdentity]` and `ReplaceSession[ForIdentity]`,
including memory, MCP dispatch rollback and `restoreCoalescedAdmission`,
must not restore an outdated first-turn view. Capture the incarnation,
first-turn state (including proven absence) and queue entries in one
consistent snapshot. Under the replace transaction's locks, compare
the live exclusive reservation, passive or WIP predecessor,
claim/attempt state, and durable acceptance or no-send evidence. A
mismatch or unreadable proof returns the retryable queue conflict
before replacing entries, claims, leases or pending moves. Even on a
match, never delete/reinsert an unresolved protected row, restore a
retired or attempted predecessor, or resurrect its followers. Refuse
a whole-session replacement that would touch any such row; do not
salvage part of a stale snapshot.

## Workflow cutover

Guard `TransferSession`, `TransferSessionIdentities`,
`TransferSessionWithPreparation` and the durable preparation variants,
including `TransferSessionWithDurableAttachmentPreparation` and their
memory equivalents. Under the ordered source/destination fences,
reject incidental moves of an unresolved first-turn predecessor or
its bound followers, and refuse a protected destination. A workflow
promotion or step entry may rebind its own **WIP passthrough** only:
prove its durable promotion/entry identity, task and step, source
incarnation and exact passthrough entry, and an eligible destination
with no preceding work or accepted turn. A generic transfer or rollback
cannot supply this authority. Under the ordered source/destination
fences and before the first attempt, move the passthrough and its bound
followers together; rewrite the owner incarnation, follower bindings
and any matching retry diagnostic in the same transaction. Do not copy
historical acceptance to the destination.
If an otherwise reusable candidate already has queue work or first-turn
history, do not displace it; prepare a fresh eligible destination for
the requested profile under the same promotion.

Preflight in `prepareWorkflowStepSession` and enforce at the shared
reuse and create switch helpers. Cover profile change, explicit
`SessionTarget` (reused or new), and exact-model replacement before any
scheduling write, replacement preparation/promotion or source end
policy. Reserve the exact switch under session admission so an
independent first-turn claimant cannot appear between preflight and
cutover. A staged destination is not yet a launch owner.
Hold logical switch reservations across attachment staging, not
session admission mutexes. Use the existing compensation preparation
with neither admission held; cutover acquires both admissions once
in session-ID order, then task ceiling admission, then the writer
transaction. The cutover callback uses admitted transaction helpers,
not public transfer wrappers that re-acquire the two gates. Do not
rely on nested single-session tokens to cover both admissions.

For the protected WIP cutover, use one repository transaction for the
queue transfer, ownership/follower rewrite, destination nonterminal
and incarnation checks, primary swap and committed workflow route.
Reuse transaction-scoped queue transfer and route-promotion writes
on the shared database, not two service calls that commit separately.
Stage attachments beforehand under the existing durable compensation
lease; revalidate that lease and both session identities in the
cutover transaction. Mark the lease's queue move committed there.
Do not use the legacy split fallback for protected ownership.

Keep the source CREATED, primary and unparked until cutover commits.
Precommit refusal preserves the source and compensates staged
attachments. On an unknown commit outcome, read back the exact
promotion/entry route and owner before compensating or choosing a
fresh destination. Committed-route replay resumes its exact destination,
including its own rebound queue; it is not an unrelated occupied
candidate. Persist the exact source end-policy obligation in
`workflow_source_end_obligations` in the same cutover transaction.
Key it by route operation, actual source session ID and source
incarnation; record task, Park/Complete policy, and the source activity
identity (`queue_incarnation_id`, `agent_execution_id` or none, and
`agent_start_attempt_id` or none). Classify current session state
separately; it is not an identity or an equality fence. Do not store
the obligation in the current-route slot or derive the source from it.
Terminalized recommits can share an operation and produce a second
obligation for a different source. Later routes cannot overwrite either.

Propagate two distinct protected switch outcomes through the shared
helpers and `prepareWorkflowStepSession`:

- **Precommit refusal:** no source or task-state projection write.
  `maybySwitchSessionForProfile` must not call `setSessionWaitingForInput`.
  Propagate the refusal through `processOnEnter` and `finalizeStepEnter`
  so the caller retains or restores the exact entry/promotion token.
  Defer the protected switch's SCHEDULING projection until cutover.
- **Committed, source end policy pending:** return the destination as
  success and continue `on_enter` there. A Park/Complete failure leaves
  the durable obligation pending, not a switch error. Never move the
  first turn back or replay completed hooks.

Feed pending obligations into startup lifecycle recovery. Reset the
stopped guard at `Service.Start`, but start the protected workflow
recovery worker only in the current generation's `startup.AfterReadyError`
callback, after the scheduler starts and before `startLifecycleSweepAsync`.
An old or stopped generation cannot register it. The startup sweep and
committed-route replay hand off to this worker. Wake after cutover and
retry with capped backoff.

Immediately before the first launch or stop side effect, check the
generation gate and count the admitted operation under the worker's
mutex. Use the generation context for all work, including exact
stops; do not detach callbacks or strip cancellation. `Service.Stop`
closes the gate, cancels and joins alongside
`stopDynamicSuccessorWorkers`, before stopping the scheduler/watcher.
If the bounded join expires, no new work is admitted but an already
admitted call may return late. Keep its exact durable route/launch
claim; the next generation must reconcile that claim and may not
relaunch while the old attempt can send or its outcome is uncertain.

Before each attempt take source lifecycle admission and revalidate
incarnation, execution/start-attempt identity and non-primary ownership.
Before any policy phase commits, retire on a replacement identity or
later owner without touching the session. With the same identity, a
live state change (including boot-ready) still allows the policy; a
terminal state retires either policy without a stop. A verified
idle-reaper release of the recorded execution, with no successor,
satisfies only the runtime-stop half even if its running row is gone.
Park must still commit its marker and WAITING_FOR_INPUT projection;
Complete still commits its terminal state.
Read failures leave the obligation pending. Acquire a fresh teardown
claim for the exact recorded execution on each attempt. CAS completion
against the obligation and source, not the current route.

Before any policy phase commits, taking primary ownership, a user
prompt/start/resume, or a new execution supersedes the obligation,
including on a non-primary session. All such admission paths serialize with the
worker. Validate the incoming operation first, then retire the
obligation atomically with the primary/admission write and before
launch or prompt side effects. If the worker already owns the fence,
wait or return a retryable conflict and reload; never stop a successor.
Exclude pending sources from workflow reuse, preview selection and
explicit targets, and from ordinary automatic primary candidates.
If primary-removal fallback would otherwise leave no eligible primary,
it may explicitly take over an otherwise eligible pending source
using the same atomic retire-and-promote operation.

Once a stop-pending phase commits, a takeover may not erase it even
when no worker is active. Return the retryable conflict until the
worker proves that exact execution stopped or gone. Then re-admit the
new operation; it must never reuse the old execution.

Use the [primary session ownership contract](primary-session-ownership.md)
for stop and removal fallbacks. Stop fallback retains the terminal
primary's exact identity while a Park source settles. Removal
fallback may temporarily leave no primary. Both decisions are durable
under the task lock and retirement rechecks the primary before promoting.

Complete must report an outcome. Under the source's
`withSessionPromptAdmission`, commit the terminal session-state CAS
before any stop, recording the exact execution as stop-pending
in the obligation transaction. If the CAS/read/admission fails,
leave the obligation pending and do not call `StopAgent`. A source
already terminal without this operation's stop-pending record needs
no new stop; normal terminal cleanup owns it.

Park uses one repository transaction under the cancel guard: commit
`workflow_parking`, the exact stamped execution stop intent, the
WAITING_FOR_INPUT CAS and the obligation's stop-pending phase together.
If the exact execution is already gone, write the marker and state
and retire without creating a stop intent. No pre-phase failure
may leave a tombstone that suppresses that execution's later events.
A pre-phase obligation has no stamped intent or parking marker;
its takeover retires only the obligation, not session metadata.
Do not enter the detached `parkSessionForProfileSwitch` branch.
For either policy, release guards needed by synchronous terminal
callbacks before stopping the exact execution synchronously in the
worker's generation context. The durable phase keeps takeovers out
while the guard is released. Retire from the exact stop result or
verified absence, not from an in-memory claim. Retry without rewriting
the state or replaying workflow transitions. A committed stop phase
uses the recorded post-step fence; unrelated state drift cannot
authorize a stop of another execution or erase a still-live exact stop.

After the Park or Complete state transaction commits, or exact
read-back confirms an ambiguous commit, run the common accepted-transition
effects before releasing the guard for the stop. Extract one helper
shared with `transitionTaskSessionState` and `updateTaskSessionStateWithHook`:

- Publish state with the authoritative `updated_at` and republish task activity.
- Run `onSessionStateChangedForParkedProjection` on entry to and exit
  from WAITING_FOR_INPUT; release ceiling capacity with its sweep signal.
- For a terminal transition, expire clarification waiters, settle open
  background work and call `maybePromotePrimary`. Protected Complete
  revalidates the source as non-primary, so promotion is a no-op there.

After the exact execution stops or is proved gone, settle background
work for that execution before retiring the Complete obligation.
A stop retry is not another accepted transition and does not replay
its effects.
If recovery finds a committed transition before its durable settle
effects finished, reconcile those effects idempotently before stopping
the execution. Refresh projections from the committed state rather
than replaying a workflow transition.

The WIP entry cannot dispatch until its promotion resolves the target
session, even if the task's WIP flag is already admitted. Use the same
durable workflow entry/promotion operation for continuation: retain or
restore its exact lifecycle token on a precommit refusal and resume
its pending switch through lifecycle reconciliation. Do not repeat
completed step hooks or resend the description. On successful rebind,
resolve the entry against the destination only.

### Terminalized destination

The same protected cutover covers `replaceTerminalizedAutoStartSession`
and both implicit-profile async replacement arms (terminalized before
or during dispatch). Require the non-cancelled terminal source to
still be the same step operation's committed primary destination
(`workflowReplacementRoute`), with the exact WIP owner bound to its
incarnation. This case does not require the terminal source to be
CREATED. Keep the prior route and first turn intact until the atomic
cutover recommits the route to the replacement.

The protected `workflowReplacementRoute` read distinguishes a store
error from verified absence or mismatch. Never let a nil route select
the legacy split path. On a read error retain the exact predecessor
and its promotion token. The protected workflow recovery worker
scans terminal protected WIP owners as well as end-policy obligations,
so both same-boot and startup recovery retry the route read. Before
replacement, repeat the route/primary check in the cutover transaction.
On verified absence or mismatch the operation is superseded: settle
the exact predecessor from acceptance/no-send/uncertain evidence
without moving it or selecting a replacement. A proved unsent head
retires and blocks its bound followers, without reselection on that
terminal incarnation. Unreadable settlement evidence goes to exact
settlement retry, not to the send path.

Taking a protected WIP prompt in `takeAndMergeHandoffMessage` claims
that entry alone. `requeueAutoStartStepMessage` may return the exact
claim, at its original FIFO position and with its owner binding, only
with proved no-send. Replacement requires an untouched head or a
committed exact return, and no surviving claim, attempt or acceptance.
Use matching acceptance if present; settle a possibly-sent prompt as
terminal uncertain. Do not reconstruct its description for the replacement.
On explicit cancellation, settle the predecessor and followers on
the cancelled incarnation using exact no-send or uncertain settlement,
with no replacement, resend or reselection on that incarnation.
Unreadable evidence keeps the owner for the exact settlement retrier.

## MCP review rollback

Validate queue transfer and snapshot ownership before restoring any
session or task snapshot or primary flag. Under
`withSessionPromptAdmission`, reserve the exact selected incarnation,
original primary and every session whose queue/snapshot is changed, in
stable session-ID order. Validate the entire set before the first
write. The original `PeerMessageStartAdmission` is not that fence:
if still held, release it after handoff or on refusal, never wait on
another launch while holding it. If already released, acquire the
rollback reservations and revalidate against all captured identities.

Carry the reservation token through the reachable session, task and
queue snapshot writes; transactional rechecks must validate it.
Preserve the pre-existing refusal for a selected session absent from
the original capture. A fresh replacement is not a rollback-owned
session; do not extend capture or enable the unreachable queue-owner
move and selected-session deletion branches. Keep the reservations,
not the prompt mutexes, throughout the writes so required hooks do
not invert lifecycle lock order. New first-turn claimants wait or
return the retryable conflict. Release all reservations on every exit.
A protected owner, pending source obligation, or unrelated primary
drift from the expected rollback state is a no-write retryable conflict.
Check these on every affected session before restoring any snapshot,
including the `SetSessionPrimary` rollback write. MCP rollback is not
a user takeover and cannot retire-and-promote. The selected session
retains its primary and dispatch/settlement authority.

Do not call the unconditional `SetSessionPrimary` from snapshot
rollback. The first snapshot write transaction takes `lockPrimaryTaskTx`
and compares the current primary identity with the expected rollback
primary, including incarnation. Check the source obligations and
snapshot CAS predicates there, then restore the session snapshots and
primary in that same transaction. On mismatch roll it all back and
skip the rest of rollback. A primary change after this commit is a
successor write, never overwritten by a later rollback stage.
