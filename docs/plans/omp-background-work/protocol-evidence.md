# OMP background-work protocol evidence

Runtime: `omp` 19.0.0 (`omp acp`, bun-compiled binary), recorded on 2026-11-28.
Client: a minimal stdio JSON-RPC recorder that sends `initialize` (protocol 1,
no fs or terminal capabilities), `session/new`, and scripted prompts, and that
auto-approves permission requests. It also loaded a throwaway OMP extension
with `omp acp -e <file>`. The extension logged `ctx.isIdle()` and
`ctx.getAsyncJobSnapshot()` every second. These runs are live-provider evidence,
not Kandev results. Work order 01 records replay fixtures from fresh runs with
the `acp-debug` tooling.

Every run prompted the model to launch `sleep N; echo BGDONE` with
`bash async: true` and then end its reply.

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
- The next prompt ("Reply with one word: OK") returned `end_turn` normally.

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
