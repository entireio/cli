// State and helpers the module's files share.
//
// The engine follows $ only into top-level functions, so the module's state
// (the binary, the streams, the pending login) is passed around as ctx.

import type { EngineInterface } from "claude-code";
import type { Login } from "./login.ts";
import type { Stream } from "./stream.ts";

/** The most of any child's output the module keeps or shows. */
export const MAX_OUTPUT_CHARS = 64 * 1024;
/** How long a one-shot `entire` command may run. */
export const RUN_TIMEOUT_MS = 20_000;

export const USAGE =
  "Usage: `/entire` or `/entire status`, `/entire login`, `/entire logout`, " +
  "`/entire stream` (`stream off`, `stream status`), `/entire help`, or `/entire <request>` to ask Claude to do it with the Entire CLI.";

export type Ctx = {
  /** The `entire` executable: the configured path, the plugin's own copy, or `entire` from PATH. */
  bin: string;
  /** Live streams, by Claude session id. */
  sessions: Map<string, Stream>;
  /** The one `entire login` child, while it waits for approval. */
  login: Login | undefined;
};

export type RunOutcome = {
  /** The exit code, or undefined when the command could not run at all. */
  exitCode: number | undefined;
  stdout: string;
  stderr: string;
  /** Why the command could not run (not found, timed out). */
  error?: string;
};

export function errorMessage(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

export function appendBounded(buf: string, chunk: string): string {
  if (!chunk || buf.length >= MAX_OUTPUT_CHARS) return buf;
  return (buf + chunk).slice(0, MAX_OUTPUT_CHARS);
}

export function lastLines(text: string, n: number): string {
  return text.trim().split(/\r?\n/).slice(-n).join("\n");
}

/** Cuts text to the module's output cap, saying so. */
export function capText(text: string, max = MAX_OUTPUT_CHARS): string {
  if (text.length <= max) return text;
  return `${text.slice(0, max)}\n… (output cut at ${max} characters)`;
}

/** Drops terminal escapes (colors, OSC 8 links) from a child's output. */
export function stripAnsi(text: string): string {
  return text
    .replace(/\u001b\][^\u0007\u001b]*(?:\u0007|\u001b\\)/g, "")
    .replace(/\u001b\[[0-9;?]*[ -/]*[@-~]/g, "");
}

export function couldNotRun(bin: string, error: string): string {
  return `Could not run \`${bin}\`: ${error}. Set the path to the \`entire\` binary in /config (entire: Entire binary).`;
}

/**
 * Whether this session runs in Claude Code on the web, where there is no OS
 * keyring and the CLI must keep its login in a file. Claude Code sets
 * CLAUDE_CODE_REMOTE=true there; the SessionStart script reads the same
 * variable. Anywhere the answer is less certain, /entire login asks the
 * person instead of guessing (login.ts).
 */
export async function isCloud($: EngineInterface): Promise<boolean> {
  try {
    return (await $.env.get("CLAUDE_CODE_REMOTE")) === "true";
  } catch {
    return false;
  }
}

/** The environment every `entire` child the module starts gets; `fileStore` keeps its login in a file. */
export function childEnv(fileStore: boolean): Record<string, string> {
  return fileStore ? { ENTIRE_NO_AUTO_UPDATE: "1", ENTIRE_TOKEN_STORE: "file" } : { ENTIRE_NO_AUTO_UPDATE: "1" };
}

/** Runs `entire <args>` (no shell) and keeps at most the output cap of each stream. */
export async function runEntire($: EngineInterface, ctx: Ctx, args: readonly string[], cloud: boolean): Promise<RunOutcome> {
  try {
    const ran = await $.process.run([ctx.bin, ...args], { env: childEnv(cloud), timeoutMs: RUN_TIMEOUT_MS });
    return { exitCode: ran.exitCode, stdout: capText(ran.stdout), stderr: capText(ran.stderr) };
  } catch (err) {
    return { exitCode: undefined, stdout: "", stderr: "", error: errorMessage(err) };
  }
}

/** A command's combined output, trimmed and without escapes. */
export function outputOf(ran: RunOutcome): string {
  return stripAnsi([ran.stdout.trim(), ran.stderr.trim()].filter(Boolean).join("\n"));
}

export type AuthState =
  | { kind: "in"; who: string; envToken: boolean }
  | { kind: "out" }
  | { kind: "error"; detail: string; unrunnable?: true };

/** Reads `entire auth status --json`: `logged_in` decides, not the exit code. */
export async function authStatus($: EngineInterface, ctx: Ctx, cloud: boolean): Promise<AuthState> {
  const ran = await runEntire($, ctx, ["auth", "status", "--json"], cloud);
  if (ran.error !== undefined) return { kind: "error", detail: couldNotRun(ctx.bin, ran.error), unrunnable: true };
  let parsed: unknown;
  try {
    parsed = JSON.parse(ran.stdout);
  } catch {
    return { kind: "error", detail: lastLines(outputOf(ran), 3) || `exited with code ${ran.exitCode}` };
  }
  if (typeof parsed !== "object" || parsed === null) {
    return { kind: "error", detail: "unexpected output from `entire auth status --json`" };
  }
  const s = parsed as Record<string, unknown>;
  const str = (v: unknown) => (typeof v === "string" && v.trim() ? v.trim() : undefined);
  if (s.logged_in === true) {
    return {
      kind: "in",
      who: str(s.display_name) ?? str(s.user) ?? str(s.account_id) ?? "an unnamed account",
      envToken: s.env_token === true,
    };
  }
  if (s.logged_in === false) return { kind: "out" };
  return { kind: "error", detail: str(s.error) ?? "unexpected output from `entire auth status --json`" };
}

export function describeAuth(auth: AuthState): string {
  switch (auth.kind) {
    case "in":
      return `Logged in to Entire as ${auth.who}${auth.envToken ? " (from ENTIRE_TOKEN)" : ""}.`;
    case "out":
      return "Not logged in to Entire: run `/entire login`.";
    case "error":
      return `Could not check the Entire login: ${auth.detail}`;
  }
}
