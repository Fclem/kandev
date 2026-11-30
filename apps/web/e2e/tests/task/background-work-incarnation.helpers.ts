import { expect, type Page } from "@playwright/test";
import type { StoreApi } from "zustand";
import type { AppState } from "@/lib/state/store";
import type { ApiClient } from "../../helpers/api-client";
import type { SeedData } from "../../fixtures/test-base";
import { watchWs, type WsFrame } from "../../helpers/causal-waits";
import { firstSessionId } from "../../helpers/session";
import { SessionPage } from "../../pages/session-page";

const observationAction = "session.background_work.updated";
const retiringTitle = "Retiring background work A";
const replacementTitle = "Replacement background work B";

export async function expectBackgroundWorkIncarnationIsolation(
  page: Page,
  api: ApiClient,
  seed: SeedData,
) {
  const task = await api.createTaskWithAgent(
    seed.workspaceId,
    "Background work identity",
    seed.agentProfileId,
    {
      repository_ids: [seed.repositoryId],
      workflow_id: seed.workflowId,
      workflow_step_id: seed.startStepId,
    },
  );
  const sessionId = await firstSessionId(api, task.id);
  const readSession = async () =>
    (await api.listTaskSessions(task.id)).sessions.find((row) => row.id === sessionId);
  const original = (await readSession())!;
  const capture = await holdOldFrames(page, sessionId, original.queue_incarnation_id);
  const ws = watchWs(page);
  try {
    await page.goto(`/t/${task.id}`);
    await new SessionPage(page).waitForLoad();
    await capture.snapshotStarted;
    await api.recordBackgroundWorkload(sessionId, workload("old-visible", retiringTitle));
    await expect(page.getByTestId("background-work-chip")).toBeVisible();
    await api.recordBackgroundWorkload(sessionId, workload("old-held", "Old delayed command"));
    await capture.oldNotification;

    await api.deleteSession(sessionId);
    await expect
      .poll(
        async () => {
          try {
            await api.seedTaskSession(task.id, {
              sessionId,
              state: "IDLE",
              agentProfileId: seed.agentProfileId,
              repositoryId: seed.repositoryId,
            });
            return (await readSession())?.queue_incarnation_id;
          } catch (error) {
            if (String(error).includes("agent delivery identity is retiring")) return undefined;
            throw error;
          }
        },
        { timeout: 35_000, message: "delivery retirement must finish before session reuse" },
      )
      .not.toBeUndefined();
    const replacement = (await readSession())!;
    expect(replacement.queue_incarnation_id).not.toBe(original.queue_incarnation_id);

    await api.recordBackgroundWorkload(sessionId, workload("new-one", replacementTitle));
    const joined = ws.waitForResponse("session.subscribe", {
      requestWhere: (payload) => payload.queue_incarnation_id === replacement.queue_incarnation_id,
    });
    const loaded = page.waitForResponse(
      async (response) =>
        response.url().endsWith(`/${sessionId}/background-work`) &&
        (await response.json()).queue_incarnation_id === replacement.queue_incarnation_id,
    );
    // Feed the actual replacement DTO through the mounted hydration action;
    // the proxy withholds removal so this is an in-place change, not a remount.
    await page.evaluate(
      async ({ taskId }) => {
        const response = await fetch(`/api/v1/tasks/${taskId}/sessions`);
        const body = await response.json();
        const store = (window as Window & { __KANDEV_E2E_STORE__: StoreApi<AppState> })
          .__KANDEV_E2E_STORE__;
        store.getState().setTaskSessionsForTask(taskId, body.sessions, {});
      },
      { taskId: task.id },
    );
    await joined;
    await loaded;
    const after = ws.waitForEvent(observationAction, {
      where: (payload) => payload.work_id === "new-live",
    });
    capture.release();
    await api.recordBackgroundWorkload(sessionId, workload("new-live", "Replacement live update"));
    await after;
    const chip = page.getByTestId("background-work-chip");
    await expect(chip).toContainText("2 Background Jobs");
    await chip.click();
    const summary = page.getByTestId("background-work-summary-list");
    await expect(summary).toContainText(replacementTitle);
    await expect(summary).not.toContainText(retiringTitle);
    await expect(summary).not.toContainText("Old delayed command");
  } finally {
    capture.release();
  }
}

async function holdOldFrames(page: Page, sessionId: string, incarnation: string) {
  const started = Promise.withResolvers<void>();
  const release = Promise.withResolvers<void>();
  const oldNotification = Promise.withResolvers<void>();
  let holdingSnapshot = true;
  await page.route(`**/api/v1/task-sessions/${sessionId}/background-work`, async (route) => {
    const response = await route.fetch();
    if (holdingSnapshot && (await response.json()).queue_incarnation_id === incarnation) {
      started.resolve();
      await release.promise;
    }
    await route.fulfill({ response });
  });
  await page.routeWebSocket(/\/ws(?:\?|$)/, (browser) => {
    const backend = browser.connectToServer();
    browser.onMessage((data) => backend.send(data));
    backend.onMessage((data) => {
      const frame = JSON.parse(data.toString()) as WsFrame;
      if (frame.payload?.session_id !== sessionId) return browser.send(data);
      if (frame.action === "session.removed") return;
      if (frame.action === observationAction && frame.payload.work_id === "old-held") {
        oldNotification.resolve();
        void release.promise.then(() => browser.send(data));
        return;
      }
      browser.send(data);
    });
  });
  return {
    snapshotStarted: started.promise,
    oldNotification: oldNotification.promise,
    release: () => {
      holdingSnapshot = false;
      release.resolve();
    },
  };
}

function workload(id: string, title: string) {
  return { work_id: id, run_id: id, kind: "shell", title, state: "running", revision: 1 };
}
