---
status: draft
system: tasks
requirements:
  - REQ-TASKS-PRIMARY-SESSION-OWNERSHIP-001
---

# Primary Session Ownership System Design

## Purpose and boundaries

The task repository stores `task_sessions.is_primary`, and the orchestrator
replaces a primary session that stops or is deleted. This design keeps the
flag single-valued and makes both automatic promotions use the same choice.
[Workflow session lifecycle](workflow-profile-session-lifecycle.md) owns
recipient selection for workflow entries and parking. The message queue keeps
its session-bound targets.

## Requirement mapping

| Requirement | Design section |
| --- | --- |
| `REQ-TASKS-PRIMARY-SESSION-OWNERSHIP-001` | [Data and contracts](#data-and-contracts), [Control flow](#control-flow) |

## Components and responsibilities

- `SetSessionPrimary`, `SetSessionPrimaryIfNonterminal`, and the workflow route
  variant in `task/repository/sqlite/session.go` demote every session of the
  task and promote one inside one transaction. They are the only writers that
  can set `is_primary` after creation; the full-row session update only
  releases it.
- `updateTaskSessionWithSnapshotGuard` backs `UpdateTaskSession` and its state
  and revision guarded variants. It writes the session's other columns.
- `bestPrimarySessionCandidate` in `orchestrator/primary_session_candidate.go`
  chooses the session for an automatic promotion.
- `maybePromotePrimary` runs on a terminal transition. The session deletion
  writer handles removal fallback in the same transaction as deletion.

## Data and contracts

No unique index backs `is_primary`, so the promotion transaction is the only
guard. The full-row `UPDATE` also wrote `is_primary` from the caller's copy. A
copy read while a session was primary therefore made it primary again after a
later promotion, without an error, and `GetPrimarySessionByTaskID` could return
either row.

The full-row `UPDATE` never promotes `is_primary`: it keeps the stored flag,
and only a snapshot-guarded write whose session copy says non-primary releases
the owned flag. Promotion and removal still go through `SetSessionPrimary`.
Creation keeps its own `INSERT` (`001.1`). Test fixtures that set the flag
through the full-row write use `SetSessionPrimary`.

`bestPrimarySessionCandidate(ctx, taskID, sessions, excludeSessionID, activeOnly, excludeAwaitingRecovery)`
skips the excluded and terminal sessions and, with `activeOnly`, sessions that
are not active. `rankPrimarySessionCandidate` ranks recovery availability
before the existing workflow preference. A stop excludes its awaiting-recovery
rank; a removal can still use it as the final fallback. It ranks the rest:

1. A session whose `agent_profile_id` equals the effective profile of the
   task's current step: the step's own profile, a task override, or the
   workflow default. A task without a step, an unreadable step, or no
   resolvable profile treats every session as matching.
2. Any other session.
3. A session with a valid `workflow_parking` marker.
4. A session with an open current-incarnation/generation recovery block or an
   `action_required` dynamic route, last and only for removal promotion.

`sessionAwaitsRecoveryAction` uses the existing `GetOpenSessionRecoveryBlock`.
A read error counts as awaiting recovery; a missing optional store keeps the
existing no-block behavior. No recovery block is resolved by selection.

Inside a rank it keeps the existing order: `RUNNING`, then other active states,
then idle (`001.2`). It returns an empty ID only when no session is eligible,
so a task with only unmatched sessions still gets a primary (`001.3`).

## Control flow

`maybePromotePrimary` retains active-only selection and excludes sessions
awaiting recovery. Under `lockPrimaryTaskTx`, lock the stopped session
row (`FOR UPDATE` on PostgreSQL) and verify from that locked read that
the identity still holds primary and is terminal. Prefer
an ordinary eligible active candidate. When blocked only by an
otherwise eligible Park source before policy commit or while its exact
stop is pending, record stop fallback on the top-ranked Park obligation.
Bind it to the stopped primary's ID, incarnation, terminal state,
authoritative `completed_at` and start-attempt identity; unrelated
metadata writes do not redefine a terminal event. Complete sources
never qualify for stop fallback.

Every admitted revival of the stopped primary retires stop fallback
before launch or delivery. This includes start/resume, both
`ClaimPromptableTaskSessionIfActive` variants, and ordinary queued
`claimSessionRunningForPrompt` via `setQueuedSessionRunningForIdentity`.
Acquire the task managed-deletion barrier before the session row;
retire fallback in the same transaction as the successful revival.

A terminal rollback of an unaccepted revival re-enters stop ranking.
`restoreLifecycleClaimForIdentity` and `restoreLifecycleClaim` apply
the same guarded decision after a successful terminal restore. In the
restore transaction, under task-then-session locks, rank for the
restored terminal identity (fresh `completed_at` and start-attempt
identity): promote an ordinary active candidate, bind fallback to the
best eligible Park obligation, or leave primary unchanged. Do not copy
back the old fallback. A stale rollback or successor primary cannot
promote. Revalidate profile inputs before either write.

Only a turn-start requeue of an admitted prompt claim that revived a
terminal primary can create a stop recheck. The queued revival writer
in `sqlite/session.go` reads the pre-update session under the task
barrier and session row lock (`FOR UPDATE` on PostgreSQL, the writer
transaction on SQLite). Keep the caller's validated expected state and
task, session and queue incarnation as CAS predicates. A mismatch
returns `ErrSessionIdentityMismatch`: no RUNNING write, authority,
fallback retirement or rekey. Do not retry the CAS with the state from
the locked row; the caller's promptability and nonterminal checks apply
to the expected state.

Give this pre-admission refusal a typed disposition that preserves
`ErrSessionIdentityMismatch` and distinguishes a state mismatch on the
same incarnation from a gone or replaced incarnation. In
`finishQueuedMessageExecution`, settle the exact known-unsent queue
claim rather than taking the generic drop or uncertain-delivery path.
For every state mismatch on the same incarnation, including CANCELLED,
FAILED and COMPLETED, requeue at its head, preserve
`user_message_recorded`, and resolve any inherited stop recheck through
the normal worker-exit rule. If the observed state is promptable for
this entry, request one ordinary guarded drain after the requeue commits
and the reservation and source guard are released. CANCELLED and FAILED
entries wait for the resume's ready signal, as they do when the earlier
promptability check detects the state change.
Deduplicate with any pending ready signal; the drain revalidates the
state, incarnation and admission policy. Never restore work into a
replacement incarnation. For a proved gone or replaced owner retire
only the old claim; unreadable ownership is not proof of replacement.

On commit, return primary status, `completed_at` and start-attempt
identity from the matched row. Use that same terminal event for
fallback retirement and recheck rekey in the transaction, even if the
state stayed COMPLETED while the event changed before the lock.
`claimSessionRunningForPrompt` uses the validated state for rollback
and the locked event for terminal authority, never the earlier
`GetTaskSession` event. Pair it with the exact reservation's dispatch
token and turn ID on `promptClaimRollback` after turn creation.
Use the validated `previousState` returned by
`claimSessionRunningForPrompt` in `claimPromptDispatchWithResumeAttempt`'s
rollback as the current code does. Carry the matched terminal event and
exact claim identity through that return as well, so callback-time and
later rollback use the same authority, not the outer session snapshot.
`acknowledgePromptClaim` passes the authority through the once-only
after-claim callback to `applyQueuedTurnStartAfterClaim`,
`newQueuedTurnStartTransitionRequeue` and `requeueQueuedTurnStartEntry`.
The callback wrapper for `workflowEntry` forwards the authority, and
the variadic claim argument decoder recognizes the new callback type.
Lifecycle prompts do not use this requeue and carry no such authority.
Use that same authority on the `processed=false` path; a queue
reservation or a terminal state read is not proof of a prompt claim.
Carry them through `RequeueAtHeadForSession` into
`RequeuePreservingFIFOForSession`. In that writer transaction insert
the turn-start requeue recheck as `awaiting_restore`, keyed by source
incarnation and the committed insert or coalesce-target entry ID.
Generic requeue callers do not create rechecks. Publish the row and
recheck together. Queue writers can record removal or successor
handoff while restore is pending; no successor may admit that entry
before the original restore settles, even if it moved sessions.

`runModelSwitchAfterDispatchAdmission`, called by
`attemptModelSwitchForPromptWithAdmission` before any prompt claim,
passes no claim authority to the shared callback. It cannot create an
`awaiting_restore` record: there is no turn claim or rollback to settle
it. The requeue retains ordinary queue ownership. A successful switch
uses the existing recipient redrain after reservation release; a
retained failure waits for an independent signal.

Whichever restore path wins the original dispatch/turn claim CAS
settles the record in the same writer transaction under task-then-session
locks. A quiet `restoreLifecycleClaimForRedispatch` advances it to
`pending` with the restored terminal identity. The non-quiet
`restoreLifecycleClaimForIdentity` and `restoreLifecycleClaim` consume it
with their terminal restore and in-transaction ranking. Neither loses
queue dispositions recorded before restore or creates a second rank.
This covers failed or unapplied transitions, `processed=false` requeue
and cross-session switches, not only same-session redrain.

Every `rollbackPromptClaim` exit resolves the exact marker, including
a skipped restore and a lost state CAS. Under the ordered writer
fences recheck the original dispatch/turn and incarnation. If verified
superseded (including the source parked or completed by the switch,
or an unapplied transition's completion-owned handoff), void only its
`awaiting_restore` record without ranking or restoring source state.
The superseding transition owns its own state and primary effects.
Settlement can return a wake intent for the entry's recorded
recipient, not an inline drain. A removed entry needs no wake.

On guard relock failure, unreadable ownership or ambiguous commit,
leave the marker and arm exact recovery by original dispatch token.
Use one idempotent release path for the restart, generic-error and
deferred exits of the queued worker: after the source guard is released
and `clearQueuedDispatchInFlightIfCurrent` no longer leaves that token
live, signal the armed key. Do not clear a successor reservation. A
recovery pass that observes the original owner still live under the
source cancel-in-flight guard leaves the key armed, without restore,
ranking, void or wake. Release and arming must not lose a signal if
they race. A service generation change alone is not proof of exit if
an old worker can outlive its join.

After the original exit, recovery distinguishes committed restore,
verified supersession and still-owned proved unsent restore to retry.
Unknown proof never authorizes ranking or retirement. Apply the same
wake decision to the live settlement and recovery. The queued worker
passes the wake intent to `finishQueuedTurnStartRestart` after releasing
the guard and reservation; recovery wakes after commit with no session
guard held. Deduplicate against the existing redrain.

With empty `redrainSessionID`, wake only a verified recipient change,
recorded handoff or superseding transition that took ownership of the
entry's dispatch (including completion-owned handoff on the source).
A failed evaluation or application with the entry retained and no
such handoff settles the marker but does not redrain, including the
`processed=false` path. Preserve the existing wait for an independent
ready or user signal; a settled stop recheck is not itself a dispatch
trigger. If recovery cannot prove a handoff, it does not invent a wake.

Whichever dispatcher claims that entry owns the recheck with its
exact dispatch token. Publish that ownership under the queue writer
fence, before starting the worker. `queueDrainDispatched` only reports
that a worker was spawned; a skipped drain also does not prove that
no other owner exists.

Both queued executor paths resolve the exact recheck on every worker
exit, including refusal or supersession before admission and requeue.
Once no claim can admit or accept, release its ownership and run the
guarded stop ranking. Removal, cancel, transfer and Send Now must
resolve or hand off the same key in their queue mutation transaction;
do not carry the source's stop ranking to another session. Wake ranking
after releasing the queue locks; verify exact ownership again under
the ordered task/queue/session fences. A restored recheck whose entry
is present or absent, with no live claim or recorded handoff, is
rankable under these fences. Entry absence alone is never stale.

Resolve the effective step profile before the initial stop ranking or
the settlement/retirement re-rank. Under the task lock recheck the
workflow entry and profile inputs; release and retry when they changed.
Read current recovery eligibility using `automaticPrimaryRecoveryActionPredicate`.
For settlement, retirement or ineligibility, take the same task-then-session
row locks used by stop promotion and recheck the complete stopped identity.
Drop fallback if it changed or is no longer terminal. Otherwise re-rank:
promote the best eligible ordinary active session (including the
settled, eligible Park source), else rebind to the next eligible
pending Park obligation, else drop the record. Healthy active
sessions outrank parked ones. Never demote a resumed or newer primary.

Resolve task authorization and the step's effective profile before
entering the removal transaction. Acquire lifecycle admissions for
pending candidates in session-ID order before cancel/SQL fences. In the
orchestrator-only removal-with-fallback entry in `session.go`, under the
existing task lock, re-read `is_primary` with the deleted row's exact
incarnation rather than trusting the service's snapshot. If it is primary, load remaining
sessions, obligations and current recovery eligibility in the same
transaction. Factor the ranking out of `rankPrimarySessionCandidate`
into `task/models` so both the service and repository use the same
pure function on the supplied profile, parking, recovery eligibility
(`automaticPrimaryRecoveryActionPredicate` in SQL) and session state.
The existing removal recovery fallback remains last among ordinary
eligible sessions. If the set of pending candidates or workflow entry
changed since admission, release and retry before deleting.

Before commit, promote an ordinary candidate, otherwise retire-and-promote
an eligible pre-phase source, otherwise record removal fallback on the
top stop-pending obligation. The last case temporarily leaves no primary.
The exact-stop retirement transaction uses the same ranking under the
same lock, conditioned on still having no primary. If the next choice
is stop-pending, rebind the fallback record there atomically. Do not
re-run the deletion service after commit. Publish the actual committed
primary change independently of postcommit queue cleanup.
Generic deletion without ranking/admission inputs remains available
for non-primary rows; it fails closed if the locked row is primary.
It cannot silently take the removal-with-fallback path.

Any terminal resume rollback (FAILED, COMPLETED or CANCELLED) suppresses
promotion while its exact unaccepted attempt is live. If admission
retired fallback, retain that fact as a `retired` recheck. Every
suppressed rollback writes or advances a `pending` recheck with the
restored terminal identity in the terminal writer transaction, even if
admission did not find a fallback.
At deferred finish, remove the attempt from the live registry before
running the same guarded stop ranking.
Keep that recheck discoverable by protected workflow recovery after a
failed write or restart; do not act while the exact attempt can still
accept. Registry replacement, cancellation, or queue supersession
alone never clears a recheck. An admitted revival of the same
incarnation rekeys any unresolved recheck to the exact admitted
attempt as `retired`, in the same transaction. Its terminal rollback
must advance it to `pending` with the new terminal identity. Matching
provider acceptance consumes the admission's recheck. Without
admission, a successor's failure leaves the prior pending recheck
available for ranking once delivery is proved closed. A verified
change of primary/terminal identity invalidates obsolete ranking;
unreadable ownership never counts as supersession.
Provider acceptance elsewhere still ends ordinary suppression even if
the attempt remains registered. Explicit primary selection keeps its authorization and
obeys the [protected source fence](task-launch-first-turn-ownership.md).
No queue is moved and no unknown prompt outcome is retried (`001.4`).

## Failure and recovery

A failed task or step read during selection treats every session as matching,
so a promotion still happens. A failed promotion write logs a warning and
leaves the previous state, as before.

## Persistence

Deferred fallback persists with the source end-policy obligation
(`001.5`), including the exact stopped primary identity for stop fallback.
Create `primary_stop_rechecks` on SQLite and PostgreSQL. Key by
`(session_id, queue_incarnation_id, attempt_kind, attempt_id)`, where
kind distinguishes resume from queued redispatch. For queued
redispatch the key's `attempt_id` is the queue entry ID; store the
active dispatch token separately and CAS its release or handoff. Store
the owning task, state (`retired`, `awaiting_restore` or `pending`), and
the exact restore/terminal identity for its phase. Cascade on session/task
deletion. Protected workflow recovery enumerates incomplete restores
and pending rankings on startup and transient failure. Only retire on
exact key. A retired record never authorizes ranking on its own.
No uniqueness repair for existing duplicate primary rows; the next
promotion of their task demotes both.

## Security

No permission or trust boundary changes.

## Observability

The existing `auto-promoted primary session` log keeps the old and new IDs.
