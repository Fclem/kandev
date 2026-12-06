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
take over. The winning selection dispatches the guarded start, rather
than entering `initialTaskBriefQueued`. The old message stays blocked
and is never replayed. A legacy sequence without a selection is not
proof that a brief can be sent again. Continue to route true capacity
waits through their existing queue.

Use the committed `initial_brief_message_id == message.ID` as selection
identity, never `PromptIndex == 1` or a request-local candidate flag.
Return the selection and dispatch ownership from message admission; an
in-admission idempotent return re-reads the selection but never dispatches,
enqueues or notifies again. Keep the early replay receipt kick for
ordinary atomic queue rows; it cannot start or drain a reserved winner.
Replace all three index-one checks
in `wsAddMessage` (dispatch-pending marker, feedback notify and saved
row recovery). Register the exact winner's in-flight marker under
session prompt admission before another request can choose to queue,
including on takeover. Only the winning admission can dispatch.

Atomic plan-comment and preview-feedback admissions can win either
selection. Preserve their message + reference + queue transaction.
Mark the exact winner queue receipt reserved for guarded start in that
transaction and register its marker under the same admission fence.
The Web handler owns the guarded start with its scheduling claim and
claims that exact receipt through the queue claim/`claimEntryID`
boundary. Neither `NotifyQueuedUserPrompt`, receipt replay nor the
capacity sweep may dispatch a winner's reserved receipt. On proved
pre-effect refusal, settle its message blocked and remove that exact
receipt's queue entry in the same writer transaction as the followers.
Keep the idempotency receipt. On accepted dispatch settle through
existing queue acceptance, not by dispatching the receipt again.
The reservation is durable: loss of the in-process marker does not make
the row sweepable. Reconcile only the exact receipt on restart using
durable delivery evidence. Hand off for takeover only on proved
non-delivery; missing evidence is not permission to resend.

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

