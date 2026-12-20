// Which `entire` the module runs, found in the order session-start.sh uses
// (the script also looks in its install directory before the plugin's copy):
//   1. the entireBinary option: an absolute path, or a command name looked up
//      on PATH; a relative path is ignored, since it would depend on the
//      session's directory;
//   2. the binary `entire enable --global` pinned for its user-level hooks
//      (user-hooks-binary.json in Entire's config directory, the record the
//      CLI itself reads), when it is there: the desktop app often has no
//      `entire` on PATH;
//   3. `entire` on PATH;
//   4. the copy the SessionStart script installed in the plugin's data folder.
// The module only looks for files; it never runs a candidate to check it.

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
  const dir = dataDir ? `${dataDir}/bin` : "";
  if (dir && (await $.fs.exists(`${dir}/entire`))) return { bin: `${dir}/entire`, pathDir: dir };
  return { bin: "entire" };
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

/**
 * The PATH for the `entire stream attach` child when bin is an absolute path
 * whose directory PATH lacks: that directory first. The stream plugin runs
 * `entire` from PATH for its token and redaction rules, which must be bin's,
 * the binary the consent text described. Only that child gets it, so Claude's
 * own shell commands are not handed a whole shared bin directory.
 */
export function streamChildPath(bin: string, path: string): string | undefined {
  if (!bin.startsWith("/")) return undefined;
  const dir = bin.slice(0, bin.lastIndexOf("/")) || "/";
  if (path.split(":").includes(dir)) return undefined;
  return path ? `${dir}:${path}` : dir;
}
