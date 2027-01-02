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
| `/entire enable` | Record Grok sessions in this repository, or show how to record all of them |
| `/entire login`, `/entire logout` | Log in with a code in your browser, or log out on all your machines (asks first) |
| `/entire stream` | Show this session live on Entire, after you approve |
| `/entire stream status`, `/entire stream off` | Check or stop it |
| `/entire connect` | Show how to connect Entire's hosted server (optional) |
| `/entire help` | List these and the CLI's own commands |
| `/entire <anything else>` | Ask for anything Entire can do, in your own words |

The `entire-cli` skill does the same when you ask in plain language. It teaches Grok to read the installed CLI's help instead of guessing, and to leave account, access and deletion commands to you.

## The hosted server

The plugin includes Entire's MCP server, `https://mcp.entire.com/mcp`, for trails, changes, findings and history. It is optional and does nothing until you connect it: open `/mcps`, expand `Plugin: entire-cli` with Enter, select `entire` and press `i`. It has its own browser login, separate from the CLI's. Grok keeps that login.

When you connect it in Grok Bot, Entire's sign-in page asks to connect Cursor, because Grok Bot connects apps through Cursor. Streaming needs Grok Build.

## Recording in Grok Bot

This works for repositories on your own Mac. In each repository, run this once in your terminal (`entire enable --global` does not cover Grok Bot):

```sh
entire enable --agent grokbot
```

If it says `Unknown agent "grokbot"`, your CLI is too old to record Grok Bot. Update it and run the command again. Until then the Bot still commits and pushes as usual, without the link.

From then on, the Bot links each commit it makes there to the chat messages behind it: the request, your earlier requests that name that folder, and the Bot's replies. The rest of the chat is left out, but a saved reply can mention something else from it. The choice is yours alone and is not committed. To stop, run `entire agent remove grokbot`.

Work on the Bot's cloud computer or by a cloud coding agent is not recorded, and neither are the commands the Bot runs or its token use.

## What it runs, and where it connects

Installing the plugin records nothing and uploads nothing. It has instructions and one script, [`scripts/stream.mjs`](scripts/stream.mjs), for live streaming in Grok Build. There are no binaries. Grok contacts the hosted server at the start of each session, and sends it requests only once you connect it. You can turn it off in `/mcps`.

- Before each shell or `monitor` command, a hook checks whether it would start a stream. If so, Grok asks you first, even if it normally runs commands without asking. The prompt says which session, account, repository and redaction rules. Your approval counts once. If Grok is set to approve everything, the hook refuses instead.
- When a session ends, a hook stops its stream.
- The script needs Node.js 20 or later. Without it, streaming is refused and everything else works. Streaming from inside Grok is for macOS and Linux.
- The CLI is installed by Homebrew after you agree, or by you with [Entire's installer](https://docs.entire.com/installation).
- For one repository, `/entire enable` adds hooks to `.grok/hooks/entire.json` in your repository. Grok runs them only once you trust the folder with `/hooks-trust`. For all repositories, you run `entire enable --global` in your terminal: it asks you to agree, covers your other coding agents too, and keeps its hooks in your home folder. Recorded sessions are uploaded when you push. See [Security and privacy](../../docs/security-and-privacy.md).
- The CLI connects to `entire.io`, `entire.com` and their subdomains, and to your git remotes. The login stays in your system keyring, or in a file if you choose that.

Recording needs a CLI version with Grok support. On an older one, Grok offers to update it.

## Development

```sh
grok plugin validate plugins/grok
go test ./scripts -run GrokPlugin
node --test plugins/grok/scripts/*.test.mjs
```

Grok Build reads `.grok-plugin/marketplace.json` and `plugin.json`. The grok.com marketplace, which serves Grok Bot, uses Cursor's format: `.cursor-plugin/marketplace.json` at the repository root and `.cursor-plugin/plugin.json` here. A plugin for Cursor itself would be another entry in that root file.

MIT licensed, like the rest of this repository.
