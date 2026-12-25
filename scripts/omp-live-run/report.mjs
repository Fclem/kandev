// Judges one run from the recorded messages, in order, and writes a cleaned
// copy that is safe to share.
//
// Usage: node report.mjs RESULT_DIRECTORY
//
// A check that does not hold is printed as a failure. Nothing is counted as
// proof unless OMP itself reported the job as running and later as final.
import { mkdirSync, readFileSync, readdirSync, writeFileSync } from "node:fs";
import { homedir, hostname } from "node:os";
import { join } from "node:path";
import { cases } from "./cases.mjs";
import { asyncOf, describe, inputDifferences, isFinal, outputText, readRaw } from "./frames.mjs";

const dir = process.argv[2];
const record = JSON.parse(readFileSync(join(dir, "observations.json"), "utf8"));
const frames = readRaw(join(dir, "raw.jsonl"));
const users = record.messages.filter((m) => m.author_type === "user" && m.type === "message");
const turnOf = Object.fromEntries(record.turns.map((turn, index) => [turn.id, { ...turn, number: index + 1 }]));
const stamp = (time) => Date.parse(time);
const rel = (time) => `${((time - frames[0].ts) / 1000).toFixed(1)} s`;

const prompts = Object.keys(record.cases).flatMap((name) => [cases[name].prompt, ...(cases[name].next ? [cases[name].next] : [])]);
const summaries = frames.filter((f) => f.update.sessionUpdate === "user_message_chunk");
const lines = [];
let failures = 0;

function judge(name) {
  const spec = cases[name];
  const seen = record.cases[name];
  const check = (text, ok, detail = "") => {
    if (!ok) failures++;
    lines.push(`${ok ? "PASS" : "FAIL"} ${text}${detail ? `: ${detail}` : ""}`);
  };
  lines.push(`\n## ${name}`);
  const own = frames.filter((f) => f.update.toolCallId === seen.callId);
  const start = own.find((f) => f.update.sessionUpdate === "tool_call");
  if (!start) return check("OMP made the call", false);
  const reports = own.filter(asyncOf);
  const running = reports.find((f) => asyncOf(f).state === "running");
  const finals = reports.filter((f) => isFinal(asyncOf(f).state));
  const final = finals[0];
  const show = (frame) => frame && lines.push(`     ${rel(frame.ts)} ${describe(frame)}`);
  [start, running, final].forEach(show);

  check("the call is the exact call of the case", inputDifferences(spec.input, start.update.rawInput).length === 0);
  if (!running || !final) return check("OMP reported the job as running and then as final", false);
  const accepted = own.find((f) => f.index > start.index);
  if (spec.tool !== "task")
    check("the call left the foreground after its window", running.ts - accepted.ts > 55_000, rel(running.ts - accepted.ts + frames[0].ts));
  const returned = reports.find((f) => asyncOf(f).state === "running" && f.update.status === "completed");
  check("the call returned while its job ran", returned && returned.index < final.index);
  check("the job ended once, after it was running", finals.length === 1 && final.index > running.index);
  check(`the job ended as ${spec.state}`, asyncOf(final).state === spec.state);
  if (spec.tool !== "task") check("the final report holds the marker", outputText(final).includes(spec.marker), JSON.stringify(outputText(final)));
  if (spec.exitCode) check(`the final report holds exit code ${spec.exitCode}`, final.update.rawOutput.details.exitCode === spec.exitCode);
  if (spec.inlineMarker) {
    const results = returned?.update.rawOutput.details.results ?? [];
    check("the call returned the inline child's result", results.length === 1 && results[0].output.includes(spec.inlineMarker));
    const child = final.update.rawOutput.details.progress?.find((p) => p.agent === "kandev-background");
    check("the background child finished with its marker", child?.status === "completed" && JSON.stringify(child.recentOutput).includes(spec.marker), JSON.stringify(child?.recentOutput));
  }

  // Which prompt each part belongs to.
  const turn = turnOf[users.find((m) => m.content === spec.prompt)?.turn_id];
  const launchedIn = turnOf[record.workloads.find((w) => w.source_call_id === seen.callId)?.origin_turn_id];
  check("the row belongs to the prompt that made the call", turn && launchedIn?.id === turn.id);
  const finalTurn = spec.next ? turnOf[users.find((m) => m.content === spec.next)?.turn_id] : turn;
  const inside = (time, t) => t && time >= stamp(t.started_at) && time <= stamp(t.completed_at);
  check(spec.next ? "the job ended during the next prompt" : "the job ended while its own prompt was open", inside(final.ts, finalTurn));
  const note = summaries.find((f) => f.index > final.index);
  const wake = frames.find((f) => f.index > (note ?? final).index && f.update.sessionUpdate === "agent_message_chunk");
  show(note);
  show(wake);
  if (spec.next) check("the first prompt was cancelled before the job ended", stamp(turn.completed_at) < final.ts);
  else {
    check("OMP woke the agent in the original prompt", inside(wake?.ts, turn));
    const replies = record.messages.filter((m) => m.author_type === "agent" && m.type === "message" && m.turn_id === turn.id);
    check("Kandev kept the wake reply in the original turn", replies.length >= 2 && stamp(replies.at(-1).created_at) >= final.ts - 1_000, `${replies.length} replies`);
  }

  // What Kandev showed.
  const at = (label) => seen.observations.find((o) => o.label === label);
  const row = (o) => o?.workloads.filter((w) => w.source_call_id === seen.callId) ?? [];
  const label = { completed: "Completed", failed: "Failed" }[spec.state];
  for (const [when, state, text] of [
    ["running", "running", "Running"],
    ...(at("running-phone") ? [["running-phone", "running", "Running"]] : []),
    ...(spec.next ? [["cancelled", "running", "Running"], ["unknown", "unknown", "Unknown"]] : []),
    ["settled", spec.state, label],
    ...(at("settled-phone") ? [["settled-phone", spec.state, label]] : []),
    ["reloaded", spec.state, label],
  ]) {
    const o = at(when);
    const work = row(o);
    const shown = o?.rows.filter((r) => r.title === work[0]?.title && r.state === text) ?? [];
    check(`Background Work, ${when}: one row, ${text}`, work.length === 1 && work[0].state === state && shown.length === 1, shown[0]?.text);
  }
  const settled = row(at("settled"))[0];
  check("the row's kind", settled?.kind === spec.kind, settled?.kind);
  if (spec.tool === "bash")
    for (const when of ["running", "settled", ...(at("settled-phone") ? ["settled-phone"] : []), "reloaded"])
      check(`the full command is stored and shown, ${when}`, row(at(when))[0]?.command === spec.input.command && at(when).command === spec.input.command, String(at(when)?.command));
  if (spec.tool !== "task") check("the detail shows the output", (at("settled")?.detail ?? "").includes(spec.marker));
  check("the exit code", (settled?.exit_code ?? undefined) === spec.exitCode, String(settled?.exit_code));
  if (spec.exitCode) check("the detail shows the exit code", (at("settled")?.detail ?? "").includes(`Exit ${spec.exitCode}`));
  if (seen.queue) {
    const queued = users.find((m) => m.turn_id !== turn.id && prompts.indexOf(m.content) === prompts.indexOf(spec.prompt) + 1);
    check("the queued message waited for the turn to end", seen.queue.waited && seen.queue.launches === 1 && stamp(turnOf[queued?.turn_id]?.started_at) >= stamp(turn.completed_at));
  }
  if (spec.next) {
    const { unknownAt } = seen;
    const quiet = frames.findLast((f) => f.ts < unknownAt);
    lines.push(`     stored as unknown ${((unknownAt - quiet.ts) / 1000).toFixed(1)} s after OMP's last message for the cancelled prompt`);
    const again = reports.find((f) => f.ts > unknownAt && asyncOf(f).state === "running");
    show(again);
    check("OMP reported the job as running again in the next prompt", inside(again?.ts, finalTurn));
    check("the row returned to Running in the next prompt", row(at("next-prompt"))[0]?.state === "running");
    lines.push(`     the next prompt stayed open after its reply: ${seen.openAfterReply}`);
    // Observed only. A card's state is not evidence of the job's state.
    for (const card of seen.cards ?? [])
      lines.push(
        `     launch card, ${card.label}: stored ${card.status} at ${rel(card.at)} (last changed ${card.updatedAt}), ` +
          (card.failed ? `not captured: ${card.failed.split("\n")[0]}` : `shown "${card.shown}" under "${card.header.replace(/\s*\n\s*/g, " | ")}" while the job was ${card.jobWhenShown}`),
      );
  }
}

/** What happened to one cancelled call of an `open` case. Nothing is judged. */
function describeOpen(name) {
  const seen = record.cases[name];
  const clock = (time) => (typeof time === "number" ? rel(time) : `did not happen (${time})`);
  lines.push(`\n## ${name}, observed only`);
  lines.push(`the call's title: ${JSON.stringify(seen.title)}; intent left in its input: ${JSON.stringify(seen.intentInInput)}`);
  lines.push(`the call had returned before the cancel: ${seen.returnedBefore}`);
  lines.push(`cancelled at ${clock(seen.cancelledAt)}; Kandev ended the prompt at ${clock(seen.promptEnded)}`);
  lines.push("the call's messages, and everything OMP sent from the cancel until the next prompt:");
  let previous;
  for (const f of frames) {
    if (f.update.toolCallId !== seen.callId && !(f.ts >= seen.cancelledAt && f.ts < seen.nextSent)) continue;
    const text = describe(f);
    if (text === previous) continue;
    previous = text;
    lines.push(`  ${rel(f.ts).padStart(8)}${f.ts >= seen.cancelledAt ? " after" : ""} ${text}${f.update.status === "failed" ? ` ${JSON.stringify(outputText(f))}` : ""}`);
  }
  lines.push("the card:");
  if (seen.states) lines.push(`  stored states around the cancel: ${seen.states.map((s) => `${s.status} ${rel(s.at)}`).join(", ")}`);
  for (const card of seen.cards)
    lines.push(`  ${clock(card.at)} ${card.label}: stored ${card.status} as ${card.normalized?.kind} (last changed ${rel(stamp(card.updatedAt))}), ${card.failed ? `not captured: ${card.failed.split("\n")[0]}` : `shown "${card.shown}"`}`);
  lines.push("the job rows:");
  for (const { label, workloads } of seen.work)
    lines.push(`  ${label}: ${workloads.map((w) => `${w.kind} ${w.state}${w.source_call_id === seen.callId ? "" : " of another call"}`).join(", ") || "none"}`);
  lines.push(`the next prompt: sent ${clock(seen.nextSent)}, answered ${clock(seen.nextReplied)}, open after the answer: ${seen.nextOpenAfterReply}, ended ${clock(seen.nextEnded)}`);
}

lines.push(`# ${record.mode} run ${dir.split("/").at(-1)}${record.error ? `, stopped: ${record.error}` : ""}`);
if (record.mode !== "live") lines.push("The model was scripted-provider.py. This is a rehearsal, not proof of a live run.");
lines.push(`Web app: ${record.webApp ?? "not recorded; the development build before 2026-12-25"}.`);
const open = Object.keys(record.cases).some((name) => cases[name].open);
for (const name of Object.keys(record.cases)) (open ? describeOpen : judge)(name);
lines.push("\n## Session");
const check = (text, ok, detail) => {
  if (!ok) failures++;
  lines.push(`${ok ? "PASS" : "FAIL"} ${text}: ${detail}`);
};
check("the only user messages are the prompts", users.length === prompts.length && users.every((m) => prompts.includes(m.content)), `${users.length} of ${prompts.length}`);
const leaked = record.messages.filter((m) => m.type === "message" && summaries.some((s) => m.content.includes(s.update.content.text)));
check("OMP's job summaries are not messages in Kandev", (open || summaries.length > 0) && !leaked.length, `${summaries.length} sent, ${leaked.length} shown`);
if (!open) check("one row for each launched job", record.workloads.length === Object.keys(record.cases).length, `${record.workloads.length} rows`);
const usage = frames.findLast((f) => f.update.sessionUpdate === "usage_update");
lines.push(`     cost USD ${(record.cost - record.costBefore).toFixed(4)}; the session's last usage update says USD ${usage?.update.cost.amount.toFixed(4)}`);

// Every message in order, with repeats folded.
const timeline = [];
let previous, repeats = 0;
for (const frame of frames) {
  const text = describe(frame);
  if (text === previous) {
    repeats++;
    continue;
  }
  if (repeats) timeline.push(`          (${repeats} more like it)`);
  timeline.push(`${rel(frame.ts).padStart(9)} ${text}`);
  previous = text;
  repeats = 0;
}

// The cleaned copy. Only the listed substitutions are made.
const clean = join(dir, "clean");
mkdirSync(clean, { recursive: true });
const substitutions = [
  [new RegExp(`${homedir()}/\\.cache/omp6131/instance/kandev-iso-\\d+-\\w+/verification`, "g"), "/workspace"],
  [new RegExp(`${homedir()}/\\.cache/omp6131/instance/kandev-iso-\\d+-\\w+`, "g"), "/kandev"],
  [new RegExp(`-${homedir().replaceAll("/", "-")}-\\.cache-omp6131-instance-kandev-iso-\\d+-\\w+-verification--`, "g"), "--workspace--"],
  [new RegExp(homedir(), "g"), "/home/user"],
];
const account = homedir().split("/").at(-1);
const removed = {};
for (const name of ["raw.jsonl", "normalized.jsonl", "observations.json"]) {
  let text = readFileSync(join(dir, name), "utf8");
  for (const [pattern, value] of substitutions)
    text = text.replace(pattern, () => ((removed[value] = (removed[value] ?? 0) + 1), value));
  if (new RegExp(`\\b${account}\\b`, "i").test(text)) throw Error(`${name} still names the account; nothing was written`);
  if (text.toLowerCase().includes(hostname().toLowerCase())) throw Error(`${name} names the host; nothing was written`);
  if (/sk-ant-|Bearer /.test(text)) throw Error(`${name} looks like it holds a credential; nothing was written`);
  if (/[\w.+-]+@[\w-]+\.\w+|organi[sz]ation|account_?(uu)?id/i.test(text)) throw Error(`${name} may hold account details; nothing was written`);
  writeFileSync(join(clean, name), text);
}
writeFileSync(join(clean, "timeline.txt"), timeline.join("\n") + "\n");
lines.push(`     cleaned copy in clean/, replaced ${JSON.stringify(removed)}`);
lines.push(`     screenshots: ${readdirSync(dir).filter((n) => n.endsWith(".png")).length}`);
lines.push(`\n${failures ? `${failures} checks failed` : "all checks passed"}`);
writeFileSync(join(dir, "report.txt"), lines.join("\n") + "\n");
console.log(lines.join("\n"));
process.exitCode = failures ? 1 : 0;
