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

1. A stopped repository-backed session transfers only when every worktree can be retained in place under destination ownership. Positive control preserves checkout/branch, indexed and local changes, and same worktree, environment and session identity. Reject a different backing clone, foreign borrower/owner, active cleanup/recovery, retained runtime or admitted launch; do not relocate, recreate, stop, or clean anything as part of the transfer.
2. Deterministic two-order tests prove stale attachment and launch cannot commit old bindings after a transfer, and a prior writer either changes the proof or blocks the move. Fresh destination launch/resume and attachments work. All competing paths use the existing task transaction fence or another demonstrably shared durable reservation, not process-local-only locks.
3. The moved session uses verified destination registration/resolved environment config and a new destination-scoped lease. A stale source lease or source reissue capability cannot obtain credentials for the task after the move. Receipt replay cannot revoke a replacement runtime's credentials or reuse source config.

## Files likely touched

- `apps/backend/internal/worktree/managed_clone_relocation.go`, `recovery_admission.go`, and `apps/backend/internal/task/service/service_transfer.go`: reuse read-only verification of registered branch/HEAD, actual Git common dir, ownership and managed cleanup scope. Prove destination backing remains valid independent of source registration/removal. Keep filesystem checks outside SQL locks and bind the result to canonical DB identity; no calls to the destructive or publishing paths of recovery, adoption or relocation.
- `apps/backend/internal/task/repository/sqlite/workspace_folder.go`, `task_repository.go`, `task_repository_replacement.go`, `session.go`, `task_environment.go`, and `apps/backend/internal/orchestrator/session_launch.go` / `executor/executor_interaction.go`: inventory actual writer/admission paths and fence prepared operations under task ownership before durable creation and any source-scoped dispatch. Check retained agentctl/executor state and known launch/turn/cleanup claims; state label alone does not grant quiescence. Existing ownership-unchanged branch or cleanup writes need no new policy. Use the existing service compensation path for rejected attachment preparation.
- `apps/backend/internal/backendapp/git_credentials.go`, `apps/backend/internal/orchestrator/executor/executor_credentials.go` and the nearest existing broker tests: exercise the normal source-scope denial and destination issue/redemption after remap, with distinct credentials and repository environment inputs. Keep broker authorization strict. Test real SQLite/PostgreSQL revalidation races and physical host worktree reuse in transfer/recovery suites; use a test provider only for external credential resolution.

## Verification

Run the preservation, source-scope and ordering tests red before changing admission. Use a disposable PostgreSQL DSN; do not count skipped PostgreSQL tests as passing coverage.

```sh
cd apps/backend
go test -race -tags fts5 ./internal/task/repository/sqlite ./internal/task/service ./internal/task/handlers ./internal/worktree -run 'Transfer|WorkspaceSourceBatch|AttachWorkspaceSources|AddBranchToTask|ReplaceTaskRepositories|ManagedCloneRelocation' -count=1
go test -race -tags fts5 ./internal/task/repository/sqlite -run 'Postgres.*(Transfer|WorkspaceSource|RepositoryReplacement)' -count=1
go test -race -tags fts5 ./internal/backendapp ./internal/gitcredentials ./internal/orchestrator ./internal/orchestrator/executor -run 'Transfer|GitCredential|CredentialScope' -count=1
```

**Output contract:** record exact commands/outcomes, files, tested writer orderings, teardown, and task/plan status. No schema or global lock-namespace changes.

## Results

Pending.
