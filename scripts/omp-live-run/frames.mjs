// Reads Kandev's own message logs of one ACP session. `raw` holds the session
// updates OMP sent, in order. `normalized` holds what the adapter made of them,
// including the end of each prompt.
import { existsSync, readFileSync } from "node:fs";
import { isDeepStrictEqual } from "node:util";

const lines = (path) =>
  existsSync(path)
    ? readFileSync(path, "utf8")
        .split("\n")
        .slice(0, -1) // The last piece is empty or still being written.
        .map((line) => JSON.parse(line))
    : [];

export const readRaw = (path) =>
  lines(path).map(({ ts, data }, index) => ({ index, ts, update: data.update }));
export const readNormalized = (path) =>
  lines(path).map(({ ts, event }, index) => ({ index, ts, event }));

export const asyncOf = (frame) => frame.update.rawOutput?.details?.async;
export const isFinal = (state) => ["completed", "failed", "cancelled"].includes(state);
export const outputText = (frame) =>
  (frame.update.rawOutput?.content ?? [])
    .filter((block) => block.type === "text")
    .map((block) => block.text)
    .join("\n");

/** The keys on which a tool call differs from the one the case asked for. */
export function inputDifferences(expected, actual) {
  const keys = new Set([...Object.keys(expected), ...Object.keys(actual ?? {})]);
  return [...keys].filter((key) => !isDeepStrictEqual(expected[key], actual?.[key]));
}

/** One line per frame, for the report. */
export function describe(frame) {
  const { update } = frame;
  const job = asyncOf(frame);
  const parts = [update.sessionUpdate];
  if (update.toolCallId) parts.push(update.toolCallId);
  if (update.status !== undefined) parts.push(`status=${update.status}`);
  if (job) parts.push(`async=${job.type}/${job.state}/${job.jobId}${job.jobIds ? ` jobIds=${job.jobIds}` : ""}`);
  const details = update.rawOutput?.details;
  if (details?.exitCode !== undefined) parts.push(`exitCode=${details.exitCode}`);
  if (details?.results) parts.push(`results=${details.results.length}`);
  if (!update.rawOutput && update._meta) parts.push(`_meta=${Object.keys(update._meta)}`);
  if (update.content?.type === "text") parts.push(JSON.stringify(update.content.text));
  return parts.join(" ");
}
