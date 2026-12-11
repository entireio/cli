# ZCode (`zcode`) — Integration One-Pager

## Verdict: COMPATIBLE

ZCode (`zai-org/ZCode`) provides lifecycle and tool hooks via `.zcode/config.json`
(and `~/.zcode/cli/config.json`) and persists full session transcripts (`session`,
`message`, and `part` tables) in a local SQLite database (`~/.zcode/cli/db/db.sqlite`).
Wire format and SQLite schema were verified empirically against `zcode 0.17.1`.

## Binary & Environment

- Binary: `zcode`
- Headless prompt: `zcode -p "<prompt>" --cwd <dir> [--mode yolo]`
- Resume: `zcode --resume <sessionID>` (or `zcode --continue` when no ID is given)
- Caller session env var: `ZCODE_SESSION_ID` (exported by ZCode to both `Bash` tool
  subprocesses and hook subprocesses; ZCode also exports compatibility aliases
  `CLAUDE_CODE_SESSION_ID` and `CLAUDE_SESSION_ID`).
- Session SQLite path precedence:
  1. `ZCODE_SESSION_DB_PATH` (leading `~/` expanded, relative paths rejected by Entire)
  2. `ZCODE_SESSION_DB` (legacy synonym)
  3. `~/.zcode/cli/db/db.sqlite` (default)

## Hook Mechanism & Workspace Trust

Entire installs project hooks into `.zcode/config.json` (opened strictly through
`agent.OpenHookConfig` so symlinked `.zcode` or `config.json` entries are refused)
under `"hooks": {"enabled": true, "events": {...}}`, preserving all foreign settings
and user hooks. Empty matcher arrays are pruned on uninstall to satisfy ZCode's
`HookMatcherConfigSchema` (`hooks` min length 1).

| ZCode Event | Matcher | Entire CLI Verb | Normalized Event |
|---|---|---|---|
| `SessionStart` | *(all)* | `session-start` | `SessionStart` (`Compaction` when `source == "compact"`) |
| `UserPromptSubmit` | *(all)* | `user-prompt-submit` | `TurnStart` (with `Prompt`) |
| `PreToolUse` | `Agent\|Task` | `pre-tool-use` | `SubagentStart` |
| `PostToolUse` | `Write\|Edit\|ApplyPatch\|Agent\|Task` | `post-tool-use` | `ToolUse` for mutating file tools; `SubagentEnd` for completed foreground `Agent`/`Task` |
| `Stop` | *(all)* | `stop` | `TurnEnd` |

### Windows vs POSIX Hook Wrapper

ZCode executes `type: "command"` hooks via Node's `child_process.spawn` with
`shell: ComSpec ?? "cmd.exe"` on Windows and `shell: true` (`sh`) on POSIX,
regardless of whether Git Bash is on `PATH`. `InstallHooks` therefore selects
`agent.HookHostIsWindows()` with `WrapWindowsProductionSilentHookCommandDirect`
on Windows and `WrapProductionSilentHookCommand` on POSIX, and `CheckHookConfig`
flags cross-OS drift (`HooksForOtherHost`).

### Workspace Hook Trust (`zcode hooks trust`)

ZCode does **not** execute project hooks from `.zcode/config.json` until the user
reviews and grants trust for the exact workspace + hook bundle digest:

```sh
zcode hooks trust review --workspace /absolute/path/to/repo
zcode hooks trust grant --workspace /absolute/path/to/repo --all-current --bundle-digest <SHA256>
zcode hooks trust status --workspace /absolute/path/to/repo --json
```

- `entire enable --agent zcode` prints a reminder pointing at `zcode hooks trust review`.
- `entire doctor` inspects `zcode hooks trust status --workspace <repo> --json`
  read-only when `zcode` is on `PATH` and prints the exact `--bundle-digest`
  grant command whenever trust is pending or outdated.
- **ZCode 0.17.1 surface note**: In `zcode 0.17.1`, `workspaceHookTrustEnabled: true`
  is wired in `zcode app-server` (ZCode Desktop / IDE protocol), whereas standalone
  `zcode -p` and `zcode tui` still gate workspace project hooks behind the CLI
  rollout flag (`workspace_hooks_feature_disabled`) and only run user-scope hooks
  from `~/.zcode/cli/config.json` until CLI rollout flips `workspaceHookTrustEnabled`.

## SQLite Transcript Storage & Native Restoration

- **Why hook `transcriptPath` is ignored**: ZCode's `createCompatibleHookStdin`
  writes only a 1-line stub to `/tmp/zcode-hook-*/transcript.jsonl` and deletes
  the directory in `finally` as soon as the hook exits.
- **SQLite export**: `PrepareTranscript` and `FetchTranscript` query `session`,
  `message`, and `part` rows from ZCode's SQLite store using `sqlite3 -readonly`
  (WAL-safe, without copying large multi-project databases) and atomically stage
  a lossless JSONL snapshot at `.entire/tmp/zcode/<sessionID>.jsonl` (`type: "session"`
  header line followed by ordered `type: "message"` lines embedding raw `data` and
  ordered `parts`).
- **Synthetic message filtering**: ZCode persists model-only runtime reminders
  (`environment`, `model`, `session_context`, `context_prefix`, `date`,
  `total_tokens_reminder`, `skills_listing`, `agent_listing_delta`) as `role: "user"`
  rows marked with `synthetic: true` / `visibility: "model-only"` /
  `semantics.transcriptVisibility: "hidden"`. `ExtractPrompts` and
  `CondenseTranscript` filter those out while keeping the full native rows in
  checkpoint storage so `WriteSession` can restore the session cleanly into SQLite.
- **Rewind awareness**: When `session.revert` names a `messageID`, messages at
  and after that boundary are excluded from prompt, file, model, and token
  extraction, matching ZCode's active history view.
