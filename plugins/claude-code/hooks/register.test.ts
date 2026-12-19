// Runs under `claude plugin test plugins/claude-code`: the engine loads the
// plugin from this folder, and the hooks a test registers on `on` sit beneath
// it, standing for the engine (the `entire` children, the clock, the status
// line, the environment).

import type { On, ProcessRunResult, ProcessSpawnChunk, ProcessSpawnResult } from "claude-code";
import type { Engine } from "claude-code/testing";
import { expect, mock, test } from "claude-code/testing";

const SID = "485eb122-4480-4a41-be3d-4106003f5f18";
const TOOL = "mcp__entire__stream";

// What `entire stream` prints once a session's stream starts (agentrun's
// liveLink): its link, then streaming once Entire has acked it.
function linkLine(id: string): string {
  return `entire stream: live: session ${id} at https://api.example.test/api/v0/repos/r1/stream/sessions/${id}/events\n`;
}
const STARTING_LINE = "entire stream: starting (streaming follows once Entire has the session)\n";
const STREAMING_LINE = "entire stream: streaming\n";
function liveLine(id: string): string {
  return linkLine(id) + STREAMING_LINE;
}

// What `entire login` prints without a terminal, up to where it waits.
const LOGIN_URL = "https://auth.example.test/cli/auth?user_code=ABCD-EFGH";
const DEVICE_LINES = ["Device code: ABCD-EFGH\n", `Login URL:\n  ${LOGIN_URL}\n\n`, "Waiting for approval… "];

const LOGGED_OUT = JSON.stringify({ logged_in: false });
const LOGGED_IN = JSON.stringify({ logged_in: true, user: "github:octocat", display_name: "Octo Cat" });

type Child = {
  /** Writes a piece to the child's stdout. */
  push: (text: string) => void;
  /** Ends the child on its own, with this exit code. */
  exit: (code: number) => void;
  /** Whether the child is gone: it exited, or the plugin ended it. */
  readonly closed: boolean;
  run: (signal: AbortSignal) => AsyncGenerator<ProcessSpawnChunk, ProcessSpawnResult>;
};

// A child that prints `pieces`, then waits for more until it exits or is ended.
function child(pieces: string[] = [], exitCode?: number): Child {
  const queue: string[] = [...pieces];
  let code: number | undefined = exitCode;
  let closed = false;
  let wake: (() => void) | undefined;
  const poke = () => {
    wake?.();
    wake = undefined;
  };
  return {
    push(text) {
      queue.push(text);
      poke();
    },
    exit(c) {
      code = c;
      poke();
    },
    get closed() {
      return closed;
    },
    async *run(signal) {
      // Ending the stream aborts the dispatch: the child is killed.
      signal.addEventListener("abort", poke);
      try {
        while (true) {
          if (signal.aborted) return { code: null, signal: "SIGTERM" };
          const text = queue.shift();
          if (text !== undefined) {
            yield { stream: "stdout", text };
            continue;
          }
          if (code !== undefined) return { code, signal: null };
          await new Promise<void>((resolve) => {
            wake = resolve;
          });
        }
      } finally {
        closed = true;
      }
    },
  };
}

// A binary that cannot be started: the stream's first pull rejects.
function unstartable(message: string): Child {
  return {
    push() {},
    exit() {},
    closed: true,
    async *run() {
      throw new Error(message);
    },
  };
}

type Ran = Partial<ProcessRunResult> | Error;

type World = {
  statuses: (string | undefined)[];
  logs: string[];
  toasts: string[];
  spawned: (readonly string[])[];
  spawnEnv: (Record<string, string> | undefined)[];
  runs: { argv: readonly string[]; env?: Record<string, string> }[];
  /** What `entire <args>` answers, by its arguments joined with spaces. */
  answers: Record<string, Ran>;
  registered: { name: string; immediate?: boolean; argumentHint?: string }[];
  registeredTools: { name: string; inputSchema?: unknown }[];
  /** Registrations in the order made, `command:<name>` or `tool:<name>`. */
  order: string[];
  /** When set, $.command.register throws this, as when another plugin holds the name. */
  commandRegisterError?: string;
  /** When set, $.prompt.submit throws this, as under -p. */
  submitError?: string;
  submitted: string[];
  envSets: [string, string | undefined][];
  env: Record<string, string>;
  files: Set<string>;
  hookEnv: Record<string, string>;
  /** What session.info reports as the platform. */
  platform: "macos" | "windows" | "wsl" | "linux" | "unknown";
  /** What $.ui.ask answers: a label, or an Error to reject with (dismissed, -p). */
  askAnswer?: string | Error;
  asked: { question: string; options: unknown }[];
  /** File contents $.fs.read returns; a path here also exists. */
  contents: Record<string, string>;
  writes: [string, string][];
  /** Paths that are symbolic links. */
  links: Set<string>;
  /** Variables whose $.env.set the engine holds, with why. */
  envDeny: Record<string, string>;
  sessionId: string;
};

// The engine beneath the plugin: each spawn takes the next of `children`,
// each run answers from `answers`.
function world(on: On, children: Child[], sessionId = SID): World {
  const w: World = {
    statuses: [],
    logs: [],
    toasts: [],
    spawned: [],
    spawnEnv: [],
    runs: [],
    answers: { "auth status --json": { stdout: LOGGED_OUT } },
    registered: [],
    registeredTools: [],
    order: [],
    submitted: [],
    envSets: [],
    env: {},
    files: new Set(),
    hookEnv: { CLAUDE_PLUGIN_DATA: "/data/entire" },
    platform: "macos",
    asked: [],
    contents: {},
    writes: [],
    links: new Set(),
    envDeny: {},
    sessionId,
  };
  on("session.id", () => ({ value: w.sessionId }));
  on("session.info", () => ({ value: { transcriptPath: "", platform: w.platform } }));
  // $.ui.ask is a tool.call of AskUserQuestion beneath the plugin.
  on("tool.call", { tool: "AskUserQuestion" }, (_, e) => {
    const q = e.questions[0];
    w.asked.push({ question: q?.question ?? "", options: q?.options.map((o) => o.label) });
    if (w.askAnswer instanceof Error) throw w.askAnswer;
    if (w.askAnswer === undefined) throw new Error("unexpected ui.ask");
    return { result: { questions: e.questions, answers: { [q?.question ?? ""]: w.askAnswer } } };
  });
  on("fs.read", (_, e) => {
    const text = w.contents[e.path];
    if (text === undefined) throw new Error(`ENOENT: ${e.path}`);
    return { value: text };
  });
  on("fs.write", (_, e) => {
    w.writes.push([e.path, e.text]);
    w.contents[e.path] = e.text;
    return { value: e.ifVersion !== undefined ? { isSet: true, version: 1 } : undefined };
  });
  on("fs.stat", (_, e) => {
    const text = w.contents[e.path];
    if (text === undefined) throw new Error(`ENOENT: ${e.path}`);
    return { value: { kind: "file", size: text.length, mtimeMs: 0, isLink: w.links.has(e.path) } };
  });
  on("fs.rename", (_, e) => {
    const text = w.contents[e.from];
    if (text === undefined) throw new Error(`ENOENT: ${e.from}`);
    delete w.contents[e.from];
    w.contents[e.to] = text;
    return { value: undefined };
  });
  on("fs.remove", (_, e) => {
    delete w.contents[e.path];
    return { value: undefined };
  });
  on("ui.status", (_, e) => {
    w.statuses.push(e.text);
    return { value: undefined };
  });
  on("ui.log", (_, e) => {
    w.logs.push(e.text);
    return { value: undefined };
  });
  on("ui.toast", (_, e) => {
    w.toasts.push(e.text);
    return { value: undefined };
  });
  on("command.register", (_, e) => {
    w.order.push(`command:${e.name}`);
    if (w.commandRegisterError) throw new Error(w.commandRegisterError);
    w.registered.push(e);
    return { value: { command: e.name } };
  });
  on("tool.register", (_, e) => {
    w.order.push(`tool:${e.name}`);
    w.registeredTools.push(e);
    return { value: { tool: `mcp__entire__${e.name}` } };
  });
  on("prompt.submit", (_, e) => {
    if (w.submitError) throw new Error(w.submitError);
    w.submitted.push(e.text);
    return { text: e.text };
  });
  on("env.get", (_, e) => ({ value: w.env[e.name] }));
  on("env.set", (_, e) => {
    const deny = w.envDeny[e.name];
    if (deny !== undefined) return { value: { deny } };
    w.envSets.push([e.name, e.value]);
    if (e.value === undefined) delete w.env[e.name];
    else w.env[e.name] = e.value;
    return { value: {} };
  });
  on("fs.exists", (_, e) => ({ value: w.files.has(e.path) || e.path in w.contents }));
  on("process.hookEnv", () => ({ value: w.hookEnv }));
  on("session.start", (_, e) => ({ cwd: e.cwd }));
  on("session.end", (_, e) => ({ sessionId: e.sessionId }));
  on("process.run", (_, e) => {
    w.runs.push({ argv: e.argv, env: e.init?.env });
    const ran = w.answers[e.argv.slice(1).join(" ")];
    if (ran instanceof Error) throw ran;
    if (!ran) throw new Error(`unexpected run: ${e.argv.join(" ")}`);
    return {
      value: { exitCode: 0, stdout: "", stderr: "", isStdoutTruncated: false, isStderrTruncated: false, ...ran },
    };
  });
  on("process.spawn", async function* (_, e, next) {
    w.spawned.push(e.argv);
    w.spawnEnv.push(e.env);
    const c = children.shift();
    if (!c) throw new Error(`unexpected spawn: ${e.argv.join(" ")}`);
    // A stand-in for a call on $ answers { value }: here, how the child ended.
    return { value: yield* c.run(next.signal) };
  });
  return w;
}

function entire($: Engine, args: string, origin: { kind: "composer" } | { kind: "peer" } = { kind: "composer" }) {
  return $.command.run({
    command: "entire",
    args,
    origin,
    presentation: { isFullscreen: false, columns: 100 },
  });
}

function end($: Engine, reason: "clear" | "resume" | "prompt_input_exit", sessionId: string) {
  return $.session.end({ reason, sessionId, resume: { id: sessionId } });
}

function start($: Engine) {
  return $.session.start({ cwd: "/", surface: "terminal", isInteractive: true });
}

// ---- session start --------------------------------------------------------

test("registers /entire and the stream tool, /entire last", async ($, on) => {
  const w = world(on, []);

  await start($);
  expect(w.registered.map((r) => [r.name, r.immediate])).toEqual([["entire", true]]);
  expect(w.registered[0]?.argumentHint).toMatch(/login/);
  expect(w.registeredTools.map((t) => t.name)).toEqual(["stream"]);
  expect(w.order).toEqual(["tool:stream", "command:entire"]);
  expect(w.toasts).toEqual([]);
});

test("says so when another plugin already holds /entire", async ($, on) => {
  const w = world(on, []);
  w.commandRegisterError = '"/entire" refused: the plugin entire-stream registered it already';

  await start($);
  expect(w.registeredTools.map((t) => t.name)).toEqual(["stream"]);
  expect(w.toasts.length).toBe(1);
  expect(w.toasts[0]).toMatch(/could not add \/entire/);
  expect(w.toasts[0]).toMatch(/entire-stream/);
  expect(w.logs.some((m) => m.includes("disable it in /plugin"))).toBe(true);
});

test("uses the CLI the SessionStart script installed and puts it on PATH", async ($, on) => {
  const w = world(on, []);
  w.files.add("/data/entire/bin/entire");
  w.env.PATH = "/usr/bin:/bin";
  w.answers["status"] = { stdout: "ok\n" };

  await start($);
  expect(w.env.PATH).toBe("/data/entire/bin:/usr/bin:/bin");
  await entire($, "status");
  expect(w.runs[0]?.argv[0]).toBe("/data/entire/bin/entire");
});

test("an entire already on PATH wins over the plugin's copy", async ($, on) => {
  const w = world(on, []);
  w.files.add("/data/entire/bin/entire");
  w.files.add("/opt/homebrew/bin/entire");
  w.env.PATH = "/usr/bin:/opt/homebrew/bin";
  w.answers["status"] = { stdout: "ok\n" };

  await start($);
  expect(w.envSets.filter(([name]) => name === "PATH")).toEqual([]);
  await entire($, "status");
  expect(w.runs[0]?.argv[0]).toBe("entire");
});

test("keeps entire from PATH when the plugin installed no copy", async ($, on) => {
  const w = world(on, []);
  w.env.PATH = "/usr/bin";
  w.answers["status"] = { stdout: "ok\n" };

  await start($);
  expect(w.envSets).toEqual([]);
  await entire($, "status");
  expect(w.runs[0]?.argv[0]).toBe("entire");
});

test("a configured binary wins over the installed copy", { options: { entireBinary: " /opt/entire " } }, async ($, on) => {
  const w = world(on, []);
  w.files.add("/data/entire/bin/entire");
  w.answers["status"] = { stdout: "ok\n" };

  await start($);
  await entire($, "status");
  expect(w.runs[0]?.argv[0]).toBe("/opt/entire");
  expect(w.envSets).toEqual([]);
});

test("in the cloud, Claude's own entire commands keep their login in a file", async ($, on) => {
  const w = world(on, []);
  w.env.CLAUDE_CODE_REMOTE = "true";

  await start($);
  expect(w.envSets).toContainEqual(["ENTIRE_TOKEN_STORE", "file"]);
});

// ---- /entire, /entire status ---------------------------------------------

for (const args of ["", "status", "  STATUS "]) {
  test(`/entire ${JSON.stringify(args)} shows the login and entire status`, async ($, on) => {
    const w = world(on, []);
    w.answers["auth status --json"] = { stdout: LOGGED_IN };
    w.answers["status"] = { stdout: "\u001b[32m●\u001b[0m enabled (manual-commit)\n" };

    const res = await entire($, args);
    expect(res.text).toMatch(/^Logged in to Entire as Octo Cat\./);
    expect(res.text).toMatch(/● enabled \(manual-commit\)/);
    expect(res.text).not.toMatch(/\u001b/);
    expect(res.text).toMatch(/Usage: .*\/entire login/);
    expect(w.runs.every((r) => r.env?.ENTIRE_NO_AUTO_UPDATE === "1")).toBe(true);
    expect(w.runs.some((r) => r.env?.ENTIRE_TOKEN_STORE)).toBe(false);
  });
}

test("/entire status says when nobody is logged in", async ($, on) => {
  const w = world(on, []);
  w.answers["status"] = { stdout: "○ not set up\n" };

  const res = await entire($, "");
  expect(res.text).toMatch(/^Not logged in to Entire: run `\/entire login`\./);
  expect(res.text).toMatch(/○ not set up/);
});

test("/entire status explains a CLI that will not run", async ($, on) => {
  const w = world(on, []);
  w.answers["auth status --json"] = new Error("ENOENT: entire");
  w.answers["status"] = new Error("ENOENT: entire");

  const res = await entire($, "");
  expect(res.text).toMatch(/Could not run `entire`/);
  expect(res.text).toMatch(/\/config \(entire: Entire binary\)/);
  // Said once, not once per command.
  expect(res.text?.split("Could not run").length).toBe(2);
});

test("/entire status reports a login check that errors", async ($, on) => {
  const w = world(on, []);
  w.answers["auth status --json"] = { exitCode: 1, stdout: "", stderr: "Error: config is corrupt\n" };
  w.answers["status"] = { stdout: "ok\n" };

  expect((await entire($, "")).text).toMatch(/Could not check the Entire login: Error: config is corrupt/);
});

// ---- /entire help -----------------------------------------------------------

test("/entire help lists the plugin's commands and the CLI's command map", async ($, on) => {
  const w = world(on, []);
  w.answers["agent-help"] = { stdout: "Entire's CLI is the source of truth for its own usage.\n  checkpoint  Inspect\n" };

  const res = await entire($, "help");
  expect(res.text).toMatch(/\/entire login/);
  expect(res.text).toMatch(/\/entire stream/);
  expect(res.text).toMatch(/source of truth for its own usage/);
  expect(w.runs.map((r) => r.argv)).toEqual([["entire", "agent-help"]]);
});

// ---- /entire login --------------------------------------------------------

test("/entire login answers with the code and URL, then reports success", async ($, on) => {
  const c = child(DEVICE_LINES);
  const w = world(on, [c]);
  const clock = mock.clock(on);

  const res = await entire($, "login");
  expect(res.text).toBe(`Open ${LOGIN_URL} in your browser and confirm code ABCD-EFGH. Waiting for approval…`);
  expect(w.spawned).toEqual([["entire", "login", "--device"]]);
  expect(w.spawnEnv[0]?.ENTIRE_TOKEN_STORE).toBeUndefined();
  expect(c.closed).toBe(false);

  // A second /entire login while the first waits starts nothing.
  const again = await entire($, "login");
  expect(again.text).toMatch(/already waiting for approval/);
  expect(again.text).toMatch(/ABCD-EFGH/);
  expect(w.spawned.length).toBe(1);

  c.push("✓ Login complete.\n");
  c.exit(0);
  await clock.settle();
  expect(w.toasts).toEqual(["Entire: ✓ Login complete."]);
  expect(w.logs).toEqual(["Entire: ✓ Login complete."]);

  // Done: the next login starts fresh (and finds the person logged in).
  w.answers["auth status --json"] = { stdout: LOGGED_IN };
  expect((await entire($, "login")).text).toMatch(/Already logged in to Entire as Octo Cat/);
});

test("/entire login reports a failed approval with the error and no repeat of the code", async ($, on) => {
  const c = child(DEVICE_LINES);
  const w = world(on, [c]);
  const clock = mock.clock(on);

  await entire($, "login");
  c.push("\nError: complete login: access denied\n");
  c.exit(1);
  await clock.settle();
  expect(w.toasts.length).toBe(1);
  expect(w.toasts[0]).toMatch(/^Entire login failed: Error: complete login: access denied$/);
  expect(w.toasts[0]).not.toMatch(/\n/);
  expect(w.toasts[0]).not.toMatch(/ABCD-EFGH/);
});

test("/entire login in the cloud keeps the login in a file and hints at network settings", async ($, on) => {
  const c = child(DEVICE_LINES);
  const w = world(on, [c]);
  w.env.CLAUDE_CODE_REMOTE = "true";
  const clock = mock.clock(on);

  await entire($, "login");
  expect(w.spawnEnv[0]?.ENTIRE_TOKEN_STORE).toBe("file");
  expect(w.runs.every((r) => r.env?.ENTIRE_TOKEN_STORE === "file")).toBe(true);

  c.push("Error: CONNECT tunnel failed, response 403\n");
  c.exit(1);
  await clock.settle();
  expect(w.toasts[0]).toMatch(/CONNECT tunnel failed/);
  expect(w.toasts[0]).toMatch(/entire\.io, \*\.entire\.io, entire\.com and \*\.entire\.com/);
});

// ---- /entire login: where the login is kept ---------------------------------

const CONFIG = "/home/u/.config/entire/config.json";
const FILE_CHOICE = "Store it in a file";
const KEYRING_CHOICE = "Use the system keyring";

// Linux with no D-Bus session: the CLI's keyring most likely cannot work.
function noKeyring(w: World): void {
  w.platform = "linux";
  w.env.HOME = "/home/u";
}

test("/entire login on Linux without D-Bus asks, and a file choice is kept in config.json", async ($, on) => {
  const w = world(on, [child(DEVICE_LINES)]);
  noKeyring(w);
  w.askAnswer = FILE_CHOICE;
  mock.clock(on);

  const res = await entire($, "login");
  expect(w.asked.length).toBe(1);
  expect(w.asked[0]?.options).toEqual([FILE_CHOICE, KEYRING_CHOICE]);
  expect(w.spawnEnv[0]?.ENTIRE_TOKEN_STORE).toBe("file");
  expect(w.writes).toEqual([[CONFIG, '{"token_store":"file"}\n']]);
  expect(w.envSets).toContainEqual(["ENTIRE_TOKEN_STORE", "file"]);
  expect(res.text).toMatch(/^Entire will keep your login in a file: "token_store": "file" is now set in .*config\.json\.\nOpen https:\/\//);
});

test("/entire login keeps an existing config.json's settings when it adds the file store", async ($, on) => {
  const w = world(on, [child(DEVICE_LINES)]);
  noKeyring(w);
  w.contents[CONFIG] = '{"no_auto_update":true}\n';
  w.askAnswer = FILE_CHOICE;
  mock.clock(on);

  await entire($, "login");
  expect(JSON.parse(w.contents[CONFIG] ?? "")).toEqual({ no_auto_update: true, token_store: "file" });
});

test("/entire login asks on WSL without D-Bus too", async ($, on) => {
  const w = world(on, [child(DEVICE_LINES)]);
  noKeyring(w);
  w.platform = "wsl";
  w.askAnswer = FILE_CHOICE;
  mock.clock(on);

  await entire($, "login");
  expect(w.asked.length).toBe(1);
  expect(w.spawnEnv[0]?.ENTIRE_TOKEN_STORE).toBe("file");
});

test("/entire login keeps the file choice where ENTIRE_CONFIG_DIR points", async ($, on) => {
  const w = world(on, [child(DEVICE_LINES)]);
  noKeyring(w);
  w.env.ENTIRE_CONFIG_DIR = "/srv/entire/";
  w.contents["/srv/entire/config.json"] = '{"no_auto_update":true}';
  w.askAnswer = FILE_CHOICE;
  mock.clock(on);

  const res = await entire($, "login");
  expect(JSON.parse(w.contents["/srv/entire/config.json"] ?? "")).toEqual({ no_auto_update: true, token_store: "file" });
  expect(w.contents[CONFIG]).toBeUndefined();
  // Replaced by rename, never rewritten in place.
  expect(w.writes.map(([path]) => path)).toEqual(["/srv/entire/config.json.tmp"]);
  expect(res.text).toMatch(/^Entire will keep your login in a file: "token_store": "file" is now set in .*config\.json\.\nOpen https:\/\//);
});

test("/entire login saves nothing under a relative ENTIRE_CONFIG_DIR, and says so", async ($, on) => {
  const w = world(on, [child(DEVICE_LINES)]);
  noKeyring(w);
  w.env.ENTIRE_CONFIG_DIR = "conf";
  w.askAnswer = FILE_CHOICE;
  mock.clock(on);

  const res = await entire($, "login");
  expect(w.writes).toEqual([]);
  expect(w.spawnEnv[0]?.ENTIRE_TOKEN_STORE).toBe("file");
  expect(res.text).toMatch(/^Entire will keep this login in a file for this session only: put \{"token_store": "file"\} in the Entire config\.json/);
  expect(res.text).toMatch(/\nOpen https:\/\//);
});

test("/entire login leaves a linked config.json alone", async ($, on) => {
  const w = world(on, [child(DEVICE_LINES)]);
  noKeyring(w);
  w.contents[CONFIG] = "{}";
  w.links.add(CONFIG);
  w.askAnswer = FILE_CHOICE;
  mock.clock(on);

  const res = await entire($, "login");
  expect(w.writes).toEqual([]);
  expect(res.text).toMatch(new RegExp(`for this session only: put .* in ${CONFIG}`));
});

test("/entire login says a choice it could not keep even when the login fails", async ($, on) => {
  const w = world(on, [child(["Error: start login: dial tcp: no route to host\n"], 1)]);
  noKeyring(w);
  delete w.env.HOME;
  w.envDeny.ENTIRE_TOKEN_STORE = "held by the organization's settings";
  w.askAnswer = FILE_CHOICE;
  mock.clock(on);

  const res = await entire($, "login");
  expect(res.text).toMatch(/^Entire will keep this login in a file, but later `entire` commands will not find it/);
  expect(res.text).toMatch(/\nEntire login failed:/);
});

test("/entire login asks nothing when the CLI cannot run", async ($, on) => {
  const w = world(on, []);
  noKeyring(w);
  w.answers["auth status --json"] = new Error("ENOENT: entire");
  mock.clock(on);

  const res = await entire($, "login");
  expect(w.asked).toEqual([]);
  expect(w.spawned).toEqual([]);
  expect(res.text).toMatch(/^Could not run `entire`:/);
});

test("/entire login with the keyring chosen starts the default login and saves nothing", async ($, on) => {
  const w = world(on, [child(DEVICE_LINES)]);
  noKeyring(w);
  w.askAnswer = KEYRING_CHOICE;
  mock.clock(on);

  await entire($, "login");
  expect(w.spawned.length).toBe(1);
  expect(w.spawnEnv[0]?.ENTIRE_TOKEN_STORE).toBeUndefined();
  expect(w.writes).toEqual([]);
});

test("/entire login starts nothing when the question is dismissed or cannot be asked", async ($, on) => {
  const w = world(on, [child(DEVICE_LINES)]);
  noKeyring(w);
  w.askAnswer = new Error("no one to ask");
  mock.clock(on);

  const res = await entire($, "login");
  expect(w.spawned).toEqual([]);
  expect(res.text).toMatch(/^Entire login not started/);
  expect(res.text).toMatch(/token_store/);
});

test("/entire login starts nothing on a free-text answer", async ($, on) => {
  const w = world(on, [child(DEVICE_LINES)]);
  noKeyring(w);
  w.askAnswer = "not sure";
  mock.clock(on);

  const res = await entire($, "login");
  expect(w.spawned).toEqual([]);
  expect(res.text).toBe("Entire login not started.");
});

for (const [name, setup] of [
  ["macOS", (_w: World) => {}],
  ["Linux with a D-Bus session", (w: World) => {
    noKeyring(w);
    w.env.DBUS_SESSION_BUS_ADDRESS = "unix:path=/run/user/1000/bus";
  }],
  ["Linux with ENTIRE_TOKEN_STORE set", (w: World) => {
    noKeyring(w);
    w.env.ENTIRE_TOKEN_STORE = "keyring";
  }],
  ["Linux whose config.json already chose a store", (w: World) => {
    noKeyring(w);
    w.contents[CONFIG] = '{"token_store":"keyring"}';
  }],
  ["Linux whose config.json does not parse (the CLI refuses it before any login)", (w: World) => {
    noKeyring(w);
    w.contents[CONFIG] = '{"token_store":';
  }],
  ["the cloud", (w: World) => {
    noKeyring(w);
    w.env.CLAUDE_CODE_REMOTE = "true";
  }],
] as const) {
  test(`/entire login does not ask on ${name}`, async ($, on) => {
    const w = world(on, [child(DEVICE_LINES)]);
    setup(w);
    mock.clock(on);

    await entire($, "login");
    expect(w.asked).toEqual([]);
    expect(w.spawned.length).toBe(1);
    expect(w.writes).toEqual([]);
  });
}

test("/entire login answers a child that fails before printing a code", async ($, on) => {
  const w = world(on, [child(["Error: start login: dial tcp: no route to host\n"], 1)]);
  mock.clock(on);

  const res = await entire($, "login");
  expect(res.text).toMatch(/^Entire login failed:\nError: start login: dial tcp/);
  // The answer said it: no toast repeats it.
  expect(w.toasts).toEqual([]);
});

test("/entire login explains a CLI that will not start", async ($, on) => {
  world(on, [unstartable("ENOENT: entire")]);
  mock.clock(on);

  expect((await entire($, "login")).text).toMatch(/^Could not run `entire`: /);
});

test("/entire login stops waiting for the code after a while and shows it when it comes", async ($, on) => {
  const c = child();
  const w = world(on, [c]);
  const clock = mock.clock(on);

  const pending = entire($, "login");
  await clock.advance(20_000);
  expect((await pending).text).toMatch(/^Still starting `entire login`/);
  expect((await entire($, "login")).text).toMatch(/already starting/);

  for (const line of DEVICE_LINES) c.push(line);
  await clock.settle();
  expect(w.toasts).toEqual([`Entire: Open ${LOGIN_URL} in your browser and confirm code ABCD-EFGH. Waiting for approval…`]);
});

test("/entire login does nothing when someone is logged in", async ($, on) => {
  const w = world(on, []);
  w.answers["auth status --json"] = { stdout: LOGGED_IN };

  const res = await entire($, "login");
  expect(res.text).toMatch(/Already logged in to Entire as Octo Cat\. Run `\/entire logout` first/);
  expect(w.spawned.length).toBe(0);
});

test("/entire login says ENTIRE_TOKEN overrides saved logins", async ($, on) => {
  const w = world(on, []);
  w.env.ENTIRE_TOKEN = "secret";

  const res = await entire($, "login");
  expect(res.text).toMatch(/ENTIRE_TOKEN is set/);
  expect(res.text).not.toMatch(/secret/);
  expect(w.spawned.length).toBe(0);
});

test("ending the session cancels a pending login", async ($, on) => {
  const c = child(DEVICE_LINES);
  const w = world(on, [c]);
  const clock = mock.clock(on);

  await entire($, "login");
  await end($, "prompt_input_exit", SID);
  await clock.settle();
  expect(c.closed).toBe(true);
  expect(w.toasts).toEqual([]);
});

test("/clear keeps a pending login: the person may be approving its code", async ($, on) => {
  const c = child(DEVICE_LINES);
  const w = world(on, [c]);
  const clock = mock.clock(on);

  await entire($, "login");
  await end($, "clear", SID);
  await clock.settle();
  expect(c.closed).toBe(false);

  c.push("✓ Login complete.\n");
  c.exit(0);
  await clock.settle();
  expect(w.toasts).toEqual(["Entire: ✓ Login complete."]);
});

test("two /entire login runs at once start one child", async ($, on) => {
  const c = child(DEVICE_LINES);
  const w = world(on, [c]);
  mock.clock(on);

  const [a, b] = await Promise.all([entire($, "login"), entire($, "login")]);
  expect(w.spawned.length).toBe(1);
  expect([a.text, b.text].some((t) => /^Open /.test(t ?? ""))).toBe(true);
});

test("a /entire run the person did not make neither logs in or out nor streams", async ($, on) => {
  const w = world(on, []);
  mock.clock(on);

  for (const args of ["login", "logout", "stream", "stream start"]) {
    expect((await entire($, args, { kind: "peer" })).text).toMatch(/arrived from peer, not from you/);
  }
  expect(w.spawned.length).toBe(0);
  expect(w.runs.length).toBe(0);
  // Stopping or checking is always fine.
  expect((await entire($, "stream off", { kind: "peer" })).text).toBe("This session is not streaming.");
});

test("a hand-off the person did not make vouches for nothing", async ($, on) => {
  world(on, []);
  mock.clock(on);

  const prompt = (await entire($, "create a repo", { kind: "peer" })).context?.[0] ?? "";
  expect(prompt).toMatch(/arrived from peer, not typed by the user/);
  expect(prompt).not.toMatch(/asked for it explicitly/);
});

// ---- /entire logout -------------------------------------------------------

test("/entire logout runs entire logout and shows what it said", async ($, on) => {
  const w = world(on, []);
  w.answers["logout"] = { stdout: "Logged out.\n" };

  expect((await entire($, "logout")).text).toBe("Logged out.");
  expect(w.runs.map((r) => r.argv)).toEqual([["entire", "logout"]]);
});

test("/entire logout reports a failure", async ($, on) => {
  const w = world(on, []);
  w.answers["logout"] = { exitCode: 1, stderr: "Error: keyring locked\n" };

  expect((await entire($, "logout")).text).toMatch(/`entire logout` failed \(exit 1\):\nError: keyring locked/);
});

// ---- /entire <request> ------------------------------------------------------

test("hands any other request to Claude, as a prompt and as context", async ($, on) => {
  const w = world(on, []);
  const clock = mock.clock(on);

  const res = await entire($, "create a repo   for this project");
  expect(res.text).toBe("Asking Claude…");
  expect(res.context?.length).toBe(1);
  const prompt = res.context?.[0] ?? "";
  expect(prompt).toMatch(/"create a repo for this project"/);
  expect(prompt).toMatch(/asked for it explicitly/);
  expect(prompt).toMatch(/entire agent-help <command>/);
  expect(prompt).toMatch(/never guess flags/);
  // Nothing ran: Claude does the work.
  expect(w.runs.length).toBe(0);
  expect(w.spawned.length).toBe(0);

  await clock.settle();
  expect(w.submitted).toEqual([prompt]);
});

test("the hand-off names a configured binary", { options: { entireBinary: "/opt/entire" } }, async ($, on) => {
  world(on, []);
  mock.clock(on);

  const res = await entire($, "list my trails");
  expect(res.context?.[0]).toMatch(/the Entire CLI at `\/opt\/entire`/);
});

test("a refused prompt submission still leaves the context", async ($, on) => {
  const w = world(on, []);
  w.submitError = "no session is bound";
  const clock = mock.clock(on);

  const res = await entire($, "what changed");
  await clock.settle();
  expect(res.context?.[0]).toMatch(/"what changed"/);
  expect(w.submitted).toEqual([]);
});

// ---- /entire stream (ported from entire-stream) -------------------------

test("shows starting until Entire has acked the session, then streaming", async ($, on) => {
  const c = child([STARTING_LINE + linkLine(SID)]);
  const w = world(on, [c]);
  const clock = mock.clock(on);

  await start($);
  const started = await entire($, "stream");
  expect(started.text).toMatch(/^Starting to stream this session/);
  expect(w.statuses.at(-1)).toBe("● streaming (starting)");
  expect((await entire($, "stream")).text).toMatch(/Already starting/);
  expect((await entire($, "stream status")).text).toMatch(/Starting to stream this session/);

  c.push(STREAMING_LINE);
  await clock.settle();
  expect(w.statuses.at(-1)).toBe("● streaming");
  expect((await entire($, "stream status")).text).toMatch(/Streaming this session \(485eb122/);

  expect((await entire($, "stream off")).text).toMatch(/Stopped streaming/);
});

test("takes an older entire-stream's live line (no starting marker) as streaming", async ($, on) => {
  const c = child([linkLine(SID)]);
  const w = world(on, [c]);
  mock.clock(on);

  await start($);
  expect((await entire($, "stream")).text).toMatch(/^Streaming this session/);
  expect(w.statuses.at(-1)).toBe("● streaming");
  expect((await entire($, "stream status")).text).toMatch(/Streaming this session/);
  expect((await entire($, "stream off")).text).toMatch(/Stopped streaming/);
});

test("starts streaming, reports status, and stops cleanly", async ($, on) => {
  const c = child([liveLine(SID)]);
  const w = world(on, [c]);
  mock.clock(on);

  await start($);
  const started = await entire($, "stream");
  expect(started.text).toMatch(/Streaming this session \(485eb122/);
  expect(started.text).toMatch(/conversation so far/);
  expect(started.text).toMatch(/`\/entire stream off`/);
  // The API's event URL is not a page for people: it is not shown.
  expect(started.text).not.toMatch(/api\/v0/);
  expect(w.spawned).toEqual([["entire", "stream", "attach", `claude:${SID}`]]);
  expect(w.statuses.at(-1)).toBe("● streaming");

  expect((await entire($, "stream")).text).toMatch(/Already streaming/);
  expect(w.spawned.length).toBe(1);
  expect((await entire($, "Stream  Status")).text).toMatch(/Streaming this session \(485eb122/);

  expect((await entire($, "stream off")).text).toMatch(/Stopped streaming/);
  expect(c.closed).toBe(true);
  expect(w.statuses.at(-1)).toBeUndefined();
  expect((await entire($, "stream off")).text).toMatch(/not streaming/);
});

test("bare /entire no longer starts streaming", async ($, on) => {
  const w = world(on, []);
  w.answers["status"] = { stdout: "ok\n" };

  await entire($, "");
  expect(w.spawned.length).toBe(0);
});

test("streams with the configured entire binary", { options: { entireBinary: " /opt/entire/bin/entire " } }, async ($, on) => {
  const w = world(on, [child([liveLine("s1")])], "s1");
  mock.clock(on);

  await entire($, "stream");
  expect(w.spawned).toEqual([["/opt/entire/bin/entire", "stream", "attach", "claude:s1"]]);
});

test("in the cloud the stream reads the login from the file store", async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  w.env.CLAUDE_CODE_REMOTE = "true";
  mock.clock(on);

  await entire($, "stream");
  expect(w.spawnEnv[0]?.ENTIRE_TOKEN_STORE).toBe("file");
});

test("explains a binary that cannot be started", async ($, on) => {
  // The kit skips a stand-in that throws, so the plugin reads the kit's own
  // refusal here, not this text: the point is how a rejected first pull reads.
  const w = world(on, [unstartable("ENOENT: entire")], "s1");
  mock.clock(on);

  const res = await entire($, "stream");
  expect(res.text).toMatch(/^Could not run `entire`: /);
  expect(res.text).toMatch(/\/config \(entire: Entire binary\)/);
  expect(w.statuses.at(-1)).toBeUndefined();
  expect((await entire($, "stream status")).text).toMatch(/Not streaming/);
});

const EXPLAINED: [string, string, RegExp][] = [
  ["a session with no transcript yet", "the Claude session to attach: claude: no such Claude session s1 in /tmp/projects\n", /Waiting for the first message.*`\/entire stream`/],
  ["a stream plugin without attach", 'unknown command "attach" for "entire stream"\n', /entire plugin upgrade stream/],
  ["a missing stream plugin", "Usage:\n  entire [flags]\n  entire [command]\n", /entire plugin install stream/],
  ["an entire CLI without redaction-config", "start the live stream: load redaction config: your entire CLI does not support 'entire redaction-config'; upgrade entire\n", /upgrade `entire` to v0\.14\.1/],
  ["a session another run streams", "entire stream: not streaming: session s1 is already being streamed by pid 42: stop that one first, or stream another session\n", /already being streamed by another run/],
];

for (const [name, output, want] of EXPLAINED) {
  test(`explains ${name}`, async ($, on) => {
    const w = world(on, [child([output], 1)], "s1");
    mock.clock(on);

    expect((await entire($, "stream")).text).toMatch(want);
    expect(w.statuses.at(-1)).toBeUndefined();
  });
}

test("shows only the end of other failures", async ($, on) => {
  const lines = Array.from({ length: 20 }, (_, i) => `line ${i}`).join("\n");
  world(on, [child([lines + "\n"], 2)], "s1");
  mock.clock(on);

  const res = await entire($, "stream");
  expect(res.text).toMatch(/Could not start streaming:\nline 15\n/);
  expect(res.text).not.toMatch(/line 14\n/);
});

test("refuses an empty or invalid session ID without spawning", async ($, on) => {
  const w = world(on, [], "");
  mock.clock(on);

  expect((await entire($, "stream")).text).toMatch(/Could not determine a valid Claude session ID/);
  w.sessionId = "../bad id";
  expect((await entire($, "stream")).text).toMatch(/Could not determine a valid Claude session ID/);
  expect(w.spawned.length).toBe(0);
});

for (const reason of ["clear", "resume"] as const) {
  test(`stops on /${reason} and does not stream the next session`, async ($, on) => {
    const c = child([liveLine("s1")]);
    const w = world(on, [c], "s1");
    mock.clock(on);

    await entire($, "stream");
    await end($, reason, "s1");
    expect(c.closed).toBe(true);
    expect(w.statuses.at(-1)).toBeUndefined();
    expect(w.logs.some((m) => m.includes("Run `/entire stream` to stream this one"))).toBe(true);

    w.sessionId = "s2";
    expect((await entire($, "stream status")).text).toMatch(/Not streaming/);
    expect(w.spawned.length).toBe(1);
  });
}

test("ending a session that never streamed says nothing", async ($, on) => {
  const w = world(on, [], "s1");

  await end($, "clear", "s1");
  expect(w.logs).toEqual([]);
  expect(w.statuses).toEqual([]);
  expect(w.toasts).toEqual([]);
});

test("keeps each session's stream apart", async ($, on) => {
  const first = child([liveLine("s1")]);
  const second = child([liveLine("s2")]);
  const w = world(on, [first, second], "s1");
  mock.clock(on);

  await entire($, "stream");
  w.sessionId = "s2";
  expect((await entire($, "stream status")).text).toMatch(/Not streaming/);
  await entire($, "stream");
  expect(w.spawned.length).toBe(2);

  await entire($, "stream off");
  expect(second.closed).toBe(true);
  expect(first.closed).toBe(false);

  w.sessionId = "s1";
  expect((await entire($, "stream status")).text).toMatch(/Streaming this session \(s1\)/);
});

test("cancels cleanly if /entire stream off runs while startup is still waiting", async ($, on) => {
  const c = child();
  const w = world(on, [c], "s1");
  const clock = mock.clock(on);

  const starting = entire($, "stream");
  await clock.settle();
  expect(w.statuses.at(-1)).toBe("● streaming (starting)");

  expect((await entire($, "stream off")).text).toMatch(/Stopped streaming/);
  expect(c.closed).toBe(true);
  expect((await starting).text).toMatch(/cancelled/i);
  expect(w.statuses.at(-1)).toBeUndefined();
});

test("returns after the start timeout and goes live in the background", async ($, on) => {
  const c = child();
  const w = world(on, [c], "s1");
  const clock = mock.clock(on);

  const starting = entire($, "stream");
  await clock.advance(10_000);
  expect((await starting).text).toMatch(/Still starting.*`\/entire stream status`/);
  expect((await entire($, "stream status")).text).toMatch(/Starting to stream/);
  expect((await entire($, "stream")).text).toMatch(/Already starting/);
  expect(w.spawned.length).toBe(1);

  c.push(liveLine("s1"));
  await clock.settle();
  expect(w.statuses.at(-1)).toBe("● streaming");
  expect((await entire($, "stream status")).text).toMatch(/Streaming this session \(s1\)/);
});

test("clears the status and says so when the child exits unexpectedly", async ($, on) => {
  const c = child([liveLine("s1")]);
  const w = world(on, [c], "s1");
  const clock = mock.clock(on);

  await entire($, "stream");
  expect(w.statuses.at(-1)).toBe("● streaming");

  c.exit(1);
  await clock.settle();
  expect(w.statuses.at(-1)).toBeUndefined();
  expect(w.logs.some((m) => m.includes("stopped unexpectedly") && m.includes("`/entire stream`"))).toBe(true);
  expect((await entire($, "stream status")).text).toMatch(/Not streaming/);
});

test("answers unknown stream arguments with stream usage", async ($, on) => {
  const w = world(on, [], "s1");

  expect((await entire($, "stream bogus")).text).toMatch(/^Usage: `\/entire stream`/);
  expect(w.spawned.length).toBe(0);
});

test("stream tool starts, reports status, and stops in-process", async ($, on) => {
  const c = child([liveLine("s1")]);
  const w = world(on, [c], "s1");
  mock.clock(on);

  // Claude Code passes tool arguments directly on the tool.run event (no nested input).
  const startRes = await $.tool.run({ tool: TOOL, tool_use_id: "tu_1", action: "start" } as never);
  expect(startRes.result).toMatch(/Streaming this session \(s1\)/);
  expect(startRes.result).toMatch(/action "stop"/);
  expect(w.statuses.at(-1)).toBe("● streaming");

  const statusRes = await $.tool.run({ tool: TOOL, tool_use_id: "tu_2", action: "status" } as never);
  expect(statusRes.result).toMatch(/Streaming this session \(s1\)/);

  const stopRes = await $.tool.run({ tool: TOOL, tool_use_id: "tu_3", action: "stop" } as never);
  expect(stopRes.result).toMatch(/Stopped streaming/);
  expect(c.closed).toBe(true);
  expect(w.statuses.at(-1)).toBeUndefined();

  const badRes = await $.tool.run({ tool: TOOL, tool_use_id: "tu_4", action: "bogus" } as never);
  expect(badRes.isError).toBe(true);

  // Conflicting nested input.action is ignored: tool.run reads only top-level action.
  const conflictRes = await $.tool.run({
    tool: TOOL,
    tool_use_id: "tu_conflict",
    action: "status",
    input: { action: "start" },
  } as never);
  expect(conflictRes.result).toMatch(/Not streaming/);
  expect(w.spawned.length).toBe(1);
});

test("stream tool requires user confirmation on start and stop", async ($, on) => {
  world(on, [], "s1");

  const startCheck = await $.tool.check({ tool: TOOL, tool_use_id: "tc_1", input: { action: "start" } });
  expect(startCheck.decision).toBe("ask");
  expect(startCheck.reason).toMatch(/Claude session s1/);
  expect(startCheck.reason).toMatch(/conversation so far/);
  expect(startCheck.reason).toMatch(/built-in, repository, and user redaction/);

  const stopCheck = await $.tool.check({ tool: TOOL, tool_use_id: "tc_2", input: { action: "stop" } });
  expect(stopCheck.decision).toBe("ask");

  const statusCheck = await $.tool.check({ tool: TOOL, tool_use_id: "tc_3", input: { action: "status" } });
  expect(statusCheck.decision).toBe("allow");

  // Whitespace, casing, and malformed inputs never bypass confirmation.
  const paddedStart = await $.tool.check({ tool: TOOL, tool_use_id: "tc_4", input: { action: " START \n" } });
  expect(paddedStart.decision).toBe("ask");

  const malformed = await $.tool.check({ tool: TOOL, tool_use_id: "tc_5", input: { action: ["start"] } });
  expect(malformed.decision).toBe("ask");
});

test("stream tool shares state with /entire stream", async ($, on) => {
  const c = child([liveLine("s1")]);
  const w = world(on, [c], "s1");
  mock.clock(on);

  await entire($, "stream");
  const statusRes = await $.tool.run({ tool: TOOL, tool_use_id: "tu_shared_1", action: "status" } as never);
  expect(statusRes.result).toMatch(/Streaming this session \(s1\)/);

  const stopRes = await $.tool.run({ tool: TOOL, tool_use_id: "tu_shared_2", action: "stop" } as never);
  expect(stopRes.result).toMatch(/Stopped streaming/);
  expect(c.closed).toBe(true);
  expect(w.statuses.at(-1)).toBeUndefined();
});

test("stream tool handles idle status/stop, invalid session ID, and start failures", async ($, on) => {
  const w = world(on, [child(["the Claude session to attach: claude: no such Claude session s1\n"], 1)], "s1");
  mock.clock(on);

  const idleStatus = await $.tool.run({ tool: TOOL, tool_use_id: "tu_idle_1", action: "status" } as never);
  expect(idleStatus.result).toMatch(/Not streaming/);
  expect(idleStatus.result).toMatch(/action "start"/);

  const idleStop = await $.tool.run({ tool: TOOL, tool_use_id: "tu_idle_2", action: "stop" } as never);
  expect(idleStop.result).toMatch(/not streaming/);

  const startErr = await $.tool.run({ tool: TOOL, tool_use_id: "tu_err_1", action: "start" } as never);
  expect(startErr.isError).toBe(true);
  expect(startErr.result).toMatch(/Waiting for the first message/);
  expect(w.statuses.at(-1)).toBeUndefined();

  w.sessionId = "../bad id";
  const badId = await $.tool.run({ tool: TOOL, tool_use_id: "tu_bad_1", action: "start" } as never);
  expect(badId.isError).toBe(true);
  expect(badId.result).toMatch(/Could not determine a valid Claude session ID/);
  expect(w.spawned.length).toBe(1);
});

test("tool.check fails closed with ask when session lookup fails", async ($, on) => {
  on("session.id", () => {
    throw new Error("session unavailable");
  });

  const checkFallback = await $.tool.check({ tool: TOOL, tool_use_id: "tc_err", input: { action: "start" } });
  expect(checkFallback.decision).toBe("ask");
  expect(checkFallback.reason).toMatch(/Start streaming this session to Entire/);
});

test("tool.run error fallback returns isError when session lookup fails", async ($, on) => {
  on("session.id", () => {
    throw new Error("session unavailable");
  });

  const runFallback = await $.tool.run({ tool: TOOL, tool_use_id: "tu_catch", action: "status" } as never);
  expect(runFallback.isError).toBe(true);
  expect(runFallback.result).toMatch(/Could not run entire stream tool:/);
});
