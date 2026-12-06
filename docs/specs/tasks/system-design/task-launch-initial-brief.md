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
marker under session prompt admission before another request can choose
to queue, including on takeover. Only that admission can start it directly.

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
have a distinct brief owner. Keep `MetadataLifecycleReserved` so
`IsReservedInFlight` protects Send Now, merge, reorder, transfer and
pending counts.

Check brief ownership before expiry and stale-incarnation logic in
`reserveHeadTx`, `reserveHeadLocked` and stale-head discard. A brief-owned
head blocks ordinary drain without retokening, deleting or skipping it.
Only the exact handler claim with a valid ticket can enter `claimEntryID`.
Before any possible send, `MarkDeliveryAttemptedForSession` must CAS the
exact brief owner and current incarnation; acceptance also validates
the exact owner, not a time lease. An incarnation change denies new
dispatch but cannot erase the entry or idempotency receipt.

On proved pre-effect workspace refusal, atomically block the message
and remove its queue entry with the tagged followers. On acceptance,
settle via ordinary queue acceptance under the exact owner. Only the
explicit proved-no-send capacity handoff may return it to ordinary
queue ownership. No notification, sweep or Send Now may steal it.

`reconcileDurablePlanCommentDeliveriesOnStartup` routes brief-owned
rows from `ListDurableDeliveryEntries` to exact launch recovery before
generic plan-comment handling. Do not notify or register a capacity
wait for them. A matching accepted turn settles the receipt; after
proving the old owner cannot send, an unattempted row can settle as
undelivered with its followers, allowing a new brief selection.
An attempted row without acceptance remains protected as uncertain,
not marked as a proven-undelivered message eligible for takeover.
Neither expiry, restart nor missing evidence authorizes a resend.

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
queue entries, or touch accepted or superseding deliveries. Resolve
an uncertain commit by re-reading the exact settlement before
clearing the in-flight marker. Release the marker only after committed
settlement; do not invoke the normal queue drain on the blocked path.
This keeps a later brief takeover from overtaking stale followers.

