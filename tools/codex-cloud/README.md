# Experimental Codex Cloud history import

This developer tool reads one selected Cloud thread after its turns complete. It requires a dedicated build of OpenAI Codex 0.179.0. The internal Rust client is unpublished and may change. Installing the Entire plugin alone does not install this reader, grant access, or run Cloud hooks. The reader uses the caller's existing Codex sign-in and network policy. No separate MCP connection is involved.

## When to use the companion

[Codex Cloud orchestration](https://learn.chatgpt.com/docs/hooks#hooks-with-cloud-orchestration)
does not run command hooks from plugins or project files. Its managed Global
MCP hooks are a separate workspace feature. Connecting Entire MCP or approving
hooks on your computer cannot enable those command hooks in a Cloud task.

In a test VM, Entire was enabled and five Git hooks were installed. Codex
listed seven project hooks as pending. After a file edit and commit,
`entire session current --json` found no matching session and the commit had
no `Entire-Checkpoint` trailer. A successful CLI login only verifies account
access. It cannot supply missing session events.

For a Cloud task, use the local companion below. Select the final thread and
matching checkout, then verify that the saved turn count increases after a
completed turn. A snapshot alone does not attach history to a commit. With
checkpoint forwarding enabled, review and bring the patch into the local
checkout before committing. The companion leaves existing VM commits alone.

## Optional Entire login inside a Cloud task

Reading a thread uses your local Codex sign-in. Only follow these steps if
you also need authenticated Entire CLI commands inside a private Cloud VM.

1. In the environment's [Network access settings](https://learn.chatgpt.com/docs/environments/cloud-environments#connect-to-services),
   keep restricted access and add the login and regional hosts under
   **Additional allowed domains**. Our US test used `auth.entire.io` and
   `us.auth.entire.io`. Use your own region's issuer if different.
   `install.entire.com` is for release downloads. Preserve the VM's HTTPS
   proxy settings. If the proxy returns 403, check workspace policy too.
2. Save and republish the environment. Start a fresh task. Keep credentials
   out of setup scripts and cached images.
3. In a private, disposable task without a keyring, run the following in
   the same shell. File storage writes credentials to disk. Approve the
   device code yourself in the browser and keep login output private.

```sh
export ENTIRE_TOKEN_STORE=file
entire login --device
entire auth status --json
```

In the US test we passed `--server https://us.auth.entire.io` to
`entire login --device`. A separate status process verified the account
and returned `logged_in: true`. The test discarded its isolated credential
directory afterward. Avoid `entire logout` for test cleanup because it can
revoke CLI logins on other machines.

## Use the macOS Apple Silicon preview

This is a local developer build and run harness under `tools/`. It adds no command to the shipped Entire binary. There is no automatic download, update or public release. The private preview archive includes the prebuilt reader, converter, matching Entire CLI and a launcher. It needs macOS system Python 3.9+ and your signed-in Codex CLI. Verify the archive checksum against a trusted copy before extracting. The local build uses ad hoc signatures and has no Developer ID notarization. Install only a trusted build. The installer refuses to replace an existing bundle.

```sh
./EntireCloud/install
cloud="$HOME/.entire-codex-bin/cloud-v1/entire-cloud"
```

### Browser handoff experiment

From a dedicated local checkout, set `environment` to the saved Codex Cloud environment ID and `cloud_root` to the absolute repository path in its VM. This command creates one new Cloud thread. It subscribes before printing a candidate conversation link. It never submits a prompt, opens a browser, scans other threads or reads browser cookies.

```sh
"$cloud" browser --env "$environment" --cloud-root "$cloud_root"
```

Open the printed link in the same signed-in account. Verify that the web client opens the intended Cloud thread before sending any work. The web route is experimental. It may not expose an empty Cloud thread in your client. If the link fails, stop with Ctrl+C. A failed handoff can leave an empty thread. Do not repeat the command to reconnect because each invocation creates another thread.

Keep the terminal running. The first completed turn creates the local snapshot. Each later completion refreshes it. Closing the browser does not stop the watcher. Ctrl+C stops it. After a disconnect the watcher automatically subscribes again to the same ID and reads history to recover missed turns. If retries are exhausted, restart manually. After at least one completed turn, resume local capture with the original link or UUID:

```sh
"$cloud" watch "$conversation_url" --cloud-root "$cloud_root"
```

Watch, sync and status accept a canonical lowercase UUID or a direct `https://chatgpt.com/local/<uuid>` or `https://chatgpt.com/c/<uuid>` address. Check the final address after navigation. If the browser creates a different thread, stop the original watcher and use the final URL with watch in a checkout matching the actual Cloud root. It parses the identifier locally and reads the thread through the signed-in Codex client. Never paste an authentication callback, share link or credentials. A valid URL shape alone cannot establish Cloud access or repository identity. Verify the target yourself. Work started independently in a browser is never automatically enrolled.

By default only a private snapshot is saved. The entire selected history can include commands and output outside the target repository, and redaction may miss sensitive data. The optional `--checkpoints` flag on a **new** browser command forwards newly completed patch history to local Entire hooks as described below. A later push may share this history. Automatic reconnection preserves the original checkpoint setting. A separately started watch command only refreshes snapshots.

### Opt in for one terminal

Use a dedicated checkout and saved Cloud environment. In Bash or Zsh at the checkout root, set `environment` to its saved configuration ID and `cloud_root` to the absolute repository path in the VM. Load the function only from a trusted installed preview. This replaces the current shell’s `codex` function until removed. Start a fresh shell if you already have one.

```sh
setup=$("$cloud" shell --env "$environment" --cloud-root "$cloud_root") && eval "$setup"
unset setup
type codex
codex exec --cloud --json --env "$environment" 'Run the unit tests.'
codex exec --cloud --json resume "$thread" 'Summarize the results.'
unset -f codex
```

Set `thread` from the first command’s `thread.started` event before resuming. Use the exact argument order shown. Each command accepts one prompt argument or `-` for stdin. With `--json` the function streams Codex events unchanged to stdout. Omitting `--json` prints just the final answer. The launcher writes diagnostics and recording counts to stderr. On an import failure after a completed task, check `status` and use `sync` with the printed thread ID. Repeating the original command would submit another task.

Capture runs only at the configured checkout root. New tasks must specify the configured environment. Resumes must match a previously saved shell recording for this checkout, environment and Cloud root. Other command shapes pass through without recording. The default function does not edit startup files, enumerate account history, observe browser or TUI sessions, attach commits or upload recordings. Commands and output from anywhere in a matching thread can be saved. Redaction can miss sensitive data.

### Interactive Cloud and local checkpoints

In a dedicated checkout, explicitly add `--tui` for interactive recording. Independently, add `--checkpoints` only if you want redacted thread history available to other people through Git checkpoints. Enable Entire and its Git hooks in the local repository first. Normal checkpoint upload settings apply on later pushes. Omit that flag for private local snapshots only. Enabling it cannot retroactively enroll a thread created without it.

```sh
setup=$("$cloud" shell --tui --checkpoints --env "$environment" --cloud-root "$cloud_root") && eval "$setup"
unset setup
codex --cloud --env "$environment"
# After exiting, use the printed thread UUID for a later interactive resume.
codex resume --cloud "$thread"
unset -f codex
```

These exact forms accept one optional positional prompt. For a new TUI, the dedicated client creates a thread in the specified saved environment using Codex prewarm, then opens the installed Codex TUI with that UUID. The create operation is separate from history reads, subscriptions and status. It can leave an empty Cloud thread if opening the TUI fails. Only the original thread is captured. Switching conversations inside the TUI or starting a browser session does not enroll another thread.

Exit normally after the last turn completes. The launcher reads the completed history on exit. Use `status` to verify counts. If the client exits unexpectedly, use `sync` with that UUID to recover a private snapshot. Sync does not forward checkpoint hooks. The launcher never submits a second prompt for recovery.

With checkpoint forwarding enabled, a new completed patch triggers the bundled Entire CLI's Codex session-start, user-prompt-submit and stop handlers locally. The last patch-bearing prompt represents the imported window. The transcript keeps all completed turns. This is a local bridge, not evidence of hosted hook delivery. Check `entire status` in the local checkout before committing. Review and bring the changes into that checkout yourself. Its existing Git hooks link a later matching local commit by path, so use a dedicated checkout and avoid unrelated changes to the same paths. No files are copied from Cloud. Remote commits already made in the VM are unaffected. Shell-only file writes do not trigger forwarding. Removing the function does not delete saved recordings or pending Entire session state.

### Run explicitly

From the corresponding local checkout, start a task with the absolute repository path **inside the Cloud machine**. Set `environment` to the saved Cloud environment identifier. Omit `--env` to let Codex select a project. The default Codex path is `/opt/homebrew/bin/codex`. Pass `--codex` with the trusted absolute binary path for other installations.

```sh
printf '%s\n' 'Inspect the tests in this repository.' | "$cloud" run --cloud-root /workspace/myrepo --env "$environment"
```

The launcher prints the thread UUID and automatically saves completed history. Use that UUID as `thread` below.

```sh
printf '%s\n' 'Summarize the test coverage.' | "$cloud" resume "$thread"
"$cloud" status "$thread"
```

For an existing thread, use `"$cloud" sync "$thread" --cloud-root /workspace/myrepo` to import, or `"$cloud" watch "$thread" --cloud-root /workspace/myrepo` to keep following completed turns in the foreground. Stop with Ctrl+C. Run and resume capture their own completed task. Other Cloud clients require a running watcher or a later sync. A lock prevents concurrent writers. History is private to the user under `~/.entire-codex-bin/cloud-recordings`. Use a dedicated thread since commands and outputs can include data from other repositories. Inspect the redacted history before sharing it. Redaction may miss secrets.

The optional [Codex plugin preview on cli/2058](https://github.com/entireio/cli/tree/302e7a31672c15d9b8ae598101ec187669783c14/plugins/entire-cli) can read the local receipt. Without that separate change use the launcher's status command. Use `"$cloud" attach "$thread"` interactively only after checking the target commit. The launcher never forces an attachment or pushes.

## Build on macOS or Linux

Use a disposable, trusted copy of [Codex rust-v0.179.0](https://github.com/openai/codex/releases/tag/rust-v0.179.0) with the Rust toolchain it specifies. Run these commands from the Entire CLI checkout. Set `CODEX_SOURCE` to the absolute path of the extracted Codex tree. The preparation script edits three Rust files in that copy. Keep the reader separate from your regular Codex installation.

```sh
bin="$(mktemp -d)"
python3 tools/codex-cloud/prepare.py "$CODEX_SOURCE"
(
  cd "$CODEX_SOURCE/codex-rs" || exit 1
  CARGO_PROFILE_DEV_DEBUG=0 CARGO_INCREMENTAL=0 cargo build -p codex-exec --bin codex-exec
) && cp "$CODEX_SOURCE/codex-rs/target/debug/codex-exec" "$bin/entire-cloud-reader"
mise exec -- go build -o "$bin/entire-cloud-import" ./tools/codex-cloud
mise exec -- go build -o "$bin/entire" ./cmd/entire
capture="$PWD/tools/codex-cloud/capture.py"
```

To assemble a local preview after building trusted binaries, run `python3 tools/codex-cloud/package.py "$bin" "$CODEX_SOURCE" EntireCloud.tar.gz`. The archive includes notices for the modified Codex client and the Entire license. Treat this as a local test build, pending release signing, dependency review and a stable upstream interface.

## Live capture

Start from a completed thread in the matching local repository. Run this command in another terminal before continuing the thread in Codex.

```sh
python3 "$capture" "$bin" "$thread" "$cloud_root" --follow
```

The watcher subscribes to native completion notifications before its first history read. It prints the private profile directory when ready. Each completed turn triggers a fresh read with a bounded retry for history lag. The previous rollout must be an exact prefix. Updates replace the file atomically. Press Ctrl+C to stop. Only attach after the watcher stops. On stream loss after startup, retry delays are 1, 2, 4, 8 and 16 seconds. A connection lasting at least a minute resets the budget. Each reconnect subscribes before checking history. Repeated failure, invalid notifications or a history mismatch stop capture. Restart with `--previous "$profile"` to check continuity. This process does not auto-attach, push, or authorize access to any additional thread.

## Capture and inspect

In the local repository corresponding to the Cloud task, set `thread` to its UUID and `cloud_root` to its absolute repository path on the Cloud machine. Select a dedicated thread. The entire supported history is imported, including commands and outputs from other directories in that thread. The root controls patch attribution only. The user is responsible for matching the Cloud task to the intended local repository and commit.

```sh
profile="$(python3 "$capture" "$bin" "$thread" "$cloud_root")" || exit 1
printf 'Private profile %s\n' "$profile"
CODEX_HOME="$profile" "$bin/entire" session attach "$thread" --agent codex </dev/null
```

The last command previews attachment and exits nonzero without confirmation. Review the redacted transcript and proposed commit before attaching interactively. Attachment may rewrite local history or queue the checkpoint for upload. Redaction can miss sensitive data. Keep the profile private and never use it to run Codex or replace your normal session store.

After resuming in Cloud, run capture again when all turns finish. Pass `--previous "$profile"` to verify that the previous rollout is an exact prefix before saving a separate temporary profile. Entire tracks checkpoint progress by line offset. Keep any profile referenced by local session state available for subsequent operations.

## Verification

The core CI job runs the launcher unit tests and a real CLI checkpoint test in an isolated repository. The latter starts with a dirty tracked file and checks that only the matching patch is linked. Cloud attribution uses the same completed-event and portable-path checks for attachment and Stop. Local Git status does not add files to a remote turn. The Go suite covers conversion, the redaction pipeline and checkpoint metadata. Building the pinned Rust reader and running the live subscription test are manual checks requiring a disposable Codex source tree and an authorized Cloud thread. To verify, capture one synthetic thread, resume it with a shell check and an explicit patch, then compare a fresh history read with the watched profile using `--previous`. If a new turn keeps the snapshot unavailable beyond the bounded retry period, wait for completion and restart the watcher.

## Capture semantics

- The reader calls the native Cloud client's paginated turn and item methods before the CLI display filter. It issues no model request. Only pipe its unredacted stdout to the converter via the launcher. The launcher persists only the sanitized, image-filtered and redacted rollout.
- This is a partial history snapshot. Native item timestamps are used when present, with turn boundaries as fallback. Usage, hidden reasoning, images, unknown items and unsupported tool types are not reconstructed. For untyped items such as MCP calls, an `entire_cloud_unavailable` marker retains only the variant and turn. The client does not expose decoded arguments or results for these records. Missing command output and exit codes remain unknown.
- A command and its result share an item ID. Only completed native patches count for file attribution. Shell writes cannot be inferred. Paths must be portable and relative to the selected root after stripping its absolute prefix. A patch outside that root rejects the import. Relative paths are interpreted as repository-relative.
- The converter rejects malformed identities, duplicates, missing prompts, incomplete turns, unsafe paths and snapshots over 64 MiB. The reader caps combined pagination at 512 pages. No native API stability or complete audit coverage is assumed.
