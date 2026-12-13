// Capture-only OMP extension for the OMP background-work fixtures.
//
// Load it with `omp acp -e /opt/capture/kandev-capture.ts`. It never runs in
// Kandev. It reads the fixture's guard from the steps file named by
// KANDEV_CAPTURE_STEPS and writes records into the guard's capture
// directory, which is outside the agent workspace:
//
// - approval-mode.<mode>: effective tools.approvalMode at session start.
// - pause.json: the pause-tagged agent_end (awaitingAsyncWork) that OMP
//   19.0.0 emits at the async-work wait. This is the yield barrier.
// - async-result-idle-<jobId>: the job's async-result message is in session
//   context while no run is open.
// - first-request-has-<jobId> / first-request-lacks-<jobId>: whether the
//   first model request of the next run already holds that result.
// - delivery-<jobId>-<n>: the n-th distinct async-result message for the job
//   seen in model context.
// - task-return (the bare tool call ID), then wait for task-return-gate: the exact task call's
//   tool_result is held until the harness releases it, and the result is
//   returned with details.kandevCaptureReturn = true.
// - hook-timeout: a held hook gave up before OMP's 30 s handler limit. The
//   steps file lists it in invalid_if_files.
//
// The tool_call guard blocks every eval, task, or write call whose input is
// not exactly one of the fixture's allowed inputs, and every tool call whose
// input references the capture directory except the fixture's exact launch
// input. A guard error blocks the call (OMP fails closed).
import * as fs from "node:fs";
import * as path from "node:path";
import type { ExtensionAPI } from "@oh-my-pi/pi-coding-agent";
import { lookup } from "@oh-my-pi/pi-coding-agent/config/registry";

type ToolInput = { tool: string; input: Record<string, unknown> };
type Guard = {
	capture_dir: string;
	allow: ToolInput[];
	capture_dir_launch: ToolInput[];
	task_return_gate?: { tool_call_input: Record<string, unknown> };
};

const GUARDED_TOOLS = new Set(["eval", "task", "write"]);
// Held well under OMP's 30 s extension handler timeout.
const GATE_LIMIT_MS = 20_000;

function isRecord(value: unknown): value is Record<string, unknown> {
	return typeof value === "object" && value !== null && !Array.isArray(value);
}

// canonical renders JSON with sorted keys so inputs compare exactly.
function canonical(value: unknown): string {
	if (Array.isArray(value)) return `[${value.map(canonical).join(",")}]`;
	if (isRecord(value)) {
		const entries = Object.entries(value)
			.filter(([, v]) => v !== undefined)
			.sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0));
		return `{${entries.map(([k, v]) => `${JSON.stringify(k)}:${canonical(v)}`).join(",")}}`;
	}
	return JSON.stringify(value);
}

function loadGuard(): Guard {
	const stepsPath = process.env.KANDEV_CAPTURE_STEPS;
	if (!stepsPath) throw new Error("KANDEV_CAPTURE_STEPS is not set");
	const steps: unknown = JSON.parse(fs.readFileSync(stepsPath, "utf8"));
	const settings = isRecord(steps) ? steps.settings : undefined;
	const guard = isRecord(settings) ? settings.guard : undefined;
	if (!isRecord(guard) || typeof guard.capture_dir !== "string") {
		throw new Error("steps settings.guard.capture_dir is missing");
	}
	// The steps file is validated by acpdbg before the capture starts.
	return { allow: [], capture_dir_launch: [], ...(guard as unknown as Guard) };
}

// asyncResultJobIds reads job IDs from an async-result custom message or
// session entry, whose details carry either `jobs[]` or a single job.
function asyncResultJobIds(message: unknown): string[] {
	if (!isRecord(message) || message.customType !== "async-result" || !isRecord(message.details)) return [];
	const details = message.details;
	const jobs = Array.isArray(details.jobs) && details.jobs.length > 0 ? details.jobs : [details];
	return jobs.flatMap(job => (isRecord(job) && typeof job.jobId === "string" ? [job.jobId] : []));
}

export default function kandevCapture(pi: ExtensionAPI) {
	const guard = loadGuard();
	const dir = guard.capture_dir;
	const record = (name: string, content: unknown = {}) =>
		fs.writeFileSync(path.join(dir, name), JSON.stringify(content));
	const matches = (list: ToolInput[], tool: string, input: unknown) =>
		list.some(entry => entry.tool === tool && canonical(entry.input) === canonical(input));

	let runOpen = false;
	let awaitingFirstRequest = false;
	const idleRecorded = new Set<string>();
	const deliveries = new Map<string, Set<string>>();
	let gatedTaskCallId: string | undefined;
	let taskReturnRecorded = false;

	pi.on("session_start", async (_event, ctx) => {
		const mode = lookup("tools.approvalMode")?.get(pi.pi.settings);
		record(`approval-mode.${String(mode)}`, { mode });
		ctx.setInterval(() => {
			if (runOpen) return;
			for (const entry of ctx.sessionManager.getEntries()) {
				if (!isRecord(entry) || entry.type !== "custom_message") continue;
				for (const jobId of asyncResultJobIds(entry)) {
					if (idleRecorded.has(jobId)) continue;
					idleRecorded.add(jobId);
					record(`async-result-idle-${jobId}`);
				}
			}
		}, 100);
	});

	pi.on("tool_call", async event => {
		const input: unknown = event.input;
		if (JSON.stringify(input ?? {}).includes(dir) && !matches(guard.capture_dir_launch, event.toolName, input)) {
			return { block: true, reason: "capture guard: the capture directory is not readable" };
		}
		if (GUARDED_TOOLS.has(event.toolName) && !matches(guard.allow, event.toolName, input)) {
			return { block: true, reason: `capture guard: ${event.toolName} input is not the fixture's input` };
		}
		if (event.toolName === "task" && guard.task_return_gate) {
			if (gatedTaskCallId !== undefined || !event.toolCallId ||
				canonical(input) !== canonical(guard.task_return_gate.tool_call_input)) {
				return { block: true, reason: "capture guard: expected only one gated task invocation" };
			}
			gatedTaskCallId = event.toolCallId;
		}
	});

	pi.on("tool_result", async event => {
		if (event.toolName !== "task" || gatedTaskCallId === undefined ||
			event.toolCallId !== gatedTaskCallId || taskReturnRecorded) return;
		taskReturnRecorded = true;
		const file = path.join(dir, "task-return");
		fs.writeFileSync(`${file}.pending`, gatedTaskCallId);
		fs.renameSync(`${file}.pending`, file);
		const deadline = Date.now() + GATE_LIMIT_MS;
		while (!fs.existsSync(path.join(dir, "task-return-gate"))) {
			if (Date.now() > deadline) {
				record("hook-timeout", { hook: "tool_result", toolCallId: event.toolCallId });
				return;
			}
			await Bun.sleep(50);
		}
		const details = { ...(isRecord(event.details) ? event.details : {}), kandevCaptureReturn: true };
		return { content: event.content, details };
	});

	pi.on("agent_start", async () => {
		runOpen = true;
		awaitingFirstRequest = true;
	});

	pi.on("agent_end", async event => {
		const tags: unknown = event;
		const willContinue = isRecord(tags) && tags.willContinue === true;
		if (willContinue && isRecord(tags) && tags.awaitingAsyncWork === true) {
			record("pause.json", { awaitingAsyncWork: true });
			return;
		}
		if (!willContinue) runOpen = false;
	});

	pi.on("context", async event => {
		const present = new Set<string>();
		for (const message of event.messages) {
			for (const jobId of asyncResultJobIds(message)) {
				present.add(jobId);
				const seen = deliveries.get(jobId) ?? new Set<string>();
				const key = canonical(message);
				if (seen.has(key)) continue;
				seen.add(key);
				deliveries.set(jobId, seen);
				record(`delivery-${jobId}-${seen.size}`);
			}
		}
		if (!awaitingFirstRequest) return;
		awaitingFirstRequest = false;
		for (const jobId of idleRecorded) {
			record(`first-request-${present.has(jobId) ? "has" : "lacks"}-${jobId}`);
		}
	});
}
