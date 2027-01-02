# Entire — Claude Code plugin

The `entire` plugin connects Claude Code to the [Entire CLI](https://github.com/entireio/cli):

- `/entire` shows Entire status; `/entire login`, `/entire logout` and the other subcommands below run the CLI without leaving the session.
- `/entire stream` streams the current session live to Entire (this replaces the entireio/entire-stream plugin).
- A skill (`entire:entire-cli`) teaches Claude to read `entire agent-help` before running anything, to respect which commands are the user's to run, and that Entire hosts git repositories and can create them.
- In Claude Code cloud sessions (claude.ai/code) it installs the CLI, including `git-remote-entire`, at session start.
- It records sessions for Entire where no other Entire hook does (see [Session capture](#session-capture)).

## Install

From a shell:

```sh
claude plugin marketplace add entireio/cli
claude plugin install entire@entire
```

Or inside Claude Code:

```
/plugin install entire --marketplace entireio/cli
```

For Claude Code cloud sessions, add the plugin at [claude.ai/customize/plugins](https://claude.ai/customize/plugins); cloud sessions only load plugins enabled on your account, not ones a repository lists.

If Claude Code cannot find `entire` on its `PATH` (common in the desktop app), set the plugin's **Entire binary** option in `/config` to the full path of `entire`. Without it the plugin uses, in order, the binary `entire enable --global` pinned, `entire` on `PATH`, `entire` in `/usr/local/bin` (or `ENTIRE_PLUGIN_INSTALL_DIR`), then the copy it installed in its data folder. A relative path in the option is ignored. When a binary the plugin did not install (the option, the pinned binary) is not the `entire` on `PATH`, Claude's shell commands get it as `entire` through a link in the plugin's data folder, never by putting that binary's own directory on `PATH`. Live streaming needs the `entire` the stream plugin finds to be that same binary, so a binary under another name (for example `entire-beta`) streams only when that link, or the first `entire` on `PATH`, leads to it; otherwise `/entire stream` starts nothing and says why. On Windows the binary has to be named `entire.exe`, and the stream plugin runs whichever `entire` Windows' `PATH` lookup finds first, trying each `PATHEXT` extension (`.com` before `.exe` by default) in every directory before the next. With a full path in the option, only that binary's own directory matters: an `entire.com` beside it would run instead. With the bare name `entire` or `entire.exe`, so would any `entire.com`, or an `entire.cmd` shim, in an earlier `PATH` directory.

## Commands

| Command | What it does |
| --- | --- |
| `/entire` | Show Entire status for this repository and login |
| `/entire status` | Same as bare `/entire` |
| `/entire help` | List the `/entire` subcommands and the CLI's command map (`entire agent-help`) |
| `/entire login` | Log in with a device code: open the URL shown and enter the code |
| `/entire logout` | Log out of Entire (cancels a pending `/entire login` first). This also ends your Entire CLI logins on other machines; browser sessions stay signed in |
| `/entire stream` | Start streaming this session live to Entire (needs the CLI's stream plugin: `entire plugin install stream`) |
| `/entire stream off` | Stop streaming (the session stays resumable) |
| `/entire stream status` | Show whether this session is streaming |
| `/entire <anything else>` | Hand the request to Claude, which works it out with `entire agent-help` |
| `/entire:login` | Fallback login command for setups where plugin modules do not load (it runs the same device-code flow through Claude) |

`login` is a Claude Code built-in, so `/login` is Claude's own login; use `/entire login`.

The plugin also registers a `stream` tool (`mcp__entire__stream`, actions `start`, `stop`, `status`) so you can ask in plain language ("stream this session to Entire"). `start` and `stop` always ask you to confirm first. Claude Code's permission dialog may not show which session and rules a `start` covers, so before it streams anything `start` also asks in its own question, which names the session and says which redaction rules apply. It streams nothing if you decline or cannot be asked (as under `claude -p`), if the rules change while that question is open, or if Claude runs it in another session than the dialog named or after that session ended.

`/entire stream` asks before it streams when your `user_redaction` rules would not be applied (for example a symlinked user settings file) or only the built-in rules would; it streams nothing if you decline or cannot be asked (`claude -p`), or if the rules change while the question is open. `/entire stream off` also cancels a start that has not begun streaming yet.

## Claude Code cloud

- **Install.** At session start the plugin downloads the latest CLI release archive, trying Entire's download host and then GitHub releases (only GitHub is reachable on the default cloud network), checks it against the release's `checksums.txt`, and installs `entire` and `git-remote-entire` into `/usr/local/bin` (or the plugin's data folder when that is not writable). A session that already has `entire` on `PATH` keeps it. Set `ENTIRE_PLUGIN_CLI_VERSION` in the environment to pin a version. A copy the plugin installed is marked with an `.entire-plugin-install` file beside it and kept current: it is replaced when the pinned version changes and, when following the latest release, at most weekly (daily while it is too old for session capture). Both binaries are staged first, so a failed update keeps the old pair. A `git-remote-entire` the plugin did not install (for example a standalone helper already in `/usr/local/bin`) is left alone, and only `entire` is installed beside it. `ENTIRE_PLUGIN_RELEASE_BASES` overrides the download origins for a trusted environment; only `https://` origins are used.
- **Network.** The default "Limited" network blocks every Entire host. Add `entire.io`, `*.entire.io`, `entire.com` and `*.entire.com` to the environment's allowed domains, or login and every API command fail with `CONNECT tunnel failed, response 403`.
- **Token store.** The cloud VM has no OS keyring, so the plugin selects Entire's file token store before you log in. Without it the login would fail after you approve the device code. Outside the cloud, on Linux with no D-Bus session (SSH boxes, containers), `/entire login` asks whether to keep the login in a file or try the keyring, and saves a file choice in a new Entire `config.json`. One that already exists is left as it is; the plugin then tells you to add `"token_store": "file"` to it yourself.
- **One login per session.** Each cloud session is a fresh VM, so a login lasts only for that session; run `/entire login` again in the next one.
- **Durable auth.** To skip the per-session login, set `ENTIRE_TOKEN` as an environment variable of the cloud environment. A personal login token placed there is never refreshed, so it stops working when it expires; a project service-account secret (see `entire service-account`) keeps working but acts as the service account, not as you. `ENTIRE_TOKEN`, when set, overrides any saved login.

## Session capture

The plugin carries the same capture hooks `entire enable` writes, and the CLI decides per event which copy records it:

1. Hooks committed in the repository's `.claude/settings.json` (from `entire enable`) win.
2. Next come the user-level hooks in `~/.claude/settings.json` (from `entire enable --global`).
3. The plugin records only where neither will.

With the hooks Entire writes, each event is normally recorded once; two copies can record the same event, or none, in these setups: a session started in one checkout that moves into a linked worktree, project hooks edited by hand, hooks in managed settings, a version-manager shim that has no `entire` selected for the project, the first session start of a fresh cloud install, and a project whose committed session-intent hook is still the one CLIs up to v0.14.1 wrote (both copies handle an intent echo until `entire enable` re-runs, and the second changes nothing). On Windows the plugin's hooks need Git Bash. [The architecture notes](../../docs/architecture/claude-code-plugin.md#what-is-guaranteed) list these cases.

It records nothing in a repository where Entire is not enabled: run `entire enable` there, or use `entire enable --global` or a folder rule. Where Entire is enabled, it records Claude Code sessions only when Claude Code capture is turned on: an Entire hook in the project's Claude settings, `entire enable --global` or a folder rule covering it, or `"enabledPlugins": {"entire@entire": true}` in the project's Claude settings. `enabledPlugins` alone, in a repository Entire is not enabled in, records nothing. Setting `"entire@entire": false` in `.claude/settings.local.json` turns the plugin, capture included, off for that checkout.

It needs an Entire CLI recent enough to support it; with an older one the plugin's capture hooks do nothing and the other hooks keep recording as before.

**Global enable.** To let the plugin record your Claude Code sessions instead of user-level settings hooks, run:

```sh
entire enable --global --claude-capture=plugin
```

Install the plugin for your user first (the default scope of `claude plugin install`): one enabled only in some project's settings runs only there. This removes only Claude Code's user-level hooks and remembers the choice, so later `entire` runs do not put them back. Where `entire` is not on `PATH` (often the case in the desktop app), the plugin runs the binary `entire enable --global` pinned for those hooks. `entire enable --global --claude-capture=hooks` switches back. `entire doctor` offers the switch once it has seen the plugin run and your user settings turn it on, and warns if the plugin has not run for 14 days after you switched or is not turned on for your user. `entire status` and `entire agent list` then flag Claude Code instead of listing it as recorded. If the hooks cannot be removed, the command says so and exits non-zero; run it again. On Windows the switch needs Git Bash.

**Committed hooks stay.** Keep running `entire enable` in repositories your team shares: committed hooks also record teammates who do not have the plugin, and Claude Code cloud sessions of the repository for anyone.

## Migrating from entire-stream

1. Uninstall the old plugin: `claude plugin uninstall entire-stream@entire-stream` (or remove it at claude.ai/customize/plugins). Two plugins that both register `/entire` fight over the name.
2. Install this one (see [Install](#install)).
3. Note the changes:
   - The tool is now `mcp__entire__stream` instead of `mcp__entire-stream__stream`. Update any permission rules or prompts that name it.
   - Bare `/entire` now shows status; `/entire stream` starts streaming. `/entire stream off` and `/entire stream status` are unchanged, but the old shorthands changed: `/entire status` now shows Entire status rather than streaming status, and `/entire off` no longer stops streaming (it is handed to Claude as a request).
   - The **Entire binary** (`entireBinary`) option is kept; set it again if you had set it on the old plugin.

## Development

The plugin lives in `plugins/claude-code/` of the CLI repository; the marketplace file is `.claude-plugin/marketplace.json` at the repository root.

```sh
claude plugin validate --strict plugins/claude-code   # manifest, hooks, module type check, skills and commands
claude plugin validate --strict .                     # marketplace manifest
claude plugin test plugins/claude-code                # module tests (hooks/*.test.ts)
claude --plugin-dir plugins/claude-code               # load this checkout interactively
go test ./scripts -run ClaudePlugin                   # hook script and hooks.json layout tests
```

An interactive `--plugin-dir` session writes Claude Code's module API types to `plugins/claude-code/.claude-plugin/types/` (git-ignored); `tsconfig.json` points editors at them.

The design and the facts it rests on are in [docs/architecture/claude-code-plugin.md](../../docs/architecture/claude-code-plugin.md).
