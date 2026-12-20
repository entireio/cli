// Live streaming of a Claude Code session to Entire, ported from the
// entire-stream plugin's Claude module.
//
//   /entire stream        — run `entire stream attach claude:<id>` for this session
//   /entire stream off    — stop streaming (the session remains resumable)
//   /entire stream status — say whether this session is streaming
//
// The `stream` tool (mcp__entire__stream) does the same for requests in
// chat; its tool.check always asks the person before starting or stopping.
//
//   - Streaming is per session and only starts when the person runs
//     /entire stream or confirms the stream tool prompt: it sends the whole
//     conversation so far, then follows it live.
//   - $.process.spawn ties the child to this module: /entire stream off,
//     session end, a module reload or exit stops it.
//   - /clear and /resume end the session the person opted in for, so both
//     stop streaming; the next session streams only after /entire stream.
//   - State is kept per session id, so a module instance that serves more
//     than one session never mixes their streams.
//   - A start whose session ends while it looks up the session, the
//     environment or the redaction rules starts nothing: no await sits
//     between the last check and the spawn. Neither does one the person
//     stops in that time: a start is pending from its first await, status
//     says starting, and a stop cancels it.
//   - What the consent prompt and the answer say is redacted comes from
//     `entire redaction-config --json` (redaction.ts), not a fixed text.
//     The tool's run streams only under the rules its prompt described; a
//     /entire stream, or a tool run whose prompt described no rules, that
//     would leave out the person's user_redaction rules (or use only the
//     built-in ones) asks first.

import type { EngineInterface, HookStream, ProcessSpawnChunk, ProcessSpawnResult } from "claude-code";
import type { RedactionScope } from "./redaction.ts";
import { redactionScope, TOO_OLD } from "./redaction.ts";
import type { Ctx } from "./shared.ts";
import { appendBounded, childEnv, cloudOf, couldNotRun, errorMessage, lastLines } from "./shared.ts";

const START_TIMEOUT_MS = 10_000;
const SESSION_ID_RE = /^[A-Za-z0-9._-]+$/;
// The line `entire stream` prints once a session's stream has started (its
// link), and the one it prints once Entire has acked the session so far.
// STARTING_RE is the marker a build that prints the streaming line writes
// before the live line; without it (an older stream plugin) the live line
// means streaming.
const LIVE_RE = /(^|\n)entire stream: live: /;
const STARTING_RE = /(^|\n)entire stream: starting /;
const STREAMING_RE = /(^|\n)entire stream: streaming\r?\n/;
const STATUS_STREAMING = "● streaming";
const STATUS_STARTING = "● streaming (starting)";
/** The answers to the question /entire stream asks before streaming with fewer rules. */
const STREAM_ANYWAY = "Stream anyway";
const DONT_STREAM = "Don't stream";
/** The most tool prompts whose rules are kept for their runs (a denied prompt has none). */
const MAX_TOOL_CONSENTS = 16;

/** How a stream's child ended before it went live, or that it did. */
type Outcome = { live: true } | { live: false; code?: number | null; error?: string };

export type Stream = {
  proc: HookStream<ProcessSpawnChunk, ProcessSpawnResult>;
  live: boolean;
  /** Entire has acked the session's content: the status says streaming, not starting. */
  streaming: boolean;
  stopped: boolean;
  /** What the child printed before it went live, for explaining a failure. */
  output: string;
  ready: Promise<Outcome>;
};

export function isValidSessionId(id: unknown): id is string {
  return typeof id === "string" && id.length > 0 && id.length <= 128 && SESSION_ID_RE.test(id);
}

function formatStartError(output: string, outcome: Outcome, bin: string): string {
  const msg = output.trim();
  if (!outcome.live && outcome.error) {
    return couldNotRun(bin, outcome.error);
  }
  if (msg.includes("no such Claude session")) {
    return "Waiting for the first message in this session: send a message first, then run `/entire stream` again.";
  }
  if (msg.includes('unknown command "attach"')) {
    return "Your Entire stream plugin is too old for `/entire stream`: run `entire plugin upgrade stream`.";
  }
  if (/^Usage:\s*\n\s*entire \[flags\]/.test(msg)) {
    return "The Entire stream plugin is not installed: run `entire plugin install stream`.";
  }
  if (msg.includes("does not support 'entire redaction-config'")) {
    return TOO_OLD;
  }
  if (msg.includes("is already being streamed")) {
    return "This session is already being streamed by another run (for example `entire stream claude`).";
  }
  const code = outcome.live ? undefined : outcome.code;
  const detail = lastLines(msg, 5) || `exited with code ${code ?? "unknown"}`;
  return `Could not start streaming:\n${detail}`;
}

function startStream($: EngineInterface, ctx: Ctx, id: string, cloud: boolean): Stream {
  // The same environment as the module's other `entire` children, so the
  // stream reads the login from the store /entire login wrote it to, plus a
  // PATH that finds ctx.bin first: the stream plugin runs `entire` from PATH.
  const env = ctx.streamPath === undefined ? childEnv(cloud) : { ...childEnv(cloud), PATH: ctx.streamPath };
  const proc = $.process.spawn({ argv: [ctx.bin, "stream", "attach", `claude:${id}`], env });
  let settle!: (outcome: Outcome) => void;
  const entry: Stream = {
    proc,
    live: false,
    streaming: false,
    stopped: false,
    output: "",
    ready: new Promise<Outcome>((resolve) => {
      settle = resolve;
    }),
  };
  ctx.sessions.set(id, entry);

  // One loop reads the child for its whole life: it marks the stream live
  // when `entire stream` says so, and cleans up however the child ends.
  void (async () => {
    let outcome: Outcome = { live: false };
    try {
      while (true) {
        const step = await proc.next();
        if (step.done) {
          outcome = { live: false, code: step.value?.code };
          break;
        }
        if (!entry.streaming) {
          entry.output = appendBounded(entry.output, step.value.text);
          if (!entry.live && LIVE_RE.test(entry.output)) {
            entry.live = true;
            if (!STARTING_RE.test(entry.output)) entry.streaming = true;
            settle({ live: true });
          }
          if (entry.live && !entry.streaming && STREAMING_RE.test(entry.output)) entry.streaming = true;
          if (entry.streaming && ctx.sessions.get(id) === entry) $.ui.status(STATUS_STREAMING);
        }
      }
    } catch (err) {
      outcome = { live: false, error: errorMessage(err) };
    } finally {
      if (ctx.sessions.get(id) === entry) {
        ctx.sessions.delete(id);
        $.ui.status(undefined);
        if (entry.live && !entry.stopped) {
          $.ui.log("Entire: streaming this session stopped unexpectedly. Run `/entire stream` to start it again.");
        }
      }
      settle(outcome);
    }
  })();

  return entry;
}

export async function stopStream(ctx: Ctx, id: string): Promise<boolean> {
  const entry = ctx.sessions.get(id);
  if (!entry) return false;
  ctx.sessions.delete(id);
  entry.stopped = true;
  try {
    await entry.proc.return(undefined as never);
  } catch {
    // The child may have exited already.
  }
  return true;
}

export function parseAction(input: unknown): string {
  const raw = (input as { action?: unknown } | undefined)?.action;
  return typeof raw === "string" ? raw.trim().toLowerCase() : "";
}

function alreadyText(ctx: Ctx, id: string): string | undefined {
  const existing = ctx.sessions.get(id);
  if (!existing) return undefined;
  return existing.streaming
    ? `Already streaming this session (${id}) to Entire.`
    : `Already starting to stream this session (${id}).`;
}

function endedText(viaTool: boolean): string {
  return (
    "The Claude session ended while streaming was starting, so nothing was streamed. " +
    (viaTool ? 'Call the stream tool with action "start" again' : "Run `/entire stream` again") +
    " to stream the current session."
  );
}

const CANCELLED_TEXT = "Streaming cancelled before it started: nothing was streamed.";

/** A start that found another still looking things up: that one may yet start nothing. */
function pendingText(id: string, viaTool: boolean): string {
  return (
    `Another start of this session (${id}) is still waiting on the redaction rules or an answer, ` +
    "so this one started nothing, and that one may yet stream nothing. " +
    (viaTool ? 'Call the stream tool with action "status"' : "Run `/entire stream status`") +
    " to see whether it streams."
  );
}

function changedText(scope: RedactionScope & { ok: true }): string {
  return (
    "The redaction rules changed after the permission prompt described them, so nothing was streamed " +
    `(a stream now would upload the conversation so far ${scope.text}). ` +
    'Call the stream tool with action "start" again to ask with the current rules.'
  );
}

function notConfirmedText(scope: RedactionScope & { ok: true }, viaTool: boolean): string {
  return (
    `Streaming not started: it would upload the conversation so far ${scope.text}, and that was not confirmed. ` +
    (viaTool ? 'Call the stream tool with action "start" again' : "Run `/entire stream` again") +
    " to choose."
  );
}

/**
 * Asks before a stream uploads under fewer rules than the person's own, when
 * no prompt has described them; false when declined or nobody can answer.
 */
async function confirmDegraded($: EngineInterface, scope: RedactionScope & { ok: true }): Promise<boolean> {
  try {
    const answer = await $.ui.ask(`This stream would upload the conversation so far ${scope.text}. Stream it anyway?`, {
      header: "Entire",
      options: [STREAM_ANYWAY, DONT_STREAM],
    });
    return answer === STREAM_ANYWAY;
  } catch {
    // Dismissed, or `-p` with no one to ask.
    return false;
  }
}

/**
 * Starts streaming session `id`. `seq` is `ctx.endSeq` from before the
 * session id was looked up: when `id` has ended since, the start is the
 * ended session's and starts nothing. `consent` is the redaction policy the
 * stream tool's prompt described: a run whose rules differ starts nothing. A
 * tool run without one (its prompt was the generic fallback) asks like
 * /entire stream does.
 */
export async function startStreaming(
  $: EngineInterface,
  ctx: Ctx,
  id: string,
  seq: number,
  viaTool = false,
  consent?: string,
): Promise<{ text: string; isError?: boolean }> {
  // Another start still looking things up may yet start nothing: say so, not "already starting".
  if (!ctx.sessions.has(id) && ctx.pending.has(id)) {
    return viaTool ? { text: pendingText(id, true), isError: true } : { text: pendingText(id, false) };
  }
  const already = alreadyText(ctx, id);
  if (already) return { text: already };
  // Pending before anything awaits: a stop from here to the spawn cancels it.
  const pending = { cancelled: false };
  ctx.pending.set(id, pending);
  const ended = () => (ctx.endedAt.get(id) ?? 0) > seq;
  let entry: Stream;
  let rules: RedactionScope & { ok: true };
  try {
    const cloud = await cloudOf($, ctx);
    const scope = await redactionScope($, ctx, cloud);
    // A tool prompt that described the rules was the consent; /entire stream,
    // or a tool run whose prompt did not describe them, asks.
    const described = viaTool && consent !== undefined;
    if (!described && scope.ok && scope.degraded && !ended() && !pending.cancelled) {
      const confirmed = await confirmDegraded($, scope);
      if (!confirmed && !ended() && !pending.cancelled) {
        return viaTool ? { text: notConfirmedText(scope, true), isError: true } : { text: notConfirmedText(scope, false) };
      }
    }
    // From here to the spawn nothing awaits: a session end or a stop lands
    // before the checks or after the stream is registered, where it stops it.
    if (ended()) return { text: endedText(viaTool) };
    if (pending.cancelled) return { text: CANCELLED_TEXT };
    const again = alreadyText(ctx, id);
    if (again) return { text: again };
    if (!scope.ok) return { text: scope.text, isError: true };
    if (consent !== undefined && consent !== scope.policy) return { text: changedText(scope), isError: true };
    rules = scope;
    ctx.pending.delete(id);
    entry = startStream($, ctx, id, cloud);
  } finally {
    if (ctx.pending.get(id) === pending) ctx.pending.delete(id);
  }

  if (!entry.live) $.ui.status(STATUS_STARTING);
  const timer = new AbortController();
  const outcome = await Promise.race<Outcome | { timeout: true }>([
    entry.ready,
    $.clock.sleep(START_TIMEOUT_MS, { signal: timer.signal }).then(
      () => ({ timeout: true as const }),
      () => ({ timeout: true as const }),
    ),
  ]);
  timer.abort();

  if ("timeout" in outcome) {
    return {
      text: viaTool
        ? 'Still starting to stream this session. Call the stream tool with action "status" to check, or action "stop" to cancel.'
        : "Still starting to stream this session. Run `/entire stream status` to check, or `/entire stream off` to cancel.",
    };
  }
  if (outcome.live) return { text: liveText(entry, id, rules, viaTool) };
  if (entry.stopped) {
    return { text: "Streaming cancelled before it finished starting." };
  }
  return { text: formatStartError(entry.output, outcome, ctx.bin), isError: true };
}

function liveText(entry: Stream, id: string, scope: RedactionScope & { ok: true }, viaTool: boolean): string {
  return (
    (entry.streaming
      ? `Streaming this session (${id}) to Entire: teammates can follow it live, `
      : `Starting to stream this session (${id}) to Entire: the status shows ● streaming once Entire has it, and teammates follow it live, `) +
    `starting with the conversation so far (${scope.text}). ` +
    (viaTool ? 'Call the stream tool with action "stop" (or run `/entire stream off`) to stop.' : "Run `/entire stream off` to stop.")
  );
}

function statusText(ctx: Ctx, id: string, viaTool: boolean): string {
  const entry = ctx.sessions.get(id);
  if (!entry && ctx.pending.has(id)) return `Starting to stream this session (${id}).`;
  if (!entry) {
    return viaTool
      ? 'Not streaming. Call the stream tool with action "start" (or run `/entire stream`) to start.'
      : "Not streaming. Run `/entire stream` to start.";
  }
  return entry.streaming ? `Streaming this session (${id}) to Entire.` : `Starting to stream this session (${id}).`;
}

async function stopText($: EngineInterface, ctx: Ctx, id: string): Promise<string> {
  // A start still looking things up has no child yet: it starts nothing now.
  const pending = ctx.pending.get(id);
  if (pending) {
    pending.cancelled = true;
    ctx.pending.delete(id);
    return "Cancelled the pending start: nothing from this session was streamed.";
  }
  if (!(await stopStream(ctx, id))) return "This session is not streaming.";
  $.ui.status(undefined);
  return "Stopped streaming this session to Entire (the session remains resumable).";
}

/** `/entire stream [off|status]`; `sub` is what follows `stream`, lowercased. */
export async function streamCommand($: EngineInterface, ctx: Ctx, sub: string): Promise<string> {
  const seq = ctx.endSeq;
  const id = await $.session.id();
  if (!isValidSessionId(id)) return "Could not determine a valid Claude session ID.";
  if (sub === "off" || sub === "stop") return stopText($, ctx, id);
  if (sub === "status") return statusText(ctx, id, false);
  if (sub === "" || sub === "start") {
    // A session that ended while its id was looked up: the id may be the
    // ended one's or the next one's, and neither asked to stream.
    if (ctx.endSeq !== seq) return endedText(false);
    return (await startStreaming($, ctx, id, seq)).text;
  }
  return "Usage: `/entire stream`, `/entire stream off`, or `/entire stream status`";
}

/** Keeps the policy a start prompt described for the run of the same call. */
function rememberConsent(ctx: Ctx, toolUseId: string, policy: string): void {
  ctx.toolConsent.delete(toolUseId);
  ctx.toolConsent.set(toolUseId, policy);
  for (const old of ctx.toolConsent.keys()) {
    if (ctx.toolConsent.size <= MAX_TOOL_CONSENTS) break;
    ctx.toolConsent.delete(old);
  }
}

export async function streamToolCheck($: EngineInterface, ctx: Ctx, input: unknown, toolUseId?: string) {
  const action = parseAction(input);
  if (action === "status") {
    return { decision: "allow" as const };
  }
  if (action === "start") {
    let target = "this session";
    try {
      const id = await $.session.id();
      if (isValidSessionId(id)) target = `Claude session ${id}`;
    } catch {
      // Fall back to generic label if session lookup fails during check.
    }
    // The prompt says what the stream would redact; a start that would fail
    // (no rules could be resolved) is refused with why.
    const scope = await redactionScope($, ctx, await cloudOf($, ctx));
    if (!scope.ok) return { decision: "deny" as const, reason: scope.text };
    // The run streams only under these rules (streamToolRun).
    if (toolUseId) rememberConsent(ctx, toolUseId, scope.policy);
    return {
      decision: "ask" as const,
      reason:
        `Start streaming ${target} to Entire (for this repository)? This uploads the conversation so far ` +
        `(${scope.text}) and follows it live.`,
    };
  }
  if (action === "stop") {
    return { decision: "ask" as const, reason: "Stop streaming this session to Entire?" };
  }
  return { decision: "ask" as const, reason: "Confirm running the Entire stream tool?" };
}

export type StreamToolResult = { result: string; isError?: true };

export async function streamToolRun($: EngineInterface, ctx: Ctx, e: unknown): Promise<StreamToolResult> {
  // Claude Code passes tool arguments directly on `e` (no nested `e.input`).
  const action = parseAction(e);
  const seq = ctx.endSeq;
  // The rules this call's prompt described, taken whatever the action.
  const toolUseId = (e as { tool_use_id?: unknown } | undefined)?.tool_use_id;
  const consent = typeof toolUseId === "string" ? ctx.toolConsent.get(toolUseId) : undefined;
  if (typeof toolUseId === "string") ctx.toolConsent.delete(toolUseId);
  const id = await $.session.id();
  if (!isValidSessionId(id)) {
    return { result: "Could not determine a valid Claude session ID.", isError: true as const };
  }
  if (action === "stop") return { result: await stopText($, ctx, id) };
  if (action === "status") return { result: statusText(ctx, id, true) };
  if (action === "start") {
    if (ctx.endSeq !== seq) return { result: endedText(true) };
    const res = await startStreaming($, ctx, id, seq, true, consent);
    return res.isError ? { result: res.text, isError: true } : { result: res.text };
  }
  return { result: 'Expected action to be "start", "stop", or "status".', isError: true as const };
}

/** session.end: a /clear or /resume ends the session the person opted in for. */
export async function endStreaming($: EngineInterface, ctx: Ctx, sessionId: string, reason: string): Promise<void> {
  // Before anything awaits: a start still looking things up sees it.
  ctx.endSeq += 1;
  ctx.endedAt.set(sessionId, ctx.endSeq);
  if (!(await stopStream(ctx, sessionId))) return;
  $.ui.status(undefined);
  if (reason === "clear" || reason === "resume") {
    $.ui.log("Entire: stopped streaming the previous session. Run `/entire stream` to stream this one.");
  }
}
