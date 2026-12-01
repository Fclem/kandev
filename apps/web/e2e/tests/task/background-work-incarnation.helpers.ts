import { expect, type Page } from "@playwright/test";
import type { StoreApi } from "zustand";
import type { AppState } from "@/lib/state/store";
import type { ApiClient } from "../../helpers/api-client";
import type { BackendContext } from "../../fixtures/backend";
import type { SeedData } from "../../fixtures/test-base";
import { retentionJob } from "../../helpers/delivery-retention-compatibility";
import type { WsFrame } from "../../helpers/causal-waits";
import { firstSessionId } from "../../helpers/session";
import { SessionPage } from "../../pages/session-page";

const observationAction = "session.background_work.updated";
const retiringTitle = "Retiring background work A";
const replacementTitle = "Replacement background work B";

type IncarnationFixtureFrame = WsFrame & { event_type?: string; session_id?: string };

function isSessionRemoval(frame: IncarnationFixtureFrame): boolean {
  if (frame.action === "session.conversation.changed") return frame.payload.terminal === true;
  return frame.action === "session.removed" || frame.event_type === "session.removed";
}

export async function expectBackgroundWorkIncarnationIsolation(
  backend: BackendContext,
  page: Page,
  api: ApiClient,
  seed: SeedData,
) {
  const restore = await backend.useEnv({ KANDEV_TASK_DELIVERY_RETENTION_INTERVAL: "10s" });
  try {
    await expectReplacementRejectsOldFrames(backend, page, api, seed);
  } finally {
    await restore();
  }
}

async function expectReplacementRejectsOldFrames(
  backend: BackendContext,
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
      .poll(() => retentionJob(backend, sessionId), {
        timeout: 35_000,
        message: "delivery retirement must finish before session reuse",
      })
      .toBeUndefined();
    const isReplacement = (incarnation: unknown) =>
      typeof incarnation === "string" && incarnation !== original.queue_incarnation_id;
    const loaded = page.waitForResponse(
      async (response) =>
        response.ok() &&
        response.url().endsWith(`/${sessionId}/background-work`) &&
        isReplacement((await response.json()).queue_incarnation_id),
    );
    await api.seedTaskSession(task.id, {
      sessionId,
      state: "IDLE",
      agentProfileId: seed.agentProfileId,
      repositoryId: seed.repositoryId,
    });
    const replacement = (await readSession())!;
    expect(replacement.queue_incarnation_id).not.toBe(original.queue_incarnation_id);

    await api.recordBackgroundWorkload(sessionId, workload("new-one", replacementTitle));
    // Either automatic hydration or this explicit refresh can admit B.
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
    const [ack, snapshot] = await Promise.all([capture.replacementAck, loaded]);
    expect(ack.type).toBe("response");
    expect(ack.payload.success).toBe(true);
    expect(ack.payload.queue_incarnation_id).toBe(replacement.queue_incarnation_id);
    expect((await snapshot.json()).queue_incarnation_id).toBe(replacement.queue_incarnation_id);
    capture.release();
    await api.recordBackgroundWorkload(sessionId, workload("new-live", "Replacement live update"));
    expect(await capture.replacementLive).toBe(replacement.queue_incarnation_id);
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
  const replacementAck = Promise.withResolvers<WsFrame>();
  const replacementLive = Promise.withResolvers<unknown>();
  const subscriptionRequests = new Set<string>();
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
    browser.onMessage((data) => {
      const request = JSON.parse(data.toString()) as WsFrame;
      if (
        request.action === "session.subscribe" &&
        request.id &&
        request.payload.session_id === sessionId &&
        typeof request.payload.queue_incarnation_id === "string" &&
        request.payload.queue_incarnation_id !== incarnation
      ) {
        subscriptionRequests.add(request.id);
      }
      backend.send(data);
    });
    backend.onMessage((data) => {
      for (const line of data.toString().split("\n")) {
        if (!line.trim()) continue;
        const frame = JSON.parse(line) as IncarnationFixtureFrame;
        if (frame.id && subscriptionRequests.delete(frame.id)) replacementAck.resolve(frame);
        if ((frame.session_id ?? frame.payload?.session_id) === sessionId) {
          if (isSessionRemoval(frame)) continue;
          if (frame.action === observationAction && frame.payload.work_id === "old-held") {
            oldNotification.resolve();
            void release.promise.then(() => browser.send(line));
            continue;
          }
          if (frame.action === observationAction && frame.payload.work_id === "new-live") {
            replacementLive.resolve(frame.payload.queue_incarnation_id);
          }
        }
        browser.send(line);
      }
    });
  });
  return {
    snapshotStarted: started.promise,
    oldNotification: oldNotification.promise,
    replacementAck: replacementAck.promise,
    replacementLive: replacementLive.promise,
    release: () => {
      holdingSnapshot = false;
      release.resolve();
    },
  };
}

function workload(id: string, title: string) {
  return { work_id: id, run_id: id, kind: "shell", title, state: "running", revision: 1 };
}
