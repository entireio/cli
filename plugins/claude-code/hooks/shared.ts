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

/**
 * The session a stream tool start's permission prompt named: its run streams
 * only that session. Not consent to the rules: Claude Code may not show the
 * prompt's text, so the run asks about them itself (stream.ts).
 */
export type ToolConsent = {
  /** The session the prompt named; undefined when its lookup failed and it said "this session". */
  sessionId: string | undefined;
  /** `endSeq` from before the prompt looked up the session: the run starts nothing once that session has ended since. */
  seq: number;
};

export type Ctx = {
  /** The `entire` executable, as binary.ts finds it: the option, the pinned binary, `entire` from PATH, `entire` in the plugin's install directory, or the plugin's own copy. */
  bin: string;
  /** Whether this is Claude Code on the web, as session start found it; undefined before then. */
  cloud: boolean | undefined;
  /** Live streams, by Claude session id. */
  sessions: Map<string, Stream>;
  /** How many sessions have ended: a stream start that sees it move may belong to a session that is gone. */
  endSeq: number;
  /** The `endSeq` at which each session id last ended. */
  endedAt: Map<string, number>;
  /** Stream starts still looking things up, by session id: a later stop marks one cancelled and it starts nothing. */
  pending: Map<string, { cancelled: boolean; req: number }>;
  /** Numbers each stream start and stop in the order they arrived, before any of them awaits. */
  reqSeq: number;
  /** The number of the latest stream stop, per session id: a start numbered before it starts nothing. */
  stoppedAt: Map<string, number>;
  /** The session each stream tool start prompt named, by tool_use_id, until its run takes it. */
  toolConsent: Map<string, ToolConsent>;
  /** The one `entire login` child, while it waits for approval. */
  login: Login | undefined;
  /** Moves on every logout and cancelled login: a login still being set up when it moves starts nothing. */
  loginEpoch: number;
};

export function newCtx(bin: string): Ctx {
  return {
    bin,
    cloud: undefined,
    sessions: new Map(),
    endSeq: 0,
    endedAt: new Map(),
    pending: new Map(),
    reqSeq: 0,
    stoppedAt: new Map(),
    toolConsent: new Map(),
    login: undefined,
    loginEpoch: 0,
  };
}

export type RunOutcome = {
  /** The exit code, or undefined when the command could not run at all. */
  exitCode: number | undefined;
  /** Stdout cut to the output cap, for display. */
  stdout: string;
  stderr: string;
  /** Stdout in full, for output read as data (JSON): the cap would cut it mid-value. */
  fullStdout?: string;
  /** The engine cut stdout at its own limit (4 MiB), so fullStdout is incomplete too. */
  stdoutTruncated?: boolean;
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

/** Whether this is Claude Code on the web: as session start found it, else asked now. */
export async function cloudOf($: EngineInterface, ctx: Ctx): Promise<boolean> {
  return ctx.cloud ?? (await isCloud($));
}

/** An absolute path: POSIX, or a Windows drive or UNC path. */
export function isAbsolutePath(path: string): boolean {
  return path.startsWith("/") || /^[A-Za-z]:[\\/]/.test(path) || path.startsWith("\\\\");
}

/**
 * The CLI's user config directory, as userdirs resolves it: $ENTIRE_CONFIG_DIR
 * when absolute, else <userHome>/.config/entire; undefined when neither can be
 * found (a relative ENTIRE_CONFIG_DIR is not used).
 */
export async function configDir($: EngineInterface): Promise<string | undefined> {
  const dir = await $.env.get("ENTIRE_CONFIG_DIR");
  if (dir) return isAbsolutePath(dir) ? dir.replace(/[\\/]+$/, "") : undefined;
  const home = await userHome($);
  return home ? `${home.replace(/[\\/]+$/, "")}/.config/entire` : undefined;
}

/**
 * The home directory the CLI uses, as userdirs.Home resolves it: on Windows
 * USERPROFILE, which is Go's home there; elsewhere $HOME, except that root, or
 * a process without HOME, uses its passwd entry. Containers often run as root
 * with HOME pointing elsewhere, and a config.json written under that HOME is
 * one the CLI never reads. scripts/lib.sh's user_home (used by
 * session-start.sh and capture.sh) applies the same root rule on Linux, but
 * reads $HOME on Windows.
 *
 * The uid comes from /proc/self/status (Claude Code and the `entire` it starts
 * run as the same user), so this needs no child process. Where /proc is
 * missing or unreadable, $HOME is used: on macOS that differs from the CLI
 * only for Claude Code running as root with a HOME other than /var/root.
 */
export async function userHome($: EngineInterface): Promise<string | undefined> {
  const home = await $.env.get("HOME");
  const profile = await $.env.get("USERPROFILE");
  const platform = await sessionPlatform($);
  if (platform === "windows") return profile || home || undefined;
  if (platform === "linux" || platform === "wsl") {
    const uid = await processUid($);
    if (uid !== undefined && (uid === "0" || !home)) {
      const entry = await passwdHome($, uid);
      if (entry) return entry;
    }
  }
  return home || profile || undefined;
}

export async function sessionPlatform($: EngineInterface): Promise<string | undefined> {
  try {
    return (await $.session.info()).platform;
  } catch {
    return undefined;
  }
}

/** This process's real uid, from the Uid line of /proc/self/status. */
async function processUid($: EngineInterface): Promise<string | undefined> {
  try {
    const status = await $.fs.read("/proc/self/status");
    return /^Uid:\s+(\d+)/m.exec(status)?.[1];
  } catch {
    return undefined;
  }
}

/** The home field of uid's /etc/passwd entry (name:pw:uid:gid:gecos:home:shell). */
async function passwdHome($: EngineInterface, uid: string): Promise<string | undefined> {
  try {
    for (const line of (await $.fs.read("/etc/passwd")).split("\n")) {
      const fields = line.split(":");
      if (fields.length >= 7 && fields[2] === uid && fields[5]?.startsWith("/")) return fields[5];
    }
  } catch {
    // No readable passwd file: $HOME stands.
  }
  return undefined;
}

/** The environment every `entire` child the module starts gets; `fileStore` keeps its login in a file. */
export function childEnv(fileStore: boolean): Record<string, string> {
  return fileStore ? { ENTIRE_NO_AUTO_UPDATE: "1", ENTIRE_TOKEN_STORE: "file" } : { ENTIRE_NO_AUTO_UPDATE: "1" };
}

/** Runs `entire <args>` (no shell); stdout and stderr keep at most the output cap, fullStdout all of it. */
export async function runEntire($: EngineInterface, ctx: Ctx, args: readonly string[], cloud: boolean): Promise<RunOutcome> {
  try {
    const ran = await $.process.run([ctx.bin, ...args], { env: childEnv(cloud), timeoutMs: RUN_TIMEOUT_MS });
    return {
      exitCode: ran.exitCode,
      stdout: capText(ran.stdout),
      stderr: capText(ran.stderr),
      fullStdout: ran.stdout,
      stdoutTruncated: ran.isStdoutTruncated === true,
    };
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

/**
 * Reads `entire auth status --json`. `logged_in` decides, except that a
 * non-zero exit with an `error` is a check that failed (an unreachable
 * server, an unreadable login store), not a logout: the CLI reports those as
 * `logged_in: false` too. A login that is no longer valid exits 0 and reads
 * as logged out.
 */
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
  const failed = ran.exitCode !== 0 ? str(s.error) : undefined;
  if (failed) return { kind: "error", detail: failed };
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
