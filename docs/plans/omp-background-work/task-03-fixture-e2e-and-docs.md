---
id: "03-fixture-e2e-and-docs"
title: "OMP background fixture, E2E, docs, and real-binary smoke"
status: pending
wave: 3
depends_on:
  - "01-omp-job-recognition"
  - "02-background-wait-release"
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

# Task 03: OMP background fixture, E2E, docs, and real-binary smoke

## Summary

Prove the user-facing flow in the browser on desktop and phone. Document the
OMP behavior. Record one real `omp` run that is labelled separately from
fixture results.

## In scope

- Add a mock-agent fixture, `/omp-background-fixture`, that replays the
  recorded launch, holds the prompt open, answers `_session/steering` with
  `promptRequired`, honors `session/cancel`, and settles the job inside a
  later prompt. Follow the `opencode_background_fixture.go` precedent for
  agent identity in E2E, and document the fixture in `SCENARIOS.md`.
- Add Playwright specs for desktop and phone. They check the running chip and
  the completed launch card, immediate delivery of a message during the wait,
  no "Cancelled" badge on the earlier turn, settlement into History, and the
  agent reply in the new turn.
- Update `docs/public/agents-and-profiles.md` with OMP background jobs: what
  Kandev shows, message delivery during a wait, and the absence of job
  controls. Use `/docs-maintainer`.
- Run one real-binary smoke with the packaged `omp`, repeating evidence runs A
  and E through Kandev. Record the version and result under Results here.

## Out of scope

New UI components, translations beyond existing keys, and steering UX.

## Acceptance

1. Desktop and phone specs pass with the mock fixture. The draft is preserved,
   and focus and scroll rules hold.
2. Public docs describe the behavior and its limits without claiming job
   control or streaming.
3. A labelled real-`omp` smoke result is recorded with the exact version.

## Verification

From the Kandev root:

~~~bash
make -C apps/backend build
(cd apps/backend && go test -trimpath ./cmd/mock-agent -run 'TestOMPBackgroundFixture' -count=1)
cd apps/web && pnpm e2e:run tests/task/omp-background-work.spec.ts tests/task/mobile-omp-background-work.spec.ts
python3 scripts/list-docs.py validate
git diff --check
~~~

## Files likely touched

- New `apps/backend/cmd/mock-agent/omp_background_fixture.go` and its test,
  plus `SCENARIOS.md`.
- New `apps/web/e2e/tests/task/omp-background-work.spec.ts`,
  `mobile-omp-background-work.spec.ts`, and helpers beside the existing
  background-work specs.
- `docs/public/agents-and-profiles.md`.

## Dependencies

Tasks 01 and 02.

## Risks

The E2E profile isolates the mock agent. Recognizers are keyed by agent ID, so
the fixture must use the same identity mechanism as the OpenCode fixture, not
a new production branch.

## Parallelism

sequential

## Inputs

- [Plan UI preview](plan.md#ascii-ui-preview)
- Existing `background-work-viewer.spec.ts` and
  `mobile-background-work-process-end.spec.ts`.

## Results

Not started.
