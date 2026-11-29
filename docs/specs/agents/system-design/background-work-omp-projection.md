---
status: draft
system: agents
created: 2026-11-28
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-012
---

# OMP background work projection

## Purpose and boundaries

[OMP background work](background-work-omp.md) defines the Oh My Pi
(`omp-acp`) job tracker: provider facts, bindings, card routing, identity,
and fencing. This design covers what happens after the tracker emits an
observation:
- transport through agentctl's delivery journal,
- durable hand-off and the task-store projection,
- the ordering and activity rules for these events.

Liveness, reset retirement, reap, teardown, and process-end settlement are
designed in
[OMP background work liveness and settlement](background-work-omp-settlement.md).

It extends [shared background work](background-work.md). It adds no table,
websocket event, or frontend state slice. The workload table gains two
additive columns, and the delivery effect table gains one effect type.

## Requirement mapping

Requirements: [OMP background work](../requirements/omp-background-work.md).

| Requirement | Design sections |
| --- | --- |
| REQ-AGENTS-BACKGROUND-WORK-012 | Inspection observations |

## Inspection observations

The tracker's events are workload-only inspection observations. They carry an
additive `InspectionOnly` flag and never take part in foreground ownership.

### Transport

- They use the ordinary sequenced agent-event path and the delivery journal,
  like every other adapter's `BackgroundWorkUpdated` event, so the negotiated
  durable stream accepts them (`durableAgentEventIdentity` in
  `lifecycle/streams_events.go`). No side channel or transient frame is
  added.
- `deliverySubmissionIDForEvent` treats them like
  `EventTypeMCPStartupWarning`: no submission owner, so they never cancel a
  specific prompt. A journal write failure is agentctl storage failure, and
  the existing global storage-failure state applies to every event.
- **Separate queue:** inspection observations never enter the adapter's
  foreground update path: the blocking `sendUpdate` under `updateEmitMu` and
  the 100-entry `updatesCh` that the process forwarder drains (`adapter.go`,
  `process/manager.go`). The tracker holds at most one pending observation
  per binding, newest revision wins.
  - **One arbiter:** a single manager-lifetime append arbiter owns every
    journal append for the agentctl instance. That covers the
    subprocess-scoped foreground writer, the manager-lifetime writer for
    inspection and reap projections (`process/manager.go`), and the
    durable cancel terminal. An explicit cancel
    (`api/durable_delivery.go`, `Manager.CancelDeliverySubmission`)
    commits the submission transition and appends its terminal in one
    transaction through `appendEventTx` (`journal_cancel.go`). It enters
    the arbiter as foreground work, including its pre-append reads, without
    splitting that transaction. All producers submit to the arbiter, so
    the priority rule and the one-in-flight inspection limit hold across
    them, including after a successor subprocess starts.
  - The arbiter takes bounded, low-priority inspection offers from the
    slots only when no foreground append is waiting. An offer is a copy.
    The slot stays owned by the tracker, and is marked emitted only when
    the append commits at the same revision. A newer revision or a refusal
    leaves it pending. At teardown, the cutoff freezes the slots and the
    drain takes them.
  - Foreground never waits for parked slots or for further offers. It can
    wait for at most one inspection append already in flight, because
    `AppendBatch` runs disk admission and a durable bbolt transaction
    synchronously (`journal.go`).
  - The 5 s disk recheck must not hold a lock that a foreground append
    needs. Today `sampleDiskCapacity` holds `diskCapacityMu` while the disk
    reader runs, for up to 2 s (`disk_capacity.go`), and foreground
    `AppendBatch` admission takes the same path. The recheck therefore
    samples the disk without that mutex and only publishes a headroom hint.
    The arbiter revalidates admission under the journal's own checks when
    it re-offers a slot.
- **Delivery order limit:** append priority does not reorder committed
  records. The durable stream replays the journal in sequence
  (`api/agent.go`), so a foreground completion appended after inspection
  records is delivered after them, notably on reconnect. The delay is
  bounded by inspection occupancy, at most the inspection budget below.
  Public docs record this limit.
- **Capacity:** an inspection append never waits for journal capacity
  (`waitForDeliveryCapacity` in `delivery_pressure.go`). The ordered writer
  appends each inspection event in its own `AppendBatch`, never combined
  with foreground events (`delivery_batch.go`), so a refused inspection
  append cannot roll back or delay a foreground member. It admits the event
  only while two checks pass:
  - **Logical:** inspection bytes never count toward foreground delivery
    pressure. The pressure guard (`journal/pressure.go`) and its refresh
    for a submission (`refreshDeliveryPressure` in `delivery_pressure.go`)
    measure foreground-owned bytes only, so inspection occupancy can never
    cancel or refuse a foreground prompt. When a logical limit is set,
    inspection occupancy is capped at the gap between the effective
    nonterminal ceiling after the reserve (`journal.go`) and the pressure
    guard's threshold, minus the largest encoded nonterminal foreground
    batch the ordered writer may form (`delivery_batch.go`), for the stream
    and the journal. A foreground batch that starts just below its guard
    therefore still fits with inspection at its cap, so the first write
    across the guard makes the same progress it would without inspection.
    Terminal completion fits with inspection at its cap. The journal's
    terminal reserve is only `min(ReserveBytes, limit/10)` (`journal.go`), and
    a terminal also grows its submission record in the same transaction
    (`journal_submissions.go`). The cap therefore also subtracts any
    shortfall between that reserve and the bound for a maximal encoded
    terminal plus its submission-record growth. A configuration that cannot
    hold that bound disables inspection appends, like an undersized size
    ceiling. Limit: a second nonterminal batch already
    queued after the guard is crossed can be refused for capacity with
    inspection present where it would fit without it. The ordered writer
    must not let that refusal strand the terminal behind it. Once the guard
    cancels the prompt, the existing typed delivery-failure drain
    (`delivery_failure.go`, `delivery_pressure.go`) discards the cancelled
    submission's uncommitted nonterminal tail. A mixed batch is split, so
    its terminal appends alone and commits through the reserve without
    waiting for an ACK. Inspection bytes are
    further capped at half of each logical limit. With no logical limit, as
    in the production journal (`process/manager.go`), the cap is a fixed
    4 MiB.
  - **Physical:** bbolt allocation is not attributable per writer. One
    transaction spills the copy-on-write tree, rewrites stream metadata and
    byte accounting, sizes the freelist from existing state, and may add a
    growth step (`journal.go`; pinned bbolt v1.3.11 `tx.go`, `db.go`). So
    no per-append reservation or refund is claimed. The rule is a headroom
    margin: an inspection append is admitted only while
    `disk_capacity.go` reports free space, including reusable-page credit,
    at least 64 MiB above the threshold of the physical guard (fed into
    `Guarded` by `journal/pressure.go`). That margin is four bbolt
    allocation steps at the default 16 MiB. Below it, inspection appends
    wait in their slots. The 5 s disk recheck re-offers them when headroom
    returns, through ACK and compaction on the journal's own schedule or
    through disk freed elsewhere.
  - Stated limits, recorded in public docs:
    - Disk already used by journaled inspection records counts against
      foreground headroom until compaction. With inspection present, the
      physical guard can trip earlier, by the disk those records occupy.
    - Under disk pressure within the margin, job updates wait. A row can
      then keep its last committed state until headroom returns or
      settlement ends it.

  Otherwise, or on `ErrStreamFull` or `ErrJournalFull`, the writer hands the
  observation back to its binding's pending slot and moves on. Foreground
  text and completion wait behind at most the one inspection append already
  in flight.
- A capacity generation counter increments on each successful
  `Journal.Acknowledge` in the delivery ACK handler and whenever
  `applyDeliveryCapacityLocked` frees capacity. Each increment re-offers held
  slots. The writer reads the generation before an attempt and re-offers
  once more after parking if it changed, so an ACK that lands between
  refusal and parking is not lost. Disk pressure is not released by an ACK,
  so while any slot is held for the physical check, the off-writer recheck
  above republishes its hint every 5 s without needing an ACK or new
  traffic.
- **Size:** output is capped at 64 KiB, UTF-8 safe. The title carries the
  full command, as the shared details view requires. One effective size
  ceiling, computed at zero occupancy, governs both trimming and admission,
  so an event that passes sizing can always be appended once older records
  are acknowledged. It is the smallest of:
  - `MaxEventBytes` (`types/deliverylimits`, 2 MiB) for the inner payload;
  - the logical admission room above, for the outer `journal.Event` record,
    whose payload is base64-encoded, with its assigned sequence;
  - the replay page limit for a single-item replay response carrying that
    record, envelope and per-record overhead included (`journal.go`).

  The writer measures with the journal's own encoders. An event over the
  ceiling is re-encoded without output, with `OutputTruncated` set. If it
  still fails, the title is cut UTF-8-safely until it fits and ends with a
  visible truncation marker, which the details view shows (AC-012.8). A
  finite configuration whose ceiling cannot hold even the immutable fields
  with a marker-only title is unsupported. agentctl logs it at startup and
  disables inspection appends for that journal, so no observation waits
  forever.

### Durable hand-off

Stream acknowledgement follows the lifecycle callback, not a workload commit
(`stream_event_processor.go`). Kandev already records durable projection
effects in the transaction that marks an inbox event projected
(`ProjectAgentDeliveryEvent`, `agent_delivery_effects` with `pending` and
`completed` states). This design uses that mechanism, so a received
observation survives an ACK followed by teardown, a refusal, or a cleared
reset buffer:

- **Disposition at admission:** one inspection projector decides once,
  inside the delivery-write transaction that projects the inbox event,
  whether an `InspectionOnly` `BackgroundWorkUpdated` event may apply. Live
  ingress (`prepareDurableAgentDeliveryEvent`) and received-prefix recovery
  (`delivery_stream_preflight.go`, `received_delivery_projection.go`) both
  call it, so no path projects an inspection event without a disposition.
  - A `ScopeRetirement` projection is authorized only when its state is in
    one positive allowlist: `unknown`, `ended`, `completed`, `failed`, or
    `interrupted`. Admission, legacy ingress, and both reset drains share it.
    Any other flagged state is rejected, including `running`, `waiting`
    (`types/streams/background_work_contract.go`), and an empty or
    unrecognized value. Also rejected are an event from a stale stream owner
    and an unflagged event whose native session is not the execution's
    current one.
  - **Routes without a live execution:** replay without an execution
    builds a replay-only execution with no `ACPSessionID`
    (`delivery_recovery_without_execution.go`), and detached-journal
    recovery uses a synthetic execution and the journal descriptor
    (`retained_delivery_recovery.go`, `journal/retained.go`). There the
    projector validates the native handle against the persisted ACP session
    of the authenticated delivery owner, not the replay object, and keeps
    the producer ID journaled with each event, never the reader's. A
    matching ordinary terminal applies; a wrong handle is a completed no-op.
  - An authorized event gets a `pending` effect of the new type
    `background_work.observation`, keyed by stream and sequence. A rejected
    event gets the same effect already `completed`, as a no-op. The
    projector reads the owner-settled fence
    ([liveness and settlement](background-work-omp-settlement.md)) for the
    event's producer in the same transaction.
  - Only `pending` effects are runnable, so the live path, the sweeper, and
    settlement never apply an event the fences reject.
- **Session incarnation:** every observation effect records the session's
  `queue_incarnation_id` at admission. Session deletion queues delivery
  retirement asynchronously and deletes the session row at once
  (`purgeTaskSessionStateTx` in `sqlite/session.go`). Session creation
  keeps refusing the same textual ID while an old cleanup job, inbox,
  cursor, submission, or owned effect remains
  (`ensureAgentDeliveryIdentityAvailable`,
  `agent_delivery_retention_admission.go`). The remaining race is an
  applicator that captured A's effect before cleanup and mutates after B
  is created. Every applicator (live path, sweeper, settlement) therefore
  checks, inside its own write transaction, that `task_sessions` still
  holds that ID with that incarnation. On PostgreSQL it reads the row
  `FOR SHARE`, so the check serializes with the deleting transaction;
  SQLite's single writer serializes them already. A missing row or another
  incarnation completes the effect as a no-op, and nothing is written to
  the workload.
- **Ordering:** for these events the inbox projection, with its effect,
  commits before the lifecycle callback runs. The current noncanonical path
  calls back first (`stream_event_processor.go`); this order applies to
  inspection events only. The effect is durable before the ACK.
- **Admission failure:** a refused write of the inbox projection with its
  effect is separate from a later refused workload write. It fails closed:
  the sequence stays unacknowledged. Today an arbitrary projection error
  cancels the connection (`stream_event_processor.go`), and only expired
  replay and queue overflow schedule a reconnect; other errors reconnect
  only through submission reconciliation (`streams.go`). An inspection
  event between turns has no submission. So the refusal raises an explicit
  retryable inspection-projection error. Every path that runs the
  projector routes it to a retry by the same owner: a running stream;
  received-prefix preflight, whose error today returns through
  `delivery_stream_preflight.go` to `streams.go` before any processor or
  disconnect handler exists; and HTTP recovery replay
  (`ReplayRecoveredDelivery`), whose projection error today can take the
  startup stop path (`manager_lifecycle.go`). The typed error never takes
  that unreconstructable-stop path. Lifecycle retries the same owner from
  the SQL projected cursor with backoff, without requiring or failing a
  foreground submission. The effect is
  keyed by stream and sequence, so a replay inserts exactly one.
  Foreground events behind it are delivered after the replay.
- **Arming:** committing a `pending` effect also arms the sweeper, whether
  or not a callback follows. A suppressed callback for a retired startup
  attempt (`manager_events.go`) or a failed bus publish (`events.go`) cannot
  leave a pending effect without an applicator. The callback payload
  carries the effect's stream and sequence as additive fields, so the live
  path completes exactly that effect. Whichever applicator commits first
  wins; the other finds the effect `completed` and does nothing.
- **Retention:** the generic `agent_delivery.event` receipt is kept beside
  the observation effect. Normal and direct retention
  (`agent_delivery_retention_candidates.go`,
  `agent_delivery_retention_events.go`) recognize a `background_work_updated`
  inbox event whose observation effect is `completed`, and retire that
  effect with its inbox row. A `pending` effect keeps its payload and holds
  the prefix until it completes.
- **Live path:** the orchestrator's handler applies a runnable observation
  synchronously, as for every adapter today, and completes the effect in the
  same transaction. On a task-store refusal it returns without blocking the
  stream, and the effect stays pending.
- **Sweeper:** a backend worker applies `pending` observation effects from
  their retained payloads, in stream-sequence order, and runs the origin
  fill below. It runs at backend start, after startup settlement; when a
  pending effect commits; after every context reset ends, whether it
  succeeded or failed; and after any refused write, with exponential
  backoff capped at 30 s. A refused write can come from the live path, an
  origin fill, or a sweep pass. A trigger that arrives during a pass causes
  another pass. It needs no live execution or agentctl. Like the live path,
  it honors the durable death fence at mutation time
  ([liveness and settlement](background-work-omp-settlement.md)).
- Applying is order-independent. The store's revision rules make the
  highest adapter revision win, and a binding's retirement outranks every
  earlier observation of that binding. An old-scope observation authorized
  before a reset and applied late can show `running` only until its
  retirement, which is itself durable, is applied.

### Store writes

- A row keeps two revisions. `revision` stays the public projection revision
  and increases on every committed change, including settlement and origin
  enrichment. A new additive `adapter_revision` column keeps the last
  applied adapter revision.
- Two more additive columns mark OMP rows. `inspection_only` is set by every
  inspection write. `owner_producer_id` records the authenticated producer
  incarnation that wrote the row: agentctl's UUID process-manager ID, which
  every journaled inspection observation carries. The delivery stream ID is
  not an owner: it derives from session incarnation and harness generation
  (`executor_delivery_identity.go`), and an ordinary resume or Docker
  replacement keeps it (`executor_docker.go`, `process/manager.go`).
- Each inspection observation carries the attach epoch at which its OMP
  frame arrived. A stale nonterminal observation, judged against the
  producer's `fresh_epoch` boundary, advances `adapter_revision` only, or
  inserts a missing row as `unknown`
  ([freshness boundary](background-work-omp-settlement.md)).
- `sessionHasCancellableWork` (`task_operations.go`) ignores
  `inspection_only` rows. An idle explicit cancel therefore behaves exactly
  as it would without the row: no reconciliation, queue pause, or
  cancellation transcript entry. The viewer and settlement still see the
  rows.
- Each write is one bounded transaction in the store's per-session
  background-work transaction (`beginBackgroundWorkTx`): one workload row,
  its run, and the effect completion. An observation with a positive adapter
  revision applies only when it exceeds `adapter_revision`. An equal one may
  only fill an unset origin, and a lower one is dropped.
- Terminal precedence: a nonterminal observation never replaces a terminal
  row. A real outcome (`completed`, `failed`, `interrupted`) may replace
  `ended`, as the shared design allows for late terminal evidence; nothing
  replaces a real outcome. When an observation sets `OutputTruncated` and
  carries no output, because the size fallback omitted it, the write stores
  the flag as set; the current reducer (`task/service/background_work.go`)
  records the flag only with nonempty output. Observations without an
  adapter revision keep today's `background_work.go` behavior.
- On SQLite these transactions share the single writer with transcript
  writes (`BEGIN IMMEDIATE` in `internal/db/sqlite.go`), so a stalled store
  delays both, as it does for every adapter today. A refusal never blocks
  the stream.
- All new columns ship with idempotent SQLite and PostgreSQL migrations.
  The orchestrator publishes the committed projection only.
- **Stale publication:** the incarnation check guards SQL writes, not
  publication. A commit can pause before publish while the session is
  deleted and its textual ID reused. The gateway routes by session ID
  (`session_notifications.go`), and the web store inserts any missing
  `work_id` (`session-runtime-background-work.ts`).
  - **Server fan-out:** the gateway serializes the payload and routes by
    textual session ID, and the hub authorizes recipients against whoever
    owns that ID now (`session_notifications.go`, `hub.go`). A delayed
    publish for A could therefore reach a subscriber authorized only for B.
    Every recipient path records the exact identity it was authorized for:
    session subscriptions and the focus-only registrations the hub routes
    to during subscription churn (`hub.go`, `client.go`). The hub's
    delivery-time reauthorization also takes the event's exact
    incarnation, not the bare ID (`hub.go` today returns only a boolean
    for the textual ID). A recipient receives the event only when three
    things match it: the session's current incarnation, the caller's
    access to that incarnation, and the registration's incarnation. A
    lingering A registration on a socket that has lost access to A but
    gained B never receives A's delayed event. Private command and output
    never reach a B-only recipient.
  - **Queued writes:** the hub enqueues the serialized frame after
    authorization (`hub.go`), the scheduler can reduce it to bytes
    (`notification_scheduler.go`), and control ACKs go out ahead of queued
    notifications (`client.go`). So an observation frame carries its
    incarnation and the recipient registration's generation through the
    outbound queue.
  - **Send admission:** a recheck alone is not a fence, because
    `WriteMessage` is a separate step, membership changes run
    independently (`client.go`), and an ACL change commits first and only
    notifies workspace subscribers afterwards (`service_members.go`,
    `task_notifications.go`). So send admission is serialized with the
    authoritative mutations themselves:
    - Each workspace has a revocation fence. Member removal and any other
      access revocation, and a session incarnation change such as
      deletion, hold its write side across their commit.
    - The socket writer holds the read side, plus a short per-socket send
      claim, only across its authorization check and a nonblocking
      admission step that marks the frame admitted. Gorilla's
      `WriteMessage` runs through to `net.Conn.Write` with no start-only
      boundary, so holding the fence across it would let one slow socket
      pin revocation for the 10 s write budget (`wskeepalive`). The
      admitted frame is written after the fence is released.
      Registration invalidation for that socket takes the same claim.
    - So a frame is either admitted before the revocation commits, while
      access is still valid, and may finish writing afterwards, or is
      admitted after it and sees the revocation and is dropped with no
      bytes sent. Revocation never waits on socket I/O. A merely dequeued
      frame has no admission.
  - **Qualified eviction:** `authorizedSessionRecipients` snapshots
    clients, authorizes outside `h.mu`, and later deletes subscription and
    focus by bare session ID (`hub.go`). A delayed denial for A could then
    evict B's refreshed membership on the same socket. Each denial removes
    only the exact subscription or focus registration it checked; a newer
    registration for the same ID survives.
  - **Ordered membership:** subscribe and unsubscribe are sequenced on the
    socket, but focus and unfocus run in separate goroutines and write by
    bare session ID (`client.go`, `hub_session_mode.go`). A delayed A focus
    or unfocus could overwrite or erase B's. Focus and unfocus therefore go
    through the same ordered per-socket membership path as subscribe, and
    every membership write, unfocus included, is qualified by the exact
    registration generation it targets.
  - **Scope:** the cutover covers background-work observation
    notifications, the `background_work` events this package writes. The
    incremental-output route (`session.background_work.output`, written by
    `service/background_work.go` and published by
    `event_handlers_background_work.go`) is unchanged: OMP sends no live
    output, and that route's bare-ID behavior for other adapters predates
    this package and stays out of scope.
  - Every background-work observation notification and list response
    carries the `queue_incarnation_id` it was committed or read under. The
    list read
    today authorizes the textual ID and then reads workloads in a separate
    query (`service/background_work.go`, `sqlite/background_work.go`). It
    becomes one read transaction that captures the session's incarnation
    at authorization and reads the rows in the same snapshot, so the
    incarnation is bound to the rows, including an empty list. If the
    session's incarnation changed since the caller authorized, it returns
    no data. Workload detail, over HTTP and WS
    (`background_work_handlers.go`), and any usage read that goes with it
    use the same authorization-bound snapshot, so a detail read authorized
    for A never returns B's workload under the reused ID.
  - The web handler (`ws/handlers/background-work.ts`) and
    `readBackgroundWorkloads` apply data only when that incarnation matches
    the session's known `queue_incarnation_id`. Otherwise, including when
    the incarnation is not yet known, they drop it.
  - **In-place change:** `setTaskSessionsForTask` can hydrate B over A at
    the same ID, and its reincarnation path clears only queue state
    (`session-slice.ts`). On an incarnation change, or when the
    incarnation first becomes known, the store clears that session's
    workload cache, readiness, and selection, and invalidates pending
    reads. The mounted hook (`use-background-work.ts`) keys its fetch by
    session ID and incarnation.
  - **Membership refresh:** the web WS client keys membership and
    readiness by textual session ID and suppresses a second subscribe once
    one has started (`lib/ws/client.ts`). On A to B hydration it therefore
    refreshes the retained subscription and focus explicitly with B's
    incarnation, even with other refs outstanding, and fetches B's snapshot
    only after that subscribe is acknowledged.

### Origin

- Another additive column, `origin_submission_id`, stores the binding's
  `LaunchSubmissionID`. When the origin is unresolved at write time, the
  write re-reads the submission record inside its transaction.
- When a submission settles with a `TerminalTurnID`, a following
  `beginBackgroundWorkTx` fills `origin_turn_id` on the session's rows with
  that `origin_submission_id` and no origin, advancing their public
  revision. The two transactions serialize, so a settlement that lands
  before or after the row write is never missed. A refused fill re-arms the
  sweeper, and every sweeper pass also fills unresolved origins whose
  submission has settled, so a fill is never left to the next restart.

### Ordering and activity

- **Prompt generation:** `AgentEvent.PromptGeneration` is 0 on these events,
  so the orchestrator's stream-generation and cancellation-ownership fences
  (`event_handlers_streaming.go`, `task_operations.go`) cannot drop them. The
  launch reference travels in separate observation fields. The execution
  and native-session fences still apply on the live path.
- **Foreground activity:** `event_handlers_streaming.go` neither cancels
  clarification watchdogs (`cancelClarificationWatchdogsForSession`) nor
  records foreground progress for a `BackgroundWorkUpdated` event. This rule
  applies to every adapter, because workload observations never prove that
  the foreground consumed a clarification answer.

## Validation

Work order 02 owns the tests for every rule here, including SQLite and
PostgreSQL migration and serialization coverage. Work order 04 owns browser
and smoke runs, including a command longer than 1 KiB in the desktop and
phone details views.
