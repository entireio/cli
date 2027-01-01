// `/entire login`: runs `entire login --device` and hands the person the
// device code and URL as soon as the CLI prints them, then keeps waiting for
// approval in the background and says how it ended.
//
// Without a terminal the CLI uses the device flow and prints
//   Device code: <CODE>
//   Login URL:
//     <URL>
//   (blank line)
//   Waiting for approval… (no newline)
// then polls until the code expires and exits 0 on success. The login
// server's expires_in sets that (about 10 minutes); the CLI caps it at 15.
//
// Where the login is kept matters before the child starts: the CLI defaults
// to the OS keyring with no fallback, and a keyring write only fails after
// the person approved the code, wasting the login.
// - Claude Code on the web (CLAUDE_CODE_REMOTE=true) has no keyring: the
//   child gets ENTIRE_TOKEN_STORE=file, no question asked.
// - Linux or WSL without a D-Bus session (SSH boxes, containers) most likely
//   has no usable keyring either: the person is asked once, and a file
//   choice is saved as "token_store" in the CLI's config.json so every later
//   `entire` finds the login.
// - Anywhere else, or when the person or config already chose: the CLI's
//   default.

import type { EngineInterface, HookStream, ProcessSpawnChunk, ProcessSpawnResult } from "claude-code";
import type { Ctx } from "./shared.ts";
import {
  appendBounded,
  authStatus,
  childEnv,
  cloudOf,
  configDir,
  couldNotRun,
  errorMessage,
  lastLines,
  stripAnsi,
} from "./shared.ts";

/** How long `/entire login` waits for the code and URL before answering anyway. */
const PROMPT_TIMEOUT_MS = 20_000;
const CODE_RE = /Device code:[ \t]*(\S+)[ \t]*\r?\n/;
const URL_RE = /Login URL:[ \t]*\r?\n[ \t]*(https?:\/\/\S+)[ \t]*\r?\n/;
const COMPLETE_RE = /(?:✓\s*)?Login complete[^\n]*/;

const FILE_CHOICE = "Store it in a file";
const KEYRING_CHOICE = "Use the system keyring";

const CLOUD_HINT =
  "In Claude Code on the web, Entire's domains must be allowed in the environment's network settings: " +
  "entire.io, *.entire.io, entire.com and *.entire.com.";

type Ended = { code: number | null; error?: string };

export type Login = {
  proc: HookStream<ProcessSpawnChunk, ProcessSpawnResult>;
  cloud: boolean;
  code?: string;
  url?: string;
  /** What the child printed, without escapes, up to the output cap. */
  output: string;
  /** Set once the child has exited, or could not start. */
  ended?: Ended;
  cancelled: boolean;
  /** `/entire login` has answered while the child still ran: what follows is told by toast. */
  answered: boolean;
  /** Resolves once the code and URL are known or the child has ended. */
  prompted: Promise<void>;
};

function approvalText(login: Login): string {
  return `Open ${login.url} in your browser and confirm code ${login.code}. Waiting for approval…`;
}

/** The end of what the child printed, less the code, URL and waiting lines already shown. */
function errorTail(login: Login): string {
  const lines = login.output
    .replace(/Waiting for approval…[ \t]*/g, "\n")
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter((line) => line && !/^(Device code|Login URL):/.test(line) && line !== login.url);
  return lastLines(lines.join("\n"), 5);
}

/** A toast or transcript note is one line. */
function oneLine(text: string): string {
  return text.replace(/:\s*\r?\n\s*/g, ": ").replace(/\s*\r?\n\s*/g, " · ");
}

function failureText(login: Login, bin: string): string {
  const ended = login.ended;
  let text: string;
  if (ended?.error !== undefined) {
    text = couldNotRun(bin, ended.error);
  } else {
    const tail = errorTail(login) || `exited with code ${ended?.code ?? "unknown"}`;
    text = `Entire login failed:\n${tail}`;
  }
  return login.cloud ? `${text}\n${CLOUD_HINT}` : text;
}

function successText(login: Login): string {
  const line = COMPLETE_RE.exec(login.output)?.[0]?.trim();
  return `Entire: ${line || "✓ Login complete."}`;
}

function startLogin($: EngineInterface, ctx: Ctx, cloud: boolean, fileStore: boolean): Login {
  const proc = $.process.spawn({ argv: [ctx.bin, "login", "--device"], env: childEnv(fileStore) });
  let markPrompted!: () => void;
  const login: Login = {
    proc,
    cloud,
    output: "",
    cancelled: false,
    answered: false,
    prompted: new Promise<void>((resolve) => {
      markPrompted = resolve;
    }),
  };
  ctx.login = login;

  // One loop reads the child for its whole life: it picks the code and URL
  // out of what the CLI prints, and reports however the child ends.
  void (async () => {
    let ended: Ended = { code: null };
    let prompted = false;
    try {
      while (true) {
        const step = await proc.next();
        if (step.done) {
          ended = { code: step.value?.code ?? null };
          break;
        }
        login.output = appendBounded(login.output, stripAnsi(step.value.text));
        login.code ??= CODE_RE.exec(login.output)?.[1];
        login.url ??= URL_RE.exec(login.output)?.[1];
        if (login.code && login.url && !prompted) {
          prompted = true;
          markPrompted();
          // The command gave up waiting before the code came: say it now.
          if (login.answered && !login.cancelled) {
            $.ui.toast(`Entire: ${approvalText(login)}`, { timeoutMs: 30_000 });
            $.ui.log(`Entire: ${approvalText(login)}`);
          }
        }
      }
    } catch (err) {
      ended = { code: null, error: errorMessage(err) };
    } finally {
      login.ended = ended;
      markPrompted();
      if (ctx.login === login) ctx.login = undefined;
      // Once the person has the code (or the command has answered), the
      // outcome is a follow-up; before that it is the command's own answer.
      if ((prompted || login.answered) && !login.cancelled) {
        const text = oneLine(ended.code === 0 ? successText(login) : failureText(login, ctx.bin));
        $.ui.toast(text, { timeoutMs: 10_000 });
        $.ui.log(text);
      }
    }
  })();

  return login;
}

/**
 * Stops a pending login (session end, `/entire logout`), and any login still
 * being set up: one that has not started its child yet starts nothing.
 * Answers whether a login child was waiting.
 */
export async function cancelLogin(ctx: Ctx): Promise<boolean> {
  ctx.loginEpoch += 1;
  const login = ctx.login;
  if (!login) return false;
  ctx.login = undefined;
  login.cancelled = true;
  try {
    await login.proc.return(undefined as never);
  } catch {
    // The child may have exited already.
  }
  return true;
}

const ALREADY_STARTING = "An Entire login is already starting: run `/entire login` again in a moment to see its code.";
const LOGGED_OUT_MEANWHILE = "Entire login not started: you logged out meanwhile. Run `/entire login` again to log in.";

export async function loginCommand($: EngineInterface, ctx: Ctx): Promise<string> {
  // A logout (or session end) while this checks or asks moves the epoch.
  const epoch = ctx.loginEpoch;
  const pending = ctx.login;
  if (pending) {
    return pending.code && pending.url
      ? `An Entire login is already waiting for approval. ${approvalText(pending)}`
      : ALREADY_STARTING;
  }

  let envToken: string | undefined;
  try {
    envToken = await $.env.get("ENTIRE_TOKEN");
  } catch {
    envToken = undefined;
  }
  if (envToken) {
    return "ENTIRE_TOKEN is set in this environment, and it overrides any saved Entire login: unset it to use `/entire login`.";
  }

  const cloud = await cloudOf($, ctx);
  const auth = await authStatus($, ctx, cloud);
  if (auth.kind === "in") {
    return `Already logged in to Entire as ${auth.who}. Run \`/entire logout\` first to log in as someone else.`;
  }
  // No question about where to keep a login that cannot start.
  if (auth.kind === "error" && auth.unrunnable) return auth.detail;

  let fileStore = cloud;
  let saved = "";
  if (!cloud) {
    const config = await keyringUnlikely($);
    if (config !== false) {
      let answer: string;
      try {
        answer = await $.ui.ask(
          "No D-Bus session was found, so Entire may not be able to keep your login in a system keyring. Where should it keep it?",
          { header: "Entire login", options: [FILE_CHOICE, KEYRING_CHOICE] },
        );
      } catch {
        // Dismissed, or `-p` with no one to ask: starting anyway could waste the approval.
        return (
          "Entire login not started: this machine seems to have no system keyring, and where to keep the login was not chosen. " +
          'Run `/entire login` again and pick, or put {"token_store": "file"} in the Entire config.json first.'
        );
      }
      if (ctx.loginEpoch !== epoch) return LOGGED_OUT_MEANWHILE;
      if (answer === FILE_CHOICE) {
        fileStore = true;
        saved = await rememberFileStore($, config);
      } else if (answer !== KEYRING_CHOICE) {
        return "Entire login not started.";
      }
    }
  }
  // A choice that could not be saved is said whatever the answer: this
  // session will not ask again (ENTIRE_TOKEN_STORE is set now).
  const withSaved = (text: string) => (saved ? `${saved}\n${text}` : text);
  if (ctx.loginEpoch !== epoch) return withSaved(LOGGED_OUT_MEANWHILE);
  // Another /entire login may have started one while this one checked or asked.
  if (ctx.login) return withSaved(ALREADY_STARTING);

  const login = startLogin($, ctx, cloud, fileStore);
  const timer = new AbortController();
  await Promise.race([
    login.prompted,
    $.clock.sleep(PROMPT_TIMEOUT_MS, { signal: timer.signal }).then(
      () => undefined,
      () => undefined,
    ),
  ]);
  timer.abort();

  if (login.ended && !(login.code && login.url)) {
    return withSaved(login.ended.code === 0 ? successText(login).replace(/^Entire: /, "") : failureText(login, ctx.bin));
  }
  login.answered = true;
  if (login.code && login.url) return withSaved(approvalText(login));
  const tail = lastLines(login.output, 5);
  return withSaved(
    "Still starting `entire login`: the code and URL will show here as soon as it prints them." +
      (tail ? `\nSo far it printed:\n${tail}` : ""),
  );
}

/**
 * Whether the CLI's default keyring most likely cannot work here and nothing
 * has chosen a store yet: Linux or WSL, no D-Bus session (the Secret Service
 * the CLI uses on Linux talks D-Bus), no ENTIRE_TOKEN_STORE, and no
 * "token_store" in config.json. Answers false, or the config.json path to
 * save a choice in (undefined when it cannot be found).
 */
async function keyringUnlikely($: EngineInterface): Promise<false | string | undefined> {
  try {
    const { platform } = await $.session.info();
    if (platform !== "linux" && platform !== "wsl") return false;
    if (await $.env.get("DBUS_SESSION_BUS_ADDRESS")) return false;
    if (await $.env.get("ENTIRE_TOKEN_STORE")) return false;
    const path = await configPath($);
    if (path && (await $.fs.exists(path))) {
      const parsed = parseConfig(await $.fs.read(path));
      if (parsed === undefined || "token_store" in parsed) return false;
    }
    return path;
  } catch {
    return false;
  }
}

/** The CLI's config.json, in its config directory (shared.ts configDir). */
async function configPath($: EngineInterface): Promise<string | undefined> {
  const dir = await configDir($);
  return dir === undefined ? undefined : `${dir}/config.json`;
}

/** A config.json's object, or undefined when it is not one (then it is left alone). */
function parseConfig(text: string): Record<string, unknown> | undefined {
  try {
    const parsed: unknown = JSON.parse(text);
    return typeof parsed === "object" && parsed !== null && !Array.isArray(parsed)
      ? (parsed as Record<string, unknown>)
      : undefined;
  } catch {
    return undefined;
  }
}

/**
 * Saves the file choice as "token_store" in config.json, so the login stays
 * findable by every later `entire` (Claude's commands, hooks, git-remote-entire),
 * and sets ENTIRE_TOKEN_STORE for this session either way. Answers a line for
 * the person when the choice could not be saved.
 */
async function rememberFileStore($: EngineInterface, path: string | undefined): Promise<string> {
  // The child gets it in its own environment regardless; a held or refused
  // set only means the rest of this session will not find the login.
  let sessionKeeps: boolean;
  try {
    sessionKeeps = (await $.env.set("ENTIRE_TOKEN_STORE", "file")).deny === undefined;
  } catch {
    sessionKeeps = false;
  }
  const where = path ?? "the Entire config.json";
  const unsaved = sessionKeeps
    ? `Entire will keep this login in a file for this session only: put {"token_store": "file"} in ${where} so later sessions find it.`
    : `Entire will keep this login in a file, but later \`entire\` commands will not find it until you put {"token_store": "file"} in ${where}.`;
  if (!path) return unsaved;
  try {
    if (!(await $.fs.exists(path))) {
      const created = await $.fs.write(path, '{"token_store":"file"}\n', { ifVersion: 0 });
      if (created.isSet) return savedNote(path);
      // Another writer created it meanwhile: add to what it wrote.
    }
    return (await mergeFileStore($, path)) ? savedNote(path) : unsaved;
  } catch {
    return unsaved;
  }
}

/**
 * Adds "token_store": "file" to an existing config.json, keeping its other
 * keys. Every `entire` reads the file, and a plain write can leave it empty or
 * half written (for good, when it fails), so the new text goes to a temporary
 * file of this writer's own, created exclusively, and lands by rename; only
 * while config.json still stands as it was read: when another writer changed
 * it meanwhile, nothing is replaced, and it counts as saved only if that
 * writer set the file store too. Answers whether the file store is set.
 */
async function mergeFileStore($: EngineInterface, path: string): Promise<boolean> {
  const before = await $.fs.stat(path);
  // The CLI refuses a linked config.json; leave one alone.
  if (before.isLink) return false;
  const parsed = parseConfig(await $.fs.read(path));
  if (parsed === undefined) return false;
  if (parsed.token_store === "file") return true;
  const tmp = `${path}.${uniqueSuffix()}.tmp`;
  let written = false;
  try {
    const created = await $.fs.write(tmp, `${JSON.stringify({ ...parsed, token_store: "file" }, null, 2)}\n`, { ifVersion: 0 });
    if (!created.isSet) return false;
    written = true;
    const now = await $.fs.stat(path);
    if (now.isLink || !sameFile(before, now)) {
      return parseConfig(await $.fs.read(path))?.token_store === "file";
    }
    await $.fs.rename(tmp, path);
    written = false;
    return true;
  } finally {
    // Only this writer's own temporary file, never another's.
    if (written) await $.fs.remove(tmp).catch(() => undefined);
  }
}

/** A name no other writer, in this session or another, picks at the same time. */
function uniqueSuffix(): string {
  return `${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`;
}

type FileStamp = { version?: number; mtimeMs: number; size: number };

/** Whether a file still stands as it did: by version where the engine gives one, else by time and size. */
function sameFile(a: FileStamp, b: FileStamp): boolean {
  if (a.version !== undefined && b.version !== undefined) return a.version === b.version;
  return a.mtimeMs === b.mtimeMs && a.size === b.size;
}

function savedNote(path: string): string {
  return `Entire will keep your login in a file: "token_store": "file" is now set in ${path}.`;
}
