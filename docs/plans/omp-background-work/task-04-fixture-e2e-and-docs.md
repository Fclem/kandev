---
id: "04-fixture-e2e-and-docs"
title: "OMP visibility fixture, E2E, docs, and real-binary smoke"
status: pending
wave: 3
depends_on:
  - "02-omp-job-tracker"
plan: "plan.md"
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-012
acceptance_criteria:
  - AC-AGENTS-BACKGROUND-WORK-012.1
  - AC-AGENTS-BACKGROUND-WORK-012.3
  - AC-AGENTS-BACKGROUND-WORK-012.4
  - AC-AGENTS-BACKGROUND-WORK-012.8
system_design:
  - ../../specs/agents/system-design/background-work-omp.md
---

# Task 04: OMP visibility fixture, E2E, docs, and real-binary smoke

## Summary

Prove observation-only OMP background work on desktop and phone, document
it, and record a separately labelled real `omp` run through Kandev. The
visibility release works without steering or an upstream OMP change.

## In scope

- Test-only identity: register a mock agent with ID `omp-acp` when
  `KANDEV_MOCK_AGENT=only` and `KANDEV_E2E_MOCK_OMP=true`, following the
  `KANDEV_E2E_MOCK_COPILOT` precedent in `registry/provider.go`. Do not add
  `omp-acp` to the routing providers used by `KANDEV_MOCK_PROVIDERS`.
- Enable `features.agentBackgroundWork` for E2E and smoke. Do not enable
  ACP session steering or Claude mid-turn steering. The mock advertises no
  steering or prompt-queueing capability.
- The `/omp-background-fixture` replays a recorded launch and holds the
  original prompt open. On `e2e:await_file(<path>)` release, it emits the
  terminal frame and wake text on that prompt. It records received methods
  so the tests can inspect dispatch order. Document it in `SCENARIOS.md`.
- Playwright on desktop and `mobile-chrome`:
  1. Launch the job. Assert that the shared chip shows one running job and
     its launch card is terminal. Open details through the existing desktop
     panel or phone drawer.
  2. With Auto-run on, send a message during the wait. Assert it is queued,
     the job is still running, and no steering, cancel, or second prompt
     request is sent. Type a distinguishable second draft.
  3. Release the job gate. Assert History contains the outcome and reported
     result text, wake text appeared in the original turn, that turn ended
     once, the existing queue delivers the queued message as a new prompt,
     and the unsent draft survives settlement.
- Public docs in `docs/public/agents-and-profiles.md`, using
  `/docs-maintainer`. Cover:
  - what Kandev shows for OMP jobs
  - OMP wakes the agent in the original turn on job completion; messages
    sent during the wait use the existing queue in this release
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
- Real-binary visibility smoke through Kandev with steering off and the
  evidence settings. Record `omp` version, steps, launch visibility,
  reported outcome, native wake and queue observations under Results,
  separately from fixture results.

## Out of scope

Immediate in-wait message delivery, steering and its fixtures (03 and 05),
new UI components, and new translations.

## Acceptance

1. Desktop and phone specs pass for visibility, native wake and unchanged
   queueing with steering off. A bash job whose command is longer than
   1 KiB shows the full command, wrapped, in the details view on
   both. For the oversize path, the E2E run uses a test journal configuration
   whose inspection size ceiling is smaller than the foreground launch limit.
   The full command is sent over ACP. The foreground turn completes
   normally, and the persisted row shows the shortened command with its
   truncation marker and the truncated-output notice on both viewports. An
   eval job's details show its cell title.
2. Public docs describe the behavior and its limits accurately.
3. A labelled real-`omp` smoke result is recorded with its exact version.

## ASCII UI preview

See [UI-01 and UI-02 in the plan](plan.md#ascii-ui-preview). Both use
the existing chip and composer; open job details in the desktop panel or
phone drawer. During the original wait, the existing queue shows the
message; the chip remains until the job settles (AC-012.1, AC-012.4).

## Verification

From the Kandev root:

~~~bash
make -C apps/backend build
(cd apps/backend && go test -trimpath ./cmd/mock-agent ./internal/agent/registry -run 'Test(OMPBackgroundFixture|Provide)' -count=1)
pnpm --dir apps/web e2e:run --host --shards 1 --project chromium tests/task/omp-background-work.spec.ts
pnpm --dir apps/web e2e:run --host --shards 1 --project mobile-chrome tests/task/mobile-omp-background-work.spec.ts
node --test scripts/validate-public-docs.test.mjs
node scripts/validate-public-docs.mjs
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

Task 02 and its recorded visibility fixture from task 01. Neither Kandev
steering nor a supporting upstream OMP release is required.

## Risks

The E2E environment must pass `KANDEV_E2E_MOCK_OMP` to the backend under test.
Follow how `KANDEV_E2E_MOCK_COPILOT` is set for its specs.

## Parallelism

sequential

## Results

Not started. This order was previously blocked on steering; the
visibility-only scope removes that dependency. Recorded visibility
fixtures, verified task 02 behavior, and the isolated real-provider smoke
remain release gates.
