// Which `entire` the module runs, found in the order capture.sh and
// session-start.sh use:
//   1. the entireBinary option: an absolute path, or a command name looked up
//      on PATH; a relative path is ignored, since it would depend on the
//      session's directory;
//   2. the binary `entire enable --global` pinned for its user-level hooks
//      (user-hooks-binary.json in Entire's config directory, the record the
//      CLI itself reads), when it is there: the desktop app often has no
//      `entire` on PATH. The scripts' one-line user-hooks-binary.path is not
//      read here: an older CLI rewrites or removes only the JSON, which can
//      leave that line stale;
//   3. `entire` on PATH;
//   4. `entire` in the directory the SessionStart script installs into when
//      that is not the plugin's data folder (ENTIRE_PLUGIN_INSTALL_DIR, else
//      /usr/local/bin): Claude Code's PATH often lacks it (the desktop app's
//      has no /usr/local/bin), as the scripts' hooks do;
//   5. the copy the SessionStart script installed in the plugin's data folder.
// The module only looks for files: whether a binary can capture is the
// scripts' question, not the module's.

import type { EngineInterface } from "claude-code";
import { configDir, isAbsolutePath, sessionPlatform } from "./shared.ts";

/** The record the CLI reads: compact JSON, `{"path":"<absolute path>"}`. */
const PIN_JSON_FILE = "user-hooks-binary.json";

/** What the entireBinary option asks for: the trimmed option, `undefined` when unset; `ignored` for a relative path. */
export type ConfiguredBinary = { bin: string } | { ignored: string } | undefined;

export function configuredBinary(option: unknown): ConfiguredBinary {
  const value = String(option ?? "").trim();
  if (!value) return undefined;
  if (isAbsolutePath(value)) return { bin: value };
  if (value.includes("/") || value.includes("\\")) return { ignored: value };
  return { bin: value };
}

/** The binary to run when no option names one, and a directory to put first on PATH for Claude's own commands. */
export type FoundBinary = { bin: string; pathDir?: string };

export async function findBinary($: EngineInterface, path: string, dataDir: string | undefined): Promise<FoundBinary> {
  const pinned = await pinnedBinary($);
  if (pinned) return { bin: pinned };
  if (await onPath($, path)) return { bin: "entire" };
  // No PATH entry for it: the directory is shared, and its other tools must
  // not move ahead of the user's own.
  const installed = await installDirBinary($);
  if (installed) return { bin: installed };
  const dir = dataDir ? `${dataDir}/bin` : "";
  if (dir && (await $.fs.exists(`${dir}/entire`))) return { bin: `${dir}/entire`, pathDir: dir };
  return { bin: "entire" };
}

/** `entire` in the SessionStart script's install directory, when it is there. */
async function installDirBinary($: EngineInterface): Promise<string | undefined> {
  let set: string | undefined;
  try {
    set = await $.env.get("ENTIRE_PLUGIN_INSTALL_DIR");
  } catch {
    // Unreadable: the script may be using another directory, so none here.
    return undefined;
  }
  const dir = (set ?? "").trim() || "/usr/local/bin";
  if (!isAbsolutePath(dir)) return undefined;
  const bin = `${dir.replace(/[\\/]+$/, "")}/entire`;
  return (await $.fs.exists(bin).catch(() => false)) ? bin : undefined;
}

/** The binary global enable pinned, when its record is readable and the binary is there. */
export async function pinnedBinary($: EngineInterface): Promise<string | undefined> {
  const dir = await configDir($);
  if (!dir) return undefined;
  const pinned = await readPinJSON($, `${dir}/${PIN_JSON_FILE}`);
  if (!pinned) return undefined;
  return (await $.fs.exists(pinned).catch(() => false)) ? pinned : undefined;
}

/** A record file's text; undefined when it is missing, a link (the CLI reads neither), or unreadable. */
async function readRecord($: EngineInterface, path: string): Promise<string | undefined> {
  try {
    if (!(await $.fs.exists(path))) return undefined;
    if ((await $.fs.stat(path)).isLink) return undefined;
    return await $.fs.read(path);
  } catch {
    return undefined;
  }
}

async function readPinJSON($: EngineInterface, path: string): Promise<string | undefined> {
  const text = await readRecord($, path);
  if (text === undefined) return undefined;
  try {
    const parsed: unknown = JSON.parse(text);
    const pinned = (parsed as { path?: unknown } | null)?.path;
    return typeof pinned === "string" && !/[\r\n]/.test(pinned) && isAbsolutePath(pinned) ? pinned : undefined;
  } catch {
    return undefined;
  }
}

/** Whether a directory on PATH holds `entire`. */
async function onPath($: EngineInterface, path: string): Promise<boolean> {
  for (const dir of path.split(":")) {
    if (dir && (await $.fs.exists(`${dir}/entire`))) return true;
  }
  return false;
}

/** The PATH for the `entire stream attach` child: `path` when it needs one, none to keep the session's, or why no PATH works. */
export type StreamChildPath = { path?: string } | { unavailable: string };

/**
 * The PATH for the `entire stream attach` child, from the session's `path`
 * as it is when the stream starts (undefined when it could not be read). The
 * stream plugin runs the first `entire` on its PATH for its token and
 * redaction rules, which must be bin's, the binary whose
 * `entire redaction-config` the consent text described. So:
 *   - bin is `entire` from PATH, or the first `entire` on PATH lands on the
 *     same file as bin (a link to it counts): the session's PATH;
 *   - the link session-start.sh made, `<dataDir>/pinned-bin/entire`, lands
 *     on bin: that directory first, which holds only Entire's binaries;
 *   - bin is named `entire`: its own directory first;
 *   - anything else (a binary under another name, with no such link): no
 *     PATH would do, and the stream starts nothing.
 * A command name other than `entire` is found on PATH first. A PATH entry
 * whose `entire` cannot be looked at is never taken for bin, and the lookup
 * does not move past it, since the child's own lookup would not either. Only
 * the child gets the PATH, so Claude's own shell commands are not handed a
 * whole shared bin directory. A Windows path, or a command name on a Windows
 * PATH when the session runs on Windows, follows windowsChildPath's rules
 * instead.
 */
export async function streamChildPath(
  $: EngineInterface,
  bin: string,
  path: string | undefined,
  dataDir: string | undefined,
): Promise<StreamChildPath> {
  // A command name goes through the Windows lookup only on Windows itself: a
  // POSIX PATH can hold a `;` or a `\` too, and there it is found by `:`.
  const windows = isAbsolutePath(bin)
    ? !bin.startsWith("/")
    : path !== undefined && isWindowsPath(path) && (await sessionPlatform($)) === "windows";
  if (bin === "entire" && !windows) return {};
  if (windows) return windowsChildPath($, bin, path);
  if (path === undefined) return unreadablePath(bin);
  let target = bin;
  if (!isAbsolutePath(bin)) {
    const found = await firstOnPath($, path, bin);
    if (found === undefined) {
      return { unavailable: `Streaming not started: could not find \`${bin}\` on PATH to check that the stream plugin's \`entire\` is that binary.` };
    }
    if (!found.checked) {
      return { unavailable: `Streaming not started: could not look at ${found.at} on PATH to find which \`${bin}\` runs.` };
    }
    target = found.at;
  }
  const real = await realPathOf($, target);
  const same = async (candidate: string) => candidate === target || (real !== undefined && (await realPathOf($, candidate)) === real);
  const first = await firstOnPath($, path, "entire");
  if (first?.checked && (await same(first.at))) return {};
  const linkDir = dataDir ? `${dataDir}/pinned-bin` : "";
  if (linkDir && real !== undefined && (await realPathOf($, `${linkDir}/entire`)) === real) return { path: prependDir(linkDir, path) };
  const cut = target.lastIndexOf("/");
  if (target.slice(cut + 1) === "entire") return { path: prependDir(target.slice(0, cut) || "/", path) };
  return otherName(target === bin ? bin : `${bin} (${target})`, "entire");
}

/**
 * The child's PATH on native Windows. The stream plugin finds `entire` with
 * Go's exec.LookPath: in each `;`-separated entry in turn, `entire` with each
 * PATHEXT extension in PATHEXT's order (.com, .exe, .bat, .cmd without one),
 * so an `entire.com` or an `entire.cmd` shim can come before `entire.exe`.
 * That lookup is walked here (windowsLookPath), and:
 *   - a binary named `entire.exe` (any case) puts its own directory first,
 *     unless an `entire` there with an extension PATHEXT tries before .exe
 *     (or no .exe at all) would win. A directory with a `;` in its name goes
 *     in double quotes, which that lookup strips;
 *   - the command name `entire.exe` or `entire` keeps the session's PATH,
 *     but only when that lookup lands on an `entire.exe`: that is then the
 *     first `entire.exe` on PATH, the one a lookup of the name by PATH order
 *     runs. Anything else (an `entire.com` or a shim first, no `entire` at
 *     all, an entry that cannot be looked at first) starts nothing, as the
 *     module cannot tell which binary it runs. A relative entry is never
 *     looked in (it would be read against the session's directory, a
 *     repository's own files): exec.LookPath refuses a hit there, so the
 *     child would start nothing rather than run other rules;
 *   - any other name, or a PATH or PATHEXT that could not be read, starts
 *     nothing.
 * A lookup that tries the working directory or the program's own directory
 * before PATH is not modelled: an `entire` there is the person's own.
 * A renamed binary has no pinned-bin route here: that link is named `entire`,
 * without the `.exe` the lookup needs, and is made only where real symbolic
 * links work.
 */
async function windowsChildPath($: EngineInterface, bin: string, path: string | undefined): Promise<StreamChildPath> {
  const cut = Math.max(bin.lastIndexOf("\\"), bin.lastIndexOf("/"));
  const name = bin.slice(cut + 1).toLowerCase();
  if (name !== "entire.exe" && !(cut < 0 && name === "entire")) return otherName(bin, "entire.exe");
  if (path === undefined) return unreadablePath(bin);
  const exts = await pathExts($);
  if (exts === undefined) {
    return { unavailable: `Streaming not started: could not read the session's PATHEXT to check that the stream plugin's \`entire\` is ${bin}.` };
  }
  // Without .exe in PATHEXT the lookup never runs an entire.exe, wherever it is.
  if (!exts.includes(".exe")) {
    return {
      unavailable:
        `Streaming not started: the session's PATHEXT does not list .exe, so the Entire stream plugin's lookup of \`entire\` ` +
        `would never run ${bin}, the binary whose redaction rules apply. Add .EXE to PATHEXT.`,
    };
  }
  if (cut < 0) {
    const found = await windowsLookPath($, path, exts);
    if (found === undefined) {
      return { unavailable: `Streaming not started: could not find \`entire\` on PATH to check that the stream plugin's \`entire\` is ${bin}.` };
    }
    if (!found.checked) {
      return { unavailable: `Streaming not started: could not look at ${found.at} on PATH to find which \`entire\` runs. ${LOCAL_EXE}` };
    }
    return found.ext === ".exe" ? {} : windowsShadowed(bin, found.at);
  }
  // `C:` alone is the drive's working directory, not its root.
  const dir = /^[A-Za-z]:$/.test(bin.slice(0, cut)) ? bin.slice(0, cut + 1) : bin.slice(0, cut);
  // Only the extensions tried before .exe can shadow bin in its own directory.
  const before = await windowsFindIn($, dir, exts.slice(0, exts.indexOf(".exe")));
  if (before !== undefined) {
    return before.checked
      ? windowsShadowed(bin, before.at)
      : { unavailable: `Streaming not started: could not look at ${before.at} to find which \`entire\` runs. ${LOCAL_EXE}` };
  }
  // Windows names cannot hold `"`, so quoting is always possible.
  const entry = dir.includes(";") ? `"${dir}"` : dir;
  return { path: path ? `${entry};${path}` : entry };
}

/**
 * PATHEXT's extensions as exec.LookPath takes them: lowercased, each given a
 * leading dot, empty ones skipped; Go's own list when PATHEXT is unset or
 * empty. Undefined when it could not be read.
 */
async function pathExts($: EngineInterface): Promise<string[] | undefined> {
  let raw: string | undefined;
  try {
    raw = await $.env.get("PATHEXT");
  } catch {
    return undefined;
  }
  if (!raw) return [".com", ".exe", ".bat", ".cmd"];
  return raw
    .toLowerCase()
    .split(";")
    .filter((e) => e !== "")
    .map((e) => (e.startsWith(".") ? e : `.${e}`));
}

type WindowsHit = { at: string; ext: string; checked: boolean };

/**
 * Where exec.LookPath finds `entire` on a Windows PATH: the first absolute
 * entry, in filepath.SplitList's reading (split on `;` outside double
 * quotes, quotes dropped, empty entries skipped), holding `entire` with one
 * of exts, or the first that could not be looked at, where the search stops
 * as for firstOnPath. Relative entries are passed over (windowsChildPath).
 */
async function windowsLookPath($: EngineInterface, path: string, exts: string[]): Promise<WindowsHit | undefined> {
  for (const dir of splitWindowsPath(path)) {
    if (!isAbsoluteWindowsDir(dir)) continue;
    const hit = await windowsFindIn($, dir, exts);
    if (hit) return hit;
  }
  return undefined;
}

/** The first `entire<ext>` in dir that is not a directory, in exts' order, or the first that could not be looked at. */
async function windowsFindIn($: EngineInterface, dir: string, exts: string[]): Promise<WindowsHit | undefined> {
  const base = /[\\/]$/.test(dir) ? dir : `${dir}\\`;
  for (const ext of exts) {
    const at = `${base}entire${ext}`;
    try {
      if ((await $.fs.exists(at)) && (await $.fs.stat(at)).kind !== "dir") return { at, ext, checked: true };
    } catch {
      return { at, ext, checked: false };
    }
  }
  return undefined;
}

/** A Windows PATH's entries as Go's filepath.SplitList reads them, empty ones left out. */
function splitWindowsPath(path: string): string[] {
  const entries: string[] = [];
  let entry = "";
  let quoted = false;
  for (const c of path) {
    if (c === '"') quoted = !quoted;
    else if (c === ";" && !quoted) {
      entries.push(entry);
      entry = "";
    } else entry += c;
  }
  entries.push(entry);
  return entries.filter((e) => e !== "");
}

/** A drive-absolute (`C:\x`, `C:/x`) or network (`\\server\share`) directory. */
function isAbsoluteWindowsDir(dir: string): boolean {
  return /^[A-Za-z]:[\\/]/.test(dir) || /^[\\/]{2}[^\\/]/.test(dir);
}

/**
 * The way out when a place the lookup reaches cannot be looked at ($.fs
 * never touches a network location): a local binary's own directory goes
 * first on the child's PATH.
 */
const LOCAL_EXE = "Set the Entire binary option in /config to the full path of a local `entire.exe`.";

/** The stream plugin's lookup would run `runs` rather than bin. */
function windowsShadowed(bin: string, runs: string): StreamChildPath {
  return {
    unavailable:
      `Streaming not started: the Entire stream plugin runs \`entire\` from PATH, which would run ${runs}, not ${bin}, ` +
      `the binary whose redaction rules apply. Set the Entire binary option in /config to the full path of an \`entire.exe\` ` +
      `with no \`entire\` beside it under an extension PATHEXT tries before \`.exe\` (such as \`entire.com\`).`,
  };
}

function unreadablePath(bin: string): StreamChildPath {
  return { unavailable: `Streaming not started: could not read the session's PATH to check that the stream plugin's \`entire\` is ${bin}.` };
}

/** A binary the stream plugin's `entire` lookup would not run: `name` is what it would need to be called. */
function otherName(named: string, name: string): StreamChildPath {
  return {
    unavailable:
      `Streaming not started: the Entire stream plugin runs \`entire\` from PATH, which would not be ${named}, ` +
      `the binary whose redaction rules apply. Set the Entire binary option in /config to a binary named \`${name}\`, ` +
      `or put ${named} on PATH as \`${name}\`.`,
  };
}

/** A `;`-separated PATH or one with drive letters or backslashes: native Windows. */
function isWindowsPath(path: string): boolean {
  return /[;\\]|^[A-Za-z]:\//.test(path);
}

/**
 * The first `<dir>/<name>` on PATH that exists (checked), or the first that
 * could not be looked at (refused, or a network location): the shell's
 * lookup may run that one, so the search stops there. An empty entry is the
 * working directory, as for the shell.
 */
async function firstOnPath($: EngineInterface, path: string, name: string): Promise<{ at: string; checked: boolean } | undefined> {
  if (!path) return undefined;
  for (const dir of path.split(":")) {
    const at = `${dir || "."}/${name}`;
    try {
      if (await $.fs.exists(at)) return { at, checked: true };
    } catch {
      return { at, checked: false };
    }
  }
  return undefined;
}

/** Where a path lands, every link followed; undefined when it leads nowhere or cannot be looked at. */
async function realPathOf($: EngineInterface, path: string): Promise<string | undefined> {
  try {
    return (await $.fs.stat(path, { resolve: true })).realPath;
  } catch {
    return undefined;
  }
}

function prependDir(dir: string, path: string): string {
  return path ? `${dir}:${path}` : dir;
}
