# Self-hosted project Agents

`entire project agent setup` and `serve` extend the existing project Agent group.
They do not change local `entire agent` integrations or restore legacy trail
runners. The backend continues to schedule Agents and validate results.

## Setup

Run setup as a project administrator, from a repository in the target project:

```sh
entire project agent setup --project et/acme --name review-laptop
# Or reuse an account:
entire project agent setup --project et/acme --service-account svc_<id>
```

Setup requires an existing Agent configured with `runs_on: self_hosted`. It
selects the project's active managed self-hosted Environment; it does not create
or reconfigure Agents. It asks for confirmation (use `--yes` in automation),
creates the named account or checks an existing account belongs to the project,
grants read access to the current repository, and binds the account to the
Environment. Existing repository grants are preserved, never downgraded.
`--json` emits project, account and Environment IDs; progress goes to stderr.

**The binding covers every Agent in the Environment**, limited by the account's
repository grants. There is no per-Agent authorization. Additional repositories
need their own grants. Use a different account per machine: the server identifies
claim ownership by service account, not process or machine.

Setup saves non-secret project ID/cell routing under the private Entire user
config root (`agent-serve/projects`). A repository-only service account cannot
resolve the project shell in Core, so serve reuses this operator-approved routing
without granting project read access. Run setup on the worker machine, or securely
provision this connection file alongside its secret in an unattended deployment.
Rerun setup if the project moves cells. If no connection is saved, serve attempts
normal discovery, which requires project inspection permission.

Setup deliberately does not mint, print or store a secret or replace your login.
Provision it through the existing `entire service-account secret create` command
and a secret manager, then supply it as `ENTIRE_TOKEN` for serve. Existing service
account JWTs also work. Secret exchange and refresh reuse the existing auth
client. Setup's account creation, grant and binding are separate operations: on
partial failure it prints the account ID for retry with `--service-account`;
there is no destructive rollback. Inspect grants after an ambiguous grant error.

## Foreground execution

Run on macOS or Linux with Git, `git-remote-entire` and `ENTIRE_TOKEN`.
Choose **one harness per worker**:

```sh
# Default: Claude Code. Requires Claude Code with --restricted.
entire project agent serve --project et/acme
entire project agent serve --project et/acme --harness claude --once

# Opt in to the public OpenAI Responses API. Supply OPENAI_API_KEY separately.
entire project agent serve --project et/acme --harness codex --once
```

A key in the environment does **not** enable a harness. With no `--harness`,
the worker only prepares Claude and only claims `claude` jobs. `--harness codex`
only prepares the API reviewer and only claims `codex` jobs. Other values are
rejected. Neither the queue nor a claim can switch the provider or credential.
There is no fallback between providers. Model credentials are excluded from the
worker's Git subprocesses. `--poll-interval` defaults to five seconds, minimum
one second. `--once` exits when no matching job exists, or after one job or
submission recovery.

The saved setup connection (or project resolver) chooses the project's API cell.
The worker walks all job pages, filters by project and selected harness (including
already claimed jobs), and claims by run ID. Claims refused with
404/409 are skipped for the remainder of that queue scan, including across pages.
`--once` exits if the scan has no remaining supported jobs. Continuous workers
start a new scan after processing a job or exhausting the queue, so a temporarily paused repository
can become eligible again. The same claim is retried after uncertain responses. Previously
claimed runs belonging to this account are recoverable from the server's job
list. Transient requests receive bounded retries. Continuous workers wait for
the poll interval and resume after transient polling or claim failures, without
skipping an uncertain claim. `--once` returns the error after bounded retries.
Authorization and claim identity mismatches stop the worker without publishing
against an unverified run. A matching run/project with a changed harness or
missing deadline is never executed: the worker saves and submits a failure, then
continues serving (`--once` returns the execution error). An uncertain terminal
submission stops with a retained payload.

Each run uses a private workspace under the user cache root. Git clones the
credential-free `entire://` URL with the service account, fetches any missing
pinned commits and computes the base/head diff. Git ignores global/system
configuration, templates and hooks; external diff/textconv are disabled.
Submodules are not initialized. A failed preparation prevents model execution.

### Claude Code (default)

Claude uses its local login or `ANTHROPIC_API_KEY`/`CLAUDE_CODE_OAUTH_TOKEN`.
The worker probes restricted-mode capabilities before polling. It checks out the
pinned head (symlinks as ordinary files), writes the diff outside the checkout,
and supplies the prompt on stdin. When the patch exceeds 8 MiB, Claude gets a
file summary instead and can read the checkout.

`agent/claudecode` restricts Claude to Read/Grep/Glob in the checkout and diff
directory, with strict empty MCP configuration, no hooks, no settings sources
(`--setting-sources ""`, including during the probe), and no session persistence.
No runner credentials or user auth helpers are imported. Installed executables,
absolute PATH directories and Claude's managed policy are operator-trusted.
Isolation relies on Claude's restricted-mode enforcement, not an OS sandbox.
The model may read repository instructions as untrusted content, not execute them.

### Codex (explicit API opt-in, patch only)

**Data and billing:** `--harness codex` authorizes sending the claim's prompt,
model, JSON Schema and the pinned patch to `https://api.openai.com/v1/responses`.
Use a dedicated `OPENAI_API_KEY` from a secret manager. This is separate API
billing, not a local Codex subscription. The claim must specify a model that
supports strict structured output; it cannot select a key or endpoint. No
`CODEX_API_KEY`, local Codex login, proxy environment or URL override is used.
Only enable this for projects whose review inputs may be sent to OpenAI.

The worker clones without checking out files and passes the patch in memory.
Empty, non-UTF-8, binary (including mixed text/binary), stat-only or oversized
(>8 MiB) patches fail the job. See the local worker error for the reason; the
worker never transcodes, truncates or substitutes a summary. There is no checkout
access for extra context.

`internal/responsesreview` makes one request with no tools (`tools: []`,
`tool_choice: none`), `store: false`, truncation disabled and a strict JSON
Schema. Each object in the claim schema must declare its properties, require
all of them and set `additionalProperties: false`. Incompatible claims fail;
the worker removes only the server’s root Draft 7 `$schema` declaration,
not any validation constraints. It refuses
redirects, tool calls, incomplete output and ambiguous results.

In-process secret screening rejects flagged inputs and results and fails closed
on scanner errors. If the worker reports `failed secret screening`, inspect the
patch, prompt and schema locally. High-entropy test keys or base64 fixtures may
trigger the scanners even if they are harmless. Standard `go.sum` and npm
integrity digests are exempt from the entropy check only. No raw matched values
are logged or published. Screening cannot guarantee the absence of secrets.

The worker never launches `codex exec`. Its read-only sandbox still permits
commands and out-of-tree reads. On codex-cli 0.132.0, disabling shell tools,
hooks, apps, plugins and web search still left `view_image` and `apply_patch`
available in a local mock request. Checking events after execution would be too
late. The API path has no command runner, hooks, MCP, settings, instruction-file
loading or tool dispatcher.

### Completion

Both harnesses use the claim schema. The server validates the result against
that schema and review-domain rules. The worker stops execution 30 seconds
before the server deadline, saves the completion payload with the selected
harness and claimed model, then submits it. Failures submit a generic error,
not provider diagnostics. Output is bounded to 8 MiB. Workspaces are removed
on normal return; abrupt termination may leave cache artifacts.

## Recovery and shutdown

A rooted, private `agent-serve` directory under the Entire user config root holds
one pending submission per identity/cell/project and a process lock. Writes are
atomic with mode 0600. Files contain review results, not runner credentials, and
must be treated as sensitive source-derived data. The lock prevents duplicate
local workers for the same identity/project. It cannot coordinate the same
account running on two different machines; provision separate accounts there.

Restarting serve replays the exact pending complete/fail payload before checking
harness availability or claiming another job, even after changing `--harness`.
Replay uses the service account only; it never invokes a reviewer. Successful
submissions remove the saved payload.
404/409 terminal refusals clear it and report that the run can no longer accept
it; other refusals (including 422 validation errors) retain it for inspection or
manual repair. Submission failures print the exact pending-file path without
printing its contents. For 422, stop the worker, inspect that JSON file, and
correct `body.result` (for a completion) according to the API validation error;
keep `run_id` and `action` unchanged. Restart serve to replay the corrected body
before taking new work. Restarting without correcting it cannot fix validation
errors. Once the run expires, its terminal 409 clears the pending file on replay.
Never delete a pending file merely to retry a transient failure: that loses the
saved result and can cause the claimed review to execute again.

Ctrl-C/SIGTERM cancel execution and subprocess groups, then allow up to 15 seconds
to report failure with a fresh context. An interrupted submission remains saved.
An abrupt kill before a submission exists can require re-executing the claimed
review; the protocol does not promise exactly-once model execution.

## Verification

Tests use fake API servers, model transports and subprocesses: operator opt-in,
harness mismatches, patch-only reviews, pagination, claim conflicts,
claimed-job recovery, bounded retry with identical payloads, deadlines, save
failure, submission retention, clone/checkout/diff failure, output bounds,
credential filtering and cancellation. No paid model calls or live setup are
part of these tests.
