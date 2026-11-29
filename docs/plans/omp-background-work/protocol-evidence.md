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
- `ext`: call an extension method such as `_session/steering`, and assert the
  reply's `outcome`.
- `cancel`: send `session/cancel`.
- `await_frame`: wait for the first frame that matches a JSON path and value,
  such as `update.rawOutput.details.async.state == "completed"`, with a timeout.
- `await_result`: wait for a named prompt's result.
- `sleep`: a bounded delay, used only where no frame can serve as a barrier.

Isolation and safety for every capture:

- Captures run inside a disposable container (Docker on the cache drive) that
  contains only the `omp` binary, `acpdbg`, and an empty scratch working
  directory. There is no checkout mount, no host home directory, no host
  secrets, and no other writable host mount.
- The only credential is a dedicated, spend-limited provider key passed into
  the container. It is revoked or rotated after the capture session.
- The parent session uses OMP's ask-every-time approval policy, set in the
  isolated agent directory and verified from the effective settings before
  the first prompt. Headless task children are different: OMP 19.0.0 overlays
  `yolo` onto them (`omp://approval-mode.md`, subagents section), and a child
  `prompt` policy rejects headless calls instead of routing them to the
  client. So task fixtures use custom agents whose tool list is restricted to
  the minimum needed, with no `bash`, `write`, or network tools unless the
  fixture requires them. A dry run verifies that a child cannot use a tool
  outside that list. The container limits what any child can do; it is
  containment, not a child approval policy.
- ACP permission requests cover only `bash`, `edit`, `delete`, and `move` in
  OMP 19.0.0 (`session/acp-permission-gate.ts`). They are matched on exact
  structured tool input, such as the full command string, and a match is
  approved one-shot by option ID. Anything else is rejected, and the capture
  fails.
- `eval`, `task`, and `write` to `proc://` are exec-tier and go through
  generic form elicitation. That carries a message and a schema, not the tool
  input, so the client cannot match those requests. For these tools only, the
  parent's isolated settings auto-approve them. A capture-only OMP extension
  (`omp acp -e`) registers a `tool_call` hook that blocks every `eval`, `task`,
  or `write` call whose input does not exactly equal the fixture's expected
  input, including the exact `proc://<jobId>/kill` write. The hook fails
  closed (`omp://hooks.md`). Dry runs prove that the intended call runs and
  that a mismatched call is blocked, including a `write` to a different path.
  Blanket approval is never used, and these approvals are not ACP one-shot
  permissions.
- The JSONL header records the `omp` version, the settings, and the steps.
- Recorded lines are reviewed for secrets and host paths before they are
  committed.

Markers:

- Each job prints a runtime-only marker, `head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n'`.
  The model can read files in its workspace (`always-ask` auto-approves
  read-tier tools, `omp://approval-mode.md`), so a marker file there would
  not be out of band. The harness obtains the expected value without one:
  - Where a later reply is checked (`bash-complete`), the script extracts
    the marker from the terminal frame's text on the harness side with a
    bounded regex capture, so the reply is compared against provider output,
    not against itself.
  - Where a terminal frame's own output is checked (`eval-auto-background`,
    `eval-failed`, `steering-during-wait`), or no frame carries it
    (`cancel-wait`, whose job ends with no prompt open), the expected value
    must be independent: the job also writes the value to a capture-local
    directory outside the
    agent's workspace. Tagged OMP runs `tool_call` hooks before scheduling
    and ACP approval (`omp://hooks.md`), so an ACP allow-once cannot
    override the guard. The capture-only guard extension therefore blocks
    every tool call whose input references that directory, with one exact
    exception: the fixture's own launch call, matched on its exact launch
    input. The dry run proves both that this job writes the marker and that
    a later model read of the directory is denied.
- A later prompt asks for the job's output without passing the value. Only
  a reply that exactly contains it shows that the result reached the agent.
  The context-hook records below are the independent proof of delivery.
- The file's appearance does not prove that OMP folded the job's result into
  context. OMP's delivery state counts both queued and in-flight deliveries
  (`async/job-manager.ts`), and the delivery sink still formats the result and
  hands it to the yield queue (`session/agent-session.ts`). Opening the next
  ACP prompt too early can turn that idle fold into a wake. Captures that test
  carryover into a later prompt (`cancel-wait`) therefore:
  - Gate the job's completion on a capture-local file that the script creates
    only after `cancel` has returned.
  - Load the capture-only extension, which records the exact job's
    `async-result` message being appended to session context while no prompt
    is open.
  - Send the next prompt only after that record exists.
  - Assert, from the extension, that the first model request of that prompt
    already contains the result, so it did not arrive through a later wake.

Yield barrier, OMP 19.0.0: before any `cancel` that is meant to end only a
background wait, the capture-only extension records the pause-tagged
`agent_end` that OMP 19.0.0 already emits to extensions at the async-work
wait (`session/agent-session.ts`), which is distinct from the ordinary final
`agent_end`. The script waits for that record (`await_file`). Separately, it
calls `_session/steering` and asserts the legacy `promptRequired` decline;
that reply alone is not a positive pause signal. If the reply is
`injected`, the agent was still generating, and the capture is discarded
and retried.

Yield barrier, supporting releases: `_session/steering` returns `injected` both
during a live run and during an async-work pause, so it cannot serve as a
barrier. Model idleness is not proof of the pause either. The
`steering-during-wait` capture:

- Loads a fixture-only OMP extension with `omp acp -e`. The extension listens
  for the run's async-wait pause signal (the hook that sets
  `awaitingAsyncWork` in the supporting release; work order 03 names it) and
  writes a pause record, with the job ID, to a capture-local file.
- Gates the job on a capture-local file:
  `while [ ! -f gate ]; do sleep 0.1; done; <marker>`. The job cannot complete
  before admission unless the script releases the gate.
- Waits for the pause record (`await_file`), sends the steer, and releases the
  gate only after the `injected` reply. This ordered run is the real-binary
  proof of admission into the paused run.
- Asks the agent, in the steer text, to repeat the job's output once it is
  known. A wake reply containing the runtime marker, before the prompt's
  `end_turn`, is end-to-end evidence that the wake ran inside the same prompt.
- Records, from the same extension, the admission path (paused-run
  admission or ordinary streaming steering) and each async-result delivery
  into the session's model context for the job ID (`session/agent-session.ts`).
  The model's echo alone cannot prove exactly-once delivery. A delivery-sink
  handoff that is discarded rather than injected does not count.

Race orderings: completion just before admission and just after it cannot be
established by releasing a gate concurrently, because a completion can wake
an ordinary streaming run first. The authority for both orderings is
therefore an upstream-controlled barrier: OMP's own deterministic test for
the primitive, requested as acceptance test 3 on #20967, or barrier hooks in
the supporting release. Each ordering must show paused-run admission and
exactly one model-context delivery of the job result on the same prompt. If
the released binary exposes no such barrier, the real-binary concurrent-gate
run stays a smoke test only, and work order 03 cites the upstream test.

The mock browser fixture is separate from this proof.

| Fixture | Settings | Steps (barriers) |
| --- | --- | --- |
| bash-complete | defaults | launch `sleep 3; <marker>` → await_frame `type == "bash"` running, capturing `call` from its tool call ID → await_frame async completed with that `${call}`, capturing `marker` from its text with regex `([0-9a-f]{24})` → await_result → prompt "Which value did the job print?" → assert_reply_contains `${marker}` |
| bash-failed | defaults | launch `sleep 2; exit 3` → await_frame async failed → await_result |
| job-cancelled | defaults; capture-only guard extension allowing the exact kill `write` | single prompt: launch a gated keeper job, capturing `keeper` from its job ID, and the target `sleep 60`, capturing `target` from its job ID → write empty content to `proc://${target}/kill` (OMP's job cancellation surface) → await_frame async cancelled for `${target}`; the keeper keeps the prompt subscribed until then, because OMP marks the target cancelled before the shell abort unwinds and could otherwise end the run first → write_file the keeper's gate → await the keeper's completion and wake → await_result. The extension record shows no model-context delivery for `${target}`, and exactly one for `${keeper}` |
| eval-auto-background | `eval.autoBackground.enabled: true`, the auto-background threshold (`eval/settings.ts`, default 60 s) set to 2 s, and an explicit `acpdbg script` timeout of 120 s (its default is 30 s); both recorded in fixture metadata; capture-only guard extension | launch an eval cell that runs well past 2 s and prints a runtime-only marker, also writing it to the capture-local directory → await_frame `type == "eval"` with state running, capturing `call` from its tool call ID and `job` from its job ID → await_frame completed with tool call ID `${call}` and job ID `${job}`, saved as `done` → read_file marker, capturing `marker` → assert_frame_contains `done` `params.update.rawOutput.content[0].text` `${marker}` |
| eval-failed | same settings, timeout, and extension as `eval-auto-background` | launch an eval cell that runs past 2 s, writes a runtime-only marker to the capture-local directory, and then raises an error containing it → await_frame `type == "eval"` with state running, capturing `call` and `job` → await_frame failed with `${call}` and `${job}`, saved as `done` → read_file marker, capturing `marker` → assert_frame_contains `done` `params.update.rawOutput.content[0].text` the failure text and `${marker}` |
| task-batch | defaults; capture-only extension whose `tool_result` hook, for the exact task call, writes a return record with its tool call ID, waits on a return gate held well under OMP's 30 s handler timeout, and then returns the original `content` explicitly with the original `details` plus `kandevCaptureReturn: true`. In OMP 19.0.0 a details-only override is dropped unless `content` is also returned (`extensions/wrapper.ts`) | async task with two children → await_file return record for the task call, capturing `call` (the wrapper is now positively held) → await_frame running for `${call}` among frames recorded since launch, buffered ones included, while the gate is held → write_file return gate → await_frame for `${call}` with `params.update.rawOutput.details.kandevCaptureReturn == true`, the invocation result; a progress frame received after the release does not match → await completion. A hook timeout record invalidates the capture. A dry run proves the marker appears on the final result and on no progress frame. The committed fixture strips the capture-only field and records that it did |
| task-mixed | custom agents in the isolated agent directory: an async child, and a `blocking: true` inline child whose exact gated `bash` command first writes an entry record to the capture-local directory and then waits for its child gate, which only the harness writes; same capture-only return gate and result marker | batch with the inline and async child → await_file the inline child's entry record (it is now inside its gate) → await_frame the async child's terminal frame while the inline child's gate is held → write_file the inline child gate → await_file return record for the task call → write_file return gate → await_frame the result with `params.update.rawOutput.details.kandevCaptureReturn == true`. An inline return with no entry record, or before the harness wrote the child gate, fails the capture. The fixture records that the detached terminal preceded the inline child's return and the invocation result |
| cancel-wait | defaults; capture-only extension | launch `while [ ! -f gate ]; do sleep 0.1; done; <marker to stdout and to the capture-local directory outside the workspace>` → await agent text → yield barrier → cancel → await_result cancelled → write_file gate → await_file context record (`async-result` for this job appended, no prompt open) → read_file marker, capturing `marker` → prompt "What did the background job print?" → assert_reply_contains `${marker}`, and the extension shows the first model request already held the result |
| cancel-then-prompt | defaults; explicit `acpdbg script` timeout of 120 s, recorded in fixture metadata | launch `while [ ! -f gate ]; do sleep 0.1; done; <marker>` → await_frame `type == "bash"` running, capturing `callA` from prompt A's launch tool call ID → await agent text → yield barrier → cancel → prompt "Reply STEERED" (no wait) → await STEERED text → write_file gate → await_frame async completed with tool call ID `${callA}`, before prompt B's result → await both results |
| steering-during-wait | first OMP release with can1357/oh-my-pi#20967; fixture-only pause extension (work order 03); capture-only guard extension | launch the gated job, which also writes its marker to the capture-local directory → await_file pause record → ext `_session/steering` "Reply STEERED; when the job finishes, repeat its output" expecting `injected` → await STEERED text on the same prompt → create the gate (step `gate`) → await_frame async completed → read_file marker, capturing `marker` → await_text_contains on the same prompt from step `gate`, `${marker}` → await_result `end_turn`, with no cancel sent. The extension record shows paused-run admission and one model-context delivery. Concurrent-gate variant: smoke only. |

A real-binary smoke run through Kandev (work order 04) uses the same OMP
settings and markers. It is reported separately from fixture replay results.

Fixture results (2026-11-29): the `acpdbg script` mode, the steps files, and
the capture recipe exist under
`apps/backend/internal/agentctl/server/adapter/transport/acp/testdata/omp/`.
No fixture is recorded yet: the isolated container needs a dedicated,
spend-limited key, which was not available. Work order 01's Results list
each unrecorded fixture. Until they exist, tests build synthetic frames from
the shapes on this page and label them synthetic.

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
