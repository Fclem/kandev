---
id: 02-repository-write-fence
title: Verify checkout reuse and fence runtime writes
status: pending
wave: 2
depends_on: [01-repository-transfer-guard]
plan: plan.md
spec: ../../specs/tasks/requirements/cross-workspace-task-transfer.md
requirements:
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-001
acceptance_criteria:
  - AC-TASKS-CROSS-WORKSPACE-TRANSFER-001.7
  - AC-TASKS-CROSS-WORKSPACE-TRANSFER-001.8
  - AC-TASKS-CROSS-WORKSPACE-TRANSFER-001.9
system_design:
  - ../../specs/tasks/system-design/cross-workspace-task-transfer.md
  - ../../specs/tasks/system-design/cross-workspace-task-transfer-repository-bindings.md
---

# Task 02: Verify checkout reuse and fence runtime writes

**Inputs:** requirements 001.7–001.9, Repository binding transfer design, and the [managed clone relocation design](../../specs/tasks/system-design/managed-clone-relocation.md). **Dependencies:** 01. **Parallelism:** sequential.

## Acceptance

1. A stopped repository-backed session transfers only when every worktree can be retained in place under destination ownership. Preserve checkout/branch, indexed and local changes, historic diff readability, and worktree, environment and session identity. A real pair of managed clones generated under distinct workspace paths for one provider repository is rejected with `repository_context_unsupported`, even for a clean checkout. Neither clone, checkout, nor durable association is touched.
2. Deterministic two-order tests cover stale attachment, `CreateWorktree`'s old-key upsert, and launch/resume and workspace-only reconstruction. Transfer winning prevents old-scope publication, environment lookup, or process start. A prior admission or live retained runtime blocks transfer until durable cleanup. Test restart recovery of an interrupted admission without making an empty in-memory store or timeout evidence of safety.
3. The moved session uses verified destination registration/resolved environment config and a new destination-scoped lease. A stale source lease or source reissue capability cannot obtain credentials for the task after the move. Receipt replay cannot revoke a replacement runtime's credentials or reuse source config.

## Files likely touched

- `apps/backend/internal/worktree/managed_clone_relocation.go`, `recovery_admission.go`, and `apps/backend/internal/task/service/service_transfer.go`: reuse read-only verification of registered branch/HEAD, actual Git common dir, ownership and managed cleanup scope. Prove destination backing remains valid independent of source registration/removal. Keep filesystem checks outside SQL locks and bind the result to canonical DB identity; no calls to the destructive or publishing paths of recovery, adoption or relocation.
- `apps/backend/internal/task/repository/sqlite/{workspace_folder,task_repository,task_repository_replacement,session,task_environment,task_environment_adoption,environment_dedup_preservation,detached_worktrees,workspace_inventory_recovery}.go`, `apps/backend/internal/task/inventoryrepair`, and `apps/backend/internal/worktree/{store,store_identity}.go`: enforce shared in-transaction task/workspace/registration ownership on association insert, update, reparent, and environment slot upsert. For `CreateWorktree`, test that the previous `(environment, repository, branch)` key cannot silently create a second active slot.
- `apps/backend/internal/orchestrator/session_launch.go`, `executor/executor_interaction.go`, and `apps/backend/internal/agent/runtime/lifecycle/{manager_execution,manager_workspace_admission,task_environment_execution,persistence}.go`: fence explicit and passive workspace reconstruction before resolving repository environment or spawning/reusing a runtime. Prove durable admission is visible until an `executors_running` row takes ownership or teardown settles; extend only the missing workspace-only admission if no existing claim can represent it.
- `apps/backend/internal/backendapp/git_credentials.go`, `apps/backend/internal/orchestrator/executor/executor_credentials.go` and the nearest existing broker tests: exercise the normal source-scope denial and destination issue/redemption after remap, with distinct credentials and repository environment inputs. Keep broker authorization strict. Test real SQLite/PostgreSQL revalidation races and physical host worktree reuse in transfer/recovery suites; use a test provider only for external credential resolution.

## Verification

Run the preservation, source-scope and ordering tests red before changing admission. Use a disposable PostgreSQL DSN; do not count skipped PostgreSQL tests as passing coverage.

```sh
cd apps/backend
go test -race -tags fts5 ./internal/task/repository/sqlite ./internal/task/service ./internal/task/handlers ./internal/worktree -run 'Transfer|WorkspaceSourceBatch|AttachWorkspaceSources|AddBranchToTask|ReplaceTaskRepositories|ManagedCloneRelocation' -count=1
go test -race -tags fts5 ./internal/task/repository/sqlite -run 'Postgres.*(Transfer|WorkspaceSource|RepositoryReplacement)' -count=1
go test -race -tags fts5 ./internal/backendapp ./internal/gitcredentials ./internal/orchestrator ./internal/orchestrator/executor ./internal/agent/runtime/lifecycle -run 'Transfer|GitCredential|CredentialScope|Workspace.*Admission' -count=1
```

**Output contract:** record exact commands/outcomes, files, tested writer orderings, teardown, and task/plan status. If a durable reconstruction claim needs new storage, record its restart and replay tests. No global lock-namespace changes.

## Results

Pending.
