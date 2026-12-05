---
created: 2026-12-05
status: draft
spec: ../../specs/tasks/requirements/cross-workspace-task-transfer.md
requirements:
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-001
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-005
system_design:
  - ../../specs/tasks/system-design/cross-workspace-task-transfer.md
  - ../../specs/tasks/system-design/cross-workspace-task-transfer-repository-bindings.md
  - ../../specs/tasks/system-design/cross-workspace-task-transfer-web-recovery.md
legacy_specs: []
---

# Fix plan: Repository-safe workspace transfers

## Root cause and evidence

[Issue #5729](https://github.com/kdlbs/kandev/issues/5729): the task was in the destination workspace while its repository links and session repository still belonged to the source. The reporter did not identify which transfer entry point produced that incident.

The supported transfer path has the same defect. `sqlite.Repository.applyTaskTransfer` checks lane and workspace ownership, updates placement and selected workspace projections, and compares a before/after preservation census. That census hashes association row IDs and session identity, not ownership of the repository IDs they reference. `task_repositories` and `task_sessions` have no direct workspace column, and `task_environment_repos` is keyed by `task_environment_id`, not `task_id`. The transaction therefore misses the workspace mismatch. Runtime Git credential authorization (`githubBrokerScopeAuthorizer.authorizeRepositoryIdentity`) and repository environment resolution (`Manager.repositoryEnvironmentDefinitions`) correctly reject the retained source registration.

Smallest RED: move an otherwise eligible task with one source registration to an equivalent same-owner lane and assert the live task link uses the destination registration. The reported shape adds multiple links, a retained session and a worktree; the positive case must prove all consumers agree and the same session can answer a follow-up. The negative control uses an equivalent remote backed by a different checkout.

The task checkout was fast-forwarded from a pre-transfer base to `846befa760` (#5574), with no local edits to carry forward. The corresponding transfer implementation and error vocabulary were also inspected in the reported release `v0.106.0` and current upstream source. No partial production or permanent test implementation exists.

## Approach

- **Reuse identity resolution, not initialization.** Extract the side-effect-free identity and scope rules shared with new task setup. Enumerate existing active destination candidates; require a unique one-to-one mapping. Never run `CreateTask`, auto-import, rerun setup scripts, recalculate branches, or copy secrets/policies. Preserve ordinary create-time behavior on its existing entry points.
- **Atomic placement and binding.** Verify the complete operational repository graph, then revalidate and rewrite it inside the shared Web/MCP transfer transaction. Reservation covers `repositories`, `task_environment_repos`, task-scoped runtime writes and any operational integration projections touched, in the existing workspace-first order. Stable association IDs, worktree handles, conversation and plan history stay unchanged. Preserve existing outcome replay. Redacted conflict if any reference cannot be safely rebound.
- **Only retain checkouts proven reusable.** Reuse the read-only worktree checks from managed clone relocation. The current relocation writer publishes a new ID/path before the task transfer and is not composable here. A different backing clone, a shared environment, or a checkout that depends on the source workspace's cleanup ownership is not transferable. A stopped task with proven identical backing keeps its uncommitted changes untouched.
- **Fence launch, resume and stale repository writes.** Validate scope while holding the durable task boundary. Race both attachment and runtime admission against transfer. The destination session uses the normal credential broker and destination environment resolution; test that stale source scope cannot authorize after commit. Never rely on runtime labels alone or on post-commit revocation to secure the ownership flip.
- **Reuse the UI.** Keep the existing desktop dialog, phone drawer, and step-only compatibility read. Distinguish missing/ambiguous registration, an active runtime, and context that cannot be preserved. Only the active runtime conflict is newly retryable under the same key. No new page, route, or runtime flag. Previously corrupted tasks are not automatically repaired.

## ASCII UI preview

**UI-01: Existing workspace-move form, repository rejection**

```text
[Existing destination workspace / workflow / step choices]

No unique match for every repository in the destination.
Register the missing repositories or resolve duplicate registrations.

[Existing footer actions]
```

The existing dialog and drawer render the same localized alert. The phone entry remains the visible task menu; the drawer retains its scrolling body and fixed, safe-area-aware footer. No new controls or layout change. Verify the alert and source task continuity on desktop and phone (AC-001.7, AC-005.2).

## Tests

- **Resolution and transaction:** real SQLite, env-gated PostgreSQL, and real HTTP handler/service/repository tests: exact identity, missing and ambiguous matches, stale destination registration, no mutation on veto, multi-repo atomic remap, no idempotent reapplication, and unchanged auth/MCP disclosure. Check operational integration IDs, not immutable transcript metadata.
- **Checkout and runtime boundary:** real host Git fixture with a dirty file and the same verified backing; separate same-remote/different-clone refusal; externally referenced environment and running/launching/queued work refusal. Deterministic two-order races with attachment and launch. Real broker authorization denies old lease/reissue scope and permits destination lease after rebind; E2E mock agent does not substitute for the broker test.
- **E2E:** move from the real Web dialog/drawer. Show actionable rejection and unchanged source on failure. Desktop successful case resumes the same stopped session in the destination and checks the original transcript and unchanged worktree; preserve repo-free running-session behavior. Use existing recovery UI semantics for same-key checks.

Exact check commands are in each work order. After implementation of all work orders, run the requested `make fmt` first, then `make typecheck test lint`. Use cache-drive locations for Go scratch/cache, pnpm store, and E2E build/output. Compare the implementation to current upstream before making code changes; do not treat the reported release or a pre-existing generated bundle as the test checkout.

## Work orders (sequential)

- [ ] [01 — Resolve and atomically remap repository bindings](task-01-repository-transfer-guard.md)
- [ ] [02 — Prove checkout reuse and fence runtime writes](task-02-repository-write-fence.md), after 01
- [ ] [03 — Explain and verify repository-backed transfers](task-03-repository-rejection-ui.md), after 01–02

## Post-implementation review

After implementation, the requested checks, and commit, run the user-authorized
`@50-luna-review-fix` loop with an **Opus** Kandev reviewer, not Luna. Each
round starts one related child task with `parent_id: "self"` and an explicitly
verified Opus profile, against the immutable implementation SHA. The child
reviews read-only, sends findings (or an explicit clean verdict) with the
reviewed SHA to the parent, then archives only itself. End the parent turn after
dispatch; the next reviewer message drives remediation and verification.
Reset the clean streak on findings. Stop after three consecutive clean verdicts
or 50 rounds, whichever comes first. Missing or stale reports do not count as
clean. No review child starts during the design checkpoint.

## Verification results

The SQLite diagnostic probe used `seedTaskTransferFixture` and the real
`Repository.TransferTask` durable Web transaction:

```sh
go test -tags fts5 -overlay "$overlay" ./internal/task/repository/sqlite -run '^TestProbe5729TransferLeavesRepositoryBindingsBehind$' -count=1 -v
```

One probe passed, reproducing the defect: the transfer committed in
`ws-destination`, but both task links, the session registration, and the
worktree slot registration still resolved to `ws-source`. The temporary
overlay and test were removed. The probe did not exercise the reporter's
original transfer, a live resume, or a real GitHub lease.

`make lint-specs`: passed. Implementation and browser checks are pending.
