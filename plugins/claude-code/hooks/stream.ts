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

import type { EngineInterface, HookStream, ProcessSpawnChunk, ProcessSpawnResult } from "claude-code";
import type { Ctx } from "./shared.ts";
import { appendBounded, childEnv, couldNotRun, errorMessage, isCloud, lastLines } from "./shared.ts";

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
    return (
      "Your Entire CLI is too old for repository/user redaction rules: upgrade `entire` to v0.14.1 or later " +
      "(or set ENTIRE_STREAM_ALLOW_BUILTIN_REDACTION=1 to stream with built-in rules only)."
    );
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
  // stream reads the login from the store /entire login wrote it to.
  const proc = $.process.spawn({ argv: [ctx.bin, "stream", "attach", `claude:${id}`], env: childEnv(cloud) });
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

export async function startStreaming(
  $: EngineInterface,
  ctx: Ctx,
  id: string,
  viaTool = false,
): Promise<{ text: string; isError?: boolean }> {
  const cloud = await isCloud($);
  const existing = ctx.sessions.get(id);
  if (existing) {
    return {
      text: existing.streaming
        ? `Already streaming this session (${id}) to Entire.`
        : `Already starting to stream this session (${id}).`,
    };
  }

  const entry = startStream($, ctx, id, cloud);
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
  if (outcome.live) {
    return {
      text:
        (entry.streaming
          ? `Streaming this session (${id}) to Entire: teammates can follow it live, `
          : `Starting to stream this session (${id}) to Entire: the status shows ● streaming once Entire has it, and teammates follow it live, `) +
        "starting with the conversation so far (with built-in, repository, and " +
        "user redaction rules applied). " +
        (viaTool ? 'Call the stream tool with action "stop" (or run `/entire stream off`) to stop.' : "Run `/entire stream off` to stop."),
    };
  }
  if (entry.stopped) {
    return { text: "Streaming cancelled before it finished starting." };
  }
  return { text: formatStartError(entry.output, outcome, ctx.bin), isError: true };
}

function statusText(ctx: Ctx, id: string, viaTool: boolean): string {
  const entry = ctx.sessions.get(id);
  if (!entry) {
    return viaTool
      ? 'Not streaming. Call the stream tool with action "start" (or run `/entire stream`) to start.'
      : "Not streaming. Run `/entire stream` to start.";
  }
  return entry.streaming ? `Streaming this session (${id}) to Entire.` : `Starting to stream this session (${id}).`;
}

async function stopText($: EngineInterface, ctx: Ctx, id: string): Promise<string> {
  if (!(await stopStream(ctx, id))) return "This session is not streaming.";
  $.ui.status(undefined);
  return "Stopped streaming this session to Entire (the session remains resumable).";
}

/** `/entire stream [off|status]`; `sub` is what follows `stream`, lowercased. */
export async function streamCommand($: EngineInterface, ctx: Ctx, sub: string): Promise<string> {
  const id = await $.session.id();
  if (!isValidSessionId(id)) return "Could not determine a valid Claude session ID.";
  if (sub === "off" || sub === "stop") return stopText($, ctx, id);
  if (sub === "status") return statusText(ctx, id, false);
  if (sub === "" || sub === "start") return (await startStreaming($, ctx, id)).text;
  return "Usage: `/entire stream`, `/entire stream off`, or `/entire stream status`";
}

export async function streamToolCheck($: EngineInterface, input: unknown) {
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
    return {
      decision: "ask" as const,
      reason:
        `Start streaming ${target} to Entire (for this repository)? This uploads the conversation so far ` +
        "(with built-in, repository, and user redaction rules applied) and follows it live.",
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
  const id = await $.session.id();
  if (!isValidSessionId(id)) {
    return { result: "Could not determine a valid Claude session ID.", isError: true as const };
  }
  if (action === "stop") return { result: await stopText($, ctx, id) };
  if (action === "status") return { result: statusText(ctx, id, true) };
  if (action === "start") {
    const res = await startStreaming($, ctx, id, true);
    return res.isError ? { result: res.text, isError: true } : { result: res.text };
  }
  return { result: 'Expected action to be "start", "stop", or "status".', isError: true as const };
}

/** session.end: a /clear or /resume ends the session the person opted in for. */
export async function endStreaming($: EngineInterface, ctx: Ctx, sessionId: string, reason: string): Promise<void> {
  if (!(await stopStream(ctx, sessionId))) return;
  $.ui.status(undefined);
  if (reason === "clear" || reason === "resume") {
    $.ui.log("Entire: stopped streaming the previous session. Run `/entire stream` to stream this one.");
  }
}
