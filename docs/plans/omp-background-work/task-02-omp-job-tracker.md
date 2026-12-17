---
id: "02-omp-job-tracker"
title: "Observation-only OMP job tracker"
status: in_progress
wave: 2
depends_on:
  - "01-scripted-capture"
plan: "plan.md"
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-012
acceptance_criteria:
  - AC-AGENTS-BACKGROUND-WORK-012.1
  - AC-AGENTS-BACKGROUND-WORK-012.2
  - AC-AGENTS-BACKGROUND-WORK-012.3
  - AC-AGENTS-BACKGROUND-WORK-012.4
  - AC-AGENTS-BACKGROUND-WORK-012.5
  - AC-AGENTS-BACKGROUND-WORK-012.6
  - AC-AGENTS-BACKGROUND-WORK-012.7
  - AC-AGENTS-BACKGROUND-WORK-012.8
system_design:
  - ../../specs/agents/system-design/background-work-omp.md
  - ../../specs/agents/system-design/background-work-omp-projection.md
  - ../../specs/agents/system-design/background-work-omp-settlement.md
  - ../../specs/agents/system-design/background-work-omp-teardown.md
  - ../../specs/agents/system-design/background-work.md
---

# Task 02: Observation-only OMP job tracker

## Summary

Turn OMP `details.async` evidence into shared workloads through direct
workload observations. Include card routing, scope fencing, and grace-based
liveness as the design specifies.

## In scope

- `omp_background.go`: the `ompAgentID` constant, a pure `details.async`
  reader, and the tracker, gated on `omp-acp` and
  `features.agentBackgroundWork`. The ACP read loop stamps each notification
  as `live` or `load-replay`; the SDK delivers the stamp in its notification
  FIFO before replay suppression or tool-state mutation. Replay cannot create,
  mutate, or rebind a live workload or foreground card.
  While the tracker runs, a same-handle restore starts only after the previous
  prompt's `session/prompt` response was observed, and it holds `promptGate`
  from before the restore RPC until after the mode flip. If that response was
  never observed, for example after an unacknowledged cancel, the restore is
  rejected until the transport is replaced or a subsequent prompt establishes
  the boundary. An outstanding load fences live admission on its target
  handle until its own exact response is read or the transport is replaced.
  A local timeout or another load's response does not resolve that fence.
  With `features.agentBackgroundWork` off, restores keep today's behavior.
- Bindings and observations, keyed by the launch triple (type, launching tool
  call ID, `jobId`):
  - Create a binding only when an unseen triple first arrives as `running`
    and ownership is unambiguous: one live-started invocation on that raw call
    ID in the scope, and the ID is not in the scope's possibly-owned set,
    which `load-replay` frames fill with their raw call IDs. A `running` frame
    for a retired triple is dropped. An
    unseen triple that first arrives terminal creates nothing; on a uniquely
    owned live invocation its terminal is held until the matching `running`
    launch arrives, which then binds and settles at once. No update clears
    a held terminal, because an invocation's own result is not
    wire-distinguishable from progress; it is dropped when the raw call ID
    becomes ambiguous or the scope ends. Held payloads follow the shared cap
    of 256 per connection: on overflow the oldest is discarded and its
    triple marked as needing reconciliation, so a later matching launch
    creates a `running` row that goes `unknown` through grace.
  - Live `running` evidence for an `unknown` binding returns it to
    `running`.
  - Task bindings belong to their invocation: each records every job ID it
    reported, a task frame with a new `jobId` on the current unambiguous
    invocation rekeys its open task binding (provisional to registered), and
    a terminal with a new `jobId` settles it. The work ID keeps the
    first-seen job ID.
  - On a terminal state, emit one terminal observation, mapping cancelled to
    interrupted. Include the exit code only when it is an integer. Take
    snapshot output from the job result in `rawOutput` for `bash`, and for
    `eval` from the terminal async update's own content (final cell text or
    failure text). For `task`, output is unavailable. Set `OutputTruncated`
    from OMP's structured truncation detail or from the UTF-8-safe 64 KiB
    cap.
  - Increase the revision on every observation, and set the additive flags
    `InspectionOnly` and `RequiresCurrentNativeSession` with the emitting
    native session ID. Capture the launch reference when the live
    `tool_call` starts the invocation: `LaunchSubmissionID` (from
    `deliveryPromptByGeneration`), `LaunchPromptGeneration`, and
    `LaunchCounterEpoch`. A later binding copies it unchanged and every
    observation carries it with the source call ID. From a cancel whose
    `session/prompt` response was not observed, a live `tool_call` records
    no launch reference, so its origin stays unset. The window reopens once
    the response of a later prompt sent after the cancel is observed with
    its notification watermark; launches during that later prompt stay
    unset. Lifecycle creates a random epoch with each `AgentExecution`
    object and passes it with each prompt. `AgentEvent.PromptGeneration`
    stays 0.
  - Coalesce: one pending slot per binding, newest revision wins, emitted by
    a drainer outside the tracker mutex.
  - Keep the scope's seen triples with no eviction.
  - Subprocess end inside a live agentctl, from `Stop` or a spontaneous exit
    reaped before `finishPreviousLifecycle` starts a replacement: freeze the
    old tracker, keeping held pending slots. Only verified exit (reap) emits
    final projections for every predecessor binding at a new revision,
    flagged `ScopeRetirement`: nonterminal ones as `ended` with an unknown
    outcome, terminal ones with their real outcome, time, output, and exit
    code. The process manager appends them through its own agentctl-lifetime
    journal writer for the execution's stream, never the stopped adapter's
    forwarder, so they are delivered even if no successor starts. In legacy
    delivery it emits them as unsequenced events through the legacy
    forwarding path.
  - Teardown drain, before any connection closes, under one 5 s deadline
    for append, delivery, and ACK: freeze every tracker of the instance (the
    producer cutoff), append held slots and final projections (exempt from
    the inspection budget only for a terminal, fenced disposal, never from
    journal capacity; a retained flush keeps the occupancy cap and parks
    the excess; a capacity refusal
    waits for ACKs within the deadline), and wait for the backend's ACK of
    that flush target. The drain is terminal only when the executor will
    dispose of the agentctl instance: lifecycle derives the terminal flag
    from that decision, so a retained instance (context-reset restart, plain
    Docker Stop kept for Resume) gets subprocess-only reap and projection
    with no cutoff. A force stop with a healthy peer that will be disposed
    of performs the terminal stop itself, reaping and then draining under
    the same deadline and lock phases, and records the drain on the
    instance so the later `DeleteInstance` opens no second window. On a
    backend-initiated stop, lifecycle marks the
    client `draining` under `agentctlLifecycleMu`, releases the exclusive
    lock, and issues the stop RPC while ACK and status calls keep taking the
    read lock; the stop response carries the flush target, and lifecycle
    re-takes the exclusive lock to close the client only after its stream
    acknowledges the target or the deadline passes. On direct instance
    deletion, `CloseAdmission` refuses new work, fences admitted starts, and
    cancels ordinary owned work but not the delivery routes or stream
    websocket; the native subprocess is stopped and reaped, the drain runs,
    and the websocket and journal are closed explicitly before HTTP quiesce.
  - Capacity, size ceiling, and pressure: implement the canonical rules in
    the projection design's Transport section (logical cap, terminal and
    submission-record shortfall, physical headroom margin, one effective size
    ceiling). This work order does not restate the formulas. Inspection
    bytes never count toward foreground delivery pressure.
  - Inspection observations never enter `sendUpdate` or `updatesCh`; the
    ordered writer takes bounded, low-priority offers from tracker-owned
    slots only when no foreground event waits, and a slot is marked emitted
    only when its append commits at the same revision.
  - Idle suspension uses the same disposition, stop, drain, and close
    protocol as other stops.
  - Grace is per binding: each running binding has its own deadline, moved
    only by its own live evidence while no prompt is open. One timer serves
    the earliest deadline and validates it under the tracker mutex.
  - A new `tool_call` on a raw call ID with a bound or retired binding makes
    that triple ambiguous: matching frames neither revive nor settle the old
    binding, and the new invocation creates none.
  - Stop results separate a verified native reap from an auxiliary cleanup
    error. Lifecycle keeps the client open through the result, and runs a
    terminal drain-only request before closing whenever the executor then
    chooses disposal. A stop that keeps the instance runs an owner-scoped
    flush of the reaped incarnation while the client is attached. Paths
    that delete a previous instance before a replacement (Docker reconnect,
    the broker-backed branch, standalone reconnect) do not drain it. The
    authenticated inventory gains the producer ID and a `guarded_dispose`
    capability. On a supporting peer, every backend-owned disposal (terminal
    stop continuations, idle suspension, session deletion including
    retained-only owners, and replacement with `no-drain`) uses the guarded
    dispose endpoint with the expected producer and attempt ID. agentctl
    keeps a completion receipt until acknowledged, so a lost reply is
    resolved from it or from verified exact absence; a bare 404 is never
    proof. Death is recorded only from a disposal result naming the
    expected producer, verified absence, or an `abandoned` tombstone.
    A guarded 404, mismatch, or transport failure never falls back to the
    legacy DELETE. Only a positively identified older peer gets the legacy
    DELETE, and no death is recorded from it. Every stop, reap, drain, and
    dispose request carries an attempt ID and the expected producer, which
    the server checks before any side effect; an uncertain stop response
    keeps the `draining` fence while lifecycle seals or reads the attempt,
    and only 60 s of an unreachable or non-reporting peer, or a failed
    attempt on an unhealthy peer, reports `AgentStopFailed`. On `sealed`
    with a healthy exact owner, lifecycle issues a fresh guarded terminal
    stop that reaps and drains. The synchronous stop path
    clears `draining` only after exact cleanup succeeds. The same exact
    disposal covers standalone startup duplicate and orphan recovery,
    joint-failure cleanup, and the Kubernetes normal stop and attach
    rollback, with the producer threaded from candidate or create
    evidence. A `closing` stop result
    is completed by one bounded lifecycle waiter per exact owner, and
    agentctl owns the attempt independent of the request context. Lifecycle
    begins a reconnect by setting the producer's freshness boundary pending
    and aging its `running` rows, before received-prefix preflight.
    `DeleteSession` takes an exclusive deletion token that every
    other stop entry point honors, releases its cancel-in-flight mutex while
    the drain waits, and deletes only with the token-bound disposal result.
  - Reap covers every scope of the process incarnation: nonterminal
    bindings of scopes retired by an earlier handle reset, and any pending
    slot (terminal ones included) whose append has not committed, are kept
    until reap. A terminal slot is released only once its retirement is
    durably journaled. Reap retires nonterminal ones as `ended` and emits
    held terminals with their real outcome.
- Admission disposition: one inspection projector, called from live ingress
  (`prepareDurableAgentDeliveryEvent`) and from received-prefix recovery
  (`received_delivery_projection.go`), decides inside the delivery-write
  transaction whether an `InspectionOnly` event may apply, and reads the
  owner-settled fence for the event's producer there. A `ScopeRetirement`
  projection from the execution's own stream is authorized whatever the
  current native session is, only when its state is in the shared allowlist
  (`unknown`, `ended`, `completed`, `failed`, `interrupted`); `running`,
  `waiting`, and empty or unrecognized states are rejected. A stale stream
  owner and an unflagged event whose native session is not current are
  rejected. In legacy delivery
  (no durable journal) the same projector runs at the legacy callback and
  applies authorized events directly, with no effect or sweeper.
- Stream dispatch: `BackgroundWorkUpdated` events stop cancelling
  clarification watchdogs and recording foreground progress in
  `event_handlers_streaming.go`. This change is generic.
- Inspection transport: `InspectionOnly` events use the ordinary sequenced
  event path and the delivery journal. They have no submission owner, like
  `EventTypeMCPStartupWarning` in `deliverySubmissionIDForEvent`. The ordered
  writer never calls `waitForDeliveryCapacity` for them and appends each in
  its own `AppendBatch`, never mixed with foreground events, admitting it
  only under the projection design's capacity and size rules. On refusal,
  or on `ErrStreamFull` or `ErrJournalFull`, it hands the event back to the
  binding's pending slot and continues. A capacity generation counter,
  advanced by each successful `Journal.Acknowledge` and by
  `applyDeliveryCapacityLocked` freeing capacity, re-offers held slots; the
  arbiter re-checks it once after parking. An off-writer disk recheck,
  which never holds `diskCapacityMu` during I/O, republishes a headroom hint
  every 5 s while a slot is held for the physical check, and the arbiter
  revalidates admission on re-offer. One manager-lifetime append arbiter
  serves both the foreground writer and the manager-lifetime inspection
  and reap writer. Output is capped at
  64 KiB; the title keeps the full command. An event over the size ceiling
  is sent without output, with `OutputTruncated` set, and then with a
  UTF-8-safe title cut that ends in a visible truncation marker.
- Task store: add additive `adapter_revision`, `origin_submission_id`,
  `inspection_only`, and `owner_producer_id` (agentctl's UUID
  process-manager ID, carried on every journaled inspection observation)
  columns with idempotent SQLite and PostgreSQL migrations, plus an
  additive `fresh_epoch` field on persisted producer owner evidence.
  Inspection observations carry the attach epoch allocated at attach
  handoff; a stale nonterminal advances only `adapter_revision`, or
  inserts a missing row as `unknown`. Every observation effect records the
  session's `queue_incarnation_id`, and each applicator checks it against
  `task_sessions` in its write transaction (`FOR SHARE` on PostgreSQL),
  completing a mismatched effect as a no-op. Background-work notifications
  and list responses carry their `queue_incarnation_id`; the web store
  drops mismatched data, and on an in-place incarnation change clears that
  session's workload cache, readiness, selection, and pending reads, then
  fetches a new snapshot; `revision` stays
  the public projection revision and advances on every committed change,
  settlement and origin enrichment included. Inside `beginBackgroundWorkTx`,
  an observation with a positive adapter revision applies only when it
  exceeds `adapter_revision`; an equal one may only fill an unset origin; a
  lower one is dropped. A nonterminal observation never replaces a terminal
  row; a real outcome may replace `ended`; nothing replaces a real outcome.
  An observation with `OutputTruncated` and no output stores the flag set.
  Workload, run, and effect completion commit together, and only the
  committed projection is published. `sessionHasCancellableWork` ignores
  `inspection_only` rows. Settlement after a verified death is scoped to
  the dead producer, never the stream: its pending effects and the open
  rows whose `owner_producer_id` matches.
- Durable hand-off: authorized events get a `pending`
  `background_work.observation` effect, keyed by stream and sequence;
  rejected events get the same effect already `completed`. For these events
  the inbox projection, with its effect, commits before the lifecycle
  callback and before the ACK. Only `pending` effects are runnable. The live
  handler applies synchronously and completes the effect named by the
  callback payload's additive stream and sequence fields; a refusal leaves
  it pending without blocking the stream. Committing a pending effect also
  arms the sweeper, so a suppressed callback or failed bus publish still
  gets it applied.
- Retention: keep the generic `agent_delivery.event` receipt beside the
  observation effect. Normal and direct retention recognize a
  `background_work_updated` inbox event whose observation effect is
  `completed` and retire that effect with its inbox row.
- Sweeper: apply `pending` observation effects from retained payloads in
  stream-sequence order, and fill unresolved origins whose submission has
  settled. Run at backend start after startup settlement, when a pending
  effect commits, after every context reset ends, successful or not, and
  after any refused write (live path, origin fill, or sweep pass) with
  exponential backoff capped at 30 s. A trigger during a pass causes another
  pass. No live execution is needed. Honor the durable death fence at
  mutation time.
- Origin fill: when a submission settles with a `TerminalTurnID`, a
  following `beginBackgroundWorkTx` fills `origin_turn_id` on rows with that
  `origin_submission_id` and no origin. A row write with an unresolved
  origin re-reads the submission record in its own transaction.
- Settlement: settlement and OMP observation writes serialize on
  `beginBackgroundWorkTx`, a leaf lock never held across lifecycle or
  event-bus calls; publication follows commit. No projection takes the
  orchestrator's session lifecycle lock. After its negative runtime probe,
  settlement applies the dead producer's pending observation effects in
  bounded pages of at most 200, each committed before the next, storing
  nonterminal ones as `ended` and keeping real
  outcomes. Startup orphan settlement also discovers sessions with only
  pending observation effects, before the sweeper's start pass.
- Death fence: a verified-death decision first writes a durable completed
  `background_work.owner_settled` effect for the dead producer on each of
  its streams,
  in one transaction: begin, take the stream's delivery-write locks, take
  the background-work advisory lock through a new
  acquire-on-existing-transaction helper, write, commit.
  Every applicator (live callback, sweeper, a sweep in flight) reads it
  inside its own `beginBackgroundWorkTx`, which serializes with the fence
  write through the SQLite single writer or the PostgreSQL session advisory
  lock; admission reads it under the delivery-write lock. While it stands,
  nonterminal observations are stored as `ended`. Until the fence commits,
  an in-memory gate for the exact producer makes every applicator leave
  that producer's pending effects untouched, and the fence write retries
  with backoff capped at 30 s; at backend start the sweeper stays gated
  for producers not yet fenced or revalidated. Owners skipped at startup for
  pending remote recovery or an inconclusive probe are re-probed with the
  same backoff and revalidated on recovery resolution; positive liveness
  lifts the gate, verified loss installs the fence. A failed settlement transaction
  retries the same way, re-checking ownership and liveness each time.
  Verified death of a producer UUID is final: nothing removes its fence or
  cancels its settlement, and a positive probe may only lift an unresolved
  startup gate for the same decision generation. Each attach commits its
  boundary, and with it the durable last-known epoch, before any event of
  that attach is received into SQL; a refused write is retried under the
  same attachment. Every cumulative ACK route acknowledges only the SQL
  projected cursor. Every journal-to-SQL route admits inspection events
  with authenticated producer identity, and an event received by HTTP
  recovery replay or resumed-bootstrap receipt is historical, so its
  nonterminal observation is always stale. While the boundary is pending,
  every nonterminal effect in SQL is at or below that epoch or historical
  and applies at once as stale.
  Failed-but-live or unprobed executions are not settled.
- Serialize validation, state, and revision under one tracker mutex: frames,
  prompt open and close, token-checked grace expiry, and scope changes.
- Card routing: read raw `details.async` before the normalizer mutates call
  state. A `tool_call` makes a new invocation current for its raw call ID.
  - Frames whose triple is bound to an earlier invocation are job evidence
    only and are never forwarded, including before the current invocation's
    first async frame.
  - For the current invocation, forward bound frames until the card is
    terminal, and only while the prompt that launched the invocation is
    open. After the card is terminal, or once that prompt closes, every
    frame for a bound or retired job, including the terminal frame, is
    job-only and never forwarded.
  - The tracker evaluates every frame independently of card status.
  - Unbound frames on an unambiguous invocation follow the ordinary tool
    path while the launch prompt is open, except that a running frame that
    binds a job after card closure is job-only. An unbound terminal may still
    carry a zero-registration mixed batch's inline result. After the launch
    prompt closes, unbound frames are dropped from the tool path. On an
    ambiguous raw call ID, unbound frames follow today's path and create no row.
  - No card content is promised, and transcript identity is unchanged.
- Scope: (adapter incarnation ID, native ACP session ID). IDs are `omp:` plus
  a hash of (incarnation, native session ID, type, call ID, `jobId`). A
  same-handle resume keeps the scope. Lifecycle fills a missing origin from
  the submission record for `LaunchSubmissionID`, using a validated
  `TerminalTurnID` as positive evidence. It uses `LaunchPromptGeneration`
  only when the current counter epoch equals `LaunchCounterEpoch`.
  Otherwise the origin stays unset, with no card fallback, and the row
  stores `origin_submission_id` for the fill that follows the submission's
  settlement.
- Liveness:
  - Grace is per binding: each running binding's deadline is set at the
    prompt-close notification barrier and moved only by its own live
    evidence while no prompt is open. The deadline, checked under the
    tracker mutex, is authoritative; the scope token only fences stale
    callbacks.
  - On a context reset or replacement, reproject the final state of every
    old-scope binding at a new revision, stamped with the committed
    replacement session, following Cursor's pattern in
    `opencode_plugin_claims.go`. Retired bindings re-emit their terminal
    observation, and all others are emitted as `unknown`. These projections
    carry a `ScopeRetirement` flag. Unflagged old-session events stay
    rejected.
  - Exclude OMP bindings from the generic prompt-end sweep and from the
    OpenCode settle.
  - A backend-only restart is not death. Under the shared contract
    (`background-work.md`, AC-AGENTS-BACKGROUND-WORK-002.3), event-only rows
    become `unknown` on backend start or transport loss until fresh evidence
    from the same producer returns them to `running` or settles them.
    Verified producer death settles rows as `ended`.
- Titles from structured input with fallbacks. A task title is the shared
  agent name or the tool title, never a count.

## Out of scope

Delivery during a wait (task 03), `backgroundlaunch` registration, payload
stamping, and any new card-mutation path.

## Acceptance

1. Fixture replay, with each emission drained before the next frame:
   `bash-complete`, `bash-failed`, `job-cancelled`, `eval-auto-background`,
   `eval-failed`, `task-batch`, and `cancel-then-prompt` each yield exactly
   one `running`
   and one real terminal observation per job, with the mapped state,
   snapshot output (including the eval marker and failure text), and
   strictly increasing revisions. `cancel-wait` is
   replayed in a named variant, `cancel-wait-grace`, that advances the
   tracker clock past `ompJobPromptGrace` between the cancelled prompt and
   the next one. It yields `running`, then a grace-driven `unknown`, and no
   terminal, because its job ends with no prompt open; a timing-faithful
   replay may end with no `unknown`. `task-mixed` follows its recorded order. With
   the drainer blocked while `running` and terminal coalesce, one final row
   persists with the original launch association. After the card is
   terminal, no frame for its job is forwarded as a tool update. A real
   terminal job frame, arriving while a later prompt's clarification
   watchdog is armed, settles the workload, emits no tool update, and leaves
   the watchdog armed.
2. Fencing holds:
   - A terminal-first frame without an unambiguous live invocation creates
     nothing. `bash-complete` frames reordered so the terminal precedes the
     launch result, as a gated `tool_result` hook allows, yield one settled
     row once the launch arrives, including when that early terminal already
     made the card terminal. Byte-identical progress and result updates
     after the held terminal do not clear it; it is dropped, with no row,
     only when the raw call ID becomes ambiguous or the scope ends.
   - Late `running` and terminal frames after retirement change nothing.
   - Within one scope, a task launch that reuses a retired bash `jobId` gets
     its own row.
   - Launch A, then a `tool_call` B on the same raw call ID, then a late
     terminal A before B's first async frame, then B's launch and terminal B:
     A is ambiguous from B's `tool_call` on, so the late terminal does not
     settle it, and B creates no row. A goes `unknown` through grace and
     `ended` at reap. No tool update is forwarded, and B's tool events and
     persisted transcript are the same as with no late A.
   - Ambiguity variants:
     - A's launch was missed during a load, B starts on A's raw call ID, and
       A sends a `running` or terminal frame before B's first async frame. No
       binding or row forms, B's origin is untouched, and the frames follow
       today's tool path. The same holds when A appeared only in replay, with
       no live start, and when replay repeats an already-bound triple.
     - A zero-registration mixed batch sends `async.failed` before the inline
       child and again with its result. Only the frame with a structured
       inline result reaches an already closed card; no row is created.
       Duplicate or indistinguishable failure frames stay off the card.
   - Cancel A, then start B, then the first `running` for A's job arrives
     during B: the row's origin is A's turn, or unset, never B's. With A's
     cancel response withheld, A's first `tool_call` delivered after B
     acquires the gate binds with its origin unset, never B's. A abandoned
     locally, A's wire response arriving late, then B completing: a fresh
     launch in C gets C's origin.
   - Terminal-first overflow: more than 256 held terminal payloads on one
     connection discard the oldest; a later valid launch for that triple
     creates a `running` row that goes `unknown` through grace, with no
     synthesized terminal.

     All of these are driven through lifecycle and the persisted transcript.
   - `load-replay` frames create, mutate, and rebind nothing, including replay
     of an already-bound triple. In a resume-to-load fallback with a delayed
     worker, queued live resume frames are still observed. In a load-to-live
     transition, a delayed replay frame changes nothing. After a same-handle
     load times out locally, replay that the peer sends after the caller
     returned changes nothing, including when an unrelated RPC is answered
     between two replay frames. A prompt requested during a restore waits for
     the gate, and its first live update after the flip is observed as live.
     A restore requested while a prompt is open waits for its response. After
     a withheld cancel acknowledgement, a same-handle restore is rejected,
     and a terminal job frame from the still-open remote prompt is still
     observed live. Through both real agentctl WS restore handlers, with an
     MCP request held and the previous prompt boundary withheld, the
     refused restore leaves the MCP request intact: no
     `mcpBackendClient.Reset()` and no attachment attempt.
   - Cancel, then grace to `unknown`, then a later prompt with a fresh
     `running` frame returns the same row to `running`, and a terminal frame
     then settles it.
   - Cancel during a bound pre-return task update, with no raw-ID reuse:
     prompt A launches a mixed task that reports `running`, A is cancelled
     before the invocation result, and the card stays open. A later job
     frame arriving during prompt B is inspection-only: it is not forwarded
     as a tool update and does not cancel B's clarification watchdog.
   - Truncation is flagged both from OMP's structured detail and from the
     local cap, each independently.
   - The same `jobId` after a restart creates a distinct row.
   - Grace expiry yields `unknown` and allows later settlement, and a prompt
     inside the grace keeps jobs `running`. With two jobs, A settling at the
     prompt-close boundary does not stop B from becoming `unknown` on
     schedule. A task child aborted before its permit, with no terminal frame
     or wake while the prompt is open, goes `unknown` through grace; no
     terminal or wake is synthesized. A prompt abandoned after its cancel
     join timeout, then grace expiry, then a first `running` frame from that
     prompt with no response or further traffic: the row returns to
     `unknown` after grace, never staying `running`.
   - The task terminal status text, and inline-child text in a mixed batch,
     are never stored as task output.
   - A delayed pre-expiry HTTP snapshot does not bring back the running chip.
     This is tested in `use-background-work-race.test.ts` with the revisions
     the tracker produces. If that test fails, the fix belongs in the existing
     revision guard, not in an OMP branch.
3. Integration through lifecycle into the SQLite task store:
   - The origin turn comes from `LaunchSubmissionID`, or from
     `LaunchPromptGeneration` within the same counter epoch. A reset that
     withheld the launch observation still yields a repaired row with the
     right call and turn. Repair after the generation was evicted, with a
     reused raw ID, leaves the origin unset. Retained remote recovery with the
     same `AgentExecutionID`, a missing launch origin, and a reused generation
     resolves through the submission or stays unset, and never takes the
     later turn. On a rebuilt execution, launch and terminal observations that
     arrive before the originating submission settles leave the origin unset;
     after settlement the origin appears with no further OMP frame.
   - Launch and settlement observations travel on the real negotiated durable
     stream, and ordinary text and completion that arrive after them still
     deliver.
   - Store ordering: with `unknown@2` committed, a stalled older write and an
     out-of-order delivery of `running@1` leave both SQLite and the browser on
     `unknown@2`.
   - Acknowledged but uncommitted: the backend dies after the inbox
     projection and ACK and before the workload commits, once on the
     reset-buffer path and once on a task-store refusal. After restart, the
     sweeper's start pass commits the row from the pending effect. The same
     holds when agentctl is verified torn down before the restart: a held
     real `completed@2` is stored as `completed`, not `ended`.
   - Origin: a submission that settles before, and separately after, its
     unresolved row is written still yields the origin. A crash between
     settlement and the fill is repaired by the sweeper's start pass, and a
     refused fill with no later provider traffic is repaired by the
     sweeper's backoff pass without a restart. A refused write inside a
     sweep pass re-arms the sweeper.
   - Admission disposition: after A to B, an unflagged `running` for A is
     received; a sweep and, separately, a backend restart run between the
     inbox projection and the callback. The effect was `completed` at
     admission, so nothing applies it. A stale stream owner's event is
     likewise a completed no-op.
   - SQLite writer sharing: an inspection transaction holding the single
     writer delays a following transcript write only for that transaction's
     duration; a refused inspection write never blocks the stream, and B's
     text and completion still deliver.
   - A terminal-only task-store refusal, then storage recovery: the sweeper's
     backoff pass commits the terminal row, and a fresh viewer read shows it
     without a reset or a second provider terminal.
   - A pending `running@1` effect, then verified process death and
     settlement: the row is `ended`, never `running`. The same holds when
     the session has only that pending effect and no row at backend start,
     and when an inspection event is admitted right after settlement's scan.
     A failed reset with a live probe settles nothing, and a buffered
     `unknown` retirement stays `unknown`.
   - Revisions: `running@1`, then store-side settlement to `ended`, then a
     delayed real `completed@2` stores `completed`. A later `unknown` never
     replaces it. An origin fill advances the public revision, and a slower
     HTTP read without the origin does not replace the enriched row in the
     browser.
   - A held `running@1` for scope A applied after A to B commits and before
     the retirement: the row ends retired once the pending retirement
     applies, with no further provider frame.
   - The real orchestrator reset path with `MemoryEventBus` and a buffered
     retirement completes without deadlock, and the retirement commits.
   - Reset failure after the retirement was buffered, with prompt admission
     staying closed: a forced runtime-config restoration failure after
     native replacement, and a withheld reset reply after the adapter
     committed. In both, the old rows end retired through the sweeper.
   - Subprocess end within one `AgentExecution`, once through a context-reset
     fallback restart and once through a spontaneous exit reaped before
     `finishPreviousLifecycle` starts a replacement: the predecessor
     incarnation's rows become final only after verified reap, including a
     failed reap followed by a verified one with the backend detached. A
     predecessor terminal held in a pending slot is stored with its real
     outcome; a still-running predecessor becomes `ended`. The successor's
     first row stays `running`, and a delayed predecessor observation changes
     nothing. With agentctl retained and the replacement failing before any
     new adapter writer opens, the final projections are still delivered.
   - Ingress cutoff: with `updatesCh` full, a journal append blocked, and a
     `completed` queued behind a text frame, a connected Stop starts, and
     separately a spontaneous child reap. The queued terminal is reduced by
     the teardown reducer, and the item blocked in `sendUpdate` was
     reduced before its send. Both are stored with their real outcome, not
     `ended`, within the teardown deadline. With a barrier between dequeue
     and inspection reduction, once for a launch `tool_call` and once for a
     terminal, through Stop and through a spontaneous reap: the teardown
     reducer waits for the claim, the launch is reduced before the later
     `running` and `completed`, and the terminal is reduced exactly once
     before the freeze.
   - Teardown drain with a held terminal retirement, the peer connected,
     and the stream writer paused between wake and replay: once through
     `StopAgentWithReason` on a real negotiated stream, and once through
     direct instance deletion with the OMP subprocess still alive on entry.
     The terminal and the reap's final projections reach the rows before
     any connection closes. On the backend path, an ACK that must free
     capacity before the stop RPC returns runs, and so does the final
     target ACK. A capacity refusal during the drain is retried as ACKs free
     space within the deadline, and an observation produced after the cutoff
     is not part of the flush. With the backend disconnected, teardown
     proceeds after the 5 s deadline. With a bbolt transaction blocked in
     flight at the deadline, teardown reports the retryable `closing` state
     and neither releases the journal nor reports verified disposal until
     that transaction returns. Run that blocked case through both an
     ordinary and a forced Docker stop: lifecycle does not record
     `AgentStopFailed`, the container is not torn down or sent SIGKILL, the
     owner's `draining` fence and execution record stay, and a retried stop
     joins the same attempt. With no second stop request, the bounded
     waiter completes the stop when the transaction returns, and past the
     60 s hard limit the destructive fallback runs; ownership is released
     only after exact-target cleanup succeeds, and a failed runtime cleanup
     is retried with no successor admitted in between. A blocked retained
     flush on a plain Docker Stop, released after the deadline, leaves the
     container, the instance, and its journal for a Resume that succeeds.
     An append blocked beyond 60 s on a retained flush, with inventory
     reachable: the attempt becomes `retained` with `journal_io_stalled`,
     and `draining` clears. With a bbolt remap held, several real Resumes,
     through the requested-ID Docker path, the predecessor-candidate path,
     the broker path, and autonomous Remote Docker recovery after a backend
     restart with the retained attempt already resolved, each return typed
     retryable `retained storage busy` at candidate selection, including on
     a refreshed inventory entry. None makes a status or delivery probe,
     reads the journal on the server, starts a child, or disposes of
     anything, and recovery retries the same candidate. The same holds with
     a backend restart across the 60 s boundary, which keeps the persisted
     deadline. Once the I/O returns, with no second Stop, on a finite
     journal whose backlog needs an ACK before the next held slot fits: a
     same-producer Resume attaches with the slots parked, replay and its
     ACK free space, and the held slots are appended and delivered. The
     broker and predecessor paths instead replace the producer, and its
     parked slots end under the replacement-deletion loss limit.
   - Retained flush on a finite journal: a plain Docker Stop commits final
     projections up to the inspection occupancy cap and misses the final
     ACK at the deadline. Projections over the cap stay parked, and on a
     same-producer Resume no more than the bounded inspection prefix
     replays ahead of the first foreground event.
   - `DeleteSession` with a stalled append: deletion returns retryable
     incomplete and releases its token, the caller's request exits, the
     waiter finishes exact disposal, and a fresh deletion deletes with that
     receipt. No token is stranded and no other incarnation is deleted.
   - `DeleteSession` authorization: A is replaced by B between
     authorization and the deletion claim, for an authenticated caller who
     cannot access B. The claim's revalidation aborts, and B is not
     stopped or deleted.
   - Agentctl idle reaper with its scan paused, A removed, and B published
     at the same ID: B is not torn down. With a barrier between the final
     idle recheck and the admission fence, a request that registers first
     skips the reap, and a request that arrives after the fence is
     rejected before its handler starts.
   - A direct control DELETE on a shared helper with no lifecycle waiter
     ends at agentctl's own 60 s limit: the instance becomes an `abandoned`
     tombstone naming its producer and journal. A same-journal standalone
     Resume then gets the retryable `journal held` error, not a Create lock
     timeout. After the I/O returns, and separately after a helper restart,
     the tombstone is gone and Resume succeeds.
   - Task ID collision: with a live bash `bg_1`, a task named `bg_1` whose
     adopted speculative child already reported progress yields
     `running/bg_1`, then `running/bg_1-2`, then a terminal for `bg_1-2`.
     One task row results, and it settles.
   - Received-prefix recovery (`delivery_stream_preflight.go`): an authorized
     inspection event recovered on this path gets a `pending` effect and
     applies; an old-handle event gets a completed no-op.
   - Callback skipped after the effect commits (a retired startup attempt,
     and separately a failed bus publish): the sweeper applies the effect
     without a restart or further traffic.
   - Startup settlement refused once, then a healthy sweep with no provider
     traffic: the pending-only `running@1` is never stored as `running`; the
     retried settlement stores `ended`. Lock order, on SQLite and PostgreSQL:
     the fence write is one transaction that takes the delivery-write locks
     and then the background-work advisory lock through the new
     acquire-on-existing-transaction helper. A fence write that starts
     while a sweep holds its transaction blocks until the sweep commits,
     then commits, and settlement ends the row; a sweep that starts after
     the fence commits stores `ended`. A refused fence write leaves
     the owner gated, so a healthy sweep before the retried fence commits
     changes nothing for it. A live callback delayed past the fence write,
     once before settlement and once after a refused settlement, stores
     `ended`, never `running`. A positive inventory response for A is held,
     A's exact disposal is verified, its fence commits, and its first
     settlement transaction is refused. Releasing the held positive
     response neither removes the fence nor cancels settlement, and a
     pending-only observation creates no open row for A.
   - Attach barrier, two schedules. First, the boundary write for attach E
     is held, then refused, while the sole `running` refresh in E arrives.
     Nothing from E is received into SQL or acknowledged; the write is
     retried under the same attachment, and when it commits, the refresh
     is received fresh and the row revives with no further frame. Second,
     the attachment is lost during the refusal and a new attach installs
     E+1: `running@E` is stale, and only a fresh frame in E+1 revives the
     row. A superseded attach's late boundary commit changes nothing. With
     the boundary refused and the backend then crashing, with the helper
     retained: before recovery, neither the SQL projected cursor nor any
     outbound HTTP ACK crosses the refused live receipt. After startup HTTP
     replay, the cursor and the recovered-replay ACK may cross that
     sequence: its effect completes as stale and historical, K is
     unchanged, and it does not pin retention. With a
     live retained helper and no reattach after a backend restart, an
     ACKed first launch whose workload write was refused is inserted as
     `unknown` by the sweeper and does not pin the retention prefix.
   - Admission failure: only the inspection effect's insertion fails once,
     once with an active submission and once between turns with none.
     Separately, during received-prefix preflight with none: the fixture
     seeds a real SQL receipt and a historical peer checkpoint that has
     already pruned that sequence (as `delivery_stream_preflight_test.go`
     does), and the failpoint fires before the stream dial. And separately
     through real HTTP recovery replay (`ReplayRecoveredDelivery`), followed
     by a foreground terminal, with the startup stop path not taken. In
     each, there is no early ACK, lifecycle retries the same owner with no
     user action, exactly one inspection effect exists, and the foreground
     completion behind it is delivered.
   - HTTP recovery epoch: the old backend dies before committing attach E
     with a frame stamped E already journaled. Startup HTTP replay receives
     it as historical: a `running` is stale, not fresh, and a later live
     frame under a committed attach revives the row.
   - Replay without a live execution, through the real replay-only and
     detached-journal recovery paths, with a still-live retained instance:
     an ordinary terminal whose native handle matches the owner's persisted
     ACP session applies with the journaled producer ID; a wrong handle is a
     completed no-op; the ACK follows projection.
   - Legacy delivery (no durable journal): an authorized observation applies
     through the legacy callback, an old-handle one is rejected, and a
     refused write is not retried. A verified reap with no successor
     delivers its retirements through the legacy forwarding path and ends
     the rows.
   - A disconnect after the reset reply and before the retirement observation
     is delivered: after reconnect, journal replay settles the old row with no
     further provider frame.
   - Reset A to B with A's retirement held, then B to C: the retirement
     released during the second reset's drains, and separately after it,
     ends A's rows. An unflagged A frame and a flagged `running` are rejected.
   - In-process reset A to B leaves A's rows `unknown`; a verified reap then
     ends both A's and B's rows, and a successor scope C started afterwards is
     untouched.
   - Replacement deletion through the real control endpoint, through Docker
     reconnect with the fallback forced, the broker-backed branch with the
     old instance live, and standalone reconnect with a retained owner. The
     guarded dispose request carries `no-drain` and the expected producer,
     and the server skips the drain wait, while ordinary direct deletion
     through the legacy endpoint still drains. With a final terminal
     projection held and the Stop-time flush prevented, the old producer's
     rows become `ended` through producer-scoped settlement, and the
     successor's rows are untouched. With the flush completed at Stop, the
     real outcome persists. A never-started instance is deleted the same
     way; it owns no projection. With the instance ID reused by B before the
     request, the server refuses and B is not stopped. With a lost response,
     death is recorded only from verified absence. A guarded 404, and
     separately a mismatch, with B present sends no legacy request and
     records no death. Against a positively identified older peer,
     replacement uses today's legacy DELETE and records no death from its
     response.
   - Exact disposal on non-replacement paths: a terminal stop continuation
     and `DeleteSession` with a retained-only owner, each once with the
     dispose reply lost and once with A's ID reused by B. The lost reply is
     resolved from the receipt; the reused ID disposes of nothing and stops
     no B; a bare 404 never satisfies the deletion token. The same lost-reply
     and reused-ID cases run at standalone startup duplicate and orphan
     recovery, standalone joint-failure cleanup, and the Kubernetes normal
     stop and attach rollback.
   - Uncertain stop response: with a journal append blocked and inventory
     reachable, the stop response is dropped. Lifecycle keeps `draining`,
     finds the attempt `closing` by ID, and the executor neither leaves the
     retained path nor forces removal. With the stop request held and the
     seal overtaking it, the seal records `sealed` and the late stop is
     refused with no side effect. With a held terminal on a healthy
     exact owner, lifecycle then issues a fresh guarded terminal stop that
     reaps and drains, and the terminal is delivered before disposal; the
     executor does not take its destructive path. A reachable peer that
     cannot report attempts stays uncertain until the 60 s limit.
   - Producer guard: the instance's port and credential are reused by B
     before A's first stop arrives. The stop, reap, drain, and seal are
     refused with B untouched. With B served by an older listener that
     implements legacy `/api/v1/stop`, the guarded route answers 404 and the
     legacy handler is never called. A child-only stop for an old child
     generation does not touch a newer child under the same producer. With
     a barrier between the generation check and teardown, a racing Start
     cannot publish B inside the claim, so B is never stopped or repaired.
   - Backend restart with A's first stop request held before admission,
     and separately with A's attempt in `closing`: the new backend restores
     `draining` from the persisted attempt before reconnect, adoption, or
     Resume admits work, and resolves the same attempt by reading or
     sealing it.
   - Synchronous stop: after a successful drain, `StopInstance` is blocked
     and then fails. No prompt or replacement enters before the retry
     succeeds, and `draining` clears only then.
   - Reap barrier: A's terminal is refused by capacity through a reset A to
     B, with A's retirement still parked. At reap, the terminal still
     emerges with its real outcome, and the slot is released only after
     the append commits.
   - A plain Docker Stop with a verified reap, a pending terminal
     projection, and an auxiliary cleanup error that makes the executor
     dispose: the terminal is drained and acknowledged before the client
     closes.
   - Grace per binding: with A's late `running` updates repeating after a
     local cancel abandonment and B silent, B goes `unknown` on schedule. An
     old expiry that reaches the tracker mutex after A's fresh evidence
     does not age A.
   - Exact-triple collision: task A registers `bg_1-2`, finishes with no
     subscriber, and keeps an `unknown` row; task B gets job ID `bg_1-2` on
     the same raw call ID. B's frames neither revive nor settle A, and B
     creates no row. A still ends at reap.
   - Logical pressure boundary, on both the stream limit and the journal
     limit: inspection at its cap and foreground just below its guard; a
     maximum nonterminal foreground batch still appends without waiting for
     an ACK, as it does without inspection. A second nonterminal batch
     already queued after the guard, with the ACK withheld, may be refused.
     Through the real forwarder and ordered writer, with a terminal behind
     that refused batch, including in a mixed batch, the terminal commits
     with no ACK: the delivery-failure drain discards the cancelled
     submission's nonterminal tail and the terminal appends alone. A
     maximal encoded terminal still commits at both finite limits with
     inspection at its cap and the ACK withheld.
   - Retirement allowlist: flagged `waiting`, empty, and unrecognized states
     from a superseded handle are rejected no-ops at admission, legacy
     ingress, and both reset drains, as `running` is.
   - Physical headroom margin, production no-logical-limit configuration:
     ordinary inspection appends succeed with the default 16 MiB bbolt
     allocation step, including two consecutive appends across a growth
     boundary with a populated tree and freelist. With free space inside
     the 64 MiB margin, appends wait in their slots; after an ACK with
     compaction skipped, they keep waiting only while the margin is short,
     and are delivered by the 5 s recheck once headroom returns.
   - Idle explicit cancel with only an OMP `running` or `unknown` row left:
     the cancel RPC result, transcript, and queue behavior are identical to
     a session without the row.
   - Owner-scoped settlement: producers A and B share the same delivery
     stream and harness generation (resume or Docker replacement). A is
     fenced, its settlement pass is refused and separately interrupted, and
     B starts before the retry with both pending and committed work. The
     retry ends only A's rows and effects. B's running observations are not
     stored as `ended`, and B's work is untouched. Producer-qualified death:
     with live B and A's fence never installed, startup still classifies
     and settles A, and B's liveness does not lift A's gate. A retained
     helper whose child stopped is not treated as a dead producer.
   - Reset burst with the ordered writer paused: inspection offers queue
     outside `updatesCh`, and a following foreground completion is journaled
     first. With one inspection append already in flight and more offers
     queued, a foreground completion that arrives waits for that one append
     only. On reconnect after an already-committed inspection burst, the
     completion is delivered after those records, behind no more than the
     inspection budget.
   - Task title for a mixed batch of one inline and one detached item: the
     row title is the shared agent name or the tool title, with no count,
     and exactly one row exists.
   - Standalone idle suspension with a held terminal and an ACK needed
     before the client closes: the terminal is drained and acknowledged
     before close; a retained helper takes the nonterminal path.
   - Force deletion with the OMP subprocess alive and a healthy peer: the
     observation generated by verified reap is acknowledged before the client
     closes, and `DeleteInstance` opens no second drain window. Run through
     `DeleteSession` on the real stream, with a held retirement: deletion
     takes its token, releases the cancel-in-flight mutex while the drain
     waits, and deletes with the token-bound disposal result. A concurrent
     reset, and a competing task or plain Docker stop, are refused by the
     token. A forced `NotFound` without the disposal result aborts and leaves
     the session intact. After a failed stop, the token is cleared and a
     retry succeeds. A never-started session gets a verified no-owner
     result and deletes without a drain; a retained helper found at claim
     time is captured as an owner. A healthy retained-only owner without an
     attached, admitted stream goes through `DeleteSession` on the
     disconnected-teardown path and deletes only with the token-bound
     disposal result.
   - Shared arbiter: after a successor subprocess starts, an ACK releases
     predecessor reap slots while a predecessor append is blocked and a
     successor completion is already queued; the completion waits for at
     most that one append. With the disk sampler blocked and no inspection
     append in flight, a foreground append does not wait on the sampler.
     Through the real durable cancel endpoint, with one inspection append
     blocked and more inspection offers ready, the cancel's transition and
     terminal commit as one foreground transaction after at most that one
     append, ahead of the ready offers.
   - An empty finite journal and a record that fits the nominal half-limit
     but not the effective ceiling: it is trimmed to fit and delivered.
   - Inspection budget, once with the production journal configuration (no
     logical limit) and once with a finite limit held at its boundary, with
     the backend detached, pending inspection updates, and a reset that
     reprojects every historical binding: foreground text and completion
     still journal, and inspection updates are held rather than awaited.
     With ACK as the only action after a hold, the held terminal is
     delivered, including when the ACK lands between refusal and parking. An
     event over the size limit is delivered without output, and a command
     longer than the remaining limit arrives with a visible truncation
     marker. The checks use the real `MaxEventBytes`, the outer base64
     record, and a reduced replay limit with an actual append and a
     first-item replay after reconnect. When an inspection event cannot fit
     but a foreground terminal can, the terminal journals alone. With the
     production no-logical-limit configuration, an inspection event that
     fits the fixed inspection occupancy cap but fails only the physical
     headroom margin is held and delivered by the 5 s disk re-check once
     headroom returns, with no ACK or new traffic. Separately, an event
     blocked by the occupancy cap stays parked when headroom returns, and
     is delivered only after an ACK frees occupancy.
   - An event whose output the size fallback omitted reads back from the
     row with `OutputTruncated` set, on desktop and phone details.
   - Terminal intent and force: a force stop that starts connected to a
     healthy peer drains a held terminal before the client closes. A
     subprocess-only restart triggers no instance-wide cutoff, and the
     successor's observations still flow.
   - Logical budget with a finite limit: a nonterminal near-limit foreground
     append, a mixed-size foreground batch, and a foreground admission
     through `journal/pressure.go` all succeed with inspection occupancy at
     its budget.
   - Recovery after an inconclusive startup probe: a pending-only
     observation is applied once remote recovery resolves the owner as
     live, with no new OMP frame; verified loss instead fences and ends it.
   - Settlement backlog larger than one page, interrupted between pages:
     the retry resumes from the committed pages and finishes.
   - With `features.agentBackgroundWork` off, a same-handle restore after an
     unacknowledged cancel behaves as today.
   - Migration and serialization on both SQLite and PostgreSQL: an old-schema
     database upgrades idempotently, and concurrent settlement and observation
     writes serialize.
   - Retention on both SQLite and PostgreSQL: an observation effect goes
     pending, then completed, and its inbox row is pruned and retired with
     ordinary events on both sides; a pending one holds the prefix.
   - A terminal observation for a job launched in prompt A, delivered while
     cancellation of prompt B is in progress, settles the row.
   - On the real different-ID reset path, OMP rows become `unknown`, including
     when grace fires while `session/new` is blocked.
   - The retirement projections are in tracker slots before `newSession`
     returns. On a connected reset with the writer held across the reset
     reply, they apply after lifecycle commits, through normal ingress; when
     they arrive early, the buffer or the sweeper applies them, with the
     sweeper allowed to run while the reset reply is held. Both persist in
     terminal and `unknown` states.
   - An old terminal observation held until the reset starts, and separately
     until after the final drain, still leaves the row terminal. In both, no
     old row stays `running` and no successor row changes.
   - A late old-session delivery after the final drain is rejected, and an
     observation created under the old handle and injected after the final
     drain changes nothing.
   - The existing stale-monitor test and the Claude, Cursor, and OpenCode
     reset results are unchanged.
   - Verified process death yields `ended`. A backend-only restart with a
     retained helper and no fresh evidence from the same producer makes the
     rows `unknown`, not `ended`; a later observation from that producer
     returns a row to `running` or settles it.
   - Freshness, through a backend restart and separately a same-producer
     reconnect: a committed `running@1` goes `unknown`, and a never-applied
     pre-disconnect `running@2` replayed by the sweeper advances
     `adapter_revision` but leaves the row `unknown`. A pre-disconnect
     terminal still settles. A tracker still locally `running` emits a
     refresh on its first `running` frame after reattach, which returns the
     row to `running`. A pending-only first launch, with no row, is
     inserted as `unknown` after a restart, after a reconnect, and when its
     first append lands after the attach handshake. A new handshake and
     replay run while the old attachment's detach is blocked: the
     pre-loss `running` stays stale, and a fresh provider frame afterwards
     returns the row to `running`. A received-prefix recovery runs while
     the old disconnect is blocked: the recovered old-epoch `running`
     stays stale, the late old disconnect changes nothing, and only a
     post-handoff frame revives the row.
   - Session reuse, on SQLite and PostgreSQL, through production creation:
     with an observation effect pending, the session is deleted, and
     creating B with the same textual ID is refused until retirement
     cleanup finishes, then succeeds. An applicator paused after capturing
     A's effect and before its mutation is then released: it completes as
     a no-op, and B gets no row, including for a death-fenced producer's
     `ended` or real outcome. The mismatched-incarnation branch is also
     tested directly with a synthetic repository fixture.
   - List reads bind the incarnation: B replaces A between authorization
     and the row read, and separately between the row read and response
     construction. Neither returns A's rows labeled as B's or B's rows to an
     A-authorized request; an empty list carries its incarnation too. The
     same swap barriers on workload detail over HTTP and over WS return no
     B workload to an A-authorized read.
   - Browser: with a publish blocked after commit, the session is deleted
     and its ID reused; the released snapshot adds no row in the browser
     store. Without a removal event or a remount, B hydrates over A at the
     same ID while A's list response is held and an early B notification
     arrives before hydration: A's rows are cleared, the held A response is
     dropped, the early notification is dropped, and a new B snapshot is
     fetched.
   - Server fan-out: an authenticated WebSocket authorized only for B, with
     A's publish delayed past the ID reuse, receives no A frame, including
     through a focus-only registration. After B hydrates over A on the same
     socket with another subscription ref outstanding, the membership is
     refreshed with B's incarnation, B's snapshot is fetched after the
     subscribe ACK, and a later B update is received. With separate
     barriers for A's denial, B's refresh ACK, and A's eviction, the
     released A eviction removes only A's registration, and B still
     receives later updates.
   - Delivery-time authorization: a socket keeps a lingering A
     subscription, and separately a focus-only A registration. It loses
     access to A, B takes the ID, and the socket gains access to B, with
     B's refreshed registration deliberately not yet present. A's delayed
     event is then released and is not sent. With the socket writer
     blocked and A's observation already enqueued, A's access is revoked,
     the ID is reused, and B refreshes: no A frame goes over the wire, and B
     still receives later updates. With a barrier after a successful
     recheck but before send admission, an invalidation that wins sends no
     A bytes. Real workspace member removal, with the writer paused after
     its last allow result and before send admission, and with no ID reuse
     or subscription refresh: the frame is dropped and no A bytes are sent.
     With a blocked socket: a frame admitted before the revocation finishes
     writing afterwards, and the member removal commits without waiting on
     that socket's I/O; a frame not yet admitted when the removal commits is
     dropped.
   - Ordered membership: with A's focus held in the ordered path, B's focus
     from the same socket cannot overtake it. Separately, a stale
     generation-qualified A focus and A unfocus sent after B registers, and
     a delayed eviction released from the fan-out path, all leave B's
     registration intact, and B receives later updates during subscription
     churn.
   - Live output for a non-OMP adapter through `session.background_work.output`
     is unchanged by the cutover.
   - A workload-only observation through the real stream dispatcher, with an
     armed clarification watchdog, updates the row and leaves the fallback
     armed.
   - Accounting and session state are unchanged.
   - Persisted transcript rows match today's behavior for the same frames,
     except that post-launch job frames no longer reach the card.

## Verification

From the Kandev root:

~~~bash
(cd apps/backend && go test -trimpath -race ./internal/agentctl/server/adapter/transport/acp -run 'Test(OMP|CursorShellWatchNativeResetRetiresRunningBinding|OpenCodePluginClaimsAreClearedOnSessionTransition)' -count=1)
(cd apps/backend && go test -trimpath -race ./internal/agent/runtime/lifecycle -run 'Test(OMPBackground|ContextReset|FinishContextResetReturnsEventsBufferedDuringFinalization|Manager_ResetAgentContext_ReappliesSessionRuntimeConfig|Manager_ResetAgentContext_DelayedProviderSessionIsFenced)' -count=1)
(cd apps/backend && go test -trimpath -race ./internal/orchestrator ./internal/task/service ./internal/task/repository/sqlite ./internal/task/handlers ./internal/gateway/websocket ./internal/agentctl/server/process ./internal/agentctl/server/api ./internal/agentctl/server/instance ./internal/agentctl/journal ./internal/agent/runtime/agentctl -run 'Test(OMPBackground|BackgroundWork|ClarificationWatchdog|HandleAgentStreamEvent_CancelsClarificationWatchdogs|DeliverySubmission|DeliveryRetention|InspectionOnly|IdleReaper)' -count=1)
# With KANDEV_TEST_POSTGRES_DSN set (CI's postgres-boot job sets it); the new
# cases must report PASS, not SKIP.
(cd apps/backend && go test -trimpath -race ./internal/task/repository/sqlite -run 'TestPostgres(BackgroundWork|BackgroundSettlement|OMPBackground)' -count=1 -v)
# Persistence gates (apps/backend/AGENTS.md); run conformance with and
# without KANDEV_TEST_POSTGRES_DSN.
(cd apps/backend && go run ./cmd/sqlguard ./internal)
(cd apps/backend && go test -trimpath -race ./internal/persistence/storeconformance -count=1)
(cd apps/web && pnpm exec vitest run hooks/domains/session/use-background-work-race.test.ts lib/state/slices/session-runtime/background-work-state.test.ts lib/state/slices/session lib/ws)
make -C apps/backend lint
git diff --check
~~~

Use TDD with `TestOMPJobTrackerReplay`, `TestOMPJobCardRouting`,
`TestOMPJobScopeFencing`, `TestOMPJobPromptGrace`,
`TestOMPBackgroundContextReset`, and `TestOMPBackgroundTaskRowEndToEnd`.

## Files likely touched

- New `acp/omp_background.go` and `acp/omp_background_test.go`.
- `acp/adapter_tools.go` (tracker tap and post-terminal `in_progress`
  suppression).
- `acp/adapter_prompt.go` (prompt open and close hooks, barrier, sweep
  exclusion).
- `acp/adapter.go` and `acp/adapter_updates.go` (incarnation, native session
  attribution, and the load guard).
- `internal/agent/runtime/lifecycle/execution_context_reset.go` and its tests.
- An orchestrator or task-service integration test.
- The schema history change updates the explicit-tag upgrade fixture and
  manifest under
  `internal/persistence/storeconformance/testdata/upgrades/` (this work
  order owns them).

## Dependencies

Task 01 fixtures.

## Risks

- The recorder must keep the stored origin when a later observation carries
  none. Assert this; do not add an OMP branch.
- If the context-reset filter is widened to shell, it must not change other
  adapters' results. The integration test asserts their existing outcomes.

## Parallelism

sequential

## Results

Implementation is in place through teardown and incarnation-scoped delivery.
The live Docker Engine teardown matrix remains unverified, and work order
01 is blocked on recorded OMP fixtures. Adapter tests use synthetic
frames based on the OMP 19.0.0 shapes in `protocol-evidence.md`.

Done:

- Generic stream dispatch (`orchestrator/event_handlers_streaming.go`):
  `BackgroundWorkUpdated` no longer cancels clarification watchdogs, on
  either the owned or the outside-identity path, and no longer feeds
  continuation-activity evidence. `TestBackgroundWorkUpdatedLeavesClarificationWatchdogArmed`
  records the row, keeps the watchdog armed, and has a `session_mode`
  positive control.
- Additive observation fields on `streams.WorkloadRunObservation`:
  `InspectionOnly`, `RequiresCurrentNativeSession`, `NativeSessionID`,
  `ScopeRetirement`, `LaunchSubmissionID`, `LaunchPromptGeneration`,
  `LaunchCounterEpoch`, `AttachEpoch`, `ProducerID`.
- Tracker core in `acp/omp_background.go`, `omp_background_observe.go`,
  `omp_background_emit.go`, `omp_background_scope.go`: the `ompAgentID`
  gate, the pure `details.async` reader (with the `{rawOutput}` envelope),
  launch-triple bindings, invocation ownership and the possibly-owned set
  from `load-replay` frames, terminal-first holds under the 256 cap with
  reconciliation marks, task rekeying (provisional to registered job ID,
  work ID keeps the first-seen ID), ambiguity on raw call ID reuse, card
  routing decisions, launch references with the post-cancel window,
  per-binding grace with one timer validated under the mutex, attach-epoch
  refresh, revisions with one pending slot per binding released only by a
  same-revision commit, scope retirement stamped with the committed session,
  freeze, and reap projections for every scope of the incarnation; titles,
  snapshot output from `rawOutput` (64 KiB UTF-8-safe tail cap or OMP's
  `details.truncation.truncated`), integer-only exit codes, capabilities.
  Tests: `TestOMPJobTrackerReplay` (bash-complete, bash-failed,
  job-cancelled, eval-auto-background, eval-failed, task-batch,
  cancel-then-prompt, cancel-wait-grace), `TestOMPJobCardRouting`,
  `TestOMPJobScopeFencing`, `TestOMPJobPromptGrace`,
  `TestOMPBackgroundContextReset`, coalescing, freeze, and reader tests.
  `task-mixed` replay is not covered: its recorded order does not exist.
- Task store: `adapter_revision`, `origin_submission_id`, `inspection_only`,
  and `owner_producer_id` columns with idempotent SQLite and PostgreSQL
  migrations. `InspectionOnly` observations with a positive revision are
  decided and written inside `beginBackgroundWorkTx`
  (`ApplyInspectionObservation`): a higher adapter revision applies, an
  equal one only fills an unset origin, a lower one is dropped; a
  nonterminal never replaces a terminal row, a real outcome may replace
  `ended`, nothing replaces a real outcome; `OutputTruncated` without output
  is stored; the public `revision` advances on every change; workload and
  run commit together. `sessionHasCancellableWork` ignores `inspection_only`
  rows (`SessionHasOpenCancellableBackgroundWork`).
- Adapter wiring (`acp/omp_background_adapter.go`): the tracker runs for
  `omp-acp` with `features.agentBackgroundWork`; `enqueueACPUpdate` stamps
  `live` or `load-replay` and the attach epoch under the mode lock; the
  single raw tap runs on the update worker before replay suppression and
  normalization and keeps job-only frames off the card; prompt open and
  close run at FIFO barriers, an unobserved response closes the launch
  window and refuses a same-handle restore; `session/load` stamps replay
  until its own response watermark and stays `load-replay` on error; the
  native binding barrier retires the previous scope; both WS restore
  handlers take `ClaimNativeRestore` before `mcpBackendClient.Reset()`.
  Lifecycle passes a per-`AgentExecution` counter epoch with each prompt,
  and agentctl resolves launch references from the submission history.
  Tests: `TestOMPAdapter*` (live job and card routing, load replay, restore
  claim and gate hold, disabled flag, native replacement) and
  `TestRefusedRestoreClaimLeavesMCPRequestIntact` (load and resume).
- Inspection transport (`process/inspection.go`): a manager-lifetime
  writer offers tracker slots, including reaped predecessors', one per
  `AppendBatch` through the shared append arbiter; the foreground writer,
  the direct path, and the durable cancel transaction take the arbiter as
  foreground work; inspection events have no submission owner; occupancy is
  capped (4 MiB without a logical limit, half the smallest limit otherwise)
  and released by the delivery ACK handler; the size fallback drops output
  with `OutputTruncated`, then cuts the title with a visible marker; legacy
  delivery forwards unsequenced. A verified process exit reaps the
  tracker. Tests: `TestInspectionWriterAppendsSlotsWithoutSubmissionOwner`,
  `TestAppendArbiterForegroundWaitsForOneInspectionAppend`,
  `TestFitInspectionEventDropsOutputThenCutsTitle`.
- Inspection capacity (`journal/inspection_budget.go`): the occupancy cap
  with a logical limit is the pressure-guard gap minus the largest
  foreground batch and the terminal shortfall, at most half of each limit;
  a configuration that cannot hold the bound disables inspection appends.
  An off-lock disk sample, never holding `diskCapacityMu` during I/O, gates
  inspection appends on a 64 MiB margin above the physical guard and is
  republished every 5 s. Tests: `TestInspectionBudget`,
  `TestSampleInspectionHeadroomRequiresMarginAboveGuard`,
  `TestInspectionAppendWaitsForPhysicalHeadroom`.
- Inspection transport remainder:
  - `journal.ForegroundCapacity` measures the pressure flags on foreground
    bytes; the manager passes a lower bound on committed, unacknowledged
    inspection bytes (encoded payloads only), so foreground pressure is
    never under-measured. Test: `TestForegroundCapacityExcludesInspectionBytes`.
  - `journal.MaxInspectionEventBytes` adds the single-item replay page to
    the size ceiling. Test: `TestMaxInspectionEventBytesFitsReplayPage`.
  - Capacity wakes use the writer's level-triggered wake channel instead of
    a generation counter. An ACK that lands between a refused pass and the
    writer parking leaves a pending wake, so the held slot is re-offered at
    once. Test: `TestInspectionACKBetweenRefusalAndParkingReoffersSlot`.
  - Ingress cutoff (`acp/omp_background_cutoff.go`): each frame is stamped
    and queued under a shared intake lock and numbered in ingress order.
    The worker reduces each item under one short claim. `FreezeInspection`
    (from `Close`, after the worker exits) and `ReapInspection` close
    intake, wait only for an item the worker dequeued but has not reduced,
    reduce the queued items' evidence in order, and hand them back to the
    worker with their card routing for the foreground part. Frames stamped
    after the cutoff carry no evidence. Test:
    `TestOMPAdapterReapReducesFramesQueuedBehindBlockedWorker`; removing the
    cutoff from `ReapInspection` made it fail.
- Durable hand-off:
  - Inspection projector (`sqlite/agent_delivery_inspection.go`): it runs
    inside the transaction that marks the inbox event projected. Every
    route reaches it. Live ingress, received-prefix recovery, journal replay,
    replay-only recovery, and detached-journal recovery go through
    `processPreparedAgentEvent`, which calls `ProjectInspectionDeliveryEvent`
    with the route's admission facts. Any other caller of
    `ProjectAgentDeliveryEvent` gets a disposition validated against the
    persisted native session.
  - Disposition rules:
    - A `ScopeRetirement` event applies only with a state in the shared
      allowlist (`ScopeRetirementStateAllowed`).
    - An unflagged event must match the live execution's `ACPSessionID`. On
      routes without a live execution it is checked against
      `executors_running.resume_token`.
    - A stale stream owner, a missing session, or another incarnation gets
      the effect recorded already completed.
    - An authorized event gets a pending `background_work.observation`
      effect, keyed by stream and sequence, that records the session's
      `queue_incarnation_id` (read `FOR SHARE` on PostgreSQL).
  - Ordering (`lifecycle/inspection_delivery.go`): for inspection events the
    projection with its effect commits before the callback, and the ACK
    follows. Only a pending effect gets a callback, and its payload carries
    `BackgroundWorkEffectStreamID` and `BackgroundWorkEffectSequence`.
  - Typed retry: a refused projection returns
    `ErrInspectionProjectionRetryable`, and the sequence stays
    unacknowledged. The running stream's disconnect handler and the
    received-prefix preflight in `connectUpdatesStream` reconnect the same
    owner from the projected cursor, with backoff from 250 ms to 30 s.
    Startup `ReplayRecoveredDelivery` keeps the execution tracked instead of
    taking the unreconstructable-stop path (`replayRecoveredDeliveryAtStartup`).
  - Applicators (`ApplyInspectionObservation` with a ref) apply only a
    pending effect whose recorded incarnation is still current, complete it
    in the same background-work transaction, and complete it as a no-op
    otherwise. An unset origin is filled from the settled submission inside
    that transaction.
  - Live path: the orchestrator handler applies the named effect. A refused
    write leaves it pending and schedules a sweep with backoff.
  - Arming: the store calls the arm hook after every commit that leaves a
    pending effect (`SetBackgroundWorkObservationArm`, wired in
    `backendapp/orchestrator.go`).
  - Sweeper (`orchestrator/background_work_observations.go`): runs at
    service start after `settleOrphanedBackgroundWorkOnStartup`, on every
    arm, after every context reset (success or failure), and after a refused
    write, with backoff capped at 30 s. A trigger during a pass causes
    another pass. It applies pending effects from retained payloads in
    stream-sequence order, then fills settled origins.
  - Origin fill: `settleAgentDeliveryEffect` fills origins after a
    submission settles. A refused fill schedules a sweep.
  - Retention: candidate SQL recognizes a `background_work_updated` row
    whose observation effect is completed and retires that effect with the
    row. A pending effect holds the prefix.
  - Hook points for slice 4:
    - Death fence: `inspectionOwnerSettledTx` in
      `sqlite/agent_delivery_inspection.go`, called by the projector. It
      always reports not settled until the owner-settled fence exists. The
      apply-time check belongs in `observationEffectRunnableTx` in
      `sqlite/background_work_inspection.go`.
    - Attach boundary and freshness: `inspectionObservationAuthorizedTx` (at
      admission) and the service reducer `reduceInspectionObservation` (at
      write). The effect write does not depend on them.
  - Tests:
    - `TestInspectionProjectorDisposition`,
      `TestInspectionProjectorUsesPersistedNativeSessionWithoutLiveExecution`,
      `TestApplyObservationEffectCompletesOnceAndChecksIncarnation`,
      `TestFillBackgroundWorkOriginsFromSettledSubmission`, and
      `TestRetentionRetiresCompletedObservationEffects` (SQLite).
    - `TestInspectionDeliveryProjectsBeforeCallback`,
      `TestInspectionDeliveryRefusalIsRetryable`, and
      `TestInspectionRetryDelayBacksOffToThirtySeconds`.
    - `TestBackgroundWorkEffectLivePathAppliesNamedEffectOnce`,
      `TestBackgroundWorkSweepAppliesPendingEffectsAndOrigins`, and
      `TestBackgroundWorkSweeperRepassesAndRetries`.
- Liveness and settlement:
  - SQL owner evidence records the authenticated agentctl instance,
    the producer's installed `fresh_epoch`, and last-known epoch K.
    Transport loss makes the boundary pending and ages running rows to
    unknown. Reconnect does this before preflight projection.
  - Agentctl advances the producer epoch when it registers an attachment.
    Opt-in peers receive an attach handshake frame before replay. The
    backend's bounded dispatch queue holds events until the boundary
    commits; a refused write retries in that same attachment's context.
    Disconnect or overflow cancels a held write. Older boundaries cannot
    move the producer's epoch backward, and an overlapping old attachment
    cannot write a receipt for an observation stamped for its successor.
  - Cumulative ACK release checks the SQL projected cursor before crossing
    the durability barrier. Retention reconciliation already proves its
    cursor against both the SQL checkpoint and the peer descriptor.
  - Inspection effects default to historical, including authenticated HTTP
    recovery, resumed-bootstrap receipt, and received-prefix projection.
    Only a frame matching its committed live WebSocket producer and epoch
    can establish fresh liveness. Historical nonterminal evidence is
    unknown; real outcomes still settle subject to revision precedence.
  - An irreversible producer death fence serializes with admission and
    application and writes a sequence-zero `background_work.owner_settled`
    effect on each recorded stream. Pending effects and open rows are
    selected by producer, in pages of at most 200. A fenced nonterminal
    observation becomes ended, not running; a successor is unaffected.
  - Startup ages previously running OMP rows before recovery, discovers
    owners with pending effects or open rows, and gates effect application
    before the first sweep. A positive probe can lift only its own
    unresolved decision; missing inventory or child-stop alone is not
    helper-death evidence. Remote recovery resolution wakes classification
    and passes verified exact instance absence separately.
  - Both reset drains share the positive retirement allowlist with
    admission, even across a second reset. Legacy observations are applied
    only after authorization and publish only committed rows. Legacy has
    no replay or producer fence, and uses session-wide process-end
    settlement.

- Teardown checkpoint:
  - Inspection writers retain the process-manager lifetime across verified
    native reap. The terminal cutoff freezes sources and may exceed the
    inspection budget, not journal capacity or disk headroom. The owned
    five-second drain waits for the stream-qualified ACK. During terminal
    disposal, an in-flight append or close is `closing`, not disposal.
  - Guarded stop and seal compare the producer and the exact retained
    child generation under the start claim. Backend lifecycle records the
    attempt, stop intent, and deadline, keeps ACK admission during the RPC,
    and refuses new prompt, reset, launch, and tracked transport replacement
    work while the attempt owns the execution. A waiter resumes an accepted
    stop; live idle suspension uses the same drain without deleting its
    resumable inventory.
  - Guarded control disposal keeps an exact receipt across instance-ID
    reuse, with no legacy fallback from a guarded 404. It includes a
    terminal tombstone for a reaped and frozen producer whose journal still
    has in-flight I/O. A tombstone can fence the producer but is not proof
    that the journal lock has been released.
  - Standalone startup cleanup and replacement use the enumerated
    producer. Docker and standalone replacement request `no-drain`.
    Shared Kubernetes stop and attach rollback carry a captured producer.
    The agentctl idle reaper revalidates both the instance object and idle
    activity under the admission lock. Public docs record the cutoff loss.
  - `DeleteSession` snapshots the task and incarnation before authorization,
    revalidates that identity before touching the runtime and after stopping
    it, and passes the captured row to the transactional delete. It no
    longer looks up whichever session happens to own the textual ID at
    deletion time.
  - The orchestrator reserves the session and captured execution during
    deletion and releases the cancel-in-flight mutex while stop drains
    delivery. It reacquires the mutex before applying terminal state or
    deleting the row. A bare runtime `NotFound` leaves the session and
    its activity intact; a failed stop releases the reservation for retry.
  - Standalone startup matches a persisted teardown against the
    authenticated task, session, instance, and producer before adoption.
    It restores that owner for teardown only and starts the existing
    waiter, without a status/journal probe or a running notification.
    A reused instance ID is neither adopted nor stopped by recovery.
    Cached workspace access and cold allocation are refused while a
    guarded teardown still owns the execution.
  - Standalone startup also recovers the exact shared-helper receipt when
    the instance is gone. It fences that producer, conditionally records
    disposal on the same runtime row without overwriting resume data, and
    only then acknowledges the receipt.
  - A terminal Docker or Remote Docker fallback keeps ownership until the
    daemon proves the exact container is absent, or exited for a stop
    that preserves the container. The producer fence and disposal marker
    commit before releasing the execution.
  - A forced deletion retry after the waiter releases the execution
    can reuse its stopped-row disposal evidence only for the task,
    session incarnation, and execution that deletion authorized.
  - A sealed retained attempt is replaced by a new terminal attempt with
    the original child identity and hard deadline. A terminally closed
    Docker helper is not kept for Resume, and an authenticated conflict
    does not authorize destructive fallback.
  - An admitted idle suspension bypasses startup liveness and policy
    reclassification. A pending stop remains retryable; a persisted
    disposal completes suspension by CAS without stopping another owner.

Not done:

- Teardown: binding deletion reservations and receipts to the exact
  lifecycle/retained-helper owner, including direct runtime admission;
  resolving unresolved attempts before Docker/remote startup adoption and
  Resume, and standalone recovery when neither a peer nor a receipt is
  reachable; the unreachable retained-stop limit; and idle restart
  without an attachable owner or committed receipt.
- Teardown validation: deterministic blocked-bbolt hard-limit and
  forced-retry cases, token-bound retained-owner deletion, and the real
  transport acceptance matrix. Focused checks below cover only the
  checkpoint, not all of REQ-AGENTS-BACKGROUND-WORK-012.
- Gateway fan-out by incarnation, the revocation fence and send admission,
  qualified eviction, ordered focus membership, incarnation-bound list and
  detail reads, and the web store, handler, hook, and membership refresh.

- The stable-tag fixture DDL remains an immutable representation of
  `v0.93.0`; the manifest accounts for the new required tables.

Design note, not a contradiction: other adapters also set a positive
`Revision`, so "an observation with a positive adapter revision" is applied
as `InspectionOnly` plus a positive `Revision`. Other adapters keep the
generic reducer, as the projection design requires.

Verification on 2026-11-29 (PostgreSQL DSN: a local PostgreSQL 18.6
instance started for this run on the cache drive, `127.0.0.1:55499`):

- `go test -trimpath -race ./internal/agentctl/server/adapter/transport/acp -run 'Test(OMP|CursorShellWatchNativeResetRetiresRunningBinding|OpenCodePluginClaimsAreClearedOnSessionTransition)'`:
  pass. Mutating the ambiguity marking and the post-terminal routing made
  the fencing and routing tests fail; both were restored.
- The lifecycle command was not run: no lifecycle code changed, and the
  `TestOMPBackground*` lifecycle cases it names do not exist yet.
- The multi-package command was run only for the changed packages, with
  `-race`: `./internal/orchestrator` (background-work, clarification
  watchdog, and cancel tests), `./internal/task/service`,
  `./internal/task/repository/sqlite`, and `./internal/task/handlers`; all
  pass on SQLite. Mutating the revision drop, the terminal precedence, and
  the truncation flag made the three store tests fail; all were restored.
  The unchanged packages it lists (websocket, process, api, instance,
  journal, runtime/agentctl) were not run.
- PostgreSQL:
  `go test -trimpath -race ./internal/task/repository/sqlite -run 'TestPostgres(BackgroundWork|BackgroundSettlement|OMPBackground)' -v`
  with `KANDEV_TEST_POSTGRES_DSN` set: `TestPostgresBackgroundWorkInspectionColumnsAndApply`,
  `TestPostgresBackgroundWorkRepositoryRoundTrip`, and
  `TestPostgresBackgroundSettlementSerializesDelayedRunObservation` PASS
  (none skipped). No `TestPostgresOMPBackground*` case exists yet.
- `go run ./cmd/sqlguard ./internal`: pass.
- `go test -trimpath -race ./internal/persistence/storeconformance`: pass on
  SQLite, and pass with the PostgreSQL DSN.
- `pnpm exec vitest run hooks/domains/session/use-background-work-race.test.ts lib/state/slices/session-runtime/background-work-state.test.ts lib/state/slices/session lib/ws`:
  134 files, 1430 tests pass. No web code changed.
- `make -C apps/backend lint` was not run; `golangci-lint run --new-from-rev`
  on every changed package reports 0 issues.
- `git diff --check`: pass.

Second session, 2026-11-29 (adapter wiring and inspection transport):

- `go test -race ./internal/agentctl/server/adapter/transport/acp -run TestOMP`:
  pass. Mutating the job-only suppression and the ingress mode stamp made
  the card-routing and load-replay adapter tests fail; both were restored.
- `go test -race ./internal/agentctl/server/api -run TestRefusedRestoreClaim`:
  pass. Ignoring the claim error made both subtests fail; restored.
- `go test -race ./internal/agentctl/server/process -run 'TestInspection|TestAppendArbiter|TestFitInspection|TestCancelledDelivery|TestDelivery'`:
  pass. Removing the inspection exemption from submission attribution made
  the writer test fail; restored.
- `go test ./internal/agent/runtime/lifecycle -run TestExecutionCounterEpoch`,
  `./internal/agent/runtime/agentctl`, and `./internal/agentctl/journal`: pass.
- The full `./internal/agentctl/server/api` package had two failures,
  `TestProcessLifecycle_StartListGetCapturesOutput` and
  `TestHandleGetProcess_OmitsOutputByDefault` (the shell process was retired
  before its output was read). They exercise the process runner, which this
  work does not touch. They fail the same way on the base commit
  (origin/main `8e0d003da8`, run in a separate worktree), so they are
  pre-existing.
- `golangci-lint run --new-from-rev` on the changed packages: 0 issues.

Third session (inspection transport completion and durable hand-off):

- `go test -race ./internal/agentctl/server/adapter/transport/acp`: pass.
  `go test -race ./internal/agentctl/server/process -run 'TestInspection|TestAppendArbiter|TestFitInspection|TestDelivery|TestDurable'`
  and `go test ./internal/agentctl/journal`: pass.
- `go test ./internal/task/repository/sqlite -run 'TestInspectionProjector|TestApplyObservationEffect|TestFillBackgroundWorkOrigins|TestRetentionRetiresCompletedObservation|BackgroundWork|TestPostgresBackground'`
  with `KANDEV_TEST_POSTGRES_DSN` set: pass, PostgreSQL subtests run, none
  skipped. Making the applicator ignore the recorded incarnation made
  `TestApplyObservationEffectCompletesOnceAndChecksIncarnation` fail; restored.
- `go test ./internal/task/repository/sqlite -run 'AgentDelivery|Retention|Delivery' -timeout 50m`
  (SQLite): pass in 594 s. The same filter with the PostgreSQL DSN exceeded
  the default 10-minute test timeout without a test failure.
- `go test ./internal/agent/runtime/lifecycle -run 'TestInspectionDelivery|TestInspectionRetryDelay|TestDurableAgentEvent'`
  and `go test ./internal/orchestrator -run TestBackgroundWork`: pass.
- `go test ./internal/persistence/storeconformance` with the DSN: pass.
  `go run ./cmd/sqlguard ./internal`: pass.
- `golangci-lint run --new-from-rev` on journal, process, adapter/...,
  lifecycle, orchestrator, task/..., and backendapp: 0 issues after splitting
  `projectAgentDeliveryEvent` and `ApplyInspectionObservation`.

Fourth session (producer settlement):

- Requested PostgreSQL broad check on the settlement draft
  (`KANDEV_TEST_POSTGRES_DSN` set):

  ```bash
  cd apps/backend
  filter='AgentDelivery|DeliveryRetention|BackgroundWork|Postgres|TestInspection|TestHistorical|TestOwnerFence|TestSessionSettlementSkips|TestApplyObservationEffect|TestFillBackgroundWork|TestRetentionRetiresCompleted'
  go test -trimpath ./internal/task/repository/sqlite -run "$filter" -count=1 -timeout 30m
  ```

  It reported PostgreSQL failures in
  `TestDeliveryRetentionStorageReloadCanceledPreparation` and
  `TestDeliveryRetentionConcurrencySharedSessionMutationFences` (`owner`
  and `retirement`), then hit the suite timeout in
  `TestPostgresWorkspaceSourceParentGuard`. This run is not green.
- Focused SQLite and PostgreSQL settlement, observation effect, and retention
  tests passed with `KANDEV_TEST_POSTGRES_DSN` set. The same run passed
  focused task-service, orchestrator, and lifecycle tests, including
  `TestResumedBootstrapHTTPReceiptProjectsHistoricalObservation` and
  `TestProducerFenceSettlesPendingOwnerAcrossStreams`.
- The race run passed task service, orchestrator, lifecycle, agentctl
  client, process, and API. The storage run reproduced
  `TestSessionSettlementSkipsProducerRows` before the fix: the generic
  workload update spared the producer's row but ended its run. The
  subsequent focused run passed after the generic run update was scoped.
- Final focused `go test -trimpath -race` on `internal/task/repository/sqlite`
  (SQLite and PostgreSQL), `internal/orchestrator`, and
  `internal/agent/runtime/lifecycle`: pass. Coverage includes the attach
  refusal and disconnect, projected ACK cap, HTTP bootstrap, owner-specific
  pages and runs, held positive probe, and both reset drains.
- `TestInspectionAttachCannotReceiveSuccessorEpoch` reproduced a predecessor
  writing a successor's receipt. The focused lifecycle race run passed after
  moving that fence ahead of inbox admission.
- `go run -trimpath ./cmd/sqlguard ./internal`: pass.
  `go test -trimpath -race ./internal/persistence/storeconformance`: pass on
  SQLite and on PostgreSQL. PostgreSQL passed on a separate invocation with
  `-timeout 12m` after the first combined launch hit its outer deadline.
- `node --test scripts/validate-public-docs.test.mjs` (63 tests) and
  `node scripts/validate-public-docs.mjs` (56 pages): pass.
- `golangci-lint run --new-from-rev` on all changed Go packages with
  `--timeout=30m --concurrency=2`: 0 issues.
- Settlement code: `b3c8652aab` (parent `bba4fa34c5`). Active
  pre-commit and commit-msg hooks accepted the commit without bypass.
  Prior attempts hit the hook's 5-minute deadline or the shared linter lock.

Fifth session (PostgreSQL baseline classification):

- Ran each named test in its own invocation against PostgreSQL 18.6 from a
  detached worktree at `8e0d003da8` under `~/.cache/tmp`; removed the
  worktree after the three runs. Each used:

  ```bash
  go test -trimpath -v ./internal/task/repository/sqlite -run "^${name}$" -count=1 -timeout 30m
  ```

  | Test | Base `8e0d003da8` | Branch `d5d6734713` |
  | --- | --- | --- |
  | `TestDeliveryRetentionStorageReloadCanceledPreparation` | Pass (2.13 s) | Pass (2.22 s) |
  | `TestDeliveryRetentionConcurrencySharedSessionMutationFences` | Pass (17.43 s) | Pass (17.18 s) |
  | `TestPostgresWorkspaceSourceParentGuard` | Pass (2.11 s) | Pass (1.88 s) |

  Neither checkout reproduced the reported failures in isolation. The
  parent-guard test completed all assertions and its schema drop on both
  checkouts. The original broad-run timeout stack was in the schema drop;
  a standalone parent-guard hang was not reproduced.

- An initial broad rerun was canceled after a diagnostic `PGOPTIONS` setting
  leaked a 2 s PostgreSQL statement timeout into the test shell. That run
  failed while seeding the ownership-index fixture, before its index
  assertions. The comparison rerun uses the same filter with
  `-timeout 30m` and PostgreSQL's default `statement_timeout=0`.
- The comparison broad run passed all three named tests:
  canceled preparation (2.15 s), shared-session mutation fences (16.09 s;
  all nine subtests), and workspace source parent guard (1.77 s). No
  code changed between the broad attempts. The named failures are not
  reproducible branch regressions and are not classified as pre-existing.
  The suite itself was not green: `TestDeliveryRetentionStorageSteadyState`
  exhausted three PostgreSQL worker-deadline retries and the package hit
  its 30-minute timeout later in
  `TestManagedDeletionAdmissionPostgresWaits/admit_detach`, one second into
  that subtest. This distinguishes the first timeout from a
  `TestPostgresWorkspaceSourceParentGuard` hang.
- `TestDeliveryRetentionStorageSteadyState/Postgres` also passed alone on
  base (15.56 s) and branch (19.41 s); the branch recovered from one
  worker-deadline retry. The broad-only failure has no confirmed cause.
  No retention change was justified by these runs.
- `TestManagedDeletionAdmissionPostgresWaits/admit_detach` passed alone
  with `-timeout 30m` on PostgreSQL 18.6: base `8e0d003da8` in 2.26 s and
  branch `d42ac1c593` in 2.14 s. Both observed a physical transaction lock
  wait and verified that detach left no deletion or committed marker. The
  initially inherited DSN refused connections on both checkouts; these
  results use a fresh local cluster with `statement_timeout=0`. Removed
  the comparator worktrees and temporary cluster. Did not rerun the broad
  filter. The isolated check did not reproduce a hang or branch regression.

Fifth session (teardown checkpoint):

- Focused `go test -trimpath -race` passed in lifecycle, process, API, and
  instance. The connected-stop regression required real HTTP ACK admission
  before allowing the guarded stop to answer. The process drain test kept
  the journal open until a held terminal observation was acknowledged;
  the instance test verified the actual delivery ACK route stayed up while
  stopping.
- The guarded API tests refused a foreign producer, the wrong child
  generation, and a delayed sealed attempt. The control test resolved the
  original disposal receipt after instance-ID reuse without stopping the new
  instance. The lifecycle test refused to convert unknown ownership or an
  inventory 404 into a legacy DELETE. Idle tests verified that an active
  request invalidates a stale idle snapshot and that live suspension keeps
  its resumable SQL row while issuing a producer-qualified terminal request.
- The broader lifecycle replay run exposed a fixture that constructed a
  stream processor with SQL but did not wire the stream manager's
  projected-cursor reader. Wiring the same SQL repository retained the
  fail-closed ACK gate and made `TestFreshStartBootstrapRegisteredJournalRecovery`
  pass. The broad multi-package wrapper did not finish; it emitted green
  lifecycle, runtime client, process, API, and instance results before
  the outer deadline, but no orchestrator or backendapp verdict.
  A separate non-race invocation of `TestProducerDeathFencesThenSettlesPages`
  hit its outer deadline before it reported a test result.
- Public docs: 63 validator tests passed; the validator accepted all 56
  published pages.
- `golangci-lint run --new-from-rev=8e0d003da8` on all changed Go
  packages: 0 issues. Package loading alone took 7m12s, exceeding the
  checked-in pre-commit deadline of five minutes. The retry uses a
  worktree-local deadline extension; the hook and its checks are unchanged.

Sixth session (deletion identity and retained storage):

- `TestDeleteSessionPreservesReplacementOfAuthorizedIncarnation` replaces A
  with B after authorizing A and, separately, during stop. Both paths use
  real SQLite deletion, retirement, and re-creation. With the code from
  `b9ee9a4a26`, both calls wrongly succeeded; the fix rejects both as stale
  and leaves B intact. The authorization case also asserts no runtime stop.
- Focused orchestrator `DeleteSession` and workflow reset admission tests
  passed.
- Focused agentctl process tests passed with `-race`. The stalled-append
  test blocks the disk capacity read inside a real journal append and
  evaluates the inventory at both deadlines. The hard limit reports
  `journal_io_stalled` without admitting a replacement or releasing the
  journal. Completing the append clears the storage gate. This test is
  not a bbolt remap or end-to-end forced-deletion test.
- Changed-package lint for orchestrator and agentctl process: 0 issues.

Seventh session (orchestrator deletion reservation):

- `TestDeleteSessionLetsStreamFinishWhileStopOwnsDeletion` failed on the
  prior code because the stream callback could not acquire the
  cancel-in-flight mutex while the stop waited. The focused orchestrator
  tests now pass: the callback returns before stop completes, the row
  remains visible until drain completion, and competing orchestrator
  deletion, execution stop, session stop, and task stop are refused.
- A bare runtime `NotFound` is no longer success for a captured execution.
  The focused tests verify that the row and activity survive refusal and
  that retry after a failed stop can complete deletion.
- Changed-package orchestrator lint reported 0 issues. The race build hit
  its outer command deadline without producing a test verdict.

Eighth session (standalone restart):

- On the prior code, an authenticated `closing` owner did not survive
  standalone startup enumeration. Focused race tests now verify that
  startup retains the exact closing producer, does not probe durable
  delivery, and refuses to adopt or stop a replacement with the same ID.
- The startup integration test uses HTTP inventory and guarded disposal
  backed by a real SQLite runtime row. The waiter finishes the same
  attempt, persists its disposal and producer death, and leaves the
  resumable runtime row stopped. No availability event is published.
- The focused race run also verifies that cached workspace access cannot
  borrow a restored closing owner, and cold Docker workspace access
  cannot replace an unresolved owner even with a stopped inventory row.

Ninth session (standalone disposal receipts):

- Before the change, startup ignored a completed guarded receipt after
  the instance was gone. Focused lifecycle and SQLite race tests now
  verify the producer fence and stopped row commit before ACK, that the
  resume token survives, and that startup does not acknowledge or mark
  stopped a row rotated while it records the old producer's death.
- Changed-package lint: 0 issues.

Tenth session (terminal container fallback):

- Before the change, retrying a failed terminal container fallback released
  the execution without recording the producer's death. The focused race
  test now verifies that failed cleanup stays tracked, the same container
  is retried, and exact death is committed only after success.
- The Docker HTTP fixture holds removal in progress and then returns
  exact absence. The first stop returns retryable `closing`; the second
  succeeds. The focused suite also passed Remote Docker redial and
  guarded ACK admission tests. This is not a blocked-bbolt or live Docker
  end-to-end test.

Eleventh session (deletion retry after terminal waiter):

- With the live execution gone, a retry previously returned bare
  `ErrExecutionNotFound` despite the completed disposal in inventory.
  Focused lifecycle race tests now verify the authorized incarnation
  can reuse that proof without a second stop, and a different
  incarnation is refused.
- Focused orchestrator `TestDeleteSession` tests passed. The standard
  Go lint hook exceeded its five-minute package-loading deadline; the
  unchanged checks were retried with a longer deadline.

Twelfth session (sealed stop continuation):

- The red lifecycle test observed a second retained request for a sealed
  attempt. The focused race run now checks a new, persisted terminal
  attempt against the same child and deadline, exact container disposition
  after a confirmed reap, and refusal to force a different child even
  after the deadline. Remote Docker redial and idle-suspension tests in
  that filter passed.

Thirteenth session (idle restart disposition):

- Before the change, changing the workspace policy after guarded idle
  stop admission caused restart recovery to reject both a closing owner
  and a completed disposal. Focused lifecycle race tests now confirm
  the closing row is preserved, and completed disposal moves to
  `suspended` while retaining the same resume token.
- Focused orchestrator idle-restart and deletion tests passed. The
  guarded idle reconciliation test rejects a liveness RPC and verifies
  that it goes directly to the captured execution's continuation.

Fourteenth session (deletion admission):

- The orchestrator passes the live deletion reservation to lifecycle.
  Competing tracked stops, persisted standalone/SSH/Kubernetes stops,
  prompt and steer dispatch, reset/restart, idle suspension, and launch
  admission check the reservation. Projection and ACK remain admitted.
- Focused `TestDeleteSession` and lifecycle guarded-stop race tests
  passed. Positive no-owner evidence and complete retained-owner
  disposition are still open.

Fifteenth session (no-owner admission):

- The no-execution deletion path reads authenticated standalone inventory
  in addition to checking the tracked, persisted, and pending remote
  owners. The cancel-in-flight mutex is released during the inventory
  read; the deletion reservation remains held.
- Focused lifecycle race tests verified that an untracked standalone
  instance prevents deletion and an empty inventory permits it.

- A retained stop cannot satisfy a tracked deletion claim. A stale detached
  standalone inventory row is rejected before runtime contact.
- For detached standalone rows that already identify the guarded producer
  but have no stop attempt, deletion reuses the same disposal identity on
  retry. The exact receipt fences the producer and commits the stopped row
  before acknowledgement. Focused lifecycle race tests passed.

Sixteenth session (Docker teardown-only recovery):

- Local Docker startup reads saved teardown attempts even when remote
  recovery is deferred. Both Docker runtimes verify the recorded container,
  task, session, agentctl instance, and producer before restoring the
  original attempt and deadline. A closing owner enters the teardown waiter
  without reading instance status, probing the journal, starting a
  container, or admitting Resume.
- `go test -trimpath -race ./internal/agent/runtime/lifecycle -run
  'TestRemoteDockerRecoversExactTeardownWithoutStatus' -count=1 -timeout 4m`
  failed before the fix: recovery reached the ordinary instance health
  path. The local Docker test also failed with no restored owner before
  startup wiring. Focused lifecycle tests covering local startup, remote
  recovery, pending remote stops, and the standalone receipt path passed
  with `-race`.
- Endpoint failure and ambiguous absence still leave the durable attempt
  fenced; disconnected hard-limit disposition and the blocked-bbolt
  integration matrix remain open.

- A retained runtime stop commits the stopped row and clears the teardown
  marker only after runtime cleanup succeeds. It preserves the exact
  container, producer, and resume data. The regression test failed with
  `ErrExecutionTeardownClosing` after a successful stop before the fix;
  it and the focused lifecycle stop/idle cases passed with `-race`.
- `go test -trimpath -race ./internal/agentctl/journal -run
  '^TestGuardedStopDuringBoltRemap$' -count=1 -timeout 90s` passed (66.293 s).
  Both stop intents encounter an actual bbolt mmap remap blocked by a read
  transaction. They report closing at the drain limit. The retained case
  additionally exposes `journal_io_stalled` at the real hard limit. The
  append commits and the same attempt finishes after the reader releases
  the mapping. This test does not exercise Docker removal or the negotiated
  stream; those integration cases remain open.

- Deletion of a stopped, detached Docker or Remote Docker execution
  validates the exact producer using teardown inventory. It stages a
  terminal attempt on the same stopped row by CAS, then continues through
  guarded stop and daemon-verified removal. A subsequent deletion can use
  the committed exact disposal without contacting Docker again.
  `TestDetachedDockerDeletionRequiresExactTerminalDisposition` failed
  with `ErrExecutionNotFound` on both backends before the fix. The focused
  lifecycle run passed with `-race` after it. The fixture runs real Docker
  client and agentctl HTTP routing against controlled peers, not a live
  daemon or negotiated delivery stream.

- Startup keeps stopped Remote Docker rows eligible while a guarded attempt
  still owns them. The test failed with the stopped row omitted before the
  fix and passed with `-race` after it.
- A retained stop publishes its gate and deadline before attempting to
  read the child generation. When no attempt report was obtainable from
  the start, it can fall back against the exact Docker container after the
  hard limit. An authenticated producer mismatch prevents fallback even
  if inventory later becomes unavailable. Focused lifecycle stop, idle,
  and recovery tests passed with `-race`.

- A daemon 404 for the exact persisted Docker container now recovers the
  narrow crash window after removal but before the producer fence and SQL
  disposition committed. It does not contact the agentctl endpoint or send
  another stop. The restarted local-Docker regression failed before this
  change; the focused local/remote lifecycle run passed with `-race`.
  Unavailable or ambiguous daemon evidence still cannot complete deletion.
- The blocked-bbolt test now sends both stop intents through the real
  agentctl HTTP routes, keeps a negotiated WebSocket open across the stall,
  reads the committed frame, and ACKs its sequence. The exact command above
  passed with `-race` (66.489 s). The Docker force test still uses a
  controlled daemon endpoint; there is not yet a single end-to-end test
  combining daemon removal, native OMP reap, and the blocked transaction.

- Authenticated Docker control inventory can restore an unresolved
  producer when its instance teardown endpoint returns 503. The restored
  waiter retries only the qualified attempt. Recovery still refuses a
  different producer. The remote regression failed before the fix and
  passed with `-race`.
- Restart can complete a verified retained Docker idle stop even if there
  is no attachable client, without stopping the container or revalidating
  current idle policy. A subsequent startup does not re-track the already
  suspended attempt. The focused lifecycle tests passed with `-race`.
- `go test -trimpath -ldflags='-s -w' -race ./internal/agentctl/journal
  -run '^TestGuardedStopDuringBoltRemap$' -count=1 -timeout 100s` passed
  (69.003 s). The terminal case now also restarts lifecycle with the
  persisted attempt and exercises forced deletion against controlled
  Docker Engine HTTP. Two retries while bbolt is blocked issue no kill
  or removal. The waiter tries after release, keeps the exact owner and
  does not fence the producer when removal fails, then succeeds and
  leaves a durable disposition. The fixture does not launch a real OMP
  child or use a live daemon.

Seventeenth session (native reap vs. journal drain):

- Running the blocked-remap case with `omp acp` reproduced a real stop
  deadlock in the evidence path: native reap waited on the aggregate
  process wait group, which included the forwarder waiting on the bbolt
  writer. The first HTTP stop reported `closing` with `reaped=false`.
  Guarded stop now observes native process exit independently; the same
  owned attempt still waits for delivery before reporting completion.
- The complete `TestGuardedStopDuringBoltRemap` passed with `-race` and the
  hermetic child (70.376 s), and with `KANDEV_TEST_OMP_BINARY` set to the
  local `omp` executable (71.213 s). Focused process, API, and instance
  teardown tests passed with `-race`. Docker Engine operations remain
  HTTP-controlled; no provider prompt was sent to the native child.

- An untracked standalone owner with no SQL execution row can now be
  disposed under the deletion reservation if authenticated control inventory
  matches the session's exact task and queue incarnation and names its
  guarded producer. A mismatched or missing incarnation leaves it untouched.
  The inventory and guarded disposal share one control lease; no legacy
  DELETE fallback is used. The lifecycle regression failed before the
  change; focused lifecycle, API, and instance tests passed with `-race`.

- With the original hard deadline expired and the exact Docker Engine
  container still positively identified, a transport failure reaching
  its saved control listener no longer strands terminal teardown after
  backend restart. Verified removal still precedes the producer death
  fence. The local Docker regression failed before this change; focused
  lifecycle recovery and disposition tests passed with `-race`.
- Before the hard deadline, a disconnected Docker control listener can
  be recovered under the same persisted teardown attempt. The waiter
  revalidates the task, container and attempt before retrying and
  resumes authenticated teardown if the listener returns. Focused local
  and remote Docker recovery tests passed with `-race` (10.118 s).
- Manual context reset checks the deletion reservation before publishing
  `STARTING`. The reset and competing stops are refused while deletion
  yields the cancel-in-flight lock. Focused orchestrator reset and
  deletion tests passed with `-race` (2.160 s).
- `TestGuardedStopDuringBoltRemap` passed both retain and terminal with
  `-race` and the installed `omp acp` (71.61 s). With the real journal
  pinned and inspection delivery negotiated, the terminal case restarted
  backend lifecycle and ran `DeleteSession` twice while closing. Neither
  attempt removed the session or container. After release, the waiter
  retried an Engine removal failure, then recorded exact disposition.
  A fresh `DeleteSession` succeeded without removing another container.
  Docker Engine HTTP was controlled; the active daemon's containerd
  snapshot storage is on `/dev/sda2`, not the permitted scratch drive.

### Slice 6: committed identity and send admission

- Observation admission carries the committed row's `queue_incarnation_id`;
  list, detail, and attributed usage verify the authorized session in one
  SQL snapshot. An empty list still identifies its incarnation. The
  delayed-effect regression failed before the change. Focused repository,
  task service, task handler, orchestrator and gateway tests passed with
  `-race`. The effect/read-rotation and round-trip cases passed against
  SQLite and PostgreSQL 18 with `-race` and `-timeout 30m`.
- A pending effect captured before real session deletion did not follow
  the textual ID into B. Production creation refused B until retirement,
  then created a new incarnation with an empty workload snapshot. This
  passed on SQLite and PostgreSQL 18 with `-race` and `-timeout 30m`.
- The PostgreSQL 18 background-work, producer settlement, and workspace
  cascade/reorder checks passed with `-race` and `-timeout 30m` (12.801 s
  for the targeted SQLite/PostgreSQL package run).
- The scheduler retains exact recipient registrations through dequeue.
  Workspace, session, task transfer, and inherited identity mutations fence
  send admission, not the network write. The real Gorilla socket test
  blocked the first frame in `net.Conn.Write`: member removal still
  committed, the admitted frame arrived after release, and the next queued
  observation did not. `TestBackgroundWorkAdmission*` and ordered membership
  tests passed with `-race`. Incremental output uses its existing route.
- A delayed denial through ordinary session fan-out was released after B
  refreshed; it evicted neither B's subscription nor B's focus. The
  focused gateway run passed with `-race` (2.216 s).
- Browser tests against the real backend and SPA passed in Chromium
  desktop and the emulated phone for both live-before-snapshot and
  same-ID recreation. The latter uses the persisted retirement worker
  and holds A's HTTP response and notification until B hydrates and
  subscribes. Playwright and its backend build did not use `-race`.
- Nine targeted Vitest files passed (109 tests, no Go `-race`). Web
  typechecking and touched-file Oxlint passed.
- The subscription hydrator's early-B regression passed (three focused
  Vitest tests, no Go `-race`).

### Verification at `23e10d3c44`

- `go run -trimpath ./cmd/sqlguard ./internal` passed (not `-race`).
- SQLite store conformance passed with `-race` (129.577 s).
- Store conformance with PostgreSQL 18 configured passed with `-race`
  (445.737 s), including the explicit-tag upgrade for both engines.
- The broad PostgreSQL 18 repository filter from the fourth session
  passed in 1629.989 s, not `-race`, with `-timeout 30m` and no
  statement-timeout override. The earlier broad failures did not recur.
- `make -C apps/backend lint` passed (0 issues; not a race run).
- After simplifying the chip's close condition, both background-work
  component suites passed (36 Vitest tests; no Go `-race`).

### Blocked acceptance evidence

- The recorded-fixture replay still depends on work order 01. No isolated,
  spend-limited provider credential was available for that capture; the
  native `omp acp` teardown test sent no provider prompt.
- The full live-Docker teardown and retained-Resume matrix was not run.
  The host's active containerd snapshotter uses `/dev/sda2`; disposable
  runtime artifacts must be kept on `/dev/sdd`. The blocked-bbolt tests
  used real journal, process, stream, and deletion code with controlled
  Engine HTTP. They do not establish the live-container result.

### Code review round 1 fixes

Each change below has a regression test that failed before the fix.

- Teardown cutoff (finding 1): intake closure, frame admission, and
  reduction share one short claim. Every admitted frame's evidence waits
  in ingress order until the worker or the cutoff reduces it, so the cutoff
  never waits for queue capacity, the worker, or foreground work, and no
  frame leaves the queue. `TestOMPCutoffDoesNotDeadlockBehindBlockedSenderOnFullQueue`
  fills the real queue, parks the worker, and blocks a sender on the job's
  terminal.
- Pressure-cancelled tail (finding 2): a capacity refusal of a nonterminal
  batch from the pressure-cancelled submission returns
  `errDeliveryCancelledTail` instead of waiting for an ACK. The writer
  splits a mixed batch, refusing that submission's nonterminal output and
  committing the rest alone. `TestPressureCancelledTailRefusedSoTerminalBehindCommits`
  and `TestPressureCancelledMixedBatchCommitsTerminalAlone` use the real
  writer at the stream and the journal limit, with no ACK.
- Detached standalone deletion (finding 3): the exact attempt is staged with
  a CAS on the observed row before the stop is dispatched. A stopping or
  closing agentctl instance is not an adoption candidate.
  `TestDetachedStandaloneDeletionPersistsAttemptBeforeDispatch` and
  `TestRetainedTeardownCandidateRejectsStoppingAndClosingInstances`.
- Replay authorization (finding 4): without a live native session, a
  sequenced inspection event is checked against
  `harness_session_generations` for its own incarnation and harness
  generation, not against `executors_running`. Legacy unsequenced delivery
  keeps the runtime row. `TestInspectionProjectorUsesDeliveryOwnerNativeBindingWithoutLiveExecution`
  covers missing and rotated runtime rows on SQLite and PostgreSQL 18.
- Unverified reap (finding 5): agentctl reruns an exact attempt that
  completed without a verified reap, and lifecycle re-claims that attempt
  instead of reading the stale completion. The instance stays fenced until
  the reap is verified. `TestGuardedStopRetriesUnverifiedReapUnderSameAttempt`
  and `TestUnverifiedReapIsRetriedUnderTheSameAttempt`.
- Load replay fence (finding 6): a `session/load` that ends without a
  response fences the adapter in load-replay for the transport's life; a
  later successful load does not clear it. `TestOMPTimedOutLoadReplayStaysFencedAfterLaterLoadSucceeds`
  uses two real SDK RPCs.
- Task rekey (finding 7): an unfamiliar job ID of a task invocation follows
  that invocation's aggregate, settled or not, for card routing and
  rekeying. `TestOMPTaskRekeyUsesInvocationAggregateIncludingTombstone`.
- Launch origin (finding 8): live application resolves an unset inspection
  origin from `LaunchPromptGeneration` only when `LaunchCounterEpoch`
  matches the execution's epoch. The store still prefers a settled
  submission's turn and never replaces a stored origin.
  `TestInspectionOriginFallsBackToSameEpochLaunchGeneration` and
  `TestInspectionOriginPrefersSettledSubmissionAndKeepsStoredOrigin`
  (SQLite and PostgreSQL 18).
- Inspection size ceiling (finding 9): trimming uses the smallest of the
  event limit, the single-item replay page, and the empty journal's
  occupancy room. The size fallback always sets `OutputTruncated`.
  `TestInspectionSlotFitsEmptyJournalOccupancyCeiling` appends a 1 MiB
  title at a 16 MiB stream limit and replays it as the first item.
- Physical margin (finding 10): `Journal.AppendInspectionBatch` admits an
  inspection append only with `InspectionHeadroomMargin` above the ordinary
  disk requirement; the periodic sample stays off the foreground lock.
  `TestInspectionAppendRevalidatesMarginInsideJournalAdmission`.
- acpdbg (findings 11 and 12): each response carries the read loop's queue
  position, so a prompt's text ends at the notifications written before its
  response. Text is scoped to the native session, and a prompt's text
  starts after every earlier prompt's response. Run-wide invalidation
  records are checked after every step, including the last.
  `TestScriptReplyExcludesTextAfterResponseAndOtherSessions`,
  `TestScriptAttributesOverlappingSameSessionPromptsByTurnOrder`, and
  `TestScriptInvalidationRecordAfterLastWaitFailsRun`.
- Upgraded Docker rows (finding 13): a detached deletion of a stopped Docker
  or remote Docker row with neither an attempt nor producer evidence probes
  the exact saved container and the authenticated control instance. A
  guarded peer is disposed under its authenticated producer, an old peer
  (no guarded disposal, no producer) takes the pre-guarded deletion path,
  and a container proven gone completes once the observed row is current.
  `TestDetachedDockerDeletionResolvesUpgradeShapedRows` covers all three
  for both runtimes with controlled Engine and agentctl HTTP.
- Attach-crash ACK barrier (finding 14):
  `TestInspectionAttachCrashKeepsEventUnacknowledgedUntilHistoricalReplay`
  runs the live stream against SQLite and a peer that buffers one sequenced
  inspection event E behind the attach handshake while the boundary write
  is held. Before and after the disconnect there is no inbox receipt, no
  cursor movement, and no ACK. A restarted stream manager then replays the
  retained journal over HTTP: E is stored as historical, the producer's K
  is unchanged, and the peer sees the ACK only after SQL projection.
  `TestInspectionAttachCommittedBoundaryReceivesAndAcknowledgesEvent` is
  the positive control with a committed boundary. The test passes on the
  current code; removing the dispatch barrier, or marking HTTP replay as
  live, made it fail.
- Finding 4 through lifecycle:
  `TestRecoveryReplayAuthorizesInspectionByDeliveryOwnerBinding` replays
  two retained observations through the real HTTP recovery route into
  SQLite, with the owner's runtime row carrying a rotated resume token. It
  failed when authorization read the runtime row again.
- Branch regressions fixed in tests: since `b3c8652aab` the ACK sender caps
  acknowledgements at the stream manager's SQL projected cursor.
  `TestDurableDeliveryFallbackProjectionRetry`,
  `TestBootstrapReplayIgnoresExitFromFailedPredecessorManager`,
  `TestDurableRetentionBootstrapWaitsForCommittedGeneration`, and
  `TestFreshStartBootstrapCancellationLeavesUncommittedStream` passed at
  `8e0d003da8` but projected through a repository the stream manager did
  not hold, so the cap never saw the projection. Production wires the same
  repository into both (`manager.go`); the tests now do too. `git bisect`
  identified `b3c8652aab`.
- Pre-existing failures, each run alone without `-race` at `8e0d003da8`
  (origin/main base) and on this branch, failing the same way on both:
  `TestLaunchRepositoryReconciliationRejectsWrongRetainedIdentity`,
  `TestVerifyRetainedLaunchWorkspaceAcceptsBranchWhenTagSharesName`,
  `TestVerifyRetainedLaunchWorkspaceWaitsForGitAdmission`, the other four
  `TestLaunchRepositoryReconciliation*` tests,
  `TestRetainedProbeSurvivesRealProcessResultExpiry`,
  `TestProcessRunnerCapturesOutput`, and
  `TestProcessRunnerStopLogsSignalAttempts`.
- Verification: the regression tests above passed with `-race` in
  `internal/agent/acpdbg`, `internal/agentctl/journal`,
  `internal/agentctl/server/process`, the ACP transport,
  `internal/agent/runtime/lifecycle`, and `internal/task/repository/sqlite`
  (PostgreSQL 18 configured). Changed-package `golangci-lint` reported 0
  issues.

### Code review round 2 fixes

Each change has a regression test that failed before the fix.

- Guarded stop retry (finding 1): a retry of an attempt that completed
  without a verified reap is admitted only while the child generation the
  claim was taken on is current and no other teardown owns the manager;
  otherwise it reads the old receipt.
  `TestGuardedStopRetryNeverStopsSuccessorGeneration`.
- Detached standalone restart (finding 2): the staged deletion attempt
  records that it was dispatched as a control disposal. Startup resumes
  that exact disposal and receipt instead of the process stop and seal
  path. `TestRestartedDetachedStandaloneDeletionResumesExactControlDisposal`.
- Producer absence (finding 5): verified instance absence carries the
  producer captured on the removed owner and is evidence only for that
  producer. `TestInstanceAbsenceDoesNotFenceSuccessorReusingInstanceID`.
- Uninstalled handles (finding 8): frames on a native handle that was never
  installed create no scope, binding, or reap retirement.
  `TestOMPUninstalledHandleCreatesNoWorkloadOrRetirement`.
- Card close (finding 9): an ordinary terminal tool result closes the
  invocation's card, so a later job terminal stays job-only.
  `TestOMPOrdinaryTerminalFrameClosesCard`.
- Disk margin (finding 11): inspection admission re-samples free disk under
  the append claim and applies the physical guard's maximal-write formula
  plus the margin. `TestInspectionAppendMarginUsesFreshSampleAndPhysicalGuard`.
- Size fallback (finding 12): the payload is checked against the event
  limit and the encoded record against the replay page and occupancy room;
  nonterminal rows keep `OutputTruncated`.
  `TestInspectionSlotAppendsCommandThatFitsEachLimitUncut`,
  `TestInspectionOnlyTruncatedWithoutOutputKeepsFlag`.
- Internal disposals (finding 13): completed automatic disposals leave the
  receipt ledger. `TestInternalDisposalsLeaveNoRetainedLedgerEntries`.
- Origin recovery (finding 14): a sweep pass drains every page of sessions
  with a resolvable origin. `TestBackgroundWorkSweepFillsOriginsBeyondOnePage`.
- acpdbg (finding 15): `await_frame` scans a logically ordered view of every
  received frame, including replies and serviced agent requests.
  `TestScriptAwaitFrameMatchesRepliesAndServicedRequests`.
- Stream claim (finding 3): each execution records its newest updates-stream
  claim. The agentctl client starts and installs a dial only while that
  claim is current, checked under its install lock, so a preflight that
  stalled past a newer stream returns `ErrUpdatesStreamSuperseded` without
  closing it. `TestSupersededUpdatesStreamClaimCannotReplaceCurrentStream`;
  at the lifecycle level, `TestSupersededReconnectClaimLeavesCurrentStreamOpen`
  stalls a reconnect preflight while a newer claim installs the stream.
- Old Docker peers (finding 6): deleting an upgrade-shaped row whose
  authenticated peer predates guarded disposal stops that exact legacy
  instance and removes the exact container; an exited exact container is
  removed. Both complete the deletion, and local Docker also removes the
  per-instance session dir as the other deletion paths do. The test then
  deletes the session row as the orchestrator does after a successful stop.
  `TestDetachedDockerDeletionResolvesUpgradeShapedRows`.
- Reset race (finding 7): the inspection projection reads the live native
  session and commits under the execution's native binding gate, which a
  context reset holds while it replaces `ACPSessionID`.
  `TestInspectionProjectionSerializesWithContextResetCommit`.
- Live origin (finding 10): admission resolves the same-epoch launch origin
  (`InspectionAdmission.LiveOriginTurnID`) and an authorized effect persists
  it in its `turn_id`. Whichever applicator wins, live callback or sweeper,
  fills an unset origin from it; a settled launch submission still takes
  precedence and a stored origin is kept.
  `TestSweeperAppliesAdmissionOriginPersistedWithEffect`.
- Session deletion authorization: `DeleteSession` binds to the exact row
  that authorization approved (`SetSessionAccessSnapshotChecker`, wired to
  `AuthorizeSessionAccessSnapshot`), so a denied caller never reaches a
  session read in the orchestrator and a replacement created after
  authorization is never deleted.
  `TestSessionKeyedEntryPointsDenyForeignResources`,
  `TestDeleteSessionPreservesReplacementOfAuthorizedIncarnation`,
  `TestAuthorizeSessionAccessSnapshotReturnsOnlyAuthorizedRow`.
- Request owners (finding 4): a failed LoadSession whose request is
  cancelled (terminal teardown cancels owned operations) stops waiting for
  its FIFO cleanup barrier, so the stop's admission drain no longer waits on
  a parked update worker before it closes the adapter. The barrier stays
  queued and clears that load, keyed by a load epoch so it never clears a
  later load; successful-load bind barriers still wait, so no late bind.
  `TestLoadSession_FailureBarrierReleasesCancelledRequest`. The end-to-end
  guarded-stop scenario with a blocked append was not added as a test.

### Code review round 3 fixes

Each change has a regression test that failed before the fix.

- Retention fence (finding 1): the upgrade-shaped Docker probe is read-only.
  An old peer, an exited container, or a container already gone is cleaned
  up only under `retention.AcquireMutation` and the retained-resource check,
  after the deletion row is confirmed current and the authenticated peer is
  classified again. `TestDetachedDockerDeletionPreservesRetainedWorkspace`.
- Request owners (finding 2): terminal stop and terminal disposal close the
  exact adapter before they join request owners, so an owner parked on an
  adapter barrier (such as a successful LoadSession) is released without
  waiting for a worker blocked on journal I/O, and the native reap is not
  held behind the append. A closed adapter binds nothing late.
  `TestTerminalStopReapsBeforeParkedRequestOwnerAndBlockedAppend`.
- Reconnect lease (finding 3): a reconnect runs its transport-loss
  transition before it takes the agentctl client lease, stops retrying once
  a newer claim exists or the execution is no longer current, and
  revalidates its claim after taking the lease.
  `TestRefusedTransportLossDoesNotHoldClientAgainstStop`.
- Load replay (finding 4): replayed raw call IDs for a native session that
  is not installed yet are staged and become that scope's possibly-owned IDs
  when it is bound; an uninstalled handle still gets no live binding and no
  retirement. `TestOMPFirstLoadReplayKeepsReplayedCallIDAmbiguous`.
- Early death (finding 5): a verified death recorded before the producer's
  first receipt persists a settled placeholder producer, so the first
  receipt inherits it and commits the stream fence.
  `TestVerifiedDeathBeforeFirstReceiptFencesProducer` (SQLite, Postgres).
- Standalone continuation (finding 6): an exact detached standalone control
  disposal that returns closing, or loses its reply, arms one manager-owned
  waiter per attempt. Each pass reloads the session's row and re-dispatches
  only while that row still carries the same persisted attempt.
  `TestDetachedStandaloneClosingDisposalContinuesWithoutRestart`.
- acpdbg (finding 7): every received frame carries a unique read-loop wire
  sequence; `await_frame` orders and marks by it, so adjacent replies keep
  wire order and a step without `since` never matches a frame an earlier step
  consumed. `TestScriptAwaitFrameStartsAfterConsumedReply`,
  `TestScriptFrameHistoryKeepsWireOrderOfAdjacentReplies`.
- Tracker memory (finding 8): a raw call ID keeps one current invocation and
  a reuse count; only the structured title inputs of a plausible launch
  (async bash, eval cell, task batch) are kept; a retired scope records no
  new call IDs; held terminals drop their input; the write-only reconcile
  map is removed. `TestOMPTrackerRetainsOnlyCompactCallEvidence`.
- Admission origin (finding 9): a lifecycle test drives an inspection event
  through live projection with no callback and checks that admission
  carries the same-epoch launch turn, and none for another epoch.
  `TestInspectionAdmissionCarriesSameEpochLaunchOrigin`; removing the
  admission assignment makes it fail.

### Code review round 4

1. Both Docker executors reuse the same canonical recovery target for retention,
   revalidation, and removal. SQLite-backed tests cover metadata-only IDs
   retained by another task, with unrelated retention as a positive control.
2. ACP adapter shutdown refuses a native bind under the adapter mutex and
   propagates the refusal to the restore owner. The successful-RPC/parked-worker
   regression complements the process-level reap-before-append test.
3. A reserved reconnect cancels the predecessor's attach wait and fences the
   reported producer even if its first boundary row does not exist yet. The
   superseded socket cannot dispatch to SQL or ACK while the successor is
   still in preflight.
4. OMP load replay and unsuccessful-load poison belong to the requested native
   handle, not to the transport's other handles. Another handle's in-flight or
   failed load cannot suppress the installed handle's live job terminals.
5. Detached standalone waiters keep polling the identical guarded attempt
   after repeated response loss or receipt-persistence refusal. An explicit
   guarded target mismatch ends the waiter without establishing absence.
6. Exact engine absence gates application immediately and schedules an
   incarnation-checked durable fence even without a producer row. The first
   observation received after orchestrator restart inherits that fence.
7. Scripted debugger ordering and evidence are recorded in [work order 01](task-01-scripted-capture.md#code-review-round-4).
8. Clipping copies only the retained output/title bytes; an early terminal
   keeps its compact result rather than the provider frame.
9. A first-open Background Work outage renders the shared localized error and
   retry instead of indefinite loading. Automatic reconnect still waits for the
   matching session subscription before fetching a snapshot.

Round 4 verification:

- The focused lifecycle and ACP race run passed, including SQLite-backed Docker
  retention, the successor held in preflight (both store-write orderings), the
  current attach ACK control, and the OMP replay, attribution, and compact
  output cases. The ACP restore and process reap-before-append race checks
  also passed.
- Standalone waiter tests passed with two connection resets and a separate
  completion-store refusal. The guarded HTTP client distinguished the exact
  terminal mismatch from other 409 responses and a missing route.
- The focused SQLite and PostgreSQL 18 race run passed the late first-attach
  fence, verified absence before the first receipt, and settlement across
  producer streams. The broader store conformance run reached its deadline.
- The orchestrator race tests passed for a first receipt after restart, a
  refused fence write, an older held probe, and a live successor reusing the
  execution ID.
  A cache-only overlay reverting to the candidate scan failed the restart
  regression because no producer fence was written.
- Five focused Vitest files passed (55 tests), including first-open recovery,
  same-ID reuse, and early B. TypeScript, touched-file Oxlint, and the SQL
  architecture guard passed. The new Playwright outage tests passed against
  the real backend and SPA in desktop Chromium and on an emulated phone.
- Changed-package Go lint against the reviewed round-4 HEAD passed with zero
  findings. The normal Go lint hook exceeded its initial five-minute deadline
  and passed with a worktree-local extension. No tracked hooks were changed.
- The same-ID Playwright fixture had a 35-second wait against the default
  one-minute retirement interval. It now scopes the worker to 10 seconds
  and observes the real cleanup job before recreating the session. A
  reviewed-backend comparison with the round-4 SPA showed that a missing
  filter for terminal conversation notifications also blocked replacement
  hydration. The fixed fixture withholds those notifications and observes
  the exact replacement subscribe ACK and snapshot before delivering the
  stale frames. Desktop Chromium and the emulated phone both passed with
  no retries. A fully unmodified baseline SPA was not rebuilt.

### Code review round 5

Base: `bc97393bc630b81463178617189bc232fd92da26`. All changes are backend
recovery and delivery invariants under AC-AGENTS-BACKGROUND-WORK-012.4–.6;
there is no new rendered flow or browser-specific contract.

1. Startup correlates stopped, unresolved standalone control disposals
   separately from live adoption. Receipt refusal retains the exact waiter;
   receiptless completion requires authenticated guarded inventory and a
   successful read of the released retained journal. A replacement is not
   stopped or treated as absence.
2. Both Docker runtimes require Engine NotFound before cleaning session
   files or returning success. An affirmative legacy control deletion
   commits the exact instance/container/incarnation phase before Engine
   removal. A retry rereads the phase and rechecks workspace retention;
   missing control inventory without that phase grants no removal authority.
3. A same-producer observation beyond the current socket's handshake epoch
   triggers replay from the committed SQL cursor. A locally superseded claim
   cannot trigger this retry; the rejected frame never advances receipt,
   projection, or acknowledgement.
4. An authenticated historical projection fills only blank producer instance
   and stream evidence. It does not change epochs, generations, freshness,
   or death; startup can probe the stored owner and drain the pending prefix
   without a subsequent WebSocket.
5. The guarded remote absence transaction commits the captured producer's
   death fence alongside the stopped-row repair (or no-row disposition), even
   before the first receipt. Settlement remains asynchronous. Incarnation or
   row rotation and a refused fence write roll back the disposition.
6. Preflight runs under the reconnect reservation's context without holding
   the client lease. Only the current claim publishes startup errors,
   cumulative ACKs, or inspection retries. A retry must still own its source
   claim when reserving the next dial.

Round 5 regression evidence:

| Finding | RED observation | GREEN regression |
|---|---|---|
| 1 | `TestRestartedDetachedStandaloneDeletionResumesExactControlDisposal` timed out on the stopped row. | That test and `TestStandaloneStartupDisposal{ReceiptSurvivesFirstSQLRefusal,AfterHelperRestartRequiresJournalRelease,LeavesReplacementFenced}` passed. |
| 2 | `TestDetachedDockerDeletionRequiresEngineAbsenceAfterControlDisposal` returned success during concurrent removal for exited containers and could not retry a refused removal after control disposal. | Both runtime matrices passed, including `TestDetachedDockerMissingLegacyInventoryDoesNotAuthorizeEngineRemoval` and `TestDetachedDockerDeletionPreservesRetainedWorkspace`. |
| 3 | `TestCurrentInspectionStreamRecoversAfterLateOldServerAttach` never reached replay. | Replay reached the next socket and ACK followed SQL projection. `TestInspectionAttachSupersededWhileSuccessorInPreflight` also passed. |
| 4 | `TestResumedBootstrapHTTPReceiptProjectsHistoricalObservation` persisted a blank instance ID. | HTTP replay, `TestHistoricalReceiptFillsOnlyBlankProducerIdentity` on both SQL engines, and `TestHistoricalReceiptReleasesStartupProducerGateWithoutWebSocket` passed. |
| 5 | `TestRemoteRecoveryConfirmedAbsenceSettlesGuard` committed STOPPED but no producer fence. | Manager startup, `TestRemoteAbsenceDispositionFencesFirstReceipt` on both SQL engines, `TestExactRuntimeAbsenceFencesBeforeFirstObservationAcrossRestart`, and `TestInstanceAbsenceDoesNotFenceSuccessorReusingInstanceID` passed. |
| 6 | `TestSupersededReconnectClaimLeavesCurrentStreamOpen` published the delayed cursor error on the current startup. | That test, `TestInspectionPreflightRetriesOnlyWhileItsClaimIsCurrent`, and `TestRefusedTransportLossDoesNotHoldClientAgainstStop` passed. |

Focused `go test -trimpath -race -p=4 -count=1 -v -run <named regressions>`
passed in `internal/agent/runtime/{lifecycle,agentctl}`, `internal/agent/docker`,
`internal/orchestrator`, `internal/task/repository/sqlite`, and
`internal/agentctl/{journal,server/api,server/process}`. PostgreSQL 18.7 ran
the storage cases, including
`TestPostgresRepairExecutorRunningDeadIfOwnerCurrentSerializesOwnerAndDeliveryChanges`.
The earlier broad store-conformance timeout remains not green and was not
re-run. No live Docker matrix or Playwright run was needed for these
backend-only regressions; Docker lifecycle coverage used the Engine HTTP
boundary for both local and remote runtimes. `make fmt` formatted Go and
timed out during unrelated web formatting; changed Go files were formatted
with `gofmt`.

`go run -trimpath ./cmd/sqlguard ./internal` passed. The first changed-package
lint attempt exceeded its 12-minute package-load deadline; it was not a pass.
The standalone 25-minute lint retry also timed out; neither run is counted
as a lint pass.
The first normal hook run reported three cyclomatic-complexity findings and
one Staticcheck finding in a test barrier. The targeted lifecycle race run
passed again after addressing all four.

### Code review round 6

Base: `6be62d2ea4354fbcd0747974b8e7e35aca6741ec`.
These backend recovery changes implement AC-AGENTS-BACKGROUND-WORK-012.4–.6.

1. Authenticated Remote Docker inventory with a stopping or errored child is
   present but unsettled. It cannot repair the runtime row or fence the helper.
   The same producer can attach once its child is ready.
2. Both Docker launch shapes preserve the guarded producer returned by create.
   Docker reconnect or recovery takes replacement evidence from the authenticated
   peer; producer checkpoint writes compare the observed runtime row and
   session incarnation. The absence transaction uses the attempted row, not
   the reusable instance ID. It rejects a changed container, peer ID, or SSH
   target.
3. Legacy DELETE requires a durable cleanup claim before dispatch. It binds
   one full Engine container and one session incarnation after authenticated
   inventory and a retention check. Following a lost reply, authenticated
   empty inventory or an exited/absent container can complete that claim.
   No claim means a legacy 404 still cannot authorize Engine removal.
4. Tracked standalone terminal stops checkpoint the control-disposal phase
   before reusing the attempt ID on the control endpoint. Startup recovers
   it as cleanup-only: guarded receipt, or authenticated absence plus
   successful released-journal evidence. A locked journal or a replacement
   supplies neither.
5. Startup can read the exact stopped Docker or Remote Docker producer using
   the persisted delivery incarnation, container, and authenticated control
   inventory. It neither consumes a bootstrap nonce nor opens agentctl status
   or a WebSocket. A positive read only opens the historical effect gate;
   it does not restore live freshness. A failed or stale read is inconclusive.

Confirmed RED evidence:

- `TestRemoteDockerUnsettledChildPreservesExactHelper`: both `stopping` and
  `error` incorrectly wrote `SettledAt` in the real SQLite absence path.
- `TestFreshDockerLaunchPersistsProducerBeforeFirstStream` with the original
  create path overlaid: the actual inventory producer was nil for both Docker
  runtimes, before the first stream.
- `TestLegacyDockerCleanupSurvivesInterruptedControlPhase`: both runtimes
  failed to finish after a lost reply; both had already sent DELETE when the
  SQL phase write was refused.
- Reviewer's `TestRound6RecoveredTrackedDisposalAfterHelperRestart` reproduced
  receiptless tracked disposal stuck at startup. The reviewer reproduction
  was not rerun merely to reconfirm.

Coverage boundaries:

- The Engine and agentctl transport tests use authenticated HTTP fixtures.
  The stopped-producer startup test runs the real lifecycle probe,
  orchestrator settlement/sweeper, SQL projection, and a bbolt ACK without
  Resume or a WebSocket. A separate lifecycle matrix exercises both Docker
  runtime shapes, including a target change during the inventory read.
- A recorded legacy claim is not permission to reissue an ID-only DELETE.
  If the helper still lists an instance after an interrupted request, cleanup
  stays fenced; legacy inventory cannot distinguish an undispatched request
  from a replacement with the same IDs. The lost-response regression models
  a DELETE that actually removed its instance.
- No new browser flow. The earlier broad conformance run was not green and
  was not rerun. No live Docker/SSH matrix was run in round 6.

Verification:

- Final lifecycle and agentctl-client regressions passed with
  `go test -trimpath -race -p=4 -count=1 -tags fts5 -v -run <round-6 regressions>`.
  This includes the authenticated recovery/rotation control, create through
  Engine and control HTTP plus SQL absence, both legacy interruption matrices,
  and tracked standalone recovery using real released/locked journals.
- The final orchestrator and repository regressions passed with the same
  flags and `-p=8`. SQLite and PostgreSQL 18.6 both ran the exact metadata CAS
  and first-receipt absence cases; PostgreSQL also ran the concurrent owner
  and delivery lock test. The ACKed stopped-local-Docker effect completed
  automatically at startup with historical `unknown` freshness.
- `go run -trimpath -p=8 ./cmd/sqlguard ./internal` passed. Changed Go files
  were formatted; `make fmt` completed backend formatting but timed out in
  repository-wide web formatting.
- The startup sweep's baseline overlay timed out compiling the orchestrator;
  no independent RED result was recorded for that test.
- The first stock pre-commit run caught four complexity violations and one
  capitalization violation missed by the patch-filtered lint invocation.
  Split the checks without changing the owner predicates or SQL; the stock
  hook is the lint gate.
- The post-lint-refactor race run passed the inspection attachment,
  recovery/rotation, retained inventory, startup sweep, and SQLite metadata
  CAS cases. The PostgreSQL metadata CAS also passed after correcting the
  disposable server's socket path to match the test DSN.

#### Round 6 connected acceptance evidence

The follow-up changes tests only; all cases use the behavior in
`52a503fabf917483c95cd7ec888efe8049953fe5`.

- `TestFreshRemoteDockerLaunchFencesFirstHistoricalObservationAcrossRestart`
  uses the producer returned by the production launch/bootstrap path against
  Engine and agentctl HTTP fixtures, then persists it. There is no producer
  row in SQL before Engine NotFound. A fresh lifecycle manager runs the exact
  absence repair. A reopened SQL repository plus the production observation
  applicator then commit the first historical `running` receipt as `ended`,
  completing its effect.
- `TestStartupSweepsAcknowledgedRetainedDockerObservationWithoutResume`
  runs the same SQLite, bbolt ACK, and orchestrator startup flow for local
  Docker and Remote Docker. The latter uses the production pinned SSH
  connection, Docker stdio transport, and agentctl port forwarding against
  loopback fixtures. A mismatched authenticated producer must leave the
  effect pending; an exact stalled producer lifts that gate and the sweeper
  completes the effect as historical `unknown` without attach, WebSocket,
  bbolt-backed status, or Resume.
- `TestLegacyDockerCleanupDoesNotRetryUnobservedDelete` drops the control
  transport before applying the first DELETE for both Docker runtimes.
  The durable claim survives. The interrupted instance is still listed,
  so restart neither reissues DELETE nor mutates the Engine or removes the
  session directory. The delivered-but-lost positive case still completes.
  There is no safe legacy proof that a listed instance is the original
  rather than a replacement, so cleanup must stay fenced in this case.

Focused Go race checks passed with `-trimpath -race -p=4 -count=1 -tags fts5 -v`:

- `./internal/agent/runtime/lifecycle`, selecting the two fresh launch tests
  and both `TestLegacyDockerCleanup` tests. The connected Remote Docker
  scenario imports the production observation service from external-package
  tests to avoid the lifecycle package's reverse test import cycle.
- `./internal/orchestrator`, selecting
  `TestStartupSweepsAcknowledgedRetainedDockerObservationWithoutResume`, passed
  both runtime subtests. The mismatch-then-match control proves the gate
  depends on the authenticated inventory, not merely a reachable Engine.
- Stock pre-commit identified unchecked close results in the loopback SSH
  fixture. Make the intentional close-error discard explicit; no production
  code or fixture I/O changed.

No SQL changes, live Docker daemon, broad conformance rerun, or baseline
overlay rerun in this follow-up.

### Code review round 7

Scope: AC-AGENTS-BACKGROUND-WORK-012.6. Recovery, explicit stop and session
deletion, and restart without Resume. No change to prompt or queue admission,
workflow transitions, or frontend behavior.

- **1 — Remote Docker recovery:** the producer checkpoint follows authenticated
  session association and delivery evidence. The control inventory and session
  association must name the persisted queue incarnation; delivery must name the
  same producer. The checkpoint retains row/version and exact target CAS.
  Teardown-only recovery restores the saved attempt instead of republishing
  producer metadata. `TestRemoteDockerRecoveryRefreshesAuthenticatedProducer`
  was RED on refused association, wrong incarnation, and producer disagreement:
  the old implementation overwrote the row with the candidate. The same test
  now covers exact Engine absence after each decision; the fence uses the
  checkpointed producer, not the rejected candidate.
- **2 — Pending Remote Docker stop:** reconnect only for teardown using the
  same recorded container, pinned SSH target, execution, helper, producer and
  queue incarnation. Persist the attempt before guarded operations and retain
  it across an uncertain reply. A detached owner has no live ACK stream; the
  documented disconnected loss limit applies. A guarded receipt is not Engine
  absence. Confirm exact Engine disposition, fence the producer, and checkpoint
  completion before allowing session deletion. `TestPendingRemoteDockerDeletion`
  cases were RED: deletion returned success after an unqualified stop, the
  live rotation also returned success, and the absent rotation entered cleanup
  for the old target. Coverage includes ordinary stop retaining its helper and
  `TestDeleteSessionWaitsForPendingRemoteDockerDisposal` through real orchestrator
  deletion, authenticated agentctl HTTP, and the SSH Docker transport.
- **3 — Detached RUNNING local Docker:** a post-recovery row does not by itself
  identify a tracked process. Probe only the unclaimed exact owner with a
  bounded control-inventory read; do not attach, reopen admission, or read the
  journal. `TestStartupSweepsAcknowledgedRunningLocalDockerObservationWithoutResume`
  was RED for both controls: the live case never reached authenticated
  inventory and the absent case left the ACKed effect pending. The startup
  harness uses SQLite and an actual bbolt ACK. It distinguishes historical
  `unknown` after exact liveness from `ended` under a durable absence fence.
  The lifecycle matrix also rotates the target during the inventory read.

Verification scope: changed Go files only; focused race checks on lifecycle,
orchestrator and task storage. The existing metadata CAS and first-receipt
death fence cases passed on SQLite and PostgreSQL 18.7. PostgreSQL also passed
inspection apply and concurrent settlement. No SQL statements, schema, or
migrations changed. No live Docker Engine/SSH runtime matrix, browser changes
or Playwright run, OMP provider captures, or broad conformance rerun.

Focused race run: `go test -trimpath -race -p=4 -count=1 -tags fts5 -v`,
with the regressions above plus fresh launch absence, detached guarded and
legacy Docker deletion, retained-stop and exact-container fallback, Plugin
Remote checkpoint refresh, and the orchestrator's existing deletion claims.
The orchestrator matrix and all new lifecycle regressions passed. The existing
Remote Docker teardown-only fixture initially attached before it had a saved
row/version; it now starts from the persisted row and hydrates the transient
credential separately, as recovery does.
The focused rerun of `TestRemoteDockerRecoversExactTeardownWithoutStatus`
passed all three subtests against the saved row. The opt-in live Engine case
in the combined selector was skipped (`KANDEV_TEST_REMOTE_DOCKER` unset).

Changed-package Go lint with a 12-minute deadline timed out during package
loading. The first hook run also timed out during package loading and flagged a
lifecycle import; the callback now reads the captured incarnation through the
public runtime seam. The retry changes only the local Go lint deadline
(five to 25 minutes), not the hook set or lint scope.
`python3 -B scripts/lint-architecture.py --all` passed after the repair.
The extended hook run exposed complexity and file-size thresholds. The
detached claim moved unchanged into the Docker teardown file; smaller checks
retain the same owner predicates and guarded stop protocol.
Task-specific checks superseded repository-wide `make fmt` and
`make typecheck test lint`; changed files were formatted with `gofmt`.
After the final Go lint refactors, the focused lifecycle and orchestrator
race matrix passed, including the recovery, deletion, retained-stop,
fallback, target-rotation, and startup ACK cases.
The remaining complexity warning on retained-stop completion was resolved by
dispatching exact pending-owner completion separately from generic retention.

### Code review round 8

- **1 — Recovered producer ownership (012.6):** running and stopped Remote
  Docker recovery use durable adoption's generation, native session, and
  stream validation before publishing a different producer. The metadata
  CAS rechecks the committed generation and SQL stream owner under the
  delivery write locks. The baseline regression wrote the obsolete UUID
  for both child states and when the generation rotated at the write.
- **2 — Unreportable Remote Docker stop (012.6):** authenticated instance
  404 can stage or resume an exact terminal attempt, not prove disposal
  or authorize legacy stop. Re-probe the saved target for guarded inventory
  and receipts, including after the forwarding session drops. The baseline
  did not stage the initial 404, could not finish an expired attempt, and
  reused the unavailable port after accepting a guarded stop.
- **3 — Detached RUNNING local Docker (012.6):** the startup liveness probe
  remains read-only. Under the deletion token, an unclaimed RUNNING row
  can persist exact absence and stop without mutating Engine. Live and
  rotated rows remain untouched. Baseline `DeleteSession` rejected the
  absent row after the SQLite and bbolt startup sweep had settled its ACK.
- **4 — Legacy SSH bind source (012.6):** exact Engine readback precedes
  directory deletion. Direct and detached cleanup recheck the captured
  SSH claim and any persisted owner immediately before the SSH mutation.
  Baseline returned success while Engine removal was still in progress;
  the regression observes the actual SSH command in each outcome.

The RED overlay used round-8 base `0b1ff369c8b` production lifecycle files
with the regressions above. Focused GREEN evidence used
`go test -trimpath -race -p=6 -count=1 -tags fts5 -v`:

- Lifecycle: `TestRemoteDockerRecoveryRefreshesAuthenticatedProducer` passed
  on its targeted rerun with the positive control attaching a real WebSocket.
  The combined run passed the pending 404, mismatch, tunnel receipt, Engine
  readback, rotation, detached teardown, redial, and legacy SSH mutation
  cases. Its only failure was the earlier positive-control fixture, which
  tried to restart from an inventory row the fixture's explicit stop removed.
- Orchestrator: `TestStartupSweepsAcknowledged.*DockerObservationWithoutResume`
  and `TestDeleteSessionWaitsForPendingRemoteDockerDisposal` passed. The
  RUNNING fixture exercised absent, live, and rotated targets through
  actual `DeleteSession` with SQLite and an ACK in bbolt.
- Storage: `TestCheckpointExecutorRunningMetadataRejectsRotatedOwner` and
  `TestRecoveredDockerProducerCheckpointRejectsStaleDelivery` passed against
  SQLite and disposable PostgreSQL 18. No schema or migration changes.

Changed Go files were formatted with `gofmt`.
`go run -trimpath ./cmd/sqlguard ./internal` and
`python3 -B scripts/lint-architecture.py --all` passed. The opt-in live
Docker/SSH fixture was skipped (its prebuilt image was unavailable). No
browser, Playwright, provider capture, or broad conformance run.

The local lint invocation uses `scripts/lint-go-changed` for the modified
Go files. Its comparison base and hook set are unchanged; only the local Go
lint deadline was extended from five minutes to 25 minutes. The first
analysis was superseded by smaller Docker claim and validation functions.
The final focused race matrix passed all three packages. The first normal
commit attempt passed gofmt and architecture lint but its Go hook timed
out during package loading. Changed-package lint with the 25-minute
deadline then completed with zero issues.

### Code review round 9

Base: `27d8cb8be8a6fd853aa00219e2e3d8299cbfc5d1`. All four regressions
cover AC-AGENTS-BACKGROUND-WORK-012.6.

1. `TestRound9ControlInventoryReceiptWhenInstanceForwardIsUnavailable`:
   authenticated control inventory can confirm the saved producer, incarnation,
   child and attempt without a per-instance forward. The confirmation still
   requires a separate Engine disposition before disposal. The exact case
   was RED because the forward error prevented confirmation; receipt and
   owner rotation controls do not authorize any Engine mutation.
2. `TestRound9PendingOrdinaryRemoteStopStagesUnreportableExactOwner`: an
   authenticated 404 with no reported replacement stages one retained stop
   and its first unavailable report. Keep its absolute deadline across
   restart. A later exact stop keeps the helper; an expired unreportable
   attempt needs exact Engine readback. The first call was RED because no
   attempt was persisted. Mismatch and target rotation cannot authorize
   fallback.
3. `TestRound9StoppedReplacementDoesNotStrandOldProducer` and
   `TestRecoveredDockerProducerCheckpointRejectsStaleDelivery`: replacement
   fences the displaced producer in the same SQL transaction, then schedules
   only its pending effects and open rows for settlement. The stopped child
   does not need to attach again. Before the fix a successful replacement
   had no fence on either SQLite or PostgreSQL. Rejected ownership proof
   and a failed fence write cannot partially commit replacement.
4. `TestRound9RestartAfterEngineRemovalCleansTrackedRemoteLegacyBindSource`:
   exact Engine absence permits the missing SSH cleanup before recording
   disposal. The retention gate, exact row and incarnation checks also apply
   to tracked and detached STOPPED attempts. The real SSH command was
   missing in the RED cases; the pre-fix path also completed through target
   rotation and retention instead of leaving disposal unresolved.

The focused storage race run passed the exact-row and delivery-owner CAS
tests on real SQLite and disposable PostgreSQL 18.6. A unique-index
constraint rejected the death-fence write after the metadata update;
both databases preserved the old metadata and version, and a subsequent
unobstructed CAS committed both changes. `go run -trimpath ./cmd/sqlguard
./internal` passed.

Focused GREEN verification, from `apps/backend` with the disposable PostgreSQL
DSN set:

```bash
cases='Round9|RemoteDockerRecoversExactTeardown|RemoteDockerRecoveryRefreshesAuthenticatedProducer|PendingRemoteDocker|DeleteSessionWaitsForPendingRemoteDockerDisposal|StartupSweepsAcknowledged.*DockerObservationWithoutResume|RemoteDockerLegacyDirWaits|Detached.*Docker|GuardedDockerFallback|RecoveredDockerProducerCheckpoint|CheckpointExecutorRunningMetadata|ProducerFenceSettlesPendingOwner|FencedDockerProducerSettles'
go test -trimpath -race -p=12 -count=1 -tags fts5 \
  ./internal/agent/runtime/lifecycle ./internal/task/repository/sqlite \
  ./internal/orchestrator -run "^Test($cases)" -v
```

All three packages passed the selected cases. `gofmt` on the changed Go
files, `git diff --check`, and `python3 -B scripts/lint-architecture.py --all`
also passed.
After extracting linter-flagged branches and enforcing the saved incarnation
when resuming a tracked receipt, the focused lifecycle race rerun passed
all four round-9 tests plus pending stops, detached Docker, exact Engine
fallback, and legacy bind cleanup.
The first normal hook run hit the Go lint package-loading deadline. The
retry uses the same installed hooks, rule set and package selection; a
worktree-local launcher raises only the Go lint timeout from 5m to 25m.

No schema or migration changes. Tests use authenticated HTTP, a recording
Engine and SSH server, and actual SQLite and bbolt state. No browser,
Playwright, provider capture, live Docker/SSH runtime, or broad conformance
claim.

### Code review round 10

Base: `985d35db4614c86e47b18dc534a412ee9806b5a3`. Both fixes cover
AC-AGENTS-BACKGROUND-WORK-012.6 and the
[owning teardown design](../../specs/agents/system-design/background-work-omp-teardown.md).

1. `TestRound10RemoteDockerRetainedEvidenceSurvivesUnavailablePeer`: the
   expired, child-qualified retain incorrectly fell back on an instance
   forward's 503 despite exact authenticated `closing` in control inventory.
   The former backend also forgot a producer refusal: a new backend seeing
   authenticated 404 and empty inventory would stop the container. Both
   failures returned success on RED. Retain now checkpoints exact attempt
   state and typed identity rejection on the saved row and queue incarnation
   before fallback. Neither case mutates Engine, disposes of the helper, or
   fences the producer. An exact reap receipt still completes the retained
   stop without the instance forward, and a genuinely unreportable owner
   still permits the authorized exact Engine stop after expiry.
2. `TestRound10StartupRestoresTrackedRemoteDockerRetain`: real
   `Manager.Start` against SQLite did not restore the waiter on RED for
   either an exact running container with authenticated 404/empty inventory
   or an already exited container. Startup now recaptures the exact claim
   on the same saved attempt and absolute deadline. An Engine stop-only
   outcome commits the stopped row without marking disposal or producer
   death. The Resume admission check refuses before that commit and accepts
   after it. Engine read barriers rotate the saved SSH target or queue
   incarnation; neither successor receives a stop or a fence.

The focused GREEN race matrix covered lifecycle recovery, retained and
terminal Docker stops, proven Engine absence before SSH cleanup, and
orchestrator startup/deletion. Storage race checks passed on SQLite and
disposable PostgreSQL 18.7: exact metadata/completion CAS rejects rotation,
recovered producer checkpoint rejects stale delivery, and producer fences
settle only the selected owner. From `apps/backend`, with the disposable
PostgreSQL DSN:

```bash
cases='Round10|Round9|RemoteDockerRecoversExactTeardown|RemoteDockerRecoveryRefreshesAuthenticatedProducer|PendingRemoteDocker|DeleteSessionWaitsForPendingRemoteDockerDisposal|StartupSweepsAcknowledged.*DockerObservationWithoutResume|RemoteDockerLegacyDirWaits|Detached.*Docker|GuardedDockerFallback|RetainedDockerStop|UnreportedRetainedStop|SealedRetainedStop|RecoveredDockerProducerCheckpoint|CheckpointExecutorRunningMetadata|ProducerFenceSettlesPendingOwner|FencedDockerProducerSettles'
go test -trimpath -race -p=6 -count=1 -tags fts5 \
  ./internal/agent/runtime/lifecycle ./internal/task/repository/sqlite \
  ./internal/orchestrator -run "^Test($cases)" -v
```

The final lifecycle and orchestrator race rerun passed the round-10 and
round-9 regressions, retained-stop and terminal fallback controls, detached
Docker, SSH cleanup ordering, and `DeleteSession` pending disposal. It used
the same Go flags, limited to those two packages and those scenarios.
Formatting used `gofmt` on the changed Go files. Specification lint and the
documentation catalog validator passed.
After the final control-classification extraction, the lifecycle selector
`^Test(Round10|Round9|PendingRemoteDocker|RemoteDockerRecoversExactTeardown)`
passed again with the same Go flags. Changed-package Go lint passed with
zero issues. Only its local deadline was extended from five to 25 minutes;
package selection, comparison base, and lint rules were unchanged.

No production SQL, schema or migrations changed. No browser, Playwright,
live Docker/SSH runtime, provider capture, or broad conformance claim.

### Code review round 11

Base: `fcb0e1826a1d0353f0455a06f9e2e19b89d346f0`.
These fixes cover AC-AGENTS-BACKGROUND-WORK-012.6 and the
[owning teardown design](../../specs/agents/system-design/background-work-omp-teardown.md).

1. `TestRound11StopOnlyExitIsNotProducerDeath` drives a real retained
   Stop through Engine stop/readback, then restarts the manager with a
   journal-ACKed inspection effect. The local RED classified `exited` as
   producer death. The detached probe and autonomous recovery now keep
   `exited` distinct from exact Engine `NotFound`. A stopped row and its
   ACKed effect stay unfenced until the Engine proves absence.
2. `TestRound11ExpiredRetainControlUnavailable` and
   `TestRound11FirstAvailabilityObservationAfterChildCheckpoint` cover
   missing forwards, typed 503s, authenticated 404 followed by an
   unavailable list, and the crash window between the child checkpoint
   and the first report. The first outage is saved under the same claim
   and deadline; an outage cannot erase a positive attempt observation
   or refusal. `TestRound11RefusedRetainCannotFallBackOnLaterOutage`
   covers authenticated 401, 403, and wrong attempt, including a later
   restart and an exact reap control. The SSH target-rotation control
   changes the row during the post-stop Engine readback; it must not
   complete the newer row.
3. `TestRound11RestoresRetainedStopOfCancelledSession` uses public
   `Executor.Stop` to commit `CANCELLED`. It restarts `Manager` against
   the real task-service snapshot and executor row, both inline and
   deferred. Only the matching retained teardown resumes. A rotated
   incarnation cannot acquire its claim, and the continuation cannot
   admit an agent prompt or open a delivery stream.
4. `TestRound11IdleFallbackDoesNotReclaimSuspendedRowOnNextRestart`
   exercises a successful stop and a crash between Engine stop and the
   suspension SQL commit. Completion records `Suspended` and clears the
   exact retained attempt in the same statement, preserving the resume
   token and producer without disposal. On restart Resume passes both
   admission gates, without a second Engine stop. The SQL regression
   `TestDockerIdleSuspensionCompletionIsAtomicAndOwnerQualified` checks
   the phase, stale row version, queue incarnation, and preserved fields.

The reviewer reported RED for all five named round-11 scratch tests.
The checked-in variants use verified cache-drive scratch space and
exercise the actual manager, control HTTP, stopped/absent Engine replies,
and SQL boundaries. The SQL guard (`go run -trimpath ./cmd/sqlguard ./internal`)
passed. No schema or migration changed.

Real SQLite and disposable PostgreSQL 18.6 both passed the exact
metadata checkpoint, producer checkpoint, idle completion, and executor
ownership conformance cases under `go test -trimpath -race -p=6
-count=1 -tags fts5`. Specification lint, the documentation catalog
validator, and the architecture check passed.

The final modified lifecycle and orchestrator regressions passed with
`go test -trimpath -race -p=6 -count=1 -tags fts5`: lifecycle selector
`^Test(Round11|UnreportedRetainedStop|SealedRetainedStop)` and orchestrator
selector `^TestRound11`. Earlier checks against the same production code
also passed the selected round-9/10, detached and pending Docker, producer
settlement, guarded fallback, and ControlClient coverage. The local Docker
sealed-stop control now gets a real exact Engine `NotFound` readback; a
stop-only fake no longer claims the producer died.

Changed Go files were formatted. The normal pre-commit Go lint uses the
unchanged package selection, comparison base, and rule configuration; its
invocation-local timeout is extended from five to 25 minutes. No browser,
live Docker/provider run, or broad conformance claim.

### Code review round 12

Base: `840863364c6c029c23e98bca11bc1a7d67b5c82f`.
Scope: AC-AGENTS-BACKGROUND-WORK-012.6 and the
[owning teardown design](../../specs/agents/system-design/background-work-omp-teardown.md).

1. `TestRound12DetachedIdleCompletionRefusesRotatedIncarnation` drives
   public `SuspendIdle` and the cold Resume entry point through real SQLite.
   The exact row/version/incarnation transaction publishes `Suspended` and
   consumes a non-disposed guard together. The same transaction reconciles
   an already suspended upgrade-shaped row before Resume may pass. A
   rotated session or target cannot reuse the old attempt.
2. `TestRound12CancelledDrainOnlyRecovery` exercises public Stop and the
   task-service snapshot with inline and deferred startup. The exact
   terminal drain successor owns teardown only, even after `CANCELLED`.
   `TestRound12DrainOnlyStopCompletesDurableDisposition` covers ordinary and
   idle retries after the drain checkpoint and after Engine readback;
   `TestRound12DrainOnlyDisposalRequiresEngineAbsence` distinguishes an
   authorized removal from exit or an in-progress removal. A stop-only
   executor decision does not issue a terminal drain on a verified reap
   with an auxiliary cleanup error.
3. `TestRound12LocalStopOnlyCrashRestoresDisposition` crosses Engine Stop,
   backend restart, the SQLite completion transaction and the public
   resume-admission fence. Engine `exited` completes only the qualified
   stop-only claim on the observed row, with the resume data intact and
   without another stop, removal, or producer fence. Target and incarnation
   rotation controls leave their rows unchanged.
4. `TestRound12NonceOnlyControlHandshakeAvailability` uses real HTTP
   nonce-only bootstrap. Structured and unstructured error bodies retain
   typed status; at expiry an unreported 503 permits stop-only handling,
   while a 403 survives later 503s and restart. An authenticated exact
   receipt resolves the refusal without legacy fallback or Engine mutation.
   The drain-only disposal control also retains a saved refusal across
   an expired attempt's 503; RED previously allowed exact removal.

Local RED reproduced the stale idle phase/Resume admission, missing
`CANCELLED` drain recovery, success with uncommitted drain-only disposition,
the unresolved local Docker exit, and lost typed handshake statuses. The
auxiliary-cleanup control also failed to finish a qualified stop-only reap.

`go run -trimpath ./cmd/sqlguard ./internal` passed. The focused
`-trimpath -race -p=4 -count=1 -tags fts5` ownership run passed on real
SQLite and disposable PostgreSQL 18.6: metadata checkpoint and rotation,
both idle completion tests, qualified recovered-producer checkpoint, and
`TestExecutorOwnershipStoreConformance`. No schema or migration changed.

`make fmt` and `make typecheck` passed with Node 24; typecheck required an
8 GiB Node heap after the default heap exhausted. Generated typecheck
inputs and build-info used verified cache-drive storage. Web, harness,
specification, and architecture lint and the documentation catalog
validator passed. No UI contract changed; the Go integration checks own
the restart, Engine, and durable admission boundaries. No new Playwright
case or live Docker/SSH/provider run.

The focused race matrix passed. From `apps/backend`:

```bash
cases='Round12|Round11|Handshake|UnreportedRetainedStop|SealedRetainedStop'
cases+='|RestartedIdleSuspension|RetainedDockerStopReleases|TerminalContainerFallback'
cases+='|GuardedDockerFallback|LocalDockerRecoversExactTeardown|DeleteSessionWaitsForPendingRemoteDockerDisposal'
go test -trimpath -race -p=4 -count=1 -tags fts5 -timeout=5m \
  ./internal/agent/runtime/lifecycle ./internal/agent/runtime/agentctl \
  ./internal/orchestrator -run "^Test($cases)"
```

An earlier 90-second combined race run timed out
while Round 9 was creating a SQLite fixture; that broader run is not a pass.

The separate repository-wide `make test` attempt did not pass. Backend
packages reported assertion failures and package timeouts, and the invocation
timed out before the web, CLI, and script targets. This does not certify the
full suite or broad persistence conformance.

The standalone startup failure is a pre-existing disposed-row cleanup race.
`TestStandaloneStartupFinishesPersistedGuardedTeardown` missed the existing
five-second assertion at `d34fe51827` in the Make run and in isolation. The
unmodified test passed once at immutable parent `840863364c` with the same
isolated race flags. A scratch-only receipt-ACK barrier then separated the
two transitions at both revisions: SQLite contained the exact STOPPED row
with the saved attempt marked `Disposed` before ACK; after ACK and waiter
completion, that row was absent. The generic stop cleanup deletes a stopped
row without a resume token, so the 20 ms poll can miss the committed receipt.
No production change or relaxation of the test predicate or timeout.

The other lifecycle failure in the saved Make log was the package-wide
10-minute deadline just as
`TestManager_RestartAgentProcess_StopErrorIsNonFatal` entered
`Client.WaitForReady`. That process-only restart path reaches none of the
round-12 teardown or nonce-handshake changes. Runtime agentctl finished
green; orchestrator and task SQLite had no terminal package result in that
log. No other failure was attributable to a round-12 path in the saved log;
this is not a classification of every failure or an additional suite pass.

The normal commit hook initially reported Go complexity and file-size
violations. The teardown helpers were split without changing the owner or
disposition checks. The retry changes only the local Go lint deadline;
the hook set, package selection, comparison base and rules are unchanged.

### Round 13: idle Resume

- Non-Docker Resume accepts the saved confirmed, suspended idle stop and
  still refuses its in-progress predecessor. Docker Resume still requires
  exact disposition reconciliation.
- Remote Docker startup consumes an upgrade-shaped STOPPED/Suspended
  `DrainOnly` attempt with an answered report only after the pinned Engine
  reports exit and the existing owner/version/incarnation CAS succeeds.
  The container and resume token are preserved; the test observes no
  Engine mutation.
- The new non-Docker case reached the closing gate on the original code;
  final fixture uses the repository phase CAS to persist suspension.
  The remote Docker case failed with `ErrExecutionTeardownClosing` before
  the fix. Both passed under `-race` with
  `TestRestartedIdleSuspensionUsesPersistedDisposal` and
  `TestRound12DrainOnlyStopCompletesDurableDisposition`.

### Round 13: local Docker exit after authorized removal

- RED: `TestLocalDockerRestartsAuthorizedRemovalOfExitedContainer` got
  `ErrExecutionNotFound`; startup had not restored a continuation for the
  confirmed terminal attempt and exited Engine target.
- GREEN under `-race`: the same test and
  `TestRound12LocalStopOnlyCrashRestoresDisposition` and
  `TestLocalDockerRecoversExactTeardownWithoutStartingContainer`.
  The terminal case removes the exact target and fences the producer only
  upon Engine absence. Guarded session-file cleanup also waits for absence;
  exit alone still completes only stop-only disposition.

### Round 13: local Docker control availability

- RED: after Health succeeded and nonce authentication returned 503, the
  local continuation did not settle when the exact control receipt became
  available.
- GREEN under `-race`: `TestLocalDockerRetriesUnavailableNonceUntilExactControlReceipt`
  covers both startup 503 and startup 403 followed by 503 past the deadline.
  The second case persists the refusal, neither case mutates the Engine,
  and the authenticated exact receipt completes the stop without the
  instance forward. `TestRound12NonceOnlyControlHandshakeAvailability`,
  `TestLocalDockerRecoversExactTeardownWithoutStartingContainer`, and
  `TestLocalDockerRestartsAuthorizedRemovalOfExitedContainer` also passed.

### Round 14: local Docker and unsequenced inspection

The four corrections exercise AC-AGENTS-BACKGROUND-WORK-012.6 at the public
Stop, startup recovery, and event application boundaries. No new UI flow,
provider capture, steering, or prompt-admission behavior is included.

1. **Authenticated control evidence.** RED: public Stop returned success with
   an expired saved outage while exact running or closing evidence (or a
   conflicting child receipt) was present and the instance forward was
   missing. The local continuation now checkpoints new active evidence before
   attempting that forward and persists refusal separately from outage. The
   same SQLite attempt survives a 503 and backend restart without an Engine
   mutation, disposal, or producer fence; a matching reap completes the
   retained stop. `TestLocalDockerRetainedControlEvidenceSurvivesUnavailablePeer`.
2. **First qualified outage.** RED: Health succeeded and the saved-nonce
   handshake returned 503, but the exact recovered attempt stayed unobserved.
   The existing row/incarnation/target/attempt CAS now persists the first
   qualified outage without moving the deadline. The expired case commits
   STOPPED after one exact Engine stop, without removal or death fencing.
   The pre-expiry and active/refused cases do not mutate the Engine.
   `TestLocalDockerFirstQualifiedOutageAfterRestart`.
3. **Local cleanup after Engine absence.** RED: startup fenced the producer
   and committed disposal while the populated session root still existed;
   retention did not veto completion. Startup uses the exact absence
   continuation to check retention and revalidate the captured row, target,
   version, and incarnation before removing the root. The test checks the
   filesystem before producer fencing and preserves files without fencing on
   target/incarnation rotation, retention, and stop-only exit.
   `TestLocalDockerRestartCleansExactAbsentSessionRoot`.
4. **Legacy native binding.** RED: the real context reset committed before
   the unsequenced event's authorized workload write. Legacy admission and the
   conditional write now use the durable path's native-binding gate.
   Publication of the committed projection runs after releasing the gate.
   Stale native events cannot create or modify rows in the successor
   context; same-binding observations and qualified retired-scope updates
   still apply. `TestLegacyInspectionCommitSerializesWithNativeReset`.

The red run used `go test -trimpath -race -count=1 -run` with the four named
regressions in `./internal/agent/runtime/lifecycle`. Real SQLite, Engine and
control HTTP fixtures, local files, and the native reset RPC were used where
applicable; no live Docker executor or SSH environment is claimed.

The existing storage boundaries also passed with `-trimpath -race -v -count=1`
in `./internal/task/repository/sqlite`, with a disposable PostgreSQL 18 DSN:
`TestCheckpointExecutorRunningMetadataRejectsRotatedOwner`,
`TestDockerIdleSuspensionCompletionIsAtomicAndOwnerQualified`,
`TestInspectionProjectorDisposition`,
`TestInspectionProjectorUsesDeliveryOwnerNativeBindingWithoutLiveExecution`,
and `TestPostgresBackgroundWorkInspectionColumnsAndApply`. SQLite and
PostgreSQL subtests both ran where provided. No production SQL changed.

GREEN on the final code in `apps/backend`:

```bash
pattern='^(TestLocalDockerRetainedControlEvidenceSurvivesUnavailablePeer|TestLocalDockerFirstQualifiedOutageAfterRestart'
pattern+='|TestLocalDockerRestartCleansExactAbsentSessionRoot|TestLegacyInspectionCommitSerializesWithNativeReset'
pattern+='|TestLegacyInspectionEventNeedsAuthorization|TestInspectionProjectionSerializesWithContextResetCommit'
pattern+='|TestLocalDockerRetriesUnavailableNonceUntilExactControlReceipt|TestRound12LocalStopOnlyCrashRestoresDisposition'
pattern+='|TestLocalDockerRestartsAuthorizedRemovalOfExitedContainer|TestLocalDockerRecoversExactTeardownWithoutStartingContainer'
pattern+='|TestRound10RemoteDockerRetainedEvidenceSurvivesUnavailablePeer|TestRound12NonceOnlyControlHandshakeAvailability'
pattern+='|TestRound9RestartAfterEngineRemovalCleansTrackedRemoteLegacyBindSource|TestDetachedDockerDeletionRequiresExactTerminalDisposition'
pattern+='|TestUnreportedRetainedStopFencesUntilExactContainerFallback|TestUnverifiedReapIsRetriedUnderTheSameAttempt'
pattern+='|TestRound12DrainOnlyStopCompletesDurableDisposition|TestRetainedDockerStopReleasesDurableResumeGateAfterRuntimeSucceeds)$'
go test -trimpath -race -v -count=1 -run "$pattern" ./internal/agent/runtime/lifecycle
```

Backend formatting completed and final changed Go files were formatted.
The repository-wide formatter timed out during web formatting; the separate
TypeScript invocation with cache-backed build info also timed out. No
repository-wide test or lint pass is claimed, and known broad-suite failures
were not rerun.

### Round 15: local Docker restart and deletion

Scope: AC-AGENTS-BACKGROUND-WORK-012.6, visibility-only, starting at
`2d61ec6c24c2473add88e76b1f8cee6fccf4f0dc`.

RED (`apps/backend`: `go test -trimpath -race -v -count=1 -run '^TestReview15' ./internal/agent/runtime/lifecycle`):

1. `TestReview15LocalSavedFallbackRechecksRestoredForward`: public Stop
   skipped both the seal and guarded reap for a running Engine, including when
   the forward returned after backend startup. Already-exited control passed.
2. `TestReview15LocalAbsenceDeletionRetainsStartupVeto`: the explicit
   incarnation-scoped forced Stop returned success and attempted to fence
   while the retained session root still existed. Startup had left it intact.
3. `TestReview15LocalReapWithAuxiliaryErrorDoesNotNeedForwardForPlainStop`:
   local public Stop returned `execution teardown is still closing` with the
   exact reap receipt and no instance forward. Remote stop-only and the local
   terminal drain control passed on the base.

The local recovery CAS revokes only the outage confirmation when an exact
running Engine has a restored authenticated forward. The same saved attempt,
owner, child and deadline gate the read/seal; an Engine `exited` readback
remains stop-only proof. Detached exact-absence deletion now uses the
startup continuation: retention admission and exact row/version, target,
attempt and queue-incarnation revalidation precede session-root cleanup;
only successful cleanup permits fencing and the disposal receipt.

Authenticated reap and auxiliary cleanup are separate evidence. Local
recovery keeps the full receipt. A plain Stop can commit `STOPPED` after
the exact Engine stop-only readback, retaining the container and resume state
without fencing the producer. Terminal cleanup waits for the guarded
drain; a reap receipt is not Engine absence. The shared remote exact-stop
receipt matcher still pins request, instance and child; remote retained
recovery keeps its separately qualified stop-only and drain-only paths.

GREEN used SQLite and controlled Engine/control/instance HTTP fixtures. The
round-15 regressions cover restart, a forward returning after startup,
stop-only exit/readback, explicit deletion with an existing or newly staged
attempt, and an incarnation rotation at retention admission. File cleanup is
asserted before fencing. Terminal cleanup is blocked without a drain and
succeeds after its exact receipt and Engine removal.

Focused checks from `apps/backend`:

```bash
pattern='^(TestReview15.*|TestLocalDockerRetainedControlEvidenceSurvivesUnavailablePeer|TestLocalDockerFirstQualifiedOutageAfterRestart'
pattern+='|TestLocalDockerRestartCleansExactAbsentSessionRoot|TestLocalDockerRetriesUnavailableNonceUntilExactControlReceipt'
pattern+='|TestRound12LocalStopOnlyCrashRestoresDisposition|TestLocalDockerRestartsAuthorizedRemovalOfExitedContainer'
pattern+='|TestLocalDockerRecoversExactTeardownWithoutStartingContainer|TestRound10RemoteDockerRetainedEvidenceSurvivesUnavailablePeer'
pattern+='|TestRound12AuxiliaryCleanupStopOnlyDoesNotTerminalDrain|TestRound12DrainOnlyDisposalRequiresEngineAbsence'
pattern+='|TestRound12DrainOnlyStopCompletesDurableDisposition|TestRound9ControlInventoryReceiptWhenInstanceForwardIsUnavailable'
pattern+='|TestRemoteDockerRecoversExactTeardownWithoutStatus|TestDetachedDockerDeletionRequiresExactTerminalDisposition'
pattern+='|TestRound9RestartAfterEngineRemovalCleansTrackedRemoteLegacyBindSource|TestUnreportedRetainedStopFencesUntilExactContainerFallback'
pattern+='|TestUnverifiedReapIsRetriedUnderTheSameAttempt)$'
go test -trimpath -race -v -count=1 -run "$pattern" ./internal/agent/runtime/lifecycle
go test -trimpath -race -v -count=1 \
  -run '^(TestCheckpointExecutorRunningMetadataRejectsRotatedOwner|TestDockerIdleSuspensionCompletionIsAtomicAndOwnerQualified|TestOwnerFenceAndProducerSettlement|TestVerifiedDeathBeforeFirstReceiptFencesProducer)$' \
  ./internal/task/repository/sqlite
go test -trimpath -race -v -count=1 \
  -run '^(TestReview15.*|TestLocalDockerRetainedControlEvidenceSurvivesUnavailablePeer|TestLocalDockerFirstQualifiedOutageAfterRestart|TestLocalDockerRetriesUnavailableNonceUntilExactControlReceipt|TestRound12LocalStopOnlyCrashRestoresDisposition)$' \
  ./internal/agent/runtime/lifecycle
go test -trimpath -race -v -count=1 \
  -run '^(TestReview15.*|TestUnreportedRetainedStopFencesUntilExactContainerFallback|TestRound12DrainOnlyDisposalRequiresEngineAbsence)$' \
  ./internal/agent/runtime/lifecycle
```

Changed Go files were formatted. No production SQL changed, so PostgreSQL
and SQL guard were not required for this round. No live Docker, SSH,
provider capture, or browser run was performed. Known broad-suite failures
were not rerun.

The initial normal hook run flagged `guarded_teardown.go` at 812 effective
lines. Its Docker-specific fallback predicates moved unchanged into
`guarded_teardown_docker.go`; the last race command rechecks both fallback
and the new regressions after that move.

### Round 16: tracked Docker teardown retries

Base: `fae18be1ce85b22bdb599eee349144339ebc217d`. Acceptance:
`AC-AGENTS-BACKGROUND-WORK-012.6`. No steering or prompt-admission change.

1. **Outage-only confirmation.** RED: tracked Stop and both idle retry phases
   skipped an authenticated forward restored after the retention veto. GREEN:
   retries requalify the saved exact owner before Engine work; the restored
   forward seals the original attempt and reaps under a successor. Both keep
   the producer, child, queue incarnation and original hard deadline. The
   genuine-outage and exact-exit controls still stop or complete stop-only
   without a producer fence.
2. **Successor evidence.** RED: the local seal and terminal drain-only
   successors returned Closing without persisting it; an exact-child refusal
   also left the drain successor without a rejection record. GREEN: both
   dispatch paths checkpoint the exact response through the shared Docker
   evidence precedence and owner CAS. Later 503s and restart cannot turn the
   saved active or refused response into fallback authority. The matching
   reap completes the same successor; terminal disposal also requires Engine
   absence.
3. **Tracked absence cleanup.** RED: `RemoveAll` returned permission denied
   for a real session root, but Stop reported success and reached the fence.
   A row version change at Engine readback did not stop cleanup. GREEN:
   pre-existing and newly discovered Engine absence use error-returning
   cleanup under retention admission and the same exact row/version,
   incarnation, and target validation as recovery. The fence and durable
   disposition wait for cleanup; no best-effort fence races them. Incarnation
   or row rotation and retention leave the artifact and claim untouched.
   Restoring directory write access completes the original claim without
   another Engine mutation, including a qualified row without a pending owner.

Focused checks from `apps/backend`, using SQLite and controlled HTTP/filesystem:

```bash
pattern='^(TestRound16.*|TestReview15.*|TestLocalDockerRetainedControlEvidenceSurvivesUnavailablePeer|TestLocalDockerFirstQualifiedOutageAfterRestart'
pattern+='|TestLocalDockerRestartCleansExactAbsentSessionRoot|TestLocalDockerRetriesUnavailableNonceUntilExactControlReceipt'
pattern+='|TestRound12LocalStopOnlyCrashRestoresDisposition|TestLocalDockerRestartsAuthorizedRemovalOfExitedContainer'
pattern+='|TestRound10RemoteDockerRetainedEvidenceSurvivesUnavailablePeer|TestRound11IdleFallbackDoesNotReclaimSuspendedRowOnNextRestart'
pattern+='|TestRound12DrainOnlyDisposalRequiresEngineAbsence|TestRound12DrainOnlyStopCompletesDurableDisposition'
pattern+='|TestTerminalContainerFallbackFencesProducerOnlyAfterExactStop|TestUnreportedRetainedStopFencesUntilExactContainerFallback'
pattern+='|TestUnverifiedReapIsRetriedUnderTheSameAttempt)$'
go test -trimpath -race -v -count=1 -run "$pattern" ./internal/agent/runtime/lifecycle
go test -trimpath -race -v -count=1 \
  -run '^(TestCheckpointExecutorRunningMetadataRejectsRotatedOwner|TestDockerIdleSuspensionCompletionIsAtomicAndOwnerQualified|TestOwnerFenceAndProducerSettlement|TestVerifiedDeathBeforeFirstReceiptFencesProducer)$' \
  ./internal/task/repository/sqlite
```

After suppressing the duplicate absence notification and extracting the
shared completion helpers, this final lifecycle check passed:

```bash
pattern='^(TestRound16.*|TestTerminalContainerFallbackFencesProducerOnlyAfterExactStop|TestRound9PendingOrdinaryRemoteStopStagesUnreportableExactOwner'
pattern+='|TestRound12DrainOnlyStopCompletesDurableDisposition|TestLocalDockerRestartsAuthorizedRemovalOfExitedContainer)$'
go test -trimpath -race -v -count=1 -run "$pattern" ./internal/agent/runtime/lifecycle
```

The first normal hook run flagged nesting in `stopIdleACPProcess`. After
separating the idle phase write, the following race check passed:

```bash
go test -trimpath -race -v -count=1 \
  -run '^(TestRound16.*|TestRound11IdleFallbackDoesNotReclaimSuspendedRowOnNextRestart|TestRound12DrainOnlyStopCompletesDurableDisposition)$' \
  ./internal/agent/runtime/lifecycle
```

The SQLite checks passed. No production SQL changed; SQL guard was not
required, and the PostgreSQL subtests were skipped without a DSN. No live Docker,
SSH, provider capture or browser run. Known broad-suite failures were not rerun.

### Round 17: terminal Docker evidence and tracked idle exit

Base: `5dd66be9f69496f85c51aa32ccc7a8faa5761d73`. Acceptance:
`AC-AGENTS-BACKGROUND-WORK-012.6`. Visibility only.

1. **Terminal control evidence.** RED: through startup and forced Stop,
   an expired terminal attempt with authenticated `Running`, `Closing`,
   or a conflicting attempt receipt was treated as unreported and Stop
   succeeded while the instance forward returned 503. GREEN:
   local Docker checkpoints qualified control and forward observations
   through the exact owner CAS for retain, terminal, and drain-only.
   The first response and seal/drain successor use the same monotone
   checkpoint. An unpinned terminal request does not require the reported
   current child generation to be zero, but the receipt must match the
   request exactly. Active and refused evidence survive a second startup
   and another 503; matching reap advances the same attempt. Only the truly
   unreported control can fall back after the deadline. Removal still
   needs exact Engine absence before the producer fence or disposal receipt.
2. **Tracked idle exit without a pending owner.** RED: public
   `SuspendIdle` left the guard on `Suspended` for both starting phases,
   and the `suspending` case advanced the phase before validating rotated
   Engine readback. GREEN: use the exact tracked row/version, attempt,
   target and queue incarnation to atomically finish suspension and retire
   the non-disposed guard. The resume token, container and producer remain;
   exact `exited` is stop-only. From `suspending` and `agent_stopped`,
   a fresh manager reaches profile resolution through the cold Resume
   launch path, without a startup repair. Target or incarnation rotation
   refuses completion. No Engine mutation or producer fence in these cases.

RED: `go test -trimpath -count=1 -run '^TestReview17' ./internal/agent/runtime/lifecycle`
from `apps/backend`, against SQLite and controlled HTTP before production edits.
GREEN: the corresponding `-race` matrix covered all Round 17 cases, the
neighboring retained/drain-only/terminal recovery and fallback paths, and
the SQLite exact-owner checkpoint, suspension CAS and fence tests.

Final pass after the owner-validator extraction:

```bash
pattern='^(TestReview17.*|TestReview15LocalAbsenceDeletionRetainsStartupVeto|TestLocalDockerRetainedControlEvidenceSurvivesUnavailablePeer'
pattern+='|TestRound16Local(Seal|Drain)SuccessorKeeps.*|TestTerminalContainerFallbackFencesProducerOnlyAfterExactStop|TestDetachedDockerDeletionRequiresExactTerminalDisposition)$'
go test -trimpath -race -count=1 -run "$pattern" \
  -skip '^TestDetachedDockerDeletionRequiresExactTerminalDisposition$/^remote_docker$' \
  ./internal/agent/runtime/lifecycle
```

An intermediate run exposed a separate
`TestDetachedDockerDeletionRequiresExactTerminalDisposition/remote_docker`
retry failure: `execution not found` after successful removal. Remote Docker
without a pending owner does not keep its terminal receipt in that path.
Not changed or rerun in the initial pass; the local Docker subtest passed.
No production SQL changed, so PostgreSQL and SQL guard were not required.
No broad suite, live Docker/SSH, provider capture, or browser run.

#### Pre-round-18 follow-up: detached Remote Docker deletion retry

Source comparison against `5dd66be9f69496f85c51aa32ccc7a8faa5761d73`
attributes the observed failure to an existing WO02 contract defect, not
the Round 17 local change or the fixture. The parent already checkpointed
`Disposed` without a pending owner, then deleted the inventory row because
its receipt-retention predicate allowed only local Docker in that case.
Scoped retry correctly rejected the missing row instead of assuming absence.
The unchanged head and immutable parent were not rerun.

The qualified forced Remote Docker session-delete path now uses the same
tracked row/version, attempt, target and queue-incarnation checks as local
Docker from Engine readback through exact absence completion. Completion
commits the stopped row and receipt together; no-pending-owner Remote
Docker retries can consume that receipt without reconnecting. The existing
retention gate, Engine absence check and legacy session-directory cleanup
still precede completion. No SQL or public contract change.

The strengthened `TestDetachedDockerDeletionRequiresExactTerminalDisposition`
RED run, with only test changes, found the row missing after successful
removal and a producer fence emitted after an attempt rotated during the
Engine readback. The latter must fail closed without fencing or committing
the successor's disposition.

GREEN (`apps/backend`, SQLite and controlled HTTP):

```bash
pattern='^(TestDetachedDockerDeletionRequiresExactTerminalDisposition|TestReview17.*|TestReview15LocalAbsenceDeletionRetainsStartupVeto'
pattern+='|TestRound9RestartAfterEngineRemovalCleansTrackedRemoteLegacyBindSource|TestRound11StopOnlyReadbackRefusesRotatedTarget|TestRound12DrainOnlyDisposalRequiresEngineAbsence'
pattern+='|TestCheckpointExecutorRunningMetadataRejectsRotatedOwner|TestDockerIdleSuspensionCompletionIsAtomicAndOwnerQualified|TestVerifiedDeathBeforeFirstReceiptFencesProducer)$'
go test -trimpath -race -v -count=1 -run "$pattern" \
  ./internal/agent/runtime/lifecycle ./internal/task/repository/sqlite
```

The local/remote receipt retries and rotated-attempt case passed, along with
legacy bind cleanup and retention, stop-only target rotation, absence
qualification, and the SQLite CAS and producer fence cases. PostgreSQL was
not run (no SQL change or DSN). No live Engine/SSH or broad-suite claim.

### Round 18: terminal control, prompt release, and exact Docker disposition

Visibility only (`AC-AGENTS-BACKGROUND-WORK-012.1`, `.4`–`.7`); capture
tooling evidence for WO01 is here to leave the dirty WO01 file untouched.

1. **Remote Docker terminal control.** The public forced-Stop regression
   returned success for authenticated `Closing` and for an authenticated
   conflicting receipt after the hard deadline. Exact control and instance
   evidence now share the local monotone checkpoint. Detached Stop, startup,
   and disconnected retry preserve it under the saved runtime version, queue
   incarnation, producer, and attempt. A later 503 does not clear it. A matching
   reap can qualify removal without a kill; only a genuinely unreported peer
   can use the timeout fallback. A seal successor keeps its own `Closing`
   evidence, original ownership, and deadline.
2. **OMP abandoned prompt.** The two-pipe test reproduced a prompt that remained
   behind the foreground worker after bounded cancel. Prompt inspection
   boundaries now reduce the already-admitted prefix without waiting for
   forwarding. The successor's foreground start still precedes its wire
   updates in the FIFO, normal completion still drains that FIFO, and same-handle
   restore still requires a peer response. The late predecessor result retains
   its original launch; the first successor's ambiguous launch has no origin;
   the next qualified prompt has its own generation.
3. **Atomic Docker disposal.** Rotating the attempt at the storage call left
   a producer-death notification even though the receipt CAS failed. The
   queue-qualified pending and tracked local/remote paths now write the
   stopped/disposed receipt and exact producer delivery fence in one
   transaction. The completion callback only schedules settlement after
   commit. Engine-readback rotation, storage-boundary rotation, and SQL
   fence-write refusal all leave the successor or retry claim intact.
4. **Remote bind cleanup.** Loopback SSH reproduced false success when
   `$HOME` resolution failed. Guarded exact absence propagates both lookup
   and removal failures; neither commits a fence or disposes the claim. The
   same claim retries the exact `rm` successfully without another Engine
   mutation. Target and retained-workspace vetoes still apply. Unguarded
   legacy cleanup remains best-effort.
5. **Capture export.** `capture/run-capture.test.sh` first observed an exit-zero
   “recorded” message after a stub wrote partial bytes and returned 17. The
   script now checks `docker cp`, publishes atomically only after the copy
   succeeds, and removes the container on both export outcomes. The stub
   matrix includes existing and missing artifacts, successful export, and a
   successful export of a failed capture that retains the capture exit status.

Focused evidence:

- Lifecycle: `TestRemoteDockerTerminalControlSurvivesUnavailableForward`,
  `TestRemoteDockerTerminalSealSuccessorRetainsClosingEvidence`,
  `TestDetachedDockerDeletionRequiresExactTerminalDisposition`, and
  `TestRemoteDockerAbsentCleanupFailureRetainsExactClaim`, with adjacent
  local/remote teardown cases, passed under `go test -trimpath -race -v -count=1`
  in `./internal/agent/runtime/lifecycle`.
  The terminal, exact disposition, SSH cleanup, restart receipt, and retained
  startup cases passed again after the lint refactor.
- ACP: `go test -trimpath -race -count=1 -run '^(TestOMP.*|TestWaitForPromptRPCAfterUserCancel.*|TestSendPromptCursorRetriableErrorSettlesAfterNotificationBarrier|TestTurnStarted.*)$' ./internal/agentctl/server/adapter/transport/acp`
  passed from `apps/backend`, including the two-pipe regression.
- SQL: `TestDockerDisposalReceiptAndProducerFenceCommitTogether`, exact owner
  checkpoint, idle suspend, and existing producer-fence controls passed under
  `go test -trimpath -race` on real SQLite and PostgreSQL. SQL guard
  (`go run -trimpath ./cmd/sqlguard ./internal` from `apps/backend`) passed.
  `go test -trimpath -race ./internal/persistence/storeconformance -count=1`
  hit its 300-second deadline without a result; no conformance pass claimed.
- Capture: `bash -n` on both scripts and the stub export test passed.

No live Docker daemon, paid provider capture, browser run, broad application
suite, or steering validation. Existing WO01/04 release gates remain separate.

### Round 19: prompt admission, archive disposal, and capture image identity

Visibility only (`AC-AGENTS-BACKGROUND-WORK-012.1`, `.3`–`.7`). WO01 capture
tooling evidence is recorded here to leave the dirty WO01 file untouched.

1. **OMP prompt cancellation.** In the two-pipe RED tests, cancelling the
   successor waiting behind a full FIFO returned not-acknowledged, and an
   ordinary live card held the cancel path before it wrote `session/cancel`.
   The exact OMP turn now arbitrates pre-wire cancellation at admission and
   at the SDK write boundary. A refused prompt does not consume resume
   context or change the prior peer-response fence. Dispatched cancellation
   takes the wire path independently of forwarding; deferred card
   cancellation and acknowledged completion are ordered before the next
   start. An ordinary reply still drains the FIFO. The predecessor result
   keeps its original launch; ambiguous and subsequently qualified launches
   retain their existing attribution.
2. **Tracked Remote Docker task archive.** RED on SQLite and PostgreSQL
   left a settled producer after Engine readback rotated the attempt. The
   successful retry also bypassed the committed-receipt notification. Atomic
   qualification now depends on the exact task-owned removal claim, not on
   whether the caller needs to retain the receipt. The stopped receipt and
   producer fence commit together; archive may then discard the receipt.
   Forced session deletion keeps its receipt. Guarded SSH cleanup remains
   retryable, and Engine exit is not absence.
3. **Capture image identity.** The interleaved Docker stub replaced the
   first build's tag with the second build before the first `create`.
   Each invocation now creates from its own quiet build's image ID, leaving
   atomic export, capture status, and container cleanup unchanged.

- ACP GREEN from `apps/backend`:

  ```bash
  pattern='^(TestOMP.*|TestWaitForPromptRPCAfterUserCancel.*|TestSendPromptCursorRetriableErrorSettlesAfterNotificationBarrier'
  pattern+='|TestTurnStarted.*|TestAsyncTurnComplete_CancelledByPromptStart|Test.*(SessionTransition|PromptTurnOwnership|PromptHandoff).*)$'
  go test -trimpath -race -p=4 -timeout=40s -count=1 -run "$pattern" \
    ./internal/agentctl/server/adapter/transport/acp
  ```

  Includes the full FIFO, live tool with an abandoned or acknowledged
  cancel, and late prompt and restore ordering.
- Docker GREEN on SQLite and PostgreSQL 18.6: `go test -trimpath -race
  -v -p=6 -timeout=120s -count=1 -run "$pattern"
  ./internal/agent/runtime/lifecycle ./internal/task/repository/sqlite`
  from `apps/backend`, with:

  ```bash
  pattern='^(TestRound19TrackedRemoteDockerArchive.*|TestDetachedDockerDeletionRequiresExactTerminalDisposition'
  pattern+='|TestRemoteDockerAbsentCleanupFailureRetainsExactClaim|TestRound9RestartAfterEngineRemovalCleansTrackedRemoteLegacyBindSource'
  pattern+='|TestRound11StopOnlyReadbackRefusesRotatedTarget|TestRound12DrainOnlyDisposalRequiresEngineAbsence'
  pattern+='|TestRemoteDockerTerminalControlSurvivesUnavailableForward|TestDockerDisposalReceiptAndProducerFenceCommitTogether'
  pattern+='|TestCheckpointExecutorRunningMetadataRejectsRotatedOwner|TestDockerIdleSuspensionCompletionIsAtomicAndOwnerQualified'
  pattern+='|TestVerifiedDeathBeforeFirstReceiptFencesProducer)$'
  ```

  The fence-write refusal left the exact attempt and row version intact.
  Retry used Engine NotFound without another removal and observed both the
  receipt and fence before the archive cleaned up inventory.
  Final lifecycle check (same engines): `go test -trimpath -race -v -p=6
  -timeout=90s -count=1 -run '^(TestRound19TrackedRemoteDockerArchive.*|TestDetachedDockerDeletionRequiresExactTerminalDisposition|TestStopAgent.*Runtime.*|TestRemoteDockerAbsentCleanupFailureRetainsExactClaim)$'
  ./internal/agent/runtime/lifecycle`. It also covered first-attempt
  archive success and the existing forced-delete receipt retry.
  `go run -trimpath ./cmd/sqlguard ./internal` passed.
- Capture GREEN: `bash -n` on both scripts and `capture/run-capture.test.sh`
  using the interleaved stub and the existing export/salvage checks.

No live Engine, provider capture, browser run, broad application suite, or
steering validation. The separate WO01/04 release gates and previously
recorded broad conformance limit are unchanged.

### Round 20: exact cancellation admission, replay, and card ownership

Visibility only (`AC-AGENTS-BACKGROUND-WORK-012.3`–`.7`). The native OMP
wake, existing queue policy, and WO01/03/04 gates are unchanged.

1. **Pre-write refusal.** `TestOMPCommittedPromptCancelRefusesExactQueuedWrite`
   reproduced A retaining its gate behind an unrelated outbound SDK write.
   The pending SDK call now owns its own write claim. Unwritten cancellation
   refuses A and resolves its FIFO marker without acquiring the SDK write
   lock. B can commit before the lock is released; the peer sees B's prompt
   and neither A's prompt nor a session-wide cancel. A written prompt still
   uses `session/cancel`, and only a peer response clears the restore fence.
2. **Replayable cancellation.** The real ACP peer-acknowledgement regression
   found `Completed` without a terminal while process forwarding was parked.
   The public cancellation route also returned success for that old state
   while replay returned `STREAM_NOT_FOUND`. Acknowledgement now leaves
   `Dispatching` until the ordered cancellation terminal or explicit
   settlement atomically commits `Cancelled` and its sequence. The fallback
   can repair a completed record without terminal proof; an already retained
   terminal wins. The losing ordered cancellation writes no new sequence,
   including when it drains during B. Closing before the marker drains and
   reopening the journal classifies the exact dispatch as
   `InterruptedUnknown` until explicit settlement. No instruction is
   automatically replayed.
3. **Predecessor identity.** RED was generation zero at the ACP start marker,
   A replacing B's lifecycle submission owner, and A disarming B's
   clarification watchdog. Deferred start, cancellation sweep, and terminal
   emissions now keep the originating generation and submission ID. With
   real process forwarding held until B is active, A's card is journaled as
   A's. Lifecycle does not replace B's owner or active tool; the orchestrator
   can update an existing predecessor card but cannot create one on B,
   disarm B's watchdog, or record B prompt evidence. Same-generation activity
   still disarms the watchdog.

Focused Go race checks passed for ACP, process, the public agentctl API, the
bbolt journal, and lifecycle. They covered two-pipe FIFO and restore controls,
ordered drain, explicit settlement before a successor, close/reopen before
settlement, replay and repeat requests after ACK, terminal reserve, and pending
terminal native resume. Selection for those packages from `apps/backend`:

```bash
pattern='^(TestOMP.*|TestDeliveryCancelAPIRepairsUnretainedCompletion|TestDeliveryAPIRejectsForeignStreamIdentity'
pattern+='|TestCancelSubmission.*|TestCancelledDeliveryRetainsOneTerminalForBackendSettlement|TestPressureCancelled.*'
pattern+='|TestNewManagerReopenClassifiesAbandonedDispatch|TestSubmissionGracefulStopPreservesUnknownRequestOutcome'
pattern+='|TestStopDrainsTerminalBeforeClosingJournalWriter|TestWaitForPromptRPCAfterUserCancel.*'
pattern+='|TestSendPrompt_HumanPathEmitsTurnStarted|TestFireWakeup_EmitsTurnStarted|TestNativeResumePendingTerminal.*)$'
go test -trimpath -race -p=6 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agentctl/server/adapter/transport/acp ./internal/agentctl/server/process \
  ./internal/agentctl/server/api ./internal/agentctl/journal ./internal/agent/runtime/lifecycle
```

The orchestrator regression and watchdog, retained-cancellation replay,
turn-start, and card projection controls passed separately:

```bash
pattern='^(TestOMPPredecessorMarkersReconcileWithoutSuccessorActivity|TestAutomaticRestartReplaysRetainedCancellation'
pattern+='|TestHandleAgentStreamEvent_CancelsClarificationWatchdogs|TestClarificationWatchdogRecovery.*'
pattern+='|TestHandleAgentStreamEvent_TurnStarted.*|TestLateTerminalToolUpdateDoesNotCreateTurnOrWakeWaitingSession'
pattern+='|TestIncrementalShellProjectionDoesNotPersistAgain)$'
go test -trimpath -race -p=6 -count=1 -timeout=90s -run "$pattern" ./internal/orchestrator
```

After the changed-package Go lint findings were fixed, all three regressions
and their closest controls passed again with `-trimpath -race -p=6 -count=1
-timeout=90s` across the six packages above. The lint deadline extension was
one-off; the repository hook keeps its default deadline.

No SQL changes: PostgreSQL and SQL guard were not triggered. No broad suite,
browser, live provider, or steering validation was run for these backend fixes.

### Round 21: exact stream attribution and terminal append arbitration

Visibility only (`AC-AGENTS-BACKGROUND-WORK-012.3`–`.7`); native OMP wake,
queue policy, and WO01/03/04 remain unchanged.

1. **Prompt ownership.** RED: zero and equal-generation predecessor starts
   replaced the live submission during durable stream preparation; the
   same-generation orchestrator event disarmed the live clarification
   watchdog. An explicit predecessor terminal also consumed the successor's
   process generation mapping. OMP markers now carry the captured submission
   and counter epoch. Lifecycle qualifies them before turn inference and
   rechecks before callback; the orchestrator carries and rechecks that
   qualification. A stale terminal is projected and acknowledged against its
   own submission and proven turn, or no turn. A stale tool update can only
   settle the existing card in its proven turn; stale starts and shell
   patches cannot create cards or replace successor output.
2. **Terminal winner.** RED: parked real ACP `complete` and `error` frames
   hit `ErrSequenceConflict` after explicit cancellation committed and
   blocked the next admission. The journal now arbitrates exact contenders
   inside the same transaction as append. A loser has no new sequence,
   disk reservation, or metadata commit, including after ACK. A retained
   `end_turn` is not overwritten. A cancel without a retained outcome must
   commit its own terminal or fail; owner and sequence conflicts remain errors.
3. **Foreground append claim.** RED: inspection acquired the append arbiter
   while a real explicit cancellation was stalled in journal admission.
   Explicit settlement holds the common claim across its owner read and
   atomic append. The ordered writer releases it after each append attempt,
   before capacity wait or retry, so cancellation can still use the terminal
   reserve while ordinary output waits for ACK.

The round-21 regressions exercise durable stream preparation, SQLite
projection, bbolt replay and ACK, real ACP/process forwarding, and
orchestrator watchdog and card handling. Coverage includes zero, lower,
and equal counters, a reused counter on retained reattach, both marker
orders, the live successor control, all three terminal winner pairs,
retries after ACK, wrong owner and explicit sequence, and foreground
progress after nonterminal capacity refusal.

The focused race selection passed in process, journal, ACP, agentctl API,
lifecycle, and orchestrator. Including `backendapp` also compiled the
production adapters; it had no test matching this filter. From `apps/backend`:

```bash
pattern='^(TestRound21.*|TestOMP.*|TestDeliveryCancelAPI.*|TestDeliveryAPIRejectsForeignStreamIdentity'
pattern+='|TestCancelSubmission.*|TestDisk.*|TestMixedBatchCannotSpendReserveForOrdinaryOutput'
pattern+='|TestCapacityAccountingDuringMmapGrowth|TestGuardedRetainedStopReportsStalledAppendWithoutReleasingOwner'
pattern+='|TestRecoveredTerminalSubmission.*|TestFullJournal.*|TestAppendArbiter.*|TestInspectionWriter.*'
pattern+='|TestIncrementalShellProjectionDoesNotPersistAgain|TestHandleAgentStreamEvent_CancelsClarificationWatchdogs'
pattern+='|TestNativeResumePendingTerminal.*)$'
go test -trimpath -race -p=6 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agentctl/{server/process,journal,server/adapter/transport/acp,server/api} \
  ./internal/agent/runtime/lifecycle ./internal/orchestrator ./internal/backendapp
```

Changed-file gofmt was clean. After replacing the four literals flagged by
Go lint with constants, the targeted race rerun passed in lifecycle, process,
and orchestrator. Including `task/service` also compiled that package; it had
no independently selected test for the changed card path:

```bash
pattern='^(TestRound21.*|TestOMPPredecessor.*|TestOMPAcknowledgedCancellationRetainsExactlyOneTerminal)$'
go test -trimpath -race -p=6 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agent/runtime/lifecycle ./internal/agentctl/server/process \
  ./internal/orchestrator ./internal/task/service
```

The card test also passed after naming the remaining tool-status constants
flagged by the commit hook:

```bash
go test -trimpath -race -p=6 -count=1 -timeout=90s \
  -run '^TestRound21StaleOMPCancellationReconcilesOnlyItsExistingCard$' ./internal/orchestrator
```

An intermediate race selection timed out in `TestIncrementalShellSlowStorageBound`
while hashing shell snapshots; that stress case was not rerun. No SQL
statements or schema changed, so PostgreSQL and SQL guard were not triggered.
No browser, live OMP provider, steering, or full-suite result is claimed.

### Round 22: foreground ownership and inspection accounting

Visibility only (`AC-AGENTS-BACKGROUND-WORK-012.3`, `.5`, `.7`). Native OMP
wake, steering exclusion, and the existing queue policy are unchanged.

1. **Lifecycle stream ownership.** RED: an ordinary predecessor tool/chunk
   sequence rewrote the already-dispatched successor's submission before its
   start marker. Admission and recovery, not stream frames, install the OMP
   owner. Lifecycle qualifies identified prompt output before inferring its
   turn or dispatching a callback, and the orchestrator rechecks ownership
   before counting foreground evidence. A stale record can still advance
   durable projection and ACK; its terminal settles its own submission, and
   a cancellation update can reconcile only its proven existing card.
2. **ACP ingress ownership.** RED: the parked process forwarder journaled
   predecessor chunk output under the successor's reused counter. The wire
   claim freezes the submission, epoch, and counter; `session/update` carries
   that tuple through conversion, compacted shell output, and replay. A
   workload launch freezes the same identity at the raw call, without a
   worker-time generation lookup. Unobserved responses keep ingress
   attribution uncertain until an authoritative response closes that window;
   those frames retain their records without claiming foreground activity.
   Pre-wire refusal and explicit cancellation still settle their exact owner.
3. **Inspection record bytes.** RED: a finite bbolt journal just below its
   stream or global guard armed that guard when only an inspection envelope
   was appended. Append, abandonment, and ACK now update exact encoded
   inspection bytes in the same transaction as the retained totals. A
   capacity read subtracts only that stream's inspection bytes from its
   stream total, and all streams' inspection bytes from the journal total,
   using one snapshot. Ordinary inspection admission uses the smaller
   configured budget (or the existing uncapped-journal offer cap).
   Total retention, terminal reserve, and physical pressure still include
   every record. Opening retained journals rebuilds accounting in the existing
   validation scan; the guard path has no record scan. Capacity and ACK waits
   happen outside the append arbiter.

The three `TestReviewRound22*` regressions cover SQLite projection with a
bbolt-backed ACK, two-pipe ACP with a parked production forwarder, and exact
inspection exclusion/ACK on independent stream and global logical guards.
Legacy bbolt coverage exercises writable and read-only reopen without the
new counters. The prior exact-card and terminal-winner regressions remain
in the focused selection. No SQL statements or schema changed, so PostgreSQL
and SQL guard were not triggered. No browser, live OMP provider, steering,
or full-suite result is claimed.

GREEN: all six packages passed the focused race selection after formatting
the changed Go files. From `apps/backend`:

```bash
pattern='^(TestReviewRound22.*|TestRound21.*|TestOMP.*|TestInspection.*'
pattern+='|TestForegroundCapacityExcludesInspectionBytes|TestFitInspectionEventDropsOutputThenCutsTitle'
pattern+='|TestAppendArbiter.*|TestGuardedRetainedStopReportsStalledAppendWithoutReleasingOwner'
pattern+='|TestDelivery.*Pressure.*|TestDeliveryCancelAPI.*|TestCancelSubmission.*'
pattern+='|TestLateTerminalKeepsItsSubmissionDuringSuccessorDispatch|TestDeliveryStorageSecondaryErrorPreservesSnapshot'
pattern+='|TestQueuedACPContentKeepsGenerationAfterPromptEnds|TestIncrementalShell(NoopAndTerminal|OrdinaryTransitionResetsBaseline)'
pattern+='|TestOpenCodePluginOutcome.*|Test.*Abandon.*Stream.*)$'
go test -trimpath -race -p=6 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agentctl/{journal,server/process,server/adapter/transport/acp,server/api} \
  ./internal/agent/runtime/lifecycle ./internal/orchestrator
```

The narrower race selection after the lint-driven extractions also passed:

```bash
pattern='^(TestReviewRound22.*|TestRound21LivePredecessorCancellationCannotClaimNewExecutionCounter'
pattern+='|TestOMPAbandonedCancelReleasesPromptWhileForwardingIsParked|TestQueuedACPContentKeepsGenerationAfterPromptEnds'
pattern+='|TestForegroundCapacityExcludesInspectionBytes)$'
go test -trimpath -race -p=6 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agentctl/{journal,server/process,server/adapter/transport/acp} \
  ./internal/agent/runtime/lifecycle
```

### Round 23: exact foreground/replay boundaries and inspection sizing

1. Keep exact response IDs in ACP read order even after the SDK waiter has
   exited. Frames before the abandoned predecessor's response remain
   unowned. The successor's later foreground frames carry its submission,
   counter epoch, and generation; the independent inspection launch window
   stays closed through its reply. Bound job settlement still reduces the
   original launch. A dropped ambiguous answer with no attributable successor
   text is a deterministic prompt failure, not an empty success.
2. Qualify normal prompt-end tool cancellations with the completing turn
   before forwarding. The predecessor owns its cancellation even when the
   successor is already active with the same counter in a new epoch.
3. Keep replay classification attached through the SDK and adapter queues.
   Replay skips foreground transcript and tool state; an installing load
   retains its Plan and commands UI. Ordinary prompt admission refuses the
   poisoned handle until that exact load reply, independently of other handles.
4. Size the actual prepared journal envelope (timestamp and pinned sequence),
   inner payload, first-item replay budget, and empty occupancy separately.
   Current fullness parks the untouched offer; terminal drain uses teardown
   room. Snapshot occupancy still uses retained counters, not a record scan.

RED: the focused race selection `^TestReviewRound23` in ACP and process failed
on the post-boundary message marked uncertain, unprovable success returning nil,
historical tool/text delivery, missing predecessor ownership, and truncation in
both the finite-stream and finite-journal exact-fit fixtures.

GREEN (agentctl): bbolt journal, real ACP SDK over two pipes, and process
forwarding all passed with `-race`. The inspection matrix replays exact-fit
titles intact and sets the flag and marker at one byte below the same record's
size, for finite stream and journal configurations. A terminal drain with zero
ordinary occupancy budget still retains output that fits teardown room. From
`apps/backend`:

```bash
pattern='^(TestReviewRound2[23].*|TestOMP.*|TestInspection.*|TestFitInspectionEventDropsOutputThenCutsTitle|TestForegroundCapacityExcludesInspectionBytes|TestQueuedACPContentKeepsGenerationAfterPromptEnds)$'
go test -v -trimpath -race -p=6 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agentctl/{journal,server/adapter/transport/acp,server/process}
```

GREEN (lifecycle): `TestReviewRound23SuccessorLosesOwnReply` replays real SDK
output from the bbolt journal through SQLite-backed lifecycle projection; only
the successor's post-boundary answer reaches the transcript, its exact terminal
settles, and the cumulative ACK includes the ambiguous prefix. The prompt-end
sweep regression resolves the predecessor's card through its exact settled turn
without changing the same-counter successor's ownership or active tool.

```bash
go test -v -trimpath -race -p=6 -count=1 -timeout=90s -run '^TestReviewRound23' \
  ./internal/agent/runtime/lifecycle
```

GREEN (orchestrator): exact predecessor-card reconciliation leaves the
successor's watchdog armed and activity evidence unchanged. The race wrapper
did not return an orchestrator result; the focused non-race run passed:

```bash
pattern='^(TestOMPPredecessorMarkersReconcileWithoutSuccessorActivity|TestRound21StaleOMPCancellationReconcilesOnlyItsExistingCard)$'
go test -v -trimpath -p=6 -count=1 -timeout=90s -run "$pattern" \
  ./internal/orchestrator
```

Changed Go files were formatted, and `gofmt -l` reported no remaining
formatting changes. `python3 -B scripts/lint-architecture.py --all` passed.
Changed-package Go lint identified two repeated strings in the ACP reader;
the revision uses a protocol-version constant and reports validation errors
without duplicating a field key. The focused ACP race selection passed after
the lint corrections and after the late-load fixture joined the SDK's timeout
cancellation notification before testing prompt admission.

No production SQL, schema, or migration changes. PostgreSQL and SQL guard were
not triggered. No broad suite, Playwright, live provider, or steering validation.

### Round 24: stamped tool prefix and replay UI installer identity

1. The OMP reader admits typed evidence before the SDK can park a callback.
   The reader freezes launch origin independently of foreground ownership;
   prompt and cutoff boundaries reduce the admitted evidence in wire order.
   Cancellation still queues its marker without waiting for forwarding. If
   the marker outruns the last qualified tool frame, the worker runs the
   sweep at that frame instead. A successor can confirm its own foreground
   output without reopening the conservative inspection launch window.
2. Plan and available commands can cross replay quarantine only when the
   frame was read during one uniquely attributable installing `session/load`
   for that handle. The worker checks the stamped installer epoch and
   cancellation context. A local timeout or another request's response does
   not clear the abandoned load's wire fence.

RED on `c9761a9ab21d9668da3429759d86236df598fa6f`: the real two-pipe backlog
attributed A's tool cancellation to B and cleared A's bash launch origin.
The overlapping restore published A's Plan and both same-handle command
catalogs. Command: `go test -trimpath -p=4 -count=1 -timeout=40s -run
'^TestReviewRound24' ./internal/agentctl/server/adapter/transport/acp`.

GREEN from `apps/backend`:

```bash
pattern='^(TestReviewRound24.*|TestReviewRound23SuccessorLosesOwnReply|TestReviewRound23PromptEndSweepKeepsOriginalOwner|TestInspectionOriginFallsBackToSameEpochLaunchGeneration|TestInspectionAdmissionCarriesSameEpochLaunchOrigin|TestOMP.*)$'
go test -trimpath -race -p=6 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agentctl/server/adapter/transport/acp ./internal/agent/runtime/lifecycle
```

The ACP tests cover both full FIFOs, abandonment without waiting for output,
A-only cleanup and exact launch submission/generation/epoch, B's live cards
with conservative job origin, late-load quarantine past B's reply,
foreign-handle isolation, and a parked worker reducing replay UI after the
exact predecessor response. The lifecycle regression journals actual
two-pipe output in bbolt and projects it through SQLite: only A's
cancellation reconciles A, B's current card still passes, and the bash
effect retains A's turn after B ends.

Process and orchestrator checks also passed under `-race`. The stale A
markers leave B's activity evidence and clarification watchdog alone; a
genuine B tool event records activity and disarms the watchdog. A separate
inspection-only update leaves the watchdog armed.

```bash
pattern='^(TestReviewRound23PromptEndSweepKeepsOriginalOwner|TestOMPPredecessorMarkersReconcileWithoutSuccessorActivity|TestRound21StaleOMPCancellationReconcilesOnlyItsExistingCard|TestBackgroundWorkUpdatedLeavesClarificationWatchdogArmed)$'
go test -trimpath -race -p=6 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agentctl/server/process ./internal/orchestrator
```

`gofmt -l` reported no remaining changes on the touched Go files.
After extracting ingress text accounting to stay within the Go complexity
limit, the round-24 regressions and both round-23 successor answer cases
passed again:

```bash
pattern='^(TestReviewRound24.*|TestReviewRound23SuccessorLosesOwnReply|TestReviewRound23UnprovenSuccessorAnswerFails)$'
go test -trimpath -race -p=6 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agentctl/server/adapter/transport/acp ./internal/agent/runtime/lifecycle
```

No SQL, schema, or migration changes. PostgreSQL and SQL guard not
triggered. No broad suite, browser, live OMP provider, or steering validation.

### Round 25: exact ordinary-tool, restore, and reply ownership

1. Stamp each tracked ordinary tool start with the prompt RPC ID read at
   ingress. A cancellation or normal-end sweep can remove only that
   request's active cards. The exact predecessor tool-tail barrier still
   orders the sweep behind its backlog; cancellation still returns without
   waiting for foreground delivery.
2. Own the native session transition before classifying a restore and before
   resetting MCP or starting attachment. The claim spans the provider RPC
   and native binding. Initially foreign contenders reclassify after the
   previous install. Only a current-handle claim needs that handle's prompt
   gate and an observed prompt boundary. Load, resume, and resume-to-load
   fallback use the same claim.
3. Only a typed SDK load result or a well-formed remote-error envelope for
   that exact request resolves its replay quarantine. A malformed reply
   cannot qualify the installer for new Plan or command-catalog frames.
   The fence lasts through local failure; proof for a different request
   does not clear it.

RED against `d1efe5bc538006a5905636cf64593bf4f7b70d78` (the restore test
was isolated with fixes 1 and 3 already applied):

- `TestReviewRound25TwoAbandonedSweeps`: the nil-tail sweep emitted A's
  already-forwarded read cancellation as B's current activity, rather than a
  stale cancellation for A's settled turn.
- `TestReviewRound25ForeignClaimBecomesSameHandle`: both WS entry points
  wrote while B was open, reset a held MCP request and published an extra
  attachment attempt. `session/load` also swallowed B's actual bash offer.
- `TestReviewRound25MalformedLoadReplyDoesNotQualifyReplay`: `models:false`
  and an incomplete remote error released the old fence, publishing an
  ambiguous Plan and command catalog. A later valid typed result still
  left the wrongly admitted command in the event stream.

The RED selection from `apps/backend` was `go test -trimpath -p=4 -count=1
-timeout=40s -run '^TestReviewRound25'`, against the three owning packages:
`./internal/agent/runtime/lifecycle`, `./internal/agentctl/server/api`, and
`./internal/agentctl/server/adapter/transport/acp`.

GREEN: the three round-25 regressions and adjacent OMP, cancellation, and
restore controls passed under `-race` in ACP, agentctl API, lifecycle, and
process. The journal fixture uses two ACP pipes, both backed-up FIFOs,
bbolt, and SQLite projection. It also checks that B can still cancel a
tool it actually opened. The restore fixture uses the real adapters and WS
handlers for load and resume, proves the MCP request and attachment
attempt isolation, and checks cancellation releases the claim. The replay
fixture admits UI again only after typed-success or valid-error proof, and
keeps replay text, cards, and workload offers suppressed.

```bash
pattern='^(TestReviewRound(23|24|25).*|TestOMP.*|TestRound21StaleOMPCancellationReconcilesOnlyItsExistingCard|TestBackgroundWorkUpdatedLeavesClarificationWatchdogArmed|TestRefusedRestoreClaimLeavesMCPRequestIntact|TestLoadSession.*|TestProviderRestoredLoad.*|TestResetSessionSerializesConcurrentLoadDuringClose)$'
go test -trimpath -race -p=5 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agentctl/server/adapter/transport/acp ./internal/agentctl/server/api \
  ./internal/agent/runtime/lifecycle ./internal/agentctl/server/process \
  ./internal/orchestrator
```

The outer command reached its deadline after returning the four passing
package results above and before returning an orchestrator result. A separate
watchdog/card-only `-race` invocation and its non-race fallback also reached
their outer deadlines without a package result. The two-pipe journal fixture
did verify that no B-attributed cancellation for A reaches the projection.

The initial hook flagged nested load-reply validation. After extracting
it, `go test -trimpath -race -p=5 -count=1 -timeout=90s -run
'^TestReviewRound25'` passed again in ACP, agentctl API, and lifecycle.
Changed-package Go lint reported zero issues with a local deadline-only
extension. No hook configuration or tracked lint wrapper was changed.

`gofmt -l` reported no differences on the changed Go files. No production
SQL, schema, or migration changes; PostgreSQL and SQL guard not triggered.
No broad test, browser, live OMP provider, or steering validation.

### Round 27: rebound native handles and prompt response proof

1. A previously retired handle gets a fresh scope and workload identity when
   an accepted native binding makes it current again. Earlier and replayed raw
   call IDs remain ambiguous; known prior job reports stay off the card path.
   The previous scopes keep their retirement slots and terminal evidence for
   reap. Same-handle resume keeps the current scope.
2. `session/prompt` proves a boundary only when the exact reply was qualified
   at ingress and the SDK joined its notification watermark. A missing
   `stopReason` cannot complete the prompt, acknowledge cancellation, or
   authorize same-handle restore. A valid late wire reply still qualifies
   foreground attribution, but only a subsequent joined prompt can clear
   restore uncertainty on that handle.

RED on `4a378558ea1f127cceb733ba19f3a46d2aa0d02b`:

- `TestReviewRound27ReboundNativeHandleTracksFreshJobs`: A→B→A finished
  restoring but the unique new call in A produced no workload.
- `TestReviewRound27MissingPromptStopReasonIsNotRestoreProof`: `{}` left
  `ClaimNativeRestore` successful. Valid `end_turn` and remote-error controls
  passed.
- `TestReviewRound27MissingPromptStopReasonRefusesPublicRestores`: both
  WebSocket restore entry points wrote to the peer after `{}`, cancelled a
  pending MCP request, and emitted an attachment attempt.
- `TestReviewRound27MalformedCancelReplyIsNotAcknowledged`: cancellation
  returned success without a valid prompt reply.

GREEN: all four tests passed on the actual two-pipe ACP connection. The
rebind test covers a fresh launch and terminal result, refusal to admit
earlier/replayed IDs, unchanged retirement of the old running workload, and
the old terminal result at reap. Both WebSocket entry points leave the
pending MCP request intact and emit no attachment attempt after refusal; a
valid successor reply allows both effects through the same endpoint.

From `apps/backend`, both commands passed (the first was the RED selection
on the base, with the malformed-cancel case reproduced separately):

```bash
go test -trimpath -p=5 -count=1 -timeout=40s -v -run '^TestReviewRound27' \
  ./internal/agentctl/server/adapter/transport/acp ./internal/agentctl/server/api
pattern='^(TestReviewRound(23|24|25|27).*|TestOMP.*|TestRefusedRestoreClaimLeavesMCPRequestIntact)$'
go test -trimpath -race -p=5 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agentctl/server/adapter/transport/acp ./internal/agentctl/server/api \
  ./internal/agent/runtime/lifecycle
```

The race selection includes abandoned cancellation, queued successors, late
responses, foreign handles, and prior journal/SQLite projection controls.
Changed-file `gofmt -l` was empty. Documentation catalog validation and the
specification linter (including its 36 tests) passed. No SQL, schema, or
migration change; PostgreSQL and SQL guard not triggered. No broad suite,
browser, live provider, or steering validation in this round.

### Round 28: retired handles, exact reply receipts, and card routing

Visibility only. The restore claim checks the target handle under the native
transition lease, independently of the current handle. Invalidation retains
the exact unobserved prompt fence before releasing the gate. A valid late
reply on its own does not authorize restoration. Public resume of a different
bound handle is refused before resetting MCP or starting attachment; public
load can still bind a genuinely foreign handle.

OMP enables SDK strict responses. The SDK consumes the first parseable reply
for an ID before joining its notification watermark, even when strict envelope
validation or subsequent typed decoding rejects the reply. Ingress therefore
records the first candidate once, including equivalent numeric IDs. A
duplicate cannot establish foreground, completion, cancellation, restore, or
load replay proof. A valid first reply after the prompt waiter left can still
recover foreground attribution, but not restore authority.

Tool notifications carry the accepted binding through both FIFOs. A
non-current binding cannot reach card normalization. On a rebound handle an
ambiguous ordinary result cannot touch a successor card, and a retained task
call identifies an unseen job alias without modifying the retired workload.

RED on `5d1a15d9c7de0db705ee2da2a5c80acb2a7359ba`, using the actual SDK
and adapter on two pipes:

- `TestReview28PublicRestoreRetiredHandleNeedsItsOwnBoundary`: both WebSocket
  paths wrote to the peer, cancelled a pending MCP request, and emitted an
  attachment attempt. `TestReview28ReturningToHandleWithOpenPromptCannotBindRetiredLaunch`
  bound the retired A prompt's late launch into rebound A.
- `TestReview28DuplicateReplyCannotLendWatermark`: the wrong-version first
  reply completed the prompt or acknowledged Cancel and allowed restore. A
  wrong-version numeric alias had the same failure. With an invalid typed
  result or missing stop reason, a valid duplicate falsely qualified the
  successor's foreground answer, despite the first call returning an error.
- `TestReview28RetiredHandleCannotConsumeSuccessorCard`: A's ordinary terminal
  emitted against B's raw call ID; B's actual terminal lost its payload.
  `TestReview28ReboundRetiredTaskRekeyStaysOffForeground` emitted an unknown
  retired alias as foreground tool activity.

The reply RED was repeated with the adapter FIFO and the SDK FIFO both full
at the duplicate, overlaying only base sources in cache-drive scratch. The
updated `TestReviewRound25MalformedLoadReplyDoesNotQualifyReplay` also failed
on the base: a valid duplicate result or error unblocked replay UI and let a
prompt reach the peer. The old expectation that a valid duplicate could
qualify a consumed malformed load no longer applies. The round-23 and
round-24 controls still cover a valid first reply after a local load timeout.

GREEN from `apps/backend`:

```bash
pattern='^(TestReview28.*|TestReviewRound(23|24|25|27).*|TestOMP.*|TestRefusedRestoreClaimLeavesMCPRequestIntact)$'
go test -trimpath -race -p=5 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agentctl/server/adapter/transport/acp ./internal/agentctl/server/api \
  ./internal/agent/runtime/lifecycle
```

After extracting live-frame routing, the focused ACP race rerun passed:

```bash
pattern='^(TestReview28.*|TestReviewRound25MalformedLoadReplyDoesNotQualifyReplay|TestReviewRound27ReboundNativeHandleTracksFreshJobs|TestOMP(JobCardRouting|TaskRekeyUsesInvocationAggregateIncludingTombstone))$'
go test -trimpath -race -p=5 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agentctl/server/adapter/transport/acp
```

Changed-file `gofmt -l` reported no differences.

The selection covers a qualified A→B→A unique job, genuinely foreign load,
same-handle late and abandoned replies, ordinary success and remote error,
acknowledged cancellation, the genuine current B card and task rekey, and
the unchanged replay paths. The lifecycle selection includes the existing
journal/SQLite projection controls. No SQL, schema, or migration change;
PostgreSQL and SQL guard not triggered. No broad suite, browser, live
provider, or steering validation in this round.

### Round 29: foreign restore arbitration and replay ownership

- **AC-012.6, AC-012.7 / prompt ownership:** The native transition keeps the
  target stable during the foreign load RPC. After the RPC, binding must
  acquire the prompt gate without waiting for an active turn. A refused
  binding leaves the outgoing prompt and its terminal path intact. It
  publishes no replay catalog and can be retried after the prompt finishes.
- **AC-012.3, AC-012.6 / retired raw call:** A rebound scope quarantines
  unbound async updates for retained raw IDs, even if the retired invocation
  never reported a job ID. No workload, card, or successor foreground
  activity is created. Unique current launches, ordinary updates, and
  task aliases retain their existing routing.
- **AC-012.6 / replay UI:** OMP prompts leave the exact load epoch intact.
  Stamped replay Plan and commands belong to that installer; the command
  snapshot is published in the binding FIFO only on commit. The installer
  cannot consume late, ambiguous, or abandoned replay.

RED on `f48ee9afadaa1f3b12433200cf3bf5c91971e344`, from `apps/backend`:

```bash
go test -trimpath -race -p=5 -count=1 -timeout=90s -run '^TestReview29' \
  ./internal/agentctl/server/adapter/transport/acp ./internal/agentctl/server/process
```

In both real-pipe orderings, the restore returned success, displaced A, and
A's successful dispatch had no terminal record on journal replay. The
launch-only regression leaked one tool update into the successor. The
ordered-success replay regression emitted A's live Plan and commands but
neither of B's exact replay reports.

The GREEN race selection used
`^(TestReview(28|29).*|TestReviewRound(21|22|23|24|25|27).*|TestOMP.*|TestRefusedRestoreClaimLeavesMCPRequestIntact)$`
with `go test -trimpath -race -p=5 -count=1 -timeout=90s -run "$pattern"`.
ACP, agentctl process, and runtime lifecycle passed, including acknowledged
cancel, late and overlapping replay, current task rekey, and journal/SQLite
projection controls. Both race orderings kept A's exact terminal and
admitted a B prompt after retry, with its own durable terminal. The
ordered-success replay test confirmed both RPCs succeeded: A emitted its
live UI and B emitted its exact Plan and commands only after binding.

The initial API selection exposed a round-28 fixture that required a load
to evict an admitted prompt. Both round-28 controls now abandon the local
turn explicitly while the peer RPC remains open, preserving the original
late-reply and retired-handle checks without relying on prompt eviction.

The focused API rerun passed:

```bash
pattern='^(TestReview28PublicRestoreRetiredHandleNeedsItsOwnBoundary|TestReviewRound(25|27).*|TestRefusedRestoreClaimLeavesMCPRequestIntact)$'
go test -trimpath -race -p=5 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agentctl/server/api
```

Changed-file `gofmt -l` was empty. No SQL, schema, or migration changes;
PostgreSQL and SQL guard not triggered. No browser, live OMP, or steering
changes or checks. The concurrency regressions are driven at the ACP wire
and journal boundaries; the browser fixture remains owned by WO04.

### Round 30: exact foreign restore commit and metadata ownership

- **AC-012.6, AC-012.7 / attachment and terminal:** A foreign OMP load
  stages its own MCP attachment without resetting the backend or displacing
  the bound attachment. Injected MCP requests carry the staged attempt's
  evidence identity, not a tool authorization credential. An admitted
  outgoing prompt still wins at the provider reply. Refusal discards only
  the staged attempt and its observations; a retry promotes its own
  attempt at the native binding barrier, with the prompt gate held.
- **AC-012.6 / command catalogs:** Wire ingress captures the exact current
  binding or pending restore installer. The worker revalidates that
  identity before conversion or caching. A target's ready catalog stays
  provisional until commit; a refused, never-bound, or retired handle
  cannot publish to the outgoing session.
- **AC-012.6 / Plan FIFO:** The same installer stages Plan and commands
  through the binding barrier. A qualified post-reply snapshot displaces
  replay, including an explicit empty live Plan. An empty historical Plan
  retains its existing no-op semantics.

On `b17986c83e5670cefc04345e7cf452f849e857b8`, focused race RED through the
public agent-stream dispatch and ACP pipes reproduced all three defects:
both prompt orderings returned `MCP request cancelled: session reset` and
displaced A's attachment evidence; the refused catalog case emitted B and
never-bound metadata, and the success control emitted retired A metadata;
the live nonempty and empty Plan snapshots were both followed by the
historical Plan. The round-30 API regressions now also drive a WebSocket
upgrade through the production router and send the pending MCP reply over
that socket. The existing round-29 process regression exercises the actual
durable delivery journal separately.

The final focused GREEN race run passed ACP, the API, process delivery,
runtime lifecycle, and the MCP server:

```bash
cd apps/backend
pattern='^(TestRound30.*|TestReview(28|29).*|TestReviewRound(24|25|27).*|TestRefusedRestoreClaimLeavesMCPRequestIntact|TestOMP.*(Restore|Replay|Load|Background).*|TestMCP(Attachment|ProtocolCompatibility).*|TestLoadSuppression.*|TestBuiltinSession.*|TestSessionAuthentication.*)$'
go test -trimpath -race -p=5 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agentctl/server/{api,adapter/transport/acp,process} \
  ./internal/mcp/server ./internal/agent/runtime/lifecycle
```

The first wider run exposed a round-25 fixture tied to L1's old reset
timing. It now inserts the protected MCP request after L1 binds, while L2
is still waiting; L2's exact same-handle refusal remains before the RPC.
Changed-file `gofmt -l` reported no differences. No SQL, schema, or migration
changes; no PostgreSQL or SQL guard rerun. No browser, live OMP, steering,
or broad suite run in this round.

After the lint-driven extraction of binding helpers, the focused race
rerun passed API, ACP, and process delivery with:

```bash
pattern='^(TestRound30.*|TestReview(28|29).*|TestReviewRound(24|25|27).*|TestRefusedRestoreClaimLeavesMCPRequestIntact|TestHandleWSLoadSession.*|TestLoadSession.*|TestCodexMCPStartupWarningBuffersUntilNewSessionBinding)$'
go test -trimpath -race -p=5 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agentctl/server/{api,adapter/transport/acp,process}
```

Changed-package Go lint (`scripts/lint-go-changed` on the round-30 Go files)
passed with zero issues, using the normal deadline.

### Round 31: exact OMP create and reset installation

- **AC-012.6 / initial metadata:** The outbound `session/new` request and
  its first matched valid reply give the provisional installer an exact native
  handle and metadata epoch. Only the successful bind FIFO entry promotes
  its staged Plan and command catalog. Canceling before binding leaves the
  previous handle in place; refused, malformed, unmatched, abandoned, and
  never-bound handles cannot publish their metadata.
- **AC-012.6 / MCP attachment:** New and Reset stage a request-tagged attempt
  inside the same serialized transition before writing the RPC. A pending
  foreign load can finish without losing its own evidence to queued creation.
  The create attempt promotes and drains only at the native bind; refusal
  discards it without displacing the current attachment.

On `45f0af97c6bd7e9db42f7835220603d43db110b6`, race RED with `-run '^TestRound31'`
lost both initial metadata events for New and Reset, bound after cancellation
and on an empty handle, and attributed create-time and post-bind MCP HTTP
evidence to B instead of C. The regressions use the real two-pipe ACP FIFO
with forwarding parked, and the production agent-stream WebSocket and MCP
HTTP routes with B's restore held and C queued.

Focused GREEN: ACP, agentctl API, and MCP server passed:

```bash
cd apps/backend
pattern='^(TestRound3[01].*|TestReview(28|29).*|TestReviewRound(24|25|27).*|TestOMP.*(Restore|Replay|Load).*|Test(NewSession|ResetSession|HandleWS(New|Load|Reset|Resume)Session|LoadSuppression|BuiltinSession|SessionAuthentication|MCPAttachmentObserver|MCPProtocolCompatibility_(LegacyDeleteKeepsConnectionOwnedEvidence|ModernEvidenceUsesRequestAttemptSnapshotAcrossRollover)).*|TestCodexMCPStartupWarningBuffersUntilNewSessionBinding|TestCopilotNativeBindingBuffersAcrossNewSessionReplacement|TestRefusedRestoreClaimLeavesMCPRequestIntact)$'
go test -trimpath -race -p=5 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agentctl/server/{adapter/transport/acp,api} ./internal/mcp/server
```

After extracting the binding wait helper for the cyclomatic-complexity limit,
ACP and API passed the final focused race rerun:

```bash
pattern='^(TestRound3[01].*|TestCodexMCPStartupWarningBuffersUntilNewSessionBinding|TestCopilotNativeBindingBuffersAcrossNewSessionReplacement|TestReviewRound(24|25|27).*|TestHandleWS(New|Reset)Session.*)$'
go test -trimpath -race -p=5 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agentctl/server/{adapter/transport/acp,api}
```

Changed-package Go lint passed with zero issues and the normal deadline.

Changed-file `gofmt -l` was empty. No SQL, schema or migration changes;
no PostgreSQL or SQL guard rerun. No rendered surface, live-provider,
or steering changes or checks; WO04 still owns browser and real OMP
release evidence.

### Round 32: accepted OMP setup through lifecycle reset

- **AC-012.6 / Plan and commands:** The ACP notification worker qualifies
  setup with the accepted native handle and attachment attempt, separately
  from live prompt identity. The lifecycle reset matches both fields to its
  exact response and keeps the final drain ordered with live ingress. Plan
  snapshots project todos, including an explicit empty clear, without
  starting a turn, refreshing prompt activity, or cancelling a clarification
  watchdog. Live prompt Plans still use the foreground path. New, load and
  resume share the setup provenance; legacy ACP replay behavior is unchanged.
- **AC-012.6 / MCP attachment:** The adapter qualifies the accepted attempt
  preamble and tagged connection evidence with the same native binding.
  Lifecycle publishes the preamble once and only then its matching evidence,
  even across the final drain. Retired scoped HTTP callbacks cannot acquire
  the successor's identity; wrong, refused and predecessor attempts cannot
  replace the accepted reset attachment.

Race RED: `TestRound32ResetBindingMetadataAtLifecycle` lost early/final B
Plans, projected late stale A and wrong-owner Plans, and changed Ready to
Running. `TestRound32ResetBindingMCPAtLifecycle` lost B's preamble and
initialization evidence in both reset schedules. The public ACP/agentctl
WebSocket tests found missing setup Plan ownership and absent MCP native
identity on the accepted preamble and observations.
The direct same-handle resume case also showed the refused RPC's Plan
published under the current handle. It now stages metadata in the restore
installer and preserves the accepted reset owner across a successful resume.

Focused race GREEN for the adapter, public API, process reporter, runtime
client, lifecycle ingress, and MCP server:

```bash
cd apps/backend
pattern='^(TestRound3[012].*|TestContextReset.*|TestFinishContextReset.*|TestManager_ResetAgentContext_(ReappliesSessionRuntimeConfig|DelayedProviderSessionIsFenced)|TestLoadSuppression.*|TestHandleWS(New|Reset|Resume|Load)Session.*|TestReviewRound(24|25|27).*|TestMCPProtocolCompatibility_(LegacyDeleteKeepsConnectionOwnedEvidence|ModernEvidenceUsesRequestAttemptSnapshotAcrossRollover)|TestMCPSessionResultCarriesExactRequestMetadataAndIdentity|TestPublishMCPAttachment.*)$'
go test -trimpath -race -p=5 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agentctl/server/{adapter/transport/acp,api,process} \
  ./internal/agent/runtime/{agentctl,lifecycle} ./internal/mcp/server
```

The lifecycle cases drive the public runtime reset request and real WebSocket
ingress. They cover setup before the reply, during the final drain, and after
Ready. The final-drain test delivers live evidence while publication of its
preamble is paused. The API tests drive real ACP pipes and tagged MCP
requests, including refusal and a delayed report from the prior attachment.

The SQLite-backed orchestrator todo/watchdog cases also passed:

```bash
go test -trimpath -race -p=5 -count=1 -timeout=90s \
  -run '^(TestRound32BindingTodosDoNotCancelClarificationWatchdog|TestResumeTodos.*|TestRejectedMCPStartupWarningDoesNotCancelClarificationWatchdog)$' \
  ./internal/orchestrator
```

Changed Go files are gofmt-clean. No SQL, schema or migration changes;
no PostgreSQL or SQL guard rerun. No rendered surface or steering change;
WO04 retains browser and live-provider release verification.

The normal Go lint hook hit its 5-minute package-loading deadline. The
commit retry extends only the local timeout to 20 minutes; the repository
script, selected packages and hook rules are unchanged.

### Round 33: keep the accepted MCP attachment through reset and reconnect

- **AC-012.6 / Reset prefix:** Exclude known outgoing owners before
  spending the reset setup budget. Retain one preamble per bounded candidate
  independently of rolling observations, in the same FIFO. The reply still
  selects the exact native handle, attempt and startup generation. The final
  drain precedes live ingress, and duplicate or wrong-owner preambles never
  restart the accepted history.
- **AC-012.6 / Reconfiguration:** Stage same-handle OMP resume and load
  attachments under the native restore claim. Promote the selected attempt
  and reset the MCP backend only inside the joined successful bind. Refusal
  discards the candidate and leaves the previous owner and in-flight MCP
  requests intact. Lifecycle continues to record final refusal as failed apply
  without advancing the accepted revision. A successful reconnect advances
  the MCP attempt independently of the Plan/commands binding. A scoped
  preamble names its exact predecessor, and late evidence cannot cross into
  the new attachment.

Race RED: `TestRound33PredecessorPrefixCannotDropAcceptedMCPPreamble` lost
B's preamble and both observations after 256 A frames.
`TestRound33ResetPreambleHasSeparateBudget` lost the preamble after the
observation budget filled with a nonmatching attempt.
`TestRound33PublicSameHandleMCPReconfiguration` drove the public agent-stream
WebSocket, managed ACP process, MCP HTTP, and attachment reducer: both
provider refusals replaced the accepted attempt and cancelled an outstanding
MCP request. The accepted direct resume also lacked native attachment scope.
`TestRound33MCPReconfigurationAfterLifecycleReset` could not project the new
revision and still admitted evidence for the retired attachment.

Focused race GREEN in ACP, API, process, runtime agentctl, lifecycle and the
MCP server. The public test covers direct resume refusal, load fallback
refusal, successful direct and fallback reconnects, Plan/commands
ownership, and late old-generation callbacks. The lifecycle tests exercise
real runtime WebSocket ingress, including round-32 early, final-drain, and
live ordering and duplicates. The existing MCP failure tests verify that
the applied revision remains unchanged on refusal.

```bash
cd apps/backend
pattern='^(TestRound3[0123].*|TestContextReset.*|TestFinishContextReset.*|TestManager_ResetAgentContext_(ReappliesSessionRuntimeConfig|DelayedProviderSessionIsFenced)|TestLoadSuppression.*|TestHandleWS(New|Reset|Resume|Load)Session.*|TestReviewRound(24|25|27).*|TestMCPProtocolCompatibility_(LegacyDeleteKeepsConnectionOwnedEvidence|ModernEvidenceUsesRequestAttemptSnapshotAcrossRollover)|TestMCPSessionResultCarriesExactRequestMetadataAndIdentity|TestPublishMCPAttachment.*|TestApplyPendingSessionMCPFailurePreservesAppliedRevision|TestMCPSessionExclusionIdleAcceptanceAndFailure)$'
go test -trimpath -race -p=5 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agentctl/server/{adapter/transport/acp,api,process} \
  ./internal/agent/runtime/{agentctl,lifecycle} ./internal/mcp/server
```

The legacy advertised-resume, fallback, auth refusal, settings identity and
HTTP/SSE MCP catalog cases passed separately:

```bash
pattern='^(TestLoadSession(PrefersAdvertisedResume|FallsBackToReplayOnlyWhenResumeUnsupported|AuthenticationFailureDoesNotMarkMCPServersFailed|ResumeFailurePreservesIdentity)|TestResumeSessionAuthenticationFailureDoesNotMarkMCPServersFailed|TestMCPSession(NewAndLoadUseHTTPWithSSEFallback|ResumeUsesAdvertisedCapabilityAndMCPList)|TestMCPToolCatalogRemainsAvailableAfterAgentSessionLoad)$'
go test -trimpath -race -p=5 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agentctl/server/{adapter/transport/acp,api}
```

`scripts/lint-go-changed` reported zero issues for lifecycle, ACP, API and
streams. The normal Go lint hook hit its 5-minute deadline. For the retry,
a temporary worktree-local launcher delegates to the original hooks and
extends only Go lint to 20 minutes, without changing packages or rules.

Changed Go files are gofmt-clean. No SQL, migration, rendered surface or
steering changes. No broad suites, PostgreSQL, SQL guard, or Playwright runs;
WO04 retains browser and live-provider release evidence.

### Round 34: join reset admission and isolate restore setup

- **AC-012.6 / Idle selection:** Take reset-operation admission before startup
  and prompt admission. Reset buffering starts only after previously admitted
  operations drain. A selection saved during reset finalization stays pending;
  the reset handoff re-reads the latest selection for the current execution.
- **AC-012.6 / Restore fallback:** Give each outbound OMP restore RPC its own
  MCP attempt and wire tag. Discard the refused resume before sending fallback
  load. Only the exact native bind promotes its MCP stage; total refusal
  preserves the previous attachment, and load replay retains its independent
  Plan and command-catalog ownership.
- **AC-012.6 / Setup volume:** Retain the latest qualified Plan and command
  snapshots per bounded candidate, including explicit clears. Keep exclusion
  diagnostics, delivery results, and one connection-evidence window per
  preambled candidate on independent bounds. Replay retains FIFO order across
  early and final drains, with the preamble preceding its evidence. The reset
  reply still selects the exact handle, attempt, and startup generation.

Race RED against `fa89d628d9e3bfc59403060244c8074de2cfae8d`:

- `TestReview34IdleApplyInsideResetFinalDrain`: an idle resume entered the
  provider while final B preamble publication was held. The saved successor
  attempt was not the stream's current attachment, and its tools evidence
  did not project.
- `TestReview34RefusedResumeEvidenceDoesNotEnterAcceptedFallback`: advertised
  resume and fallback load used the same tag. A load with no HTTP initialize
  acquired refused-resume evidence, and a late initialize on the refused tag
  reached the accepted attachment's evidence stream.
- `TestReview34AcceptedSetupSaturation`: 1,024 resolution exclusions dropped
  the accepted Plan, commands, and initialize observation before reply and
  during finalization. An explicit empty command snapshot did not project.

The lifecycle cases use the runtime WebSocket ingress and hold final publication
at the B preamble. The idle case verifies the newest configured server on the
outbound reconnect and compares the saved and observed attempts through a
second rollover. The API case uses the public agent WebSocket, real ACP pipes,
and tagged MCP HTTP, with a winning-load initialize positive control and
refused-tag requests while the load is speculative and after it is accepted.

Focused race GREEN (lifecycle, ACP, and public agentctl API):

```bash
cd apps/backend
pattern='^(TestReview34.*|TestRound(30|31|32|33).*|TestContextReset.*|TestFinishContextReset.*'
pattern+='|TestMCPIdleUpdateCompletesWithCallbackAndQueuedStartupWriter|TestApplyPendingSessionMCP.*'
pattern+='|TestHandleAvailableCommandsEvent.*|TestLoadSession(PrefersAdvertisedResume|FallsBackToReplayOnlyWhenResumeUnsupported)|TestLoadSuppression.*)$'
go test -trimpath -race -p=5 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agent/runtime/lifecycle ./internal/agentctl/server/{adapter/transport/acp,api}
```

The preceding affected-boundary race run also passed in runtime agentctl,
agentctl process, and the MCP HTTP server. Changed Go files are gofmt-clean.

After extracting the reset owner predicate to satisfy cyclomatic lint, the
round-34 regressions and neighboring reset cases passed again under `-race`:

```bash
go test -trimpath -race -p=5 -count=1 -timeout=90s \
  -run '^(TestReview34.*|TestRound(32|33).*|TestContextReset.*|TestFinishContextReset.*)$' \
  ./internal/agent/runtime/lifecycle ./internal/agentctl/server/api
```

`scripts/lint-go-changed` reported zero issues in the changed lifecycle, ACP,
and agentctl API packages. The local wrapper extended only the Go lint deadline
from five to twenty minutes; no packages, rules, or hook gates were changed.

No SQL, schema, steering, or rendered UI changes. WO04 retains browser and
live-provider release evidence.

### Round 35: queued reset intent and authoritative MCP replay

- **AC-012.6 / Admission:** Reserve the reset before waiting for the lifecycle
  and exclusive operation leases. New provider readers refuse or defer; the
  outgoing reader's stream remains live until exclusive ownership begins.
  Cancellation clears only its owner’s intent and hands the pending MCP
  selection back to the unchanged native session. Success hands off after
  final publication and lease release; uncertain provider outcomes remain
  fenced.
- **AC-012.6 / Setup volume:** Keep configured descriptors, delivery, and
  acceptance facts per exact attempt and server, in producer order, separate
  from diagnostic and exclusion counts. Builtin names have reserved space;
  the reset reply still selects the native handle, attempt, and startup
  generation.
- **AC-012.6 / Connection replay:** Lifecycle and speculative MCP HTTP share
  one bounded retention policy. Duplicate activity coalesces within the
  server's connection segment; use and catalog snapshots use their latest
  retained position. Connection transitions and catalogs do not spend the
  activity budget. Replay preserves close-before-reconnect order and does
  not promote refused stage evidence.

Focused race RED against `94287ebc5eb400b7b3be55d5a05f535df4607e32`:

- `TestReview35QueuedResetClosesNewModeAdmission`: `agent.session.set_mode`
  reached the public agentctl WebSocket with the old lease held.
- `TestReview35ResetAcceptedDeliverySurvivesConfiguredPrefix`: the last
  profile descriptor and accepted builtin binding were missing after both
  the pre-reply and final-drain production-shaped setup prefixes.
- `TestReview35ResetAcceptedConnectionCloseSurvivesActivityPrefix`: both
  drains kept the old connection/catalog and lost the close after duplicate
  activity. `TestReview35SpeculativeHTTPRetainsCloseReconnectAndCatalog`
  reproduced the same loss through tagged HTTP initialize, list, call,
  delete, and reconnect before promotion.

Focused race GREEN (all four packages):

```bash
cd apps/backend
pattern='^(TestReview3[45].*|TestRound(30|31|32|33).*|TestContextReset.*|TestFinishContextReset.*'
pattern+='|TestManager_ResetAgentContext_(ReappliesSessionRuntimeConfig|DelayedProviderSessionIsFenced|FallbackReusesCapturedRuntimeConfig)'
pattern+='|TestApplyPendingSessionMCP.*|TestMCPIdleUpdateCompletesWithCallbackAndQueuedStartupWriter'
pattern+='|TestMCPAttachmentObserver.*|TestMCPProtocolCompatibility_.*Evidence.*|TestBuiltinAttachment.*)$'
go test -trimpath -race -p=5 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agent/runtime/lifecycle ./internal/agentctl/types/streams \
  ./internal/mcp/server ./internal/agentctl/server/api
```

Changed Go files are gofmt-clean. `scripts/lint-go-changed` reported zero
issues in lifecycle, agentctl streams, and the MCP HTTP server, with only
the local Go lint deadline extended to twenty minutes.

No SQL, schema, steering, or rendered UI changes. WO04 retains browser and
live-provider release evidence.

### Round 36: reset dispatch, MCP lifetimes, retained restart

AC-AGENTS-BACKGROUND-WORK-012.6:

1. Exclusive reset admission blocks new provider work without closing the
   outgoing stream boundary during local configuration and MCP resolution.
   Local failure leaves the native binding, model catalog, and reader intact
   and hands the deferred MCP selection back to that native session.
2. The reset drains and staged HTTP replay coalesce by server and exact
   connection lifetime. Activity cannot rotate a lifetime. Under the
   existing per-class bound, obsolete closed lifetimes are compacted by
   close order, preferring the churning server's own history. Retained
   setup, catalog, and transitions replay in producer order.
3. A legacy registration owns its observations and close. A mismatched
   request tag does not publish evidence. Initialize and registration use
   the same HTTP request snapshot; stateless requests keep their own path.
4. Explicit and fallback process restart retain the predecessor's stream
   and startup generation until the exact producer/child retained stop
   has reaped and the journal acknowledges its flush target. An uncertain
   stop retains its claim on the execution for a retry; it cannot mark
   the producer dead or grant instance disposal authority.

RED on the round-36 repros before their production corrections:

- `TestReview36CancelAfterExclusiveBeforeProviderDispatch`: outgoing
  evidence hidden; fallback advanced startup, cleared the binding and model,
  and left the reset fenced.
- `TestReview36ResetConnectionPressure`: both drains lost the final
  connection/catalog or authoritative close after transition churn.
  `TestReview36StagedHTTP/connection-pressure` lost the same ordering
  through the tagged HTTP transport.
- `TestReview36StagedHTTP/registered-owner`: an A connection produced
  a tools/list observation for B; its DELETE remained attributed to A.
- `TestReview36FallbackRestartRetainsOutgoingInspectionReader`: both
  restart entry points sent legacy stop to a supporting peer and had no
  exact retained receipt; the child mismatch still permitted replacement.

The base for the affected production paths was
`37283dfa35122a7d835902fda12f308ad75ba14e`.

Focused race GREEN:

```bash
cd apps/backend
pattern='^(TestReview3[56].*'
pattern+='|TestManager_ResetAgentContext_(DelayedProviderSessionIsFenced|CallerDeadlinePrecedesRequestTimeout|FallbackReusesCapturedRuntimeConfig|ReappliesSessionRuntimeConfig)'
pattern+='|TestManager_RestartAgentProcess_(Success|StopErrorIsNonFatal)'
pattern+='|TestMCPAttachmentHistoryConnectionClosedOnlyClearsMatchingConnection'
pattern+='|TestMCPProtocolCompatibility_.*Evidence.*|TestBuiltinAttachment.*'
pattern+='|TestGuardedStopRefusesForeignProducerAndSealedAttempt'
pattern+='|TestGuardedRetainedStopReportsStalledAppendWithoutReleasingOwner'
pattern+='|TestInspectionTeardownKeepsJournalUntilTerminalACK)$'
go test -trimpath -race -p=5 -count=1 -timeout=90s -run "$pattern" \
  ./internal/agent/runtime/lifecycle ./internal/agentctl/types/streams \
  ./internal/mcp/server ./internal/agentctl/server/api ./internal/agentctl/server/process
```

The restart regression runs a scripted ACP child through agentctl HTTP/WS,
projects retirement into SQLite, and observes its bbolt ACK before the
replacement start request, including when that request fails. It also checks
exact child mismatch, successful restart, and absence of a producer death
fence. The queued-cancel and late-provider controls preserve the admission and
uncertainty behavior.

After flattening the retained-stop admission branch for `nestif`, the
round-36 lifecycle tests and the legacy restart and captured-config controls
passed again with `-race`.

Changed Go files are gofmt-clean. No SQL, schema, steering, or rendered UI
changes. WO04 retains browser and live-provider release evidence.

### Round 37: wire admission, MCP frontier, and exact restart recovery

AC-AGENTS-BACKGROUND-WORK-012.6. Reviewed base:
`94fbdb41009e502f658b34fd2f2444d24b229b37`.

1. A reset begins lifecycle buffering and invalidates the outgoing catalog only
   at serialized WebSocket write admission. A proven unsent reset leaves the
   reader, attachment, and runtime model in place and releases deferred MCP
   selection. A write/response failure after admission stays uncertain.
2. A subprocess restart's retained stop has an explicit flush proof. A cap
   refusal or expired response window keeps the exact reaped child and original
   deadline, without discarding the reader or granting disposal. Journal
   capacity and the retained inspection budget still apply after the response
   deadline; the same journal ACK resolves the claim.
3. Tagged HTTP and accepted lifecycle reset replay retain an already-published
   connection's close separately from bounded chatter. The frontier is scoped
   to the exact attachment owner and finite builtin server namespace.
4. `ProcessManagerID` alone is not guarded-stop support. A confirmed old helper
   can use legacy stop; a supporting peer's route refusal, owner mismatch, or
   unavailable proof cannot.
5. The backend checkpoints the exact restart intent separately from destructive
   teardown metadata. Cold recovery restores the admission fence, reads or seals
   the original attempt, and replays the exact owner's retained journal if an
   admitted reap is awaiting ACK. It does not send a new stop or dispose.

RED evidence: the real WebSocket peer saw `agent.session.reset` before the
ordered `agent.session.set_model` barrier; tagged HTTP and the reset final drain
both lost `DisconnectedAt`; the authenticated old durable descriptor/status
case was refused at guarded inventory HTTP 404. Before persisted startup
recovery, the fresh lifecycle manager produced no seal receipt for the held
request. Round 37 review supplied the cap/deadline/refusal RED reproduction.
A successful HTTP reply with a different child generation also reproduced an
incorrectly released restart fence. It is not a guarded refusal.

Separate known race, not rerun: process manager `buildFinalCommand` writes
`m.cmd`; `/status` reads it through `GetProcessInfo`. A durable stream starts a
health monitor with an immediate `client.GetStatus` probe; the successful
restart fixture connects that stream before `client.Start`. Both conflicting
accesses and this probe wiring exist at merge base
`8e0d003da845fd868f5698062a85384207164b70`. The new exact guarded branch reads
teardown inventory and the journal descriptor, not `/status`; retained restart
still closes the predecessor reader before starting the replacement. No change
to process status synchronization in this work order.

Focused GREEN: `go test -trimpath -race -p=5 -count=1 -timeout=90s`
from `apps/backend`, with:

- `./internal/agent/runtime/lifecycle ./internal/agentctl/server/process`:
  `^(TestReview37.*|TestReview36ResetConnectionPressure|TestReview36CancelAfterExclusiveBeforeProviderDispatch|TestManager_ResetAgentContext_(DelayedProviderSessionIsFenced|CallerDeadlinePrecedesRequestTimeout|FallbackReusesCapturedRuntimeConfig)|TestManager_RestartAgentProcess_(Success|StopErrorIsNonFatal)|TestGuardedRetainedStopReportsStalledAppendWithoutReleasingOwner|TestInspectionTeardownKeepsJournalUntilTerminalACK)$`
- `./internal/agent/runtime/agentctl ./internal/mcp/server
  ./internal/agentctl/types/streams ./internal/agentctl/server/api`: matching
  round-37, prior reset and tagged-HTTP controls, connection-close projection,
  and foreign-producer/sealed-attempt refusal.

The lifecycle/proc rerun covers cap refusal through the original response
deadline, releasing capacity without releasing the retirement ACK, positive
empty flush, and a failed replacement start only after retirement is
journaled, projected into SQLite, and ACKed. Fresh backend lifecycle managers
using the same persisted SQLite inventory cover held-before-claim and admitted
closing recovery; they leave agentctl and its journal in place. The held stop
case also replays the sealed request against a real successor on the same
helper. The earlier race invocation was not green: it exposed fixture writes
after stream attach, an unjoined test ACK gate, and a fallback fixture without
an admitted reader.
The rerun uses an immutable pre-attach fixture, a bounded ACK fault, and an
actual WebSocket rejection for the legacy restart fallback.

The scoped Go formatter reported no changed files needing formatting.
`scripts/lint-go-changed` reported zero issues with only the local timeout
extended to twenty minutes.

No SQL or schema change: restart intent uses the existing runtime metadata
CAS and stopped-row update. No rendered UI, steering, push, or PR. WO04 owns
browser and live-provider release evidence.

### Round 38: retained restart continuation and reset replies

Reviewed base: `b1aa0010c0eb3c79462e2f28cfcabff680ca5452`.

1. AC-PLATFORM-DELIVERY-WRITE-COST-001.3: cold restart replay releases
   only its exact projected prefix through the journal durability gate.
   The ACK acquires the replay client lease and revalidates the child,
   journal, and persisted runtime/session owner after the barrier.
2. AC-AGENTS-BACKGROUND-WORK-012.6: authenticated process inventory
   advertises retained subprocess restart separately from guarded disposal.
   Guarded-only peers decline before checkpoint or dispatch; authenticated
   pre-guarded compatibility remains restricted to proven legacy peers.
3. Startup restores read-or-seal ownership from exact durable rows, even
   without an initial endpoint. Kubernetes verifies the saved Pod and helper
   independently of live-child adoption. A retry never sends another stop or
   grants disposal; owner rotation and shutdown cut off the retry.
4. A later public lifecycle Reset can resume its exact saved stop under the
   existing exclusive lease, using the original runtime configuration. It
   does not send a second provider reset or stop. Stop and other operations
   remain fenced until the exact continuation succeeds.
5. A reset reply must match the action and response/error envelope. A
   successful reply needs an explicit boolean and native session identity.
   Omitted, null, malformed, or unrelated evidence remains uncertain, so
   the admitted reset fences the outgoing lifecycle rather than falling back.

RED: `TestNoDirectJournalReleaseCalls` reported the bypass; the cold replay
case observed no durability barrier invocation. The old guarded decoder saw
one restart dispatch; Kubernetes startup made no exact discovery request;
the second public lifecycle Reset still returned closing after the original
ACK. Real WebSocket responses with null/empty results, an empty error, or
the wrong action were treated as definitive or successful.

Focused GREEN: `go test -race -trimpath -p=5 -count=1 -timeout=90s`
from `apps/backend`, selecting:

```text
./internal/agent/runtime/lifecycle ./internal/agent/runtime/agentctl
./internal/agentctl/server/api ./internal/agentctl/server/process
-run '^(TestReview38.*|TestReview37(BackendRestart.*|MismatchedSuccess.*|LegacyDurable.*|RetainedRestartPositiveEmptyFlush|ResetWireAdmission.*)|TestNoDirectJournalReleaseCalls|TestKubernetesRecovery.*|TestResetSession_.*|TestSessionOperationAuthenticationError|TestManager_ResetAgentContext_(DelayedProviderSessionIsFenced|FallbackReusesCapturedRuntimeConfig|ReappliesSessionRuntimeConfig)|TestGuardedRetainedStopReportsStalledAppendWithoutReleasingOwner|TestInspectionTeardownKeepsJournalUntilTerminalACK|TestHandleWSResetSession_.*)$'
```

The cold SQLite recovery case withheld all HTTP release on injected barrier
failure, kept the durable claim, then ACKed one exact stream and prefix.
Kubernetes startup used the production executor and recorded Pod with
authenticated test endpoints: first 503, exact reaped receipt, row rotation
during receipt read, and manager shutdown during receipt read. The live
case issued two public lifecycle resets against the real agentctl and
scripted native process: the original reader's delayed retirement ACK
unblocked the same attempt, one stop, and one successor. Real WebSocket
shapes covered omitted, null, empty, and mismatched replies alongside
existing typed rejection and mixed-version success controls.

The final helper extraction passed the same focused race selection in
`./internal/agent/runtime/lifecycle` and `./internal/agent/runtime/agentctl`.
The server API and process controls passed before that extraction; their
code did not change.
The Kubernetes startup race test passed again after rewriting its test-only
conditionals to satisfy changed-package lint.
The first normal hook run reached the Go lint deadline. The retry uses the
same hooks with only the local Go lint deadline extended to twenty minutes.

The earlier `-tags fts5` race invocation expired before test results; the
focused WO02 race checks above completed. No SQL or schema changes. The
backend tests exercise the affected Reset and startup boundaries; WO04 still
owns rendered/browser and live-provider release evidence. No steering.

### Round 39: exact reset disposition and idle reset admission

Reviewed base: `b4f96c6c6e1406fb77e2ddfcb518e3c212d2f7f5`.

AC-AGENTS-BACKGROUND-WORK-012.6:

1. Cold restart reconciliation refreshes the exact persisted claim before
   checkpointing it. On a version CAS miss the same claim stays retryable;
   a rotated row, incarnation, attempt, or Pod cannot inherit the old reap.
   Cold recovery still never dispatches a stop or disposal.
2. A real, exact seal and a verified guarded-only peer are non-admission,
   not a completed reset. The original conversation, catalog, and prompt
   admission remain available after the retryable refusal. An unknown
   receipt stays fenced, and an admitted attempt still requires its ACK.
3. Manual and workflow idle resets distinguish an unresolved durable
   restart from a stopped row. A lazy reset commits its resume token,
   last-message cursor, and context metadata against the observed runtime
   revision and session incarnation/revision, under launch and deletion
   admission. A refused WebSocket reset writes no success marker.

Focused RED with `go test -trimpath -race`: the Kubernetes restart test's
`metadata`, `cas`, and `local-cas` cases left their recovery guards installed
after a real `UpdateResumeToken`. `TestReview39PublicResetRefusalRestoresOutgoingAgent`
observed a fenced outgoing execution after both a 503 followed by a seal and
a guarded-only capability refusal. `TestReview39WSResetDeclinesHeldColdRestart`
observed a token clear while the receipt read was held;
`TestReview39WSResetCannotClearDisplacedIdleOwner` observed a success marker
after removal and a lost successor token after rotation.

Focused GREEN: `go test -trimpath -race -p=5 -count=1 -timeout=90s`
in `apps/backend`:

- `./internal/agent/runtime/lifecycle ./internal/orchestrator
  ./internal/orchestrator/handlers`, selecting `TestReview39.*`, the
  round 37 backend restart and mismatched-success controls, the round 38
  Kubernetes startup, public reset ACK, ambiguous reply, and guarded-only
  controls, plus the context reset, workflow reset failure, and session
  deletion admission controls. The new Kubernetes same-execution Pod
  rotation control kept the replacement row unchanged.
- `./internal/agent/runtime/agentctl`, selecting
  `TestReview38ResetRequiresExplicitMatchingReply`. This package's wire
  decoder did not change.
- `./internal/task/repository/sqlite -run '^TestReview39IdleContextResetCAS$'`
  passed on SQLite and PostgreSQL 18.6. A version bump, launch-attempt
  change, or incarnation mismatch refused both token and context writes.
  The current stopped row cleared both without affecting other metadata.

`go run -trimpath -p=5 ./cmd/sqlguard ./internal` passed. No schema changes.
Task-store conformance passed for `sqlite3/task` and `pgx/task`:
`go test -trimpath -race -p=5 -count=1 -timeout=150s -v
./internal/persistence/storeconformance -run '^TestStoreConformance$/(sqlite3|pgx)/^task$'`.

The successful manual idle reset emits its divider as a completed
lifecycle message; it does not open a new prompt turn.

The focused lifecycle, orchestrator, and handler race tests passed again
after the lint-driven extraction of failed reset settlement and sealed
claim validation. No storage code changed after the database checks.

`scripts/lint-go-changed` completed with zero issues on the changed Go
packages. The local wrapper extends only the Go lint deadline. The
architecture hook required the idle admission check to go through the
runtime facade; the facade route changed no persistence behavior.

Focused Go formatting was clean. No broad suites, steering, push,
or PR. The tests exercise the real public reset handler and the lifecycle
manager; WO04 still owns browser and live-provider release evidence.

### Round 41: disposed idle owners, rowless resets, and capture storage

Reviewed base: `b37c79a997c0aa717dee5e7036ef7523ecb0e8f5`.

AC-AGENTS-BACKGROUND-WORK-012.6:

- The lifecycle manager reconciles an admitted Docker idle stop against exact
  Engine absence and persists the disposal receipt through idle suspension.
  Manual and on-enter reset can clear the stopped row's conversation under the
  existing row CAS, without consuming the receipt. Open, unreadable, and
  rotated receipts cannot authorize reset.
- A rowless reset compares both exact absence and the observed session
  incarnation and revision under the runtime insertion locks. It retires the
  previous context-window generation, clears the legacy and nested ACP resume
  IDs and the downstream route ID, and preserves unrelated metadata. A stale
  reset neither reports success nor settles a reset error on its successor.
- WO01: Raw exports, build context, and Go scratch stay on the verified cache
  drive outside the checkout. The capture runner publishes by same-filesystem
  replacement and retains the exact per-build image ID. The fixture README
  requires cache-backed storage for the isolated Docker daemon and builder.

Focused RED (`go test -trimpath -race -p=5 -count=1 -timeout=90s`, selecting
`^TestReview41` in `./internal/orchestrator` and
`./internal/task/repository/sqlite`): the real disposal receipt was rejected
by both reset entry points; manual rowless reset rejected absence, and
on-enter reported success with the previous context window still stored.
Both on-enter successor interleavings reported success. SQLite and PostgreSQL
rejected an exact rowless reset. The capture stub also reproduced acceptance
of an off-cache destination and output to a disposable checkout.

WO01 GREEN: `bash -n` on both capture scripts and `run-capture.test.sh`
passed. The stub matrix proves off-cache and checkout refusal before Docker,
private atomic replacement, preservation on export or rename failure,
propagation of a nonzero capture exit status, and immutable image selection
under interleaved builds. No Docker daemon or provider was invoked.

WO02 GREEN: in `apps/backend`, `go test -v -trimpath -race -p=5 -count=1
-timeout=90s` passed in `./internal/orchestrator`,
`./internal/orchestrator/handlers`, `./internal/agent/runtime/lifecycle`,
and `./internal/task/repository/sqlite`, selecting
`^(TestReview(39|41).*|TestProcessOnEnter.*Reset.*|TestResetAgentContext_.*|TestRestartedIdleSuspensionUsesPersistedDisposal)$`.
Observed both reset entry points and actual lazy-launch request selection.
The rowless and stopped-row CAS regressions ran on SQLite and PostgreSQL
18.6. `go run -trimpath -p=5 ./cmd/sqlguard ./internal` passed. Task-store
conformance passed on both engines with `go test -trimpath -race -p=5
-count=1 -timeout=150s -v ./internal/persistence/storeconformance
-run '^TestStoreConformance$/(sqlite3|pgx)/^task$'`. No schema changes.

Changed Go files were formatted. No blanket suites or Playwright run:
the change is at the reset ownership boundary, with unchanged browser
controls; WO04 still owns browser and real-provider release evidence.

### Round 42: standalone receipts, lazy successors, and capture isolation

Reviewed base: `830e9648e31ec1c6ac5318e3efcba0f4e58cb0e1`.

AC-AGENTS-BACKGROUND-WORK-012.6:

- A stopped standalone runtime authorizes idle reset only with an exact,
  completed guarded control-disposal receipt. The incumbent token is cleared
  under the runtime-row and session-revision CAS without altering the receipt.
  Docker keeps its existing target and producer checks.
- Manual and on-enter reset save a fresh-start intent tied to the session
  incarnation and the committed predecessor generation. Focus and status
  honor the same ownership checks. Candidate runtime registration compares
  the launch's observed stopped row or exact absence. The existing
  execution-owned successor CAS accepts the adjacent generation and consumes
  the intent in the same transaction. The old generation remains history.
- WO01: Capture requires a verified cache-backed isolated Engine and its
  built-in Docker builder. A private config and explicit socket pin all calls,
  including cleanup. The immutable image and atomic raw export are retained.

RED on the reviewed base (production files supplied by a Go overlay,
regressions from the working tree): `TestReview42ResetAfterStandaloneGuardedSuspension`
reconciled real guarded control receipts but both reset entries refused the
exact disposal. `TestReview42LazyResetLaunchesSuccessorGeneration` found no
rowless focus launch, stale token acceptance on the stopped row, and no
adjacent delivery identity. Both ran with `go test -trimpath -race -p=5
-gcflags='github.com/kandev/kandev/internal/orchestrator=-l' -count=1
-timeout=90s ./internal/orchestrator`. Independently, the SQLite
`TestReview42IdleResetPreservesExactGenerationAuthority` first reproduced a
late token write and then a late launch overwriting a rotated row. The
capture stub reproduced an implicit default-daemon build and export.

WO01 GREEN: `bash -n` on both capture scripts and `bash run-capture.test.sh`
passed. The stub rejects unspecified/default routing, a wrong or unlabelled
data root, containerd snapshots, off-cache snapshot storage, and a nonlocal
builder. The pinned invocation verifies every Docker operation, including
cleanup, with atomic export and interleaved immutable-image checks. No live
Docker or provider calls.

SQL GREEN: `go test -v -trimpath -race -p=5 -count=1 -timeout=90s
./internal/task/repository/sqlite -run
'^Test(Review(39|41).*IdleContextResetCAS|Review42IdleResetPreservesExactGenerationAuthority|FreshStartGeneration.*)$'`
passed. The reset CAS cases ran on SQLite and PostgreSQL 18.6, including a
late registration racing a row insertion and repeated successor commit.
`go run -trimpath -p=5 ./cmd/sqlguard ./internal` passed. No schema changes.
`go test -trimpath -race -p=5 -count=1 -timeout=150s -v
./internal/persistence/storeconformance
-run '^TestStoreConformance$/(sqlite3|pgx)/^task$'` passed on both engines.

Runtime GREEN: `go test -trimpath -race -p=5
-gcflags='github.com/kandev/kandev/internal/orchestrator=-l' -count=1
-timeout=90s` passed in `./internal/orchestrator`,
`./internal/orchestrator/executor`, `./internal/orchestrator/handlers`, and
`./internal/agent/runtime/lifecycle`, selecting:

```text
^(TestReview(39|41|42).*|TestProcessOnEnter.*Reset.*|TestResetAgentContext_.*|TestFocusTaskSession.*|TestFreshStart.*Generation|TestApplyDeliveryIdentityFreshStart.*|TestRestartedIdleSuspensionUsesPersistedDisposal|TestTrackedStandaloneDisposalSurvivesHelperAndBackendRestart)$
```

The public reset fixtures reconcile guarded standalone disposal over the
control API, then test both entry points with an exact, pending, malformed,
or rotated claim. Focus launches from both reset entries with rowless and
stopped inventory; stale native events cannot refill the token. The matching
event commits generation 2 after generation 1 and a restart reuses it
without another replacement. A reopened SQLite store also proves retained
runtime adoption rejects a token without the committed successor and
rejects the old native identity after the commit.

`node --test scripts/validate-public-docs.test.mjs` (63 tests) and
`node scripts/validate-public-docs.mjs` (56 pages) passed.

Repository checks: `make fmt` completed; its unrelated SDK metadata
formatting was restored. Web, harness, specification, and architecture lint
passed. The first `make typecheck` ran out of heap in web `tsc`. The same
five workspace packages then passed `tsc -p <config> --noEmit` on Node
24.19.0 with an 8 GiB heap and per-package `--tsBuildInfoFile` on `/dev/sdd`.
The web project used the repository config with only its normal generated
changelog and release notes mapped to the cache drive.

Blanket `make test` was not run: the web pretest writes generated files into
this off-cache checkout. The focused backend and offline capture checks do
not require those outputs. No Playwright or live provider release claim;
WO04 still owns that evidence.

### Round 44: terminal-first routing and capture filesystem identity

Base: `5577ce27e17d30f4fa61f9a2301c2c0117780cb9`.

- AC-AGENTS-BACKGROUND-WORK-012.3: `TestRound44OMPTerminalFirstDoesNotForwardLaterJobFrames`
  failed through the real ACP adapter with one extra foreground tool event.
  The first post-terminal running frame now binds job-only. A later duplicate
  terminal does not replace the held terminal output. The bound-card and
  zero-registration mixed-batch controls passed.
- GREEN from `apps/backend`:
  `go test -trimpath -race -v -count=1 -run '^(TestRound44OMPTerminalFirstDoesNotForwardLaterJobFrames|TestOMPAdapterTracksLiveJobAndKeepsJobFramesOffTerminalCard|TestOMPJobCardRouting|TestOMPJobBindingFences)$' ./internal/agentctl/server/adapter/transport/acp`
  (three top-level tests and all card-routing subtests; no test matched
  `TestOMPJobBindingFences`).
- WO01: Offline RED accepted a wrong UUID on the legacy device name and
  replaced the export. GREEN: `bash -n` on both scripts and offline
  `bash run-capture.test.sh` passed in the shared checkout and with only the
  round-44 patch applied to the exact base. Wrong and blank UUIDs on the
  resolved output and daemon data paths were rejected before scratch creation
  or Docker access, preserving the previous artifact. The renumbered-device,
  immutable-image and atomic-export controls passed.
- Scratch and Go caches resolved to clem-cache UUID
  `bdea9e5b-2aad-465b-bc28-9341cd97c078`. No broad in-place `make fmt`,
  `make typecheck test lint`, live capture, or browser run: shared drafts
  must not be reformatted, generated web outputs would land off cache,
  and real-provider/browser evidence is outside this round.
- Selective commit blocked before running hooks: the commit helper writes a
  temporary private index in the linked checkout's Git directory, which
  resolves off clem-cache. A session `TMPDIR` override does not relocate it.
  The standalone round-44 patch excludes every round-43 draft.

### Round 46: task alias settlement and closed-card routing

Base: `b614f056c689d8959c4b26f00a9f81c5bffff878`.

- AC-012.4: `TestReview46RegisteredTaskAliasConsumesEarlierTerminal`
  failed when registered running evidence left the aggregate unsettled.
  It now settles the one aggregate from the exact held terminal; a
  conflicting live terminal, load replay and reap preserve the outcome.
  `TestReview46UnqualifiedTaskAliasCannotConsumeEarlierTerminal` covers
  raw-ID reuse and native-scope retirement through reap.
- AC-012.3: `TestReview46DuplicateFailedDetachedTaskDoesNotForwardAfterClose`
  and `TestReview46ZeroRegistrationMixedTaskForwardsItsInlineResult` caught
  foreground duplicates on the real ACP path. The detached job's first
  outcome is independent of routing. The mixed batch's structured inline
  result forwards once without creating a workload.
- GREEN from `apps/backend`: `go test -trimpath -race -v -count=1 -run
  '^(TestReview46.*|TestRound4[45]OMPTerminal.*|TestOMPAdapterTracksLiveJobAndKeepsJobFramesOffTerminalCard|TestOMPJobCardRouting|TestReview28ReboundRetiredTaskRekeyStaysOffForeground)$'
  ./internal/agentctl/server/adapter/transport/acp`.
- No process restart recovery, browser, or provider execution was exercised.
  These regressions target ingress ordering, workload settlement and
  in-process scope/reap fences. Round 43 remains open.

### Round 47: same-handle replay fences new task aliases

- AC-012.4/.6: `TestReview47LoadReplayFencesUnqualifiedNewTaskAlias`
  drives a same-handle `session/load` over ACP. RED changed the running
  provisional job to completed/17 by consuming the held result under an
  unqualified registered alias. GREEN rejects that alias's running and
  terminal evidence without dropping the existing binding's exact
  provisional failure/91. Reap preserves that terminal.
- GREEN from `apps/backend`: `go test -trimpath -race -v -count=1 -timeout=40s -run
  '^(TestReview47LoadReplayFencesUnqualifiedNewTaskAlias|TestReview46.*|TestOMPAdapterLoadReplayFramesStayUntracked|TestOMPAdapterNativeReplacementRetiresScope|TestReview28ReboundRetiredTaskRekeyStaysOffForeground)$'
  ./internal/agentctl/server/adapter/transport/acp`. Qualified alias
  settlement, raw-ID reuse and native-scope retirement remain covered.
- No process restart, live provider, or browser coverage in this round.
  Round 43 stays open; round 47 has not been integrated or reviewed.

### Round 48: retired alias routing and held-terminal overflow

Base: `226cbef030c6ebba29c66384aa887ab3ee6c4613`.

- AC-012.3: `TestReview48QualifiedLateAliasRemainsJobOnlyAfterCallReuse`
  reproduced one stale foreground event in the second real ACP prompt.
  A qualified registered alias now survives raw-ID reuse as routing identity
  only. The original completed/17 observation is unchanged until reap
  reprojects that same outcome.
- AC-012.4: `TestReview48OverflowDoesNotReholdConflictingTerminal` reproduced
  premature failure when running arrived after a conflicting pre-bind
  terminal replaced the evicted first result. Exact markers are bounded;
  saturation discards unproven pre-bind terminals in the affected scope.
  Both cases reconcile to running, then unknown at grace without post-bind
  evidence, and settle when a real post-bind result arrives.
  `TestReview48OverflowDoesNotSettleTaskOnAliasAdoption` proves the same
  boundary for a registered task alias.
- RED: `go test -trimpath -race -v -count=1 -timeout=40s -run '^TestReview48' ./internal/agentctl/server/adapter/transport/acp`
  failed on the stale foreground event and the premature settlements.
- GREEN from `apps/backend`: `go test -trimpath -race -v -count=1 -timeout=40s -run
  '^(TestReview4[678].*|TestRound4[45]OMPTerminal.*|TestOMPJobScopeFencing|TestOMPJobCardRouting|TestOMPTaskRekeyUsesInvocationAggregateIncludingTombstone|TestOMPAdapterTracksLiveJobAndKeepsJobFramesOffTerminalCard|TestReview28ReboundRetiredTaskRekeyStaysOffForeground)$'
  ./internal/agentctl/server/adapter/transport/acp` passed, including
  retained first-terminal, replay, raw-ID reuse and scope-retirement controls.
  `gofmt -l` reported no differences on the four changed Go files.
- The change owns ingress routing and in-memory evidence only. No process
  restart, live provider, browser, or blanket verification was run. Round 43
  remains open; this is not integration or approval of WO02.

### Round 49: invocation-local lost terminal evidence

Base: `47b642584b0bec4b46d4c7d7eac59ca8c9cce3e1`.

- AC-012.4: keep bounded exact lost-terminal markers. If a marker cannot
  be stored, flag only the invocation whose first terminal was evicted.
  Exact held evidence still wins; a conflicting terminal on alias adoption
  cannot replace an evicted first outcome. Only later, bound evidence settles it.
- RED: focused ACP `go test -trimpath -race -v -count=1 -timeout=40s -run
  '^TestReview49'` passed the 512-input control and failed at 513 and on
  fresh terminal-first retention.
- GREEN: same test flags with
  `^(TestReview4[6789].*|TestRound4[45]OMPTerminal.*|TestOMPJobScopeFencing|TestOMPJobCardRouting|TestOMPTaskRekeyUsesInvocationAggregateIncludingTombstone|TestOMPAdapterTracksLiveJobAndKeepsJobFramesOffTerminalCard|TestOMPAdapterLoadReplayFramesStayUntracked|TestOMPAdapterNativeReplacementRetiresScope|TestReview28ReboundRetiredTaskRekeyStaysOffForeground)$`
  passed. The fresh task settles with the original WorkID and exit 23 in
  both 512- and 513-input cases. First-terminal retention, exact and saturated
  alias adoption, late-alias routing, replay, and scope fencing passed.
  `gofmt -l` reported no differences on the five changed Go files.
- In-memory observation evidence only. No live capture, restart, browser,
  or broad checks. Round 43 remains open; WO02 is not integrated or approved.
