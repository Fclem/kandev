---
id: 01-repository-transfer-guard
title: Resolve and atomically remap repository bindings
status: pending
wave: 1
depends_on: []
plan: plan.md
spec: ../../specs/tasks/requirements/cross-workspace-task-transfer.md
requirements:
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-001
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-005
acceptance_criteria:
  - AC-TASKS-CROSS-WORKSPACE-TRANSFER-001.7
  - AC-TASKS-CROSS-WORKSPACE-TRANSFER-001.9
  - AC-TASKS-CROSS-WORKSPACE-TRANSFER-005.2
system_design:
  - ../../specs/tasks/system-design/cross-workspace-task-transfer.md
  - ../../specs/tasks/system-design/cross-workspace-task-transfer-repository-bindings.md
---

# Task 01: Resolve and atomically remap repository bindings

**Inputs:** requirements 001.7, 001.9 and 005.2; design sections Repository binding transfer, Workspace-first concurrency boundary, and Safe conflict diagnostics. **Dependencies:** none. **Parallelism:** sequential.

## Acceptance

1. A task with valid source links and unique verified destination registrations moves with the same task/link/branch identities and new destination IDs. The positive integration fixture includes a real evaluated delivery-ledger row and ordinary same-host PR watch/association and automation observations. Preserve ledger evidence and review/watch identity; reject a host mismatch, provider mutation authorization or state that cannot be rebound safely, not ordinary existing observations. Work order 02 proves in-place worktree and runtime admission.
2. Reject invalid source ownership even if the destination owns the old ID; reject bound branch policy (including a complete frozen snapshot), slot collision and unsupported operational references. An unknown direct or environment-keyed repository reference for this task rejects while the same row for a different task does not. Revalidate mapping changes before mutation. Keep the receipt and stable identities independent of mutable mapping inputs.
3. Authorized HTTP returns the safe reason and barrier class specified in the bindings design; MCP keeps its non-disclosing error. SQLite and PostgreSQL cover exact-key success after a missing/ambiguous mapping or busy runtime clears, terminal rejection, operational error/cancellation, and NOWAIT contention on a recovery claim relation. No rejected path mutates either workspace.
4. The moved PR's settled fork-CI suppression is present in both workspaces even when a sibling task claimed it. The source sibling keeps its attribution. Keep a settled destination collision; a matching in-flight claim at either key delays the move. Match exact provider/PR/run identity and never copy another host's suppression.

## Files likely touched

- `apps/backend/internal/task/service/service_tasks.go` (`resolveTaskRepositoryRow`, `resolveRepoInputID`), `remote_repository_resolution.go`, `service_transfer.go`, and `apps/backend/internal/task/repository/sqlite/repository_entity.go` (`GetRepositoryByProviderIdentity`): share existing identity derivation/validation without using auto-create, defaults, or oldest-wins lookup. Reuse scoped repository reads where possible; preserve the new-task contract. A transfer lookup must expose cardinality. Run LSP references for changed exported surfaces before edits.
- `apps/backend/internal/task/repository/sqlite/task_transfer.go`, `task_transfer_relations.go`, `task_transfer_projection_catalog.go`, and the repository binding catalog: shared predicates for rebind/refusal/provenance; reserve indirect environment, recovery, turn history and operational integration relations. Classify owner keys and typed embedded references, preserve stable row IDs and archive provenance, and add unknown-table tests plus explicit source-drift/branch-policy regressions. Use real schema for the known relations.
- `apps/backend/internal/task/repository/repoerrors/task_transfer.go`, `sqlite/task_transfer_durable_rejection.go`, `apps/backend/internal/task/handlers/task_transfer_http_handlers.go` / `_test.go`, and transfer repository tests: terminal `repository_context_unsupported`, retryable `repository_mapping_required` and `repository_runtime_busy`, existing retryable cleanup and contention, and operational errors without a barrier. Cover both DBs and actor paths, including a verifier error before the savepoint without manufacturing a domain 409.

## Verification

Run new ownership and handler assertions red against real persistence, then green. The PostgreSQL command requires `KANDEV_TEST_POSTGRES_DSN` set to a disposable database; env-gated skips are not verification. Check creation identity tests as well as transfer tests.

```sh
cd apps/backend
go test -race -tags fts5 ./internal/task/repository/sqlite ./internal/task/service ./internal/task/handlers ./internal/mcp/handlers -run 'Transfer|ProviderIdentity|ResolveRepoInput|CreateTask.*Repositor' -count=1
go test -race -tags fts5 ./internal/task/repository/sqlite -run 'Postgres.*Transfer|TransferRelationsBusy' -count=1
```

**Output contract:** record exact red/green outcomes, files, DB dialects exercised, teardown, status, and any remaining risk in this file and the plan.

## Results

Pending.
