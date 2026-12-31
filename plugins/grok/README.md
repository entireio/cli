# Entire CLI plugin for Grok

Use [Entire](https://entire.com) from Grok Build and Grok Bot. Entire records your coding agent sessions with the commits they produce, and hosts git repositories.

## Install

```sh
grok plugin marketplace add entireio/cli
grok plugin install entire-cli --trust
```

Then start a new Grok session and run `/entire`. If you do not have the CLI, `/entire setup` offers to install it.

## Commands

| Command | What it does |
| --- | --- |
| `/entire`, `/entire status` | Show whether this repository is recorded and whether you are logged in |
| `/entire setup` | Install or update the CLI, after you agree |
| `/entire enable` | Record Grok sessions in this repository |
| `/entire login`, `/entire logout` | Log in with a code in your browser, or log out on all your machines (asks first) |
| `/entire stream` | Show this session live on Entire, after you approve |
| `/entire stream status`, `/entire stream off` | Check or stop it |
| `/entire connect` | Show how to connect Entire's hosted server (optional) |
| `/entire help` | List these and the CLI's own commands |
| `/entire <anything else>` | Ask for anything Entire can do, in your own words |

The `entire-cli` skill does the same when you ask in plain language. It teaches Grok to read the installed CLI's help instead of guessing, and to leave account, access and deletion commands to you.

## The hosted server

The plugin includes Entire's MCP server, `https://mcp.entire.com/mcp`, for trails, changes, findings and history. It is optional and does nothing until you connect it: open `/mcps`, expand `Plugin: entire-cli` with Enter, select `entire` and press `i`. It has its own browser login, separate from the CLI's. Grok keeps that login.

In Grok Bot, the hosted server is the main way to use Entire. When you connect it there, Entire's sign-in page asks to connect Cursor, because Grok Bot connects apps through Cursor. Streaming needs Grok Build.

## Recording in Grok Bot

Ask your Bot to turn on Entire for a repository. After you agree, it opens a pull request that adds `.entire/settings.json`, the same file `/entire enable` adds from Grok Build, and a short hook in `.cursor/hooks.json` that calls this plugin. Once that is merged, the code changes your Bot hands to a cloud coding agent are recorded with their commits. The hook does nothing for people who have not installed the plugin. Your conversation with the Bot is not recorded, and neither is work on the Bot's own computer or yours. Entire lists these sessions under Cursor, which runs the agents.

## What it runs, and where it connects

Installing the plugin records nothing and uploads nothing. It has instructions and two scripts: [`scripts/stream.mjs`](scripts/stream.mjs) for live streaming in Grok Build, and [`scripts/entire-record.mjs`](scripts/entire-record.mjs) for recording Grok Bot's cloud coding agents. There are no binaries. Grok contacts the hosted server at the start of each session, and sends it requests only once you connect it. You can turn it off in `/mcps`.

- Before each shell or `monitor` command, a hook checks whether it would start a stream. If so, Grok asks you first, even if it normally runs commands without asking. The prompt says which session, account, repository and redaction rules. Your approval counts once. If Grok is set to approve everything, the hook refuses instead.
- When a session ends, a hook stops its stream.
- The script needs Node.js 20 or later. Without it, streaming is refused and everything else works. Streaming from inside Grok is for macOS and Linux.
- On a cloud coding agent's temporary machine, in a repository set up for it (a teammate may have done that), the repository's hook runs this plugin's script. It downloads and runs [Entire's installer](https://entire.com/install.sh) if the CLI is missing, passes the agent's prompts, tool calls and replies to the CLI, and uploads the checkpoint to the repository's git remote. Anywhere else it does nothing.
- On your own machine, the CLI is installed by Homebrew after you agree, or by you with [Entire's installer](https://docs.entire.com/installation).
- `/entire enable` adds hooks to `.grok/hooks/entire.json` in your repository. Grok runs them only once you trust the folder with `/hooks-trust`. Recorded sessions are uploaded when you push. See [Security and privacy](../../docs/security-and-privacy.md).
- The CLI connects to `entire.io`, `entire.com` and their subdomains, and to your git remotes. The login stays in your system keyring, or in a file if you choose that.

Recording needs a CLI version with Grok Build support. On an older one, `/entire enable` offers to update.

## Development

```sh
grok plugin validate plugins/grok
go test ./scripts -run GrokPlugin
node --test plugins/grok/scripts/*.test.mjs
```

Grok Build reads `.grok-plugin/marketplace.json` and `plugin.json`. The grok.com marketplace, which serves Grok Bot, uses Cursor's format: `.cursor-plugin/marketplace.json` at the repository root and `.cursor-plugin/plugin.json` here. A plugin for Cursor itself would be another entry in that root file.

MIT licensed, like the rest of this repository.
