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

// What `entire redaction-config --json` prints (cmd/entire/cli/redaction_config.go).
const REDACTION_BUILTIN = JSON.stringify({ scanners: { betterleaks: true, goredact: true }, pii: { enabled: false }, user_rules_checked: true });
const REDACTION_ALL = JSON.stringify({
  scanners: { betterleaks: true, goredact: true },
  pii: { enabled: false },
  inline: { ticket: "TICKET-[0-9]+" },
  user_rules: [{ label: "user:all/acme_ticket", pattern: "ACME-[0-9]+" }],
  user_rules_checked: true,
});
const REDACTION_USER_IGNORED = JSON.stringify({
  scanners: { betterleaks: true, goredact: true },
  pii: { enabled: false },
  inline: { ticket: "TICKET-[0-9]+" },
  user_rules_checked: false,
  warnings: ["user settings ignored (settings file /home/u/.config/entire/settings.json is a symlink); user_redaction rules not applied"],
});
const REDACTION_UNKNOWN: Ran = {
  exitCode: 1,
  stderr: 'Error: unknown command "redaction-config" for "entire"\nRun \'entire --help\' for usage.\n',
};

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

// A child that takes until exited opens to finish exiting once stopped.
function slowExit(c: Child, exited: Promise<void>): Child {
  return {
    push: (text) => c.push(text),
    exit: (code) => c.exit(code),
    get closed() {
      return c.closed;
    },
    async *run(signal) {
      try {
        return yield* c.run(signal);
      } finally {
        await exited;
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

/** A promise a test opens when it wants: holds an engine call until then. */
type Gate = { promise: Promise<void>; open: () => void };
function gate(): Gate {
  let open!: () => void;
  const promise = new Promise<void>((resolve) => {
    open = resolve;
  });
  return { promise, open };
}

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
  /** Paths $.fs.exists cannot look at (the engine refuses, or a network location): it rejects. */
  unreadable: Set<string>;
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
  /** Paths in files that are directories. */
  dirs: Set<string>;
  /** Where a symbolic link to a binary lands, by its path: $.fs.stat's realPath (any other existing path lands on itself). */
  realPaths: Record<string, string>;
  /** Variables whose $.env.set the engine holds, with why. */
  envDeny: Record<string, string>;
  sessionId: string;
  /** Engine calls held until their gate opens, by `session.id`, `env:<NAME>`, `run:<args>` or `ask`. */
  gates: Record<string, Promise<void> | undefined>;
  /** Holds a $.fs.write of a path until what it answers settles. */
  writeGate?: (path: string) => Promise<void> | undefined;
  /** The version $.fs.stat answers per path: it moves on every write and rename. */
  versions: Record<string, number>;
  /** Writes that reject, by a test on the path. */
  writeError?: (path: string) => string | undefined;
  removes: string[];
  renames: [string, string][];
};

// The engine beneath the plugin: each spawn takes the next of `children`,
// each run answers from `answers`.
// The test engine runs on a POSIX host, where a Windows path is relative: it
// reaches the file-system handlers under the host's working directory, and
// is taken back out here (a relative Windows path too, so a test can see it
// looked at).
function fsPath(path: string): string {
  const drive = /^\/.*?\/([A-Za-z]:[\\/].*)$/.exec(path)?.[1];
  if (drive !== undefined) return drive;
  const back = path.indexOf("\\");
  if (!path.startsWith("/") || back < 0) return path;
  return path.slice(path.lastIndexOf("/", back) + 1);
}

function world(on: On, children: Child[], sessionId = SID): World {
  const w: World = {
    statuses: [],
    logs: [],
    toasts: [],
    spawned: [],
    spawnEnv: [],
    runs: [],
    answers: { "auth status --json": { stdout: LOGGED_OUT }, "redaction-config --json": { stdout: REDACTION_BUILTIN } },
    registered: [],
    registeredTools: [],
    order: [],
    submitted: [],
    envSets: [],
    env: {},
    files: new Set(),
    unreadable: new Set(),
    hookEnv: { CLAUDE_PLUGIN_DATA: "/data/entire" },
    platform: "macos",
    asked: [],
    contents: {},
    writes: [],
    links: new Set(),
    dirs: new Set(),
    realPaths: {},
    envDeny: {},
    sessionId,
    gates: {},
    versions: {},
    removes: [],
    renames: [],
  };
  on("session.id", async () => {
    await w.gates["session.id"];
    return { value: w.sessionId };
  });
  on("session.info", () => ({ value: { transcriptPath: "", platform: w.platform } }));
  // $.ui.ask is a tool.call of AskUserQuestion beneath the plugin.
  on("tool.call", { tool: "AskUserQuestion" }, async (_, e) => {
    const q = e.questions[0];
    w.asked.push({ question: q?.question ?? "", options: q?.options.map((o) => o.label) });
    await w.gates.ask;
    if (w.askAnswer instanceof Error) throw w.askAnswer;
    if (w.askAnswer === undefined) throw new Error("unexpected ui.ask");
    return { result: { questions: e.questions, answers: { [q?.question ?? ""]: w.askAnswer } } };
  });
  on("fs.read", (_, e) => {
    const text = w.contents[e.path];
    if (text === undefined) throw new Error(`ENOENT: ${e.path}`);
    return { value: text };
  });
  on("fs.write", async (_, e) => {
    await w.writeGate?.(e.path);
    const refused = w.writeError?.(e.path);
    if (refused) throw new Error(refused);
    // { ifVersion: 0 } writes only while the file is absent.
    if (e.ifVersion === 0 && e.path in w.contents) return { value: { isSet: false, version: w.versions[e.path] ?? 1 } };
    w.writes.push([e.path, e.text]);
    w.contents[e.path] = e.text;
    const version = (w.versions[e.path] ?? 1) + 1;
    w.versions[e.path] = version;
    return { value: e.ifVersion !== undefined ? { isSet: true, version } : undefined };
  });
  on("fs.stat", (_, e) => {
    const path = fsPath(e.path);
    const text = w.contents[path];
    const target = w.realPaths[path];
    if (text === undefined && target === undefined && !w.files.has(path)) throw new Error(`ENOENT: ${path}`);
    const isLink = w.links.has(path) || target !== undefined;
    const kind = w.dirs.has(path) ? ("dir" as const) : ("file" as const);
    const stat = { kind, size: text?.length ?? 0, mtimeMs: 0, isLink, version: w.versions[path] ?? 1 };
    return { value: e.resolve ? { ...stat, realPath: target ?? path } : stat };
  });
  on("fs.rename", (_, e) => {
    const text = w.contents[e.from];
    if (text === undefined) throw new Error(`ENOENT: ${e.from}`);
    w.renames.push([e.from, e.to]);
    delete w.contents[e.from];
    w.contents[e.to] = text;
    w.versions[e.to] = (w.versions[e.to] ?? 1) + 1;
    return { value: undefined };
  });
  on("fs.remove", (_, e) => {
    w.removes.push(e.path);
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
  on("env.get", async (_, e) => {
    await w.gates[`env:${e.name}`];
    return { value: w.env[e.name] };
  });
  on("env.set", (_, e) => {
    const deny = w.envDeny[e.name];
    if (deny !== undefined) return { value: { deny } };
    w.envSets.push([e.name, e.value]);
    if (e.value === undefined) delete w.env[e.name];
    else w.env[e.name] = e.value;
    return { value: {} };
  });
  on("fs.exists", (_, e) => {
    const path = fsPath(e.path);
    if (w.unreadable.has(path)) throw new Error(`EACCES: ${path}`);
    return { value: w.files.has(path) || path in w.contents || path in w.realPaths };
  });
  on("process.hookEnv", () => ({ value: w.hookEnv }));
  on("session.start", (_, e) => ({ cwd: e.cwd }));
  on("session.end", (_, e) => ({ sessionId: e.sessionId }));
  on("process.run", async (_, e) => {
    w.runs.push({ argv: e.argv, env: e.init?.env });
    await w.gates[`run:${e.argv.slice(1).join(" ")}`];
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

// The desktop app's PATH has no /usr/local/bin, where Homebrew on Intel and
// the plugin's own installs put entire: the module finds it there, as the
// SessionStart script does, without putting that shared directory on PATH.
test("finds entire in /usr/local/bin when PATH lacks it", async ($, on) => {
  const w = world(on, []);
  w.files.add("/usr/local/bin/entire");
  w.files.add("/data/entire/bin/entire");
  w.env.PATH = "/usr/bin:/bin";
  w.answers["status"] = { stdout: "ok\n" };

  await start($);
  expect(w.envSets.filter(([name]) => name === "PATH")).toEqual([]);
  await entire($, "status");
  expect(w.runs[0]?.argv[0]).toBe("/usr/local/bin/entire");
});

test("finds entire in ENTIRE_PLUGIN_INSTALL_DIR when PATH lacks it", async ($, on) => {
  const w = world(on, []);
  w.env.ENTIRE_PLUGIN_INSTALL_DIR = "/home/u/.local/bin/";
  w.files.add("/home/u/.local/bin/entire");
  w.files.add("/usr/local/bin/entire");
  w.env.PATH = "/usr/bin";
  w.answers["status"] = { stdout: "ok\n" };

  await start($);
  await entire($, "status");
  expect(w.runs[0]?.argv[0]).toBe("/home/u/.local/bin/entire");
});

// The script may be installing into a directory the module cannot learn:
// it looks in none rather than guess /usr/local/bin.
test("an ENTIRE_PLUGIN_INSTALL_DIR the module cannot read is not guessed at", async ($, on) => {
  const w = world(on, []);
  const unreadable = Promise.reject(new Error("env unavailable"));
  unreadable.catch(() => {});
  w.gates["env:ENTIRE_PLUGIN_INSTALL_DIR"] = unreadable;
  w.files.add("/usr/local/bin/entire");
  w.env.PATH = "/usr/bin";
  w.answers["status"] = { stdout: "ok\n" };

  await start($);
  await entire($, "status");
  expect(w.runs[0]?.argv[0]).toBe("entire");
});

test("a relative ENTIRE_PLUGIN_INSTALL_DIR is not looked in", async ($, on) => {
  const w = world(on, []);
  w.env.ENTIRE_PLUGIN_INSTALL_DIR = "bin";
  w.files.add("bin/entire");
  w.env.PATH = "/usr/bin";
  w.answers["status"] = { stdout: "ok\n" };

  await start($);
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

// The binary `entire enable --global` pinned, as the CLI records it.
const PIN_HOME = "/home/u";
const PIN_DIR = `${PIN_HOME}/.config/entire`;
const PINNED = "/opt/pinned/entire";

function pin(w: World, binary = PINNED): void {
  w.env.HOME = PIN_HOME;
  w.contents[`${PIN_DIR}/user-hooks-binary.path`] = `${binary}\n`;
  w.contents[`${PIN_DIR}/user-hooks-binary.json`] = JSON.stringify({ path: binary });
  w.files.add(binary);
}

test("the pin wins over entire in the install directory", async ($, on) => {
  const w = world(on, []);
  pin(w);
  w.files.add("/usr/local/bin/entire");
  w.env.PATH = "/usr/bin";
  w.answers["status"] = { stdout: "ok\n" };

  await start($);
  await entire($, "status");
  expect(w.runs[0]?.argv[0]).toBe(PINNED);
});

test("uses the binary global enable pinned where entire is not on PATH (the desktop app)", async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  pin(w);
  w.env.PATH = "/usr/bin:/bin";
  w.answers["status"] = { stdout: "ok\n" };
  mock.clock(on);

  await start($);
  await entire($, "status");
  expect(w.runs.map((r) => r.argv[0])).toEqual([PINNED, PINNED]);
  await entire($, "stream");
  expect(w.spawned[0]?.[0]).toBe(PINNED);
  // The stream child runs `entire` from PATH for its token and redaction
  // rules, so its PATH finds the pinned binary first.
  expect(w.spawnEnv[0]?.PATH).toBe("/opt/pinned:/usr/bin:/bin");
  // Claude's own shell commands are not given the pinned binary's whole directory.
  expect(w.envSets.filter(([name]) => name === "PATH")).toEqual([]);
});

test("the stream child keeps the session's PATH when it already finds the binary", async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  w.files.add("/opt/homebrew/bin/entire");
  w.env.PATH = "/opt/homebrew/bin:/usr/bin";
  w.answers["status"] = { stdout: "ok\n" };
  mock.clock(on);

  await start($);
  await entire($, "stream");
  expect(w.spawned[0]?.[0]).toBe("entire");
  expect(w.spawnEnv[0]?.PATH).toBeUndefined();
});

test("the stream child finds the pinned binary first when another entire precedes it on PATH", async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  pin(w);
  w.files.add("/other/bin/entire");
  w.env.PATH = "/other/bin:/opt/pinned:/usr/bin";
  mock.clock(on);

  await start($);
  await entire($, "stream");
  expect(w.spawned[0]?.[0]).toBe(PINNED);
  // The stream plugin's bare `entire` must reach the pin, not /other/bin/entire.
  expect(w.spawnEnv[0]?.PATH).toBe("/opt/pinned:/other/bin:/opt/pinned:/usr/bin");
  expect(w.envSets.filter(([name]) => name === "PATH")).toEqual([]);
});

test("the stream child keeps the session's PATH when the pin is the first entire on it, another one later", async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  pin(w);
  w.files.add("/other/bin/entire");
  w.env.PATH = "/opt/pinned:/other/bin:/usr/bin";
  mock.clock(on);

  await start($);
  await entire($, "stream");
  expect(w.spawned[0]?.[0]).toBe(PINNED);
  expect(w.spawnEnv[0]?.PATH).toBeUndefined();
});

test("the stream child keeps the session's PATH when its first entire is a link to the pin", async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  pin(w);
  w.realPaths["/usr/local/bin/entire"] = PINNED;
  w.files.add("/other/bin/entire");
  w.env.PATH = "/usr/local/bin:/other/bin:/usr/bin";
  mock.clock(on);

  await start($);
  await entire($, "stream");
  expect(w.spawnEnv[0]?.PATH).toBeUndefined();
});

test("the stream child's PATH comes from the session's PATH at the start, not at session start", async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  pin(w);
  w.env.PATH = "/usr/bin";
  mock.clock(on);

  await start($);
  w.env.PATH = "/opt/pinned:/usr/bin";
  await entire($, "stream");
  expect(w.spawnEnv[0]?.PATH).toBeUndefined();
});

const RENAMED = "/opt/beta/entire-beta";
const PINNED_BIN = "/data/entire/pinned-bin";

test("a renamed pin streams through the pinned-bin link session-start.sh made for it", async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  pin(w, RENAMED);
  w.files.add("/other/bin/entire");
  w.env.PATH = "/other/bin:/usr/bin";
  mock.clock(on);

  await start($);
  // The link is checked at the start: session-start.sh may make it after the module's session start.
  w.realPaths[`${PINNED_BIN}/entire`] = RENAMED;
  expect((await entire($, "stream")).text).toMatch(/Streaming this session/);
  expect(w.spawned[0]?.[0]).toBe(RENAMED);
  expect(w.spawnEnv[0]?.PATH).toBe(`${PINNED_BIN}:/other/bin:/usr/bin`);
  expect(w.envSets.filter(([name]) => name === "PATH")).toEqual([]);
});

for (const [name, link] of [
  ["no pinned-bin link", undefined],
  ["a pinned-bin link to another binary", "/other/bin/entire"],
] as const) {
  test(`a renamed pin with ${name} starts no stream, naming the binary`, async ($, on) => {
    const w = world(on, [child([liveLine(SID)])]);
    pin(w, RENAMED);
    w.files.add("/other/bin/entire");
    w.env.PATH = "/other/bin:/usr/bin";
    if (link) w.realPaths[`${PINNED_BIN}/entire`] = link;
    mock.clock(on);

    await start($);
    const text = (await entire($, "stream")).text ?? "";
    expect(text).toMatch(/^Streaming not started: the Entire stream plugin runs `entire` from PATH, which would not be \/opt\/beta\/entire-beta,/);
    expect(w.spawned).toEqual([]);
    expect(w.statuses).toEqual([]);
    expect((await entire($, "stream status")).text).toMatch(/Not streaming/);

    // The tool's run refuses the same way, as an error for the model.
    await $.tool.check({ tool: TOOL, tool_use_id: "tu_renamed", input: { action: "start" } } as never);
    const res = await $.tool.run({ tool: TOOL, tool_use_id: "tu_renamed", action: "start" } as never);
    expect(res.isError).toBe(true);
    expect(String(res.result)).toMatch(/would not be \/opt\/beta\/entire-beta,/);
    expect(w.spawned).toEqual([]);
    expect(w.statuses).toEqual([]);
  });
}

test("a configured command name other than entire streams through the pinned-bin link to it", { options: { entireBinary: "entire-beta" } }, async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  w.files.add(RENAMED);
  w.files.add("/other/bin/entire");
  w.env.PATH = "/other/bin:/opt/beta:/usr/bin";
  w.realPaths[`${PINNED_BIN}/entire`] = RENAMED;
  mock.clock(on);

  await start($);
  expect((await entire($, "stream")).text).toMatch(/Streaming this session/);
  expect(w.spawned[0]?.[0]).toBe("entire-beta");
  expect(w.spawnEnv[0]?.PATH).toBe(`${PINNED_BIN}:/other/bin:/opt/beta:/usr/bin`);
});

test("a configured command name other than entire, with no link to it, starts no stream", { options: { entireBinary: "entire-beta" } }, async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  w.files.add(RENAMED);
  w.files.add("/other/bin/entire");
  w.env.PATH = "/other/bin:/opt/beta:/usr/bin";
  mock.clock(on);

  await start($);
  expect((await entire($, "stream")).text).toMatch(/would not be entire-beta \(\/opt\/beta\/entire-beta\), the binary whose redaction rules apply/);
  expect(w.spawned).toEqual([]);
});

test("a configured command name not on PATH starts no stream", { options: { entireBinary: "entire-beta" } }, async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  w.files.add("/other/bin/entire");
  w.env.PATH = "/other/bin:/usr/bin";
  mock.clock(on);

  await start($);
  expect((await entire($, "stream")).text).toMatch(/^Streaming not started: could not find `entire-beta` on PATH/);
  expect(w.spawned).toEqual([]);
});

test("a configured binary named entire elsewhere on PATH goes first on the child's PATH", { options: { entireBinary: "/opt/entire/entire" } }, async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  w.files.add("/opt/entire/entire");
  w.files.add("/other/bin/entire");
  w.env.PATH = "/other/bin:/opt/entire:/usr/bin";
  mock.clock(on);

  await start($);
  await entire($, "stream");
  expect(w.spawned[0]?.[0]).toBe("/opt/entire/entire");
  expect(w.spawnEnv[0]?.PATH).toBe("/opt/entire:/other/bin:/opt/entire:/usr/bin");
});

// A Windows PATH is `;`-separated, and the stream plugin's lookup (Go's
// exec.LookPath) finds `entire` as entire.exe in its first entry that has one.
test("a configured Windows entire.exe goes first on the child's PATH, ahead of another entire", { options: { entireBinary: "C:\\Pinned\\entire.exe" } }, async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  w.files.add("C:\\Other\\entire.exe");
  w.env.PATH = "C:\\Other;C:\\Pinned";
  mock.clock(on);

  await start($);
  expect((await entire($, "stream")).text).toMatch(/Streaming this session/);
  expect(w.spawned[0]?.[0]).toBe("C:\\Pinned\\entire.exe");
  expect(w.spawnEnv[0]?.PATH).toBe("C:\\Pinned;C:\\Other;C:\\Pinned");
  // Only the child: Claude's own commands keep the session's PATH.
  expect(w.envSets.filter(([name]) => name === "PATH")).toEqual([]);
});

const WINDOWS_DIRS: [string, string, string][] = [
  ["any case and forward slashes", "D:/Tools/Entire/ENTIRE.EXE", "D:/Tools/Entire"],
  ["a drive's root", "C:\\entire.exe", "C:\\"],
  ["a network share", "\\\\server\\share\\entire.exe", "\\\\server\\share"],
  // exec.LookPath splits PATH on `;` outside double quotes.
  ["a directory with a ; in its name", "C:\\Tools;Beta\\entire.exe", '"C:\\Tools;Beta"'],
];

for (const [name, bin, dir] of WINDOWS_DIRS) {
  test(`a configured Windows entire.exe at ${name} puts its own directory first`, { options: { entireBinary: bin } }, async ($, on) => {
    const w = world(on, [child([liveLine(SID)])]);
    w.env.PATH = "C:\\Windows";
    mock.clock(on);

    await start($);
    await entire($, "stream");
    expect(w.spawned[0]?.[0]).toBe(bin);
    expect(w.spawnEnv[0]?.PATH).toBe(`${dir};C:\\Windows`);
  });
}

const WINDOWS_OTHER_NAMES: [string, string][] = [
  ["a renamed Windows binary", "C:\\Beta\\entire-beta.exe"],
  ["a Windows binary without .exe", "C:\\Beta\\entire"],
];

for (const [name, bin] of WINDOWS_OTHER_NAMES) {
  test(`${name} starts no stream, naming the binary`, { options: { entireBinary: bin } }, async ($, on) => {
    const w = world(on, [child([liveLine(SID)])]);
    w.files.add("C:\\Other\\entire.exe");
    w.env.PATH = "C:\\Other;C:\\Beta";
    mock.clock(on);

    await start($);
    expect((await entire($, "stream")).text).toBe(
      `Streaming not started: the Entire stream plugin runs \`entire\` from PATH, which would not be ${bin}, ` +
        `the binary whose redaction rules apply. Set the Entire binary option in /config to a binary named \`entire.exe\`, ` +
        `or put ${bin} on PATH as \`entire.exe\`.`,
    );
    expect(w.spawned).toEqual([]);
  });
}

test("a command name entire.exe on a Windows PATH keeps the session's PATH for the stream child", { options: { entireBinary: "entire.exe" } }, async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  w.platform = "windows";
  w.files.add("C:\\Entire\\entire.exe");
  w.env.PATH = "C:\\Windows;C:\\Entire";
  mock.clock(on);

  await start($);
  expect((await entire($, "stream")).text).toMatch(/Streaming this session/);
  expect(w.spawned[0]?.[0]).toBe("entire.exe");
  expect(w.spawnEnv[0]?.PATH).toBeUndefined();
});

// The stream plugin's lookup (exec.LookPath) tries every PATHEXT extension
// in each entry before the next, so a command name is taken for the same
// binary only when that lookup lands on an entire.exe.
const WINDOWS_COMMAND_NAMES: [string, string, Record<string, string>, string[], string | undefined][] = [
  // [case, PATH, extra env, files, the file the lookup runs when it is not an entire.exe]
  ["an entire.com in an earlier entry", "C:\\Shims;C:\\CLI", {}, ["C:\\Shims\\entire.com", "C:\\CLI\\entire.exe"], "C:\\Shims\\entire.com"],
  ["an entire.cmd shim in an earlier entry", "C:\\npm;C:\\CLI", {}, ["C:\\npm\\entire.cmd", "C:\\CLI\\entire.exe"], "C:\\npm\\entire.cmd"],
  ["an entire.com beside the entire.exe", "C:\\CLI", {}, ["C:\\CLI\\entire.com", "C:\\CLI\\entire.exe"], "C:\\CLI\\entire.com"],
  ["a PATHEXT that tries .cmd first", "C:\\CLI", { PATHEXT: ".CMD;.EXE" }, ["C:\\CLI\\entire.cmd", "C:\\CLI\\entire.exe"], "C:\\CLI\\entire.cmd"],
  // A relative entry is never looked in: exec.LookPath refuses a hit there,
  // so the child starts nothing rather than run another binary's rules.
  ["an entire.com in a relative entry", "bin;C:\\CLI", {}, ["bin\\entire.com", "C:\\CLI\\entire.exe"], undefined],
  // exec.LookPath skips directories.
  ["a directory named entire.com in an earlier entry", "C:\\Odd;C:\\CLI", {}, ["C:\\Odd\\entire.com", "C:\\CLI\\entire.exe"], undefined],
  ["a PATHEXT that tries .exe first", "C:\\CLI", { PATHEXT: ".EXE;.COM" }, ["C:\\CLI\\entire.com", "C:\\CLI\\entire.exe"], undefined],
  ["an empty entry and a quoted one with a ;", ';"C:\\Tools;Beta";C:\\Other', {}, ["C:\\Tools;Beta\\entire.exe", "C:\\Other\\entire.com"], undefined],
];

for (const bin of ["entire.exe", "entire"]) {
  for (const [name, path, env, files, runs] of WINDOWS_COMMAND_NAMES) {
    test(`the command name ${bin} on a Windows PATH with ${name} ${runs ? "starts no stream" : "keeps the session's PATH"}`, { options: { entireBinary: bin } }, async ($, on) => {
      const w = world(on, [child([liveLine(SID)])]);
      w.platform = "windows";
      for (const file of files) w.files.add(file);
      if (name.startsWith("a directory")) w.dirs.add(files[0] ?? "");
      w.env.PATH = path;
      Object.assign(w.env, env);
      mock.clock(on);

      await start($);
      const text = (await entire($, "stream")).text;
      if (runs === undefined) {
        expect(text).toMatch(/Streaming this session/);
        expect(w.spawned[0]?.[0]).toBe(bin);
        expect(w.spawnEnv[0]?.PATH).toBeUndefined();
        return;
      }
      expect(text).toBe(
        `Streaming not started: the Entire stream plugin runs \`entire\` from PATH, which would run ${runs}, not ${bin}, ` +
          `the binary whose redaction rules apply. Set the Entire binary option in /config to the full path of an \`entire.exe\` ` +
          `with no \`entire\` beside it under an extension PATHEXT tries before \`.exe\` (such as \`entire.com\`).`,
      );
      expect(w.spawned).toEqual([]);
    });
  }
}

// A POSIX PATH can hold a `;` or a `\` as well: off Windows, `entire` from
// PATH keeps the session's PATH whatever it looks like.
test("entire from a macOS PATH with a backslash in it keeps the session's PATH", async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  w.files.add("/usr/local/bin/entire");
  w.env.PATH = "/usr/local/bin:/Users/u/My\\ Tools/bin;old";
  mock.clock(on);

  await start($);
  expect((await entire($, "stream")).text).toMatch(/Streaming this session/);
  expect(w.spawned[0]?.[0]).toBe("entire");
  expect(w.spawnEnv[0]?.PATH).toBeUndefined();
});

// Off Windows a command name is found by `:` whatever the PATH holds, so
// entire.exe there is a plain POSIX name.
test("a command name entire.exe on a macOS PATH with a ; in it is found by POSIX lookup", { options: { entireBinary: "entire.exe" } }, async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  w.files.add("/opt/bin/entire.exe");
  w.realPaths["/opt/bin/entire"] = "/opt/bin/entire.exe";
  w.env.PATH = "/opt/bin:/home/u/tools;old";
  mock.clock(on);

  await start($);
  expect((await entire($, "stream")).text).toMatch(/Streaming this session/);
  expect(w.spawned[0]?.[0]).toBe("entire.exe");
  expect(w.spawnEnv[0]?.PATH).toBeUndefined();
});

test("a configured network-share entire.exe starts no stream, pointing to a local one", { options: { entireBinary: "\\\\corp\\tools\\entire.exe" } }, async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  // $.fs never touches a network location.
  w.unreadable.add("\\\\corp\\tools\\entire.com");
  w.env.PATH = "C:\\Windows";
  mock.clock(on);

  await start($);
  expect((await entire($, "stream")).text).toBe(
    "Streaming not started: could not look at \\\\corp\\tools\\entire.com to find which `entire` runs." +
      " Set the Entire binary option in /config to the full path of a local `entire.exe`.",
  );
  expect(w.spawned).toEqual([]);
});

test("the command name entire.exe with no entire on a Windows PATH starts no stream", { options: { entireBinary: "entire.exe" } }, async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  w.platform = "windows";
  w.env.PATH = "C:\\Windows";
  mock.clock(on);

  await start($);
  expect((await entire($, "stream")).text).toBe(
    "Streaming not started: could not find `entire` on PATH to check that the stream plugin's `entire` is entire.exe.",
  );
  expect(w.spawned).toEqual([]);
});

test("an entire on a Windows PATH the module cannot look at starts no stream for a command name", { options: { entireBinary: "entire.exe" } }, async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  w.platform = "windows";
  w.files.add("C:\\CLI\\entire.exe");
  w.unreadable.add("C:\\Share\\entire.com");
  w.env.PATH = "C:\\Share;C:\\CLI";
  mock.clock(on);

  await start($);
  expect((await entire($, "stream")).text).toBe(
    "Streaming not started: could not look at C:\\Share\\entire.com on PATH to find which `entire` runs." +
      " Set the Entire binary option in /config to the full path of a local `entire.exe`.",
  );
  expect(w.spawned).toEqual([]);
});

test("a configured Windows entire.exe with an entire.com beside it starts no stream", { options: { entireBinary: "C:\\Pinned\\entire.exe" } }, async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  w.files.add("C:\\Pinned\\entire.com");
  w.env.PATH = "C:\\Windows";
  mock.clock(on);

  await start($);
  expect((await entire($, "stream")).text).toMatch(/^Streaming not started: .*which would run C:\\Pinned\\entire\.com, not C:\\Pinned\\entire\.exe, /);
  expect(w.spawned).toEqual([]);
});

test("a configured Windows entire.exe keeps its place when PATHEXT tries .exe before .com", { options: { entireBinary: "C:\\Pinned\\entire.exe" } }, async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  w.files.add("C:\\Pinned\\entire.com");
  w.env.PATH = "C:\\Windows";
  w.env.PATHEXT = ".EXE;.COM";
  mock.clock(on);

  await start($);
  expect((await entire($, "stream")).text).toMatch(/Streaming this session/);
  expect(w.spawnEnv[0]?.PATH).toBe("C:\\Pinned;C:\\Windows");
});

// Without .exe in PATHEXT no entire.exe is ever run, so the answer names
// PATHEXT rather than pointing at another entire.exe.
for (const [name, bin] of [["a configured Windows entire.exe", "C:\\Pinned\\entire.exe"], ["the command name entire.exe", "entire.exe"]] as const) {
  test(`${name} under a PATHEXT without .exe starts no stream`, { options: { entireBinary: bin } }, async ($, on) => {
    const w = world(on, [child([liveLine(SID)])]);
    w.platform = "windows";
    w.files.add("C:\\CLI\\entire.com");
    w.files.add("C:\\CLI\\entire.exe");
    w.env.PATH = "C:\\CLI";
    w.env.PATHEXT = ".COM;.BAT";
    mock.clock(on);

    await start($);
    expect((await entire($, "stream")).text).toBe(
      "Streaming not started: the session's PATHEXT does not list .exe, so the Entire stream plugin's lookup of `entire` " +
        `would never run ${bin}, the binary whose redaction rules apply. Add .EXE to PATHEXT.`,
    );
    expect(w.spawned).toEqual([]);
  });
}

test("a PATHEXT the module cannot read starts no stream on Windows", { options: { entireBinary: "C:\\Pinned\\entire.exe" } }, async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  w.env.PATH = "C:\\Windows";
  mock.clock(on);

  await start($);
  w.gates["env:PATHEXT"] = failedLookup();
  expect((await entire($, "stream")).text).toBe(
    "Streaming not started: could not read the session's PATHEXT to check that the stream plugin's `entire` is C:\\Pinned\\entire.exe.",
  );
  expect(w.spawned).toEqual([]);
});

test("a command name other than entire on a Windows PATH starts no stream", { options: { entireBinary: "entire-beta" } }, async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  w.platform = "windows";
  w.env.PATH = "C:\\Windows;C:\\Beta";
  mock.clock(on);

  await start($);
  expect((await entire($, "stream")).text).toMatch(/^Streaming not started: .*which would not be entire-beta, .*named `entire\.exe`/);
  expect(w.spawned).toEqual([]);
});

test("a Windows PATH the module cannot read at the start starts no stream for a configured entire.exe", { options: { entireBinary: "C:\\Pinned\\entire.exe" } }, async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  w.env.PATH = "C:\\Windows";
  mock.clock(on);

  await start($);
  w.gates["env:PATH"] = failedLookup();
  expect((await entire($, "stream")).text).toMatch(/^Streaming not started: could not read the session's PATH to check that the stream plugin's `entire` is C:\\Pinned\\entire\.exe\./);
  expect(w.spawned).toEqual([]);
});

// An `entire` the module cannot look at may still be the one the child's
// lookup runs: it is never taken for the pin, nor passed over.
test("an entire on PATH the module cannot look at, ahead of the pin, puts the pin's directory first", async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  pin(w);
  w.files.add("/net/bin/entire");
  w.unreadable.add("/net/bin/entire");
  w.env.PATH = "/net/bin:/opt/pinned:/usr/bin";
  mock.clock(on);

  await start($);
  expect((await entire($, "stream")).text).toMatch(/Streaming this session/);
  expect(w.spawned[0]?.[0]).toBe(PINNED);
  expect(w.spawnEnv[0]?.PATH).toBe("/opt/pinned:/net/bin:/opt/pinned:/usr/bin");
});

test("a renamed pin behind an entire the module cannot look at streams only through the pinned-bin link", async ($, on) => {
  const w = world(on, [child([liveLine(SID)]), child([liveLine(SID)])]);
  pin(w, RENAMED);
  w.unreadable.add("/net/bin/entire");
  w.realPaths["/opt/beta/entire"] = RENAMED;
  w.env.PATH = "/net/bin:/opt/beta:/usr/bin";
  mock.clock(on);

  await start($);
  // /opt/beta/entire leads to the pin, but the child would try /net/bin/entire first.
  expect((await entire($, "stream")).text).toMatch(/^Streaming not started: .*would not be \/opt\/beta\/entire-beta,/);
  expect(w.spawned).toEqual([]);

  w.realPaths[`${PINNED_BIN}/entire`] = RENAMED;
  expect((await entire($, "stream")).text).toMatch(/Streaming this session/);
  expect(w.spawnEnv[0]?.PATH).toBe(`${PINNED_BIN}:/net/bin:/opt/beta:/usr/bin`);
});

test("a configured command name behind a PATH entry the module cannot look at starts no stream", { options: { entireBinary: "entire-beta" } }, async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  w.files.add(RENAMED);
  w.unreadable.add("/net/bin/entire-beta");
  w.realPaths[`${PINNED_BIN}/entire`] = RENAMED;
  w.env.PATH = "/net/bin:/opt/beta:/usr/bin";
  mock.clock(on);

  await start($);
  // Which entire-beta the spawn runs is unknown, so the link to /opt/beta's proves nothing.
  expect((await entire($, "stream")).text).toBe("Streaming not started: could not look at /net/bin/entire-beta on PATH to find which `entire-beta` runs.");
  expect(w.spawned).toEqual([]);
});

test("a PATH the module cannot read at the start starts no stream for the pin", async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  pin(w);
  w.env.PATH = "/usr/bin:/bin";
  mock.clock(on);

  await start($);
  w.gates["env:PATH"] = failedLookup();
  expect((await entire($, "stream")).text).toBe(
    "Streaming not started: could not read the session's PATH to check that the stream plugin's `entire` is /opt/pinned/entire.",
  );
  expect(w.spawned).toEqual([]);
  expect(w.statuses).toEqual([]);
});

test("a PATH the module cannot read at the start leaves entire from PATH streaming with the session's PATH", async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  w.files.add("/opt/homebrew/bin/entire");
  w.env.PATH = "/opt/homebrew/bin:/usr/bin";
  mock.clock(on);

  await start($);
  w.gates["env:PATH"] = failedLookup();
  expect((await entire($, "stream")).text).toMatch(/Streaming this session/);
  expect(w.spawned[0]?.[0]).toBe("entire");
  expect(w.spawnEnv[0]?.PATH).toBeUndefined();
});

test("reads the pin under USERPROFILE where HOME is unset (native Windows)", async ($, on) => {
  const w = world(on, []);
  w.env.USERPROFILE = "/c/Users/dev";
  w.contents["/c/Users/dev/.config/entire/user-hooks-binary.json"] = JSON.stringify({ path: PINNED });
  w.files.add(PINNED);
  w.answers["status"] = { stdout: "ok\n" };

  await start($);
  await entire($, "status");
  expect(w.runs[0]?.argv[0]).toBe(PINNED);
});

// userdirs.Home: on Windows Go's home is USERPROFILE, even where Git Bash sets HOME.
test("reads the pin under USERPROFILE on Windows even when HOME is set", async ($, on) => {
  const w = world(on, []);
  w.platform = "windows";
  w.env.HOME = "/c/Users/dev/msys-home";
  w.env.USERPROFILE = "/c/Users/dev";
  w.contents["/c/Users/dev/.config/entire/user-hooks-binary.json"] = JSON.stringify({ path: PINNED });
  w.files.add(PINNED);
  w.answers["status"] = { stdout: "ok\n" };

  await start($);
  await entire($, "status");
  expect(w.runs[0]?.argv[0]).toBe(PINNED);
});

// /proc/self/status's Uid line: real, effective, saved, filesystem.
const ROOT_STATUS = "Name:\tclaude\nUid:\t0\t0\t0\t0\nGid:\t0\t0\t0\t0\n";
const USER_STATUS = "Name:\tclaude\nUid:\t1000\t1000\t1000\t1000\n";
const PASSWD = "root:x:0:0:root:/root:/bin/bash\nu:x:1000:1000::/home/u:/bin/sh\n";

// userdirs.Home: root uses its passwd entry, not HOME (containers often point HOME elsewhere).
test("as root on Linux the config directory is under the passwd home, not HOME", async ($, on) => {
  const w = world(on, [child(DEVICE_LINES)]);
  w.platform = "linux";
  w.env.HOME = "/workspace";
  w.contents["/proc/self/status"] = ROOT_STATUS;
  w.contents["/etc/passwd"] = PASSWD;
  w.askAnswer = FILE_CHOICE;
  mock.clock(on);

  await entire($, "login");
  expect(w.writes.map(([path]) => path)).toEqual(["/root/.config/entire/config.json"]);
});

test("a non-root Linux user keeps HOME even when the passwd entry differs", async ($, on) => {
  const w = world(on, [child(DEVICE_LINES)]);
  w.platform = "linux";
  w.env.HOME = "/home/elsewhere";
  w.contents["/proc/self/status"] = USER_STATUS;
  w.contents["/etc/passwd"] = PASSWD;
  w.askAnswer = FILE_CHOICE;
  mock.clock(on);

  await entire($, "login");
  expect(w.writes.map(([path]) => path)).toEqual(["/home/elsewhere/.config/entire/config.json"]);
});

test("a Linux process without HOME uses its passwd entry", async ($, on) => {
  const w = world(on, [child(DEVICE_LINES)]);
  w.platform = "linux";
  w.contents["/proc/self/status"] = USER_STATUS;
  w.contents["/etc/passwd"] = PASSWD;
  w.askAnswer = FILE_CHOICE;
  mock.clock(on);

  await entire($, "login");
  expect(w.writes.map(([path]) => path)).toEqual(["/home/u/.config/entire/config.json"]);
});

test("as root without a passwd entry HOME stands", async ($, on) => {
  const w = world(on, [child(DEVICE_LINES)]);
  w.platform = "linux";
  w.env.HOME = "/workspace";
  w.contents["/proc/self/status"] = ROOT_STATUS;
  w.contents["/etc/passwd"] = "u:x:1000:1000::/home/u:/bin/sh\n";
  w.askAnswer = FILE_CHOICE;
  mock.clock(on);

  await entire($, "login");
  expect(w.writes.map(([path]) => path)).toEqual(["/workspace/.config/entire/config.json"]);
});

// The CLI reads only the JSON record, and an older CLI rewrites or removes
// only that: the one-line record beside it can be stale and must not win.
test("a stale line record never beats the JSON record", async ($, on) => {
  const w = world(on, []);
  pin(w, "/opt/current/entire");
  w.contents[`${PIN_DIR}/user-hooks-binary.path`] = "/opt/stale/entire\n";
  w.files.add("/opt/stale/entire");
  w.answers["status"] = { stdout: "ok\n" };

  await start($);
  await entire($, "status");
  expect(w.runs[0]?.argv[0]).toBe("/opt/current/entire");
});

test("reads the pin's JSON record under ENTIRE_CONFIG_DIR when the line record is missing", async ($, on) => {
  const w = world(on, []);
  w.env.ENTIRE_CONFIG_DIR = "/srv/entire/";
  w.contents["/srv/entire/user-hooks-binary.json"] = JSON.stringify({ path: PINNED });
  w.files.add(PINNED);
  w.answers["status"] = { stdout: "ok\n" };

  await start($);
  await entire($, "status");
  expect(w.runs[0]?.argv[0]).toBe(PINNED);
});

test("the pinned binary wins over entire on PATH and the plugin's copy", async ($, on) => {
  const w = world(on, []);
  pin(w);
  w.files.add("/opt/homebrew/bin/entire");
  w.files.add("/data/entire/bin/entire");
  w.env.PATH = "/opt/homebrew/bin:/usr/bin";
  w.answers["status"] = { stdout: "ok\n" };

  await start($);
  await entire($, "status");
  expect(w.runs[0]?.argv[0]).toBe(PINNED);
});

for (const [name, setup] of [
  ["relative", (w: World) => pin(w, "bin/entire")],
  ["whose binary is gone", (w: World) => {
    pin(w);
    w.files.delete(PINNED);
  }],
  ["of more than one line, with no JSON record", (w: World) => {
    w.env.HOME = PIN_HOME;
    w.contents[`${PIN_DIR}/user-hooks-binary.path`] = `${PINNED}\n/opt/other/entire\n`;
    // Not a path, even where a file of that name were there.
    w.files.add(`${PINNED}\n/opt/other/entire`);
  }],
  ["that is a link", (w: World) => {
    pin(w);
    w.links.add(`${PIN_DIR}/user-hooks-binary.path`);
    w.links.add(`${PIN_DIR}/user-hooks-binary.json`);
  }],
  ["left only as a line record after an older CLI removed the JSON", (w: World) => {
    w.env.HOME = PIN_HOME;
    w.contents[`${PIN_DIR}/user-hooks-binary.path`] = "/opt/stale/entire\n";
    w.files.add("/opt/stale/entire");
  }],
  ["whose JSON does not parse", (w: World) => {
    w.env.HOME = PIN_HOME;
    w.contents[`${PIN_DIR}/user-hooks-binary.json`] = `{"path":"${PINNED}"`;
    w.files.add(PINNED);
  }],
] as const) {
  test(`ignores a pin ${name}`, async ($, on) => {
    const w = world(on, []);
    setup(w);
    w.env.PATH = "/usr/bin";
    w.answers["status"] = { stdout: "ok\n" };

    await start($);
    await entire($, "status");
    expect(w.runs[0]?.argv[0]).toBe("entire");
  });
}

test("a configured binary wins over the pinned one", { options: { entireBinary: "/opt/entire" } }, async ($, on) => {
  const w = world(on, []);
  pin(w);
  w.answers["status"] = { stdout: "ok\n" };

  await start($);
  await entire($, "status");
  expect(w.runs[0]?.argv[0]).toBe("/opt/entire");
});

test("a configured command name runs from PATH", { options: { entireBinary: "entire-dev" } }, async ($, on) => {
  const w = world(on, []);
  pin(w);
  w.answers["status"] = { stdout: "ok\n" };

  await start($);
  await entire($, "status");
  expect(w.runs[0]?.argv[0]).toBe("entire-dev");
});

test("ignores a relative configured path, says so, and finds the binary as if unset", { options: { entireBinary: "bin/entire" } }, async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  pin(w);
  w.answers["status"] = { stdout: "ok\n" };
  mock.clock(on);

  // Before the session starts, nothing relative runs either.
  await entire($, "status");
  expect(w.runs[0]?.argv[0]).toBe("entire");

  await start($);
  expect(w.logs.some((m) => m.includes('ignoring the Entire binary option "bin/entire"'))).toBe(true);
  await entire($, "stream");
  expect(w.spawned[0]?.[0]).toBe(PINNED);
  expect(w.spawned.flat()).not.toContain("bin/entire");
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

// The CLI reports a check that failed as `logged_in: false` with an `error`
// and a non-zero exit (authStatusJSONFailure), not on stderr.
test("/entire status reports a login check the server failed, not a logout", async ($, on) => {
  const w = world(on, []);
  w.answers["auth status --json"] = {
    exitCode: 1,
    stdout: JSON.stringify({ logged_in: false, error: "validate token: dial tcp: connection refused", server: "entire.io" }),
  };
  w.answers["status"] = { stdout: "ok\n" };

  const text = (await entire($, "")).text;
  expect(text).toMatch(/Could not check the Entire login: validate token: dial tcp: connection refused/);
  expect(text).not.toMatch(/Not logged in/);
});

test("/entire status reads a login that is no longer valid as logged out", async ($, on) => {
  const w = world(on, []);
  w.answers["auth status --json"] = {
    exitCode: 0,
    stdout: JSON.stringify({ logged_in: false, error: "login is no longer valid; run entire login" }),
  };
  w.answers["status"] = { stdout: "ok\n" };

  expect((await entire($, "")).text).toMatch(/Not logged in/);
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

// A config.json already there is the person's own, and no replacement could
// be made conditional on their editor's changes: it is left as it is.
test("/entire login leaves an existing config.json as it is and says what to add", async ($, on) => {
  const w = world(on, [child(DEVICE_LINES)]);
  noKeyring(w);
  w.contents[CONFIG] = '{"no_auto_update":true}\n';
  w.askAnswer = FILE_CHOICE;
  mock.clock(on);

  const res = await entire($, "login");
  expect(w.contents[CONFIG]).toBe('{"no_auto_update":true}\n');
  expect(w.writes).toEqual([]);
  expect(w.renames).toEqual([]);
  expect(w.spawnEnv[0]?.ENTIRE_TOKEN_STORE).toBe("file");
  const said = `Entire will keep this login in a file for this session only: add "token_store": "file" to ${CONFIG} so later sessions find it.\nOpen https://`;
  expect(res.text?.slice(0, said.length)).toBe(said);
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
  w.askAnswer = FILE_CHOICE;
  mock.clock(on);

  const res = await entire($, "login");
  expect(w.writes).toEqual([["/srv/entire/config.json", '{"token_store":"file"}\n']]);
  expect(w.contents[CONFIG]).toBeUndefined();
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

test("two logins creating config.json at once: one writes it, and the other counts it as saved", async ($, on) => {
  const w = world(on, [child(DEVICE_LINES)]);
  noKeyring(w);
  w.askAnswer = FILE_CHOICE;
  // The first login's write is held until the second login is done.
  const g = gate();
  let held = false;
  w.writeGate = (path) => {
    if (held || path !== CONFIG) return undefined;
    held = true;
    return g.promise;
  };
  const clock = mock.clock(on);

  const first = entire($, "login");
  await clock.settle();
  // As another session would: its environment does not have the first one's choice.
  delete w.env.ENTIRE_TOKEN_STORE;
  const second = await entire($, "login");
  expect(second.text).toMatch(/^Entire will keep your login in a file: "token_store": "file" is now set/);
  g.open();
  expect((await first).text).toMatch(/^Entire will keep your login in a file: "token_store": "file" is now set/);
  expect(w.writes).toEqual([[CONFIG, '{"token_store":"file"}\n']]);
});

test("/entire login leaves a config.json another writer created meanwhile as it is", async ($, on) => {
  const w = world(on, [child(DEVICE_LINES)]);
  noKeyring(w);
  w.askAnswer = FILE_CHOICE;
  // Someone creates config.json just before the login's own write.
  w.writeGate = (path) => {
    if (path === CONFIG) w.contents[CONFIG] = '{"no_auto_update":false}\n';
    return undefined;
  };
  mock.clock(on);

  const res = await entire($, "login");
  expect(res.text).toContain(`for this session only: add "token_store": "file" to ${CONFIG}`);
  expect(w.contents[CONFIG]).toBe('{"no_auto_update":false}\n');
  expect(w.writes).toEqual([]);
});

test("/entire login whose own create is cut short says the file needs replacing", async ($, on) => {
  const w = world(on, [child(DEVICE_LINES)]);
  noKeyring(w);
  // The create leaves an empty config.json behind and rejects.
  w.writeGate = (path) => {
    if (path === CONFIG) w.contents[CONFIG] = "";
    return undefined;
  };
  w.writeError = (path) => (path === CONFIG ? "ENOSPC: no space left on device" : undefined);
  w.askAnswer = FILE_CHOICE;
  mock.clock(on);

  const res = await entire($, "login");
  expect(res.text).toContain(
    `for this session only: replace ${CONFIG}, which is not a regular file holding a JSON object now, with {"token_store": "file"} so later sessions find it.`,
  );
});

test("/entire login whose config.json cannot be created says where to put the choice", async ($, on) => {
  const w = world(on, [child(DEVICE_LINES)]);
  noKeyring(w);
  w.writeError = (path) => (path === CONFIG ? "EACCES: permission denied" : undefined);
  w.askAnswer = FILE_CHOICE;
  mock.clock(on);

  const res = await entire($, "login");
  expect(res.text).toContain(`for this session only: put {"token_store": "file"} in ${CONFIG} so later sessions find it.`);
  expect(w.contents[CONFIG]).toBeUndefined();
  expect(w.removes).toEqual([]);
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
  ["Linux whose config.json is a link (the CLI refuses it before any login)", (w: World) => {
    noKeyring(w);
    w.contents[CONFIG] = "{}";
    w.links.add(CONFIG);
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
  // Its example of a user-owned command is one agent-help calls user-owned
  // (`repo create` is task-driven there), and creating is still held back.
  expect(prompt).toMatch(/user's to run \(such as `entire repo delete`\)/);
  expect(prompt).toMatch(/nothing that creates or changes repositories or projects \(such as `entire repo create`\) is run on this request alone/);
});

// ---- /entire logout -------------------------------------------------------

test("/entire logout runs entire logout and says it ended the logins on other machines too", async ($, on) => {
  const w = world(on, []);
  w.answers["logout"] = { stdout: "Logged out of 1 saved login(s).\n" };

  expect((await entire($, "logout")).text).toBe(
    "Logged out of 1 saved login(s).\n`entire logout` also ends your Entire CLI logins on other machines, not just this one; browser sessions stay signed in.",
  );
  expect(w.runs.map((r) => r.argv)).toEqual([["entire", "logout"]]);
});

test("/entire logout leaves out the other-machines note when the server-side revoke failed", async ($, on) => {
  const w = world(on, []);
  w.answers["logout"] = {
    stdout: "Logged out of 1 saved login(s).\n",
    stderr: 'Warning: server-side session revocation failed for "uk": revoke cli sessions: 503\n',
  };

  const text = (await entire($, "logout")).text;
  expect(text).toBe(
    'Logged out of 1 saved login(s).\nWarning: server-side session revocation failed for "uk": revoke cli sessions: 503',
  );
  expect(text).not.toMatch(/other machines/);
});

test("/entire logout with nothing to log out shows only what the CLI said", async ($, on) => {
  const w = world(on, []);
  w.answers["logout"] = { stdout: "Not logged in.\n" };

  expect((await entire($, "logout")).text).toBe("Not logged in.");
});

test("/entire logout reports a failure", async ($, on) => {
  const w = world(on, []);
  w.answers["logout"] = { exitCode: 1, stderr: "Error: keyring locked\n" };

  expect((await entire($, "logout")).text).toMatch(/`entire logout` failed \(exit 1\):\nError: keyring locked/);
});

test("/entire logout cancels a pending login first and says so", async ($, on) => {
  const c = child(DEVICE_LINES);
  const w = world(on, [c]);
  const clock = mock.clock(on);

  await entire($, "login");
  w.answers["logout"] = { stdout: "Not logged in.\n" };
  expect((await entire($, "logout")).text).toBe("Cancelled the pending `/entire login`.\nNot logged in.");
  await clock.settle();
  expect(c.closed).toBe(true);

  // A code approved after the logout logs no one in, and nothing says so.
  c.push("✓ Login complete.\n");
  c.exit(0);
  await clock.settle();
  expect(w.toasts).toEqual([]);
  expect(w.logs).toEqual([]);
});

for (const [name, held, setup] of [
  ["it checks the login", "run:auth status --json", (_w: World) => {}],
  ["it asks where to keep the login", "ask", (w: World) => {
    noKeyring(w);
    w.askAnswer = FILE_CHOICE;
  }],
] as const) {
  test(`/entire logout while /entire login ${name}: the login starts nothing`, async ($, on) => {
    const w = world(on, [child(DEVICE_LINES)]);
    setup(w);
    const g = gate();
    w.gates[held] = g.promise;
    const clock = mock.clock(on);

    const pending = entire($, "login");
    await clock.settle();
    w.answers["logout"] = { stdout: "Not logged in.\n" };
    expect((await entire($, "logout")).text).toBe("Not logged in.");
    g.open();

    const res = await pending;
    expect(res.text).toMatch(/^Entire login not started: you logged out meanwhile/);
    expect(w.spawned).toEqual([]);
    expect(w.writes).toEqual([]);
  });
}

// ---- /entire <request> ------------------------------------------------------

test("hands any other request to Claude, as a prompt and as context", async ($, on) => {
  const w = world(on, []);
  const clock = mock.clock(on);

  const res = await entire($, "create a repo   for this project");
  expect(res.text).toBe("Asking Claude…");
  expect(res.context?.length).toBe(1);
  const prompt = res.context?.[0] ?? "";
  // The request first, as typed, so a session's first prompt shows it.
  expect(prompt.startsWith("create a repo for this project\n\nThe user typed the request above with `/entire`.")).toBe(true);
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
  expect(res.context?.[0]).toMatch(/^what changed\n/);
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

// The stop awaits its child's exit; a start made meanwhile goes live and
// sets the indicator once, so the old stop must not blank it afterwards.
test("a stop whose child exits slowly leaves a newer stream's indicator on", async ($, on) => {
  const exited = gate();
  const w = world(on, [slowExit(child([liveLine(SID)]), exited.promise), child([liveLine(SID)])]);
  const clock = mock.clock(on);

  await start($);
  expect((await entire($, "stream")).text).toMatch(/^Streaming this session/);
  const stopping = entire($, "stream off");
  await clock.settle();
  expect((await entire($, "stream")).text).toMatch(/^Streaming this session/);
  expect(w.statuses.at(-1)).toBe("● streaming");

  exited.open();
  expect((await stopping).text).toMatch(/Stopped streaming/);
  expect(w.statuses.at(-1)).toBe("● streaming");
  expect((await entire($, "stream status")).text).toMatch(/Streaming this session/);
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
  w.askAnswer = "Stream";
  mock.clock(on);

  // The person approves the start's permission prompt, then its run's own
  // question, which names the session and the rules.
  await $.tool.check({ tool: TOOL, tool_use_id: "tu_1", input: { action: "start" } } as never);
  // Claude Code passes tool arguments directly on the tool.run event (no nested input).
  const startRes = await $.tool.run({ tool: TOOL, tool_use_id: "tu_1", action: "start" } as never);
  expect(w.asked.length).toBe(1);
  expect(w.asked[0]?.question).toMatch(/^Start streaming this session \(s1\) to Entire\? .*\(with built-in redaction rules applied\)/);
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
  // What the CLI resolves, not a fixed promise: here only the built-in rules.
  expect(startCheck.reason).toMatch(/with built-in redaction rules applied/);
  expect(startCheck.reason).not.toMatch(/repository redaction|user redaction|user_redaction/);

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
  w.askAnswer = "Stream";
  mock.clock(on);

  const idleStatus = await $.tool.run({ tool: TOOL, tool_use_id: "tu_idle_1", action: "status" } as never);
  expect(idleStatus.result).toMatch(/Not streaming/);
  expect(idleStatus.result).toMatch(/action "start"/);

  const idleStop = await $.tool.run({ tool: TOOL, tool_use_id: "tu_idle_2", action: "stop" } as never);
  expect(idleStop.result).toMatch(/not streaming/);

  await $.tool.check({ tool: TOOL, tool_use_id: "tu_err_1", input: { action: "start" } } as never);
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
  on("env.get", () => ({ value: undefined }));
  on("process.run", () => ({
    value: { exitCode: 0, stdout: REDACTION_BUILTIN, stderr: "", isStdoutTruncated: false, isStderrTruncated: false },
  }));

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

// ---- a session that ends while a stream starts ------------------------------

const STREAM_WINDOWS = [
  ["the environment", "env:CLAUDE_CODE_REMOTE"],
  ["the PATH", "env:PATH"],
  ["the session id", "session.id"],
  ["the redaction rules", "run:redaction-config --json"],
] as const;

let toolStarts = 0;

/**
 * The stream tool's start as the engine makes it: its permission prompt
 * (tool.check), which the person approves, then its run, whose own question
 * the person answers "Stream" unless the test says otherwise. The prompt's
 * own lookups pass every gate: the windows these tests hold are the run's.
 */
async function toolStart($: Engine, w: World): Promise<string> {
  const id = `tu_start_${++toolStarts}`;
  w.askAnswer ??= "Stream";
  const held = w.gates;
  w.gates = {};
  try {
    await $.tool.check({ tool: TOOL, tool_use_id: id, input: { action: "start" } } as never);
  } finally {
    w.gates = held;
  }
  return String((await $.tool.run({ tool: TOOL, tool_use_id: id, action: "start" } as never)).result);
}

const STREAM_PATHS = [
  ["/entire stream", async ($: Engine, _w: World) => (await entire($, "stream")).text ?? ""],
  ["the stream tool", toolStart],
] as const;

for (const [path, run] of STREAM_PATHS) {
  for (const [what, held] of STREAM_WINDOWS) {
    for (const reason of ["clear", "resume", "prompt_input_exit"] as const) {
      test(`${path} starts nothing when the session ends (${reason}) while it looks up ${what}`, async ($, on) => {
        const w = world(on, [child([liveLine("s1")])], "s1");
        const g = gate();
        w.gates[held] = g.promise;
        const clock = mock.clock(on);

        const starting = run($, w);
        await clock.settle();
        await end($, reason, "s1");
        // A /clear or /resume moves on to the next session.
        w.sessionId = "s2";
        g.open();

        const text = await starting;
        expect(text).toMatch(/session ended while streaming was starting, so nothing was streamed/);
        expect(w.spawned).toEqual([]);
        expect(w.statuses).toEqual([]);
        expect((await entire($, "stream status")).text).toMatch(/Not streaming/);
      });
    }

    test(`${path} held on ${what} still starts once it answers`, async ($, on) => {
      const w = world(on, [child([liveLine("s1")])], "s1");
      const g = gate();
      w.gates[held] = g.promise;
      const clock = mock.clock(on);

      const starting = run($, w);
      await clock.settle();
      expect(w.spawned).toEqual([]);
      g.open();
      expect(await starting).toMatch(/Streaming this session \(s1\)/);
      expect(w.spawned.length).toBe(1);
    });
  }
}

test("a session that ended once can stream again when it is resumed", async ($, on) => {
  const w = world(on, [child([liveLine("s1")])], "s1");
  mock.clock(on);

  await end($, "resume", "s1");
  expect((await entire($, "stream")).text).toMatch(/Streaming this session \(s1\)/);
  expect(w.spawned.length).toBe(1);
});

test("after session start a stream start does not look up whether it runs in the cloud again", async ($, on) => {
  const w = world(on, [child([liveLine(SID)])]);
  mock.clock(on);

  await start($);
  // Held for good: a start that asked would never answer.
  w.gates["env:CLAUDE_CODE_REMOTE"] = gate().promise;
  expect((await entire($, "stream")).text).toMatch(/Streaming this session/);
});

// ---- what the stream says it redacts ----------------------------------------

const SCOPES: [string, Ran, Record<string, string>, RegExp, RegExp][] = [
  [
    "repository and user rules",
    { stdout: REDACTION_ALL },
    {},
    /\(with built-in, repository, and your user redaction rules applied\)/,
    /NOT applied|warning/,
  ],
  [
    "user settings it ignored (a symlink)",
    { stdout: REDACTION_USER_IGNORED },
    {},
    /\(with built-in and repository redaction rules applied; your user_redaction rules are NOT applied; warning: user settings ignored \(settings file \/home\/u\/\.config\/entire\/settings\.json is a symlink\); user_redaction rules not applied\)/,
    /your user redaction rules applied/,
  ],
  [
    "an older CLI with ENTIRE_STREAM_ALLOW_BUILTIN_REDACTION=1",
    REDACTION_UNKNOWN,
    { ENTIRE_STREAM_ALLOW_BUILTIN_REDACTION: "1" },
    /\(with built-in redaction rules only: this entire CLI is too old for repository and user rules/,
    /repository redaction rules applied|your user redaction/,
  ],
];

for (const [name, answer, env, want, notWant] of SCOPES) {
  test(`the stream tool's prompt says what is redacted: ${name}`, async ($, on) => {
    const w = world(on, [], "s1");
    w.answers["redaction-config --json"] = answer;
    Object.assign(w.env, env);

    const check = await $.tool.check({ tool: TOOL, tool_use_id: "tc_scope", input: { action: "start" } });
    expect(check.decision).toBe("ask");
    expect(check.reason).toMatch(want);
    expect(check.reason).not.toMatch(notWant);
  });

  for (const [path, run] of STREAM_PATHS) {
    test(`${path} says what is redacted once it streams: ${name}`, async ($, on) => {
      const w = world(on, [child([liveLine("s1")])], "s1");
      w.answers["redaction-config --json"] = answer;
      Object.assign(w.env, env);
      // /entire stream asks before streaming without the person's own rules;
      // the tool's run always asks.
      w.askAnswer = path === "the stream tool" ? "Stream" : "Stream anyway";
      mock.clock(on);

      const text = await run($, w);
      expect(text).toMatch(/Streaming this session \(s1\)/);
      expect(text).toMatch(want);
      expect(text).not.toMatch(notWant);
    });
  }
}

const REFUSED: [string, Ran, RegExp][] = [
  ["an older CLI", REDACTION_UNKNOWN, /too old for repository\/user redaction rules: upgrade `entire`/],
  [
    "rules that do not resolve",
    { exitCode: 1, stderr: 'Error: invalid redaction.custom_redactions["ticket"]: missing closing )\n' },
    /redaction rules could not be resolved[\s\S]*missing closing \)/,
  ],
  ["a CLI that will not run", new Error("ENOENT: entire"), /^Could not run `entire`/],
];

for (const [name, answer, want] of REFUSED) {
  test(`the stream tool is refused, not offered, with ${name}`, async ($, on) => {
    const w = world(on, [], "s1");
    w.answers["redaction-config --json"] = answer;

    const check = await $.tool.check({ tool: TOOL, tool_use_id: "tc_refused", input: { action: "start" } });
    expect(check.decision).toBe("deny");
    expect(check.reason).toMatch(want);
  });

  for (const [path, run] of STREAM_PATHS) {
    test(`${path} starts nothing with ${name}`, async ($, on) => {
      const w = world(on, [child([liveLine("s1")])], "s1");
      w.answers["redaction-config --json"] = answer;
      mock.clock(on);

      expect(await run($, w)).toMatch(want);
      expect(w.spawned).toEqual([]);
      expect(w.statuses).toEqual([]);
    });
  }
}

// ---- a stop while a start is still looking things up -------------------------

const STOP_PATHS = [
  ["/entire stream off", async ($: Engine) => (await entire($, "stream off")).text ?? ""],
  ["the stream tool's stop", async ($: Engine) => String((await $.tool.run({ tool: TOOL, tool_use_id: "tu_stop", action: "stop" } as never)).result)],
] as const;

const PENDING_WINDOWS = [
  ["the environment", "env:CLAUDE_CODE_REMOTE"],
  ["the PATH", "env:PATH"],
  ["the redaction rules", "run:redaction-config --json"],
] as const;

for (const [path, run] of STREAM_PATHS) {
  for (const [stopPath, stop] of STOP_PATHS) {
    for (const [what, held] of PENDING_WINDOWS) {
      test(`${stopPath} cancels a ${path} start still looking up ${what}`, async ($, on) => {
        const w = world(on, [child([liveLine("s1")])], "s1");
        const g = gate();
        w.gates[held] = g.promise;
        const clock = mock.clock(on);

        const starting = run($, w);
        await clock.settle();
        expect((await entire($, "stream status")).text).toMatch(/^Starting to stream this session \(s1\)/);
        expect((await entire($, "stream")).text).toMatch(/still waiting on the redaction rules or an answer, so this one started nothing/);
        expect(await stop($)).toMatch(/Cancelled the pending start/);
        expect((await entire($, "stream status")).text).toMatch(/Not streaming/);
        g.open();

        expect(await starting).toMatch(/cancelled before it started: nothing was streamed/);
        expect(w.spawned).toEqual([]);
        expect(w.statuses).toEqual([]);

        // A start the person makes afterwards still streams.
        expect(await run($, w)).toMatch(/Streaming this session \(s1\)/);
        expect(w.spawned.length).toBe(1);
      });
    }
  }
}

test("/entire stream off cancels a start waiting on its redaction question", async ($, on) => {
  const w = world(on, [child([liveLine("s1")])], "s1");
  w.answers["redaction-config --json"] = { stdout: REDACTION_USER_IGNORED };
  w.askAnswer = "Stream anyway";
  const g = gate();
  w.gates.ask = g.promise;
  const clock = mock.clock(on);

  const starting = entire($, "stream");
  await clock.settle();
  expect(w.asked.length).toBe(1);
  expect((await entire($, "stream off")).text).toMatch(/Cancelled the pending start/);
  g.open();

  expect((await starting).text).toMatch(/cancelled before it started/);
  expect(w.spawned).toEqual([]);
});

test("a start that finds another still waiting says that one may yet stream nothing", async ($, on) => {
  const w = world(on, [child([liveLine("s1")]), child([liveLine("s1")])], "s1");
  w.answers["redaction-config --json"] = { stdout: REDACTION_USER_IGNORED };
  w.askAnswer = "Don't stream";
  const g = gate();
  w.gates.ask = g.promise;
  const clock = mock.clock(on);

  const slash = entire($, "stream");
  await clock.settle();
  expect(w.asked.length).toBe(1);
  // The tool's own prompt described these rules and was approved, but the
  // slash start's question is still open: the tool must not say "starting".
  await $.tool.check({ tool: TOOL, tool_use_id: "tu_second", input: { action: "start" } } as never);
  const tool = await $.tool.run({ tool: TOOL, tool_use_id: "tu_second", action: "start" } as never);
  expect(tool.isError).toBe(true);
  expect(String(tool.result)).toMatch(/^Another start of this session \(s1\) is still waiting .* may yet stream nothing\. Call the stream tool with action "status"/);
  expect(String(tool.result)).not.toMatch(/Already starting/);
  const second = (await entire($, "stream")).text ?? "";
  expect(second).toMatch(/may yet stream nothing\. Run `\/entire stream status`/);
  g.open();

  expect((await slash).text).toMatch(/^Streaming not started: .*not confirmed/);
  expect(w.spawned).toEqual([]);
  expect((await entire($, "stream status")).text).toMatch(/Not streaming/);
});

test("a cancelled start that resumes leaves a newer pending start cancellable", async ($, on) => {
  const w = world(on, [child([liveLine("s1")]), child([liveLine("s1")])], "s1");
  const first = gate();
  w.gates["run:redaction-config --json"] = first.promise;
  const clock = mock.clock(on);

  const a = entire($, "stream");
  await clock.settle();
  expect((await entire($, "stream off")).text).toMatch(/Cancelled the pending start/);
  const second = gate();
  w.gates["run:redaction-config --json"] = second.promise;
  const b = entire($, "stream");
  await clock.settle();
  // A resumes and ends while B is still pending: B's mark must survive it.
  first.open();
  expect((await a).text).toBe("This start was cancelled before it started; a later start of this session (s1) is still starting.");
  await clock.settle();

  expect((await entire($, "stream status")).text).toMatch(/^Starting to stream this session \(s1\)/);
  expect((await entire($, "stream off")).text).toMatch(/Cancelled the pending start/);
  second.open();
  expect((await b).text).toMatch(/cancelled before it started/);
  expect(w.spawned).toEqual([]);
  expect(w.statuses).toEqual([]);
});

// ---- a stop and a start whose session ids answer out of order ---------------

// Each start and stop is numbered as it arrives, before its session id is
// looked up: what counts is the order the person made them, not the order
// the lookups answer in. Holding the session id gate for only the first call
// and clearing it lets the second call's lookup answer first.

for (const [path, run] of STREAM_PATHS) {
  for (const [stopPath, stop] of STOP_PATHS) {
    test(`${stopPath} made after a start from ${path} cancels it when the stop's session id answers first`, async ($, on) => {
      const w = world(on, [child([liveLine("s1")])], "s1");
      const g = gate();
      w.gates["session.id"] = g.promise;
      const clock = mock.clock(on);

      const starting = run($, w);
      await clock.settle();
      w.gates["session.id"] = undefined;
      expect(await stop($)).toMatch(/This session is not streaming/);
      g.open();

      expect(await starting).toMatch(/Streaming cancelled before it started: nothing was streamed/);
      expect(w.spawned).toEqual([]);
      expect(w.statuses).toEqual([]);
      expect((await entire($, "stream status")).text).toMatch(/Not streaming/);
    });

    test(`${stopPath} made after a start from ${path} cancels it when both session ids answer in order`, async ($, on) => {
      const w = world(on, [child([liveLine("s1")])], "s1");
      const g = gate();
      w.gates["session.id"] = g.promise;
      const clock = mock.clock(on);

      const starting = run($, w);
      await clock.settle();
      const stopping = stop($);
      await clock.settle();
      g.open();

      expect(await stopping).toMatch(/Cancelled the pending start/);
      expect(await starting).toMatch(/Streaming cancelled before it started: nothing was streamed/);
      expect(w.spawned).toEqual([]);
      expect((await entire($, "stream status")).text).toMatch(/Not streaming/);
    });

    test(`${stopPath} made before a start from ${path} leaves it streaming when the stop's session id answers last`, async ($, on) => {
      const c = child([liveLine("s1")]);
      const w = world(on, [c], "s1");
      const g = gate();
      w.gates["session.id"] = g.promise;
      const clock = mock.clock(on);

      const stopping = stop($);
      await clock.settle();
      w.gates["session.id"] = undefined;
      expect(await run($, w)).toMatch(/Streaming this session \(s1\)/);
      g.open();

      expect(await stopping).toMatch(/This session is not streaming/);
      expect(w.spawned.length).toBe(1);
      expect(c.closed).toBe(false);
      expect((await entire($, "stream status")).text).toMatch(/^Streaming this session \(s1\)/);
    });

    test(`${stopPath} made before a start from ${path} leaves it pending when the stop's session id answers last`, async ($, on) => {
      const w = world(on, [child([liveLine("s1")])], "s1");
      const stopGate = gate();
      const rules = gate();
      w.gates["session.id"] = stopGate.promise;
      w.gates["run:redaction-config --json"] = rules.promise;
      const clock = mock.clock(on);

      const stopping = stop($);
      await clock.settle();
      w.gates["session.id"] = undefined;
      const starting = run($, w);
      await clock.settle();
      stopGate.open();

      expect(await stopping).toMatch(/This session is not streaming/);
      expect((await entire($, "stream status")).text).toMatch(/^Starting to stream this session \(s1\)/);
      rules.open();
      expect(await starting).toMatch(/Streaming this session \(s1\)/);
      expect(w.spawned.length).toBe(1);
    });
  }

  test(`a start from ${path} made after an out-of-order stop still streams`, async ($, on) => {
    const w = world(on, [child([liveLine("s1")])], "s1");
    const g = gate();
    w.gates["session.id"] = g.promise;
    const clock = mock.clock(on);

    const starting = run($, w);
    await clock.settle();
    w.gates["session.id"] = undefined;
    await entire($, "stream off");
    g.open();
    expect(await starting).toMatch(/cancelled before it started/);
    expect(w.spawned).toEqual([]);

    // The recorded stop must not block a start the person makes afterwards.
    expect(await run($, w)).toMatch(/Streaming this session \(s1\)/);
    expect(w.spawned.length).toBe(1);
  });

  // The start a stop overtook answers last, after a later start streams: it
  // must not say nothing was streamed.
  test(`a start from ${path} an out-of-order stop cancelled says a later start streams`, async ($, on) => {
    const w = world(on, [child([liveLine("s1")])], "s1");
    const g = gate();
    w.gates["session.id"] = g.promise;
    const clock = mock.clock(on);

    const starting = run($, w);
    await clock.settle();
    w.gates["session.id"] = undefined;
    await entire($, "stream off");
    expect(await run($, w)).toMatch(/Streaming this session \(s1\)/);
    g.open();

    expect(await starting).toBe("This start was cancelled before it started, but a later one is streaming this session (s1) to Entire.");
    expect(w.spawned.length).toBe(1);
    expect((await entire($, "stream status")).text).toMatch(/^Streaming this session \(s1\)/);
  });

  test(`a start from ${path} a stop cancelled while it looked up the rules says a later start streams`, async ($, on) => {
    const w = world(on, [child([liveLine("s1")])], "s1");
    const g = gate();
    w.gates["run:redaction-config --json"] = g.promise;
    const clock = mock.clock(on);

    const starting = run($, w);
    await clock.settle();
    expect((await entire($, "stream off")).text).toMatch(/Cancelled the pending start/);
    w.gates["run:redaction-config --json"] = undefined;
    expect(await run($, w)).toMatch(/Streaming this session \(s1\)/);
    g.open();

    expect(await starting).toBe("This start was cancelled before it started, but a later one is streaming this session (s1) to Entire.");
    expect(w.spawned.length).toBe(1);
  });

  test(`a stop of another session does not cancel a start from ${path} whose session id answers last`, async ($, on) => {
    const w = world(on, [child([liveLine("s1")])], "s1");
    const g = gate();
    w.gates["session.id"] = g.promise;
    const clock = mock.clock(on);

    const starting = run($, w);
    await clock.settle();
    w.gates["session.id"] = undefined;
    w.sessionId = "s2";
    expect((await entire($, "stream off")).text).toBe("This session is not streaming.");
    w.sessionId = "s1";
    g.open();

    expect(await starting).toMatch(/Streaming this session \(s1\)/);
    expect(w.spawned.length).toBe(1);
  });
}

// ---- the rules a stream runs under are the ones the person was shown ---------

// The permission prompt's text may not be shown, so the run's own question
// names the rules as they are at the run, not as the prompt described them.
test("the stream tool's run asks with the rules as they are at the run, after its prompt described others", async ($, on) => {
  const w = world(on, [child([liveLine("s1")])], "s1");
  w.answers["redaction-config --json"] = { stdout: REDACTION_ALL };
  w.askAnswer = "Stream";
  mock.clock(on);

  const check = await $.tool.check({ tool: TOOL, tool_use_id: "tu_bind", input: { action: "start" } } as never);
  expect(check.reason).toMatch(/your user redaction rules applied/);
  w.answers["redaction-config --json"] = { stdout: REDACTION_USER_IGNORED };

  const res = await $.tool.run({ tool: TOOL, tool_use_id: "tu_bind", action: "start" } as never);
  expect(w.asked.length).toBe(1);
  expect(w.asked[0]?.question).toMatch(/your user_redaction rules are NOT applied/);
  expect(res.isError).toBeUndefined();
  expect(String(res.result)).toMatch(/Streaming this session \(s1\) .*your user_redaction rules are NOT applied/);
  expect(w.spawned.length).toBe(1);
});

test("the stream tool asks once, in its run's own question, when the user rules are off", async ($, on) => {
  const w = world(on, [child([liveLine("s1")])], "s1");
  w.answers["redaction-config --json"] = { stdout: REDACTION_USER_IGNORED };
  w.askAnswer = "Stream";
  mock.clock(on);

  const check = await $.tool.check({ tool: TOOL, tool_use_id: "tu_degraded", input: { action: "start" } } as never);
  expect(check.reason).toMatch(/your user_redaction rules are NOT applied/);
  const res = await $.tool.run({ tool: TOOL, tool_use_id: "tu_degraded", action: "start" } as never);
  expect(String(res.result)).toMatch(/Streaming this session \(s1\)/);
  expect(w.asked.length).toBe(1);
  expect(w.asked[0]?.question).toMatch(/your user_redaction rules are NOT applied/);
  expect(w.asked[0]?.options).toEqual(["Stream", "Don't stream"]);
  expect(w.spawned.length).toBe(1);
});

const DEGRADED: [string, Ran, Record<string, string>][] = [
  ["without the user rules", { stdout: REDACTION_USER_IGNORED }, {}],
  ["with built-in rules only", REDACTION_UNKNOWN, { ENTIRE_STREAM_ALLOW_BUILTIN_REDACTION: "1" }],
];

for (const [name, answer, env] of DEGRADED) {
  test(`/entire stream ${name} asks before it spawns, and streams once confirmed`, async ($, on) => {
    const w = world(on, [child([liveLine("s1")])], "s1");
    w.answers["redaction-config --json"] = answer;
    Object.assign(w.env, env);
    w.askAnswer = "Stream anyway";
    const g = gate();
    w.gates.ask = g.promise;
    const clock = mock.clock(on);

    const starting = entire($, "stream");
    await clock.settle();
    expect(w.asked.length).toBe(1);
    expect(w.asked[0]?.question).toMatch(/Stream it anyway\?$/);
    expect(w.asked[0]?.options).toEqual(["Stream anyway", "Don't stream"]);
    expect(w.spawned).toEqual([]);
    g.open();

    expect((await starting).text).toMatch(/Streaming this session \(s1\)/);
    expect(w.spawned.length).toBe(1);
  });

  for (const [refusal, reply] of [
    ["declined", "Don't stream"],
    ["dismissed or unanswerable (-p)", new Error("no one to ask")],
  ] as const) {
    test(`/entire stream ${name} starts nothing when the question is ${refusal}`, async ($, on) => {
      const w = world(on, [child([liveLine("s1")])], "s1");
      w.answers["redaction-config --json"] = answer;
      Object.assign(w.env, env);
      w.askAnswer = reply;
      mock.clock(on);

      expect((await entire($, "stream")).text).toMatch(/^Streaming not started: .*not confirmed/);
      expect(w.asked.length).toBe(1);
      expect(w.spawned).toEqual([]);
      expect(w.statuses).toEqual([]);
      expect((await entire($, "stream status")).text).toMatch(/Not streaming/);
    });
  }
}

// Every tool run asks, naming the rules as they are now, whatever they are:
// after an approved prompt (Claude Code may show it without its text), and
// with no kept prompt (the check hook failed and the generic fallback named
// no rules, no check ran for this call at all, or later prompts pushed this
// one's out).
const PROMPTS = [
  ["after its approved prompt", "tu_unchecked"],
  ["whose prompt named no rules", "tu_other"],
] as const;

const UNKEPT_RULES: [string, string, RegExp][] = [
  ["without the user rules", REDACTION_USER_IGNORED, /\(with built-in and repository redaction rules applied; your user_redaction rules are NOT applied; .*\)/],
  ["with every rule applied", REDACTION_ALL, /\(with built-in, repository, and your user redaction rules applied\)/],
];

for (const [name, rules, described] of UNKEPT_RULES) {
  for (const [refusal, reply] of [
    ["declined", "Don't stream"],
    ["dismissed or unanswerable (-p)", new Error("no one to ask")],
  ] as const) {
    for (const [prompted, checkId] of PROMPTS) {
      test(`the stream tool's run ${prompted} starts nothing ${name} when the question is ${refusal}`, async ($, on) => {
        const w = world(on, [child([liveLine("s1")])], "s1");
        w.answers["redaction-config --json"] = { stdout: REDACTION_ALL };
        w.askAnswer = reply;
        mock.clock(on);

        // This call's prompt, or one for another call, which keeps nothing for this one.
        await $.tool.check({ tool: TOOL, tool_use_id: checkId, input: { action: "start" } } as never);
        w.answers["redaction-config --json"] = { stdout: rules };
        const res = await $.tool.run({ tool: TOOL, tool_use_id: "tu_unchecked", action: "start" } as never);
        expect(res.isError).toBe(true);
        expect(String(res.result)).toMatch(/^Streaming not started: .*not confirmed\. Call the stream tool with action "start" again/);
        expect(w.asked.length).toBe(1);
        expect(w.asked[0]?.question).toMatch(/^Start streaming this session \(s1\) to Entire\? It would upload the conversation so far \(.*\) and follow it live\.$/);
        expect(w.asked[0]?.question).toMatch(described);
        expect(w.asked[0]?.options).toEqual(["Stream", "Don't stream"]);
        expect(w.spawned).toEqual([]);
        expect(w.statuses).toEqual([]);
      });
    }
  }

  test(`the stream tool's run whose prompt named no rules streams ${name} once the question is confirmed`, async ($, on) => {
    const w = world(on, [child([liveLine("s1")])], "s1");
    w.answers["redaction-config --json"] = { stdout: rules };
    w.askAnswer = "Stream";
    const g = gate();
    w.gates.ask = g.promise;
    const clock = mock.clock(on);

    const running = $.tool.run({ tool: TOOL, tool_use_id: "tu_unchecked", action: "start" } as never);
    await clock.settle();
    expect(w.asked.length).toBe(1);
    expect(w.asked[0]?.question).toMatch(described);
    expect(w.spawned).toEqual([]);
    g.open();

    expect(String((await running).result)).toMatch(/Streaming this session \(s1\)/);
    expect(w.asked.length).toBe(1);
    expect(w.spawned.length).toBe(1);
  });
}

// ---- rules that change while the module's own question is open --------------

// REDACTION_USER_IGNORED's labels (built-in and repository, user rules not
// applied), another repository rule.
const REDACTION_USER_IGNORED_OTHER_PATTERN = JSON.stringify({
  scanners: { betterleaks: true, goredact: true },
  pii: { enabled: false },
  inline: { ticket: "T-[0-9]" },
  user_rules_checked: false,
  warnings: ["user settings ignored (settings file /home/u/.config/entire/settings.json is a symlink); user_redaction rules not applied"],
});
// REDACTION_USER_IGNORED with the repository rules gone.
const REDACTION_USER_IGNORED_NO_REPO = JSON.stringify({
  scanners: { betterleaks: true, goredact: true },
  pii: { enabled: false },
  user_rules_checked: false,
  warnings: ["user settings ignored (settings file /home/u/.config/entire/settings.json is a symlink); user_redaction rules not applied"],
});

// The questions the module asks itself, with their yes: /entire stream
// without the person's own rules, and a stream tool run whose prompt was not
// kept (no check ran for its call).
const ASKING_PATHS = [
  ["/entire stream's question", "Stream anyway", async ($: Engine) => ({ text: (await entire($, "stream")).text ?? "", isError: undefined })],
  [
    "the stream tool's question",
    "Stream",
    async ($: Engine) => {
      const res = await $.tool.run({ tool: TOOL, tool_use_id: "tu_unkept", action: "start" } as never);
      return { text: String(res.result), isError: res.isError };
    },
  ],
] as const;

const WHILE_ASKING: [string, string][] = [
  ["a rule changed under the same labels", REDACTION_USER_IGNORED_OTHER_PATTERN],
  ["the repository rules were removed", REDACTION_USER_IGNORED_NO_REPO],
];

function redactionLookups(w: World): number {
  return w.runs.filter((r) => r.argv.slice(1).join(" ") === "redaction-config --json").length;
}

for (const [path, yes, run] of ASKING_PATHS) {
  for (const [name, after] of WHILE_ASKING) {
    test(`${path} answered yes starts nothing when, while it was open, ${name}`, async ($, on) => {
      const w = world(on, [child([liveLine("s1")])], "s1");
      w.answers["redaction-config --json"] = { stdout: REDACTION_USER_IGNORED };
      w.askAnswer = yes;
      const g = gate();
      w.gates.ask = g.promise;
      const clock = mock.clock(on);

      const starting = run($);
      await clock.settle();
      expect(w.asked.length).toBe(1);
      expect(w.asked[0]?.question).toMatch(/with built-in and repository redaction rules applied/);
      w.answers["redaction-config --json"] = { stdout: after };
      g.open();

      const res = await starting;
      expect(res.text).toMatch(/^The redaction rules changed while the question was open, so nothing was streamed/);
      expect(res.text).toMatch(/to be asked with the current rules\.$/);
      expect(res.isError).toBe(path === "the stream tool's question" ? true : undefined);
      expect(redactionLookups(w)).toBe(2);
      expect(w.spawned).toEqual([]);
      expect(w.statuses).toEqual([]);
      expect((await entire($, "stream status")).text).toMatch(/Not streaming/);

      // Asked again, the question names the rules as they are now, and its yes streams.
      w.gates.ask = undefined;
      expect((await run($)).text).toMatch(/Streaming this session \(s1\)/);
      expect(w.asked.length).toBe(2);
      expect(w.spawned.length).toBe(1);
    });
  }

  test(`${path} answered yes streams when the rules it named still hold, looking them up again`, async ($, on) => {
    const w = world(on, [child([liveLine("s1")])], "s1");
    w.answers["redaction-config --json"] = { stdout: REDACTION_USER_IGNORED };
    w.askAnswer = yes;
    mock.clock(on);

    expect((await run($)).text).toMatch(/Streaming this session \(s1\)/);
    expect(redactionLookups(w)).toBe(2);
    expect(w.spawned.length).toBe(1);
  });

  test(`/entire stream off cancels a start that ${path} confirmed while it looks the rules up again`, async ($, on) => {
    const w = world(on, [child([liveLine("s1")])], "s1");
    w.answers["redaction-config --json"] = { stdout: REDACTION_USER_IGNORED };
    w.askAnswer = yes;
    const asking = gate();
    w.gates.ask = asking.promise;
    const clock = mock.clock(on);

    const starting = run($);
    await clock.settle();
    expect(w.asked.length).toBe(1);
    const lookup = gate();
    w.gates["run:redaction-config --json"] = lookup.promise;
    asking.open();
    await clock.settle();
    expect(redactionLookups(w)).toBe(2);
    expect((await entire($, "stream off")).text).toMatch(/Cancelled the pending start/);
    lookup.open();

    expect((await starting).text).toMatch(/cancelled before it started/);
    expect(w.spawned).toEqual([]);
  });

  test(`${path} confirmed starts nothing when the session ends while it looks the rules up again`, async ($, on) => {
    const w = world(on, [child([liveLine("s1")])], "s1");
    w.answers["redaction-config --json"] = { stdout: REDACTION_USER_IGNORED };
    w.askAnswer = yes;
    const asking = gate();
    w.gates.ask = asking.promise;
    const clock = mock.clock(on);

    const starting = run($);
    await clock.settle();
    const lookup = gate();
    w.gates["run:redaction-config --json"] = lookup.promise;
    asking.open();
    await clock.settle();
    await end($, "clear", "s1");
    lookup.open();

    expect((await starting).text).toMatch(/ended while streaming was starting, so nothing was streamed/);
    expect(w.spawned).toEqual([]);
  });

  test(`${path} confirmed works out the child's PATH again: a pinned-bin link gone meanwhile starts nothing`, async ($, on) => {
    const w = world(on, [child([liveLine(SID)])]);
    w.answers["redaction-config --json"] = { stdout: REDACTION_USER_IGNORED };
    pin(w, RENAMED);
    w.files.add("/other/bin/entire");
    w.env.PATH = "/other/bin:/usr/bin";
    w.realPaths[`${PINNED_BIN}/entire`] = RENAMED;
    w.askAnswer = yes;
    const g = gate();
    w.gates.ask = g.promise;
    const clock = mock.clock(on);

    await start($);
    const starting = run($);
    await clock.settle();
    expect(w.asked.length).toBe(1);
    delete w.realPaths[`${PINNED_BIN}/entire`];
    g.open();

    expect((await starting).text).toMatch(/would not be \/opt\/beta\/entire-beta,/);
    expect(w.spawned).toEqual([]);
  });
}

// A prompt is kept for at most 16 calls: the run of one pushed out asks with
// the rules as they are now, never streams under rules nobody was shown.
for (const [refusal, reply] of [
  ["declined", "Don't stream"],
  ["dismissed or unanswerable (-p)", new Error("no one to ask")],
] as const) {
  test(`a stream tool run whose kept prompt was pushed out asks with the current rules, and starts nothing when ${refusal}`, async ($, on) => {
    const w = world(on, [child([liveLine("s1")])], "s1");
    w.answers["redaction-config --json"] = { stdout: REDACTION_ALL };
    mock.clock(on);

    for (let i = 0; i < 17; i++) {
      const check = await $.tool.check({ tool: TOOL, tool_use_id: `tu_${i}`, input: { action: "start" } } as never);
      expect(String(check.reason)).toMatch(/with built-in, repository, and your user redaction rules applied/);
    }
    w.answers["redaction-config --json"] = { stdout: REDACTION_BUILTIN };
    w.askAnswer = reply;

    const res = await $.tool.run({ tool: TOOL, tool_use_id: "tu_0", action: "start" } as never);
    expect(res.isError).toBe(true);
    expect(String(res.result)).toMatch(/^Streaming not started: it would upload the conversation so far with built-in redaction rules applied, and that was not confirmed/);
    expect(w.asked.length).toBe(1);
    expect(w.asked[0]?.question).toMatch(/\(with built-in redaction rules applied\) and follow it live\.$/);
    expect(w.spawned).toEqual([]);
    expect(w.statuses).toEqual([]);
  });
}

test("a stream tool run whose kept prompt was pushed out streams once the question is confirmed", async ($, on) => {
  const w = world(on, [child([liveLine("s1")])], "s1");
  w.answers["redaction-config --json"] = { stdout: REDACTION_ALL };
  mock.clock(on);

  for (let i = 0; i < 17; i++) await $.tool.check({ tool: TOOL, tool_use_id: `tu_${i}`, input: { action: "start" } } as never);
  w.answers["redaction-config --json"] = { stdout: REDACTION_BUILTIN };
  w.askAnswer = "Stream";

  const res = await $.tool.run({ tool: TOOL, tool_use_id: "tu_0", action: "start" } as never);
  expect(String(res.result)).toMatch(/Streaming this session \(s1\) .*\(with built-in redaction rules applied\)/);
  expect(w.asked.length).toBe(1);
  expect(w.spawned.length).toBe(1);
});

// ---- the session a stream tool prompt named -----------------------------------

for (const ended of [true, false]) {
  test(`the stream tool starts nothing when its prompt named another session${ended ? " that has since ended" : ""}`, async ($, on) => {
    const w = world(on, [child([liveLine("B")])], "A");
    w.askAnswer = "Stream";
    mock.clock(on);

    const check = await $.tool.check({ tool: TOOL, tool_use_id: "tu_x", input: { action: "start" } } as never);
    expect(String(check.reason)).toMatch(/^Start streaming Claude session A to Entire/);
    // A /clear ends A and moves on to B before the call runs.
    if (ended) await end($, "clear", "A");
    w.sessionId = "B";

    const res = await $.tool.run({ tool: TOOL, tool_use_id: "tu_x", action: "start" } as never);
    expect(res.isError).toBe(true);
    expect(String(res.result)).toMatch(
      /^The Claude session changed after the permission prompt named it \(A, now B\), so nothing was streamed\. Call the stream tool with action "start" again/,
    );
    expect(w.spawned).toEqual([]);
    expect(w.statuses).toEqual([]);
    expect(w.asked).toEqual([]);

    // A prompt that names B, and its run, stream B.
    const again = await $.tool.check({ tool: TOOL, tool_use_id: "tu_y", input: { action: "start" } } as never);
    expect(String(again.reason)).toMatch(/^Start streaming Claude session B to Entire/);
    expect(String((await $.tool.run({ tool: TOOL, tool_use_id: "tu_y", action: "start" } as never)).result)).toMatch(
      /Streaming this session \(B\)/,
    );
    expect(w.spawned.length).toBe(1);
    expect(w.spawned[0]?.[3]).toBe("claude:B");
  });
}

test("the stream tool starts nothing when the session its prompt named ended and was resumed before the run", async ($, on) => {
  const w = world(on, [child([liveLine("s1")])], "s1");
  w.askAnswer = "Stream";
  mock.clock(on);

  await $.tool.check({ tool: TOOL, tool_use_id: "tu_x", input: { action: "start" } } as never);
  await end($, "resume", "s1");

  const res = await $.tool.run({ tool: TOOL, tool_use_id: "tu_x", action: "start" } as never);
  expect(String(res.result)).toMatch(/session ended while streaming was starting, so nothing was streamed/);
  expect(w.spawned).toEqual([]);
  expect(w.statuses).toEqual([]);

  // A prompt made after the resume streams.
  await $.tool.check({ tool: TOOL, tool_use_id: "tu_y", input: { action: "start" } } as never);
  expect(String((await $.tool.run({ tool: TOOL, tool_use_id: "tu_y", action: "start" } as never)).result)).toMatch(
    /Streaming this session \(s1\)/,
  );
  expect(w.spawned.length).toBe(1);
});

/** A lookup (the session id, a variable) that fails, as when the engine cannot answer it. */
function failedLookup(): Promise<void> {
  const failed = Promise.reject(new Error("session unavailable"));
  failed.catch(() => {});
  return failed;
}

// A prompt whose session lookup failed said "this session": any session
// that ended since it may have been that one.
for (const [reason, next] of [
  ["clear", "s2"],
  ["resume", "s1"],
] as const) {
  test(`the stream tool starts nothing when the session its "this session" prompt described ended (${reason})`, async ($, on) => {
    const w = world(on, [child([liveLine(next)])], "s1");
    mock.clock(on);

    w.gates["session.id"] = failedLookup();
    const check = await $.tool.check({ tool: TOOL, tool_use_id: "tu_x", input: { action: "start" } } as never);
    expect(String(check.reason)).toMatch(/^Start streaming this session to Entire/);
    w.gates["session.id"] = undefined;
    await end($, reason, "s1");
    w.sessionId = next;

    const res = await $.tool.run({ tool: TOOL, tool_use_id: "tu_x", action: "start" } as never);
    expect(String(res.result)).toMatch(/session ended while streaming was starting, so nothing was streamed/);
    expect(w.spawned).toEqual([]);
    expect(w.statuses).toEqual([]);
    expect(w.asked).toEqual([]);
  });
}

test(`the stream tool's "this session" prompt streams when no session ended before its run`, async ($, on) => {
  const w = world(on, [child([liveLine("s1")])], "s1");
  w.askAnswer = "Stream";
  mock.clock(on);

  w.gates["session.id"] = failedLookup();
  await $.tool.check({ tool: TOOL, tool_use_id: "tu_x", input: { action: "start" } } as never);
  w.gates["session.id"] = undefined;

  expect(String((await $.tool.run({ tool: TOOL, tool_use_id: "tu_x", action: "start" } as never)).result)).toMatch(
    /Streaming this session \(s1\)/,
  );
  expect(w.asked.length).toBe(1);
  expect(w.spawned.length).toBe(1);
});

test("/entire stream with every rule applied asks nothing", async ($, on) => {
  const w = world(on, [child([liveLine("s1")])], "s1");
  w.answers["redaction-config --json"] = { stdout: REDACTION_ALL };
  mock.clock(on);

  expect((await entire($, "stream")).text).toMatch(/Streaming this session \(s1\)/);
  expect(w.asked).toEqual([]);
});

// Rule packs carry every rule's regex, so a valid configuration can be far
// larger than the output cap the module shows; it is read whole.
test("/entire stream reads redaction rules larger than the output cap", async ($, on) => {
  const w = world(on, [child([liveLine("s1")])], "s1");
  const rules = Array.from({ length: 2000 }, (_, i) => ({ id: `rule-${i}`, regex: `(?i)secret-${i}-[A-Za-z0-9]{32}` }));
  const big = JSON.stringify({ ...JSON.parse(REDACTION_ALL), packs: [{ name: "big", rules }] });
  expect(big.length).toBeGreaterThan(64 * 1024);
  w.answers["redaction-config --json"] = { stdout: big };
  mock.clock(on);

  expect((await entire($, "stream")).text).toMatch(/Streaming this session \(s1\)/);
  expect(w.spawned).toHaveLength(1);
});

test("/entire stream refuses redaction rules the engine had to cut", async ($, on) => {
  const w = world(on, [], "s1");
  w.answers["redaction-config --json"] = { stdout: REDACTION_ALL.slice(0, 40), isStdoutTruncated: true };
  mock.clock(on);

  const res = await entire($, "stream");
  expect(res.text).toMatch(/redaction rules are too large to read/);
  expect(w.spawned).toEqual([]);
});
