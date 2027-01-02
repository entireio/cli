# Grok Build

xAI's terminal coding agent (`grok`). Not `superagent-ai/grok-cli`, an
unaffiliated project. Facts below were observed on Grok 1.0.60 unless they name
Grok 2 or cite the bundled guide (`~/.grok/docs/user-guide/`).

Grok 2 (observed on 2.0.31) is built on Cursor's agent host. Its hooks are the
same, but it stores sessions differently (see Grok 2 below). Updating Cursor CLI
can install it and point Cursor's `agent` and `cursor-agent` commands at it.

## Hooks

`entire enable --agent grok` writes `.grok/hooks/entire.json`; global enable
writes `$GROK_HOME/hooks/entire.json` (else `~/.grok/hooks/`). Installing also
replaces the entries of the older external `entire-agent-grok` plugin and keeps
anyone else's.

| Grok event | Entire event | Notes |
| --- | --- | --- |
| `SessionStart` | `SessionStart` | No transcript path. Does not fire for a subagent's session. |
| `UserPromptSubmit` | `TurnStart` | No transcript path, so it is resolved from the session ID. Grok discards `additionalContext`, so nothing can be injected. |
| `PostToolUse` | `ToolUse` | Only writes report a file; reading a file does not. |
| `Stop` | `TurnEnd` | Runs **before** Grok appends the turn's `turn_completed`, so that turn's tokens are picked up at the next event or the commit, and added to the checkpoint the turn committed, if any. |
| `StopCancelled`, `StopFailure` | `TurnEnd` | Fire instead of `Stop`. |
| teardown `Stop` | none | `reason` is `shutdown` or `channel_closed` and there is no `promptId`. |
| `SubagentStop` | the child's `TurnEnd` | Fires inside the child session, which gets no `Stop`. |
| `SubagentStart` | none | Has no tool-use ID to record against. |
| `PreCompact` | `Compaction` | |
| `SessionEnd` | `SessionEnd` | Has little time to run, so nothing depends on it. |

Payloads carry each field in camelCase and snake_case, and a failing hook never
blocks Grok.

### Folder trust

Grok silently skips a project's hooks until the folder is trusted, with
`/hooks-trust` or `grok --trust` (stored in `$GROK_HOME/trusted_folders.toml`).
Trust is per checkout, so each worktree needs it. `entire enable`, `status` and
`doctor` say when the hooks will be skipped. Grok 1 always trusts hooks in
`$GROK_HOME/hooks`; while a folder is untrusted, those record it if global enable
is on. Grok 2 holds those back too in an interactive session, but not with `-p`.

### Other agents' hooks

Grok also runs hooks it finds in Claude Code's and Cursor's settings
(`[compat.claude]` and `[compat.cursor]` in `config.toml` turn that off). A
Grok payload always has a top-level `hookEventName`. Grok 2 skips Cursor's hooks
unless `GROK_CURSOR_HOOK_ENTRIES=1` or `[features] cursor_hook_entries` is set.

### Cursor CLI switched to Grok

Cursor records the switch in `grok-switch.json` in its config directory. When its
`state` is `active` and a repository has Entire's Cursor hooks but no Grok hooks,
`entire enable`, `status` and `doctor` say that Cursor's command is no longer
recorded and point at `entire enable --agent grok`.

## Transcript

A session is a directory:
`$GROK_HOME/sessions/<percent-encoded launch directory>/<session ID>/`. An
encoded name over 255 bytes becomes a slug and hash, with the path in `.cwd`.

| File | Use |
| --- | --- |
| `updates.jsonl` | The transcript Entire stores. Append-only, with timestamps, diffs and per-turn usage. Grok can resume from it and `summary.json` alone. |
| `chat_history.jsonl` | What the external plugin stored, so old checkpoints hold it. Recognized by content; restoring one writes it back under this name. |
| `summary.json` | Model, working directory, `session_kind`. Written on restore only if missing. |
| `subagents/<child ID>/meta.json` | Links a child session to its parent. |

A session the external plugin was recording moves to `updates.jsonl` at its next
turn, and its offsets restart there because they count lines of the other file.

### Grok 2

Everything is under `$GROK_HOME/agent-host/`, and hooks run with
`GROK_AGENT_HOST_BACKEND=1`.

| File | Use |
| --- | --- |
| `projects/<project>/agent-transcripts/<ID>/<ID>.jsonl` | The transcript, in Cursor's format. `<project>` is the launch directory with every run of other characters replaced by `-`. |
| `projects/<project>/agent-transcripts/<ID>/subagents/<child>/<child>.jsonl` | A subagent's transcript. Only this path links it to its parent. |
| `sessions/<ID>/usage.json` | The session's total tokens and those of each turn. The total includes subagents, whose turns are named `usage:<child>:...`. Written before `Stop`. |
| `sessions/<ID>/grok-session-model` | The model. |

The path in the first hooks is a guess, since they carry none; a later hook
corrects it. A Grok 2 session can be resumed only on the machine that ran it,
because it is resumed from a database Entire does not store.

### Usage and subagents

**Tokens.** `turn_completed.usage` is per turn. `inputTokens` includes
`cachedReadTokens`, so fresh input is the difference.

**Late writes.** Grok 1 writes a turn's final answer and `turn_completed` after
its Stop hooks. The checkpoints of commits it made in that turn get both at the
session's next hook.

**Subagents.** A subagent is a session of its own (`session_kind: "subagent"`),
recorded as a task on its parent. The parent's usage already includes one
the turn waited for.

## Not done

- Tokens of a background subagent that finishes after its parent's turn. The
  parent's usage leaves them out, and Grok writes the child's own
  `turn_completed` only after the child's last hook, so nothing counts them.
  Grok 2 adds them to the parent's `usage.json`.
- Reading a Grok 2 transcript with the streaming `GrokAdapter`.
- Injecting context, since Grok has no hook output for it.
- Identifying the calling session from `GROK_SESSION_ID`; the guide documents it
  for hooks only.

## E2E

`mise run test:e2e --agent grok` makes paid calls. It needs `CURSOR_API_KEY`
(Grok 2), `XAI_API_KEY` or a Grok login, and gives each run its own `GROK_HOME`
with the folder trusted and the Claude Code and Cursor hooks off. The `grok` leg
of `e2e.yml` runs the latest Grok 2 with the `cursor-cli` leg's key. Nothing in
CI runs Grok 1.

Grok's installer also links a binary named `agent`, Cursor CLI's name. With both
installed, check which one `agent --version` reports before running the
`cursor-cli` tests.
