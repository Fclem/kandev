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
    next: "Reply with exactly: KANDEV-OMP-NEXT-PROMPT",
  },
};
