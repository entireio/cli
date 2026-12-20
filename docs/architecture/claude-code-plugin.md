# Claude Code plugin

The `entire` Claude Code plugin lives in [`plugins/claude-code/`](../../plugins/claude-code/README.md) and is published through the marketplace file `.claude-plugin/marketplace.json` at the repository root (marketplace `entire`, plugin `entire`). It makes the CLI usable from Claude Code, including Claude Code cloud (claude.ai/code), without taking over session capture.

It replaces the Claude module of entireio/entire-stream, which will be retired. Every other existing Entire Claude plugin is out of scope and unchanged by it.

## Components

| Component | Where | Role |
| --- | --- | --- |
| Classic `SessionStart` hook | `hooks/hooks.json` → `hooks`, running `scripts/session-start.sh` | In cloud sessions, installs `entire` and `git-remote-entire`, keeps a copy it installed current, and selects the file token store; exports environment through `CLAUDE_ENV_FILE`; returns `additionalContext` that points Claude at `entire agent-help` and Entire repository hosting |
| Hooks module | `hooks/hooks.json` → `modules: ["./register.ts"]` | Registers the bare `/entire` command (status, help, login, logout, stream, free-form requests) and the `stream` tool (`mcp__entire__stream`); absorbs entire-stream's module. At `session.start` it also puts `$CLAUDE_PLUGIN_DATA/bin` on `PATH` when the CLI was installed there, and sets `ENTIRE_TOKEN_STORE=file` in cloud (`CLAUDE_CODE_REMOTE=true`), both through `$.env.set`. It finds `entire` with `hooks/binary.ts`, in `session-start.sh`'s order (see [Binary resolution](#binary-resolution)) |
| Skill | `skills/entire-cli/` (`entire:entire-cli`) | Model-invoked guidance: agent-help first, audience labels, repository hosting, login |
| Fallback command | `commands/login.md` (`/entire:login`) | Device-code login driven by Claude, for organizations or clients where plugin modules are refused |
| `userConfig.entireBinary` | `.claude-plugin/plugin.json` | Path to `entire` (absolute, or a command name looked up on `PATH`; a relative path is ignored) when Claude Code's `PATH` lacks it or another binary should run (kept from entire-stream). It comes before the pinned binary and `PATH`. Hooks read it as `CLAUDE_PLUGIN_OPTION_ENTIREBINARY` |

`hooks.json` holds both the module list and classic hooks. The module list takes one path only; `register.ts` composes other files through static `import` (dynamic `import()` is refused).

The plugin has no top-level `bin/` directory: claude.ai does not install a plugin that has one.

The classic hook sets `"shell": "bash"`: Claude Code runs it with Git Bash on Windows and `/bin/sh` elsewhere (from the 2.1.353 hook schema; not run on Windows). On Windows without Git Bash the hook fails to spawn rather than fall back to PowerShell, so the plugin installs and notes nothing there. `.gitattributes` keeps `*.sh` and every file under `plugins/claude-code/` LF on checkout, since a CRLF shebang line stops a script from starting.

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

## Binary resolution

`session-start.sh` and the module (`hooks/binary.ts`) look for the binary in the same order:

1. The `entireBinary` option: an absolute path, or a command name looked up on `PATH`. A relative path containing `/` (or `\` in the module) is ignored, since it would depend on the session's directory; the module logs that.
2. The binary `entire enable --global` pinned for its user-level hooks, from `user-hooks-binary.json` in Entire's config directory (`$ENTIRE_CONFIG_DIR`, else `~/.config/entire`), the compact `{"path":"<absolute path>"}` record the CLI itself reads. A record file that is a symlink is ignored, and the script accepts only a POSIX absolute path there. The pin comes before `PATH` so the plugin runs the binary global enable chose rather than whatever `entire` a session's `PATH` puts first, and so the desktop app, whose `PATH` often lacks `entire`, still finds one.
3. `entire` on `PATH`.
4. In the script, `entire` in the directory `session-start.sh` installs into when that is not the plugin data folder (`$ENTIRE_PLUGIN_INSTALL_DIR`, else `/usr/local/bin`). A hook's `PATH` often lacks it (the desktop app's has no `/usr/local/bin`), and a copy there must still be found and kept current.
5. `$CLAUDE_PLUGIN_DATA/bin/entire`.

The script takes the first usable candidate (a regular, executable file); the module skips a pin whose binary is missing. Neither runs a candidate to check it.

`session-start.sh` takes the pin reader and the rules it rests on (`pinned_entire`, `entire_config_dir`, `user_home`, `posix_path`, `usable_file`) from `scripts/lib.sh`, POSIX `sh` that defines functions only, sourced from the script's own directory (taken from `$0`, never the session's directory). When it is missing or fails to load, the script prints its fallback result. The module's TypeScript (`hooks/shared.ts`, `hooks/binary.ts`) cannot source shell and keeps its own copy of these rules, so a change to one needs the same change in the other.

**`PATH` for Bash tool commands.** When the binary `session-start.sh` found is not a managed copy (the `entireBinary` option, the pinned binary, an `entire` in the install directory the plugin did not install) and `entire` on `PATH` is not already that file (compared with `-ef`, so a link to it counts), the script writes a marker into `$CLAUDE_PLUGIN_DATA/pinned-bin` (`.entire-plugin-pinned-bin`, one line: `entire-claude-plugin-pinned-bin v1`), symlinks the binary there as `entire` (with the `git-remote-entire` beside it, or removing a helper linked for an earlier binary when there is none), and prepends that directory, which holds nothing else, through `CLAUDE_ENV_FILE`. Prepending the binary's own directory (often `/opt/homebrew/bin` or `~/.local/bin`, or wherever the option points) would put every other tool there ahead of the user's version managers. The links are renewed every session, so an upgrade of the binary reaches them; a link that already resolves to the binary is left alone, so a pin recorded through the link itself is never linked to itself. `selectHookBinary` passes over this link when `entire enable --global` runs from a Bash tool command, which finds it first on `PATH`, and pins what it links to. It recognizes the link by the marker, not by the directory's name alone: only in a `pinned-bin` holding the marker as a regular file (never followed through a symlink) with exactly that token, so a `pinned-bin` of the user's own is an ordinary `PATH` entry. The script applies the same rule before trusting a marker it finds (the token line and nothing after it) and otherwise replaces it, so it never links beside a marker the CLI would refuse. The marker is written first, and when it cannot be written (a directory at its name, which the script leaves alone rather than moving the new marker into it) the script makes no link, since global enable would pin an unmarked link. A `pinned-bin` from a plugin build before the marker (none was released) has no marker, so its link counts as an ordinary `PATH` entry and can be pinned. That pin still runs the right binary while the plugin is installed, and the plugin's next session adds the marker and leaves a link that already resolves to the pin alone, so a later `entire enable --global` run through it pins what it links to again. Only a symlink is made, never a copy, which would go stale and which global enable would pin; `ln -s` producing anything else (MSYS copies by default) counts as failure. Whenever the binary cannot be linked (no plugin data folder or `CLAUDE_ENV_FILE`, a relative path, an unwritable marker, no symlinks), nothing goes on `PATH` and the session note names the binary's absolute path for Claude to run instead of `entire`, and, when a `git-remote-entire` sits beside it, that directory for Claude to put on `PATH` for the commands that use `entire://` remotes. The module does not put the pin on the session's `PATH`; only its `entire stream attach` child gets the binary's directory first on its `PATH`, because the stream plugin runs `entire` from `PATH` for its token and redaction rules, which must be those of the binary the consent prompt described. A managed copy (see [Install and version policy](#install-and-version-policy)) has its directory exported onto `PATH`, with `ENTIRE_NO_AUTO_UPDATE=1`: first when the directory holds nothing but Entire's binaries, last otherwise (a shared `ENTIRE_PLUGIN_INSTALL_DIR` or `/usr/local/bin`), so none of a shared directory's other tools moves ahead of the user's own.

## Module behavior worth knowing

Verified on Claude Code 2.1.352:

- Module command names are bare (`/entire`); `skills/` and `commands/` entries are namespaced (`/entire:<name>`).
- `login` is a Claude Code built-in, so only `/entire login` works, not `/login`.
- `$.command.register` of a name another plugin holds throws, and the throw skips the rest of that `session.start` handler. The module registers commands last, inside `try`/`catch`. Uninstalling entire-stream is part of migration for this reason.
- `$.prompt.submit` inside `command.run` is refused. `$.clock.after(0, () => void $.prompt.submit({text}))` works interactively but fails under `-p` ("no session is bound"), so a command that hands a request to Claude does both: it submits the request as a prompt once the command has answered (that starts the turn in an interactive session) and returns the same text as `context` (which starts no turn interactively, but is what reaches Claude under `-p`).

## Streaming and login in the module

- **Redaction disclosure.** Before a stream starts, from `/entire stream` or the `stream` tool, the module runs `entire redaction-config --json` and builds the consent and success text from it: built-in rules always, repository rules only when `inline`, `packs` or `pii.custom_patterns` are set, the user's rules only when `user_rules_checked` is true (otherwise it says they are not applied), and up to three sanitized warnings. If the command fails or its output does not parse, the tool check denies and `/entire stream` starts nothing. A CLI without `redaction-config` is refused as too old unless `ENTIRE_STREAM_ALLOW_BUILTIN_REDACTION=1`, which streams with built-in rules only and says so.
- **Consent covers the rules that run.** The tool check keeps the resolved policy it described (the `redaction-config` JSON with its keys sorted, not only the labels shown), keyed by `tool_use_id`, and the run of that call compares it with the policy it resolves itself: if they differ it spawns nothing and tells the model to call `start` again, which asks the person again with the current rules. `/entire stream` has no permission prompt, so when the user rules are not applied (`user_rules_checked` false) or only the built-in rules are, it asks with `$.ui.ask` before it spawns, and starts nothing when the person declines, dismisses the question, or nobody can answer it (`-p`). A tool run with no kept policy (the check hook failed and the generic prompt, which names no rules, was shown) asks the same question, and its refusal is an error for the model.
- **A session that ends during a start.** `session.end` records which session ended before anything awaits. A start that saw any session end while it looked up the session id, or whose own session ended during its other awaits, spawns nothing and says so. A session that ended and was resumed can stream again.
- **A stop during a start.** A start registers itself as pending for its session before its first await (the environment, `redaction-config`, the `/entire stream` question). While it is pending, status says starting, and another start spawns nothing and says the pending one may yet stream nothing (an error for the tool), since the pending start can still be declined or stopped. `/entire stream off` or the tool's `stop` marks it cancelled and says the pending start was cancelled; the start checks that mark together with the session-end check, with no await before the spawn, and spawns nothing. A later start works as usual.
- **Logout.** `/entire logout` first cancels a pending `/entire login`, and its answer says so. A login still waiting on its auth check or the store question starts nothing after a logout.
- **`config.json` writes.** Saving `"token_store": "file"` writes a uniquely named temporary file, created exclusively, and renames it over `config.json` only if that file is unchanged since it was read. On a conflict it renames nothing and counts the choice as saved only if the file already says `file`. It removes only its own temporary file.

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
| Classic plugin hooks | A claude.ai-synced plugin's classic `SessionStart` command hook runs in cloud (verified 2026-12-19) |

Consequences:

- **Token store.** The CLI's token store defaults to the OS keyring with no automatic file fallback, and the failed keyring write happens after the user approves the device code, wasting the login. The file store must be selected before login: `{"token_store":"file"}` in `<configdir>/config.json`, or `ENTIRE_TOKEN_STORE=file`. `<configdir>` is `$ENTIRE_CONFIG_DIR` when set and absolute, otherwise `<home>/.config/entire`, where `<home>` for root comes from passwd, not `$HOME`.

## Where `/entire login` keeps the login

The plugin decides before it starts `entire login --device`, and asks rather than guesses when it cannot be sure:

| Situation | Signal | What happens |
| --- | --- | --- |
| Claude Code on the web | `CLAUDE_CODE_REMOTE=true` (verified in a cloud session) | File store, no question: the SessionStart script wrote `token_store` into `config.json`, and the module passes `ENTIRE_TOKEN_STORE=file` to every `entire` it starts |
| Linux or WSL with no D-Bus session (SSH boxes, containers) | `session.info().platform`, no `DBUS_SESSION_BUS_ADDRESS`, no `ENTIRE_TOKEN_STORE`, no `token_store` in `config.json` | `/entire login` asks once through `$.ui.ask` (the engine's AskUserQuestion dialog): "Store it in a file" saves `"token_store": "file"` into `config.json` (merged into an existing object and replaced through a uniquely named temporary file and a rename made only if `config.json` did not change meanwhile; a linked file is left alone, and then the choice holds for this session only and the answer says so). An unparsable `config.json` gets no question, since the CLI refuses to start on it anyway; "Use the system keyring" starts the default login. A dismissed question, a free-text answer or `-p` (nothing to ask) starts no login, so no approval is wasted |
| Anywhere else, or a store already chosen | — | The CLI's default |

`$.session.info().isHosted` is deliberately not a signal: it means the engine runs on a hosted server away from the session's machine, not that the machine lacks a keyring. Asking from inside `command.run` was verified in an interactive session on Claude Code 2.1.352: the dialog shows, a pick returns its label, and Esc rejects.
- **Network.** Login and every API command need the user to allow `entire.io`, `entire.com` and their subdomains in the environment's network settings. The plugin says so rather than retrying.
- **Login.** Without a TTY, `entire login` uses the device flow on its own: stdout gets `Device code: <CODE>`, `Login URL:` with the URL on the next indented line, a blank line, then `Waiting for approval… ` without a newline; it polls for up to 15 minutes and exits 0 on success. There is no `--json`. `entire auth status --json` exits 0 with `"logged_in": false` when logged out, so callers test the field. `ENTIRE_TOKEN`, when set, overrides saved logins entirely.

## Install and version policy

The classic hook (`scripts/session-start.sh`) owns the install:

- It installs only in cloud sessions (`CLAUDE_CODE_REMOTE=true`), or anywhere with `ENTIRE_PLUGIN_AUTO_INSTALL=1`, and only when no `entire` is found: a usable `entireBinary` option, the pinned binary, or an `entire` already on `PATH` (a local install or an environment setup script) is used as is. A copy the plugin installed is kept current (see managed copies below).
- It downloads `entire_<os>_<arch>.tar.gz` (`linux`/`darwin`, `amd64`/`arm64`) and `checksums.txt` from one origin, verifies SHA-256, and stops on a mismatch rather than trying another origin. Both `entire` and `git-remote-entire` come out of the archive, so `entire://` remotes work. A `git-remote-entire` the plugin did not install (one already in the install directory, such as a standalone helper from a CI recipe, or one put in place of the plugin's since) is kept, and only `entire` is installed or updated.
- Origins are tried in order: `https://install.entire.com`, then `https://github.com/entireio/cli/releases` (see [Release origins](release-origins.md)). In cloud only GitHub is reachable by default. Only `https://` origins are used, and curl is limited to https for the request and every redirect. `ENTIRE_PLUGIN_RELEASE_BASES` replaces the list for a trusted environment (the user's shell or settings, a cloud environment's configuration), never for a repository to set: a non-https entry is ignored with a warning, and when every entry is ignored nothing is installed rather than falling back to the defaults. `ENTIRE_PLUGIN_TEST_ORIGINS=1` lifts the https rule for the plugin's own tests, which serve `file://` origins. The version is the latest stable release unless `ENTIRE_PLUGIN_CLI_VERSION` pins one: the script reads which `v<version>` an origin's `latest` redirect names and downloads both files from that version, so a release published between the two downloads cannot mismatch them. Nothing calls `api.github.com`.
- It installs into `/usr/local/bin` when that is writable, so later hooks, including an enabled repository's committed capture hooks, and git (for `git-remote-entire`) find the binaries; otherwise into `$CLAUDE_PLUGIN_DATA/bin`, exported onto `PATH` through `CLAUDE_ENV_FILE`. `ENTIRE_PLUGIN_INSTALL_DIR` overrides the directory. It exports `ENTIRE_NO_AUTO_UPDATE=1` for a managed copy, found on `PATH` or not, since the plugin keeps it current instead of the CLI's updater.
- Managed copies: after an install it writes `.entire-plugin-install` beside the copy (through a temporary file and a rename), holding the release asked for and resolved, the copy's sha256, and `helper_sha256`, the sha256 of the `git-remote-entire` it installed (empty when it kept one, so later updates keep it too). A managed copy is `$CLAUDE_PLUGIN_DATA/bin/entire`, or a binary whose marker sha256 still matches; unmarked binaries, and marked ones something else has since overwritten, are never replaced. Where installing is allowed, a managed copy is reinstalled when `ENTIRE_PLUGIN_CLI_VERSION` no longer matches the marker (a copy without a marker never matches; a failed attempt for the same release is retried at most once a day, recorded in `$CLAUDE_PLUGIN_DATA/cli-refresh-failed`) and, for the latest release only, the last check (`$CLAUDE_PLUGIN_DATA/cli-refresh-at`) is more than 7 days old. A pinned release that matches the marker is never reinstalled. Both binaries are staged beside their targets before either moves, and the previous `git-remote-entire` is put back if `entire` cannot follow it (a new one is removed when there was none), so a failed update keeps the old pair; if even that fails, the marker records the new helper's sha256 so the next update still replaces it. An update backs off when another session changed the marker meanwhile. Without `flock` (macOS), two sessions installing into one directory at once can take each other's fresh helper for one the plugin did not install; it is then kept rather than replaced.
- In cloud it selects the file token store: it writes `{"token_store":"file"}` to `<configdir>/config.json` when that file does not exist, and otherwise exports `ENTIRE_TOKEN_STORE=file` unless the file already sets a store.
- It never pipes `scripts/install.sh`, which exits 1 on `PATH` conflicts, prompts for shell completions, and installs only to `~/.local/bin`.
- It serializes concurrent installs with `flock`, always exits 0, and reports the outcome (installed, updated, missing, install failed, checksum mismatch, Entire unreachable) in its `additionalContext`.

The script, `scripts/lib.sh` and their tests (`go test ./scripts -run ClaudePlugin`) are the authority for exact behavior; update this section when they change.

## Agent-help boundary

`agentHelpClassification` in `cmd/entire/cli/agent_help_cmd.go` decides which commands agents may run. `login`, `logout` and `auth` are user-owned ("the user's — suggest, don't run"). `repo` and `project` are classified per subcommand so an agent asked to create, publish or clone a repository finds the commands for it: listing and viewing are read-only; `repo create`, `repo clone`, `repo remote add` and `project create` are task-driven; anything that changes who can reach a repository or project, how it is protected or where it is mirrored, and any deletion, stays user-owned. `TestAgentHelpClassification_RepoHostingSubtreeClassified` fails on a new unclassified descendant.

The skill defers to those labels and allows one exception: an action the user explicitly asked for in the conversation.

## Open questions

- **Install race with settings hooks.** Plugin `SessionStart` hooks and an enabled repository's settings `SessionStart` hook run in parallel, so Entire's own session-start hook can start before the install finishes on a fresh VM. Unmeasured.
- **Checkpoint pushes through the GitHub proxy.** The cloud GitHub proxy is documented to reject pushes of anything other than a branch. The refs checkpoint backend pushes `refs/entire/checkpoints/*`, which would likely be rejected; the branch backend pushes a branch. Unverified.
- **Service-account auth for cloud.** A personal token in `ENTIRE_TOKEN` is not refreshed and expires; a project service-account secret lasts but acts as the service account, so checkpoints and trails carry its identity. Whether a service account can run `repo create` or `project create` is unverified.
- **Managed-hooks-only organizations.** With `allowManagedHooksOnly`, plugin hooks and modules are off unless the plugin is force-enabled through managed settings; the skill and `/entire:login` still load. Untested.
