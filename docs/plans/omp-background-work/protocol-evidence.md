# OMP background-work protocol evidence

Runtime: `omp` 19.0.0 (`omp acp`, bun-compiled binary), recorded on 2026-11-28.
Client: a throwaway stdio JSON-RPC recorder, now deleted, that sent
`initialize` (protocol 1, no fs or terminal capabilities), `session/new`, and
scripted prompts, and that auto-approved permission requests. It also loaded a
throwaway OMP extension with `omp acp -e <file>`. The extension logged
`ctx.isIdle()` and `ctx.getAsyncJobSnapshot()` every second. These runs are
live-provider investigation evidence, not Kandev results and not replay
fixtures. Work order 01 re-records every shape with the reproducible procedure
below.

Every run prompted the model to launch `sleep N; echo BGDONE` with
`bash async: true` and then end its reply.

## Reproducible capture procedure

Work order 01 adds a scripted mode to `acpdbg`
(`apps/backend/bin/acpdbg script --steps <file.json> [shared flags] omp-acp`).
A steps file is an ordered list of these actions:

- `prompt`: start a `session/prompt`, optionally without waiting for its result.
- `ext`: call an extension method such as `_session/steering`.
- `cancel`: send `session/cancel`.
- `await_frame`: wait for the first frame that matches a JSON path and value,
  such as `update.rawOutput.details.async.state == "completed"`, with a timeout.
- `await_result`: wait for a named prompt's result.
- `sleep`: a bounded delay, used only where no frame can serve as a barrier.

Permission requests are answered `allow_always`. Every capture runs with an
isolated OMP agent directory under `~/.cache/tmp`
(`PI_CODING_AGENT_DIR=<dir>`), with provider credentials passed through the
environment, and records the exact settings in the fixture header. Job
commands print unique markers such as `BGDONE-<fixture>`. A later prompt asks
for the marker, which proves that the result reached the agent's context.

| Fixture | Settings | Steps (barriers) |
| --- | --- | --- |
| bash-complete | defaults | prompt (launch, short sleep) → await_frame async completed → await_result |
| bash-failed | defaults | launch `sleep 2; exit 3` → await_frame async failed → await_result |
| job-cancelled | defaults | launch, then ask the agent to cancel the job with its job tool → await_frame async cancelled |
| eval-auto-background | `eval.autoBackground.enabled: true` | launch a long eval cell → await_frame `type == "eval"` running → completion |
| task-batch | defaults | async task with two children → await pre-return running → await result → await completion |
| task-mixed | defaults | task batch with one inline and one async child, if the tool schema allows it; otherwise record why the shape cannot be produced |
| cancel-wait | defaults | launch → await agent text → cancel → await_result cancelled → wait past the job → prompt "Which marker did the job print?" → await_result |
| cancel-then-prompt | defaults | launch → await agent text → ext `_session/steering` (expect promptRequired) → cancel → prompt "Reply STEERED" (no wait) → await STEERED text → await_frame async completed → await both results |

A real-binary smoke run through Kandev (work order 03) uses the same OMP
settings and markers. It is reported separately from fixture replay results.

## Run A: native wait (N = 8 and N = 75)

| t (s) | Frame |
| --- | --- |
| 0 | `-> session/prompt` |
| 7.0 | `tool_call` `pending`, kind `execute` |
| 7.0 | `tool_call_update` `completed`, `rawOutput.details.async = {state: running, jobId: bg_1, type: bash}` |
| 7.2 | `tool_call_update` `in_progress`, same async state |
| 8.1 | `agent_message_chunk` "Started." (extension: `agent_end`, then `isIdle()` true with `bg_1` running) |
| 15.2 | two `tool_call_update` `in_progress`, then `completed` with `async.state: completed` |
| 16.4 | `agent_message_chunk` "Done." from the in-prompt wake |
| 16.4 | `usage_update`, `session_info_update`, prompt result `end_turn` |

With N = 75, the prompt returned after 82.4 s with two `agent_end` events,
which confirms that the prompt stays open for the whole job.

## Run B: cancel during the wait, next prompt 30 s later

- `session/cancel` at 25 s returned prompt result `stopReason: cancelled` within
  3 ms.
- The snapshot showed `bg_1` still running, then completed when its 40 s sleep
  ended, with `isIdle()` true throughout. No ACP frame was sent and no turn started.
- The next prompt ("Reply with one word: OK") returned `end_turn` normally. It
  did not ask about the job, so this run does not prove that the result reached
  the agent's context. That claim rests on OMP's 18.20.1 changelog entry until
  the `cancel-wait` fixture proves it with a marker.

## Run C: `_session/steering` during the wait

- At 22 s, `_session/steering` with a text prompt returned
  `{outcome: "promptRequired", queue: "steering"}`.
- The original prompt continued its wait and ended normally after the job.

## Run D: concurrent `session/prompt` during the wait

- A second `session/prompt` sent at 22 s returned at 53.1 s, after the first
  prompt ended at 47.9 s. It blocks behind the background wait.

## Run E: cancel followed immediately by a new prompt

| t (s) | Frame |
| --- | --- |
| 20.0 | `-> session/cancel`; prompt 1 returns `cancelled` |
| 20.3 | `-> session/prompt` "Reply with exactly the word STEERED." |
| 26.3 | `agent_message_chunk` "STEERED" |
| 51.3 | `tool_call_update` for the **original launch `toolCallId`**: `in_progress` twice, then `completed` with `async.state: completed` |
| 52.4 | `agent_message_chunk` "Background job bg_1 finished: it printed `BGDONE` ..." |
| 52.5 | prompt 2 returns `end_turn` |

## Supporting facts

- The `initialize` result carries top-level `_meta.steering.supported: true`.
- Job IDs restart at `bg_1` in each new `omp acp` process.
- The `task` tool reports one `details.async.jobId`, the first spawned agent ID,
  with a state aggregated over all its children.
- OMP's ACP agent keeps the prompt open through
  `drainAsyncJobDeliveriesForAcp` and `waitForIdle` after `agent_end`.
  `deferAgentInitiatedTurns` defers background turns while no prompt is open.
  The 18.20.1 changelog entry reads "Background job results that arrive after
  an ACP prompt ends are now carried into the next prompt instead of starting
  an invisible turn."
