import type { Locator, Page } from "@playwright/test";
import { expect, type SeedData } from "../../fixtures/test-base";
import type { ApiClient } from "../../helpers/api-client";
import { firstSessionId } from "../../helpers/session";
import { SessionPage } from "../../pages/session-page";

export async function expectBackgroundWorkRecoversFromFirstOpenOutage(
  page: Page,
  api: ApiClient,
  seed: SeedData,
  open: (page: Page) => Promise<Locator>,
) {
  const task = await api.createTaskWithAgent(
    seed.workspaceId,
    "Background work during WS outage",
    seed.agentProfileId,
    {
      repository_ids: [seed.repositoryId],
      workflow_id: seed.workflowId,
      workflow_step_id: seed.startStepId,
    },
  );
  const sessionId = await firstSessionId(api, task.id);
  await api.recordBackgroundWorkload(sessionId, {
    work_id: "outage-job",
    run_id: "outage-job",
    kind: "shell",
    title: "Job recovered on reconnect",
    state: "running",
    revision: 1,
  });

  let online = false;
  await page.routeWebSocket(/\/ws(?:\?|$)/, async (socket) => {
    if (online) {
      socket.connectToServer();
    } else {
      await socket.close({ code: 1013, reason: "Test outage" });
    }
  });
  await page.goto(`/t/${task.id}`);
  await new SessionPage(page).waitForLoad();
  const overview = await open(page);
  const error = overview.getByRole("alert");
  await expect(error).toContainText("Could not load background work.");
  await expect(overview.getByRole("status")).toHaveCount(0);
  const retry = error.getByTestId("background-work-retry");
  await expect(retry).toBeVisible();
  if ((page.viewportSize()?.width ?? 0) < 640) {
    expect((await retry.boundingBox())?.height).toBeGreaterThanOrEqual(44);
  }

  online = true;
  await retry.click();
  await expect(overview.getByTestId("background-workload-card-outage-job")).toContainText(
    "Job recovered on reconnect",
    { timeout: 20_000 },
  );
  await expect(error).toHaveCount(0);
}
