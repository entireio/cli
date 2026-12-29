# Experimental Codex Cloud history import

This developer tool reads one selected Cloud thread after its turns complete. It requires a dedicated build of OpenAI Codex 0.179.0. The internal Rust client is unpublished and may change. Installing the Entire plugin alone does not install this reader, grant access, or run Cloud hooks. The reader uses the caller's existing Codex sign-in and network policy. No separate MCP connection is involved.

## Use the macOS Apple Silicon preview

This is a local developer build and run harness under `tools/`. It adds no command to the shipped Entire binary. There is no automatic download, update or public release. The private preview archive includes the prebuilt reader, converter, matching Entire CLI and a launcher. It needs macOS system Python 3.9+ and your signed-in Codex CLI. Verify the archive checksum against a trusted copy before extracting. The local build uses ad hoc signatures and has no Developer ID notarization. Install only a trusted build. The installer refuses to replace an existing bundle.

```sh
./EntireCloud/install
cloud="$HOME/.entire-codex-bin/cloud-v1/entire-cloud"
```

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

Capture runs only at the configured checkout root. New tasks must specify the configured environment. Resumes must match a previously saved shell recording for this checkout, environment and Cloud root. Other command shapes pass through without recording. The function does not edit startup files, enumerate account history, observe browser or TUI sessions, attach commits or upload recordings. Commands and output from anywhere in a matching thread can be saved. Redaction can miss sensitive data.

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

The watcher subscribes to native completion notifications before its first history read. It prints the private profile directory when ready. Each completed turn triggers a fresh read with a bounded retry for history lag. The previous rollout must be an exact prefix. Updates replace the file atomically. Press Ctrl+C to stop. Only attach after the watcher stops. A disconnect, unsupported turn status or history mismatch stops capture. Restart with `--previous "$profile"` to check continuity. This process does not auto-attach, push, or authorize access to any additional thread.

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

The core CI job runs the launcher unit tests. The Go suite covers conversion, the redaction pipeline and checkpoint metadata. Building the pinned Rust reader and running the live subscription test are manual checks requiring a disposable Codex source tree and an authorized Cloud thread. To verify, capture one synthetic thread, resume it with a shell check and an explicit patch, then compare a fresh history read with the watched profile using `--previous`. If a new turn keeps the snapshot unavailable beyond the bounded retry period, wait for completion and restart the watcher.

## Capture semantics

- The reader calls the native Cloud client's paginated turn and item methods before the CLI display filter. It issues no model request. Only pipe its unredacted stdout to the converter via the launcher. The launcher persists only the sanitized, image-filtered and redacted rollout.
- This is a partial history snapshot. Native item timestamps are used when present, with turn boundaries as fallback. Usage, hidden reasoning, images, unknown items and unsupported tool types are not reconstructed. For untyped items such as MCP calls, an `entire_cloud_unavailable` marker retains only the variant and turn. The client does not expose decoded arguments or results for these records. Missing command output and exit codes remain unknown.
- A command and its result share an item ID. Only completed native patches count for file attribution. Shell writes cannot be inferred. Paths must be portable and relative to the selected root after stripping its absolute prefix. A patch outside that root rejects the import. Relative paths are interpreted as repository-relative.
- The converter rejects malformed identities, duplicates, missing prompts, incomplete turns, unsafe paths and snapshots over 64 MiB. The reader caps combined pagination at 512 pages. No native API stability or complete audit coverage is assumed.
