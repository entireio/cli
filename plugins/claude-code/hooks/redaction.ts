// What a stream of this session would redact, for the consent prompt and the
// answer: `entire stream` resolves its rules with `entire redaction-config
// --json` and fails closed without them, so the module reads the same
// command (cmd/entire/cli/redaction_config.go) rather than promising a fixed
// set. Its JSON: `scanners`, `pii` (`custom_patterns` from the repository,
// `user_patterns` from the person's user_redaction), `inline` and `packs`
// (the repository's), `user_rules`, `user_rules_checked` (false when the
// user settings were ignored, for example a symlinked file), and `warnings`.
//
// An entire CLI without redaction-config stops the stream, unless
// ENTIRE_STREAM_ALLOW_BUILTIN_REDACTION=1 lets it stream with the built-in
// rules alone; then that is what the prompt says.

import type { EngineInterface } from "claude-code";
import type { Ctx } from "./shared.ts";
import { couldNotRun, lastLines, outputOf, runEntire, stripAnsi } from "./shared.ts";

/**
 * `ok`: the stream would start, `text` saying what it redacts; else `text`
 * says why it would not. `policy` is the resolved rules themselves, as
 * canonical JSON, so a consent given for one text is never taken for rules
 * that changed under the same labels. `degraded`: the person's user_redaction
 * rules are not applied, or only the built-in rules are.
 */
export type RedactionScope = { ok: true; text: string; policy: string; degraded: boolean } | { ok: false; text: string };

/** The most warnings, and of each, the prompt carries. */
const MAX_WARNINGS = 3;
const MAX_WARNING_CHARS = 300;

export const TOO_OLD =
  "Your Entire CLI is too old for repository/user redaction rules: upgrade `entire` to v0.14.1 or later " +
  "(or set ENTIRE_STREAM_ALLOW_BUILTIN_REDACTION=1 to stream with built-in rules only).";

export async function redactionScope($: EngineInterface, ctx: Ctx, cloud: boolean): Promise<RedactionScope> {
  const ran = await runEntire($, ctx, ["redaction-config", "--json"], cloud);
  if (ran.error !== undefined) return { ok: false, text: couldNotRun(ctx.bin, ran.error) };
  const out = outputOf(ran);
  if (ran.exitCode !== 0) {
    if (out.includes('unknown command "redaction-config"')) return olderCLIScope($);
    const detail = lastLines(out, 5) || `exited with code ${ran.exitCode}`;
    return { ok: false, text: `Streaming would not start: the redaction rules could not be resolved (\`entire redaction-config\`):\n${detail}` };
  }
  // The rules are read whole: every pack rule's regex and every pattern can
  // take far more than the output cap the module shows.
  if (ran.stdoutTruncated) {
    return { ok: false, text: "Streaming would not start: the redaction rules are too large to read (`entire redaction-config --json` printed more than the plugin can take)." };
  }
  let parsed: unknown;
  try {
    parsed = JSON.parse(ran.fullStdout ?? ran.stdout);
  } catch {
    parsed = undefined;
  }
  if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) {
    return { ok: false, text: "Streaming would not start: unexpected output from `entire redaction-config --json`." };
  }
  const cfg = parsed as Record<string, unknown>;
  return { ok: true, text: describeScope(cfg), policy: canonicalJSON(cfg), degraded: cfg.user_rules_checked !== true };
}

/** JSON with every object's keys sorted, so equal rules give equal text. */
function canonicalJSON(value: unknown): string {
  const sort = (v: unknown): unknown => {
    if (Array.isArray(v)) return v.map(sort);
    if (typeof v !== "object" || v === null) return v;
    const obj = v as Record<string, unknown>;
    return Object.fromEntries(Object.keys(obj).sort().map((k) => [k, sort(obj[k])]));
  };
  return JSON.stringify(sort(value));
}

async function olderCLIScope($: EngineInterface): Promise<RedactionScope> {
  let allowed: string | undefined;
  try {
    allowed = await $.env.get("ENTIRE_STREAM_ALLOW_BUILTIN_REDACTION");
  } catch {
    allowed = undefined;
  }
  if (allowed !== "1") return { ok: false, text: TOO_OLD };
  return {
    ok: true,
    policy: "builtin-only",
    degraded: true,
    text:
      "with built-in redaction rules only: this entire CLI is too old for repository and user rules, " +
      "and ENTIRE_STREAM_ALLOW_BUILTIN_REDACTION=1 lets it stream without them",
  };
}

function nonEmpty(v: unknown): boolean {
  if (Array.isArray(v)) return v.length > 0;
  return typeof v === "object" && v !== null && Object.keys(v).length > 0;
}

/** "with built-in, repository, and your user redaction rules applied", less what does not apply, and why. */
function describeScope(cfg: Record<string, unknown>): string {
  const pii = (typeof cfg.pii === "object" && cfg.pii !== null ? cfg.pii : {}) as Record<string, unknown>;
  const userChecked = cfg.user_rules_checked === true;
  const repo = nonEmpty(cfg.inline) || nonEmpty(cfg.packs) || nonEmpty(pii.custom_patterns);
  const user = userChecked && (nonEmpty(cfg.user_rules) || nonEmpty(pii.user_patterns));
  const kinds = ["built-in", ...(repo ? ["repository"] : []), ...(user ? ["your user"] : [])];
  const list =
    kinds.length < 3 ? kinds.join(" and ") : `${kinds.slice(0, -1).join(", ")}, and ${kinds[kinds.length - 1]}`;
  let text = `with ${list} redaction rules applied`;
  if (!userChecked) text += "; your user_redaction rules are NOT applied";
  const warnings = Array.isArray(cfg.warnings)
    ? cfg.warnings.filter((w): w is string => typeof w === "string" && w.trim() !== "")
    : [];
  if (warnings.length > 0) {
    const shown = warnings.slice(0, MAX_WARNINGS).map((w) => {
      const one = stripAnsi(w).replace(/[\s\u0000-\u001f\u007f]+/g, " ").trim();
      return one.length > MAX_WARNING_CHARS ? `${one.slice(0, MAX_WARNING_CHARS)}…` : one;
    });
    const more = warnings.length > MAX_WARNINGS ? `; and ${warnings.length - MAX_WARNINGS} more` : "";
    text += `; warning: ${shown.join("; ")}${more}`;
  }
  return text;
}
