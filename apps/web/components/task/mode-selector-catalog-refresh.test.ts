import { describe, expect, it } from "vitest";
import { agentProfileId, sessionId, taskId } from "@/lib/types/http";
import type { TaskSession } from "@/lib/types/http";
import { sessionProviderCatalogSchema } from "@/lib/types/session-catalog";
import { projectSessionModeChoices } from "./mode-selector-catalog-refresh";
import type { ModeOption } from "./mode-selector-state";

const owner = { execution_id: "execution-1", attempt_id: "attempt-1", source_generation: 1 };
const session = {
  id: sessionId("mode-session"),
  task_id: taskId("mode-task"),
  agent_profile_id: agentProfileId("profile"),
} as TaskSession;
const UNSUPPORTED = { present: false, supported: false, choices: null };

function providerEntry(modes: ModeOption[] | undefined) {
  return {
    taskId: "mode-task",
    provider: sessionProviderCatalogSchema.parse({
      revision: 1,
      profile_id: "profile",
      owner,
      result: {
        outcome: "complete",
        models: { present: true, supported: true, choices: [{ id: "model", name: "Model" }] },
        modes: modes ? { present: true, supported: true, choices: modes } : UNSUPPORTED,
      },
    }),
  };
}

function project(currentModeId: string | null, modes: ModeOption[] | undefined) {
  return projectSessionModeChoices({
    state: undefined,
    currentModeId,
    currentModeName: currentModeId ?? "",
    liveModes: undefined,
    session,
    entry: providerEntry(modes),
    sourceOwner: owner,
  });
}

describe("provider-only mode presentation", () => {
  it("puts the selected advertised mode first", () => {
    const state = project("plan", [
      { id: "build", name: "Build" },
      { id: "plan", name: "Plan" },
    ]);
    expect(state?.availableModes.map((mode) => mode.id)).toEqual(["plan", "build"]);
  });

  it("prepends an unavailable current mode", () => {
    const state = project("review", [
      { id: "build", name: "Build" },
      { id: "plan", name: "Plan" },
    ]);
    expect(state?.availableModes.map((mode) => [mode.id, !!mode.disabled])).toEqual([
      ["review", true],
      ["build", false],
      ["plan", false],
    ]);
  });

  it("hides the selector when the only advertised mode is the current one", () => {
    expect(project("plan", [{ id: "plan", name: "Plan" }])).toBeUndefined();
  });

  it("hides the selector for a default current mode when no source offers modes", () => {
    expect(project("default", undefined)).toBeUndefined();
  });
});
