import { useCallback, useEffect, useMemo, useRef } from "react";
import type { StoreApi } from "zustand";
import { useAppStore, useAppStoreApi } from "@/components/state-provider";
import { useFeature } from "@/hooks/domains/features/use-feature";
import { useWebSocketClient } from "@/lib/ws/connection";
import type { AppState } from "@/lib/state/store";
import {
  listBackgroundWorkloads,
  executeBackgroundAction,
} from "@/lib/api/domains/background-work-api";
import type {
  WorkloadRunObservation,
  BackgroundWorkActionRequest,
  BackgroundWorkActionResponse,
} from "@/lib/types/background-work";
import {
  selectActiveWorkloads,
  selectHistoryWorkloads,
  selectRunningWorkloads,
} from "@/lib/background-work/workload-views";

const EMPTY_WORKLOADS: WorkloadRunObservation[] = [];

type WorkloadCountSummary = {
  runningCount: number;
  waitingCount: number;
  unknownCount: number;
  totalCount: number;
  totalJobCount: number;
  hasActiveWork: boolean;
  hasHistory: boolean;
};

/** Counts the shared workload list once for the chip summary and history. */
function summarizeWorkloads(workloads: WorkloadRunObservation[]): WorkloadCountSummary {
  let running = 0;
  let waiting = 0;
  let unknown = 0;
  for (const w of workloads) {
    if (w.state === "running") running++;
    else if (w.state === "waiting") waiting++;
    else if (w.state === "unknown") unknown++;
  }
  const active = running + waiting + unknown;
  return {
    runningCount: running,
    waitingCount: waiting,
    unknownCount: unknown,
    totalCount: active,
    totalJobCount: workloads.length,
    hasActiveWork: active > 0,
    hasHistory: workloads.length > 0,
  };
}

/** Derived counts and tab membership for the shared workload list. */
function useWorkloadViews(workloads: WorkloadRunObservation[]) {
  const summary = useMemo(() => summarizeWorkloads(workloads), [workloads]);
  const views = useMemo(
    () => ({
      runningWorkloads: selectRunningWorkloads(workloads),
      activeWorkloads: selectActiveWorkloads(workloads),
      historyWorkloads: selectHistoryWorkloads(workloads),
    }),
    [workloads],
  );
  return { ...summary, ...views };
}

export interface UseBackgroundWorkReturn {
  queueIncarnationId: string | undefined;
  /** Every accepted observation, including terminal and unknown history. */
  workloads: WorkloadRunObservation[];
  /** Running records only; the composer chip and summary read this list. */
  runningWorkloads: WorkloadRunObservation[];
  /** Running and waiting records; the overview Active tab reads this list. */
  activeWorkloads: WorkloadRunObservation[];
  /** Terminal and unknown records; the overview History tab reads this list. */
  historyWorkloads: WorkloadRunObservation[];
  activeWorkload: WorkloadRunObservation | null;
  activeWorkId: string | null;
  runningCount: number;
  waitingCount: number;
  unknownCount: number;
  /** Active (running, waiting, or unknown) jobs; zero when only history remains. */
  totalCount: number;
  /** Every observed job, including completed and failed history. */
  totalJobCount: number;
  hasActiveWork: boolean;
  hasHistory: boolean;
  isLoading: boolean;
  /** True until this session's first read settles, so a fresh empty store does
   *  not resolve the overview before its rows arrive. */
  isInitialLoading: boolean;
  /** True when the last read failed and no verified rows are available. */
  loadError: boolean;
  executeAction: (
    req: Omit<BackgroundWorkActionRequest, "work_id"> & { work_id?: string },
  ) => Promise<BackgroundWorkActionResponse>;
  setActiveWorkload: (workId: string) => void;
  fetchWorkloads: () => Promise<void>;
}

/** The workload a session-level action targets: the explicit active id when
 *  present, otherwise the first accepted row. */
function useActiveWorkload(
  workloads: WorkloadRunObservation[],
  activeWorkId: string | null,
): WorkloadRunObservation | null {
  return useMemo(() => {
    if (!activeWorkId) return workloads[0] ?? null;
    return workloads.find((w) => w.work_id === activeWorkId) ?? workloads[0] ?? null;
  }, [workloads, activeWorkId]);
}

/** Read the session-scoped store projection. */
function useSessionBackgroundWorkState(sessionId: string | null, enabled: boolean) {
  const workloads = useAppStore((state) => {
    if (!sessionId || !enabled) return EMPTY_WORKLOADS;
    return state.backgroundWork.workloadsBySessionId[sessionId] ?? EMPTY_WORKLOADS;
  });
  const activeWorkId = useAppStore((state) => {
    if (!sessionId || !enabled) return null;
    return state.backgroundWork.activeWorkIdBySessionId[sessionId] ?? null;
  });
  const isLoading = useAppStore((state) => {
    if (!sessionId || !enabled) return false;
    return state.backgroundWork.loadingBySessionId[sessionId] ?? false;
  });
  const readStatus = useAppStore((state) =>
    sessionId && enabled ? state.backgroundWork.readStatusBySessionId[sessionId] : undefined,
  );
  return { workloads, activeWorkId, isLoading, readStatus };
}

/** An HTTP snapshot can omit observations accepted after its request began. */
function preserveLiveWorkloads(
  snapshot: WorkloadRunObservation[],
  baseline: WorkloadRunObservation[],
  current: WorkloadRunObservation[],
): WorkloadRunObservation[] {
  const beforeRead = new Map(baseline.map((work) => [work.work_id, work]));
  const snapshotIds = new Set(snapshot.map((work) => work.work_id));
  return [
    ...snapshot,
    ...current.filter(
      (work) => !snapshotIds.has(work.work_id) && beforeRead.get(work.work_id) !== work,
    ),
  ];
}

async function readBackgroundWorkloads(
  store: StoreApi<AppState>,
  sessionId: string,
  incarnation: string,
): Promise<void> {
  const currentIncarnation = () =>
    store.getState().taskSessions.items[sessionId]?.queue_incarnation_id;
  if (currentIncarnation() !== incarnation) return;
  const generation = store.getState().beginBackgroundWorkRead(sessionId);
  const baseline =
    store.getState().backgroundWork.workloadsBySessionId[sessionId] ?? EMPTY_WORKLOADS;
  const ownsRead = () =>
    currentIncarnation() === incarnation &&
    store.getState().backgroundWork.readGenerationBySessionId[sessionId] === generation;
  try {
    const response = await listBackgroundWorkloads(sessionId);
    if (!ownsRead()) return;
    if (response.queue_incarnation_id !== incarnation) {
      store.getState().failBackgroundWorkRead(sessionId);
      return;
    }
    const current =
      store.getState().backgroundWork.workloadsBySessionId[sessionId] ?? EMPTY_WORKLOADS;
    store
      .getState()
      .setBackgroundWorkloads(
        sessionId,
        preserveLiveWorkloads(response.workloads ?? [], baseline, current),
      );
  } catch {
    if (!ownsRead()) return;
    store.getState().failBackgroundWorkRead(sessionId);
  }
}

function useBackgroundWorkSubscription(
  sessionId: string | null,
  incarnation: string | undefined,
  active: boolean,
  read: () => Promise<void>,
  fail: () => void,
) {
  const client = useWebSocketClient();
  const connectionStatus = useAppStore((state) => state.connection.status);
  const connected = client !== null && connectionStatus === "connected";
  const readyScope = useRef<{ sessionId: string; incarnation: string } | null>(null);

  useEffect(() => {
    if (!active || !sessionId || !incarnation || !connected) return;
    const subscription = client.subscribeSessionWithReady(sessionId, incarnation);
    let attached = true;
    void subscription.ready.then(
      () => {
        if (!attached) return;
        readyScope.current = { sessionId, incarnation };
        void read();
      },
      () => {
        if (attached) fail();
      },
    );
    return () => {
      attached = false;
      readyScope.current = null;
      subscription.unsubscribe();
    };
  }, [active, client, connected, fail, incarnation, read, sessionId]);

  const refresh = useCallback(async () => {
    if (!active || !sessionId) return;
    if (!connected) {
      client?.connect();
      return;
    }
    if (!incarnation) return;
    const ready = readyScope.current;
    if (ready?.sessionId === sessionId && ready.incarnation === incarnation) return read();

    const subscription = client.subscribeSessionWithReady(sessionId, incarnation);
    try {
      await subscription.ready;
      await read();
    } catch {
      fail();
    } finally {
      subscription.unsubscribe();
    }
  }, [active, client, connected, fail, incarnation, read, sessionId]);
  return { refresh, connected };
}

function useBackgroundWorkReadFailure(
  store: StoreApi<AppState>,
  sessionId: string | null,
  incarnation: string | undefined,
) {
  return useCallback(() => {
    if (!sessionId || !incarnation) return;
    const state = store.getState();
    if (
      state.taskSessions.items[sessionId]?.queue_incarnation_id === incarnation &&
      !state.backgroundWork.readStatusBySessionId[sessionId] &&
      !state.backgroundWork.loadingBySessionId[sessionId]
    ) {
      state.failBackgroundWorkRead(sessionId);
    }
  }, [incarnation, sessionId, store]);
}

export function useBackgroundWork(
  sessionId: string | null,
  { detailActive = true }: { detailActive?: boolean } = {},
): UseBackgroundWorkReturn {
  const store = useAppStoreApi();
  const enabled = useFeature("agentBackgroundWork");
  const { workloads, activeWorkId, isLoading, readStatus } = useSessionBackgroundWorkState(
    sessionId,
    enabled,
  );
  const incarnation = useAppStore((state) =>
    sessionId ? state.taskSessions.items[sessionId]?.queue_incarnation_id : undefined,
  );

  const read = useCallback(async () => {
    if (sessionId && incarnation) await readBackgroundWorkloads(store, sessionId, incarnation);
  }, [incarnation, sessionId, store]);
  const fail = useBackgroundWorkReadFailure(store, sessionId, incarnation);
  const { refresh: fetchWorkloads, connected } = useBackgroundWorkSubscription(
    sessionId,
    incarnation,
    detailActive && enabled,
    read,
    fail,
  );

  const activeWorkload = useActiveWorkload(workloads, activeWorkId);

  const views = useWorkloadViews(workloads);

  const executeAction = useCallback(
    async (
      req: Omit<BackgroundWorkActionRequest, "work_id"> & { work_id?: string },
    ): Promise<BackgroundWorkActionResponse> => {
      const targetWorkId = req.work_id || activeWorkId || (workloads[0]?.work_id ?? "");
      if (
        !sessionId ||
        !incarnation ||
        store.getState().taskSessions.items[sessionId]?.queue_incarnation_id !== incarnation ||
        !targetWorkId
      ) {
        return {
          success: false,
          work_id: targetWorkId,
          action: req.action,
          error: "No active background work target",
        };
      }
      return executeBackgroundAction(sessionId, {
        ...req,
        work_id: targetWorkId,
      });
    },
    [sessionId, incarnation, activeWorkId, store, workloads],
  );

  const setActiveWorkload = useCallback(
    (workId: string) => {
      if (
        !sessionId ||
        !incarnation ||
        store.getState().taskSessions.items[sessionId]?.queue_incarnation_id !== incarnation
      ) {
        return;
      }
      store.getState().setActiveBackgroundWorkload(sessionId, workId);
    },
    [sessionId, incarnation, store],
  );

  const detailRequested = Boolean(sessionId && detailActive && enabled);
  const noWorkloads = workloads.length === 0;
  const unavailable = detailRequested && noWorkloads && !connected;

  return {
    queueIncarnationId: incarnation,
    workloads,
    ...views,
    activeWorkload,
    activeWorkId,
    isLoading,
    isInitialLoading: detailRequested && connected && (!readStatus || (isLoading && noWorkloads)),
    loadError: unavailable || readStatus === "error",
    executeAction,
    setActiveWorkload,
    fetchWorkloads,
  };
}
