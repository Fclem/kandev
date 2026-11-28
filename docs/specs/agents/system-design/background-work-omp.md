---
status: draft
system: agents
created: 2026-11-28
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-012
  - REQ-AGENTS-BACKGROUND-WORK-013
---

# OMP background work

## Purpose and boundaries

Agents owns Oh My Pi (`omp-acp`) job identity and its ACP observations. This
design extends [shared background work](background-work.md) through its
existing workload observation event, task-store projection, and responsive
viewer. It adds no table, websocket event, frontend state slice, or React
provider branch.

The separate OMP session steering work owns `_session/steering`, the
`features.acpSessionSteering` gate, `SteerEligible`, outcome routing, and
declined-steer requeue. Its documents are
`docs/specs/platform/{requirements,system-design}/acp-session-steering.md`,
designed on branch `feature/omp-mid-turn-steerin-83e`; this package assumes
that work is delivered. Delivery during a background wait depends on an
upstream OMP primitive (see the section on delivery during a background
wait). Kandev adds no release code. Orchestrator admission, queueing,
Send Now, turn capacity, and workflow placement do not change.

## Requirement mapping

Requirements: [OMP background work](../requirements/omp-background-work.md).

| Requirement | Design sections |
| --- | --- |
| REQ-AGENTS-BACKGROUND-WORK-012 | Verified provider behavior; Job tracker; Card routing; Identity, scope, and fencing; Liveness and settlement |
| REQ-AGENTS-BACKGROUND-WORK-013 | Verified provider behavior; Delivery during a background wait; Gating and compatibility |

## Verified provider behavior

The evidence comes from `omp` 19.0.0 over stdio, recorded on 2026-11-28; see
[protocol evidence](../../../plans/omp-background-work/protocol-evidence.md).
Source references point to that release's `packages/coding-agent/src/`.

1. An async `bash` call returns at once. Its tool result is a
   `tool_call_update` with `status: completed` and
   `rawOutput.details.async = { state: "running", jobId, type: "bash" }`.
   - `eval` produces `type: "eval"` jobs only when
     `eval.autoBackground.enabled` is set; `eval` has no `async` input.
   - A `task` call can report `in_progress` frames with `async.state: running`
     before its own result.
   - A task batch can mix detached children with children of a custom
     `blocking: true` agent. The progress frames and the final tool result
     carry the same aggregate `details.async`.
2. The mapper (`modes/acp/acp-event-mapper.ts`) derives an update's `status`
   from `details.async.state`: `running` becomes `in_progress`, `completed`
   becomes `completed`, and `failed` or `cancelled` becomes `failed`. An
   async-progress frame and the tool result cannot always be told apart.
3. OMP keeps `session/prompt` open while any job owned by the session runs. It
   sends no frame when the agent yields. When a job ends, OMP sends updates for
   the launch `toolCallId` with the terminal `async.state`, wakes the agent
   inside the same prompt, and then returns `end_turn`.
4. During that wait, a second `session/prompt` blocks until the jobs end.
   `_session/steering` returns `{ outcome: "promptRequired" }`. It also
   returns that outcome whenever no run is active, including during an abort.
5. `session/cancel` is a notification. It resolves the in-flight prompt with
   `cancelled` and leaves the jobs running. A job that ends while no prompt is
   open produces no ACP frame, and OMP carries its result into the next
   prompt.
6. A `session/prompt` sent right after the cancel is answered at once and
   resumes the native wait. OMP queues it behind the cancelled prompt's
   cleanup. A later job update still carries the original launch `toolCallId`,
   and the agent's automatic response arrives in that prompt.
7. Job IDs restart at `bg_1` in every process. Tool call IDs come from the
   model provider. `session/load` replays history as `session/update`
   notifications.

## Job tracker

Add `omp_background.go` in `internal/agentctl/server/adapter/transport/acp/`.
It holds an `ompAgentID` constant and an adapter-owned tracker. The tracker
runs only for `omp-acp` when `features.agentBackgroundWork` is enabled.

The tracker does not use the `backgroundlaunch` recognizer registry,
`confirmBackgroundLaunch`, or payload background-work stamping. Those paths
feed detached-work accounting and handle subagents with Claude-specific
statuses. The tracker emits `streams.EventTypeBackgroundWorkUpdated` events.
The orchestrator records their `WorkloadRunObservation` through
`handleBackgroundWorkUpdatedEvent`, which persists and publishes the rows
without accounting or admission effects (AC-012.7).

The tracker reads frames after the adapter has normalized them, as a tap. It
ignores frames while `isLoadingSession` is set, so history replay cannot create
or change workloads (AC-012.6).

A pure reader extracts `details.async` from `rawOutput`. It accepts the
`{rawOutput: ...}` envelope. The value is valid only when all of these hold:

- `state` is `running`, `completed`, `failed`, or `cancelled`.
- `jobId` is a nonempty string.
- `type` is `bash`, `eval`, or `task`.

Anything else is ignored. The reader never parses human-readable text.

Bindings are keyed by `jobId` within the current scope (see Identity, scope,
and fencing). OMP assigns a new `jobId` to every launch. Each binding holds
the launching tool call ID, the type, the title, the launch prompt generation,
and the last emitted state.

- **Create:** a valid frame whose `jobId` has not been seen in this scope
  creates a binding only if its state is `running`. The tracker emits one
  `running` observation. Pre-return task progress therefore creates the
  workload (fact 1). A later launch that reuses a raw tool call ID has a new
  `jobId`, so it creates its own binding.
- **Terminal first:** an unseen `jobId` whose first frame is already terminal
  creates nothing. A real launch always reports `running` first, so such a
  frame means evidence was missed. The tracker fails closed.
- **Later frames:** frames for a known `jobId` must match its type and
  launching tool call ID. A mismatch is dropped as job evidence and logged.
  The frame still follows card routing.
- **Settle:** a terminal state emits one terminal observation:
  - `completed`, `failed`, or `interrupted` (for `cancelled`).
  - `FinishedAt` set to the observation time.
  - The exit code when `details.exitCode` is an integer; otherwise it stays
    unavailable and is never set to zero.
  - The frame's text content as snapshot output, capped at 64 KiB with a
    truncation flag (AC-012.7).

  The binding is then retired. A retired `jobId` never emits again.

Workload kinds: `bash` and `eval` map to shell, and `task` to subagent. A task
workload is the call's async part. Blocking children remain ordinary
transcript content (AC-012.2).

Titles come from structured launch input:

- `bash`: the command.
- `eval`: the cell title, or else the language and the first code line.
- `task`: the agent name when all items share one, plus the item count;
  otherwise "N subagents".
- Fallback: the tool title.

Capabilities are inspection-only actions with snapshot output: `Discovery:
"events_only"`, `Output: "snapshot"`, and no actions.

## Card routing

The launch card is the ordinary tool message. Card routing is independent of
workload settlement. The workload's snapshot output is the authoritative
display of a job's result.

- Before the card reaches a terminal status, every frame follows the ordinary
  tool path, as today. Pre-return task progress is tool activity (AC-012.3).
- After the card is terminal, `in_progress` frames that carry a bound or
  retired `jobId` are not forwarded as tool updates. They only refresh the
  tracker. Today these frames reopen the card, and after a cancel the card can
  keep spinning.
- After the card is terminal, frames with a terminal status keep their current
  ordinary handling, unchanged. This design neither relies on that handling
  nor promises any card content from it. The adapter can already have
  released the payload at the launch's terminal status, and transcript lookup
  by raw tool call ID is session-wide.

The design adds no card mutation path and no new card promise.

## Identity, scope, and fencing

A scope is the tuple (adapter incarnation, native ACP session ID).

- **Adapter incarnation:** a random ID generated when the ACP adapter starts
  its agent process. A restarted process gets a new incarnation, so a reused
  `bg_1` cannot match an earlier row.
- **Native ACP session ID:** a context reset or replacement creates a new
  native session with a new ID, and therefore a new scope.
- **Same-ID reload:** `session/load` of an ID that is already loaded in the
  same OMP process returns the existing managed session, and its jobs survive.
  The scope does not change, so bindings continue and later live frames settle
  the existing rows. History replayed during the load is ignored through
  `isLoadingSession`, so replay creates nothing.

Workload identity:

- `work_id` and `run_id` are `omp:` plus a stable hash of (incarnation, native
  session ID, type, `jobId`). They are unique in
  `task_session_background_work`, which is keyed by `(session_id, id)`
  (AC-012.6).
- `source_call_id` is the launching tool call ID. The creating observation
  carries the launch frame's prompt generation in
  `AgentEvent.PromptGeneration`. Lifecycle resolves `OriginTurnID` from it
  (`promptTurnIDForGeneration`). Later observations carry no generation and no
  origin, so the recorder keeps the stored origin.

Fencing:

- The tracker keeps every `jobId` seen in a scope, bound or retired, until the
  scope ends, with no eviction. A late `running` frame for a retired job
  therefore cannot create a phantom row, and a late terminal frame cannot
  settle twice. Memory is bounded by the scope's job count.
- Each frame is attributed to the native session ID it names, read when the
  adapter accepts the notification. Frames from an earlier native session go
  to that session's retired scope and change nothing.

## Liveness and settlement

OMP reports job evidence only while a prompt is open (facts 3 and 5).

- While a prompt is open in the current scope, bound jobs stay `running`.
- When the last prompt in the scope closes, the tracker starts
  `ompJobPromptGrace` (10 s, shortened in tests). The timer starts after that
  prompt's notification barrier.
  - A prompt that opens in the same scope cancels the timer.
  - A scope change or adapter close cancels it.
  - If the timer fires, every running binding emits `unknown` and stays
    bound, so a later terminal frame in a later prompt of the same scope
    settles the row (AC-012.5).
- On a context reset or replacement inside a live process, the tracker emits
  `unknown` for the old scope's running bindings, stamped with the old native
  session ID. Two lifecycle changes carry these projections to storage:
  - `isContextResetRetiredWorkProjection` is extended from monitor and
    subagent to shell, keeping its other conditions.
  - `drainContextResetEvents` and `finishContextReset` accept retired-work
    projections whatever their native session ID. Every other old-session
    event stays fenced.

  Tests prove that the row becomes `unknown` on the real different-ID reset
  path, and that Claude, Cursor, and OpenCode reset results do not change.
- Process end, idle reclaim, and backend restart use the shared process-end
  settlement. Rows become `ended` with an unknown outcome, never `unknown`.
  `Adapter.Close` emits nothing, because sends are rejected after close. A
  browser reconnect changes nothing.
- The generic prompt-end sweep in `adapter_prompt.go` and
  `settleUnverifiedOpenCodeBackgroundWork` do not touch OMP bindings.

## Delivery during a background wait

### Why Kandev does not release the wait itself

A Kandev-side release would send `session/cancel` and then a new
`session/prompt` (facts 5 and 6). Plan review round 3 checked this against the
`omp` 19.0.0 source and showed it cannot be made correct over ACP:

- OMP's cancel calls `AgentSession.abort` as a user interrupt. That pauses an
  active OMP goal (`goals/runtime.ts`, `onTaskAborted`), so the user's goal
  would stop while the Kandev turn looked uninterrupted.
- The cancelled prompt unsubscribes at once. The new prompt subscribes only
  after the predecessor's cleanup finishes. A job that ends in that gap folds
  into context with no wake and no live frame.
- The pinned ACP SDK cannot acknowledge a bounded write separately from the
  full RPC response. The steering reply could therefore not report the
  successor's delivery definitely.

The user chose an upstream primitive instead.

### Proposed OMP primitive

When `_session/steering` arrives, OMP can find no active run while the ACP
prompt turn is still open, unsettled, and not cancel-requested. That happens
when the prompt is held only for background-job delivery. In that case OMP
starts an agent run with the message inside the same prompt turn. The run uses
the same subscription and the same usage baseline. OMP then returns
`{ outcome: "injected", queue }`. The open prompt keeps waiting for the
remaining jobs and ends with `end_turn` as usual.

The decision runs in OMP's event loop, atomically with job delivery, so it
needs no interrupt and has no subscription gap. OMP advertises the behavior as
`_meta.steering.backgroundWait: true` beside `supported`. Outside a background
wait, the existing `promptRequired` meaning is unchanged.

The proposal, evidence, and acceptance tests are filed upstream; the plan
links the issue.

### Kandev behavior

- **With the primitive:** the steering work's `injected` path already
  delivers the message into the running Kandev turn. It records one user
  message, returns a dispatched result, and completes the turn once. Jobs
  keep their bindings, and the automatic reply arrives in the same turn
  (AC-013.1 to AC-013.3, AC-013.7). Kandev adds no adapter, lifecycle, or
  orchestrator code for this path. It does not branch on
  `steering.backgroundWait`. It records the advertisement only in diagnostics
  and in the capability span.
- **Without the primitive** (OMP 19.0.0 and earlier): OMP returns
  `promptRequired`. The steering work queues the message at the head. It is
  delivered after the jobs finish, or after the user cancels (AC-013.4).
- **Explicit cancel:** the ordinary cancel path applies, and no automatic
  prompt starts (AC-013.6).
- **Delivery guarantees:** at most once and uncertain-outcome handling follow
  the steering work's contract (AC-013.8).

Steering eligibility requires the steering work's `Generating` foreground
activity. OMP sends no yield frame, so activity stays `Generating` during the
wait. Work order 03 tests this through the real event path.

## Activity and UI

No UI component changes. The shared chip, tabs, desktop detail tabs, and
phone drawer render OMP rows. The coarse session stays `RUNNING` during the
native wait. A message delivered during the wait appears in the running turn
through the steering work's injected-message presentation.

## Gating and compatibility

- `features.agentBackgroundWork` gates the tracker.
- `features.acpSessionSteering` and the initialize result's top-level
  `_meta.steering.supported` gate every steering attempt (steering work). This
  package never enables that flag implicitly. E2E and smoke runs enable it
  explicitly.
- Delivery during a wait depends only on OMP's reply. An OMP without the
  primitive queues the message, which is today's behavior.
- Without `details.async`, no workload appears. Recognition never depends on
  a version string or display name.

## Validation

- Fixtures are recorded with the `acpdbg script` mode (work order 01).
- Adapter replay tests cover:
  - bash launch and completion
  - failed and cancelled jobs
  - auto-background eval
  - task pre-return progress, and a mixed batch with a blocking agent
  - a terminal-first frame
  - a type or launch-call mismatch
  - late `running` and terminal frames after retirement
  - session-load replay, and a same-ID reload followed by live settlement
  - the same `jobId` after a restart, and a reused raw tool call ID
  - grace expiry and a prompt inside the grace
- Lifecycle and task-store integration tests cover:
  - origin turn resolution
  - context-reset `unknown` through the real different-ID reset path
  - process-end `ended`
  - unchanged accounting and transcript rows
- Work order 03, once an OMP release ships the primitive, adds:
  - a recorded `steering-during-wait` fixture
  - an adapter and lifecycle contract test: `injected` during a wait yields
    one user message, jobs still `running`, a wake in the same turn, and one
    turn completion
  - a 19.0.0 fixture proving that `promptRequired` keeps today's queueing
- Browser tests use the mock-agent fixture, on desktop and the
  `mobile-chrome` project. The fixture answers `injected` during a wait and
  holds job completion behind a gate until the delivered reply is visible.
- One real-binary smoke run through Kandev is labelled separately from
  fixture results.
