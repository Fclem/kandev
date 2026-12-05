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

1. A task with no materialized worktree, valid source links, and unique destination registrations moves with the same task/link/branch identities and new destination repository IDs. Work order 02 proves in-place worktree, session and runtime admission before the whole fix ships. Repo-free and ordinary-folder controls continue to pass.
2. Reject a missing, duplicate, deleted, mismatched-scope or unsupported mapping before writes; reject branch-slot collision or unsupported operational repository references. Under the transaction proof, a mapping removed or changed during preflight cannot partially commit any of the task, session, environment, or supported integration updates. Receipt replay remains independent of mutable mapping inputs.
3. Authorized HTTP returns the safe reason code and durable outcome; MCP keeps its non-disclosing error. SQLite and PostgreSQL use the same domain predicates with their existing writer/workspace lock order; a blocked `task_environment_repos` relation yields the existing transient busy outcome, not a terminal barrier.

## Files likely touched

- `apps/backend/internal/task/service/service_tasks.go` (`resolveTaskRepositoryRow`, `resolveRepoInputID`), `remote_repository_resolution.go`, `service_transfer.go`, and `apps/backend/internal/task/repository/sqlite/repository_entity.go` (`GetRepositoryByProviderIdentity`): share existing identity derivation/validation without using auto-create, defaults, or oldest-wins lookup. Reuse scoped repository reads where possible; preserve the new-task contract. A transfer lookup must expose cardinality. Run LSP references for changed exported surfaces before edits.
- `apps/backend/internal/task/repository/sqlite/task_transfer.go`, `task_transfer_relations.go`, `task_transfer_projection_catalog.go`, and a focused mapping file: safe transactional revalidation and the in-place rewrite for `task_repositories`, `task_sessions` and `task_environment_repos`; reserve `repositories` and the indirectly task-keyed environment slot table. Inventory repository-scoped config references, mutable projections and PR/MR links/watches, for example schemas in `apps/backend/internal/github/store.go` and `apps/backend/internal/gitlab/store.go`. Do not rebind a live reference without an ownership predicate; reject if no safe mapping exists. Preserve the existing preservation digest contract for stable row identities and independently assert all live new ownership.
- `apps/backend/internal/task/repository/repoerrors/task_transfer.go`, `apps/backend/internal/task/handlers/task_transfer_http_handlers.go` / `_test.go`, and transfer repository tests: `repository_mapping_required`, `repository_context_unsupported`, and retryable `repository_runtime_busy`. Keep integer/string/NULL predicates portable. Exercise authorization, both actor paths, failure rollback, both DBs and operation replay, preserving existing running-session assertions on repo-free fixtures.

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
