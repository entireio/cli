# Git and subprocess safety

Git API contracts, index-write hazards, executable resolution, and platform-specific subprocess rules.

Repository paths in code spans are relative to the repository root unless stated otherwise.

### Git Operations

We use github.com/go-git/go-git for most git operations, but with important exceptions:

#### Opening Repositories - Always Use `gitrepo`

**Never call `git.Open`, `git.PlainOpen`, or `git.PlainOpenWithOptions` directly.
`cmd/entire/cli/gitrepo` is the single source of truth for opening a
repository.** Use `gitrepo.OpenCurrent(ctx)` for the current worktree or
`gitrepo.OpenPath(root)` for a specific worktree root. Both funnel through
`openPathWithAlternates`, which is the only place that opens a `*git.Repository`.

Routing every open through `gitrepo` guarantees two behaviours no ad-hoc
`git.PlainOpen` call gets right:

- **Object alternates** are rewritten to absolute paths so shared clones resolve
  their objects (`PlainOpen` cannot follow relative/absolute alternates).
- **Reftable repositories** are detected and opened through the git-CLI-backed
  reference storer (`reftableStorer`). A direct `git.PlainOpen` on a reftable
  repo fails outright with `unknown extension: refstorage`, because go-git's
  filesystem storer cannot read the reftable backend. The reftable storer also
  re-approves the `objectformat` (sha1/sha256) and `worktreeconfig` extensions
  that go-git verifies at open time.

If a code path opens a repo with a bare go-git call, it silently breaks on
reftable and sha256 repositories. Reviewers should flag any new
`git.PlainOpen*`/`git.Open` outside `gitrepo`.

**`OpenCurrent` fails rather than opening the current directory.** It used to
fall back to `OpenPath(".")` when `paths.WorktreeRoot` could not resolve, and
"." is a *different repository* whenever git and the process's directory
disagree — which is precisely what the cases that break the resolution look
like. Git exports `GIT_DIR`/`GIT_WORK_TREE` to the hooks it runs and
`WorktreeRoot` honours them, while `OpenPath(".")` cannot see them, so a hook
running for repo A opened repo B; and go-git applies neither git's
`safe.directory` ownership check nor its `.git` parse, so the fallback opened
repositories the user's own git refuses. Anything that writes must stop
instead — that is what "we could not find out which repository this is" means.
Key files: `gitrepo/repository.go` (open entry points) and
`gitrepo/reftable.go` (`reftableStorer`).

#### Local ref and commit reads

HEAD checkpoint messages and metadata tracking-tip checks use go-git for files-backed worktrees without explicit Git store selectors. Pre-push tracking-ref detection stays native: go-git enumerates every ref before a prefix filter can apply, which is tens of times slower with many loose refs, and one empty loose ref file aborts that enumeration. Open through `gitrepo` and close each owned repository/iterator. Root discovery still uses native Git. Detect reftable before opening its CLI-backed storer and keep these reads as single native commands, rather than expanding one read into multiple adapter subprocesses. Git exports `GIT_DIR` to hooks in linked worktrees; when it names the discovered Git directory (compared by file identity), the reads stay on go-git. A `GIT_DIR` naming any other directory, or any other selector including `GIT_WORK_TREE`, keeps native reads.

`gitrepo.CommitAtReference` reads an exact ref, resolves symbolic refs, and peels nested annotated tags to a commit. It does not parse revision expressions. Missing refs, missing objects, non-commit targets, and context errors are distinct errors; the existing best-effort consumers decide when to treat them as absence.

Keep the native compatibility paths: explicit repository/object-store selectors and reftable storage (`gitrepo.ReadsNeedNativeGit`), repositories the worktree opener cannot handle (including bare repositories), and HEAD/commit reads requiring replace-ref interpretation or promisor-object backfill. Do not replace these with a guessed CWD repository. No migrated read uses status, refreshes the index, or mutates worktree files.

`gitrepo.ReadsNeedNativeGit` gates ref and object reads only. It ignores `GIT_INDEX_FILE`, attributes, and pathspec variables, so a caller that reads any of those must not use it; `read_guard_test.go` lists the approved callers. Its selector list comes from `gitrepo.NativeReadSelectorEnvVars`, which `EnvWithoutRepoOverrides` shares and test isolation is checked against. `ENTIRE_NATIVE_GIT_READS=1` forces every gated read onto native Git, for working around a go-git problem in the field without a release. A go-git failure that falls back to native is logged at debug level.

Both HEAD-message paths return the stored message bytes; the native path trims the terminator `git log --format=%B` appends. They still differ for a commit whose `encoding` header is not UTF-8: `git log` transcodes it and go-git returns raw bytes, so a trailer in such a message is found only natively. This fails closed. The replace-ref probe in `CommitAtReference` costs one `packed-refs` scan per peel step even though replace refs are almost always absent; checking for them once becomes cheap with a prefix iterator and is deferred with the tracking-ref revisit.

#### Reading Worktree Status - Always Use `gitrepo.Status`

**Never call go-git's `worktree.Status()` directly.** Use
`gitrepo.Status(ctx, repo)`; a `forbidigo` rule in `.golangci.yaml` enforces
this, and `gitrepo/status.go` is the only sanctioned call site.

`Worktree.Status()` walks the worktree, so its cost scales with working-set size
rather than with the size of the change being inspected, which makes it the most
expensive git read on the hook paths. Avoid calling it more than once per hook.
Do not memoize it either: a context-scoped cache was tried and removed, because
the write-free window it required cost more to maintain than the walk saved (see
`git log` on `gitrepo/status.go` for the measurements). The turn-start hook
walks once, in `CapturePrePromptState`.

Agent-hook capture paths must use `gitrepo.StatusWithBudget` instead: it bounds
the walk with a wall-clock budget (`gitrepo.StatusWalkBudget`) because go-git's walk is
not context-cancellable and a pathological worktree (e.g. a stray `git init` in
`$HOME`) otherwise leaves the hook process grinding for hours after the agent's
own hook timeout fires. On breach it returns an error wrapping
`gitrepo.ErrStatusBudgetExceeded` — hook callers warn and continue with
transcript-derived data (capture is fail-open; new-file detection is skipped for
the turn via the pre-prompt/pre-task `UntrackedScanSkipped` marker) — and a
process-local latch makes every later `StatusWithBudget` call in the same hook
process fail fast rather than re-entering the walk. The first-checkpoint
`git status` subprocess in the checkpoint store is bounded by the same
`StatusWalkBudget` (a killed child, not an abandoned goroutine) and reports the
same sentinel; the lifecycle handlers warn-and-skip the checkpoint on it. Turn
end persists whether the turn degraded (`SessionState.CaptureDegradedAt` — set
when a status scan fails or breaches its budget, cleared by the next healthy turn) so `entire status` surfaces the
degradation instead of it living only in `.entire/logs`. Paths
where a user is actively waiting on a command (review, and `session adopt`
via `detectFileChangesUnbounded`) keep the unbounded
`gitrepo.Status`.

#### `git status` Is a Write - Always Pass `--no-optional-locks`

**Every `git status` Entire runs must pass `--no-optional-locks`.** A guard test
(`TestGitStatusCallSitesPassNoOptionalLocks` in `cmd/entire/cli/gitrepo/`) fails the build on
any call site that omits it.

`git status` is not a read. It refreshes the index's stat cache and, whenever any
entry is stale, writes the result back: `builtin/commit.c` takes
`.git/index.lock` for the duration of the *whole worktree walk*, then renames a
fresh index over `.git/index` (`tempfile.c`, `rename(2)`). The gate is
`use_optional_locks()`, and `--no-optional-locks` is literally `setenv(
GIT_OPTIONAL_LOCKS, "0")` — so the flag also propagates to child git processes,
and `GIT_OPTIONAL_LOCKS=0` in the environment is an equivalent user-side
mitigation. Output is byte-identical either way. The write fires on
mtime-moved-but-content-identical files — the ordinary aftermath of an agent
turn, a formatter, or an editor save — not on content edits.

**The flag does not disable the equivalent refresh in worktree-comparing `git
diff`.** `builtin/diff.c`'s `refresh_index_quietly()` does not consult
`use_optional_locks()`: measured on Git 2.50.1, both `git diff <tree> --
<paths>` and `git --no-optional-locks diff <tree> -- <paths>` rewrote a
stat-stale index. `git diff --cached` and a two-tree diff do not read the
worktree and are unaffected. Hook code needing exact clean-filtered content
uses `git hash-object`; `git diff-index` is also non-refreshing but can report a
stat-dirty, content-identical file as changed. The source guard
`TestGitWorktreeDiffCallSitesDoNotRefreshTheIndex` prevents the unsafe form from
being introduced on the hook path.

That refresh is git working as designed, and running `git status` is not itself
a mistake. The reason we always drop the write is that **Entire never benefits
from it**: every call site reads the porcelain output once and discards it, so
the stat-cache update is a cost with no return.

Three consequences, all observed in the field (issue #2111):

- **A repo-deleting commit.** The rename replaces `.git/index` with a new inode.
  On a filesystem where rename-over-existing is not atomic against a concurrent
  lookup — Docker Desktop / virtiofs bind mounts, measured at 9.9% of opens
  during continuous replacement versus 0 on ext4 — a concurrent reader gets
  ENOENT. Git silently treats ENOENT on the index, **and only ENOENT**, as an
  *empty* index (every other errno calls `die_errno`), so a `git commit` landing
  in that window records the empty tree with exit code 0 and no warning: a commit
  that deletes every tracked file. Recovery is `git reset --mixed HEAD~1`.
- **The user's own `git add` failing** with `Unable to create '.git/index.lock':
  File exists` while Entire holds the lock across its walk.
- **A permanently stale `index.lock`** when a budget (`StatusWalkBudget`)
  SIGKILLs the child mid-walk, breaking every later `git add`/`git commit` until
  someone removes the file by hand.

**Passing the flag does not make the hazard go away, and must not be described
as if it did.** On an affected filesystem *any* concurrent `git status` opens the
same window: the user's own, another tool's, a file watcher's — and in
particular **N agents working the same repo**, each running its own hooks, which
is precisely the workflow Entire encourages. Our share is the one write that is
both unnecessary and asynchronous to the human's terminal, so it is the one that
can land between someone's `git add` and their `git commit`. For the writers we
do not control, the mitigation is `GIT_OPTIONAL_LOCKS=0` in the environment
(devcontainers: `containerEnv`), which covers every git process in the session.

This exact producer was diagnosed once before (ENT-242, Feb 2026) and lost: the
fix was closed unmerged on the premise that `git status --porcelain -z` "reads
without rewriting", which is false, and it would have grown the number of
index-rewriting call sites from one to eleven. That is why the guard test exists
rather than a comment.

#### `git fetch` Writes FETCH_HEAD - Always Pass `--no-write-fetch-head`

**Every `git fetch` Entire runs must pass `--no-write-fetch-head`.** `remote.Fetch`
adds it; hand-built fetches put it on the same line as `"fetch"`. The guard
`TestGitFetchCallSitesDoNotWriteFetchHead` in `cmd/entire/cli/gitrepo/` fails the
build on a call site without it, outside a short allowlist with reasons.

`git pull` runs its own fetch, then reads `.git/FETCH_HEAD` to find what to merge
or rebase onto. Entire fetches concurrently, from hooks and from programs that
poll `entire checkpoint explain`. A fetch landing between those two steps
replaces the file, so the user's pull fails with "no such ref was fetched",
"Cannot rebase onto multiple branches", or "refusing to merge unrelated
histories" (it tried to merge the checkpoint branch). Issue #3399 measured 143
of 200 pulls failing against a loop of checkpoint fetches, and none with the
flag. Entire reads fetched objects through the refspec's destination ref, never
through FETCH_HEAD. The flag needs Git 2.29, the minimum the README and
installation docs state; don't add a version fallback.

The one exception fetches into Entire's own plugin index clone, where the
following `reset --hard FETCH_HEAD` needs the file.

#### Checkpoint Token - Scope It to the Target Host

Run git commands that contact a checkpoint remote through `runCommand` in `checkpoint/remote/git.go` (`Fetch`, `PushWithOptions`, `LsRemoteInDir`). It supplies `ENTIRE_CHECKPOINT_TOKEN` through `git -c credential.<origin>.helper=...`, where the origin is the scheme, host and port of the target. The helper text names the variable, so the token is not in the arguments. `GIT_CONFIG_COUNT` entries would not do: a hook inherits the `-c` options of the user's `git push` in `GIT_CONFIG_PARAMETERS`, which git applies after them. Git asks a credential helper per host, and again after a redirect. Never pass credentials in `http.extraHeader`: git keeps it after a redirect, and child git processes inherit it, for example submodule fetches.

- A remote name is scoped to the URLs git contacts for it, after `insteadOf`: the fetch URL, or for a push every push URL. A URL target is scoped to itself, so an `insteadOf` rewrite to another host gets no token. Without an HTTPS URL nothing is added. A host with characters other than those of a host name or IP address gets no token: git splits `-c` at the first `=`, so such a host could set another config key, including a helper that git runs.
- An SSH push URL is rewritten to HTTPS only when the fetch URL is SSH too. Otherwise it stays on SSH, and only HTTPS push URLs get the token. A remote name is kept, and its URLs are rewritten with `insteadOf` entries, so git still updates its tracking refs. An `insteadOf` rule that already names the complete SSH URL wins over the rewrite.
- Git sends the token only when the server answers with a 401 and a `WWW-Authenticate` challenge.
- The token wins over credentials in a URL, whether configured or added by `insteadOf`. They are removed with a `url.<clean>.insteadOf` entry for the complete configured URL, passed through `GIT_CONFIG_*` because it can contain them (git 2.31 or later). Two cases keep the URL's credentials: an `insteadOf` rule that already names the complete URL, and `pushInsteadOf` applied to a URL target.
- A matching `.netrc` entry that the server accepts or a configured `Authorization` header (`actions/checkout` sets one unless `persist-credentials` is `false`) wins over the token. The error for a refused login mentions both. Other credential helpers are cleared for the origin, so none stores the token.
- `Fetch` and pushes pass `--recurse-submodules=no`. Fetches of a branch the user will check out set `FetchOptions.RecurseSubmodules`, because a checkout with `submodule.recurse=true` needs the submodule commits.

#### Git Subprocesses in Hooks - Keep the Commit Index

Git subprocesses that target a repository independently of the current hook must
set `cmd.Env = gitrepo.EnvWithoutRepoOverrides()` (`gitrepo/env.go`). Setting
`cmd.Dir` or `-C` alone does not override inherited repository selectors.

Queries inspecting the commit Git is preparing must retain the hook environment,
including `GIT_INDEX_FILE`: `git commit -a` and path-limited commits supply a
temporary index that can differ from the worktree's ordinary index. Read staged
paths and their blob IDs together from that commit index (`getStagedChanges`),
never paths from one index and blobs from go-git's `Storer.Index()`. A query
that compares per-path state must pass `--no-renames`: rename detection, which
follows the user's `diff.renames`, reports only a rename's destination and hides
the staged deletion of its source.

Hook queries reading only the hook's own refs or reflog may strip selectors and
resolve from `paths.WorktreeRoot`. User-invoked commands acting on the current
repository also honor the user's repository selectors.

One agent-hook exception drops inherited selectors from the whole process:
when the hook's directory is a bare repository (`dropSelectorsInBareRepository`):
git, asked without them, says so, or refuses it as one under
`safe.bareRepository=explicit` ("cannot use bare repository", read in C
messages). The one exception: when git refuses the directory without them
under the explicit policy but accepts it as bare with them (`GIT_DIR` alone
naming it), they are kept.
Selectors can otherwise make git report a bare-clone root as a work tree, and
the hook would write `.entire` there. Selectors in any other directory are
honored.

#### go-git v5 Bugs - Use CLI Instead

**Do NOT use go-git v5 for `checkout` or `reset --hard` operations.**

go-git v5 has a bug where `worktree.Reset()` with `git.HardReset` and `worktree.Checkout()` incorrectly delete untracked directories even when they're listed in `.gitignore`. This would destroy `.entire/` and `.worktrees/` directories.

Use the git CLI instead:

```go
// WRONG - go-git deletes ignored directories
worktree.Reset(&git.ResetOptions{
    Commit: hash,
    Mode:   git.HardReset,
})

// CORRECT - use git CLI
cmd := exec.CommandContext(ctx, "git", "reset", "--hard", hash.String())
```

See `CheckoutBranch()` in `git_operations.go` for an example.

#### Branch-name validation

`cli.ValidateBranchName` uses go-git's `plumbing.ValidateBranchName` for literal names without a subprocess. Do not substitute `ReferenceName.Validate`: branch creation also rejects the shorthand `HEAD` and a leading `-`.

Names containing `@{` retain native `git check-ref-format --branch` interpretation, including repository-dependent checkout history such as `@{-1}`. Validation does not expand the string returned to callers, check that a branch exists, or make checkout safe from pathspec fallback; `CheckoutBranch` must still pass the trailing `--`. Cancellation and deadline expiry are returned as wrapped context errors, not invalid-name errors. Check context state both before validation and after native interpretation, since a killed subprocess can otherwise hide the context cause behind its exit error.

#### Repo Root vs Current Working Directory

**Always use repo root (not `os.Getwd()`) when working with git-relative paths.**

Git commands like `git status` and `worktree.Status()` return paths relative to the **repository root**, not the current working directory. When an agent runs from a subdirectory (e.g., `/repo/frontend`), using `os.Getwd()` to construct absolute paths will produce incorrect results for files in sibling directories.

```go
// WRONG - breaks when running from subdirectory
cwd, _ := os.Getwd()  // e.g., /repo/frontend
absPath := filepath.Join(cwd, file)  // file="api/src/types.ts" → /repo/frontend/api/src/types.ts (WRONG)

// CORRECT - use repo root
repoRoot, _ := paths.WorktreeRoot()
absPath := filepath.Join(repoRoot, file)  // → /repo/api/src/types.ts (CORRECT)
```

This also affects path filtering. The `paths.ToRelativePath()` function rejects paths starting with `..`, so computing relative paths from cwd instead of repo root will filter out files in sibling directories:

```go
// WRONG - filters out sibling directory files
cwd, _ := os.Getwd()  // /repo/frontend
relPath := paths.ToRelativePath("/repo/api/file.ts", cwd)  // returns "" (filtered out as "../api/file.ts")

// CORRECT - keeps all repo files
repoRoot, _ := paths.WorktreeRoot()
relPath := paths.ToRelativePath("/repo/api/file.ts", repoRoot)  // returns "api/file.ts"
```

**When to use `os.Getwd()`:** Only when you actually need the current directory (e.g., finding agent session directories that are cwd-relative).

**When to use repo root:** Any time you're working with paths from git status, git diff, or any git-relative file list.

Test case in `state_test.go`: `TestFilterAndNormalizePaths_SiblingDirectories` documents this bug pattern.

#### Executable Resolution - Absolute Paths Only

Two rules, each with exactly one implementation, because Go's own protections
do not reach far enough on their own.

**Every `$PATH` scanner goes through `execx.PathScanDirs()`** (`execx/pathscan.go`),
which returns only absolute entries. `exec.LookPath` reports `ErrDot` for a
match found through a "." entry and `exec.Command` re-checks a separator-free
`Path`, but neither protection reaches a scanner that resolves by
`filepath.Glob`: a globbed match never passes through `LookPath`, and it arrives
with separators in it. The external-agent scanner
(`agent/external/discovery.go`) is exactly that shape and *executes* what it
finds, so a relative entry would make a file committed to the caller's
repository a binary Entire runs. `findInaccessiblePlugin` (`plugin.go`) carries
the same rule; they are one helper because two copies is how they drifted.

**`external.Agent.run` refuses a non-absolute `binaryPath` before spawning.**
`run` sets `cmd.Dir` to the worktree root and `os/exec` resolves a relative
`Path` against `Dir`, so the file `registerExternalAgent` statted is not
necessarily the file that executes. The check lives at the exec, not at the
caller, so it also covers the exported `New`.

**A per-user directory override must be absolute**, and there is one
implementation of that rule: `userdirs.RequireAbsoluteOverride`. A relative
value resolves against the working directory, so the same environment names a
different directory in every process — usually one inside whatever repository
the command ran from. For Entire's own directories it covers all three trees an
override can redirect: `pluginParentDir` (`ENTIRE_PLUGIN_DIR`, `XDG_DATA_HOME`,
`LOCALAPPDATA` — a tree whose `bin` subdirectory `main.go` prepends to `$PATH`),
and the config and cache directories (`ENTIRE_CONFIG_DIR`, `XDG_CACHE_HOME`),
which hold the login tokens and the discovery caches. Leaving it to `osroot`
(which refuses a relative root open) and to `main.go`'s `PATH` restore was not
wrong, but each backstop answers a question of its own, two layers from where
this one is decided.

The same rule reaches the agents' own relocation variables through
`agent.ResolveHome` (`CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `COPILOT_HOME`,
`FACTORY_HOME_OVERRIDE`, `GEMINI_HOME`, `PI_CODING_AGENT_DIR`, `PI_CODING_AGENT_SESSION_DIR`),
for a different reason: nothing of Entire's is protected there, but Entire has
to agree with where the agent wrote, and a relative value resolves against the
repo root inside a hook and against the user's cwd in `session resume`. The
list is static and `ResolveHome` refuses a name missing from it, so the test
harnesses that scrub it through `agent.RelocationEnvVars()` cannot fall behind
an agent that starts honoring a new one. Several callers fail open on a refused
value, so `entire status` names each one (`agent.RefusedRelocationEnvVars`).

Rejecting beats falling through to the platform default: for the config
directory that default is the developer's REAL `~/.config/entire`, so quietly
substituting it for a test harness's mistyped override is worse than an error.
`userdirs.Config()`/`Cache()` cannot report — too many callers only want the
string — so **every consumer that turns one into I/O checks, and there are
four**: `userdirs`' own roots, `contexts`, `discovery`, and the token store.
The first three used to launder a relative directory through `filepath.Abs`,
which produced a plausible-looking absolute path out of the exact mistake being
guarded against. Do not reintroduce it.

Two rules about *where* the check goes, both learned by getting them wrong:

- **Who checks is enforced, not enumerated.** `TestUserDirConsumersAreAudited`
  requires every caller of `Config()`/`Cache()` to appear in a ledger with the
  reason it is safe. Two successive doc comments tried to list the consumers
  instead and both were wrong within a commit or two: the token store slipped
  past the first (bearer tokens at `./<value>/tokens.json`) and `plugin_index`
  past the second (an index clone and its lock file in the working directory).
  Converting a caller to `ConfigDirChecked`/`CacheDirChecked` removes it from
  the ledger, since it is then safe by construction; the list is meant to
  shrink.

- **It must precede every `MkdirAll`, not merely every root open.** Checking at
  the root is checking at the READ, and `contexts.FilePath` and
  `withCacheFileLock` run several steps earlier: they created `./<value>` and
  dropped a `.lock` inside it on the way to reporting the refusal, which is the
  mistake itself. `resolveUserRoot` already had this right; the other two did
  not.
- **A root whose base is DERIVED cannot enforce this, so its owner must check
  for itself.** The token store is the fourth consumer, and it does open a root
  — the claim that it had none was wrong. `fileStore.dir` anchors on
  `filepath.Dir` of its own path, one of the two places the root-base rule
  permits a derived base (`ENTIRE_TOKEN_STORE_PATH` names a file the caller
  chose), and gets there through `filepath.Abs`. That `Abs` is precisely why the
  root can never refuse a relative config dir: it launders `./relative-config`
  into a plausible absolute path *before* the root exists, which is the same
  laundering removed from `contexts` and `discovery`. So the store calls
  `userdirs.ConfigDirChecked` and carries the error on `fileStore.pathErr`,
  reported by `dir` and `ensureDir` ahead of any filesystem access — verified
  through `Get`/`Set`/`Delete`, not just the resolver. Left out, it put bearer
  tokens at `./<value>/tokens.json`. An explicit `ENTIRE_TOKEN_STORE_PATH` is
  deliberately still exempt: the user named that file.

- **Only a USER-supplied override is refused; Entire's own fallback is
  absolutized.** `userdirs.ownFallbackDir` resolves the home-relative default
  that `configDir`/`cacheDir` produce when `os.UserHomeDir` fails, because by
  the time a consumer sees a plain string it can no longer tell a value the user
  set from one Entire made up — and refusing both was a regression: on a machine
  with no resolvable home (no `HOME`, an odd container, a service account) every
  command touching a saved login or a discovery cache began failing with advice
  about a variable the user had never set. There is nothing for them to fix
  there, and a cwd-relative directory that works beats a hard failure, so the
  distinction is drawn in the one place that still has the information.

#### Invoking Commands on Windows - Never Put a Dynamic Value on a cmd.exe Line

**When Entire performs the exec itself, do not go through `cmd.exe`.** Pass the
program and its arguments as separate argv elements (`exec.Command(prog, arg)`),
or call the Win32 API directly.

cmd.exe treats `&`, `|`, `<`, `>` as command separators/redirections and expands
`%VAR%`, and **Go's argv escaping will not protect you**: `syscall.EscapeArg`
only quotes an argument containing a space, tab, quote, or backslash. A URL,
a percent-encoded path, or any `&`-bearing string therefore reaches cmd.exe bare
and is silently cut at the first metacharacter. That is exactly how
`entire login` shipped a Windows build that opened
`…/authorize?client_id=entire-cli` and got rejected for a missing
`redirect_uri` — the `cmd /c start "" <url>` launcher lost everything from the
first `&` on, and because the truncation happened inside the released child, the
CLI saw a successful launch and printed no fallback URL.

Escaping is the right tool in exactly one situation: **a third party owns the
exec.** When Entire writes a command into an agent's config file (Cursor/Codex
`hooks.json`) and that agent runs it through cmd.exe, there is no shell to
avoid — use `agent.escapeWindowsCMD`. Reviewers should flag any new
`exec.Command("cmd", …)` / `"cmd.exe"` call site that interpolates a
non-constant value.

Key files: `cmd/entire/cli/browser_open_windows.go` (ShellExecute, the
avoid-the-shell side) and `cmd/entire/cli/agent/hook_command.go`
(`escapeWindowsCMD`, the third-party-exec side). Each doc comment points at the
other.

#### Hook Commands Resolve Programs from PATH, Not the Working Directory

cmd.exe looks for a bare program name in its current directory before PATH unless the environment variable `NoDefaultCurrentDirectoryInExePath` is set (see `NeedCurrentDirectoryForExePathW`). Agents run Entire's hooks with the repository root as the working directory, so without that variable an `entire.cmd`, `entire.bat`, `entire.exe` or `where.exe` committed at a repository root would run in place of the installed CLI on every hook.

- Every Windows hook wrapper in `agent/hook_command.go` starts its cmd.exe body with `set NoDefaultCurrentDirectoryInExePath=1& `, so `where.exe` and `entire` resolve from PATH. The `entire` it starts inherits the variable.
- The nested form's leading `cmd.exe` is the line's first program, so the agent's hook shell resolves it before that `set` runs (see below). Which launcher each agent gets depends on its hook shell. Factory Droid hands the whole line to cmd.exe, which expands `%SystemRoot%`, so it gets `%SystemRoot%\System32\cmd.exe`. Cursor and Codex get a bare `cmd.exe`, because their hook shell is or may be PowerShell, which does not expand `%SystemRoot%` and never runs a program from the current directory. Cursor runs hook commands through PowerShell on Windows: the desktop app per https://cursor.com/docs/hooks ("Command-Based Hooks"), the CLI as `powershell.exe -NonInteractive -File <temp>.ps1` (observed with Cursor CLI 2026.11.11). Codex runs them in the session's shell (`hooks/src/engine/command_runner.rs` and `core/src/shell.rs` in openai/codex): `powershell -NoProfile -Command <line>` for the default PowerShell user, `cmd.exe /c "<line>"` for a cmd.exe user, `%COMSPEC% /C "<line>"` when no shell was detected, and a POSIX sh when the session runs under one.
- `where.exe` searches its working directory for its argument whatever the variable says, so the guard runs it from `%SystemRoot%` (`pushd %SystemRoot%& where.exe entire …`) and both branches start with `popd& `. A repository `entire.*` therefore cannot make the check report a CLI that `entire` then fails to find on PATH: with the CLI missing, the hook still skips silently or prints its warning and exits 0. `$PATH:entire` would restrict `where` too, but PowerShell expands it inside the Codex form's quoted block.
- Antigravity's title command lives in agy's global settings, so it runs in every folder agy opens, including repositories where Entire was never enabled. On Windows `titleTeeCommand` starts it with the same `set NoDefaultCurrentDirectoryInExePath=1& ` prefix, and `InstallTitleTee` rewrites a tee an earlier version wrote without it, keeping any wrapped original byte for byte. The tee runs the user's own wrapped title command with the system cmd.exe by full path (`agent.SystemCmdExe`) and the variable set, so the programs that command names resolve from PATH too; this is the one way it runs differently from agy.
- The sh probe behind `agent.UseWindowsProductionHooks` (run by `entire enable`, the Codex hook check and Codex review setup) starts the system cmd.exe by full path, from the temp directory, with the variable set. `os/exec` checks the working directory before PATH on Windows and fails a match there with `ErrDot`, so a bare `cmd.exe` name would let a repository file fail the probe and choose the wrapper form.
- OpenCode's plugin (`.opencode/plugin/entire.ts`, from `opencode/entire_plugin.ts`) and Pi's extension (`.pi/extensions/entire/index.ts`, from `pi/entire_extension.ts`) start their hooks themselves, as `sh -c '…'` through `node:child_process`, so no agent hook shell is involved. Node (libuv's `search_path` in `src/win/process.c`, trying `.com` then `.exe`) and Bun (`which_for_spawn` in `src/which/lib.rs`, trying `.exe`, `.cmd` and `.bat` in each directory, then `.com` in a second pass over PATH) both look for a bare program name in the child's working directory before PATH unless `NoDefaultCurrentDirectoryInExePath` is set in the agent's own environment. OpenCode's hooks start in the session directory and Pi's in Pi's own working directory, the repository, so an `sh.exe` or `sh.com` at a repository root would run in place of the shell. On Windows both files therefore resolve `sh` themselves, once per process: they walk PATH, skip empty entries, relative entries and drive-relative ones (`\bin`), try the extensions of the runtime they run under in its order, and start the first match by full path. With no `sh` on PATH the hook starts nothing and the agent carries on, as it did when starting a missing `sh` failed. The `sh` gets `NoDefaultCurrentDirectoryInExePath=1` in its environment, so the `entire` it starts inherits the variable as it does from the cmd.exe wrappers; the agent's own environment is left unchanged. Both runtimes matter for both files: OpenCode runs plugins under Bun and OpenCode Desktop's sidecar under Node, and Pi runs under Node when installed from npm and under Bun as its compiled Windows release (`scripts/build-binaries.sh` in pi-mono). Other platforms keep the bare `sh`, which they look up on PATH only.
- Claude Code and Copilot CLI get the POSIX form, `sh -c '…'`, on every platform; no code here changes for them. Claude Code passes a shell-form hook's command "to a shell: `sh -c` on macOS and Linux, Git Bash on Windows, or PowerShell when Git Bash isn't installed", and a hook's `shell` field ("`bash`" or "`powershell`") chooses explicitly (https://code.claude.com/docs/en/hooks, "Exec form and shell form" and "Command hook fields"); `CLAUDE_CODE_GIT_BASH_PATH` names a Git Bash that is not on PATH (https://code.claude.com/docs/en/env-vars), and Git for Windows is optional on native Windows (https://code.claude.com/docs/en/setup). Bash and PowerShell both look up `sh` on PATH only, so in either shell the line's first program is the one Entire does not control, and it is `sh` itself. Copilot CLI's documentation describes `bash` as the "Shell command for Unix" and `powershell` as the "Shell command for Windows" (https://docs.github.com/en/copilot/reference/hooks-configuration), and does not say what Windows does with an entry that has only `bash`, which is what Entire writes. In `@github/copilot@1.0.63` (`app.js`, the last release whose bundled JavaScript is readable; later releases ship a native binary, so current behaviour is inferred from it), an entry with both fields runs `powershell` on Windows, but an entry with only `bash` still runs, as `bash.exe --norc --noprofile -c <line>` started through Node's `child_process.spawn` with the hook's `cwd` (by default the session's git root). So the `bash` field is used on Windows: without a `bash.exe` the hook fails to start rather than being skipped, and because Node starts `bash.exe` by bare name, a `bash.exe` in that directory comes first; that is the hook's first program, which this section leaves to the agent.

`hook_command_exec_windows_test.go` runs each wrapper through each agent's shell, and the probe, from a directory of decoy programs and fails if any of them runs. With the CLI missing it also checks the exit code is 0 and that the warning forms print their warning. For the plugin and the extension, `TestPlugin_WindowsStartsShFromPath` and `TestExtension_WindowsStartsShFromPath` load the file under Node with the platform faked to `win32`, PATH replaced and `node:child_process` recorded (`testutil.RunNodeRecordingSpawns`), so they run on every host and, in the Windows CI job, with Windows path rules; `TestWindowsPlugin_IgnoresWorkingDirectorySh` and `TestWindowsExtension_IgnoresWorkingDirectorySh` start them under Node on Windows from a directory of decoy `sh.com`, `sh.exe` and `entire.exe` programs and check the hook reaches the `entire` on PATH. The recorded tests also set `process.versions.bun` to check the Bun order (`.exe` before `.com` in a directory, `.com` only after all of PATH); the decoy tests run Node only.

The first program of a hook line is resolved by the agent's own hook shell before anything in the line runs, and Entire cannot control how that shell looks it up; Entire's wrappers control everything after it. Under a PowerShell hook shell that lookup never searches the working directory; under a cmd.exe hook shell it does. Two cases are therefore still open in sessions the user starts: the leading `sh` of the sh wrapper wherever a host hands it to cmd.exe, and Codex's bare `cmd.exe` launcher when the user's Codex session shell is cmd.exe. Codex's SessionStart hook on native Windows uses the silent nested wrapper like Codex's other hooks, so it runs under PowerShell too; it no longer prints the missing-CLI warning there, because Codex shows that warning only as JSON and JSON cannot sit inside the nested block. For agent processes Entire starts itself, review runs, `review.AppendReviewEnv` also sets `NoDefaultCurrentDirectoryInExePath=1` in the agent's environment (`agent.AppendWindowsPathOnlyLookupEnv`), and so does Pi's `pi --version` preflight, which runs in the reviewed checkout before the review. The agent's hook shell inherits it, so in those runs the first program resolves from PATH too, whichever shell runs the line.

Hooks an earlier version installed keep their old command until the agent's hooks are reinstalled (`entire agent add <agent>` or `entire enable --agent <agent>`). Codex, Cursor, Factory Droid and Antigravity compare Entire's installed commands with the ones install writes, so `entire status` and `entire doctor` report a wrapper written without the PATH-only setting as out of date. Each compares with the form that runs on this host. Codex, Droid and Antigravity accept only this host's form. Cursor accepts the sh form on every host, since its PowerShell runs it wherever sh is on PATH, and the Windows form only on Windows. Cursor and Droid decide by OS alone (`agent.HookHostIsWindows`) and never run the sh probe, so a slow probe cannot flip a healthy install. When Cursor's or Droid's file holds the other OS's current form, usually committed from a teammate's checkout there, they report `agent.HooksForOtherHost`: `entire status` lists the agent as out of date, and `entire doctor` reports it as written for another OS and says that the reinstall rewrites the file for this OS, which breaks a committed file for teammates on the other one. Entire writes one form per OS, so a committed hooks file works on one OS at a time. `entire doctor` also reports, from any repository, an Antigravity title command that `InstallTitleTee` would still upgrade (`antigravity.TitleTeeOutdated`). OpenCode and Pi compare the whole installed file with what this version writes, so a plugin or extension written before the PATH lookup reads as out of date in `entire status` and `entire doctor`, and `entire agent add <agent>` or `entire enable --agent <agent>` rewrites it. A plain `entire enable` in a repository where Entire is already enabled does not reinstall hooks. Repositories usually commit these files, so the rewrite is a change to commit, and until it is, clones keep running the old file.

**The auto-updater's `sh -c` is a considered exception, and it is enforced
rather than asserted.** `versioncheck.realRunInstaller` (unix only) runs the
update command through a shell, which the rule above would otherwise forbid. It
is allowed because there is no dynamic value in it: on unix
`UpdateCommandForCurrentBinary` returns one of five compile-time literals, and
the binary's path and version choose *between* them and never appear *in* them —
while the shell is load-bearing for the fallback, which is a pipeline
(`curl … | bash`). The tempting next change is exactly the one that breaks this:
interpolating a channel or a version into the command.
`TestUpdateCommandIsAlwaysALiteral` (in `versioncheck_unix_test.go`) drives every
unix install manager and channel with adversarial paths and versions and fails
when the result is not a known string. A command that genuinely needs a runtime
value must be built and run as argv, not added to that set.

Windows is deliberately outside that invariant rather than an exception to it:
`fallbackInstallCommand` there interpolates the running binary's directory into
`-InstallDir`, and it is safe to because Windows never *runs* the command —
`realRunInstaller` is unimplemented there, so the string is only ever printed
for the user to paste.

#### User-level hooks run a pinned binary

Project hooks name a bare `entire`, because they are committed and shared across machines. The user-level hooks `entire enable --global` installs (Claude Code, Codex, OpenCode, Pi) name one absolute path instead: global enable reaches every repository, so a bare name would be looked up on PATH on every agent event in every one of them, and whichever `entire` came first in the agent's environment would run with the hook payload. That is an older install that rejects the hooks' `--scope` flag (Claude Code started from the Dock or an IDE often gets a shorter PATH than the terminal), or a binary a repository's direnv or mise environment puts first.

- **Which binary.** `selectHookBinary` (`cli/global_enable_binary.go`) pins the `entire` on PATH that resolves to the running binary, so the hooks name the stable entry point (`~/.local/bin/entire`, Homebrew's `bin/entire` rather than the versioned Caskroom or Cellar file, a Nix profile's `bin/entire`), else `os.Executable()` as the OS reports it (a dev build run by path). The Claude Code plugin's link to the binary it found (`pinned-bin/entire` in its data folder, first on the Bash tool's PATH) is never pinned; started through it, the pin is what it links to. It is recognized only beside the plugin's marker (`pinned-bin/.entire-plugin-pinned-bin`, a regular file holding `entire-claude-plugin-pinned-bin v1`, checked with `Lstat` and `SameFile` so a symlink is never followed); a `pinned-bin` link without it, the user's own or one from a plugin build before the marker, is an ordinary PATH entry. It refuses a temporary build (the temp directory, Go's build cache, any `go-build*` directory) and a binary in a version manager's install directory (`$MISE_INSTALLS_DIR`, else mise's data directory's `installs`; `$ASDF_DATA_DIR/installs`; `/nix/store` when no profile points at it), passing over a refused PATH entry for a later one: their only stable entry point is a shim that picks the binary per directory, and their real path changes with every version. A shim first on PATH is not refused when it falls through to the running binary. A path a git repository tracks, or one reaching the binary through any tracked symlink (a repository's `bin/entire` that its direnv or mise environment puts first on PATH, or a committed directory symlink behind one of the user's own), is passed over, and a running binary that is tracked is refused: a later checkout or pull could retarget it. `gitTracksPath` resolves the path one component at a time and asks git about every symlink it meets and the file it ends at, never a real directory: Homebrew's prefix is a git work tree whose `bin` holds the tracked `brew`. On Windows, when Codex would write its cmd.exe form, that form's limits are checked here too, so no agent is left half pinned.
- **Where it is kept.** `agent.SetUserHookBinary` records it in `user-hooks-binary.json` beside `user-hooks.json`, under the same lock, and writes the same path to `user-hooks-binary.path` for shell readers (one line, the raw absolute path, then LF; the Claude Code plugin's scripts read it). Re-pinning removes the `.path` file, writes the JSON, then writes the `.path` file; clearing removes the `.path` file first, then the JSON, so a failure part way never leaves the `.path` file naming another binary. Older CLIs touch only the JSON, so the scripts trust the `.path` file only beside a JSON that is not newer, and `ensureGlobalEnableHooks` repairs it from the JSON (`agent.SyncUserHookBinaryPathFile`). `entire enable --global` writes the flag before the pin, and `entire disable --global` clears the pin with `agent.ClearUserHookBinary` only while the flag is still off, so a concurrent enable keeps its pin; `MergedUserFile.Merge` and `GeneratedUserFile.Render` render with it. No record means hooks an earlier global enable wrote, which keep the bare form until `entire enable --global` is run again; status and doctor say so.
- **Reports.** `entire status` reports a missing, unpinned or version-manager binary without starting anything; `entire doctor` also probes a pinned binary that is not the running one with `--version` (cobra answers the flag before any pre-run, so the probed binary does not rewrite the hooks) and asks git whether a repository tracks it.
- **Who rewrites them.** `ensureGlobalEnableHooks` runs on every foreground command, but only the pinned binary (`isRunningBinary`) rewrites pinned hooks, so another install or a dev build never points them at itself or writes a format the pinned binary does not understand. The install re-checks, under its lock, that the pin has not changed since it was read.
- **Quoting.** The path goes into the hook line without quote characters, because the agent's hook shell may be POSIX sh, Git Bash, PowerShell or cmd.exe, and they quote differently. The sh form (`agent.WrapSilentHookCommand`, `WrapJSONWarningHookCommand`, `SilentHookScript`) writes it as one backslash-escaped word, with forward slashes on Windows, and checks it with `[ -x … ]` instead of `command -v entire`. A single quote or a control character cannot be carried, and `agent.ValidateHookBinary` refuses them. OpenCode's plugin and Pi's extension embed the same word in their template literal and string.
- **Codex's Windows cmd.exe form** (`agent.WrapWindowsSilentHookCommand`) cannot name a path with spaces: quotes inside its `cmd.exe /d /s /c "…"` block break under PowerShell. It adds `set PATH=<dir>;%PATH%& ` to the existing wrapper instead, which takes spaces and parentheses unquoted, and keeps the `where.exe entire` guard and the bare `entire`. The pinned binary therefore wins over every other `entire` while it exists; if it is removed, the next `entire` on PATH runs, as with a bare hook. It pins only a file named `entire.exe` in a directory without `& | < > ^ % " $ ;` or a backtick: `;` would split the directory into two PATH entries. `TestWindowsPinnedWrapper_RunsThePinnedDirectoryFirst` runs it under both Codex hook shells.
- **Recognition.** `agent.IsManagedHookCommand` accepts the pinned forms (the Windows one already matched `windowsHookWrapperShape`), so an install replaces a bare set with a pinned one and back, and `entire disable --global` removes either. `agent.PinnedHookBinary` names the binary a command runs. Releases before this change do not recognize the pinned forms: one run with global enable on adds a bare set beside them, which the pinned binary's next command removes.

#### Background Workers on Windows - A Headless Console, Not No Console

`execx.SpawnDetached` starts its workers with `CREATE_NO_WINDOW`
(`detachBackgroundWorker`). A worker started with `DETACHED_PROCESS` has no
console at all, so every console program it runs (git, for one) allocates a
fresh console with a visible window on the user's desktop. `CREATE_NO_WINDOW`
gives the worker a console without a window, and its subprocesses inherit it.
The trade is that `CONIN$` still opens on that console, so a subprocess that
prompts hangs instead of flashing; workers run only local git commands, and
Entire's own prompts go through `interactive.CanPromptInteractively`, which
reports no window.

`execx.NonInteractive` keeps `DETACHED_PROCESS`: its callers need console input
probes to fail. Never route one helper through the other. Windows ignores
`CREATE_NO_WINDOW` when `DETACHED_PROCESS` is also set, and
`TestWindowsDetachHelpersSetDistinctConsoleFlags` pins each helper's flags.
Unix workers start a new session, which already leaves their descendants
without a terminal.

#### Configured remote identity and SSH aliases

Keep `gitremote.ParseURL` deterministic. Configured-remote identity uses
`ResolveInfo(ctx, dir, env, rawURL)` to discover an unknown direct SSH host
through OpenSSH `ssh -G`. Known forges, HTTPS, `entire://`, remote helpers,
and explicit user reference parsers do not need discovery.

Discovery enriches **only `Forge`**. Preserve `Host`, `Port`, the original
remote, and Git's authentication/key selection. Never use enrichment to rewrite
a transport URL or authorize a checkpoint destination; token/transport
constructors and dedicated-store ownership votes continue using `ParseURL`.
`ResolveRepository` additionally applies the normalized, known-forge
checkpoint-matching contract.

Honor `GIT_SSH_COMMAND > core.sshCommand > GIT_SSH > ssh`, but run only the exact
plain `ssh` command. Never execute configured wrappers or interpret shell
strings. Pass validated user/port values as separate arguments and set the
target worktree directory. `ssh -G` evaluates Host/Match rules, including
**Match exec**, which can execute local commands: discovery is not guaranteed
to be side-effect-free or network-free.

Bound Git-config and SSH discovery together; shorter caller deadlines win.
Cancellation uses `execx.TerminateOnCancel` with bounded pipe cleanup. Unix
kills the process group; Windows kills the tree, as the next section explains.
Escaped descendants and helpers surviving a successful parent exit may remain.
Keep the full resolver budget for checkpoint push matching to avoid silently
suppressing synchronization. Wizard discovery logs when its total scan budget
expires; unsupported origins are normal skips, and lookup failures are debug
information.

A parsed `Info` plus an error does not establish identity. Never persist that
as unsupported or disabled. Successful unknown hosts, unavailable plain SSH,
and unsupported custom commands return an empty Forge without an error.
Best-effort callers may preserve parsed coordinates on optional failure, but
must propagate caller cancellation/deadlines; persistent decisions use strict
resolution. Forge-qualified cache keys must not match old unqualified keys.

Cache discovery only within one operation, keyed by host/user/port, directory,
and the complete child environment. Start a new operation after configuration
or CWD changes. Do not retain context failures or make healthy concurrent
waiters inherit another caller's cancellation. Targeted repository queries use
`gitrepo.EnvWithoutRepoOverrides()`; ambient queries honor the caller's selectors.
Search defaults retain command flags, discard removed inline filters, and
resolve the current repo lazily when no explicit scope remains.

Tests use `testutil.InstallFakeSSH` (or `InstallFakeSSHWithCalls`) with isolated
Git configuration. HOME isolation alone is insufficient for real OpenSSH,
which may use the passwd entry's home. Explicit `ssh -F <temporary-config>`
probes are component measurements, not end-to-end benchmarks; do not weaken
the production custom-command guard to inject `-F`.

#### Cancelling Subprocesses on Windows - Kill the Tree, Not Just the Child

`execx.TerminateOnCancel` and `procutil.TerminateOnCancel` (which shares
execx's Cancel through `execx.KillTreeOnCancel`) must kill a cancelled
command's descendants too, or one that inherited stdout keeps `Wait` blocked
until `WaitDelay`. Unix kills the process group. Windows has no group to signal
and never kills a process's children when it dies, so Cancel terminates the
direct child, then walks the process table and terminates each descendant, as
`taskkill /T` does (`execx/treekill_windows.go`).

A table entry's parent PID survives the parent and can be reused, so a process
counts as a descendant only if, opened by PID, it reports a tree member as its
parent and was created after that member. Creation order comes from the
process sequence number, which the kernel counts per boot. The wall-clock
creation time does not stand in where the system reports no sequence number
(Wine, for one): a clock set back would let a process started by an earlier
holder of a member's PID pass as its child, and Cancel would kill an unrelated
process. There Cancel terminates only the direct child, as the default Cancel
does. Every member stays open until the walk ends, which keeps its PID from
being reused, and Go's own handle keeps the direct child's PID even after it
exits.

The first pass reads the table before the direct child is terminated, so each
existing descendant is pinned before it can exit on seeing its parent die. The
walk repeats (up to three passes) for processes started while it ran.
`TerminateProcess` only starts a termination, and a process can create
children until it has exited, so each later pass first waits for everything
terminated so far to exit (at most two seconds in all). A pass that finds
nothing ends the walk only if all of them had exited before it read the table.

It cannot reach a process whose parent, other than the direct child, had
already exited, and `WaitDelay` still bounds that case. A Job Object would
cover it, but joining one without a race needs a step between creating the
process and running it, which `exec.Cmd` does not have. Once `Wait` has reaped
the direct child, Cancel walks nothing and returns `os.ErrProcessDone`, since
that PID may already name another process. os/exec never calls Cancel after
`Wait` has collected the child, on Unix either, so a `Run` or `Output` whose
child exits before the deadline while a descendant holds stdout waits for
`WaitDelay` on every platform.
