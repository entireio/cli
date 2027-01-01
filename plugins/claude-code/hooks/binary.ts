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
import { configDir, isAbsolutePath } from "./shared.ts";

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
 * PATH, follows windowsChildPath's rules instead.
 */
export async function streamChildPath(
  $: EngineInterface,
  bin: string,
  path: string | undefined,
  dataDir: string | undefined,
): Promise<StreamChildPath> {
  if (bin === "entire") return {};
  if (isAbsolutePath(bin) ? !bin.startsWith("/") : path !== undefined && isWindowsPath(path)) return windowsChildPath(bin, path);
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
 * Go's exec.LookPath, which tries the PATHEXT extensions in each
 * `;`-separated entry, so:
 *   - a binary named `entire.exe` (any case) puts its own directory first,
 *     where that lookup finds it; when it is the PATH's first `entire`
 *     already, that changes nothing it runs. A directory with a `;` in its
 *     name goes in double quotes, which that lookup strips;
 *   - the command name `entire.exe` keeps the session's PATH, as `entire`
 *     does: the PATH is not searched, so an `entire.cmd` or `entire.bat` in
 *     an earlier entry would win that lookup for either;
 *   - any other name, or a PATH that could not be read, starts nothing.
 * A renamed binary has no pinned-bin route here: that link is named `entire`,
 * without the `.exe` the lookup needs, and is made only where real symbolic
 * links work.
 */
function windowsChildPath(bin: string, path: string | undefined): StreamChildPath {
  const cut = Math.max(bin.lastIndexOf("\\"), bin.lastIndexOf("/"));
  if (bin.slice(cut + 1).toLowerCase() !== "entire.exe") return otherName(bin, "entire.exe");
  if (cut < 0) return {};
  if (path === undefined) return unreadablePath(bin);
  // `C:` alone is the drive's working directory, not its root.
  const dir = /^[A-Za-z]:$/.test(bin.slice(0, cut)) ? bin.slice(0, cut + 1) : bin.slice(0, cut);
  // Windows names cannot hold `"`, so quoting is always possible.
  const entry = dir.includes(";") ? `"${dir}"` : dir;
  return { path: path ? `${entry};${path}` : entry };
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
