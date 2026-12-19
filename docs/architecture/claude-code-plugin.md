# Claude Code plugin

The `entire` Claude Code plugin lives in [`plugins/claude-code/`](../../plugins/claude-code/README.md) and is published through the marketplace file `.claude-plugin/marketplace.json` at the repository root (marketplace `entire`, plugin `entire`). It makes the CLI usable from Claude Code, including Claude Code cloud (claude.ai/code), without taking over session capture.

It replaces the Claude module of entireio/entire-stream, which will be retired. Every other existing Entire Claude plugin is out of scope and unchanged by it.

## Components

| Component | Where | Role |
| --- | --- | --- |
| Classic `SessionStart` hook | `hooks/hooks.json` → `hooks`, running `scripts/session-start.sh` | In cloud sessions, installs `entire` and `git-remote-entire` and selects the file token store; exports environment through `CLAUDE_ENV_FILE`; returns `additionalContext` that points Claude at `entire agent-help` and Entire repository hosting |
| Hooks module | `hooks/hooks.json` → `modules: ["./register.ts"]` | Registers the bare `/entire` command (status, help, login, logout, stream, free-form requests) and the `stream` tool (`mcp__entire__stream`); absorbs entire-stream's module. At `session.start` it also puts `$CLAUDE_PLUGIN_DATA/bin` on `PATH` when the CLI was installed there, and sets `ENTIRE_TOKEN_STORE=file` in cloud (`CLAUDE_CODE_REMOTE=true`), both through `$.env.set` |
| Skill | `skills/using-entire/` (`entire:using-entire`) | Model-invoked guidance: agent-help first, audience labels, repository hosting, login |
| Fallback command | `commands/login.md` (`/entire:login`) | Device-code login driven by Claude, for organizations or clients where plugin modules are refused |
| `userConfig.entireBinary` | `.claude-plugin/plugin.json` | Path to `entire` when Claude Code's `PATH` lacks it (kept from entire-stream) |

`hooks.json` holds both the module list and classic hooks. The module list takes one path only; `register.ts` composes other files through static `import` (dynamic `import()` is refused).

The plugin has no top-level `bin/` directory: claude.ai does not install a plugin that has one.

## Why one classic hook is required

A module alone cannot do the session-start work:

- **Ordering.** Classic plugin `SessionStart` hooks run before the module's `session.start`. The install has to finish before anything, including the module, calls `entire`.
- **Team logins.** A classic `SessionStart` hook's `additionalContext` reaches Claude even on Team logins, where user-mod `prompt.context` and `prompt.compose` hooks are skipped. The agent-help and repo-hosting pointer goes through the classic hook for that reason.
- **`CLAUDE_ENV_FILE`.** It is set for plugin `SessionStart` hooks, and exports written there reach Bash tool commands. `CLAUDE_PLUGIN_ROOT`, `CLAUDE_PLUGIN_DATA` and `CLAUDE_PROJECT_DIR` are set as well. The module's `$.env.set` also reaches Bash, the module's own `process.run` and later classic hooks, but it runs after the classic hooks and its variable name must be a string literal.

## Why the plugin ships no capture hooks

Session capture stays with the hooks `entire enable` writes into `.claude/settings.json` (or the user-level settings for `entire enable --global`). A plugin copy would double-fire:

- Claude Code runs a handler defined in several settings files once, but keeps a plugin's copy of the same handler separate, and runs matching hooks in parallel.
- Entire has no TurnStart/TurnEnd dedupe for a second copy. The only step-aside logic is for `--scope=user*` hooks next to project hooks (`agent/claudecode` user-hook handling); a plugin hook would get none of it.
- `entire status`, `doctor` and `agent list` read only settings files, so a plugin-held capture hook would also be invisible to them and `entire enable` would add a second copy.

A future option is a plugin hook scope in the CLI that steps aside whenever project or user Entire hooks exist, plus status/doctor support for plugin-held hooks. Until then capture needs `entire enable`, which is the user's to run. Because `.claude/settings.json` is committed, an enabled repository carries its capture hooks into cloud sessions.

## Module behavior worth knowing

Verified on Claude Code 2.1.352:

- Module command names are bare (`/entire`); `skills/` and `commands/` entries are namespaced (`/entire:<name>`).
- `login` is a Claude Code built-in, so only `/entire login` works, not `/login`.
- `$.command.register` of a name another plugin holds throws, and the throw skips the rest of that `session.start` handler. The module registers commands last, inside `try`/`catch`. Uninstalling entire-stream is part of migration for this reason.
- `$.prompt.submit` inside `command.run` is refused. `$.clock.after(0, () => void $.prompt.submit({text}))` works interactively but fails under `-p` ("no session is bound"), so a command that hands a request to Claude does both: it submits the request as a prompt once the command has answered (that starts the turn in an interactive session) and returns the same text as `context` (which starts no turn interactively, but is what reaches Claude under `-p`).

## Cloud facts

Probed in a claude.ai/code session on 2026-12-18, default "Limited" network:

| Fact | Result |
| --- | --- |
| User and home | root, `HOME=/root` |
| OS | Ubuntu 24.04, x86_64 |
| `PATH` | `/usr/local/bin` is on it and writable; `sudo` works |
| Tools | `flock`, `sha256sum`, `curl`, `tar` present; Go 1.27.5 works through the module proxy |
| Entire hosts | Every `entire.com`, `install.entire.com` and `*.entire.io` host fails with `CONNECT tunnel failed, response 403` |
| GitHub releases | `github.com/entireio/cli` release downloads work (v0.14.1 archive and `checksums.txt` in about 2 s; checksum matched) |
| `api.github.com` | Reachable, but may return 403 for repositories not attached to the session; nothing depends on it |
| `origin` remote | Plain `https://github.com/<owner>/<repo>`, so repository auto-detection works |
| Keyring | None (no keyring or D-Bus) |
| `CLAUDE_CODE_REMOTE` | `true` |
| Plugins | Account-synced plugins load, modules included (`claude plugin list` showed `entire-stream@synced` loaded); a repository's `extraKnownMarketplaces` is not used |

Consequences:

- **Token store.** The CLI's token store defaults to the OS keyring with no automatic file fallback, and the failed keyring write happens after the user approves the device code, wasting the login. The file store must be selected before login: `{"token_store":"file"}` in `<configdir>/config.json`, or `ENTIRE_TOKEN_STORE=file`. `<configdir>` is `$ENTIRE_CONFIG_DIR` when set and absolute, otherwise `<home>/.config/entire`, where `<home>` for root comes from passwd, not `$HOME`.

## Where `/entire login` keeps the login

The plugin decides before it starts `entire login --device`, and asks rather than guesses when it cannot be sure:

| Situation | Signal | What happens |
| --- | --- | --- |
| Claude Code on the web | `CLAUDE_CODE_REMOTE=true` (verified in a cloud session) | File store, no question: the SessionStart script wrote `token_store` into `config.json`, and the module passes `ENTIRE_TOKEN_STORE=file` to every `entire` it starts |
| Linux or WSL with no D-Bus session (SSH boxes, containers) | `session.info().platform`, no `DBUS_SESSION_BUS_ADDRESS`, no `ENTIRE_TOKEN_STORE`, no `token_store` in `config.json` | `/entire login` asks once through `$.ui.ask` (the engine's AskUserQuestion dialog): "Store it in a file" saves `"token_store": "file"` into `config.json` (merged into an existing object and replaced through a temporary file and a rename; a linked file is left alone, and then the choice holds for this session only and the answer says so). An unparsable `config.json` gets no question, since the CLI refuses to start on it anyway; "Use the system keyring" starts the default login. A dismissed question, a free-text answer or `-p` (nothing to ask) starts no login, so no approval is wasted |
| Anywhere else, or a store already chosen | — | The CLI's default |

`$.session.info().isHosted` is deliberately not a signal: it means the engine runs on a hosted server away from the session's machine, not that the machine lacks a keyring. Asking from inside `command.run` was verified in an interactive session on Claude Code 2.1.352: the dialog shows, a pick returns its label, and Esc rejects.
- **Network.** Login and every API command need the user to allow `entire.io`, `entire.com` and their subdomains in the environment's network settings. The plugin says so rather than retrying.
- **Login.** Without a TTY, `entire login` uses the device flow on its own: stdout gets `Device code: <CODE>`, `Login URL:` with the URL on the next indented line, a blank line, then `Waiting for approval… ` without a newline; it polls for up to 15 minutes and exits 0 on success. There is no `--json`. `entire auth status --json` exits 0 with `"logged_in": false` when logged out, so callers test the field. `ENTIRE_TOKEN`, when set, overrides saved logins entirely.

## Install and version policy

The classic hook (`scripts/session-start.sh`) owns the install:

- It installs only in cloud sessions (`CLAUDE_CODE_REMOTE=true`), or anywhere with `ENTIRE_PLUGIN_AUTO_INSTALL=1`, and only when no `entire` is found: an `entire` already on `PATH` (a local install or an environment setup script) is used as is.
- It downloads `entire_<os>_<arch>.tar.gz` (`linux`/`darwin`, `amd64`/`arm64`) and `checksums.txt` from one origin, verifies SHA-256, and stops on a mismatch rather than trying another origin. Both `entire` and `git-remote-entire` come out of the archive, so `entire://` remotes work.
- Origins are tried in order: `https://install.entire.com`, then `https://github.com/entireio/cli/releases` (see [Release origins](release-origins.md)). In cloud only GitHub is reachable by default. The version is the latest stable release unless `ENTIRE_PLUGIN_CLI_VERSION` pins one: the script reads which `v<version>` an origin's `latest` redirect names and downloads both files from that version, so a release published between the two downloads cannot mismatch them. Nothing calls `api.github.com`.
- It installs into `/usr/local/bin` when that is writable, so later hooks, including an enabled repository's capture hooks, and git (for `git-remote-entire`) find the binaries; otherwise into `$CLAUDE_PLUGIN_DATA/bin`, exported onto `PATH` through `CLAUDE_ENV_FILE`. `ENTIRE_PLUGIN_INSTALL_DIR` overrides the directory. It exports `ENTIRE_NO_AUTO_UPDATE=1` for a copy it installed, since the plugin, not the CLI's updater, owns that copy.
- In cloud it selects the file token store: it writes `{"token_store":"file"}` to `<configdir>/config.json` when that file does not exist, and otherwise exports `ENTIRE_TOKEN_STORE=file` unless the file already sets a store.
- It never pipes `scripts/install.sh`, which exits 1 on `PATH` conflicts, prompts for shell completions, and installs only to `~/.local/bin`.
- It serializes concurrent installs with `flock`, always exits 0, and reports the outcome (installed, missing, install failed, checksum mismatch, Entire unreachable) in its `additionalContext`.

The script and its tests (`go test ./scripts -run ClaudePlugin`) are the authority for exact behavior; update this section when they change.

## Agent-help boundary

`agentHelpClassification` in `cmd/entire/cli/agent_help_cmd.go` decides which commands agents may run. `login`, `logout` and `auth` are user-owned ("the user's — suggest, don't run"). `repo` and `project` are classified per subcommand so an agent asked to create, publish or clone a repository finds the commands for it: listing and viewing are read-only; `repo create`, `repo clone`, `repo remote add` and `project create` are task-driven; anything that changes who can reach a repository or project, how it is protected or where it is mirrored, and any deletion, stays user-owned. `TestAgentHelpClassification_RepoHostingSubtreeClassified` fails on a new unclassified descendant.

The skill defers to those labels and allows one exception: an action the user explicitly asked for in the conversation.

## Open questions

- **Does a synced plugin's classic hook run in claude.ai/code?** Modules do: on 2026-12-18 a cloud session listed `entire-stream@synced` as loaded and offered its module-registered `mcp__entire-stream__stream` tool. entire-stream has no classic hook, so whether a synced plugin's `SessionStart` command hook runs there is still unverified; check it once this plugin is synced to an account.
- **Install race with settings hooks.** Plugin `SessionStart` hooks and an enabled repository's settings `SessionStart` hook run in parallel, so Entire's own session-start hook can start before the install finishes on a fresh VM. Unmeasured.
- **Checkpoint pushes through the GitHub proxy.** The cloud GitHub proxy is documented to reject pushes of anything other than a branch. The refs checkpoint backend pushes `refs/entire/checkpoints/*`, which would likely be rejected; the branch backend pushes a branch. Unverified.
- **Service-account auth for cloud.** A personal token in `ENTIRE_TOKEN` is not refreshed and expires; a project service-account secret lasts but acts as the service account, so checkpoints and trails carry its identity. Whether a service account can run `repo create` or `project create` is unverified.
- **Managed-hooks-only organizations.** With `allowManagedHooksOnly`, plugin hooks and modules are off unless the plugin is force-enabled through managed settings; the skill and `/entire:login` still load. Untested.
