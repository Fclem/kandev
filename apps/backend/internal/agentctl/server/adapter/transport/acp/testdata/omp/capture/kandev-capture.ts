// Capture-only OMP extension for the OMP 19.8.11 background-work fixtures.
//
// Load it with `omp acp --trusted-extension /opt/capture/kandev-capture.ts`,
// which stops OMP when the module does not load. It never runs in Kandev. It
// reads the fixture's guard from the steps file named by KANDEV_CAPTURE_STEPS
// and writes records into the guard's capture directory, which is outside the
// agent workspace. Job IDs are chosen by OMP at run time, so every record is
// named by the fixture's role for the job:
//
// - session-ok: the effective settings, active tools and model match the
//   capture. Every steps file waits for it before the first prompt.
// - job-<role>: the job ID OMP returned for the role's launch call.
// - pause-<role>: OMP paused the run for background work (the agent_end tagged
//   awaitingAsyncWork) while the role's job was running. This is the yield
//   barrier.
// - async-result-idle-<role>: the job's async-result message is in session
//   context and no model run has started since.
// - first-request-has-<role> / first-request-lacks-<role>: whether the first
//   model request of the next run already holds that result.
// - provider-request-has-marker / provider-request-lacks-marker: the same
//   check on the provider payload, for the value in guard.marker_file. The
//   payload itself is never stored.
// - delivery-<role>-<n>: the n-th distinct async-result message for the job
//   seen in model context.
// - task-return (the bare tool call ID), then wait for task-return-gate: the
//   result of the call named by guard.hold_return is held until the harness
//   releases it, and is returned with details.kandevCaptureReturn = true.
// - capture-invalid.json: the first reason this capture cannot be used. Every
//   steps file lists it in invalid_if_files.
//
// The guard allows each call in guard.calls once, from the agent it names, and
// only with that exact input. It blocks every other tool call and invalidates
// the capture. A guard error blocks the call (OMP fails closed).
import * as fs from "node:fs";
import * as path from "node:path";
import type { ExtensionAPI } from "@oh-my-pi/pi-coding-agent";
import { lookup } from "@oh-my-pi/pi-coding-agent/config/registry";
import { findScopedSettings } from "@oh-my-pi/pi-coding-agent/config/settings";

export type GuardCall = {
	tool: string;
	/** Exact input. `${job:<role>}` stands for the job ID bound to that role. */
	input: Record<string, unknown>;
	/** Subagent definition that makes the call; absent for the main agent. */
	agent?: string;
	/** Name for the background job this call must launch. */
	role?: string;
};
export type Guard = {
	capture_dir: string;
	tools: string[];
	calls: GuardCall[];
	hold_return?: string;
	marker_file?: string;
};

const MAIN_AGENT = "main";
// Held well under OMP's 30 s extension handler timeout.
const GATE_LIMIT_MS = 20_000;
const JOB_REF = /\$\{job:([a-z]+)\}/g;
const JOB_ID = /^[A-Za-z0-9][A-Za-z0-9._-]*$/;

export function isRecord(value: unknown): value is Record<string, unknown> {
	return typeof value === "object" && value !== null && !Array.isArray(value);
}

// canonical renders JSON with sorted keys so inputs compare exactly.
export function canonical(value: unknown): string {
	if (Array.isArray(value)) return `[${value.map(canonical).join(",")}]`;
	if (isRecord(value)) {
		const entries = Object.entries(value)
			.filter(([, v]) => v !== undefined)
			.sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0));
		return `{${entries.map(([k, v]) => `${JSON.stringify(k)}:${canonical(v)}`).join(",")}}`;
	}
	return JSON.stringify(value) ?? "null";
}

export function loadSteps(): Record<string, unknown> {
	const stepsPath = process.env.KANDEV_CAPTURE_STEPS;
	if (!stepsPath) throw new Error("KANDEV_CAPTURE_STEPS is not set");
	const steps: unknown = JSON.parse(fs.readFileSync(stepsPath, "utf8"));
	if (!isRecord(steps)) throw new Error("steps file is not an object");
	return steps;
}

export function loadGuard(steps: Record<string, unknown>): Guard {
	const guard = isRecord(steps.settings) ? steps.settings.guard : undefined;
	if (
		!isRecord(guard) ||
		typeof guard.capture_dir !== "string" ||
		!Array.isArray(guard.tools) ||
		!Array.isArray(guard.calls)
	) {
		throw new Error("steps settings.guard needs capture_dir, tools and calls");
	}
	return guard as unknown as Guard;
}

// resolveInput replaces job references. It returns undefined while a
// referenced role has no job, so such a call is blocked.
function resolveInput(value: unknown, jobs: ReadonlyMap<string, string[]>): unknown {
	if (typeof value === "string") {
		let bound = true;
		const text = value.replace(JOB_REF, (_ref, role: string) => {
			const id = jobs.get(role)?.[0];
			if (id === undefined) bound = false;
			return id ?? "";
		});
		return bound ? text : undefined;
	}
	if (!isRecord(value)) return value;
	const out: Record<string, unknown> = {};
	for (const [key, entry] of Object.entries(value)) {
		out[key] = resolveInput(entry, jobs);
		if (out[key] === undefined) return undefined;
	}
	return out;
}

// asyncResultJobIds reads job IDs from an async-result custom message or
// session entry, whose details carry either `jobs[]` or a single job.
function asyncResultJobIds(message: unknown): string[] {
	if (!isRecord(message) || message.customType !== "async-result" || !isRecord(message.details)) return [];
	const details = message.details;
	const jobs = Array.isArray(details.jobs) && details.jobs.length > 0 ? details.jobs : [details];
	return jobs.flatMap(job => (isRecord(job) && typeof job.jobId === "string" ? [job.jobId] : []));
}

/** Installs the guard and the recording hooks. `dir` receives the records. */
export function installCapture(pi: Pick<ExtensionAPI, "on">, guard: Guard, dir: string) {
	// The harness reads a record as soon as its name exists, so every record
	// appears complete.
	const stage = (name: string, content: string) => {
		const staged = path.join(dir, `.${name}.${process.pid}.${crypto.randomUUID()}`);
		fs.writeFileSync(staged, content);
		return staged;
	};
	const record = (name: string, content: unknown = {}) =>
		fs.renameSync(stage(name, typeof content === "string" ? content : JSON.stringify(content)), path.join(dir, name));
	const invalidate = (reason: string, detail: Record<string, unknown> = {}) => {
		const name = "capture-invalid.json";
		const staged = stage(name, JSON.stringify({ reason, ...detail }));
		try {
			fs.linkSync(staged, path.join(dir, name));
		} catch (error) {
			// The first reason stands.
			if ((error as NodeJS.ErrnoException).code !== "EEXIST") throw error;
		} finally {
			fs.unlinkSync(staged);
		}
	};

	/** Job IDs per role; the first is the one the launch call reported. */
	const jobs = new Map<string, string[]>();
	const usedBy = new Map<GuardCall, string>();
	const roleOf = (jobId: string) => [...jobs].find(([, ids]) => ids.includes(jobId))?.[0];
	let modelRunning = false;
	let awaitingFirstContext = false;
	let awaitingFirstPayload = false;
	const idleRecorded = new Set<string>();
	const deliveries = new Map<string, Set<string>>();

	const bindJob = (role: string, tool: string, details: unknown) => {
		const work = isRecord(details) ? details.async : undefined;
		const primary = isRecord(work) && work.type === tool ? work.jobId : undefined;
		const ids = isRecord(work) && Array.isArray(work.jobIds) ? work.jobIds : [primary];
		if (typeof primary !== "string" || !ids.includes(primary) || !ids.every(id => typeof id === "string" && JOB_ID.test(id))) {
			invalidate("launch returned no background job", { role, tool });
			return;
		}
		if (new Set(ids).size !== ids.length || ids.some(id => roleOf(id) !== undefined)) {
			invalidate("job ID is already bound", { role, ids });
			return;
		}
		jobs.set(role, [primary, ...ids.filter(id => id !== primary)]);
		record(`job-${role}`, primary);
	};

	pi.on("session_start", async (_event, ctx) => {
		if (ctx.agent.kind !== MAIN_AGENT) return;
		ctx.setInterval(() => {
			if (modelRunning) return;
			for (const entry of ctx.sessionManager.getEntries()) {
				if (!isRecord(entry) || entry.type !== "custom_message") continue;
				for (const jobId of asyncResultJobIds(entry)) {
					const role = roleOf(jobId);
					if (role === undefined || idleRecorded.has(role)) continue;
					idleRecorded.add(role);
					record(`async-result-idle-${role}`);
				}
			}
		}, 100);
	});

	pi.on("tool_call", async (event, ctx) => {
		const agent = ctx.agent.kind === MAIN_AGENT ? MAIN_AGENT : ctx.agent.name;
		const input = canonical(event.input);
		const call = guard.calls.find(entry => {
			if (entry.tool !== event.toolName || (entry.agent ?? MAIN_AGENT) !== agent) return false;
			const expected = resolveInput(entry.input, jobs);
			return expected !== undefined && canonical(expected) === input;
		});
		const user = call && usedBy.get(call);
		if (call && (user === undefined || user === event.toolCallId)) {
			usedBy.set(call, event.toolCallId);
			return;
		}
		const reason = call ? "repeated tool call" : "tool call is not in the fixture";
		invalidate(reason, { agent, tool: event.toolName, input: event.input });
		return { block: true, reason: `capture guard: ${reason}` };
	});

	pi.on("tool_result", async (event, ctx) => {
		if (ctx.agent.kind !== MAIN_AGENT) return;
		const call = guard.calls.find(entry => usedBy.get(entry) === event.toolCallId);
		if (!call?.role) return;
		bindJob(call.role, call.tool, event.details);
		if (guard.hold_return !== call.role) return;
		record("task-return", event.toolCallId);
		const deadline = Date.now() + GATE_LIMIT_MS;
		while (!fs.existsSync(path.join(dir, "task-return-gate"))) {
			if (Date.now() > deadline) {
				invalidate("the held tool_result hook timed out", { role: call.role });
				return;
			}
			await Bun.sleep(50);
		}
		// OMP ignores replacement details that come without content.
		const details = { ...(isRecord(event.details) ? event.details : {}), kandevCaptureReturn: true };
		return { content: event.content, details };
	});

	pi.on("agent_start", async (_event, ctx) => {
		if (ctx.agent.kind !== MAIN_AGENT) return;
		modelRunning = true;
		awaitingFirstContext = true;
		awaitingFirstPayload = true;
	});

	pi.on("agent_end", async (event, ctx) => {
		if (ctx.agent.kind !== MAIN_AGENT) return;
		modelRunning = false;
		if (!event.willContinue || !event.awaitingAsyncWork) return;
		const running = new Set((ctx.getAsyncJobSnapshot()?.running ?? []).map(job => job.id));
		for (const [role, ids] of jobs) {
			if (ids.some(id => running.has(id))) record(`pause-${role}`);
		}
	});

	pi.on("context", async (event, ctx) => {
		if (ctx.agent.kind !== MAIN_AGENT) return;
		const present = new Set<string>();
		for (const message of event.messages) {
			for (const jobId of asyncResultJobIds(message)) {
				const role = roleOf(jobId);
				if (role === undefined) {
					invalidate("a result was delivered for an unbound job", { jobId });
					continue;
				}
				present.add(role);
				const seen = deliveries.get(role) ?? new Set<string>();
				const key = canonical(message);
				if (seen.has(key)) continue;
				seen.add(key);
				deliveries.set(role, seen);
				record(`delivery-${role}-${seen.size}`);
			}
		}
		if (!awaitingFirstContext) return;
		awaitingFirstContext = false;
		for (const role of idleRecorded) {
			record(`first-request-${present.has(role) ? "has" : "lacks"}-${role}`);
		}
	});

	pi.on("before_provider_request", async (event, ctx) => {
		if (ctx.agent.kind !== MAIN_AGENT || !awaitingFirstPayload) return;
		awaitingFirstPayload = false;
		const marker = guard.marker_file && path.join(dir, guard.marker_file);
		if (!marker || !fs.existsSync(marker)) return;
		const value = fs.readFileSync(marker, "utf8").trim();
		const present = value !== "" && JSON.stringify(event.payload).includes(value);
		record(`provider-request-${present ? "has" : "lacks"}-marker`);
	});

	return { invalidate, record };
}

// settingMismatches compares every value in the capture config with the value
// OMP uses for this session. A setting this OMP does not know is a mismatch.
function settingMismatches(config: Record<string, unknown>, prefix = ""): string[] {
	const settings = findScopedSettings();
	if (!settings) return ["no active settings"];
	return Object.entries(config).flatMap(([key, want]) => {
		const id = prefix + key;
		const handle = lookup(id);
		if (handle) {
			const got = handle.get(settings);
			return canonical(got) === canonical(want) ? [] : [`${id} is ${canonical(got)}, want ${canonical(want)}`];
		}
		return isRecord(want) ? settingMismatches(want, `${id}.`) : [`${id} is not a setting of this OMP version`];
	});
}

export default function kandevCapture(pi: ExtensionAPI) {
	const guard = loadGuard(loadSteps());
	const { invalidate, record } = installCapture(pi, guard, guard.capture_dir);

	pi.on("session_start", async (_event, ctx) => {
		if (ctx.agent.kind !== MAIN_AGENT) return;
		const configPath = process.env.KANDEV_CAPTURE_CONFIG;
		if (!configPath) throw new Error("KANDEV_CAPTURE_CONFIG is not set");
		const config: unknown = Bun.YAML.parse(fs.readFileSync(configPath, "utf8"));
		if (!isRecord(config) || !isRecord(config.modelRoles)) throw new Error("the capture config names no model");
		const problems = settingMismatches(config);

		const tools = pi.getActiveTools().sort();
		if (canonical(tools) !== canonical([...guard.tools].sort())) problems.push(`active tools are ${tools.join(", ")}`);
		// A rehearsal has no provider key, so OMP has no model to select.
		const model = ctx.model ? `${ctx.model.provider}/${ctx.model.id}` : "none";
		const wantModel = process.env.KANDEV_CAPTURE_REHEARSAL === "1" ? "none" : config.modelRoles.default;
		if (model !== wantModel) problems.push(`model is ${model}, want ${String(wantModel)}`);

		if (problems.length > 0) {
			invalidate("the session does not match the capture config", { problems });
			return;
		}
		const schemas = pi.getAllTools().filter(tool => tools.includes(tool.name));
		record("session-ok", {
			model,
			config,
			system_prompt_chars: ctx.getSystemPrompt().join("\n").length,
			// Built-in tools carry a schema object that is callable, which JSON drops.
			tools: schemas.map(({ name, description, parameters }) => ({
				name,
				description,
				parameters: "toJsonSchema" in parameters ? (parameters.toJsonSchema as () => unknown)() : parameters,
			})),
		});
	});
}
