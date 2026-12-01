import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { StateProvider, useAppStoreApi } from "@/components/state-provider";
import { defaultState } from "@/lib/state/default-state";
import type { WebSocketClient } from "@/lib/ws/client";
import { getWebSocketClient, setWebSocketClient } from "@/lib/ws/connection";
import type { WorkloadRunObservation } from "@/lib/types/background-work";
import { registerBackgroundWorkHandlers } from "@/lib/ws/handlers/background-work";
import type { ListBackgroundWorkloadsResponse } from "@/lib/api/domains/background-work-api";
import type { HydrationState } from "@/lib/state/store";
import type { ConnectionStatus } from "@/lib/types/connection";

const { listBackgroundWorkloads } = vi.hoisted(() => ({
  listBackgroundWorkloads: vi.fn(),
}));

vi.mock("@/lib/api/domains/background-work-api", () => ({
  listBackgroundWorkloads: (...args: unknown[]) => listBackgroundWorkloads(...args),
  executeBackgroundAction: vi.fn(),
}));

vi.mock("@/hooks/domains/features/use-feature", () => ({ useFeature: () => true }));

import { useBackgroundWork } from "./use-background-work";

const SESSION_ID = "session-1";
const INCARNATION_A = "incarnation-a";
const INCARNATION_B = "incarnation-b";
const TASK_ID = "task-1";
const runningWorkload: WorkloadRunObservation = {
  work_id: "work-1",
  run_id: "run-1",
  title: "Detached background job",
  kind: "shell",
  state: "running",
  revision: 1,
  capabilities: {
    discovery: "snapshot",
    output: "stream",
    transcript: false,
    parentage: false,
    reasoning_summary: false,
    attributable_usage: false,
  },
};

function sessionRow(incarnation: string) {
  return { id: SESSION_ID, task_id: TASK_ID, queue_incarnation_id: incarnation } as never;
}

function makeWrapper(incarnation = INCARNATION_A, status: ConnectionStatus = "connected") {
  const initialState: HydrationState = {
    connection: { ...defaultState.connection, status },
    taskSessions: {
      ...defaultState.taskSessions,
      items: incarnation ? { [SESSION_ID]: sessionRow(incarnation) } : {},
    },
  };
  return function Wrapper({ children }: { children: ReactNode }) {
    return <StateProvider initialState={initialState}>{children}</StateProvider>;
  };
}

const originalClient = getWebSocketClient();

beforeEach(() => {
  listBackgroundWorkloads.mockReset();
});

afterEach(() => {
  cleanup();
  setWebSocketClient(originalClient);
});

describe("useBackgroundWork session subscription reconciliation", () => {
  it("does not spin on first-open outage and recovers after matching subscription readiness", async () => {
    const ready = Promise.withResolvers<void>();
    const connect = vi.fn();
    const subscribeSessionWithReady = vi.fn(() => ({ ready: ready.promise, unsubscribe: vi.fn() }));
    setWebSocketClient(null);
    listBackgroundWorkloads.mockResolvedValue({
      workloads: [runningWorkload],
      queue_incarnation_id: INCARNATION_A,
    });
    const { result } = renderHook(
      () => ({ backgroundWork: useBackgroundWork(SESSION_ID), store: useAppStoreApi() }),
      { wrapper: makeWrapper(INCARNATION_A, "reconnecting") },
    );

    expect(result.current.backgroundWork.isInitialLoading).toBe(false);
    expect(result.current.backgroundWork.loadError).toBe(true);
    expect(listBackgroundWorkloads).not.toHaveBeenCalled();

    act(() => {
      setWebSocketClient({ connect, subscribeSessionWithReady } as unknown as WebSocketClient);
      result.current.store.getState().setConnectionStatus("error");
    });
    expect(result.current.backgroundWork.loadError).toBe(true);
    await act(() => result.current.backgroundWork.fetchWorkloads());
    expect(connect).toHaveBeenCalledOnce();
    expect(listBackgroundWorkloads).not.toHaveBeenCalled();

    act(() => result.current.store.getState().setConnectionStatus("connected"));
    expect(subscribeSessionWithReady).toHaveBeenCalledWith(SESSION_ID, INCARNATION_A);
    expect(listBackgroundWorkloads).not.toHaveBeenCalled();
    await act(async () => ready.resolve());
    expect(result.current.backgroundWork.runningWorkloads).toEqual([runningWorkload]);
    expect(result.current.backgroundWork.loadError).toBe(false);
  });

  it("waits for the acknowledged incarnation before reading its snapshot", async () => {
    const ready = Promise.withResolvers<void>();
    const subscribeSessionWithReady = vi.fn(() => ({
      ready: ready.promise,
      unsubscribe: vi.fn(),
    }));
    setWebSocketClient({ subscribeSessionWithReady } as unknown as WebSocketClient);
    listBackgroundWorkloads.mockResolvedValue({
      workloads: [runningWorkload],
      queue_incarnation_id: INCARNATION_A,
    });

    const { result } = renderHook(
      () => ({ backgroundWork: useBackgroundWork(SESSION_ID), store: useAppStoreApi() }),
      { wrapper: makeWrapper() },
    );

    expect(listBackgroundWorkloads).not.toHaveBeenCalled();
    expect(result.current.backgroundWork.runningWorkloads).toEqual([]);
    expect(subscribeSessionWithReady).toHaveBeenCalledWith(SESSION_ID, INCARNATION_A);

    await act(async () => ready.resolve());

    await waitFor(() => {
      expect(result.current.backgroundWork.runningWorkloads).toEqual([runningWorkload]);
    });
  });

  it("refreshes workloads after the session subscription reconnects", async () => {
    const firstReady = Promise.withResolvers<void>();
    const reconnectedReady = Promise.withResolvers<void>();
    const readiness = [firstReady, reconnectedReady];
    let subscriptionIndex = 0;
    const unsubscribe = vi.fn();
    const subscribeSessionWithReady = vi.fn(() => ({
      ready: readiness[subscriptionIndex++]!.promise,
      unsubscribe,
    }));
    setWebSocketClient({ subscribeSessionWithReady } as unknown as WebSocketClient);
    listBackgroundWorkloads
      .mockResolvedValueOnce({ workloads: [], queue_incarnation_id: INCARNATION_A })
      .mockResolvedValueOnce({ workloads: [runningWorkload], queue_incarnation_id: INCARNATION_A });

    const { result } = renderHook(
      () => ({ backgroundWork: useBackgroundWork(SESSION_ID), store: useAppStoreApi() }),
      { wrapper: makeWrapper() },
    );

    expect(listBackgroundWorkloads).not.toHaveBeenCalled();
    await act(async () => firstReady.resolve());
    await waitFor(() => expect(listBackgroundWorkloads).toHaveBeenCalledTimes(1));

    act(() => result.current.store.getState().setConnectionStatus("reconnecting"));
    act(() => result.current.store.getState().setConnectionStatus("connected"));
    await waitFor(() => expect(subscribeSessionWithReady).toHaveBeenCalledTimes(2));
    expect(unsubscribe).toHaveBeenCalledTimes(1);

    await act(async () => reconnectedReady.resolve());

    await waitFor(() => {
      expect(result.current.backgroundWork.runningWorkloads).toEqual([runningWorkload]);
    });
  });
});

describe("useBackgroundWork hydration across incarnation reuse", () => {
  it("clears A on reuse and accepts only B after its matching subscription ACK", async () => {
    const firstReady = Promise.withResolvers<void>();
    const nextReady = Promise.withResolvers<void>();
    const pendingA = Promise.withResolvers<ListBackgroundWorkloadsResponse>();
    const subscribeSessionWithReady = vi
      .fn()
      .mockReturnValueOnce({ ready: firstReady.promise, unsubscribe: vi.fn() })
      .mockReturnValueOnce({ ready: nextReady.promise, unsubscribe: vi.fn() });
    setWebSocketClient({ subscribeSessionWithReady } as unknown as WebSocketClient);
    listBackgroundWorkloads.mockReturnValueOnce(pendingA.promise).mockResolvedValueOnce({
      queue_incarnation_id: INCARNATION_B,
      workloads: [{ ...runningWorkload, title: "B only" }],
    });
    const { result } = renderHook(
      () => ({ backgroundWork: useBackgroundWork(SESSION_ID), store: useAppStoreApi() }),
      { wrapper: makeWrapper("") },
    );
    const { store } = result.current;
    const update = registerBackgroundWorkHandlers(store)["session.background_work.updated"]!;
    const publish = (incarnation: string, observation = runningWorkload) =>
      update({
        type: "notification",
        action: "session.background_work.updated",
        payload: { ...observation, session_id: SESSION_ID, queue_incarnation_id: incarnation },
      });

    act(() => publish(INCARNATION_A));
    expect(result.current.backgroundWork.workloads).toEqual([]);
    expect(subscribeSessionWithReady).not.toHaveBeenCalled();

    act(() => store.getState().setTaskSessionsForTask(TASK_ID, [sessionRow(INCARNATION_A)], {}));
    await act(async () => firstReady.resolve());
    expect(listBackgroundWorkloads).toHaveBeenCalledTimes(1);
    act(() => publish(INCARNATION_A));
    act(() => result.current.backgroundWork.setActiveWorkload(runningWorkload.work_id));
    expect(result.current.backgroundWork.activeWorkId).toBe(runningWorkload.work_id);
    const currentWorkloads = result.current.backgroundWork.workloads;
    act(() => publish(INCARNATION_B, { ...runningWorkload, work_id: "early-b" }));
    expect(result.current.backgroundWork.workloads).toBe(currentWorkloads);

    act(() => store.getState().setTaskSessionsForTask(TASK_ID, [sessionRow(INCARNATION_B)], {}));
    expect(subscribeSessionWithReady).toHaveBeenLastCalledWith(SESSION_ID, INCARNATION_B);
    act(() => publish(INCARNATION_A));
    await act(async () =>
      pendingA.resolve({ queue_incarnation_id: INCARNATION_A, workloads: [runningWorkload] }),
    );
    expect(listBackgroundWorkloads).toHaveBeenCalledTimes(1);
    expect(result.current.backgroundWork.workloads).toEqual([]);
    expect(result.current.backgroundWork.activeWorkId).toBeNull();
    expect(result.current.backgroundWork.isInitialLoading).toBe(true);

    await act(async () => nextReady.resolve());
    expect(result.current.backgroundWork.workloads.map((row) => row.title)).toEqual(["B only"]);
    expect(result.current.backgroundWork.isInitialLoading).toBe(false);
  });
});
