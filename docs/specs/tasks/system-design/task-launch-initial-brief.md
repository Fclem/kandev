---
status: draft
system: tasks
requirements:
  - REQ-TASKS-TASK-LAUNCH-FAILURE-RECOVERY-001
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-001
---

# Initial brief delivery during launch recovery

The [launch recovery contract](task-launch-failure-recovery.md#recovery-action-contract)
defines pre-effect deferral and scheduling ownership. This design defines
how a deferred first message settles without replaying its prompt.

## Selection and delivery

Add a transaction-scoped delivery-status CAS, not a read-then-update.
Mark the exact saved user message `blocked` with the closed reason only
when no delivery status is set and no submission for it was accepted,
under the same session/delivery fencing used by acceptance. Never
overwrite a newer disposition, imply delivery, or automatically resend.

Retain the monotonic `task_session_prompt_seq`; add a nullable
`initial_brief_message_id` to that row, written in the first
message transaction. If that first dispatch was proved blocked before
delivery and the session is still `CREATED`, the next distinct user
message may take brief ownership. Under the existing task/session
message admission locks, CAS the exact blocked selection to the new
message in the same transaction that inserts it. Require no accepted
delivery or in-flight start for the old selection; if unknown, do not
take over. The winning selection dispatches a guarded start only
when admitted for immediate launch. The old message stays blocked and
is never replayed. A legacy sequence without a selection is not proof
that a brief can be sent again. True capacity or workflow waits keep
their ordinary queue owner.

Use the committed `initial_brief_message_id == message.ID` as selection
identity, never `PromptIndex == 1` or a request-local candidate flag.
Return the selection and dispatch ownership from message admission; an
in-admission idempotent return re-reads the selection but never dispatches,
enqueues or notifies again. Keep the early replay receipt kick for
ordinary atomic queue rows; it cannot start or drain a reserved winner.
Replace all three index-one checks
in `wsAddMessage` (dispatch-pending marker, feedback notify and saved
row recovery). Register the immediately admitted winner's in-flight
marker as `(session, brief attempt token)` under session prompt
admission before another request can choose to queue. Only that
admission can start the winner directly.

## Atomic feedback and capacity

Atomic plan-comment and preview-feedback admissions can win either
selection. Preserve their message, reference and queue transaction.
For an immediate candidate, call `ReserveMessageTurn` like the plain
start path before the transaction. Only reserve the exact winner entry
and register its marker if the turn is admitted and `turnStartResult`
is not queued. Transfer the bounded ticket and scheduling claim to the
guarded start; release an unused ticket on replay, loss of selection or
abort. Recheck the admitted session/queue incarnation before starting.

On capacity refusal or workflow wait, commit an ordinary unreserved
atomic feedback receipt using the existing capacity sweep or workflow
promotion owner. Preserve the selected brief and prepared reference
context in that same queued input; do not strip the brief or create
a second queue row. Do not register an immediate-start marker or mark
the capacity refusal blocked. If the bounded ticket is lost after
commit but before any send, return the exact entry to normal queue
ownership by CAS, retaining order and the receipt. Clear its marker
after commit, leaving tagged followers queued in their original order
behind that receipt; notify the queue owner only after release. An
uncertain send cannot use that release path.

## Exact brief reservation

An immediately admitted atomic winner uses a distinct non-expiring
brief owner, not the plan-comment delivery lease. Bind the exact queue
entry, brief message, session/queue incarnation and unique launch
attempt token to the reservation in the admission transaction, along
with backend boot ID and ownership target for dead-owner proof. Record
the scheduling token if the launch owns one; tokenless starts still
have a distinct brief owner. Keep `MetadataLifecycleReserved` for
Send Now, merge, reorder, transfer and counts. Exclude brief-owned
entries from both `GetStatus` and `Snapshot` pending entries even
before attempt, consistent with `CountPendingByTaskIDs`. Reconcile
the in-flight state through the saved message, not a removable queue chip.

Check brief ownership before expiry and stale-incarnation logic in
`reserveHeadTx`, `reserveHeadLocked` and stale-head discard. A brief-owned
head blocks ordinary drain without retokening, deleting or skipping it.
Only the exact handler claim with a valid ticket can enter `claimEntryID`.
Before any possible send, `MarkDeliveryAttemptedForSession` must CAS the
exact brief owner and current incarnation; acceptance also validates
the exact owner, not a time lease. An incarnation change denies new
dispatch but cannot erase the entry or idempotency receipt.

### Owner exits

The guarded-start owner classifies every return and settles under the
exact brief owner, attempt and bound incarnation before releasing the
marker. Use the existing owner fence even if the current incarnation
has changed; compare against the **recorded** incarnation when retiring
an old entry, never dispatch or change the successor. Apply in order:

| Evidence at exit | Exact settlement |
| --- | --- |
| Matching acceptance | Acknowledge and remove the reserved queue entry; preserve the idempotency receipt. Release tagged followers to the normal FIFO in order. |
| Old incarnation superseded and no matching acceptance | Terminal uncertain; do not make a new brief from the superseded selection. |
| Capacity ticket lost with proved no send | Release the exact entry to its ordinary queue owner as above. |
| Other proved-no-send exit, including a workspace gate refusal, generic pre-send launch failure, or `ErrPromptNotDispatched` | Mark the winner and tagged followers blocked and dequeue them atomically. Use the safe workspace reason when present, otherwise `launch_not_dispatched`. An armed attempt requires exact owner-CAS revocation with proof of no transport before this settlement. Only this disposition permits a new brief selection. |
| Send may have started, no matching acceptance and no definitive no-send proof | Terminal uncertain. |

Terminal uncertain atomically retires the queue entry without resending
it. Preserve its replay identity/idempotency receipt and record
`delivery_outcome_unknown` on the saved message, distinct from
proved-not-dispatched. Dequeue the exact unclaimed tagged followers and
mark them blocked because their predecessor's delivery is unknown; they
were not sent. Do not replay them. Clear the marker only after commit.
The uncertain selection cannot transfer its brief to another message,
but a later explicit message to a still-CREATED session may use the
normal guarded start with its own content and no automatic brief. It
must not be queued behind a retired selection.

Generic clear, release, discard, requeue and ack cannot mutate a
brief-owned row. Reject with a typed ownership error at the queue
store boundary, including `requeuePreservingFIFO`,
`releaseLifecycleReservationForRetryTx`, `releaseReservedQueueRowTx`,
`RestoreMessage[ForSession]` and their memory equivalents. Check
persisted ownership, not caller metadata. Guard callers such as
`ClearDeliveryAttemptForSession`, `ReleaseDeliveryReservationForSession`,
`DiscardLifecycleReservation`, `requeueUndispatchedDelivery`,
`finishQueuedTurnStartRestart` and `finishQueuedMessageExecution`.

Whole-session replacement is also an ownership writer.
`RestoreSession[ForIdentity]` and `ReplaceSession[ForIdentity]`,
including memory, MCP dispatch rollback and `restoreCoalescedAdmission`,
must not restore an outdated first-turn view. Capture the incarnation,
first-turn state (including proven absence) and queue entries in one
consistent snapshot. Under the replace transaction's locks, compare
the live exclusive reservation, passive
or WIP predecessor, claim/attempt state, and durable acceptance or
no-send evidence. A mismatch or unreadable proof returns the retryable
queue conflict before replacing entries, claims, leases or pending moves.
Even on a match, never delete/reinsert an unresolved protected row,
restore a retired or attempted predecessor, or resurrect its followers.
Refuse a whole-session replacement that would touch any such row;
do not salvage part of a stale snapshot.

Guard queue transfer too: `TransferSession`, `TransferSessionIdentities`,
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

Preflight in `switchSessionForStepWithPoliciesAndCandidateAndRoute`
before the scheduling write, replacement preparation/promotion or
parking. Reserve the exact switch under session admission so an
independent first-turn claimant cannot appear between preflight and
cutover. Recheck in the move transaction. For the protected WIP
rebind, keep the source CREATED, primary and unparked until the
rebind and destination publication commit; run the source end policy
after commit, never before. Treat an ambiguous commit by exact
read-back. If precommit recheck fails, leave the source undisturbed
and compensate any staged attachment move. A postcommit teardown
failure cannot restore the first turn to the source.

The WIP entry cannot dispatch until its promotion resolves the target
session, even if the task's WIP flag is already admitted. Use the same
durable workflow entry/promotion operation for continuation: retain or
restore its exact lifecycle token on a precommit refusal and resume
its pending switch through lifecycle reconciliation. Do not repeat
completed step hooks or resend the description. On successful rebind,
resolve the entry against the destination only.

MCP review rollback validates queue transfer and snapshot ownership
before restoring any session or task snapshot or primary flag. Keep the
same admission fence through its rollback writes, with transactional
validation again before the move. If protected ownership prevents
rollback, report the retryable conflict and keep the selected session
and its primary ownership intact. The original owner remains responsible
for dispatch or settlement; do not demote or delete it or force a queue
transfer via a later rollback. Never overwrite an unrelated successor.

The brief invocation of `executeQueuedMessageWithReservation` returns
typed exit evidence instead of only performing side effects. A proved
persisted incarnation mismatch settles as superseded. A
`ResolveSessionIdentity` read error is no evidence of supersession:
handoff and re-resolve without sending. On a matching incarnation use
proved no-send if the invocation was stopped before the attempt mark;
otherwise use the recorded delivery evidence. Report proved no-send
for required-execution refusal, reset in progress, workflow-entry
refusal, handoff superseded or claim error, and builtin-intent or
CI-protocol preparation failure. These branches cannot requeue through
`requeueMessageForReservation`. Check the exact current owner and
recorded acceptance; a losing invocation cannot retire a successor.

The owner commits settlement and compare-deletes its exact marker
within one `withSessionPromptAdmission` hold; do the same after exact
read-back of an ambiguous commit. Never delete a marker by session ID
alone. If settlement is unavailable, hand the exact outcome to one
orchestrator-owned per-session settlement retrier, without clearing
the marker. It runs with capped backoff until committed, stale CAS or
service shutdown; no resend and no retry-count cutoff. After handoff,
only that retrier may compare-delete the matching marker. While
settlement is pending, fresh sends return the retryable session-state
conflict; idempotent lookups still return their prior receipt.

### Startup and admission guard

Use one brief-owner check for the live attempt marker and its durable
reservation. If no local owner is present, read persisted ownership
under session prompt admission and fail closed on read errors. An
unresolved exclusive reservation (including from a previous backend
boot) blocks fresh admission after readiness until exact settlement.
Passive and deferred FIFO owners follow the rules below instead.
Never infer absence from an empty in-process map.

Use the check in `startCreatedSession` and at
`LaunchSession(IntentStartCreated)` entry, before startup effects,
and in the direct `promptTask` guard. Check and admit under the same
fence as first-brief publication: a CREATED session start already
admitted cannot race a fresh brief claim. Only the matching live
owner token bypasses the guard; a generic `claimEntryID` does not.
Cover MCP peer and plugin direct starts and the capacity sweep
through these entry points. Use the same check in Web message
admission, external follow-up, normal drain, `QueueUserPrompt`,
`NotifyQueuedUserPrompt`, `tryQueueAdmissionReadiness` and runtime
idle delivery checks. Fresh direct starts or sends that cannot proceed
return the retryable session-state conflict as a pre-effect admission
deferral, not a launch failure. Do not tag messages as followers of
an orphan; independent peer/plugin queue inserts may retain their
usual order behind the fenced head.

If a direct CREATED start wins admission before a brief selection,
register a distinct live start marker keyed by session incarnation and
launch attempt under the same prompt fence. Carry it across turn-start
selection, ceiling admission and profile resolution; do not hold the
prompt fence across launch or preparation.
When turn-start selects a replacement, rebind the same attempt under
the existing session replacement fences before admitting its launch;
do not overwrite the replacement's competing ownership. A nested
start carrying the marker validates it rather than taking another one.

After receipt replay and task/session validation, `wsAddMessage` checks
first-turn ownership under session prompt admission **before** claiming
attachments, mutating task state or running `ProcessOnTurnStart`.
For a live direct start, refuse fresh plain messages and atomic feedback
with the retryable session-state conflict. External follow-up refuses
before its offer or queue write; keep its existing session-state rules.
A refusal writes no message, prompt index, queue row or receipt.

When fresh Web admission could claim a CREATED session's first turn,
register its exact request-scoped claim in the same hold before running
the pre-insert hooks. An overlapping claim must yield without replacing
it. Receipt replay does not install a claim. Do not hold the prompt
lock through workflow hooks. If the hooks replace the session, rebind
the claim under the session replacement fences before publishing the
replacement for launch. Verify the exact claim at insertion, publish
any selected brief marker before releasing it, and compare-delete it
on all other exits. An unrelated direct start cannot take ownership
between the probe and insertion.

A provisional claim is not delivery ownership. At
`LaunchSession(IntentStartCreated)` entry and equivalent direct entry
points, subscribe to that exact claim's completion under prompt
admission, then release the fence and wait within the caller's context.
Do not wait while holding lifecycle, cancellation or profile-switch
locks, or from the claim owner's nested launch. Signal every exit
after publishing the result or retiring the claim, including a rebind
that changes the waiter's target. On wake re-read the session identity
and ownership before admitting the direct start. If no first-turn
owner was published, continue with ordinary start admission. Only a
live selected brief or an exact deferred first-turn owner with a
restart-capable replay path permits yielding without an error.

Capacity-wait startup, deferred-ceiling replay and Send Now do not wait
on a provisional request claim. Check before acquiring a slot or queue
claim, then recheck before startup; if the request wins the race,
release any acquired ticket, return any exact unsent Send Now claim to
the FIFO, and leave registered and durable waits pending. Do not stop a
sweep pass or consume its retry budget. Every request-claim exit wakes
direct waiters and signals `signalCeilingSweep` after releasing the
admission fence.

A first brief saved to an ordinary capacity queue can be passive after
restart. Record its exact brief-bearing queue identity in the message/queue
transaction, including plain capacity bundling. Refuse an independent
start that would compose another first turn with a retryable session-state
conflict; do not change the row. The exact current FIFO head can instead
authorize a prompt-less queue startup or a Send Now claim. Validate
the bound incarnation and entry at admission and dispatch; a generic
`claimEntryID`, a later entry or an unrelated prompt-less start cannot
bypass the owner.

The Web probe treats that passive head as a deferred first-turn owner:
append fresh messages as non-first turns, then call
`NotifyQueuedUserPrompt` to register the exact queue head and wake the
normal capacity sweep. Startup alone never registers or sends it.

On workflow or ceiling deferral, publish the existing deferred owner
before compare-deleting the live marker: the exact `queueInitialCreatePrompt`
passthrough entry or `start_created` ceiling record for that session
incarnation. Resolve ambiguous handoff by exact read-back. The durable
owner reserves the first turn, **not** exclusive message admission.
On the deferred path, accept Web messages and feedback as FIFO work with
no bundled brief or immediate startup. Bind each follower row to its
own saved message and the exact durable predecessor for settlement;
these are not immediate-brief follower tags. Unrelated queue work
keeps its existing disposition.
Treat followers as non-first turns even if the session is `CREATED`:
no title claim, first-turn builtin-profile preparation, MCP/canvas wrapper,
brief candidate or capacity bundling. Preserve the ordinary saved
content, references and attachments through dispatch. Omit
`MetaKeyTurnStartAlreadyProcessed` in every follower queue writer
(including atomic feedback and capacity paths). Run normal queued
turn-start hooks at dispatch, not at admission; admission must not
clear the predecessor's passthrough state.
For WIP, append behind the passthrough entry and let workflow promotion
dispatch it. For ceiling deferral, the CREATED queue-start and capacity
sweep yield to the exact unresolved `start_created` owner, including
after restart. Its replay starts the description before follower drain.

The passive brief and WIP passthrough are both protected FIFO
predecessors. Until exact settlement, only the matching head and
incarnation may start a queued first turn. Apply this check at the
queue-store boundary, including manual and automatic merge, reordering,
and Send Now claim. A Send Now entry claim can send the exact head
alone after its normal admission (including WIP promotion); refuse
later entries and multi-entry selections with the existing retryable
queue conflict. Generic editing of the predecessor returns the same
conflict. Explicit removal is allowed only by exact-owner settlement
with proved no-send (no claim or delivery attempt): retire the
predecessor and settle followers below. If proof is unavailable, the
request is retryable and changes nothing. Ordinary follower edits and
removals remain available if they do not move work ahead of the owner.

`message.queue.cancel` uses the same predecessor fence on the identity
and legacy paths. Resolve the legacy caller to the current session
incarnation under admission; absence of a caller-supplied identity does
not bypass the store check. Route `CancelAllForSession`, `CancelAll`,
`CancelAllWithEntries` and `cancelAllLegacy` through the same bulk
decision in `DeleteAllBySession[ForIdentity]` and the memory equivalent.
With a passive or WIP predecessor, prove exact ownership and no claim,
attempt or acceptance for that predecessor before deleting anything;
use the legacy-unknown rule below for earlier session history. Apply
single-removal settlement in the bulk transaction: block bound
followers, record the resulting selection disposition and clear only
the matching passive diagnostic. If proof is unavailable, return
the retryable queue conflict and change nothing. Preserve the existing
reserved-row behavior for unrelated work. Return the committed removed
and retained rows for attachment cleanup and status publication, never
infer them from a pre-read; do neither on a conflict. Authoritative
purge after session deletion remains distinct from user cancellation.

An exact `start_created` ceiling owner has no queue head that Send Now
can claim. Reject Send Now on its bound followers while it is unresolved.
Do not pass them to `sendNowCreatedLaunchInput`: merging them into the
startup prompt would skip their queued turn-start hooks. After ceiling
replay accepts the predecessor, Send Now follows ordinary queue rules.

If the live direct start exits proved no-send, leaves the session CREATED
and has no deferred owner, compare-delete its marker: the refused
request did not consume the sequence, so the next fresh message can
select the brief. If a durable predecessor settles proved no-send
while the session is still CREATED with no accepted prompt, atomically
retire its ownership, dequeue its exact unclaimed followers and mark
their saved messages `blocked` with `launch_not_dispatched`. Keep saved
content, references and receipts unchanged; do not retry those rows.
Retain exact no-send evidence on the sequence for a new selection by
the next distinct message even if those followers advanced the prompt
index. Consume that evidence in the new selection CAS and apply ordinary
first-turn composition. Never reopen selection for a legacy sequence
without evidence or after uncertain send. If first-turn acceptance
already exists, release the followers to ordinary FIFO, without
recomposing or changing their saved messages.

For a marker-less legacy incarnation with readable but inconclusive
history, an exact predecessor with no live claim, attempt or matching
acceptance can still settle proved no-send. Retire that owner and block
its bound unclaimed followers, including on single removal or Clear
Queue. In the same settlement write `legacy_brief_closed` with the
incarnation in `first_turn_accepted_json`, even if no prompt index
exists. This is suppression evidence, not acceptance or reselection
eligibility. A later explicit message can start without replaying the
description. A read failure is not this
legacy disposition: keep the exact owner and return the retryable
conflict until evidence is readable.

`launchAutoStartTask` suppresses `auto_start_error` only for a proved
yield to another first-turn owner. Record a safe retryable conflict when
provisional-claim waiting expires or a passive brief is queued. Use a
bounded diagnostic-write context independent of the expired request
deadline, owned by the service lifecycle. These retry records retain
the safe reason and time and add `session_id`, `session_incarnation_id`,
`attempt_token` and a closed `code` (`first_turn_admission_timeout` or
`passive_brief_queued`). A passive record also identifies the queue
entry for exact retirement. Legacy and ordinary failure records
without this identity are not automatically cleared.

Every transaction that acquires two or more of these writer fences
takes them in order: task row, `queue_session_locks`, session-turn
advisory fence, agent-delivery advisory fence, then `task_sessions` row.
Acquire only the locks needed, in that order. SQLite takes its writer lock before
read-back. Take the task row before entering `beginSessionMutationTx`
or other helpers that acquire an inner fence; never acquire it inside
an already queue/session-locked callback. Bring attachment claim
(`attachment.go`) into the same order: task row before the queue lock.
In `lockAgentDeliveryReconstructionTx`, lock and validate the task's
archive state before the session-turn and reconstruction advisory
locks. Reconstruction's advisory lock stays after the session-turn
fence, before any session-row lock. Audit other overlapping writers
for an acquisition of an outer fence while holding an inner one.

Queue dispatch acceptance (`MarkPendingQueueDispatchAccepted`), Send Now
acceptance (`MarkPendingSendNowClaimAccepted`), exact brief-owner
acceptance/ack and direct-start agent-delivery acceptance must all
participate. Store exact first-turn proof in the dedicated nullable
`task_sessions.first_turn_accepted_json` column: incarnation, state,
and for `accepted`, the turn/entry/claim/submission identity and time.
New session incarnations start `pending`; only the fenced acceptance
CAS changes that incarnation to `accepted`, in the acceptance
transaction. It survives queue claim acknowledgement and cleanup.
Exclude the column from generic session or metadata writes and rollback
snapshots; clear/reinitialize only on authoritative incarnation
replacement and delete it with the session.

Legacy rows start without a marker. Under the same fences inspect
matching `queue_dispatch_claims.accepted`, `queue_send_now_claims.accepted`
and accepted `agent_delivery_submissions`. Positive evidence is
acceptance. Readable absence on a legacy row means unknown earlier
history, not proof of no acceptance; it permits only the no-reselection
settlement above when the exact predecessor is proved unsent. Unreadable
evidence fails closed; ordinary unrelated queue operations are unchanged.
The diagnostic writer re-reads this marker and current incarnation under
the shared session lock, then patches only `auto_start_error` against
the expected prior record. A passive write also rechecks that its exact
queue entry remains the owner. First-turn acceptance or proved no-send
retirement clears only the applicable retry record through this fence,
matching its full identity. Do not clear a successor or allow an older
write after acceptance or retirement. Other failure reasons are unchanged.

Bind startup callbacks and brief workers to the service generation
that scheduled them. Under the same generation guard used by `Stop`,
skip the callback if stopped, replaced or lacking a recovery lifecycle
context; enroll the inline attempt before releasing that guard. Give
`reconcileDurablePlanCommentDeliveriesOnStartup` one bounded, context-aware
inline `ListDurableDeliveryEntries` attempt. On failure register a single
retry worker on the captured `recoveryLifecycleContext()` only if that
generation still owns recovery. Retry with capped backoff off the
activation path. `Stop` prevents new registration, cancels and joins
the listing and settlement workers with the existing bounded shutdown
join policy. Listing must honor cancellation. Persisted admission
checks cover the gap before listing succeeds.

On success route each exact brief claim to the same per-session retrier
before generic handling. It resolves identity and delivery evidence
after proving the old owner cannot send, applies the owner table, and
alone compare-deletes its recovery marker on commit or stale CAS.
Retry read/write errors in the same boot; never retry the send.
After settlement notify eligible unrelated or legacy untagged rows,
not the retired brief or blocked followers. On shutdown unresolved
durable reservations transfer to startup recovery, not to the FIFO.

Classify startup notifications by session and current incarnation,
not by the listed delivery row. Before notifying, read the persisted
owner and actual FIFO head under session admission. Do not generic-ack
an attempted first-turn owner; settle it from exact delivery evidence.
If the head is a passive brief, suppress startup notification and capacity-wait
registration for the entire session, including for atomic followers.
Apply this to the initial listing, retry worker, delayed lease wakes
and post-settlement startup kicks. Preserve generic startup notify for
unrelated and legacy sessions. If the owner/head read fails, do not
notify; retry the classification under the same service generation.
Re-read at notification, not only when the listing is captured.
User-triggered Web admission, Send Now or explicit capacity registration
still dispatch through the exact head without a startup trigger.

Tag each follower parked solely behind a first-brief dispatch with the
exact selected message ID and its own saved message ID. Serialize the
decision and insertion under `withSessionPromptAdmission`; write tags
with the queue row for plain, atomic plan-comment and preview-feedback
admissions, including their queued/idempotent writers. Do not tag
independently queued capacity, workflow or peer work. If the selected
predecessor is already blocked, mark the saved follower blocked instead
of queuing it behind a finished dispatch.

## External follow-ups

External user follow-up has a queue receipt but no saved user-message
row at admission. Under the same prompt fence refuse a fresh external
send while a first-brief marker owns the session, before committing any
queue row or receipt; expose the existing retryable session-state
conflict. Preserve receipt replay before this guard. This avoids
stranding a STARTING-session entry when the first launch defers to CREATED.

## Blocked settlement

When the first brief is proved refused before effect, settle the
selected message and its unclaimed followers together in one writer
transaction under that fence: apply the exact blocked-status CAS,
dequeue those followers, and retain their messages visibly blocked
with the same reason. Do not remove unrelated capacity or workflow
entries or touch accepted or superseding deliveries. Resolve
an uncertain commit by re-reading the exact settlement under the same
admission hold that compare-deletes the marker. Never invoke the normal
drain on the blocked path for its settled followers. A later admission
sees either the old live owner or committed settlement with the old
marker gone, never the gap between them.

