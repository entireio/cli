# Entire CLI plugin for Codex

The [marketplace](../../.agents/plugins/marketplace.json) points to the
[plugin manifest](../../plugins/entire-cli/plugin.json). Its skill discovers
CLI commands from the installed version. The local MCP server handles
operations that benefit from filtered output, explicit host approval or
ownership of a long-running process. The server has no network listener
or separate login store. Bundled hooks forward events to the CLI.

## Two MCP connections

Codex connects directly to Entire's official `entire` server over Streamable
HTTP with client-managed OAuth. Hosted repository reads, trail operations,
reviews and published history use the [hosted inventory](https://docs.entire.com/guides/mcp/reference).
The local `entire-cli` server stays on stdio. It never proxies hosted tools
or shares the CLI token with the remote server. Hosted `entire_context` and
local `account_status` can identify different users. Neither is evidence of
recording. Lifecycle events go directly from the bundled hooks to the CLI
even when the hosted server is disconnected.

## Startup and checkout selection

Codex starts Node over stdio using the installed plugin root. The server
advertises tools without executing repository commands. On each request
it takes the workspace and thread ID from Codex tool metadata. Codex
0.179.0 launches the server in the plugin cache and supplies workspace roots
as keys in x-codex-turn-metadata. These fields are client-specific. Missing
or ambiguous workspace metadata prevents execution. Stop needs only the
owning thread so it still works after a checkout is removed.

The server accepts no tool arguments. It passes the workspace as the
subprocess working directory and the validated thread ID to the CLI.
The CLI resolves the actual session. A worktree guess, different session,
different agent, ended session or wrong checkout blocks automatic attach.
For stream checks, status and start, the server compares the host's
`sessionId`, turn `session_id` and inherited `CODEX_SESSION_ID` with the
thread. Any disagreement blocks streaming. A matching root ID is passed to
the CLI as `CODEX_SESSION_ID`. Without a root ID the CLI must identify the
caller by ancestry. Stopping an owned stream still needs only its thread.

Codex can omit `CODEX_HOME` from the stdio environment. For those launches,
the server derives the profile from its own installed location under
`plugins/cache/<marketplace>/entire-cli/<version>` and passes it to the
CLI for hook discovery, capture health and streaming. An explicit home takes precedence. Source checkouts
outside that layout retain the CLI default.

The helper accepts an absolute ENTIRE_CODEX_BIN or searches absolute PATH
entries followed by the normal local install directory. It filters checkout
entries and resolves symlinks. A discovered CLI reports user_hooks_binary
through status JSON so the helper can select a healthy global pin. Hook
processes instead call the hidden hooks --print-binary query, which skips
foreground hook installation. For an adapter probe, the CLI can return
JSON false to skip the second process when this checkout is ineligible.
A different pinned executable decides for itself. The adapter does not
cache pins or permissions across events. If the query times out or the CLI predates
it, they retain the trusted bootstrap executable. An
explicit override wins. A missing bootstrap CLI requires installation or
an explicit path. The server never runs an installer on startup.

## Setup and capture

The marketplace requests authentication on use. The command hooks have no
MCP dependency. The CLI on this branch does not emit `codex_cloud`. The helper
reserves `codexCloudState` for builds with the optional status report from
[CLI change 2067](https://entire.com/gh/entireio/-/trails/3757/changes/cli/2067).
Without that report the helper omits the field. It maps unrecognized codes
to `unknown` and drops free text. Hook trust and agent coverage stay separate.
A hosted coordinator must deliver lifecycle events for automatic capture.

The entire shortcut routes to the entire-cli skill. The overview keeps a
failed account lookup independent of capture. The command map exposes names
and audience labels from agent-help. Authorization still belongs to the CLI
and the service.

### Shared CLI review

Review the repository and project classifications in
[agent_help_cmd.go](../../cmd/entire/cli/agent_help_cmd.go) separately from
the Codex runtime. They match the
[Claude change](https://entire.com/gh/entireio/-/trails/3288/changes/cli/2021)
at 9edbf4877468 and apply to every agent using the resulting binary.
Repository and project reads can run as needed. Creation, cloning and
adding a local remote require a user task. Destructive and access changes
remain user-owned. Older binaries retain their own audiences. The Codex
plugin reads the installed command map and does not override these labels.

For native cloud provisioning, run `scripts/setup-codex-cloud.mjs` from a
trusted marketplace snapshot with the absolute Codex executable path. It
registers the marketplace, installs through Codex, checks the installed
version, then runs managed setup from the original trusted snapshot.
This does not grant hook trust or change an already running host's tools.

An explicit setup request installs into a private directory under HOME.
The setup tool requires a host form before downloading. Cloud provisioning
uses --cloud or an approved SessionStart hook with ENTIRE_CODEX_CLOUD=1. Both use
the same release code. Release downloads pass HTTPS_PROXY, ALL_PROXY,
NO_PROXY and their lowercase forms to curl alongside a fixed PATH.
Each origin supplies its own archive and checksums.
A checksum mismatch is terminal. Only the two named binaries are extracted
to new files, then a single symlink rename activates the pair. The previous
version remains available for running processes. After activation the
installer prunes older stamped pairs in the private installation directory.
It retains selected binaries, saved user-hook pins, unmarked stages and
directories with unexpected files. If the new CLI cannot report its stored
pin with `hooks --print-stored-binary`, cleanup skips deletion.
Repeat setup to refresh the release.
An existing external CLI is preserved. The managed directory is a fallback
after PATH and the local installer directory. For pinned executables a
private directory exposes only the selected CLI on the child PATH.
Cloud mode checks unpinned managed releases weekly, or daily when
agent-help enable lacks --codex-capture. A trusted provisioning script
can mark this private HOME with --cloud-auto. The plugin reads this marker
and the optional selected executable link from the managed directory.
A process override wins. No cloud status is inferred from CI or SSH. ENTIRE_CODEX_CLOUD=1
is advance authorization from the trusted launcher for unattended
installation and updates. Do not derive it from project configuration.
With a dotfiles checkout at HOME, temporary PATH links and session markers
use a private, owner-checked directory under /tmp. Installation still refuses
a HOME in a checkout. Cloud provisioning uses [the setup script](../../scripts/setup-codex-cloud.mjs).

Capture approval is scoped to a single checkout and the selected executable.
The server rechecks their identities and the filtered capture status before
running enable. The CLI installs hooks and owns deduplication. Already covered
checkouts return status without reinstalling. The hidden Codex --plugin-capture
flag requires user scope, enabled recording and a trusted user rule or
explicit ENTIRE_CODEX_CAPTURE=plugin. Existing hooks take precedence.
Older binaries reject the flag before dispatch. SessionEnd and resume or
clear events independently remove private markers for the matching thread.
The server observes marker removal even with capture off.

## Global capture

The plugin reports project agents and user hooks separately. Its combined
`agents` list includes Codex when the CLI reports a recent plugin hook.
In repository status, `recent_plugin_agents` requires both a recent hook
for this profile and eligibility in this checkout. The same opt-in,
enablement and hook ownership checks apply during dispatch. Global status
reports profile activity only. Neither establishes that a particular session
was recorded. Checking status never refreshes the timestamp.
Older CLIs without this field still show their
health report but cannot establish plugin coverage from prose. Only project agents
count toward the checkout-specific enablement check.

Each built-in PluginHookPolicy supplies its capture switch and health
report. The CLI registers a flag using the agent name and reports the
selected modes in the plugin_capture field of status JSON.
Codex stores mode and a daily last-seen timestamp by resolved CODEX_HOME
in codex-plugin.json under its user config root. The switch serializes
mode changes and records plugin mode before removing user hooks. The
installer rechecks mode under its write lock. Project hooks remain in place.
Status, agent list and doctor distinguish selection from a recently seen
hook and flag explicit disablement or 14 days of inactivity. A CLI that
predates this preference can still install user hooks. They take precedence.

## Approval and lifecycle

Successful account verification clears previous login failures. A dismissed
browser prompt cannot establish success on its own. Device login must exit
successfully and the CLI must verify the account.

Login, logout and streaming require MCP form elicitation. The server accepts
only an affirmative reply to its outstanding request. Cancellation, timeout
or missing form support prevents the action. When the client advertises MCP URL elicitation,
the server sends a validated Entire approval link to the host URL prompt.
The short-lived user code in that URL must match the CLI challenge.
The link stays out of tool results. Clients without URL support can use
a local macOS browser. Only the CLI polls for tokens and saves credentials. A pending login is shared within the server and can be cancelled via logout.
The owning thread can reopen a validated challenge while the same CLI
process polls. The server never sends the URL in a tool result. Headless
file storage applies to this server after verification. Explicit remember-file
uses the CLI login flag --remember-file-store to save the preference only
after successful authentication. Revocation always needs a separate form.
Otherwise logout checks the active account again after confirmation.

Streaming uses a private input pipe to the same controller as the interactive
helper. A preview records the executable identity, CLI session, API origin,
visibility, account, stream version and effective redaction settings.
The host receives counts and scanner names. Full rules stay in memory for
comparison. After approval the controller repeats the checks before spawn.
The Codex helper is a supported machine consumer of the same
`redaction-config --json` plumbing schema used by entire-stream. This
hidden command is not a user-facing agent-help topic. Preserve the
`user_rules_checked`, scanners, warnings, PII, packs and rule fields when
changing that schema. Missing positive coverage or an error in the public
status response prevents attach. The helper checks for a stable 0.3.x extension release with a recorded commit
and the documented foreground Codex attach and redaction contract.
Review redaction, link format and upload behavior before expanding this range.
Help is a compatibility check, not cryptographic attestation. The exact
version remains part of the preview comparison before upload.

One server owns at most one foreground attach. A Node supervisor launches
the dispatcher in a private POSIX process group. If the server dies, the
supervisor observes IPC disconnection, sends SIGTERM and escalates to
SIGKILL after three seconds. The stop tool waits at most five seconds and
reports uncertain state after a forced stop. It publishes the validated
link and keeps the child handle. A stop, stdin closure or handled shutdown
signal interrupts that child through Entire's plugin dispatcher. The
server never reads a PID from a file. Simultaneous forced termination of server and supervisor can bypass cleanup.
Check remote state before retrying. The live list may still contain a
resumable session after local uploading ends.

## Immediate resume

The remote live list includes open sessions after attach exits. The MCP
server reports `localUploading` from its own uploader and `remoteOpen` from
this listing. The old `live` field aliases only the remote value. Only a
verified clean exit records a stop in server memory. A new attach to an
open session must match the previous workspace, thread, account, repository
and destination. The listing must identify the owner as the caller, match
the stream ID captured at attach and show no events after the stop.
If the initial lookup fails, the upload can still be stopped, but the
plugin refuses to resume an open record without a verified ID.
Clock skew or a late event can conservatively block resume. The plugin
rechecks the remote record and redaction settings around fresh consent.
The extension claims its per-session state lock before announcing the link
and resumes from its own acknowledgement cursor. No transcript is replayed
by the plugin. The standalone helper has no previous process to vouch for
a stopped uploader and continues to reject open sessions.

## Verification

The core CI job checks the marketplace, package paths, discovery, filtered
responses and stdio protocol with isolated fake executables. Go tests check
skill command examples against Cobra. A real Codex smoke test is separate
because it requires a logged-in client. In an isolated profile, install the plugin from
this marketplace and verify that `diagnostics` identifies the disposable checkout.

## Local Cloud recording receipt

The separate opt-in Cloud launcher stores a count-only receipt with checkout
and thread identity in a private user directory. The local MCP server validates
the owner, permissions, file types and exact identity before it returns counts
and the save time. It never opens the rollout, starts a Cloud task, imports
history or publishes a checkpoint as part of this check. An older receipt can
survive a watcher disconnect. Verify that the count advanced after a completed turn.

The v1 producer is the [companion CLI launcher](https://github.com/entireio/cli/blob/3d93db59df7d54f0fd4a0553a38e40a541638bfe/tools/codex-cloud/launcher.py)
in change cli/2067. The read-only contract is a private
`cloud-recordings/<UUID>/last.json` under the managed root. The launcher writes
`thread`, canonical `repo`, positive Unix seconds `saved`, positive `turns`,
and nonnegative counts `commands`, `patches`, `unavailable`. No argument or
path comes from the model. The reader ignores unknown fields and refuses
unsafe files. Plugin checks do not import Cloud history or bypass the CLI's
attachment confirmation. An absent companion is supported.

The companion resubscribes to the selected thread before reading missed turns.
A saved receipt can outlive the retry budget. The plugin never interprets
a receipt as proof of a current subscription or a commit inside the Cloud VM.
