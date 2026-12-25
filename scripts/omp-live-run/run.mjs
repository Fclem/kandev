// Drives the cases through the disposable Kandev instance's UI and records what
// OMP sent next to what Background Work showed.
//
// Usage: node run.mjs [case...]     (all judged cases, in one OMP session, by default)
//        node run.mjs open-CASE     (one cancelled call, observed only, scripted model only)
//
// It approves a tool call only when the input is exactly the case's input, and
// stops at the first case that does something else. It only observes OMP: the
// recording is Kandev's own message log.
import { cpSync, existsSync, mkdirSync, readFileSync, readdirSync, rmSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { createRequire } from "node:module";
import { join } from "node:path";
import { setTimeout as sleep } from "node:timers/promises";
import { cases } from "./cases.mjs";
import { asyncOf, inputDifferences, isFinal, readRaw } from "./frames.mjs";

const SPEND_STOP_USD = 2;
const MODEL = "anthropic/claude-sonnet-5-5";
const WINDOW_MS = 60_000; // OMP's foreground window for bash and eval.

const run = join(homedir(), ".cache/omp6131");
const mode = readFileSync(join(run, "mode"), "utf8").trim();
const home = join(run, "instance", readdirSync(join(run, "instance")).find((n) => n.startsWith("kandev-iso-")));
const repo = join(home, "verification");
const logs = join(home, "home/.kandev/logs/acp");
const web = "http://localhost:48429"; // The backend serves the production web app.
const api = "http://127.0.0.1:48429/api/v1";
const { chromium, devices, expect } = createRequire(join(run, "src/apps/web/package.json"))("@playwright/test");

const names = process.argv.slice(2).length ? process.argv.slice(2) : Object.keys(cases).filter((name) => !cases[name].open);
for (const name of names) if (!cases[name]) throw Error(`unknown case ${name}`);
const open = names.some((name) => cases[name].open);
if (open && (names.length > 1 || mode === "live")) throw Error("an open-card case runs alone and never live");
const out = join(run, "results", `${new Date().toISOString().replace(/[:.]/g, "-")}-${mode}`);
mkdirSync(out, { recursive: true, mode: 0o700 });

const record = { mode, webApp: "production build", started: Date.now(), cases: {}, stalls: [] };
const save = () => writeFileSync(join(out, "observations.json"), JSON.stringify(record, null, 2) + "\n");
const note = (text) => console.log(`${((Date.now() - record.started) / 1000).toFixed(1).padStart(7)} ${text}`);

async function call(method, path, body, headers) {
  const response = await fetch(api + path, {
    method,
    headers: { "content-type": "application/json", ...headers },
    body: body && JSON.stringify(body),
  });
  const text = await response.text();
  if (!response.ok) throw Error(`${method} ${path}: ${response.status} ${text}`);
  return JSON.parse(text);
}

async function until(what, timeout, probe) {
  const deadline = Date.now() + timeout;
  for (;;) {
    const value = await probe();
    if (value) return value;
    if (Date.now() > deadline) throw Error(`timed out: ${what}`);
    await sleep(250);
  }
}

const before = new Set(safeList(logs));
function safeList(dir) {
  try {
    return readdirSync(dir);
  } catch {
    return [];
  }
}
const logFile = (kind) => {
  const name = safeList(logs).find((n) => n.startsWith(`${kind}-acp-omp-acp-`) && !before.has(n));
  return name ? join(logs, name) : "";
};
const raw = () => readRaw(logFile("raw"));

let session;
const messages = async () => (await call("GET", `/task-sessions/${session}/messages?limit=100&sort=asc`)).messages;
const turns = async () => (await call("GET", `/task-sessions/${session}/turns`)).turns;
const endedPrompts = async () => (await turns()).filter((turn) => turn.completed_at).length;
const workloads = async () => (await call("GET", `/task-sessions/${session}/background-work`)).workloads;

const browser = await chromium.launch();
const contexts = [];
async function openPage(options) {
  const context = await browser.newContext(options);
  contexts.push(context);
  await context.addInitScript(() => localStorage.setItem("kandev.onboarding.completed", "true"));
  await context.addInitScript(reportStalls);
  const page = await context.newPage();
  const name = `page ${contexts.length}`;
  page.on("console", (message) => {
    if (!message.text().startsWith("[stall]")) return;
    const [, kind, from, ms] = message.text().split(" ");
    record.stalls.push({ page: name, kind, from: Number(from), ms: Number(ms) });
  });
  page.setDefaultTimeout(20_000);
  await page.goto(web, { timeout: 120_000 });
  return page;
}
/** In the page: reports when its timers, its frames or one script stop it for a second. */
function reportStalls() {
  const watch = (kind, next) => {
    let last = Date.now();
    const beat = () => {
      const gap = Date.now() - last;
      if (gap > 1_000) console.debug(`[stall] ${kind} ${last} ${gap}`);
      last = Date.now();
      next(beat);
    };
    next(beat);
  };
  watch("timer", (beat) => setTimeout(beat, 100));
  watch("frame", (beat) => requestAnimationFrame(beat));
  new PerformanceObserver((list) => {
    for (const { startTime, duration } of list.getEntries())
      if (duration > 1_000)
        console.debug(`[stall] script ${Math.round(performance.timeOrigin + startTime)} ${Math.round(duration)}`);
  }).observe({ type: "longtask" });
}
async function openTask(page, id) {
  await page.goto(`${web}/t/${id}`, { timeout: 120_000 });
  // A reload restores the last open tab, and Background Work hides the chat.
  await chatOf(page).or(overviewOf(page)).first().waitFor({ timeout: 60_000 });
}
const overviewOf = (page) => page.getByTestId("background-work-overview").filter({ visible: true });
const chatOf = (page) => page.locator("[data-testid='session-chat']:visible").first();

async function send(page, text, { queued }) {
  const editor = chatOf(page).locator(".tiptap.ProseMirror");
  if (queued)
    await expect(page.locator('[data-testid="chat-input-area"]:visible')).toHaveAttribute("data-input-mode", "queue");
  await expect(editor).toHaveAttribute("contenteditable", "true");
  await editor.click();
  await page.keyboard.insertText(text);
  await expect(editor).toContainText(text);
  await editor.press("Control+Enter");
}

/** Approves the pending call if its command is the expected one. */
async function approve(page, command) {
  const row = chatOf(page).getByTestId("permission-approve");
  await expect(row).toHaveCount(1, { timeout: 30_000 });
  const pending = (await messages()).filter((m) => m.type === "permission_request" && m.metadata?.status !== "approved");
  const request = pending.at(-1);
  const asked = request?.metadata?.action_details?.raw_input ?? {};
  if (command !== undefined && asked.command !== command) throw Error(`refused to approve: ${JSON.stringify(asked)}`);
  await row.click();
  await expect(row).toHaveCount(0);
}

/** What the open Background Work overview shows, one entry per row. */
async function rows(page) {
  const shown = [];
  for (const tab of ["active", "history"]) {
    const trigger = page.getByTestId(`background-work-tab-${tab}`).filter({ visible: true });
    await trigger.click();
    const cards = page.getByTestId(`background-work-panel-${tab}`).getByTestId(/^background-workload-card-/);
    for (const card of await cards.all())
      shown.push({
        tab,
        title: await card.getByTestId(/^background-workload-title-/).innerText(),
        state: await card.getByTestId(/^background-work-state-/).innerText(),
        text: (await card.innerText()).replace(/\s*\n\s*/g, " | "),
      });
  }
  return shown;
}

const isPhone = (page) => page.viewportSize().width < 768;

async function openBackgroundWork(page) {
  if (isPhone(page)) {
    await page.getByTestId("mobile-task-views-trigger").tap();
    await page.getByTestId("mobile-background-work-open").tap();
    await page.getByTestId("background-work-mobile-panel").waitFor();
  } else {
    await page.getByTestId("dockview-add-panel-btn").first().click();
    await page.getByTestId("add-panel-background-work").click();
    await page.getByTestId("background-work-overview").waitFor();
  }
}

/** Reads the list and, for one call, its row's detail, with a screenshot of each. */
async function look(entry, label, page, callId) {
  const deadline = Date.now() + 20_000;
  let seen, work, open;
  // A job can change lists between the read and the click, so a missing row is read again.
  for (;;) {
    seen = { at: Date.now(), label, workloads: await workloads(), rows: await rows(page) };
    work = seen.workloads.find((w) => w.source_call_id === callId);
    const tab = ["running", "waiting"].includes(work.state) ? "active" : "history";
    await page.getByTestId(`background-work-tab-${tab}`).filter({ visible: true }).click();
    open = page.getByTestId(`open-workload-${work.work_id}`).filter({ visible: true });
    try {
      await open.waitFor({ timeout: 2_000 });
      break;
    } catch (error) {
      if (Date.now() > deadline) throw error;
      note(`${entry.name} ${label}: no row in ${tab}, reading the state again`);
    }
  }
  await page.screenshot({ path: join(out, `${entry.name}-${label}-list.png`) });
  await open.click();
  const detail = isPhone(page)
    ? page.getByTestId("background-work-drawer-detail")
    : page.getByTestId(`background-work-detail-${work.work_id}`);
  await detail.waitFor();
  seen.detail = (await detail.innerText()).replace(/\s*\n\s*/g, " | ");
  // Shown only when Kandev stored a command. The title can hold the same text.
  const command = detail.getByTestId(`background-work-detail-command${isPhone(page) ? "" : "-preview"}`);
  seen.command = (await command.count()) ? await command.textContent() : null;
  await page.screenshot({ path: join(out, `${entry.name}-${label}-detail.png`) });
  if (isPhone(page)) await page.getByTestId("background-work-drawer-back").tap();
  else await page.locator(".dv-tab").filter({ hasText: "Background Work" }).first().click();
  return seen;
}

/**
 * Records what Kandev shows. A browser that stalls is reloaded and asked again.
 * It never ends the run, because the OMP session behind it costs money.
 */
async function observe(entry, label, page) {
  const errors = [];
  for (let attempt = 0; attempt < 3; attempt++) {
    try {
      if (attempt) {
        await openTask(page, record.task);
        if (!(await overviewOf(page).count())) await openBackgroundWork(page);
      }
      const seen = await look(entry, label, page, entry.callId);
      if (errors.length) seen.retried = errors;
      entry.observations.push(seen);
      note(`${entry.name} ${label}: ${seen.rows.map((r) => `[${r.title.slice(0, 40)} ${r.state}]`).join(" ")}`);
      return save();
    } catch (error) {
      errors.push(error.message);
      note(`${entry.name} ${label}: browser attempt ${attempt + 1} failed: ${error.message.split("\n")[0]}`);
      await page.screenshot({ path: join(out, `${entry.name}-${label}-failed-${attempt + 1}.png`) }).catch(() => {});
    }
  }
  entry.observations.push({ at: Date.now(), label, failed: errors, workloads: await workloads(), rows: [] });
  save();
}

/**
 * Records the launch's card in the chat: its stored state now, then a screenshot
 * once `ready` resolves. It judges nothing and never ends the run.
 */
async function lookAtCard(entry, label, page, ready) {
  const card = async () =>
    (await messages()).find((m) => m.type.startsWith("tool_") && m.metadata?.tool_call_id === entry.callId);
  const stored = await card();
  const seen = {
    at: Date.now(),
    label,
    status: stored?.metadata.status,
    updatedAt: stored?.updated_at,
    output: stored?.metadata.normalized?.shell_exec?.output,
    normalized: cases[entry.name].open ? stored?.metadata.normalized : undefined,
  };
  entry.cards.push(seen);
  try {
    await ready;
    const { tool, input, intent } = cases[entry.name];
    if (tool === "task") {
      const plain = stored?.metadata.normalized?.kind === "subagent_task";
      const card = plain
        ? chatOf(page).getByTestId("subagent-header")
        : chatOf(page).getByTestId("expandable-row").filter({ hasText: intent });
      const folded = chatOf(page).locator('[data-testid="activity-toggle"][aria-expanded="false"]');
      if (!plain && !(await card.count())) await folded.first().click();
      await card.scrollIntoViewIfNeeded({ timeout: 5_000 });
      const labels = await card.locator("span[aria-label]").evaluateAll((all) => all.map((e) => e.getAttribute("aria-label")));
      seen.shown = `${labels.join(", ") || "no status label"}: ${(await card.innerText()).replace(/\s*\n\s*/g, " | ")}`;
      seen.header = "";
      seen.shownAt = Date.now();
      await page.screenshot({ path: join(out, `${entry.name}-${label}-card.png`) });
      return;
    }
    const command = chatOf(page).getByTestId("tool-execute-command").filter({ hasText: input.command });
    // A finished group of calls is folded.
    for (const toggle of await chatOf(page).getByTestId("activity-toggle").all()) {
      if (await command.count()) break;
      if ((await toggle.getAttribute("aria-expanded")) === "false") await toggle.click();
    }
    await command.scrollIntoViewIfNeeded();
    const icon = command.locator("xpath=following-sibling::span[@aria-label]");
    seen.shown = (await icon.count()) ? await icon.getAttribute("aria-label") : "no status icon";
    seen.header = await chatOf(page).getByTestId("activity-toggle").first().innerText();
    seen.shownAt = Date.now();
    await page.screenshot({ path: join(out, `${entry.name}-${label}-card.png`) });
    seen.jobWhenShown = (await workloads()).find((w) => w.source_call_id === entry.callId)?.state;
  } catch (error) {
    seen.failed = error.message;
    await page.screenshot({ path: join(out, `${entry.name}-${label}-card-failed.png`) }).catch(() => {});
  } finally {
    note(`${entry.name} ${label} card: stored ${seen.status}, shown ${seen.shown ?? seen.failed.split("\n")[0]}`);
    save();
  }
}

/** Follows one launch until OMP reports the job as running. */
async function launch(entry, spec, chat, since) {
  const start = await until("the tool call", 90_000, () =>
    raw().find((f) => f.index >= since && f.update.sessionUpdate === "tool_call"),
  );
  entry.callId = start.update.toolCallId;
  const differences = inputDifferences(spec.input, start.update.rawInput);
  if (start.update.name !== spec.tool || differences.length)
    throw Error(`the model called ${start.update.name} with a different ${differences}`);
  await approve(chat, spec.input.command);
  const running = await until("a running job", WINDOW_MS + 30_000, () =>
    raw().find((f) => f.update.toolCallId === entry.callId && asyncOf(f)?.state === "running"),
  );
  note(`${entry.name} running after ${((running.ts - start.ts) / 1000).toFixed(1)} s, job ${asyncOf(running).jobId}`);
  await until("the Background Work row", 10_000, async () =>
    (await workloads()).find((w) => w.source_call_id === entry.callId && w.state === "running"),
  );
}

const release = (spec) => writeFileSync(join(repo, spec.gate), "");
const finalFrame = (entry) =>
  until("the final job report", 30_000, () =>
    raw().find((f) => f.update.toolCallId === entry.callId && isFinal(asyncOf(f)?.state)),
  );
const settledRow = (entry, state) =>
  until(`the ${state} row`, 15_000, async () =>
    (await workloads()).find((w) => w.source_call_id === entry.callId && w.state === state),
  );

/** OMP's own cost records in this sandbox home, children included. */
function boxCost() {
  const sessions = join(run, "box/home/.omp/agent/sessions");
  let total = 0;
  for (const file of safeRecursive(sessions))
    if (file.endsWith(".jsonl"))
      for (const line of readFileSync(join(sessions, file), "utf8").split("\n"))
        if (line.includes('"cost"')) total += JSON.parse(line).message?.usage?.cost?.total ?? 0;
  return total;
}
function safeRecursive(dir) {
  try {
    return readdirSync(dir, { recursive: true });
  } catch {
    return [];
  }
}

/** The cost of this mode's earlier runs. They count towards the same limit. */
function earlierCost() {
  let total = 0;
  for (const name of readdirSync(join(run, "results")).filter((n) => n.endsWith(`-${mode}`))) {
    const dir = join(run, "results", name);
    // Only the cleaned copy is kept of a live run that was shared.
    const file = [dir, join(dir, "clean")].map((d) => join(d, "observations.json")).find(existsSync);
    if (!file) continue; // It stopped before its first save and spent nothing.
    const { cost, costBefore } = JSON.parse(readFileSync(file, "utf8"));
    total += cost - costBefore || 0;
  }
  return total;
}
const costBefore = boxCost();
const spentEarlier = earlierCost();
const spent = () => spentEarlier + boxCost() - costBefore;

async function runCase(name, pages, context) {
  const spec = cases[name];
  const entry = { name, observations: [], cards: [], sent: Date.now() };
  record.cases[name] = entry;
  const ends = context.queued ? context.endsWhenQueued : await endedPrompts();
  entry.prompt = ends + 1;
  if (!context.first && !context.queued) await send(pages.chat, spec.prompt, { queued: false });
  await launch(entry, spec, pages.chat, context.since);

  await observe(entry, "running", pages.work);
  await pages.chat.screenshot({ path: join(out, `${name}-running-chat.png`) });
  if (context.phone === name) await observe(entry, "running-phone", pages.phone);

  // The next case's prompt goes in while this job still holds the turn.
  const next = context.queueNext && cases[context.queueNext];
  if (next) {
    await send(pages.chat, next.prompt, { queued: true });
    await expect(chatOf(pages.chat).getByTestId("queue-chip")).toBeVisible();
    await sleep(5_000);
    entry.queue = { waited: (await endedPrompts()) === ends, launches: raw().filter((f) => f.update.sessionUpdate === "tool_call").length };
    await pages.chat.screenshot({ path: join(out, `${name}-queued-chat.png`) });
    context.queued = true;
    context.endsWhenQueued = ends + 1;
    note(`${name} queued the next prompt; turn still open: ${entry.queue.waited}`);
  } else context.queued = false;

  if (spec.next) await cancelAndContinue(entry, spec, pages, ends);
  else {
    context.since = raw().length;
    release(spec);
    await finalFrame(entry);
    entry.openAtFinal = (await endedPrompts()) === ends;
    await until("the end of the prompt", 60_000, async () => (await endedPrompts()) > ends);
  }
  await settledRow(entry, spec.state);
  await observe(entry, "settled", pages.work);
  if (spec.next) await lookAtCard(entry, "settled", pages.chat);
  if (context.phone === name) await observe(entry, "settled-phone", pages.phone);
  if (!context.queued) await pages.chat.screenshot({ path: join(out, `${name}-settled-chat.png`) });
  entry.cost = boxCost() - costBefore;
  note(`${name} done; this run has cost USD ${entry.cost.toFixed(4)}, all ${mode} runs USD ${spent().toFixed(4)}`);
}

/** Cancels one call while its card is open. It records what happens and judges nothing. */
async function runOpenCase(name, pages) {
  const spec = cases[name];
  const entry = { name, observations: [], cards: [], work: [], sent: Date.now() };
  record.cases[name] = entry;
  const look = async (label, ready) => {
    entry.work.push({ at: Date.now(), label, workloads: await workloads() });
    await lookAtCard(entry, label, pages.chat, ready);
  };
  const tried = (promise) => promise.then(() => Date.now(), (error) => error.message);

  const start = await until("the tool call", 90_000, () => raw().find((f) => f.update.sessionUpdate === "tool_call"));
  entry.callId = start.update.toolCallId;
  entry.title = start.update.title;
  const { i, ...input } = start.update.rawInput;
  entry.intentInInput = i;
  const differences = inputDifferences(spec.input, input);
  if (start.update.name !== spec.tool || differences.length)
    throw Error(`the model called ${start.update.name} with a different ${differences}`);
  await approve(pages.chat, spec.input.command);
  if (spec.between)
    await until("the returned call", WINDOW_MS + 30_000, () => raw().some((f) => f.update.toolCallId === entry.callId && f.update.status === "completed"));
  else await sleep(10_000); // Inside the 60 s in which OMP keeps the call in the foreground.
  await look("before-cancel");
  entry.returnedBefore = raw().some((f) => f.update.toolCallId === entry.callId && ["completed", "failed"].includes(f.update.status));

  // Every stored state of the card in the seconds around the cancel.
  entry.states = [];
  const polled = (async () => {
    for (const end = Date.now() + 4_000; Date.now() < end; await sleep(20)) {
      const card = (await messages()).find((m) => m.type.startsWith("tool_") && m.metadata?.tool_call_id === entry.callId);
      if (card?.metadata.status !== entry.states.at(-1)?.status) entry.states.push({ at: Date.now(), status: card?.metadata.status });
    }
  })();
  entry.cancelledAt = Date.now();
  const click = pages.chat.getByTestId("cancel-agent-button").click();
  const ended = until("the cancelled prompt", 30_000, async () => (await endedPrompts()) > 0);
  entry.promptEnded = await tried(ended);
  await look("cancelled", click);
  await polled;
  await sleep(12_000); // Past the time after which an unconfirmed job is unknown.
  await look("later");
  if (spec.between) {
    release(spec);
    await sleep(5_000);
    await look("job-ended");
  }

  await send(pages.chat, spec.next, { queued: false });
  entry.nextSent = Date.now();
  entry.nextReplied = await tried(until("the reply to the next prompt", 60_000, async () =>
    (await messages()).some((m) => m.author_type === "agent" && m.content.includes("KANDEV-OMP-NEXT-PROMPT")),
  ));
  await sleep(3_000);
  await look("next-prompt");
  entry.nextOpenAfterReply = (await endedPrompts()) === 1;
  release(spec);
  entry.nextEnded = await tried(until("the end of the next prompt", 90_000, async () => (await endedPrompts()) > 1));
  await sleep(10_000);
  await look("end");
  await openTask(pages.chat, record.task);
  await look("reloaded");
  await pages.chat.screenshot({ path: join(out, `${name}-reloaded-chat.png`) });
  await openTask(pages.work, record.task);
  if (!(await overviewOf(pages.work).count())) await openBackgroundWork(pages.work);
  entry.rows = await rows(pages.work);
  await pages.work.screenshot({ path: join(out, `${name}-reloaded-list.png`) });
}

async function cancelAndContinue(entry, spec, pages, ends) {
  // The job is shown as running for only 10 s more. The look and the clock follow
  // Kandev's own state, because a slow browser can return from the click late.
  await lookAtCard(entry, "before-cancel", pages.chat);
  const click = pages.chat.getByTestId("cancel-agent-button").click();
  const ended = until("the cancelled prompt", 30_000, async () => (await endedPrompts()) > ends);
  const afterCancel = async () => {
    await ended;
    const unknown = settledRow(entry, "unknown").then(() => (entry.unknownAt = Date.now()));
    await Promise.all([observe(entry, "cancelled", pages.work), unknown]);
  };
  await Promise.all([click, afterCancel(), ended.then(() => lookAtCard(entry, "cancelled", pages.chat, click))]);
  await observe(entry, "unknown", pages.work);
  await lookAtCard(entry, "unknown", pages.chat);
  await send(pages.chat, spec.next, { queued: false });
  await until("the reply to the next prompt", 60_000, async () =>
    (await messages()).some((m) => m.author_type === "agent" && m.content.includes("KANDEV-OMP-NEXT-PROMPT")),
  );
  await sleep(3_000);
  entry.openAfterReply = (await endedPrompts()) === ends + 1;
  note(`${entry.name} next prompt open after its reply: ${entry.openAfterReply}`);
  await observe(entry, "next-prompt", pages.work);
  release(spec);
  await finalFrame(entry);
  entry.openAtFinal = (await endedPrompts()) === ends + 1;
  await until("the end of the next prompt", 60_000, async () => (await endedPrompts()) > ends + 1);
}

try {
  if (mode === "live" && spent() >= SPEND_STOP_USD) throw Error("the spending limit for the run is reached");
  const { workspaces } = await call("GET", "/workspaces");
  const workspace = workspaces[0].id;
  const { agents } = await call("GET", "/agents");
  const { executors } = await call("GET", "/executors");
  const { repositories } = await call("GET", `/workspaces/${workspace}/repositories`);
  const { workflows } = await call("GET", `/workspaces/${workspace}/workflows`);
  // Kandev's own profile has no model, because its model probe gets no login.
  const omp = agents.find((a) => a.name === "omp-acp");
  // Settings changes need the token that the web app reads from its boot payload.
  const { interimSettingsInterlockToken: token } = await call("GET", "/app-state?path=%2Fsettings%2Fagents");
  const profile = await call("POST", `/agents/${omp.id}/profiles`, { name: "OMP live run", model: MODEL }, {
    "X-Kandev-Interim-Settings-Interlock": token,
  });
  const desktop = { viewport: { width: 1440, height: 900 } };
  const pages = {
    chat: await openPage(desktop),
    work: await openPage(desktop),
    phone: await openPage(devices["Pixel 5"]),
  };
  for (const spec of Object.values(cases)) rmSync(join(repo, spec.gate), { force: true });
  const task = await call("POST", "/tasks", {
    workspace_id: workspace,
    workflow_id: workflows[0].id,
    title: "OMP background jobs",
    description: cases[names[0]].prompt,
    start_agent: true,
    agent_profile_id: profile.id,
    executor_profile_id: executors.find((e) => e.type === "local").profiles[0].id,
    repositories: [{ repository_id: repositories[0].id, base_branch: "main" }],
  });
  session = await until("the session", 30_000, async () => (await call("GET", `/tasks/${task.id}/sessions`)).sessions[0]?.id);
  Object.assign(record, { task: task.id, session });
  await Promise.all(Object.values(pages).map((page) => openTask(page, task.id)));
  await openBackgroundWork(pages.work);
  await openBackgroundWork(pages.phone);

  if (open) await runOpenCase(names[0], pages);
  const context = { first: true, queued: false, since: 0, phone: names.includes("bash-failed") ? "bash-failed" : names[0] };
  for (const [index, name] of (open ? [] : names).entries()) {
    if (mode === "live" && spent() >= SPEND_STOP_USD) throw Error("the spending limit for the run is reached");
    context.queueNext = index === 0 && names.length > 1 ? names[1] : undefined;
    const last = raw().length;
    if (!context.queued && !context.first) context.since = last;
    await runCase(name, pages, context);
    context.first = false;
  }
  // All finished jobs again, as Kandev stored them.
  if (!open) await openTask(pages.work, task.id);
  for (const name of open ? [] : names) await observe(record.cases[name], "reloaded", pages.work);
  record.ok = true;
} catch (error) {
  record.error = error.message;
  note(`stopped: ${error.message}`);
  for (const [index, context] of contexts.entries())
    for (const page of context.pages()) await page.screenshot({ path: join(out, `stopped-${index}.png`) }).catch(() => {});
  process.exitCode = 1;
} finally {
  record.finished = Date.now();
  Object.assign(record, { cost: boxCost(), costBefore });
  if (session) {
    record.messages = await messages();
    record.workloads = await workloads();
    record.turns = await turns();
  }
  save();
  await sleep(2_500); // Kandev flushes its message log every two seconds.
  for (const kind of ["raw", "normalized"]) if (logFile(kind)) cpSync(logFile(kind), join(out, `${kind}.jsonl`));
  await browser.close();
  console.log(out);
}
