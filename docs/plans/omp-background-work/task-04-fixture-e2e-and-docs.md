---
id: "04-fixture-e2e-and-docs"
title: "OMP background fixture, E2E, docs, and real-binary smoke"
status: pending
wave: 4
depends_on:
  - "02-omp-job-tracker"
  - "03-background-wait-release"
plan: "plan.md"
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-012
  - REQ-AGENTS-BACKGROUND-WORK-013
acceptance_criteria:
  - AC-AGENTS-BACKGROUND-WORK-012.1
  - AC-AGENTS-BACKGROUND-WORK-012.3
  - AC-AGENTS-BACKGROUND-WORK-012.4
  - AC-AGENTS-BACKGROUND-WORK-013.1
  - AC-AGENTS-BACKGROUND-WORK-013.2
  - AC-AGENTS-BACKGROUND-WORK-013.3
system_design:
  - ../../specs/agents/system-design/background-work-omp.md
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
- Mock-agent fixture `/omp-background-fixture`:
  - It advertises `_meta.steering.supported`, replays a recorded launch, and
    holds the prompt open.
  - It answers `_session/steering` with `promptRequired` and honors cancel.
  - It holds job completion behind `e2e:await_file(<path>)`, then emits the
    terminal frame and wake text inside the replacement prompt.
  - Document it in `SCENARIOS.md`.
- Playwright specs, on desktop and `mobile-chrome`:
  1. Launch the job, then assert that the chip shows one running job and the
     card is terminal.
  2. Send a message, then assert that the replacement reply is visible, the
     job is still running, the replaced turn has no cancellation message, and
     the draft is preserved.
  3. Release the gate, then assert that the row is in History, the card shows
     the result text, and the wake reply is in the replacement turn.
- Public docs in `docs/public/agents-and-profiles.md`, using
  `/docs-maintainer`. Cover what Kandev shows for OMP jobs, message delivery
  during a wait, and the limits: no job controls, no live output, and the card
  limitation for mixed task batches.
- Real-binary smoke through Kandev with the evidence settings, covering runs A
  and E. Record the `omp` version, steps, and observations under Results.
  Leave run E pending if the real steering path is not wired.

## Out of scope

New UI components, new translations, and the steering UX.

## Acceptance

1. Desktop and phone specs pass. They prove immediate delivery while the job
   is still running, not eventual delivery.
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

Tasks 02 and 03. The fixture's steering response follows the steering work's
mock-agent support if it exists. Otherwise the fixture adds only the
`_session/steering` reply it needs.

## Risks

The E2E environment must pass `KANDEV_E2E_MOCK_OMP` to the backend under test.
Follow how `KANDEV_E2E_MOCK_COPILOT` is set for its specs.

## Parallelism

sequential

## Results

Not started.
