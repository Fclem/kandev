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
design extends [shared background work](background-work.md) through its existing
recognizer seam, workload projection, prompt handoff, and responsive viewer. It
adds no table, websocket event, frontend state slice, or React provider branch.

[Explicit turn steering](../../platform/requirements/explicit-turn-steering.md)
owns same-turn delivery and its admission rules. OMP steering negotiation and
the `injected` outcome are separate work. This design consumes only that work's
typed `promptRequired` outcome. [Session activity](../../platform/requirements/background-work-liveness.md),
workflow placement, and goal completion keep their owners.

## Requirement mapping

Requirements: [OMP background work](../requirements/omp-background-work.md).

| Requirement | Design sections |
| --- | --- |
| REQ-AGENTS-BACKGROUND-WORK-012 | Verified provider behavior; Job recognition; Update routing; Prompt end and process end |
| REQ-AGENTS-BACKGROUND-WORK-013 | Verified provider behavior; Background-wait release; Gating and compatibility |

## Verified provider behavior

The evidence comes from `omp` 19.0.0 driven over stdio with a recording ACP
client on 2026-11-28. The
[protocol evidence](../../../plans/omp-background-work/protocol-evidence.md)
records each run. Source references point to the bundled
`packages/coding-agent/src/modes/acp/` modules of that release.

1. An async `bash`, `eval`, or `task` tool returns at once. Its ACP result is a
   `tool_call_update` with `status: completed` and
   `rawOutput.details.async = { state: "running", jobId, type }`, where `type`
   is `bash`, `eval`, or `task`. OMP then sends `in_progress` updates for the
   same `toolCallId`.
2. OMP keeps `session/prompt` open while jobs owned by the session run. It sends
   no frame when the agent yields. When a job ends, OMP sends updates with
   `details.async.state` set to `completed`, `failed`, or `cancelled`, wakes the
   agent inside the same prompt, and then returns `end_turn`.
3. During that wait, a second `session/prompt` blocks until the jobs end.
   `_session/steering` returns `{ outcome: "promptRequired" }` because no run is
   active.
4. `session/cancel` during the wait returns `stopReason: cancelled` and leaves
   the jobs running. A completion after that is silent over ACP. OMP carries
   its result into the next prompt and does not start a turn by itself.
5. `session/cancel` immediately followed by a new `session/prompt` answers the
   new message at once. The new prompt resumes the native wait. A later job
   update still carries the original launch `toolCallId`, and the agent's
   automatic response arrives inside the new prompt.
6. Job IDs (`bg_1`, ...) restart in every OMP process. A `task` launch that
   spawns several children reports one `jobId`, the first child's ID, with an
   aggregated state.

## Job recognition

Add `omp_background.go` beside `opencode_background.go` in
`internal/agentctl/server/adapter/transport/acp/`, with an `ompAgentID`
constant. Register an OMP `ResultRecognizer` through `backgroundlaunch` from an
`init()`. Its input phase reports false. Its result phase reads
`details.async` from the tool result and also accepts the `{rawOutput: ...}`
envelope that the OpenCode reader tolerates.

A launch is confirmed only when `state` is `running`, `jobId` is a nonempty
string, and `type` is a known value. Missing, non-string, conflicting, or
unknown values are not a launch. Never parse OMP's human-readable
"Backgrounded as job" text.

The current registry returns only a work ID, and `confirmBackgroundLaunch`
accepts only shell payloads. Extend the result-phase contract so a recognizer
also returns the workload kind. Map `bash` and `eval` to shell and `task` to
subagent. `confirmBackgroundLaunch` then stamps the reported kind for any
payload kind, without a provider branch. Claude and OpenCode recognizers keep
their current results.

Identity:

- `work_id` is the launch `toolCallId`. OMP tool call IDs are provider-unique,
  and every later update for the job carries the same ID.
- `run_id` is the `toolCallId` scoped to the current execution. The OMP `jobId`
  is provider correlation only. It is never a work key because each process
  restarts the sequence.
- The source call is the launch `toolCallId`. The origin turn is the launch
  prompt's turn.
- Capabilities come from `streams.InspectionOnlyWorkloadCapabilities()`. OMP
  exposes no ACP stop, input, or output stream for jobs.
- Stamp the identity with `SetUnverifiedBackgroundWorkIdentity`, as the
  OpenCode launch does. OMP keeps the prompt open while its jobs run, so the
  session is already `RUNNING`. An OMP job must never attest parked activity or
  change prompt admission after its prompt ends.

The workload title is the shell command for `bash`. For `eval`, it is the first
cell title, or the language and the first code line. For `task`, it is the agent
name and the number of spawned children. Long titles truncate only in compact
views, following the shared width rules.

## Update routing

A confirmed launch keeps its payload in `activeToolCalls` through the existing
`IsActiveBackgroundWork` retention. The launch event keeps the provider's
`completed` status, so the card shows a finished launch.

A later `tool_call_update` for a retained OMP binding is a job observation, not
foreground tool activity:

- `in_progress` with `details.async.state: running` refreshes liveness evidence.
  It emits no tool-status change. It does not arm the async-turn finalizer or
  extend the activity of the current or a successor turn.
- `details.async.state` of `completed`, `failed`, or `cancelled` emits one
  terminal `WorkloadRunObservation` with that state. It appends the reported
  result text to the launch card's retained output. The card's status stays
  `completed`, because the card represents the launch. The workload carries the
  job outcome.
- A duplicate terminal update is dropped once the run is terminal. A `running`
  observation never reopens a terminal run.
- `rawOutput.details.exitCode`, when it is an integer, becomes the run's exit
  code. Otherwise the exit code stays unavailable and is never set to zero.

The binding is removed after its terminal observation or at session reset,
close, or replacement. Later frames for a removed binding are ignored.

## Prompt end and process end

When the owning prompt returns, two cases apply:

- A release handoff (next section) is in progress. Running OMP workloads keep
  their `running` state. The existing `protectActiveBackgroundWorkForHandoff`
  already shields them from the predecessor's prompt-end sweeps.
- Otherwise, as after a user cancel, every running OMP workload of the session
  becomes `unknown`. Generalize `settleUnverifiedOpenCodeBackgroundWork` into a
  per-agent policy instead of copying it. The binding stays retained, so a later
  terminal update during another prompt still settles the run with its actual
  outcome (fact 5).

Process end, idle reclaim, and backend restart use the shared process-end
settlement. Because identity includes the execution, a restarted OMP process
that reuses `bg_1` cannot match an earlier row.

## Background-wait release

Preconditions, checked under the adapter lock at dispatch time:

1. The agent is `omp-acp`, `features.agentBackgroundWork` is enabled, and OMP
   steering was negotiated by the separate steering work.
2. A human message arrives while a prompt turn is in flight, and the steering
   attempt returned the typed `promptRequired` outcome.
3. The in-flight prompt owns at least one OMP workload in `running` state.

When all three hold, `sendPrompt` performs a cancel-release handoff:

```text
user send ─► _session/steering ─► promptRequired
          ─► beginSteerHandoff()            (protects running workloads,
                                             predecessor loses finalization)
          ─► session/cancel(predecessor)    (ends only the wait; jobs continue)
          ─► acquire transferred prompt turn
          ─► session/prompt(user message)   (OMP queues it behind the cancel)
predecessor RPC ─► stopReason=cancelled ─► claimPromptTurnCompletion() = false
                                           (no completion, usage sweep, or
                                            on_turn_complete for it)
```

The predecessor turn therefore ends without a completion event and is not shown
as a user cancellation. The successor owns the remaining wait. A later job
update settles the original workload (fact 5). The agent's automatic response
belongs to the successor turn, which satisfies AC-013.3 with no synthetic
prompt.

If the preconditions fail, the existing queue behavior applies (AC-013.4,
AC-013.5). A `session/cancel` RPC error clears the handoff and leaves the
message queued. A successor dispatch failure uses the existing prompt-failure
path and never replays the message automatically. Session reset, close, or
replacement during the release invalidates both turns through the existing
ownership fences.

Race: a job can finish between `promptRequired` and the cancel reaching OMP.
OMP then starts a wake run that the cancel aborts. The job result is already in
the agent's context, and the user's prompt follows immediately, so the agent
sees both. Partial wake text stays in the predecessor turn's transcript.
Accept this window instead of adding an extension channel. A future upstream
yield notification can narrow it.

An explicit user cancel takes the ordinary cancel path: no release and no
synthetic prompt. Running workloads become unknown, and results reach the agent
with the next user message (AC-013.6). This matches OMP's terminal UI, where
Esc on the background-wait row ends the wait without waking the agent.

## Activity and UI

No UI component changes. The shared composer chip, Active and History tabs,
desktop detail tabs, and phone drawer render OMP rows through existing
selectors. The coarse session stays `RUNNING` during the native wait, because
the ACP prompt is open and OMP gives no yield evidence. Kandev must not label
the session as waiting or idle from silence. The chip counts running OMP jobs.
Unsupported controls stay hidden, and output shows as unavailable in the
workload detail while the launch card keeps the result text.

Composer send behavior during an OMP turn comes from the steering work. This
design changes only what `promptRequired` does when a running OMP workload
exists.

## Gating and compatibility

- `features.agentBackgroundWork` gates recognition and release. When it is
  disabled, OMP tool cards keep their current behavior and input queues.
- Release also requires the steering negotiation (`_meta.steering.supported`
  on the initialize result). It is never selected from the agent name alone.
- An OMP version without `details.async` produces no confirmed launch, and
  nothing changes. Older versions that start hidden turns after a prompt end
  (before 18.18.2) keep the existing async-turn finalizer path.
- Recognition uses only the result shape. A version string is not capability
  evidence.

## Validation

- Adapter replay tests drive recorded `omp` 19.0.0 frames from the protocol
  evidence for these cases: launch, in-prompt completion, failed and cancelled
  outcomes, cancel during the wait, cancel followed by a new prompt, a late
  terminal update in a later prompt, a reused `bg_1` after restart, and a `task`
  batch.
- Release tests use a fake steering result and assert ordering, completion
  suppression, workload protection, queue fallback, and cancel-error recovery.
- A mock-agent fixture reproduces the wait so browser tests can show the chip,
  settlement, and immediate delivery on desktop and phone.
- One real-binary smoke run, labelled separately from fixture results, repeats
  facts 2 and 5 with the packaged `omp`.
