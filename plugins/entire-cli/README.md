# Entire CLI for Codex

Use Codex in your checkout to trace code decisions, manage sessions, work
with Entire-hosted repositories and projects, create trails and resolve
findings. Codex runs the installed CLI with your existing access. The
[skill](skills/entire-cli/SKILL.md) consults the command map for that version.
A local Node MCP server provides fourteen tools for diagnostics, account access
and streaming. Entire owns credential storage, capture hooks and redaction.
See the [runtime design](../../docs/architecture/codex-plugin.md).

## Cloud recording preview

The [companion CLI preview](https://github.com/entireio/cli/tree/3d93db59df7d54f0fd4a0553a38e40a541638bfe/tools/codex-cloud) on Trail 3757 installs the launcher at `~/.entire-codex-bin/cloud-v1/entire-cloud`. It uses the existing Codex sign-in. From the matching checkout, pipe a prompt to the launcher's `run --cloud-root /workspace/myrepo --env ENVIRONMENT` command. Replace both example values. Continue with `resume THREAD_UUID`, or use `watch THREAD_UUID --cloud-root /workspace/myrepo` for a thread running in another client. A dedicated thread is safest because history can include work outside the selected root.

The companion guide covers [terminal-scoped automatic recording](https://github.com/entireio/cli/blob/3d93db59df7d54f0fd4a0553a38e40a541638bfe/tools/codex-cloud/README.md#opt-in-for-one-terminal) for supported CLI tasks. Its optional interactive mode opens one Cloud thread in the stock TUI and saves completed turns on normal exit. For a browser session, verify the final conversation URL after navigation. The browser may select a different thread. From the matching local checkout, use the actual VM checkout path and a dedicated conversation you are authorized to record.

```sh
cloud="$HOME/.entire-codex-bin/cloud-v1/entire-cloud"
"$cloud" watch "$conversation_url" --cloud-root "$cloud_root"
```

Keep the terminal open. The watcher retries a lost subscription and checks the saved history before adding missed turns. After retries are exhausted, restart the same command. Use Ctrl+C to stop. The companion accepts direct `https://chatgpt.com/local/<uuid>` and `https://chatgpt.com/c/<uuid>` links for `watch`, `sync` and `status`. Never supply an authentication callback or share link. A separately started watcher saves local snapshots only. It cannot add checkpoints to commits made inside the VM.

With separate checkpoint opt-in, the companion forwards redacted patch history to local Entire hooks. Review the changes and bring them into the matching checkout before committing. The usual Git hooks can link that local commit and a later push can share the transcript. A receipt alone does not prove a checkpoint was created.

Use `cloud_recording_status` on the same machine and thread to check the latest saved counts. For a different thread, use the launcher's `status THREAD_UUID` command. A snapshot is separate from plugin hook delivery, checkpoint attachment and upload. Installing this plugin never starts or installs the reader.

## Hosted access and automatic capture

The plugin also registers [Entire MCP](https://docs.entire.com/guides/mcp/overview)
as `entire` at `https://mcp.entire.com/mcp`. Use it for hosted trails, review,
findings and published code history. Check `/mcp` in Codex and connect the
hosted server using `codex mcp login entire` in your terminal. Ask for `entire_context` to verify your account.
CLI login and MCP authorization are separate. Avoid registering the same
endpoint twice. This package uses the global endpoint. If you require a
jurisdiction-specific endpoint, review [Entire's connection guide](https://docs.entire.com/guides/mcp/connect)
before enabling it.

The marketplace defers authentication until use. In local Codex, all seven command hooks
invoke the installed CLI directly, even when both MCP servers are unavailable.
Check `entire status --json` for configuration and `entire session current --json`
for the exact caller. Compare completed turns across a prompt and resume.
Avoid sharing raw output because it may include prompts. To verify automatic tracking, review the hooks in `/hooks`,
enable capture as described below and check a new session after a prompt.
A connected remote server cannot observe lifecycle events on its own.
Hosts that only load skills or remote tools cannot provide plugin capture.

### What changes in Codex Cloud

[OpenAI documents a separate hook model for Cloud orchestration](https://learn.chatgpt.com/docs/hooks#hooks-with-cloud-orchestration).
It does not run command hooks supplied by this plugin or a repository's
`.codex/hooks.json`. Only managed Global MCP hooks are supported where
available. Connecting the hosted Entire MCP server does not enable those
hooks. Local hook approvals cannot change this restriction.

In our test VM, all seven project hooks were pending. An edit and commit
produced no matching Entire session or checkpoint trailer, even with Git
hooks installed. Use the [optional local companion](#cloud-recording-preview)
for selected Cloud threads. Verify the saved turn count after a new turn.
An authenticated account and a recorded session are separate checks.

## Install from this checkout

Run from the **root of this CLI repository** in a trusted local terminal
with Codex CLI and Node.js
20 or later on PATH. The helper uses only the Node standard library.

```sh
codex plugin marketplace add "$PWD"
codex plugin add entire-cli@entire-cli
```

Start a fresh Codex session in the repository you want to work on. Mention
the Entire CLI plugin explicitly if you also have other Entire skills.
Review the bundled hooks in Codex with `/hooks`. Installing the plugin does not enable recording.
To remove this plugin, run `codex plugin remove entire-cli@entire-cli`.

## Shortcuts

Type `$entire` in the Codex composer and choose the skill from this plugin.
With no arguments it shows status. Try `$entire help`, `$entire setup`,
`$entire enable capture`, `$entire login`, `$entire logout`, `$entire stream`,
`$entire stream status`, `$entire stream off` or `$entire why src/auth.go:42`.
These are skill requests. Codex interprets the words following the skill.
The existing `$entire-cli` skill remains available.

## Capture through the plugin

Use a CLI whose `entire agent-help enable` lists `--codex-capture`.
Install the plugin in your Codex profile and review all seven hooks in
`/hooks` first. In your own terminal, choose one of these commands.
Both enable global recording, which can upload checkpoints on push.

- `entire enable --global --codex-capture=plugin` removes only Entire's
  user-level Codex hooks. Project hooks continue to take precedence.
- `entire enable --global --codex-capture=hooks` restores the CLI hooks.
  Review the new definitions in `/hooks` before relying on them.

The choice persists for this CODEX_HOME across subsequent global enables.
Check `entire status --global`, `entire agent list` and `entire doctor`.
A last-seen timestamp means a plugin hook reached the CLI in an enabled
checkout. It does not verify every event. After 14 days without a hook,
check the selected profile and trust settings. Global disable stops global
recording and retains your preference for the next global enable.

When project and global Codex hooks coexist, review the project hooks in
`/hooks` and confirm `user_hooks_shadowed` includes Codex in
`entire status --json`. The CLI checks the saved approvals before deferring
to project hooks. Forcing Codex to run unapproved hooks can record the same
turn twice. Keep normal hook trust checks enabled.

## Managed installation and cloud setup

On macOS or Linux with Node 20+, /usr/bin/curl and /usr/bin/tar, ask for
`$entire setup`. An existing CLI is preserved. Otherwise approve a private
installation of Entire and git-remote-entire. Repeat setup to update that
pair. Set ENTIRE_PLUGIN_CLI_VERSION to a stable version such as 0.14.1 to
pin a release. On Windows use the [official installer](https://docs.entire.com/installation).

To select a trusted executable across sessions, use
`node /absolute/plugin/skills/entire-cli/scripts/setup.mjs --binary /absolute/path/to/entire`.
Use `--clear-binary` to remove this selection. ENTIRE_CODEX_BIN takes priority.
The selection applies to this HOME. Only select a binary you control.
Plugin subprocesses automatically use the selected CLI on their filtered PATH.
For Git and standalone CLI hooks outside the plugin,
start Codex with the following PATH if setup reported a managed install.

```sh
export PATH="$HOME/.entire-codex-bin/current:$PATH"
codex
```

For [Codex Cloud](https://learn.chatgpt.com/docs/environments/cloud-environments),
place a trusted snapshot of this marketplace at `/opt/entire` outside the
task checkout. In a private Linux environment with an absolute HOME and
CODEX_HOME, run this in setup and maintenance, using the trusted Codex path.

```sh
node /opt/entire/scripts/setup-codex-cloud.mjs /absolute/path/to/codex
```

This registers the local marketplace, installs the plugin through Codex
and opts into managed CLI updates and file storage via `--cloud-auto`.
Keep the snapshot at the same path for updates. Setup leaves an existing
marketplace registered at another location alone. For local execution, start Codex with the same profile,
review the seven hooks in `/hooks`, and verify the Entire tools in `/mcp`.
Hosts that expose only skills may still require a separate host-side install.
No hook trust is granted by the script. Never run setup from an untrusted PR.

For CLI provisioning alone, run the following with the path to your plugin.

```sh
node /opt/entire-cli/skills/entire-cli/scripts/setup.mjs --cloud
```

Use `--cloud-auto` in place of `--cloud` to remember this isolated HOME
as a cloud environment. This authorizes unattended setup and file token
storage for future sessions. Use `--cloud-off` to remove that marker.
ENTIRE_CODEX_CLOUD=0 suppresses automatic behavior for a process.
On hosts that run local command hooks, you can instead set
ENTIRE_CODEX_CLOUD=1 in a trusted, private environment with the plugin
and its SessionStart hook approved. This opts into automatic
installation and weekly stable release checks for the managed pair.
Until the CLI advertises --codex-capture, checks run daily. Explicitly
pinned versions stay pinned.
This environment variable is authorization to download and activate both
executables without a separate prompt. Only set it in trusted launchers.
Never inherit it from a checkout or an untrusted parent process. Pins
take effect at the next startup. Existing external installs stay untouched.
Cloud mode selects file storage on disk for plugin commands when neither
a token nor a store is specified. Use an isolated HOME with no shared cache.

Set PATH for the agent phase too. Setup exports alone do not persist.
Allow release downloads from install.entire.com or GitHub during setup.
Preserve the environment's HTTPS proxy settings when provisioning. In an
environment that can reach GitHub releases but cannot query the latest
version, pin an available release with `ENTIRE_PLUGIN_CLI_VERSION`.
Verify both binaries during the task. A successful install does not test login.

### Verify CLI login in a private Cloud task

Under [Network access](https://learn.chatgpt.com/docs/environments/cloud-environments#connect-to-services),
keep restricted internet access and add only the required hosts to
**Additional allowed domains**. Our US environment used `auth.entire.io`
and `us.auth.entire.io` for sign-in and `install.entire.com` for downloads.
Other regions may use a different issuer. If the proxy still returns 403,
check the workspace network policy. Save and republish, then start a fresh task.

Use a private, disposable VM. On a headless host without a keyring, file
storage writes tokens to disk. Keep credentials out of cached images and
setup scripts. In the task shell, approve the device prompt in your browser
and keep the login output private.

```sh
export ENTIRE_TOKEN_STORE=file
entire login --device
entire auth status --json
```

For the US test we added `--server https://us.auth.entire.io` to the login
command. A fresh status process validated the account and returned
`logged_in: true`. This verified CLI sign-in only. Remote operations may
require additional API hosts. A preconfigured `ENTIRE_TOKEN` takes
precedence over saved logins. Managed streaming rejects token overrides.

### Capture in a local checkout

Capture setup uses Entire's existing Codex and Git hooks. Approving it
can create tracked configuration files. Review them before committing.
Checkpoints may contain transcripts and can be uploaded on push. Verify
the next session separately. Repeating setup leaves existing Codex coverage
alone. Bundled capture requires a CLI supporting the hidden --plugin-capture
flag. Older versions still work with CLI-installed hooks. The plugin defers
to project and user hooks, including pending or ambiguous configurations.
It forwards events only for enabled checkouts covered by a user or folder
rule. Set ENTIRE_CODEX_CAPTURE=plugin to include enabled project-only
checkouts or ENTIRE_CODEX_CAPTURE=off to disable the fallback. This does
not install Git hooks or change the CLI's recording settings.

## Built-in tools

| Tool | Purpose |
| --- | --- |
| overview | Combine CLI version, account, capture and local uploading state |
| command_map | Discover shortcuts and installed command audiences |
| setup_cli | Install or update the managed CLI and Git helper after approval |
| enable_capture | Enable capture for this checkout without importing history |
| diagnostics | Check the checkout, selected CLI, optional stream extension and host approval support |
| cloud_recording_status | Check a local Cloud snapshot receipt for the current checkout and exact thread |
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

On headless Linux, choose configured to keep CLI defaults or file to
use disk storage for this server. With a compatible CLI, remember-file
also sets token_store in the CLI's config.json after successful sign-in.
This applies to future CLI processes. It preserves a configured keyring.
Tokens persist on disk even for the session-only option.

Login checks the current account first. Repeat login in the same thread
to reopen an accepted browser challenge while the server is still polling.
Use account_status to check progress without reopening it. Logout first
asks to cancel a pending attempt. Revoking saved logins on all machines
requires a separate confirmation.

Live streaming requires the separate Entire stream extension. The helper's
`stream-status` and `stream-check` modes never attach. Managed attach is
available on macOS or Linux with a persistent server or terminal, an
Entire production API origin and a verified current Codex session.
Start streaming from the root Codex thread. The plugin checks the root
session identity even when only bundled hooks are active. Marketplace
installs support custom Codex profiles without copying transcripts to
`~/.codex`.
The plugin checks for a stable entire-stream 0.3.x build with a recorded commit
and for installed attach help describing Codex, foreground operation
and repository and user redaction. Changed help can block automatic attach. It rejects ignored settings, scanner warnings and
unverified coverage. Review the audience before confirming. Prior history
and new activity are shared. Redaction can miss secrets.

To resume after a clean stop, ask “Resume this stream” in the same Codex
thread while its plugin server is running. Review the new approval prompt.
The extension resumes from the last acknowledged event. A remote session
can remain open after `localUploading` becomes false. Check `localState`
for this uploader and `remoteOpen` for the remote listing. The legacy
`live` field aliases `remoteOpen`. A server restart loses the in-memory stop
record and the plugin will refuse an unrecognized open stream.

Approved SessionEnd and clear or resume hooks stop the matching local
upload. An owner changing checkouts stops its old upload on the next
validated tool call. Calls from other threads cannot interrupt it. Switching tabs alone may deliver
no event. Ask Codex to stop before switching. Normal shutdown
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
