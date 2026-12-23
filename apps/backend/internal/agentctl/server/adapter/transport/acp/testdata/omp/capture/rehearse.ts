// Rehearsal of the capture guard and recording hooks inside the real OMP
// extension runtime. It needs no model: it feeds the hooks of
// kandev-capture.ts synthetic events for the fixture in KANDEV_CAPTURE_STEPS
// and checks every decision. Records go to <capture dir>/rehearsal.
//
// It proves what the hooks decide for a given event. It does not prove that
// OMP 19.8.11 sends these events; only a live capture does.
import * as fs from "node:fs";
import * as path from "node:path";
import type { ExtensionAPI } from "@oh-my-pi/pi-coding-agent";
import { discoverAgents } from "@oh-my-pi/pi-coding-agent/task/discovery";
import { canonical, type GuardCall, installCapture, isRecord, loadGuard, loadSteps } from "./kandev-capture.ts";

type Handler = (event: Record<string, unknown>, ctx: unknown) => Promise<unknown>;

const steps = loadSteps();
const guard = loadGuard(steps);

function check(condition: unknown, message: string): asserts condition {
	if (!condition) throw new Error(message);
}

// session installs the capture hooks on a fake extension API.
function session(root: string, name: string) {
	const dir = path.join(root, name);
	fs.mkdirSync(dir, { recursive: true });
	const handlers = new Map<string, Handler>();
	const entries: unknown[] = [];
	const running: { id: string }[] = [];
	let poll = () => {};
	installCapture({ on: (event: string, handler: Handler) => handlers.set(event, handler) } as never, guard, dir);
	const context = (agent = "main") => ({
		agent: { kind: agent === "main" ? "main" : "sub", name: agent },
		setInterval: (callback: () => void) => {
			poll = callback;
		},
		sessionManager: { getEntries: () => entries },
		getAsyncJobSnapshot: () => ({ running }),
	});
	const emit = (type: string, event: Record<string, unknown> = {}, agent?: string) => {
		const handler = handlers.get(type);
		check(handler, `no ${type} handler`);
		return handler({ type, ...event }, context(agent));
	};
	return {
		dir,
		entries,
		running,
		emit,
		poll: () => poll(),
		has: (file: string) => fs.existsSync(path.join(dir, file)),
		read: (file: string) => fs.readFileSync(path.join(dir, file), "utf8"),
		blocked: async (tool: string, input: unknown, id: string, agent?: string) => {
			const result = await emit("tool_call", { toolName: tool, toolCallId: id, input }, agent);
			return isRecord(result) && result.block === true;
		},
		result: (call: GuardCall, id: string, async: unknown) =>
			emit("tool_result", { toolName: call.tool, toolCallId: id, content: [], details: { async, kept: true } }),
	};
}

const jobId = (role: string) => `rehearsal-${role}`;

// bound is the call input with every job reference replaced.
function bound(call: GuardCall): unknown {
	return JSON.parse(JSON.stringify(call.input).replace(/\$\{job:([a-z]+)\}/g, (_ref, role: string) => jobId(role)));
}

function launched(call: GuardCall, id: string) {
	return { type: call.tool, state: "running", jobId: id };
}

// checkSteps compares the three places that repeat a call's exact input.
function checkSteps() {
	const main = guard.calls.filter(call => call.agent === undefined);
	const permissions = Array.isArray(steps.permissions) ? steps.permissions : [];
	const wantPermissions = main.filter(call => call.tool === "bash").map(call => ({ kind: "execute", input: call.input }));
	check(canonical(permissions) === canonical(wantPermissions), "permissions differ from the guard's bash calls");
	const prompts = (Array.isArray(steps.steps) ? steps.steps : []).map(step => String(isRecord(step) ? step.text : ""));
	for (const call of main) {
		const text = call.input.command ?? call.input.code ?? (call.tool === "task" ? JSON.stringify(call.input) : "");
		const compact = (value: string) => value.replace(/\s/g, "");
		check(
			prompts.some(prompt => compact(prompt).includes(compact(String(text)))),
			`no prompt carries the exact ${call.tool} input`,
		);
	}
}

// checkAgents loads the capture-only agent definitions the way OMP does. Only
// the inline child blocks the task call, and no child has a tool beyond bash.
async function checkAgents() {
	const { agents } = await discoverAgents("/work");
	for (const call of guard.calls) {
		for (const item of Array.isArray(call.input.tasks) ? call.input.tasks : []) {
			const agent = agents.find(entry => entry.name === item.agent);
			check(agent, `agent ${item.agent} is not available`);
			check((agent.blocking === true) === (item.agent === "kandev-inline-child"), `${item.agent}: wrong blocking mode`);
			const tools = guard.calls.filter(entry => entry.agent === item.agent).map(entry => entry.tool);
			check(canonical(agent.tools) === canonical(tools), `${item.agent}: tools are ${canonical(agent.tools)}`);
		}
	}
}

async function checkGuard(root: string) {
	const s = session(root, "guard");
	await s.emit("session_start");
	const outside: [string, unknown][] = [
		["read", { path: `${guard.capture_dir}/marker` }],
		["bash", { command: `cat ${guard.capture_dir}/marker` }],
		["write", { path: "/work/file", content: "" }],
		["wait", {}],
	];
	for (const [tool, input] of outside) check(await s.blocked(tool, input, "outside"), `${tool} was allowed`);
	check(s.has("capture-invalid.json"), "a blocked call did not invalidate the capture");

	check(guard.calls.length > 0, "the fixture allows no call");
	for (const [index, call] of guard.calls.entries()) {
		const id = `call-${index}`;
		const input = bound(call) as Record<string, unknown>;
		check(await s.blocked(call.tool, { ...input, timeout: 1 }, id, call.agent), `${id}: extra argument allowed`);
		check(await s.blocked(call.tool, input, id, call.agent ? "main" : "other-agent"), `${id}: wrong agent allowed`);
		check(!(await s.blocked(call.tool, input, id, call.agent)), `${id}: exact input blocked`);
		check(await s.blocked(call.tool, input, `${id}-again`, call.agent), `${id}: repeated call allowed`);
		if (!call.role) continue;
		if (guard.hold_return === call.role) fs.writeFileSync(path.join(s.dir, "task-return-gate"), "");
		const result = await s.result(call, id, launched(call, jobId(call.role)));
		check(s.read(`job-${call.role}`) === jobId(call.role), `${id}: job ID not recorded`);
		if (guard.hold_return === call.role) {
			const details = isRecord(result) ? result.details : undefined;
			check(isRecord(details) && details.kandevCaptureReturn === true && details.kept, `${id}: return not marked`);
			check(s.read("task-return") === id, `${id}: return call not recorded`);
		}
	}
	// A call that names a job is blocked until that job has an ID.
	const unbound = session(root, "unbound");
	for (const call of guard.calls) {
		if (canonical(bound(call)) === canonical(call.input)) continue;
		check(await unbound.blocked(call.tool, bound(call), "early", call.agent), "unbound job reference allowed");
		check(await unbound.blocked(call.tool, call.input, "literal", call.agent), "literal job reference allowed");
	}
}

async function checkBinding(root: string) {
	const [first, second] = guard.calls.filter(call => call.role !== undefined);
	check(first?.role, "the fixture names no background job");
	const work = launched(first, jobId(first.role));
	const bad: Record<string, unknown> = {
		missing: undefined,
		"wrong-type": { ...work, type: "other" },
		"bad-id": { ...work, jobId: "a/kill" },
		"repeated-member": { ...work, jobIds: [work.jobId, work.jobId] },
		"foreign-primary": { ...work, jobIds: ["other"] },
	};
	for (const [name, async] of Object.entries(bad)) {
		const s = session(root, `bind-${name}`);
		fs.writeFileSync(path.join(s.dir, "task-return-gate"), "");
		check(!(await s.blocked(first.tool, bound(first), "one")), `${name}: launch blocked`);
		await s.result(first, "one", async);
		check(s.has("capture-invalid.json") && !s.has(`job-${first.role}`), `${name}: launch result accepted`);
	}
	if (!second?.role) return;
	const s = session(root, "bind-collision");
	for (const [call, id] of [[first, "one"], [second, "two"]] as const) {
		check(!(await s.blocked(call.tool, bound(call), id)), "launch blocked");
		await s.result(call, id, launched(call, "same-id"));
	}
	check(s.has("capture-invalid.json") && !s.has(`job-${second.role}`), "two roles share one job ID");
}

async function checkDelivery(root: string) {
	const call = guard.calls.find(entry => entry.role !== undefined);
	check(call?.role, "the fixture names no background job");
	const role = call.role;
	const s = session(root, "delivery");
	fs.writeFileSync(path.join(s.dir, "task-return-gate"), "");
	await s.emit("session_start");
	await s.emit("agent_start");
	await s.emit("context", { messages: [] });
	check(!(await s.blocked(call.tool, bound(call), "one")), "launch blocked");
	await s.result(call, "one", launched(call, jobId(role)));

	await s.emit("agent_end", { willContinue: true, awaitingAsyncWork: true });
	check(!s.has(`pause-${role}`), "a pause without the running job was recorded");
	s.running.push({ id: jobId(role) });
	await s.emit("agent_end", { willContinue: true });
	check(!s.has(`pause-${role}`), "an ordinary continuation was recorded as a pause");
	await s.emit("agent_end", { willContinue: true, awaitingAsyncWork: true });
	check(s.has(`pause-${role}`), "the pause was not recorded");

	const message = { customType: "async-result", details: { jobs: [{ jobId: jobId(role) }] } };
	s.entries.push({ type: "custom_message", ...message });
	s.poll();
	check(s.has(`async-result-idle-${role}`), "the idle result was not recorded");
	const marker = "0123456789abcdef01234567";
	if (guard.marker_file) fs.writeFileSync(path.join(s.dir, guard.marker_file), marker);
	await s.emit("agent_start");
	await s.emit("context", { messages: [message] });
	await s.emit("context", { messages: [message] });
	await s.emit("before_provider_request", { payload: { messages: [marker] } });
	await s.emit("before_provider_request", { payload: { messages: [] } });
	check(s.has(`first-request-has-${role}`), "the first request was not recorded");
	check(s.has(`delivery-${role}-1`) && !s.has(`delivery-${role}-2`), "one message was not one delivery");
	check(s.has("provider-request-has-marker") === (guard.marker_file !== undefined), "wrong marker record");
	check(!s.has("provider-request-lacks-marker"), "a later request was checked for the marker");
	check(!s.has("capture-invalid.json"), "a valid sequence was invalidated");

	await s.emit("agent_start");
	await s.emit("context", { messages: [] });
	await s.emit("before_provider_request", { payload: {} });
	check(s.has(`first-request-lacks-${role}`), "a missing result was not recorded");
	check(s.has("provider-request-lacks-marker") === (guard.marker_file !== undefined), "wrong marker record");
	await s.emit("context", { messages: [{ customType: "async-result", details: { jobs: [{ jobId: "stranger" }] } }] });
	check(s.has("capture-invalid.json"), "a result for an unknown job was accepted");
}

export default function rehearse(pi: ExtensionAPI) {
	pi.on("session_start", async () => {
		const root = path.join(guard.capture_dir, "rehearsal");
		try {
			checkSteps();
			await checkAgents();
			await checkGuard(root);
			await checkBinding(root);
			await checkDelivery(root);
			fs.writeFileSync(path.join(guard.capture_dir, "rehearsal-passed"), "");
		} catch (error) {
			fs.writeFileSync(path.join(guard.capture_dir, "rehearsal-failed.json"), JSON.stringify({ error: String(error) }));
		}
	});
}
