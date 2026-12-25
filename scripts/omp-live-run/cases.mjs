// The prompts for the live run. Each asks for one exact, harmless tool call.
//
// A command waits for a gate file in the task's repository and then prints its
// marker, so run.mjs decides when a job ends. Without the gate it ends by
// itself after four minutes, inside its own timeout.

const TIMEOUT = 300;
const gated = (gate, marker, end = "") =>
  `m=${marker}; for i in $(seq 240); do [ -e ${gate} ] && break; sleep 1; done; echo $m${end}`;

const RULES =
  "Make no other tool call, and do not wait for or check on background jobs. " +
  "When the call returns, reply with one short sentence and end your turn. " +
  "If a job result arrives later, reply with one short sentence.";
const ask = (tool, input, rules = RULES) =>
  `Call the ${tool} tool exactly once with exactly this JSON input: ${JSON.stringify(input)} ${rules}`;

const bash = (gate, marker, end) => ({ command: gated(gate, marker, end), timeout: TIMEOUT });
const childInput = bash("release-task", "KANDEV-OMP-CHILD");

const bashOk = bash("release-ok", "KANDEV-OMP-BASH-OK");
const bashFailed = bash("release-failed", "KANDEV-OMP-BASH-FAILED", "; exit 3");
const evalCell = {
  language: "py",
  title: "Kandev OMP eval cell",
  code:
    'import os, time\nfor _ in range(240):\n    if os.path.exists("release-eval"):\n        break\n' +
    '    time.sleep(1)\nprint("KANDEV-OMP-EVAL-OK")',
  timeout: TIMEOUT,
};
const taskBatch = {
  context: "A Kandev test. Follow the assignment literally.",
  tasks: [
    {
      agent: "kandev-background",
      name: "Background",
      task: ask("bash", childInput, "Then reply with only its output."),
      solutionSpace: "one fixed command",
    },
    {
      agent: "kandev-inline",
      name: "Inline",
      task: "Reply with exactly: KANDEV-OMP-INLINE",
      solutionSpace: "one fixed reply",
    },
  ],
};
const bashCancelled = bash("release-cancelled", "KANDEV-OMP-BASH-SURVIVED");

// The calls below are cancelled while their card is still open. The inline child
// waits for a reply that scripted-provider.py holds back, so its call stays open.
const bashOpen = bash("release-open-bash", "KANDEV-OMP-OPEN-BASH");
const openTask = (gate, marker) => ({
  context: "A Kandev test. Follow the assignment literally.",
  tasks: [
    {
      agent: "kandev-background",
      name: "Background",
      task: ask("bash", bash(gate, marker), "Then reply with only its output."),
      solutionSpace: "one fixed command",
    },
    {
      agent: "kandev-inline",
      name: "Inline",
      task: "Reply with exactly: KANDEV-OMP-INLINE-SLOW",
      solutionSpace: "one fixed reply",
    },
  ],
});
const bashBetween = bash("release-between", "KANDEV-OMP-BETWEEN");
const taskOpen = openTask("release-open-task", "KANDEV-OMP-OPEN-CHILD");
const taskTitled = openTask("release-open-titled", "KANDEV-OMP-OPEN-TITLED");
const INTENT = "Check two test agents"; // OMP's `i` argument becomes the call's title.
const next = "Reply with exactly: KANDEV-OMP-NEXT-PROMPT";

export const cases = {
  "bash-ok": {
    tool: "bash", input: bashOk, prompt: ask("bash", bashOk),
    gate: "release-ok", marker: "KANDEV-OMP-BASH-OK", state: "completed", kind: "shell",
  },
  "bash-failed": {
    tool: "bash", input: bashFailed, prompt: ask("bash", bashFailed),
    gate: "release-failed", marker: "KANDEV-OMP-BASH-FAILED", state: "failed", exitCode: 3, kind: "shell",
  },
  eval: {
    tool: "eval", input: evalCell, prompt: ask("eval", evalCell),
    gate: "release-eval", marker: "KANDEV-OMP-EVAL-OK", state: "completed", kind: "shell",
  },
  task: {
    tool: "task", input: taskBatch, prompt: ask("task", taskBatch),
    gate: "release-task", marker: "KANDEV-OMP-CHILD", inlineMarker: "KANDEV-OMP-INLINE",
    state: "completed", kind: "subagent",
  },
  cancel: {
    tool: "bash", input: bashCancelled, prompt: ask("bash", bashCancelled),
    gate: "release-cancelled", marker: "KANDEV-OMP-BASH-SURVIVED", state: "completed", kind: "shell",
    next,
  },
  // Observed with the scripted model only. `open` cases are never run live.
  // In this one the call has returned, and its job ends while no prompt is open.
  "open-between": {
    open: true, between: true, tool: "bash", input: bashBetween, prompt: ask("bash", bashBetween), gate: "release-between", next,
  },
  "open-bash": { open: true, tool: "bash", input: bashOpen, prompt: ask("bash", bashOpen), gate: "release-open-bash", next },
  "open-task": { open: true, tool: "task", input: taskOpen, prompt: ask("task", taskOpen), gate: "release-open-task", next },
  "open-titled": {
    open: true, tool: "task", input: taskTitled, intent: INTENT,
    prompt: ask("task", { i: INTENT, ...taskTitled }), gate: "release-open-titled", next,
  },
};
