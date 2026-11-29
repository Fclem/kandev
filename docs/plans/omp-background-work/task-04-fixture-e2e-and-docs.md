---
id: "04-fixture-e2e-and-docs"
title: "OMP background fixture, E2E, docs, and real-binary smoke"
status: blocked
wave: 3
depends_on:
  - "02-omp-job-tracker"
plan: "plan.md"
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-012
  - REQ-AGENTS-BACKGROUND-WORK-013
acceptance_criteria:
  - AC-AGENTS-BACKGROUND-WORK-012.1
  - AC-AGENTS-BACKGROUND-WORK-012.3
  - AC-AGENTS-BACKGROUND-WORK-012.4
  - AC-AGENTS-BACKGROUND-WORK-012.8
  - AC-AGENTS-BACKGROUND-WORK-013.1
  - AC-AGENTS-BACKGROUND-WORK-013.2
  - AC-AGENTS-BACKGROUND-WORK-013.3
system_design:
  - ../../specs/agents/system-design/background-work-omp.md
  - ../../specs/agents/system-design/background-work-omp-wait-delivery.md
---

# Task 04: OMP background fixture, E2E, docs, and real-binary smoke

## Summary

Prove the user-facing flow in the browser on desktop and phone, document it,
and record one real `omp` run through Kandev, labelled separately from
fixture results.

## In scope

- Test-only identity: register a mock agent with ID `omp-acp` when
  `KANDEV_MOCK_AGENT=only` and `KANDEV_E2E_MOCK_OMP=true`, following the
  `KANDEV_E2E_MOCK_COPILOT` precedent in `registry/provider.go`. Do not add
  `omp-acp` to the routing providers used by `KANDEV_MOCK_PROVIDERS`.
- Feature gates for E2E and smoke: enable both `features.agentBackgroundWork`
  and `features.acpSessionSteering` explicitly, using the steering work's E2E
  mechanism. Keep `KANDEV_FEATURES_CLAUDE_MID_TURN_STEERING` off, and have the fixture
  omit the mock's `claudeCode.promptQueueing` advertisement, so eligibility
  comes only from OMP steering.
- Mock-agent fixture `/omp-background-fixture`, with two modes:
  - Both modes advertise top-level `_meta.steering.supported`, replay a
    recorded launch, and hold the prompt open.
  - `wait-injected` mode also advertises `steering.backgroundWait`. It answers
    `_session/steering` during the wait with `injected` and streams a reply on
    the open prompt.
  - `wait-legacy` mode answers `promptRequired`, as 19.0.0 does.
  - In both modes, job completion is held behind `e2e:await_file(<path>)`. The
    fixture then emits the terminal frame and wake text on the open prompt.
  - It records the methods it received, so specs can assert that no
    `session/cancel` and no second `session/prompt` were sent before the
    original turn ended.
  - Document it in `SCENARIOS.md`.
- Playwright specs, on desktop and `mobile-chrome`:
  1. Launch the job. Assert that the chip shows one running job and the card
     is terminal.
  2. In `wait-injected` mode, send a message. Assert that the reply is visible
     in the same running turn, the job is still running, no cancellation is
     shown, and the composer cleared the submitted text. Then type a
     distinguishable second draft.
  3. Release the gate. Assert that the row is in History, with its result
     text for the bash job, the wake reply is in the same turn, the turn
     completes once, and the second draft survived settlement unchanged.
  4. In `wait-legacy` mode with Auto-run on, assert that the message shows as
     queued, and that the existing queue policy delivers it as a new prompt
     after the job and the turn end.
- Public docs in `docs/public/agents-and-profiles.md`, using
  `/docs-maintainer`. Cover:
  - what Kandev shows for OMP jobs
  - that messages during a wait are delivered immediately only with OMP
    steering enabled and an OMP release that supports steering during a
    background wait; otherwise they queue
  - the limits: no job controls and no live output
  - the card limitation for mixed task batches: the workload settles, but
    the card can lose the batch's final inline-child result
  - after a backend restart, OMP rows show as unknown until the agent
    reports on them again
  - delivery limits: a command too long to deliver is shown shortened with a
    marker (AC-012.8); updates lost to an abrupt agentctl death, a
    disconnected teardown, legacy (journal-less) delivery, or a replacement
    that deletes a retained instance whose Stop-time flush did not complete
    are not recovered (rows end as `ended`)
  - a launch on a reused or ambiguous tool call ID gets no workload at all,
    which differs from a dropped update to an existing row; job updates can
    delay a completion's delivery on reconnect by at most the inspection
    budget; with inspection active, the disk-space guard can trip earlier
    by the disk journaled inspection records occupy; and under disk
    pressure job updates wait until headroom returns
- Real-binary smoke through Kandev with both gates enabled and the evidence
  settings. Run A (visibility and settlement) runs now. Steering during a wait
  runs once a supporting OMP release exists; until then, record it as pending
  on can1357/oh-my-pi#20967. Record the `omp` version, steps, and
  observations under Results.

## Out of scope

New UI components, new translations, and the steering UX.

## Acceptance

1. Desktop and phone specs pass. They prove immediate delivery while the job
   is still running, not eventual delivery. A bash job whose command is
   longer than 1 KiB shows the full command, wrapped, in the details view on
   both. For the oversize path, the E2E run uses a test journal configuration
   whose inspection size ceiling is smaller than the foreground launch limit.
   The full command is sent over ACP. The foreground turn completes
   normally, and the persisted row shows the shortened command with its
   truncation marker and the truncated-output notice on both viewports. An
   eval job's details show its cell title.
2. Public docs describe the behavior and its limits accurately.
3. A labelled real-`omp` smoke result is recorded with its exact version.

## Verification

From the Kandev root:

~~~bash
make -C apps/backend build
(cd apps/backend && go test -trimpath ./cmd/mock-agent ./internal/agent/registry -run 'Test(OMPBackgroundFixture|Provide)' -count=1)
pnpm --dir apps/web e2e:run --host --shards 1 --project chromium tests/task/omp-background-work.spec.ts
pnpm --dir apps/web e2e:run --host --shards 1 --project mobile-chrome tests/task/mobile-omp-background-work.spec.ts
python3 scripts/list-docs.py validate
git diff --check
~~~

## Files likely touched

- `apps/backend/internal/agent/registry/provider.go` and its test.
- New `apps/backend/cmd/mock-agent/omp_background_fixture.go` and its test,
  plus `SCENARIOS.md`.
- New `apps/web/e2e/tests/task/omp-background-work.spec.ts`,
  `mobile-omp-background-work.spec.ts`, and helpers.
- The E2E environment setup that sets `KANDEV_E2E_MOCK_OMP`.
- `docs/public/agents-and-profiles.md`.

## Dependencies

Task 02 and the delivered steering work. The fixture's steering response follows the steering work's
mock-agent support if it exists. Otherwise the fixture adds only the
`_session/steering` reply it needs.

## Risks

The E2E environment must pass `KANDEV_E2E_MOCK_OMP` to the backend under test.
Follow how `KANDEV_E2E_MOCK_COPILOT` is set for its specs.

## Parallelism

sequential

## Results

Blocked (2026-11-29) on the OMP steering implementation, which is absent from
this checkout (only its design exists, on `feature/omp-mid-turn-steerin-83e`
at `dfd9e676b3`/`012a7427e9`), and on the unfinished parts of work order 02
listed in its Results. Nothing was implemented.
