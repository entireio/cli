# Grok Build

xAI's terminal coding agent (`grok`). Not `superagent-ai/grok-cli`, an
unaffiliated project. Facts below were observed on Grok 1.0.60 unless they cite
its bundled guide (`~/.grok/docs/user-guide/`).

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
`doctor` say when the hooks will be skipped. Hooks in `$GROK_HOME/hooks` are
always trusted; while a folder is untrusted, those record it if global enable is
on.

### Other agents' hooks

Grok also runs hooks it finds in Claude Code's and Cursor's settings
(`[compat.claude]` and `[compat.cursor]` in `config.toml` turn that off). A
Grok payload always has a top-level `hookEventName`.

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

**Tokens.** `turn_completed.usage` is per turn. `inputTokens` includes
`cachedReadTokens`, so fresh input is the difference.

**Subagents.** A subagent is a session of its own (`session_kind: "subagent"`),
recorded as a task on its parent. The parent's usage already includes one
the turn waited for.

## Not done

- Tokens of a background subagent that finishes after its parent's turn. The
  parent's usage leaves them out, and Grok writes the child's own
  `turn_completed` only after the child's last hook, so nothing counts them.
- Injecting context, since Grok has no hook output for it.
- Identifying the calling session from `GROK_SESSION_ID`; the guide documents it
  for hooks only.

## E2E

`mise run test:e2e --agent grok` makes paid calls. It needs `XAI_API_KEY` or a
Grok login, and gives each run its own `GROK_HOME` with the folder trusted and
the Claude Code and Cursor hooks off. It is not in CI, which has no key.

Grok's installer also links a binary named `agent`, Cursor CLI's name. With both
installed, check which one `agent --version` reports before running the
`cursor-cli` tests.
