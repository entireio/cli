# Entire CLI for Codex

Use Codex in your checkout to trace code decisions, manage sessions, work
with Entire-hosted repositories and projects, create trails and resolve
findings. Codex runs the installed CLI with your existing access. The
[skill](skills/entire-cli/SKILL.md) consults the command map for that version.
A local Node MCP server provides nine tools for diagnostics, account access
and streaming. Entire owns credential storage, capture hooks and redaction.
See the [runtime design](../../docs/architecture/codex-plugin.md).

## Install from this checkout

Run from the **root of this CLI repository** in a trusted local terminal
with Codex CLI, [Entire](https://docs.entire.com/installation) and Node.js
20 or later on PATH. The helper uses only the Node standard library.

```sh
codex plugin marketplace add "$PWD"
codex plugin add entire-cli@entire-cli
```

Start a fresh Codex session in the repository you want to work on. Mention
the Entire CLI plugin explicitly if you also have other Entire skills.
Installing the plugin leaves your login, hooks and recording settings alone.
To remove this plugin, run `codex plugin remove entire-cli@entire-cli`.

## Built-in tools

| Tool | Purpose |
| --- | --- |
| diagnostics | Check the checkout, selected CLI, optional stream extension and host approval support |
| capture_status | Check recording, hook coverage and configuration issues |
| account_status | Inspect the current login without returning tokens |
| login | Request browser sign-in through Codex |
| logout | Revoke all saved CLI logins across machines after confirmation |
| stream_check | Preview account, repository, visibility, session and redaction coverage |
| stream_start | Ask for approval, recheck coverage and start a foreground upload |
| stream_status | Check local ownership and remote live status |
| stream_stop | Stop the upload owned by this Codex server and thread |

Use an interactive Codex session opened on a single Git checkout. The server
checks Codex turn metadata. If your client omits it, use the CLI directly.
Noninteractive Codex runs can reject actions requiring approval. Browser
login, logout and upload require an affirmative host form response.
Installing the plugin does not install the CLI or its optional extensions.
If requested, Codex can use the official index to install the stream extension.

## Try it

- “Use Entire CLI to check whether Codex hooks cover this checkout.”
- “Why did src/auth.go:42 change? Cite the checkpoint and session.”
- “Open an intent-only trail for the parser migration without pushing a branch.”
- “Check pending turns and stop session <ID> if it is idle with none.”
- “Check whether this Codex session is ready to stream. Do not upload.”

Ordinary commands work without Node. For the helper, run
`node /absolute/path/to/skills/entire-cli/scripts/codex.mjs version` from
the target checkout. It excludes relative and in-checkout PATH entries.
Set ENTIRE_CODEX_BIN to a trusted absolute executable to select another
install. The helper checks the CLI's global hook pin after discovering
a bootstrap CLI on PATH or in ~/.local/bin. Streaming needs the same executable
first on the filtered PATH. Codex may filter environment variables in MCP
processes. Compare diagnostics and account_status with your intended environment
before a write or upload.

## What Codex can see

The host sees command output. Remote queries can send identifiers and
search terms to Entire. The helper filters account and capture diagnostics.
If Codex supports form and URL prompts, login sends the validated approval
link to its browser prompt. The link contains a short-lived device code.
It stays out of chat and tool results. Form-only hosts on local macOS can
use the default browser. For other hosts or unsupported links, use
`entire login --device`. Keep codes, tokens and private transcripts out of chat.

Live streaming requires the separate Entire stream extension. The helper's
`stream-status` and `stream-check` modes never attach. Managed attach is
available on macOS or Linux with a persistent server or terminal, an
Entire production API origin and a verified current Codex session.
The plugin checks for a stable entire-stream 0.3.x build with a recorded commit
and for installed attach help describing Codex, foreground operation
and repository and user redaction. Changed help can block automatic attach. It rejects ignored settings, scanner warnings and
unverified coverage. Review the audience before confirming. Prior history
and new activity are shared. Redaction can miss secrets.

To resume after a clean stop, ask “Resume this stream” in the same Codex
thread while its plugin server is running. Review the new approval prompt.
The extension resumes from the last acknowledged event. A remote session
can remain listed as `live` while `localState` is `stopped`. The latter
describes the local uploader. A server restart loses the in-memory stop
record and the plugin will refuse an unrecognized open stream.

Ask Codex to stop the stream before closing the session. Normal shutdown
also interrupts the server's child. A supervisor also stops the process group on server disconnect. Verify status after a crash or forced stop.
The standalone helper's interactive stream mode requires a terminal with
the verified Codex thread environment. Only use it directly. It waits two
minutes for your confirmation line and accepts `stop` to interrupt upload.
Previously uploaded data remains on Entire. Check status if control is lost.

## Verify locally

From the repository root, run the Go command examples and isolated Node
tests. The runtime tests simulate authentication and uploads on Unix.

```sh
go test -race ./plugins/entire-cli
mise run test:codex-plugin
```

For a smoke test, install with a temporary CODEX_HOME and use a disposable
repository. Verify a known checkpoint, stop one idle test session, then
read back both the target and an untouched second session. Avoid production
writes and live uploads during testing.
