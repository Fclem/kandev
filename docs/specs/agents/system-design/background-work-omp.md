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
that work is delivered. This design adds one branch inside the ACP adapter's
`SteerSession`. Orchestrator admission, queueing, Send Now, turn capacity, and
workflow placement do not change.

## Requirement mapping

Requirements: [OMP background work](../requirements/omp-background-work.md).

| Requirement | Design sections |
| --- | --- |
| REQ-AGENTS-BACKGROUND-WORK-012 | Verified provider behavior; Job tracker; Card routing; Identity, scope, and fencing; Liveness and settlement |
| REQ-AGENTS-BACKGROUND-WORK-013 | Verified provider behavior; In-turn release; Gating and compatibility |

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

Bindings are keyed by tool call ID within the current scope (next section).
Each binding holds the `jobId`, the type, the title, the launch prompt
generation, the last emitted state, and whether the card is terminal.

- **Create:** the first valid frame for a tool call ID never seen in this
  scope creates a binding if its state is `running`. The tracker emits one
  `running` observation. Pre-return task progress therefore creates the
  workload (fact 1).
- **Terminal first:** a first-seen frame whose state is already terminal
  creates nothing. A real launch always reports `running` first, so such a
  frame means evidence was missed. The tracker fails closed.
- **Later frames:** these must match the binding's `jobId` and type. A
  mismatch is dropped as job evidence and logged. The frame still follows
  card routing.
- **Settle:** a terminal state emits one terminal observation:
  - `completed`, `failed`, or `interrupted` (for `cancelled`).
  - `FinishedAt` set to the observation time.
  - The exit code when `details.exitCode` is an integer; otherwise it stays
    unavailable and is never set to zero.
  - The frame's text content as snapshot output, capped at 64 KiB with a
    truncation flag (AC-012.7).

  The binding is then retired. A retired binding never emits again.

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
workload settlement.

- Before the card reaches a terminal status, every frame follows the ordinary
  tool path, as today. Pre-return task progress is tool activity (AC-012.3).
- After the card is terminal, `in_progress` frames for a bound or retired job
  are not forwarded as tool updates. They only refresh the tracker. Today these
  frames reopen the card, and after a cancel the card can keep spinning.
- After the card is terminal, frames with a terminal status keep their current
  ordinary path unchanged. A bash job's completion text and a mixed batch's
  final invocation result reach the card as they do today. No frame is
  dropped that today would update the card's terminal content (fact 1).

The design adds no new card mutation path. A terminal frame forwarded after
the card is terminal has the same side effects as today. Such frames arrive
only while a prompt is open (fact 3), so the session is already `RUNNING`.

## Identity, scope, and fencing

A scope is the tuple (adapter incarnation, native session epoch).

- **Adapter incarnation:** a random ID generated when the ACP adapter starts
  its agent process. A restarted process gets a new incarnation.
- **Native session epoch:** a counter that increments on every
  `session/new`, `session/load`, context reset, and session replacement,
  including a reload of the same native session ID.

Workload identity:

- `work_id` and `run_id` are `omp:` plus a stable hash of (incarnation, epoch,
  tool call ID). They are unique in `task_session_background_work`, which is
  keyed by `(session_id, id)` (AC-012.6).
- `source_call_id` is the raw tool call ID. The creating observation carries
  the launch frame's prompt generation in `AgentEvent.PromptGeneration`.
  Lifecycle resolves `OriginTurnID` from it (`promptTurnIDForGeneration`).
  Later observations carry no generation and no origin, so the recorder keeps
  the stored origin. The row-to-card link is (origin turn, source call ID).
  Raw tool call IDs that repeat inside one turn are an existing transcript
  limitation and are out of scope.

Fencing:

- The tracker keeps the set of tool call IDs seen in the current scope and
  their bindings until the scope ends. Retired entries are never evicted
  within a scope. A late `running` frame for a retired ID therefore cannot
  create a phantom row, and a late terminal frame cannot settle twice.
  Memory is bounded by the scope's tool calls.
- A scope change clears the sets. Frames from an earlier scope are fenced by
  epoch. The tracker captures the epoch when the adapter accepts a
  notification, under the same lock that `adapter_updates.go` uses for session
  binding.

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
- On a native session change inside a live process, the tracker emits
  `unknown` for the old scope's running bindings before the epoch advances.
  Lifecycle's context-reset buffer retains these projections:
  `isContextResetRetiredWorkProjection` is extended from monitor and subagent
  to shell, keeping its other conditions. Tests prove that Claude, Cursor, and
  OpenCode reset behavior does not change.
- Process end, idle reclaim, and backend restart use the shared process-end
  settlement. Rows become `ended` with an unknown outcome, never `unknown`.
  `Adapter.Close` emits nothing, because sends are rejected after close. A
  browser reconnect changes nothing.
- The generic prompt-end sweep in `adapter_prompt.go` and
  `settleUnverifiedOpenCodeBackgroundWork` do not touch OMP bindings.

## In-turn release

The steering work's `Adapter.SteerSession` checks that a Kandev
`session/prompt` holds `promptGate` and then calls `_session/steering`. This
design adds one branch for the case where the reply is `promptRequired`:

1. Under `a.mu` and `promptTurnMu`, the branch confirms that all of these hold
   for the in-flight prompt turn `T` that `SteerSession` captured before the
   extension call:
   - `T` is still `a.promptTurn`.
   - `T` is not finishing or cancel-requested, and it owns the gate.
   - The native session ID and scope epoch are unchanged.
   - The tracker holds at least one `running` binding in that scope.

   If any check fails, it returns the steering work's `prompt_required`
   outcome unchanged. The steering design then puts the message at the queue
   head (AC-013.4, AC-013.7).
2. In the same critical section, it marks `T` as releasing and records the
   current physical RPC as superseded.
3. It sends `session/cancel`. This ends only OMP's wait (fact 5).
4. It writes a new `session/prompt` with the message's content blocks. It
   uses `buildPromptContentBlocks`, so attachments match the steering
   request. The new RPC belongs to `T`: same prompt generation, same
   completion waiter, same journal owner. Its response finalizes `T` through
   the ordinary prompt-end path.
5. It returns `SteerResult{Outcome: SteerOutcomeInjected, Via:
   "background_release"}`. `Via` is an additive diagnostic field. Lifecycle
   handles the result exactly like `injected`. It records steer activity in
   the running turn and returns `PromptStopReasonDispatched`. The turn keeps
   its waiter and completes once (AC-013.1, AC-013.2).

When the superseded predecessor RPC returns `cancelled`, it does not claim
completion, sweep tool state, emit completion, or release the gate. Its usage
delta is added to `T`'s usage, because OMP reports usage per prompt. Every
notification belongs to `T` by generation, so attribution needs no transfer.
The job's later frames and the agent's automatic response arrive in `T`
(fact 6, AC-013.3).

Failure handling:

- **Before the write:** if the session changes, a user cancel arrives, or the
  write fails definitely before any byte is sent, the branch does not send the
  successor. `T` finalizes from the predecessor's `cancelled` response as a
  cancelled turn. The branch returns `prompt_required`, so the message goes to
  the queue head (AC-013.8).
- **Uncertain write:** an error after the write starts returns an uncertain
  error. The message is not resent. `T` finalizes from whichever RPC returns
  last.
- **User cancel after the successor is written:** the existing `Cancel` path
  sends `session/cancel`, which cancels the successor RPC, and `T` finalizes
  as cancelled (AC-013.6).
- **Session replacement:** the existing ownership invalidation applies. The
  branch never targets a turn other than `T`.

Race: a job can end between the `promptRequired` reply and the cancel. OMP
then starts a wake run inside `T`, and the cancel aborts it. The job result is
already in the agent's context, and the successor message follows within `T`.
Partial wake text stays in `T`. No other turn is touched.

The steering design states that `SteerSession` never changes completion
state. This branch is the single exception, and it is owned here. The branch
replies after the successor's write, well within the steering work's 4 s
`sessionSteeringTimeout`.

## Activity and UI

No UI component changes. The shared chip, tabs, desktop detail tabs, and
phone drawer render OMP rows. The coarse session stays `RUNNING` during the
native wait. A released message appears in the running turn through the
steering work's injected-message presentation.

## Gating and compatibility

- `features.agentBackgroundWork` gates the tracker and the release branch.
- `features.acpSessionSteering` and the initialize result's top-level
  `_meta.steering.supported` gate every steering attempt (steering work). This
  package never enables that flag implicitly. E2E and smoke runs enable it
  explicitly.
- Steering eligibility requires the steering work's `Generating` foreground
  activity. OMP sends no yield frame, so activity stays `Generating` during the
  wait. Work order 03 tests this through the real event path.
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
  - a mismatched `jobId`
  - late `running` and terminal frames after retirement
  - session-load replay
  - same raw tool call ID across a restart and across a same-ID reload
  - grace expiry and a prompt inside the grace
- Lifecycle and task-store integration tests cover origin turn resolution,
  context-reset `unknown` for shell and subagent, process-end `ended`,
  unchanged accounting, and card content after reload.
- Adapter release tests use a fake ACP peer. They cover:
  - ordering of extension reply, cancel, and successor write
  - one completion for `T` with summed usage
  - a predecessor `cancelled` arriving before and after the successor write
  - a user cancel and a session change before the write
  - write failure and uncertain write
  - a wake just before the cancel
- A lifecycle test proves that a released steer records exactly one user
  message in the running turn and that the turn completes once.
- Browser tests use the mock-agent fixture with a gate that holds job
  completion until the released reply is visible, on desktop and the
  `mobile-chrome` project.
- One real-binary smoke run through Kandev is labelled separately from
  fixture results.
