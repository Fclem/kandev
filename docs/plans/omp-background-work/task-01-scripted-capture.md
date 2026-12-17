---
id: "01-scripted-capture"
title: "Scripted ACP capture and OMP replay fixtures"
status: blocked
wave: 1
depends_on: []
plan: "plan.md"
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-012
  - REQ-AGENTS-BACKGROUND-WORK-013
acceptance_criteria:
  - AC-AGENTS-BACKGROUND-WORK-012.1
  - AC-AGENTS-BACKGROUND-WORK-012.2
  - AC-AGENTS-BACKGROUND-WORK-012.4
  - AC-AGENTS-BACKGROUND-WORK-013.3
system_design:
  - ../../specs/agents/system-design/background-work-omp.md
  - ../../specs/agents/system-design/background-work-omp-wait-delivery.md
---

# Task 01: Scripted ACP capture and OMP replay fixtures

## Summary

Add the `acpdbg script` sub-command and record the OMP fixtures listed in the
protocol evidence, so later work orders replay reproducible frames.

## In scope

- `acpdbg script --steps <file.json> [shared flags] <agent>` with the
  actions:
  - `prompt`, optionally non-blocking and named
  - `ext`, with an expected outcome
  - `cancel`
  - `await_frame`, using JSON path equality plus a timeout. It matches
    against every frame recorded since a named start step, buffered ones
    included, so a frame that arrived before the step began still matches.
    A match may
    name captures, `capture: {name: {path: json_path, regex: pattern}}`,
    that store values from the matched frame, such as a job's marker or a
    prompt's launch call ID. The optional `regex` has exactly one group and
    a bounded pattern, such as `[0-9a-f]{24}` for a marker, so a value is
    extracted from a text block that also carries OMP's notices and
    wall-time footer (`tools/bash.ts`). Later steps reference captures as
    `${name}` in match values and assertions. A capture is held only by the
    harness and is never put into a model prompt.
  - `await_result`
  - `await_file`, `write_file`, and `read_file`, which wait on, create, and
    read files in the capture scratch directory, for gates, extension
    records, and out-of-band markers. `read_file` can also store its
    content as a named capture, which is the independent expected value
    for any assertion about a terminal frame's own output.
  - `assert_reply_contains`, which checks a prompt's reply against a named
    capture
  - `await_frame` can also save the whole matched frame under a name.
    `assert_frame_contains` then checks that a saved frame's string value
    at an exact JSON path contains a named capture. A path that resolves to
    an object or array fails; the frame is never searched as serialized
    text.
  - `await_text_contains`, which accumulates one prompt's assistant text
    deltas from a named step onward, such as after a gate is created, and
    waits until the accumulated text contains a named capture. A marker
    split across chunks still matches.
  - `sleep`

  Every frame is written to the existing JSONL recorder.
- Cross-channel ordering: a file record written by an OMP hook and an ACP
  frame travel on independent channels, so their receipt order proves
  nothing. A steps file asserts ordering only causally: a frame awaited
  while a gate is positively held happened before the gated step, and a
  step awaited after the gate is released happened after it. A gate is
  held well under OMP's 30 s extension handler timeout, and a recorded
  hook timeout invalidates the capture.
- Permission servicing: each steps file declares the exact structured tool
  inputs it allows for ACP permission requests, which in OMP 19.0.0 cover only
  `bash`, `edit`, `delete`, and `move`. A request that matches is answered
  with the offered one-shot approval, selected by option ID; `allow_always` is
  never sent. Any other request is rejected, and the capture fails.
  Permission requests are serviced while any step waits. This replaces the
  current method-not-found reply that `acpdbg/runner.go` sends to out-of-band
  requests, for the script mode only.
- A capture container recipe, following the
  [isolation rules](protocol-evidence.md#reproducible-capture-procedure):
  - only `omp`, `acpdbg`, and an empty scratch directory
  - no checkout or host mounts
  - a dedicated spend-limited key
  - OMP's approval policy forced to ask for the parent session, and verified
    before the first prompt
  - task fixtures using custom agents with a restricted tool list, plus a dry
    run proving that a child cannot use a tool outside that list
  - a capture-only OMP extension whose `tool_call` hook blocks any `eval`,
    `task`, or `write` call that does not exactly match the fixture's input,
    including the `proc://<jobId>/kill` write. These exec-tier tools use
    generic form elicitation, which the client cannot match.
  - The same extension records the exact job's `async-result` message being
    appended to session context while no prompt is open, and whether a
    prompt's first model request already contains it.
- Record every fixture in the capture table except `steering-during-wait`,
  which work order 03 owns. Store the steps file and the JSONL under
  `apps/backend/internal/agentctl/server/adapter/transport/acp/testdata/omp/`.
  Each JSONL header records the `omp` version, settings, and steps.
- If a shape cannot be produced, record why in the evidence and the work order
  Results rather than fabricating it. The mixed task batch is the likely case.
- Update the `acpdbg` README.

## Out of scope

Adapter behavior, Kandev runtime changes, Kandev-level smoke runs, and the
upstream-dependent `steering-during-wait` fixture.

## Acceptance

1. `acpdbg script` unit tests cover:
   - step ordering, `await_frame` matching and timeout, and non-blocking
     prompts
   - ext outcome assertions and cancel
   - the file actions and `assert_reply_contains`
   - named captures: two runs of one steps file with different markers and
     call IDs both pass, a `${name}` reference to a value from another
     frame fails, and a capture never appears in any prompt the harness
     sends. A regex capture extracts the marker from a real-shaped OMP text
     block with notices and a wall-time footer, across varying markers, and
     an assertion against a wrong marker fails. `assert_frame_contains`
     fails for a wrong independent marker, and for a marker present only in
     `rawOutput` metadata or in the outer ACP `content`, not at the asserted
     path. `await_text_contains` matches a marker split across two deltas
     and ignores text from before its start step.
   - an exact-input permission request approved one-shot while a step waits,
     and an out-of-scope request that fails the capture
   - the `task-mixed` steps fail when a scripted inline child returns
     without writing its gate-entry record

   Container dry runs show three things: an out-of-scope child operation
   (for example, a write outside the scratch directory) has no host effect;
   the intended `eval`, `task`, and kill `write` inputs run; and a mismatched
   `eval`, `task`, or `write`, such as a write to a different path, is blocked
   by the guard extension. The one exact `cancel-wait` launch input writes
   its marker to the capture-local directory, and any other tool call that
   references that directory, including a later model read, is blocked.
2. Every fixture that can be produced is committed with its steps file, and its
   marker appears where the evidence table says it must.
3. In the `cancel-wait` fixture, the job's completion is gated until `cancel`
   returns. The next prompt is sent only after the extension records the
   job's `async-result` appended to context with no prompt open. The reply
   contains the value read out of band from the capture-local marker
   directory outside the workspace, which the guard blocks the model from
   reading. The extension shows that the prompt's first model request
   already held the result, not a later wake. The capture's yield barrier is
   the extension's pause-tagged `agent_end` record, asserted separately from
   the `promptRequired` decline.

## Verification

From the Kandev root:

~~~bash
(cd apps/backend && go test -trimpath ./cmd/acpdbg ./internal/agent/acpdbg -count=1)
make -C apps/backend build-acpdbg
(cd apps/backend && go vet ./cmd/acpdbg ./internal/agent/acpdbg)
git diff --check
~~~

## Files likely touched

- `apps/backend/cmd/acpdbg/main.go`, `README.md`, and tests.
- `apps/backend/internal/agent/acpdbg/` (new `script.go`, recorder reuse).
- New `apps/backend/internal/agentctl/server/adapter/transport/acp/testdata/omp/*`.
- `docs/plans/omp-background-work/protocol-evidence.md` (fixture results).

## Dependencies

None. Recording needs real provider credentials in the environment.

## Risks

Model behavior is nondeterministic. Use barriers instead of timing, and retry
a capture rather than editing frames by hand.

## Parallelism

sequential

## Results

Partially done on 2026-11-29. The harness is implemented and unit-tested.
Fixture recording, the container dry runs, and acceptance items 2 and 3 are
blocked: no isolated capture container with a dedicated, spend-limited
provider key was available, and the isolation rules forbid using any other
credential. No fixture was fabricated.

Done:

- `acpdbg script --steps <file.json> [--scratch DIR] [shared flags] <agent>`
  (`internal/agent/acpdbg/script.go`, `script_match.go`, `script_run.go`,
  `script_permission.go`; `cmd/acpdbg/main.go`). All actions in scope,
  named regex captures with one group and bounded repetition, `save` plus
  `assert_frame_contains` on an exact string path, `await_text_contains`
  from a start step, `fail_if_files` per waiting step, and run-wide
  `invalid_if_files` for the hook-timeout record. Prompt text and `ext`
  params that reference a capture are rejected at load time. Permission
  requests are serviced while any step waits: an exact `rawInput` match is
  approved with `allow_once` by option ID, anything else is rejected and
  fails the run, and `allow_always` is never sent. Other agent requests keep
  method-not-found. The JSONL start entry records the steps file, and an
  `agent_info` entry records the agent version (`RunConfig.StartMeta`).
- Steps files for every fixture in the capture table except
  `steering-during-wait`, in
  `apps/backend/internal/agentctl/server/adapter/transport/acp/testdata/omp/`.
- Capture container recipe in `testdata/omp/capture/`: `Dockerfile` (only
  `omp`, `acpdbg`, the extension, settings, and steps; no host mounts),
  `config.yml` (`always-ask`; `eval`, `task`, `write` approved only for the
  guard), restricted custom agents, `run-capture.sh`, and the capture-only
  extension `kandev-capture.ts` (guard, approval-mode record, pause-tagged
  `agent_end` yield barrier, idle `async-result` record, first-request
  record, per-job context deliveries, task return gate, hook-timeout
  record). The pause tag (`willContinue` plus `awaitingAsyncWork`) and the
  `async-result` entry shape were read from the 19.0.0 binary's bundled
  source; the extension has not run.
- `cmd/acpdbg/README.md` documents the mode; `testdata/omp/README.md`
  documents the procedure, dry runs, and the unrecorded status.

Unrecorded, all for the reason above: `bash-complete`, `bash-failed`,
`job-cancelled`, `eval-auto-background`, `eval-failed`, `task-batch`,
`task-mixed`, `cancel-wait`, `cancel-then-prompt`. The steps files and the
extension still need their dry runs; tool input shapes for `eval` and `task`
in the guard allowlists are unverified against 19.0.0.

Verification run on 2026-11-29:

- `(cd apps/backend && go test -trimpath ./cmd/acpdbg ./internal/agent/acpdbg -count=1)`:
  pass. Also passed with `-race`.
- `make -C apps/backend build-acpdbg`: pass.
- `(cd apps/backend && go vet ./cmd/acpdbg ./internal/agent/acpdbg)`: pass.
- `git diff --check`: pass.
- `golangci-lint run ./internal/agent/acpdbg ./cmd/acpdbg --new-from-rev=<base>`: 0 issues.

Unit tests cover acceptance item 1: ordering, buffered `await_frame`
matching and timeout, non-blocking prompts, `ext` outcome and `cancel`, the
file actions, `assert_reply_contains`, two runs of one steps file with
different markers and call IDs, a reference that does not match another
frame, captures never sent, regex extraction from an OMP-shaped block with a
wall-time footer, `assert_frame_contains` failing for metadata-only and
outer-content markers and for object paths, split-delta matching and
pre-start text exclusion, exact one-shot permission approval and
out-of-scope failure, and the committed `task-mixed` steps failing when the
inline child returns without its entry record.

### Code review round 4

Scripted RPC replies use the same reader-ordered queue as notifications and
agent requests. `await_frame` sees a complete prefix, and the reply closes the
prompt's text window at its wire position. An exclusive step mark still skips
already consumed frames. `TestScriptFramePrefixIncludesRoutedReplyBeforeLaterNotification`
failed with the split drains, then passed with the full `acpdbg` race suites:
`go test -trimpath -race ./cmd/acpdbg ./internal/agent/acpdbg -count=1`.
Real OMP capture and the isolated-container dry runs remain blocked as above.

### Round 46: mixed task capture identity

`TestReview46MixedCaptureRejectsAnotherCallTerminal` runs the committed
`task-mixed` steps over fake stdio ACP. RED accepted a terminal from another
call. GREEN rejected it before releasing the return gate and accepted the
same-call sequence. The committed steps, missing-entry, file-action and
script-validation controls also passed under `go test -trimpath -race
-v -count=1` in `./internal/agent/acpdbg`. No provider capture or reviewed
JSONL was produced; the capture-only return marker is removed at review.

### Round 47: mixed task return requires inline child evidence

The committed `task-mixed` steps now require a nonempty string ID in the
sole inline child's structured result on the marked same-call return, after
the return gate is released. `TestReview46MixedCaptureRejectsAnotherCallTerminal`
accepted same-call returns with missing results or an empty child ID on RED.
On GREEN it rejected both, accepted the structured result, and still rejected
a wrong return call before gate release.

GREEN from `apps/backend`: `go test -trimpath -race -v -count=1 -timeout=40s -run
'^(TestReview46MixedCaptureRejectsAnotherCallTerminal|TestCommittedOMPStepsFilesParse|TestTaskMixedStepsFailWhenInlineChildReturnsWithoutEntryRecord|TestScriptFileActionsGateAndReadMarker|TestParseScriptRejectsUnsafeSteps)$'
./internal/agent/acpdbg`. No live OMP capture or reviewed JSONL was produced;
the work order remains blocked on that evidence.
