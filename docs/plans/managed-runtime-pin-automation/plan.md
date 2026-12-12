---
created: 2026-12-12
status: completed
requirements:
  - REQ-AGENTS-RUNTIME-UPDATES-001
system_design:
  - ../../specs/agents/system-design/runtime-updates-01.md
legacy_specs: []
---

# Managed runtime pin refresh

## Overview

The scheduled managed runtime pin updater generated this delivery record after
the trusted catalogue and managed-runtime command validation passed. It records
one grouped review change and does not activate a runtime.

## Changed versions

| Package | Previous | Proposed |
| --- | --- | --- |
| `@agentclientprotocol/claude-agent-acp` | `0.109.0` | `0.117.1` |
| `@agentclientprotocol/codex-acp` | `2.12.1` | `2.14.0` |
| `@github/copilot` | `1.0.116` | `1.0.125` |
| `@google/gemini-cli` | `0.71.1` | `0.73.0` |
| `@openai/codex` | `0.172.0` | `0.177.3` |
| `@opencode/cli` | `2.4.2` | `2.5.1` |
| `pi-acp` | `0.0.35` | `0.0.36` |

## Validation

- `node --test scripts/update-agent-runtime-pins.test.mjs` passed.
- `(cd apps/backend && go test -trimpath -tags fts5 ./internal/agent/agents ./internal/agent/managedruntime ./internal/agent/runtime/lifecycle ./internal/agent/hostutility ./internal/agent/settings/controller ./internal/agent/settings/handlers)` passed.

## Work orders

- [x] [Task 01: Refresh managed runtime pins](task-01-refresh-pins.md)
