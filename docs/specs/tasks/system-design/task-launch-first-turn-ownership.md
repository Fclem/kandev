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
candidate. Only after proven commit run the source end policy. A
postcommit teardown failure cannot reverse first-turn ownership.

The WIP entry cannot dispatch until its promotion resolves the target
session, even if the task's WIP flag is already admitted. Use the same
durable workflow entry/promotion operation for continuation: retain or
restore its exact lifecycle token on a precommit refusal and resume
its pending switch through lifecycle reconciliation. Do not repeat
completed step hooks or resend the description. On successful rebind,
resolve the entry against the destination only.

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

Carry the reservation token through snapshot writes, queue move and
selected-session deletion; transactional rechecks must validate it.
Keep the reservations, not the prompt mutexes, throughout those
operations so required hooks do not invert lifecycle lock order. New
first-turn claimants wait or return the retryable conflict. Release
all reservations on every exit. If protected ownership or an existing
claim prevents reservation, change nothing; the selected session
retains its primary and dispatch/settlement authority. Do not retry
by forcibly moving its queue or deleting it. Never overwrite an
unrelated successor's task or session state.
