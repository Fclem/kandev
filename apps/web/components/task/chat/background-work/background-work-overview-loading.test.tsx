import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { StateProvider } from "@/components/state-provider";
import { defaultFeaturesState } from "@/lib/state/slices/features/features-slice";
import type { WorkloadRunObservation } from "@/lib/types/background-work";
import { defaultState } from "@/lib/state/default-state";
import type { WebSocketClient } from "@/lib/ws/client";
import { getWebSocketClient, setWebSocketClient } from "@/lib/ws/connection";
import { BackgroundWorkPanel } from "./background-work-panel";

const SESSION_ID = "session-initial-load";
const INCARNATION_ID = "session-incarnation";

const backgroundWorkApi = vi.hoisted(() => {
  let resolveList:
    | ((value: { queue_incarnation_id: string; workloads: unknown[] }) => void)
    | undefined;
  let rejectList: ((reason: Error) => void) | undefined;
  return {
    listBackgroundWorkloads: vi.fn(
      () =>
        new Promise((resolve, reject) => {
          resolveList = resolve;
          rejectList = reject;
        }),
    ),
    resolveList: (workloads: unknown[]) => {
      resolveList?.({ queue_incarnation_id: INCARNATION_ID, workloads });
    },
    rejectList: (reason: Error) => {
      rejectList?.(reason);
    },
  };
});

vi.mock("@/lib/api/domains/background-work-api", () => ({
  listBackgroundWorkloads: backgroundWorkApi.listBackgroundWorkloads,
  executeBackgroundAction: vi.fn(),
}));

function workload(workId: string, state: WorkloadRunObservation["state"]): WorkloadRunObservation {
  return {
    work_id: workId,
    title: workId,
    kind: "shell",
    state,
    capabilities: {
      discovery: "snapshot",
      output: "stream",
      transcript: false,
      parentage: false,
      reasoning_summary: false,
      attributable_usage: false,
    },
    revision: 1,
  };
}

function renderPanel() {
  return render(
    <StateProvider
      initialState={{
        features: { ...defaultFeaturesState.features, agentBackgroundWork: true },
        connection: { ...defaultState.connection, status: "connected" },
        taskSessions: {
          ...defaultState.taskSessions,
          items: {
            [SESSION_ID]: { id: SESSION_ID, queue_incarnation_id: INCARNATION_ID } as never,
          },
        },
      }}
    >
      <BackgroundWorkPanel panelId="background-work" params={{ sessionId: SESSION_ID }} />
    </StateProvider>,
  );
}

const originalClient = getWebSocketClient();
beforeEach(() => {
  backgroundWorkApi.listBackgroundWorkloads.mockClear();
  setWebSocketClient({
    subscribeSessionWithReady: () => ({ ready: Promise.resolve(), unsubscribe: vi.fn() }),
  } as unknown as WebSocketClient);
});
afterEach(() => {
  cleanup();
  setWebSocketClient(originalClient);
});

describe("BackgroundWorkPanel initial tab readiness", () => {
  it.each(["running", "waiting"] as const)(
    "waits for the first read and then selects Active for %s work",
    async (state) => {
      renderPanel();

      expect(screen.getByText("Loading background work...")).toBeTruthy();
      expect(screen.queryByTestId("background-work-tab-active")).toBeNull();

      await waitFor(() => expect(backgroundWorkApi.listBackgroundWorkloads).toHaveBeenCalled());
      act(() => backgroundWorkApi.resolveList([workload("active-work", state)]));

      await waitFor(() => {
        expect(screen.getByTestId("background-work-tab-active").getAttribute("data-state")).toBe(
          "active",
        );
      });
      expect(screen.getByTestId("background-workload-card-active-work")).toBeTruthy();
    },
  );

  it("shows a failed read instead of an unverified empty state", async () => {
    renderPanel();

    expect(screen.getByText("Loading background work...")).toBeTruthy();
    await waitFor(() => expect(backgroundWorkApi.listBackgroundWorkloads).toHaveBeenCalled());
    act(() => backgroundWorkApi.rejectList(new Error("read failed")));

    await waitFor(() => {
      expect(screen.getByRole("alert").textContent).toContain("Could not load background work.");
    });
    expect(screen.queryByTestId("background-work-empty")).toBeNull();
    expect(screen.queryByTestId("background-work-tab-history")).toBeNull();
  });

  it("waits for the first read and then selects History for terminal-only work", async () => {
    renderPanel();

    expect(screen.getByText("Loading background work...")).toBeTruthy();
    await waitFor(() => expect(backgroundWorkApi.listBackgroundWorkloads).toHaveBeenCalled());
    act(() => backgroundWorkApi.resolveList([workload("completed", "completed")]));

    await waitFor(() => {
      expect(screen.getByTestId("background-work-tab-history").getAttribute("data-state")).toBe(
        "active",
      );
    });
    expect(screen.getByTestId("background-workload-card-completed")).toBeTruthy();
  });
});
