# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/),
and this project adheres to [Semantic Versioning](https://semver.org/).

## [0.14.1] - 2026-12-15

### Added

- Your own redaction rules: a `user_redaction` block in the user settings file (`~/.config/entire/settings.json`) holds redaction rules for every repository (`all`) or for some (`repos`, keyed like `repos` entries: by origin, worktree path or folder). Each entry may set `custom_redactions`, `pii`, `betterleaks` and `goredact`. These rules run on top of a repository's own and can only add redaction: a repository cannot turn off your PII rules, and an `enabled: false` on a scanner in your rules is ignored. Outside any repository only `all` applies. An entry that cannot be applied, or a user settings file that mentions `user_redaction` but cannot be read, is reported and fails closed like a repository's broken redaction rules: commands that send redacted content off the machine (`entire doctor bundle`, session intents) refuse to run until it is fixed. `entire status` and `entire doctor` list the rule sets in effect and where each came from (`redaction.rule_sets` in `entire status --json`). Note: older CLIs ignore the block, so upgrade every `entire` on the machine before relying on it ([#3342](https://github.com/entireio/cli/pull/3342))
- Trail auto-merge: `entire trail create` and `entire trail link` take `--auto-merge` to have Entire merge the Change once its blocking gates pass, and `--no-auto-merge` to keep it off where the repository turns it on by default. Neither works with `--no-branch`. With neither flag the repository decides, and when a new Change will merge by itself the CLI says so and prints the command that switches it off. `entire trail auto-merge [<trail>]` switches it on later, `--off` switches it off, and `--head <sha>` names the commit you reviewed so Entire refuses if the branch has moved since. A refusal prints `Entire refused auto-merge (<code>): <reason>` with a next step; when Entire refuses after linking, the Change stays linked and the CLI warns. `trail show` and `trail merge` print an `Auto-merge:` line when auto-merge is on or available, `trail timeline` shows when it was switched on or off, and `trail watch` prints auto-merge events once the API sends them. Agents are told to switch it on only when you ask ([#3361](https://github.com/entireio/cli/pull/3361))

### Housekeeping

- The control-plane E2E job names the page a GitHub login stalls on, with secrets redacted, and answers Entire's OAuth consent page when it appears ([#3349](https://github.com/entireio/cli/pull/3349))
- Fixed an auth status unit test that started failing on 2026-12-15 because it hard-coded a session expiry date ([#3367](https://github.com/entireio/cli/pull/3367))
- CI pins `jdx/mise-action` to v5.6.1 ([#3371](https://github.com/entireio/cli/pull/3371))

## [0.14.0] - 2026-12-13

### Added

- `entire changelog` shows the latest product announcements from entire.com and CLI releases from GitHub, newest first, and `entire changelog search <query>` searches the whole changelog. `--limit`, `--only-cli` and `--json` are supported. No login, Git repository or Entire setup is needed ([#2400](https://github.com/entireio/cli/pull/2400))
- `entire search` finds trails. A trail result lists its matching Changes under the parent trail. `--types` limits results to some kinds (`repos`, `checkpoints`, `commits`, `prs`, `sessions`, `trails`), and `--trail-status open|closed` filters by the trail's own status, not its Changes'. `--json` and `--compact` include a `trail` object with each Change's snippets, files and URLs. When you ask for trails and a region cannot search them, the result says so instead of leaving them out ([#3340](https://github.com/entireio/cli/pull/3340))
- GitHub mirrors can be named by path in `entire repo visibility`, `repo edit`, `repo default-branch` and `repo protection`: `gh/<owner>/<repo>`, its entire.com URL, or `<name> --project gh/<owner>`. Before, these commands reached a mirror only by its ID. A mirror that was moved into an Entire project is refused with its new path, and a forge-less `owner/repo` suggests both the `et/` and `gh/` forms ([#3323](https://github.com/entireio/cli/pull/3323))

### Changed

- One session intent opt-out covers every clone and worktree of a repository. `entire configure --session-intent=false` now writes `disable_session_intent` to your user settings (`~/.config/entire/settings.json`) under the repository's `repos` entry, keyed by its origin, and `--global` turns intent off for every repository. `--local` and `--project` write the same files as before, and `--session-intent` turns a repository back on at the chosen scope. A team opt-out in `.entire/settings.json` always wins, and if the user settings file cannot be read, intent is off. `entire status` names the setting that turned intent off (`session_intent_off_by` in `--json`). Note: a hand-written `"disable_session_intent": false` in `.entire/settings.local.json` no longer overrides the team's opt-out. Entire 0.13.7 ignores a `preferences` block or `repos` entry that contains `disable_session_intent`, including anything else in it such as `enabled: false`, so upgrade every `entire` on the machine before opting out this way ([#3337](https://github.com/entireio/cli/pull/3337))
- When Claude Code's hooks are too old to send session intent (a repository enabled before the intent hook existed), Entire says so instead of reporting intent as on. The session-start banner says intent can't be sent until the missing hooks are added, the agent is not asked for an intent until they are, `entire status` shows `Session intent · on, not sent from Claude Code (hooks out of date)` (`session_intent_unsent_agents` in `--json`), and `entire doctor` offers to add the missing hooks, keeping your own ([#3333](https://github.com/entireio/cli/pull/3333))

### Fixed

- After you opt out of session intent, the end of a session whose intent was already sent is still reported, so that session leaves the `entire session intents` list. Nothing else is sent ([#3339](https://github.com/entireio/cli/pull/3339))
- With global enable on, a command refused in a repository (for example, in a bare-clone root) no longer rewrites the agents' user-level hooks first. Commands exempt from the check, such as `auth`, `doctor` and `status`, still refresh them ([#3347](https://github.com/entireio/cli/pull/3347))
- On Windows, a repository selector exported in another case, such as `Git_Dir`, is stripped like `GIT_DIR` when Entire runs git against another repository ([#3347](https://github.com/entireio/cli/pull/3347))
- When a session's worktree was removed and re-added at the same path mid-turn, the removed worktree's prompts could reach the new worktree's next checkpoint. They are now dropped with the rest of the removed worktree's work ([#3347](https://github.com/entireio/cli/pull/3347))
- Attaching a Codex desktop session keeps the model and the assistant's visible messages and custom-tool output, which were dropped before. Only output marked as text is kept, so structured tool payloads are not shown as transcript text. Existing checkpoints are not changed ([#2536](https://github.com/entireio/cli/pull/2536))
- The install script works with Fish when the invoking shell differs from `$SHELL`, when Fish's config lives under `XDG_CONFIG_HOME`, or when the install directory is not yet on PATH, and it prints `fish_add_path` instructions. A failed post-install step warns and still prints the PATH instructions, and completion setup keeps backslashes and apostrophes intact in Bash, Zsh and Fish ([#1891](https://github.com/entireio/cli/pull/1891))

### Housekeeping

- Codex rollouts on the older `response_item` path, including subagent rollouts, are converted through a live transcript adapter, which is needed to stream Codex subagents. Converted output is the same except that a usage-only line now has `"content":null` instead of `"content":[]`, and a subagent thread is linked only to a `spawn_agent` tool result ([#3343](https://github.com/entireio/cli/pull/3343))

## [0.13.7] - 2026-12-10

### Added

- Global enable (experimental, not ready for general use yet): `entire enable --global` turns Entire on in every repository you work in. It sets `global_enable` in your user settings (`~/.config/entire/settings.json`) and installs Entire's hooks at user level for Claude Code, Codex, Pi and OpenCode; those hooks run the `entire` that `enable --global` chose, by absolute path, instead of whichever `entire` comes first on PATH. It asks which repositories to record: all of them (the default), or only those in your organizations (`--org <host/org>`, repeatable; `--all` clears it). A `repos` key ending in `/` in user settings turns off a whole folder, such as `"~/dev/personal/": {"enabled": false}`, and `entire disable` inside a repository turns it off for every clone. A repository's own Entire install and settings still win, and a committed `"enabled": false` stays off. In a repository on only through global enable, checkpoints go to git refs unless the `entire/checkpoints/v1` branch already exists there (`--checkpoint-backend <refs|branch>` sets your preference), a committed `"telemetry": true` and committed summarization settings are ignored, and a committed `checkpoint_remote` is used only when the ownership check accepts it. Entire's log for those repositories, and for repositories the rules exclude, goes to the user cache instead of `.entire/logs`. When a session commits in another recorded repository that has Entire's git hooks, the commit is linked to the session at commit time: that repository gets a marker checkpoint naming the session and its home repository, which `entire checkpoint explain` shows; the session log stays in the home repository. Hooks that fire from a bare-clone root record to the session's own worktree. `entire status` says when a repository is on through global enable, or why it is not recorded, and `entire status --global` shows the rule and everything turned off. `entire disable --global` removes the user-level hooks; repositories you enabled yourself stay enabled. Note: Codex runs the user-level hooks only after you approve them in `/hooks`. Other agents still need `entire enable --agent <name>` in each repository ([#2030](https://github.com/entireio/cli/pull/2030), [#3226](https://github.com/entireio/cli/pull/3226), [#3259](https://github.com/entireio/cli/pull/3259), [#3314](https://github.com/entireio/cli/pull/3314), [#3223](https://github.com/entireio/cli/pull/3223), [#3330](https://github.com/entireio/cli/pull/3330), [#3319](https://github.com/entireio/cli/pull/3319), [#3322](https://github.com/entireio/cli/pull/3322), [#3329](https://github.com/entireio/cli/pull/3329), [#3331](https://github.com/entireio/cli/pull/3331))
- Session intent, on by default: in each turn the agent is asked to state the session's goal in one line, as a standalone `echo "Entire-Session-Intent: …"`. The line is kept in checkpoints and live streams and, after redaction, sent to Entire, where people who can see the repository's sessions can read it. Nothing is sent when you are not logged in or the repository is not on Entire (including one with no `origin`, or an `origin` on a forge Entire does not host); Entire waits an hour before trying again. `entire session intents` lists what the active sessions in a repository are working on. A session-start banner says intent is on, and `entire status` shows `Session intent · on`. Review and investigate sessions are not asked. To turn it off for yourself, run `entire configure --local --session-intent=false`; add `--project` to turn it off for everyone. Note: CLIs released before this one reject a settings file that contains `disable_session_intent`, so keep the opt-out in `.entire/settings.local.json` while teammates use older versions ([#3252](https://github.com/entireio/cli/pull/3252), [#3280](https://github.com/entireio/cli/pull/3280), [#3299](https://github.com/entireio/cli/pull/3299), [#3303](https://github.com/entireio/cli/pull/3303), [#3304](https://github.com/entireio/cli/pull/3304), [#3318](https://github.com/entireio/cli/pull/3318))
- Turn anchors: at each turn start, Claude Code, Codex and Pi get `<entire-anchor v="1" session="…" turn="…"/>` as the first line of the context Entire injects. Checkpoint transcripts and live streams keep it as an `anchor` line, so a turn in the agent's own session log can be joined to its checkpoint ([#3256](https://github.com/entireio/cli/pull/3256), [#3278](https://github.com/entireio/cli/pull/3278))
- `entire trail merge` on a native trail shows what a stacked merge takes. A `Stack:` line names the trails beneath that merge with it and where they merge, the result names every merged trail (`mergedTrails` and `mergedBase` in `--json`), and when a trail beneath blocks the merge, the error names it ([#3258](https://github.com/entireio/cli/pull/3258))
- SHA-256 repositories: `entire repo list --show-object-format` adds an OBJECT FORMAT column. `git-remote-entire` advertises the `object-format` capability, which git needs before it honors a SHA-256 remote's format. A push that `git send-pack` refuses before sending anything, such as a hash mismatch, now shows only git's own message ([#3296](https://github.com/entireio/cli/pull/3296))
- `entire project agent run list` takes `--trail` and `--change` to list only the runs on that trail's or change's heads, and shows each run's commit in a HEAD column ([#3307](https://github.com/entireio/cli/pull/3307))
- `entire auth status` names the authenticated account. `--json` adds `account_type` (`user` or `service_account`) and `account_id`, and with `ENTIRE_TOKEN` set the text output shows a service account row when the token belongs to one ([#3308](https://github.com/entireio/cli/pull/3308))

### Changed

- Projects are named one way everywhere: `et/<name>` for an Entire project, `gh/<owner>` for a GitHub owner's project. Repositories print as `et/<project>/<repo>` and `gh/<owner>/<repo>`, without the leading slash. `entire project list` shows each project's reference in a REF column, and tables, help and messages no longer show project IDs; `--json` keeps `id` and adds `ref` or `projectRef`. With no `--project`, `entire repo list` lists every repository you can see, native and mirrored, including ones still provisioning. Project and repo commands still accept a bare name or an ID, and trail and agent `--project` now accept a project ID as well as `et/<name>` or `gh/<owner>`. Repository input still accepts the old `/et/...` and `/gh/...` form. Note: the `repo` field in `entire repo mirror list --json` is now `gh/<owner>/<repo>` instead of `/gh/<owner>/<repo>`, so update scripts that compare it exactly ([#3212](https://github.com/entireio/cli/pull/3212), [#3324](https://github.com/entireio/cli/pull/3324))
- `entire trail watch` stops by itself once the Change merges or closes, and prints status changes (merged, closed, reopened, draft, new head). `--follow` keeps watching, as before ([#3276](https://github.com/entireio/cli/pull/3276))
- `entire trail create` and `entire trail update` take `--intent` for a project trail's narrative. `--body` still works as a hidden alias, and `--json` still emits `body` ([#3274](https://github.com/entireio/cli/pull/3274))
- When a `gh/` mirror has been detached and moved to `et/`, `entire repo remote add` no longer repoints the remote on its own. It fails and prints the command to run. A `git-remote-entire` fetch from the old address says where the repository moved and which `git remote set-url` to run ([#3309](https://github.com/entireio/cli/pull/3309))
- Repository and user settings files with anything after the JSON object, such as a stray closing brace or a second object, are refused. Before, Entire read the first object and ignored the rest ([#3310](https://github.com/entireio/cli/pull/3310))

### Fixed

- On Windows, the OpenCode plugin and the Pi extension start `sh` from PATH only. Before, Node and Bun looked in the working directory first, so an `sh.exe` or `sh.com` committed at a repository root ran in place of the shell. Copies written by an older CLI show as out of date in `entire status` and `entire doctor`; run `entire agent add opencode` or `entire agent add pi` to rewrite them, then commit the change ([#3287](https://github.com/entireio/cli/pull/3287))
- Checkpoint pushes work with plink. Non-interactive pushes used to pass OpenSSH's `-o BatchMode=yes` to every SSH client, and plink rejected it, so pre-push checkpoint uploads failed and stayed queued. plink now gets `-batch`, TortoisePlink and the `simple` variant get no extra options, and the client is resolved the way git resolves it (`GIT_SSH_VARIANT`, then `ssh.variant`, then the program name) ([#3215](https://github.com/entireio/cli/pull/3215))
- Checkpoint signing works with SSH key types that `golang.org/x/crypto` cannot parse, such as OpenSSH 10.6's `ssh-mldsa44-ed25519`. Like git, Entire falls back to `ssh-keygen` and signs with the key held in ssh-agent. Only public key references (`key::…`, `ssh-…` literals and `.pub` paths) use the fallback ([#3279](https://github.com/entireio/cli/pull/3279))
- SSH host aliases such as `git@github-work:owner/repo.git` resolve through your OpenSSH config to the real forge, so dispatch, search, trails and checkpoint matching work in those clones. The remote URL is left unchanged ([#3164](https://github.com/entireio/cli/pull/3164))
- When an agent commits during its turn, every file in that commit is credited to its session. Before, a file the agent wrote into the repository before its first turn there (for example, copied in from another folder) counted as pre-existing and was missing from the checkpoint. Merges, squash merges, cherry-picks, reverts and paths dropped by `git reset` are not credited this way ([#3245](https://github.com/entireio/cli/pull/3245))
- `entire stream`, run from inside an agent's shell tool, streams that agent's session instead of starting a nested agent. Plugins now receive the agents' markers and session IDs, plus the variables that point to a moved session folder (`CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `PI_CODING_AGENT_DIR` and others) ([#3284](https://github.com/entireio/cli/pull/3284))
- A checkpoint that exists in this clone but whose data no remote can serve now reports `checkpoint data is missing from this clone and could not be fetched` instead of "not found". A cancelled fetch is no longer reported as missing data ([#3286](https://github.com/entireio/cli/pull/3286))
- When an agent's transcript cannot be read (for example, OpenCode running as a service without `opencode` on the hook's PATH), its commits still get the checkpoint their `Entire-Checkpoint` trailer names, with the committed files and prompts but no transcript. Before, the trailer named a checkpoint that was never written. The same happened when an OpenCode session committed from a linked worktree mid-turn. `entire checkpoint explain` shows such a checkpoint from its metadata and prompts ([#3082](https://github.com/entireio/cli/pull/3082))
- Factory AI Droid 1.29+ background Workers that end with `SessionEnd` and no `Stop` now finish their turn: the task is recorded on the parent session, and a Worker's mid-turn commit gets its transcript ([#3327](https://github.com/entireio/cli/pull/3327))
- After `git worktree move` on a session's worktree and a new worktree added at the old path, the session's stored transcript copy and prompts were written to, and read from, the new worktree. They now stay with the session's own worktree ([#3332](https://github.com/entireio/cli/pull/3332))

### Housekeeping

- `entire trail watch` uses the shared trail status type instead of its own string constants ([#3283](https://github.com/entireio/cli/pull/3283))
- Dependency updates: Go 1.27.5, go-git v6 to main (v6.0.0-beta.2 plus 18 commits), `golang.org/x/crypto` v0.60.0, `golang.org/x/net` v0.64.0, `golang.org/x/sys` v0.51.0 and govulncheck v1.10.0 ([#3311](https://github.com/entireio/cli/pull/3311))
- `entire api` and `entire auth token` examples use `us.auth.entire.io` instead of the retired `us.console.entire.io` ([#3325](https://github.com/entireio/cli/pull/3325))
- Test fixes: CI flakes ([#3320](https://github.com/entireio/cli/pull/3320)), the metadata guard test reads tracked files only ([#3321](https://github.com/entireio/cli/pull/3321)), the E2E Claude startup dialog match ([#3317](https://github.com/entireio/cli/pull/3317)) and Copilot's late usage in the token ledger E2E ([#3326](https://github.com/entireio/cli/pull/3326))

## [0.13.6] - 2026-12-02

### Added

- PII redaction covers more formats: `pii.phone` redacts international numbers (`+` followed by a country code other than `1`, 9 to 15 digits in all, such as `+44 20 7946 0958`), and `pii.address` redacts Italian, Spanish, French and German street lines (`Via Roma 12`, `Calle Mayor 5`, `12 rue de la Paix`, `Hauptstraße 12`). Before this, only North American numbers and US-style addresses were matched ([#3065](https://github.com/entireio/cli/pull/3065), [#3066](https://github.com/entireio/cli/pull/3066))
- `redaction.images` setting is read: `"inline"` (the default), `"externalize"` or `"drop"`, one key for the choices `externalize_images` and `drop_images` make today. A file that sets both takes the stricter choice, and `drop` in either settings file still wins. Note: CLIs released before this one reject a settings file that contains `images`, so keep using `drop_images` and `externalize_images` for now ([#3262](https://github.com/entireio/cli/pull/3262))
- `entire agent-help` names installed plugins that offer agent guidance (`agent_help: true` in `entire-plugin.yml`), such as `entire agent-help stream`. A plugin is named only when `entire <name>` actually runs its installed release binary, so built-ins, other `entire-<name>` binaries earlier on PATH and local `--force` installs are left out. `--json` is unchanged ([#3244](https://github.com/entireio/cli/pull/3244), [#3250](https://github.com/entireio/cli/pull/3250))
- `entire stream` offers to install the entire-stream plugin when it is missing, like `entire graph`, `entire brain`, `entire investigate` and `entire rsl` ([#3087](https://github.com/entireio/cli/pull/3087))

### Changed

- The experimental `entire experts` command is removed ([#3269](https://github.com/entireio/cli/pull/3269))
- With telemetry enabled, completed plugin installs and upgrades send a `cli_plugin_installed` event (plugin name, install method and version), and `cli_plugin_executed` now fires and carries the plugin's version. Only plugins marked official are reported; third-party plugin names, URLs, paths and arguments are never sent, and versions are sent only in canonical semver form ([#3253](https://github.com/entireio/cli/pull/3253))

### Fixed

- A commit from a worktree with no session of its own no longer links a session that has been idle for more than 15 minutes in a sibling worktree. Every such commit used to condense that session's whole transcript, which in the report read 5 GB per commit, froze the workstation and left dangling trailers when the hook was killed. A commit that sits in the editor past the window keeps the sessions `prepare-commit-msg` linked, and an amend still reaches its checkpoint ([#3230](https://github.com/entireio/cli/pull/3230))
- Codex's SessionStart hook runs on native Windows instead of failing every session: it used a `cmd.exe` line that PowerShell, Codex's default session shell, cannot parse. `entire status` and `entire doctor` flag the old hook; run `entire agent add codex` to rewrite it. Note: on native Windows, Codex no longer warns at session start when the Entire CLI is missing ([#3122](https://github.com/entireio/cli/pull/3122))
- PII inside markdown underscore emphasis is redacted (`_10.0.0.5_`, `__jane.doe@example.com__`, `_123 Main St_`), as it already was inside `*…*` and `**…**`. snake_case identifiers such as `file_10.0.0.5` are still left alone, and custom PII patterns still see the raw text ([#3261](https://github.com/entireio/cli/pull/3261))
- `entire repo clone`, `repo remote add` and the other `/et/` ref commands accept the repository names `repo create` already allowed: underscores, a leading dot (`.github`) and up to 100 characters. The `repo create` folder-name suggestion keeps underscores ([#3270](https://github.com/entireio/cli/pull/3270))
- Writes to checkpoints whose session folders have gaps (0, 2, 3) no longer fail or overwrite another session's folder, and reading every session of a checkpoint parses its metadata once (about 4x faster on a 61-session checkpoint) ([#3264](https://github.com/entireio/cli/pull/3264))
- Case-insensitive filesystems: `entire session attach`'s post-push check finds a packed checkpoint ref under its lowercase shard, a loose ref that hides a packed ref of the other spelling is read the way git reads it, and the pre-push refusal of a held checkpoint names the spelling that holds the refused commit ([#3263](https://github.com/entireio/cli/pull/3263), [#3266](https://github.com/entireio/cli/pull/3266), [#3267](https://github.com/entireio/cli/pull/3267))
- `git-remote-entire` fetches from a server that offers neither `multi_ack` nor side-band no longer fail with `bad pack header`. entire.com always offers both, so its fetches were not affected ([#3135](https://github.com/entireio/cli/pull/3135))

### Housekeeping

- `transcript` library: `Options.Format` names a transcript's native format instead of detecting it, so an external agent forked from a built-in one can reuse its converter; Codex exec results wrapped in an `{"output","metadata":{"exit_code"}}` envelope are unwrapped, with a non-zero exit code becoming an error result; a malformed Pi content block is skipped instead of dropping the whole message ([#3198](https://github.com/entireio/cli/pull/3198))
- Checkpoint package: a source guard keeps local checkpoint ref lookups off the bare canonical ref name, which only breaks on case-insensitive filesystems ([#3265](https://github.com/entireio/cli/pull/3265))
- Control-plane E2E waits for a new native repository to appear in the repository listing ([#3251](https://github.com/entireio/cli/pull/3251))
- Dependency updates: go-git and go-billy v6 to latest main, betterleaks v1.10.1, bubbletea v2.2.0, posthog-go v1.44.1, `golang.org/x/crypto` v0.59.0 and `golang.org/x/net` v0.63.0, plus GitHub Actions bumps (codeql-action, setup-go, create-github-app-token, configure-aws-credentials, slack-github-action) ([#3207](https://github.com/entireio/cli/pull/3207), [#3197](https://github.com/entireio/cli/pull/3197), [#3041](https://github.com/entireio/cli/pull/3041), [#3187](https://github.com/entireio/cli/pull/3187), [#3196](https://github.com/entireio/cli/pull/3196), [#3254](https://github.com/entireio/cli/pull/3254), [#3209](https://github.com/entireio/cli/pull/3209))

### Thanks

Thanks to @Beehtrix for redacting international phone numbers and European street lines, for reporting and fixing `git-remote-entire` fetches without side-band, and for the first half of the idle sibling-worktree fix! Thanks to @lcv-leo for reporting the multi-GB condense on every commit from another worktree and for the patch the fix built on, and to @rennf93 for reporting the phone and address gaps and designing their fixes!

## [0.13.5] - 2026-11-27

### Added

- Invitations: `org|project|repo grant add` let Core invite an account outside the parent scope instead of granting it access directly. An invited account prints `✓ Invited … No access until they accept` with the expiry date, and `--json` emits the invitation. A picker run continues past grantees Core refuses, names each reason, and ends with a granted / invited / refused tally. New `project invite list|revoke` and `repo invite list|revoke`; `org invite revoke` takes `--id`, `org invite send` takes `--account <provider:handle>`, and invitation tables show `INVITEE` instead of `EMAIL` ([#3165](https://github.com/entireio/cli/pull/3165))
- `https://entire.com/...` and `entire.com/...` URLs copied from the web app are accepted wherever a repo ref is typed: `repo clone`, `view`, `edit`, `delete`, `visibility`, `protection`, `default-branch`, `repo grant`, the `repo mirror` verbs, `repo remote`, `repo invite`, `service-account grant --repo` and `explain --repo`. Refs still have to name their forge, and `https://github.com/...` is still refused ([#3220](https://github.com/entireio/cli/pull/3220))
- `entire --help` lists installed plugins with their descriptions under "Plugin Commands:". A plugin is listed only when it has a description, its `bin/` entry is its installed binary, and its name does not shadow a built-in command. `entire plugin upgrade` backfills the description for plugins installed before this release ([#3208](https://github.com/entireio/cli/pull/3208))
- `entire trail show` prints a `Review: draft` or `ready for review` line for each change with an approvals gate, and `--json` carries `readyForReview` ([#3086](https://github.com/entireio/cli/pull/3086))

### Changed

- Project and repository `grant list` tables show one row per grantee: ROLE is the strongest effective role and SOURCE lists every contributing source, weaker ones with their own role (`project:dogfooding, direct (reader)`). `--json` still returns one element per source row ([#3227](https://github.com/entireio/cli/pull/3227))
- On case-insensitive filesystems (the macOS and Windows defaults), checkpoint refs are stored locally under their lowercase shard directory, so a checkpoint can no longer end up with a ref under each spelling. Existing refs are renamed at the end of every pre-push and by `entire doctor`; remotes keep the canonical ref names. Under the `manual` push policy, pre-push now guards both refs of a checkpoint whose two spellings diverged ([#3193](https://github.com/entireio/cli/pull/3193), [#3194](https://github.com/entireio/cli/pull/3194))
- On Unix, a plugin that received Ctrl-C from the terminal is no longer killed after 5s; it decides when to exit, so a slow wind-down (such as closing a live session) can finish. Forwarded SIGTERM/SIGHUP still kill after 5s, and a second Ctrl-C still forces the plugin to quit ([#3211](https://github.com/entireio/cli/pull/3211))
- `repo delete`, `org delete`, `project delete` and `service-account delete` show a spinner on stderr while the server works, including the `--cascade` wait. Stdout output is unchanged ([#3240](https://github.com/entireio/cli/pull/3240))
- `entire trail stack` shows Entire-native stacks as well as GitHub pull request stacks. Each row leads with the trail ref and a fixed-width status, then the title, with `(PR #N)` appended when the change has a pull request; in `--json`, `pr_number` is null for a change without one ([#3222](https://github.com/entireio/cli/pull/3222))

### Fixed

- Checkpoint and session metadata (session IDs, agents, models, branches, prompts, skill labels), which anyone who can push to a repository can write, is stripped of terminal escape sequences, control characters and bidi controls before it is printed. A crafted value could previously overwrite a collaborator's clipboard (OSC 52), show a disguised hyperlink or redraw the screen when they ran a read-only command such as `entire checkpoint tokens`. Covers `checkpoint tokens`, `session tokens`, `blame`, `why`, `status`, `session list|info|stop|adopt`, `doctor`, `clean`, the resume commands, error messages, and the ~45 commands that print their own error before exiting. `--json` output is unchanged ([#3221](https://github.com/entireio/cli/pull/3221), [#3231](https://github.com/entireio/cli/pull/3231))
- Pushes no longer fail with "prek's Git shim is installed in migration mode" when Entire's hooks are chained with [prek](https://github.com/j178/prek). Entire now chains through prek's shim the way it chains through pre-commit's, and repairs an earlier layout that ran Entire's hook twice per push. Run `entire enable` once to rewrite installed hooks ([#3028](https://github.com/entireio/cli/pull/3028))
- Multi-agent `entire review` no longer sits on "Final judge is consolidating..." until a key is pressed, and no longer leaves the terminal in raw mode after exit. The `Ctrl+O: drill in` hint now stays visible while the judge runs ([#3201](https://github.com/entireio/cli/pull/3201), [#3214](https://github.com/entireio/cli/pull/3214))
- Images Codex generates are externalized under `redaction.externalize_images`, and the rest of the generated-image record (including `revised_prompt`) is redacted instead of skipped ([#3151](https://github.com/entireio/cli/pull/3151))
- `entire checkpoint explain` no longer fails, or drops the last session, on checkpoints whose session folders have gaps ([#3206](https://github.com/entireio/cli/pull/3206))
- Any turn-end `git status` failure marks capture as degraded, not only a time-budget breach, and `entire status` says whether the scan failed or ran out of time ([#3205](https://github.com/entireio/cli/pull/3205))

### Housekeeping

- `transcript` library: a streaming Codex rollout adapter and `CodexItemRolloutDecided`, so a live reader folds the same records as `Convert` ([#2953](https://github.com/entireio/cli/pull/2953))
- E2E tests resume sessions restored from `drop_images` checkpoints for Claude Code, Codex, Pi and OpenCode ([#3153](https://github.com/entireio/cli/pull/3153))

### Thanks

Thanks to @Stavin13 for privately reporting that checkpoint metadata could inject terminal escape sequences through `checkpoint tokens` and `session tokens`, and for sending a fix with a regression test!

## [0.13.4] - 2026-11-13

### Added

- `redaction.drop_images` setting (opt-in, off by default) keeps images out of checkpoints. Each image in a stored transcript is replaced with a 1x1 placeholder of the same type, on every storing path, including `entire session attach` and `entire import`. It covers Claude Code (including images read with the Read tool), Codex (including generated images and data URIs inside longer strings), Pi and OpenCode. Cursor's images are not captured. It is on when either settings file sets it, and it overrides `externalize_images`. Existing checkpoints are not changed. Note: older CLI versions reject a settings file that contains `drop_images` and write no checkpoints, so commit the setting only after the whole team has upgraded ([#3147](https://github.com/entireio/cli/pull/3147))

### Changed

- `entire repo mirror add`: if `--timeout` expires while the initial clone is still processing, the row reads `still syncing`, the command points to `entire repo view <repo>` and exits 0, like `--no-wait`. A keyring or token failure at the deadline still fails and is not reported as `still syncing` ([#3150](https://github.com/entireio/cli/pull/3150), [#3158](https://github.com/entireio/cli/pull/3158))

### Fixed

- The pre-push hook no longer panics on every push in a repository that has `extensions.worktreeConfig` and a `config.worktree` file. This was a regression in 0.13.3. Opening a bare repository with a `config.worktree` no longer panics either ([#3157](https://github.com/entireio/cli/pull/3157))

### Thanks

Thanks to @MuskanPaliwal for the opt-in `redaction.drop_images` setting that keeps images out of checkpoints, and for fixing the pre-push panic in repositories with a `config.worktree`!

## [0.13.3] - 2026-11-12

### Added

- `entire project agent setup` and `entire project agent serve` run a project's review agents on your own machine. `setup`, run as a project admin, binds a service account (existing, or created with `--name`) to the project's self-hosted environment and grants it read access to the current repository; it never creates secrets. `serve`, run with that account's secret in `ENTIRE_TOKEN`, polls for jobs and runs Claude Code reviews in the foreground (`--once`, `--poll-interval`). A Core outage or throttling during the token exchange is retried, while a refused secret stops `serve` ([#3118](https://github.com/entireio/cli/pull/3118), [#3146](https://github.com/entireio/cli/pull/3146))
- Codex tool results in checkpoint transcripts carry `exitCode` for commands, `declined` for commands and file changes the user declined (their `status` stays `"error"`), and `cwd` for commands and file changes ([#3067](https://github.com/entireio/cli/pull/3067))

### Changed

- Checkpoints blank selected injected request text: Claude Code's recorded request logs, system prompt, loaded instruction files and memory notes; Codex's recorded base instructions and loaded user/repository instructions; and Pi's `project_context` section. Each record and the line count are kept. Pi's other system-message sections and Codex's built-in model-switch instructions remain stored. Claude Code attachments are blanked too, including `session_context`, which carried the developer's email, except queued prompts, shared files and IDE context ([#3145](https://github.com/entireio/cli/pull/3145))
- On Windows, hook commands find `entire` on PATH only, not in the working directory. Run `entire enable --agent <agent>` in each repository to update installed hooks ([#3075](https://github.com/entireio/cli/pull/3075))
- `entire enable` offers to commit only the configuration files this run changed. Files that already had uncommitted changes are listed for review and never committed, and `--local` only lists ([#3144](https://github.com/entireio/cli/pull/3144))
- Plugins and signals: the signal Entire receives is forwarded as is (SIGTERM stays SIGTERM), SIGHUP is handled so closing the terminal winds a plugin down, and a second Ctrl-C gives a plugin up to 5s to finish before it is killed. A plugin that exits 0 after Ctrl-C keeps exit 0, and a signal ignored at startup stays ignored, so `nohup entire <plugin>` works. Plugin authors: see `docs/architecture/external-commands.md` ([#3074](https://github.com/entireio/cli/pull/3074), [#3117](https://github.com/entireio/cli/pull/3117))

### Fixed

- Plugins on Windows: `entire plugin upgrade` works while the plugin is running instead of failing with `Access is denied`, and Ctrl-C no longer fails with `exec: canceling Cmd: not supported by windows`. On every platform, a failed install rolls back to the previous version instead of recording the new one, and concurrent installs, upgrades and removals of one plugin wait for each other ([#3074](https://github.com/entireio/cli/pull/3074), [#3117](https://github.com/entireio/cli/pull/3117))
- Entire works in a checkout whose `.git` directory shares another repository's objects and refs through a `commondir` file without being registered under `worktrees/`, as container launchers create them. Session start, `entire checkpoint list` and the commit hooks failed there with `validate linked-worktree registration`, and commits got no `Entire-Checkpoint` trailer. Note: files a session started in another checkout changes in such a checkout are not recorded; its tokens are. A turn spanning several worktrees also counts its step correctly when the first worktree recorded no files ([#3108](https://github.com/entireio/cli/pull/3108), [#3141](https://github.com/entireio/cli/pull/3141))
- A checkpoint whose ref sits under the other-case spelling of its shard directory, which a case-insensitive filesystem can produce, is found after `git gc` packs refs (`entire checkpoint explain <id>` failed), extended instead of forked by later writes, listed once, and fetched from a remote that only has that spelling ([#2484](https://github.com/entireio/cli/pull/2484))
- Images pasted into Codex are kept intact in checkpoints instead of being corrupted by redaction. They are stored unredacted, as images from other agents already are ([#2963](https://github.com/entireio/cli/pull/2963))
- When Entire backs up an existing git hook by copying (filesystems without hard links, or taking a hook back from pre-commit or another hook manager), the copy keeps the hook's permissions, so a hook switched off with `chmod -x` stays off and a `0600` hook stays private ([#3072](https://github.com/entireio/cli/pull/3072))
- Pi sessions keep being captured after `/reload`, `/new` and `/resume`, and a hook that exits before reading its input no longer crashes Pi. A committed `.pi/extensions/entire/index.ts` needs regenerating; `entire doctor` reports it as outdated ([#2950](https://github.com/entireio/cli/pull/2950))

### Housekeeping

- Go 1.27.4 and dependency updates, including betterleaks v1.10.0 ([#3114](https://github.com/entireio/cli/pull/3114))
- Core API: project trails resolve through `/project-resolver`, repository-scoped trail requests use the repository-ID Change routes, and legacy Buildkite routes are dropped from the vendored Core spec ([#3136](https://github.com/entireio/cli/pull/3136), [#3123](https://github.com/entireio/cli/pull/3123), [#3026](https://github.com/entireio/cli/pull/3026))
- Tests and cleanup: `entire doctor` bundle redaction of custom rules in settings JSON, the OpenCode 2 E2E seed test, and a `repo default-branch` constructor rename ([#3119](https://github.com/entireio/cli/pull/3119), [#3115](https://github.com/entireio/cli/pull/3115), [#2943](https://github.com/entireio/cli/pull/2943))

### Thanks

Thanks to @Beehtrix for keeping hook permissions on copied backups, for reporting how Windows hook commands looked up programs, adding exit codes, declined markers and working directories to Codex tool results, and keeping Pi capture alive across `/reload`, `/new` and `/resume`!

## [0.13.2] - 2026-11-10

### Added

- `entire service-account secret create`, `list` and `delete` manage a service account's secrets. `create` prints only the secret on stdout so it redirects cleanly into a file or secret store; `--expires-in-days` takes 1 to 365 and otherwise Core's 90-day default applies. An `ENTIRE_TOKEN` starting with `ent_svc_` is exchanged for the service account's short-lived token, cached and renewed near expiry, including in `git-remote-entire` ([#3020](https://github.com/entireio/cli/pull/3020))
- Each release also ships `git-remote-entire` on its own as a `git-remote-entire-<os>-<arch>` archive. The `entire_*` archive, Homebrew and Scoop still ship both binaries ([#3019](https://github.com/entireio/cli/pull/3019))
- `entire rsl` offers to install the entire-rsl plugin when it is missing, like `entire graph`, `entire brain` and `entire investigate` ([#3076](https://github.com/entireio/cli/pull/3076))

### Changed

- Session and checkpoint tokens are counted from each agent's own running total instead of by slicing transcripts, for sessions started by this version with Claude Code, Codex, Copilot CLI, OpenCode, Pi, Factory Droid or Antigravity. Turns without file changes are no longer missed, and a repeated Stop, a commit in the middle of a turn or Copilot's cache no longer count twice. Checkpoint metadata adds `session_token_usage`, the session's total at that checkpoint ([#2782](https://github.com/entireio/cli/pull/2782))
- Repository-scoped `entire trail create` and `entire trail update` are removed; assignees and editable descriptions live on project trails, whose `create` and `update` are unchanged. Repository-scoped trail output and `--json` no longer include assignees or the aggregate comment and unresolved counts ([#3089](https://github.com/entireio/cli/pull/3089))
- OpenCode checkpoints: a tool still pending or running is no longer written as failed, an assistant message with only usage writes `"content":null` instead of `"content":[]`, and a raw OpenCode 2 export converts in full. Live OpenCode views hide messages you undid, as OpenCode does ([#3064](https://github.com/entireio/cli/pull/3064))

### Fixed

- Antigravity IDE and Antigravity 2.0 app sessions are captured: transcripts under `~/.gemini/antigravity/brain` and `~/.gemini/antigravity-ide/brain` are accepted, so a turn end no longer fails with `transcript file not found` and `entire session attach` finds those conversations ([#3061](https://github.com/entireio/cli/pull/3061))
- `entire api` fills `{repo_id}` with the repository's processing placement and routes `--to cell` requests whose path contains `{repo_id}` to that placement's cell, except for `/me` paths or when `--jurisdiction` or a direct cell override selects the cell. `entire recap`'s repository scope uses the same lookup ([#2857](https://github.com/entireio/cli/pull/2857))
- `install.sh` verifies the archive against its exact line in `checksums.txt` instead of a suffix match that could pick the wrong archive ([#3019](https://github.com/entireio/cli/pull/3019))

## [0.13.1] - 2026-11-06

### Added

- Checkpoint push policy: each clone can keep checkpoints local until you send them. `automatic`, the default, keeps today's behavior. Under `manual`, `git push` uploads no checkpoints and pre-push prints how many are waiting; `entire checkpoint push <id>[@<commit>]` or `--all` uploads them. On the first terminal push with checkpoints waiting, Entire asks once whether to push automatically, manually, or decide later (it waits 60s and backs off for 7 days on timeout). A policy that can't be read uploads nothing. `manual` is not supported on the git-branch backend ([#2921](https://github.com/entireio/cli/pull/2921), [#2936](https://github.com/entireio/cli/pull/2936), [#3008](https://github.com/entireio/cli/pull/3008))
- OpenCode 2 support, with the same coverage as OpenCode 1, which keeps working. The plugin moves to `.opencode/plugin/entire.ts` ([#2854](https://github.com/entireio/cli/pull/2854))
- New trail commands for a single change: `entire trail ready` (`--undo` returns it to draft) and `entire trail retarget --base <branch>`; `entire trail rerun-review` (or `--agent <id>` to run one project agent), `entire trail update-branch` and `entire trail ci-pr`; and the read-only `entire trail timeline`, `entire trail sessions` and `entire trail stack` ([#2967](https://github.com/entireio/cli/pull/2967), [#2969](https://github.com/entireio/cli/pull/2969), [#2970](https://github.com/entireio/cli/pull/2970))
- `entire trail finding reply`, `edit-reply` and `delete-reply` manage the replies on a finding's thread, and `entire trail finding show` prints them with their message IDs. The `entire trail finding` dashboard shows each project agent's latest reading, trend and run status ([#2968](https://github.com/entireio/cli/pull/2968), [#2969](https://github.com/entireio/cli/pull/2969))
- `entire trail list --mine` lists the trails you authored or are assigned across every project and region ([#2971](https://github.com/entireio/cli/pull/2971))
- `entire trail attachment add`, `list` and `remove` manage the images in a project trail's description. `add` prints the `![image](attachment:<id>)` line to paste, and a failed upload leaves nothing behind ([#3002](https://github.com/entireio/cli/pull/3002))
- `entire trail show` prints each open change's merge gates and check runs again (`changes[].mergeability` in `--json`), the trail's phase and last activity, and the base branch of each change. `entire trail list` gains a PHASE column ([#2909](https://github.com/entireio/cli/pull/2909), [#2991](https://github.com/entireio/cli/pull/2991), [#3023](https://github.com/entireio/cli/pull/3023))
- `entire project agent run list`, `show`, `cancel` and `retry` manage the runs of a project's review agents ([#3001](https://github.com/entireio/cli/pull/3001))
- `entire service-account` (alias `sa`) manages project-owned service accounts: `create`, `list`, `get`, `delete`, repository and project grants, and GitHub Actions OIDC bindings ([#3007](https://github.com/entireio/cli/pull/3007), [#3035](https://github.com/entireio/cli/pull/3035))
- `entire repo default-branch <repo> <branch>` changes an Entire repository's default branch. GitHub mirrors follow GitHub's default branch and are refused ([#2913](https://github.com/entireio/cli/pull/2913))
- `entire project create --cell` picks the processing cell instead of the region's default, and the success line shows the region and cell ([#3004](https://github.com/entireio/cli/pull/3004))
- After a plugin runs, Entire tells you when that plugin has a newer release and how to upgrade it, checked at most once a day per plugin ([#2907](https://github.com/entireio/cli/pull/2907))

### Changed

- Trail runners are replaced by project agents, stored in Entire per project instead of in `.entire/runners/*.json`. `entire runner` (including `runner setup`) is removed; `entire project agent list` shows a project's agents and `entire project agent add [<preset>...]` adds preset reviewers for the current repository ([#2946](https://github.com/entireio/cli/pull/2946), [#2948](https://github.com/entireio/cli/pull/2948))
- On a color terminal, `entire trail finding` and `finding list` show open findings as cards like `entire search` results, most severe first, with resolved and dismissed findings collapsed under Done. `finding show` prints the body as written and patches flush-left so they still apply. Plain output, pipes and `--json` stay stable ([#2984](https://github.com/entireio/cli/pull/2984))
- `entire trail create` without `--base` no longer sends a guessed `main`. It uses `origin/HEAD`, then origin's HEAD from the remote, and otherwise lets the server use the repository's default branch ([#2886](https://github.com/entireio/cli/pull/2886))
- `entire trail create` checks the repository's Trails setting before pushing the branch and stops with how to turn Trails on. A create the server rejects now says no trail was created ([#3017](https://github.com/entireio/cli/pull/3017))
- `entire trail update` reached through a change (no selector, `--branch` or `<repo>/<n>`) says on stderr that it edits the parent project trail. A bare number run from a clone sends the checked-out branch so the server can refuse an update that would overwrite an unrelated trail. `trail list` and `trail timeline` accept `-n` for `--limit` ([#3013](https://github.com/entireio/cli/pull/3013), [#3016](https://github.com/entireio/cli/pull/3016))
- Only `Entire-Checkpoint:` lines in a commit message's last paragraph link a commit to a checkpoint. A trailer pasted into the body, or reused from a teammate's commit with `git commit -C`, no longer links or rewrites that checkpoint ([#2923](https://github.com/entireio/cli/pull/2923))
- The pre-push hook passes git's list of pushed refs to Entire and replays it to hooks that run after it, so Entire sees what the push sends ([#2878](https://github.com/entireio/cli/pull/2878))
- An invalid `config.json` is reported before a command runs instead of surfacing later as "not logged in". Only the `token_store` key is accepted. `entire hooks` is exempt, and `ENTIRE_TOKEN` skips the check ([#2937](https://github.com/entireio/cli/pull/2937))
- root, and any process without `$HOME`, finds its home folder from the password database, as ssh does. Under `sudo -E` root no longer writes into the invoking user's `~/.config/entire`, and root can use a file token store set in its own `config.json` ([#2914](https://github.com/entireio/cli/pull/2914))
- Codex transcripts from current Codex versions map commands, file changes, MCP calls, web searches and sub-agent spawns from the recorded items, the same way a live Codex stream does ([#2897](https://github.com/entireio/cli/pull/2897))
- Pi checkpoints are folded through the same streaming adapter as live Pi views. Pi lines that carry only usage now print `"content":null` instead of `"content":[]` ([#2904](https://github.com/entireio/cli/pull/2904), [#2973](https://github.com/entireio/cli/pull/2973))
- `git push` and `entire status` read waiting checkpoints and their tips from one ref listing ([#2998](https://github.com/entireio/cli/pull/2998))
- Nix-installed binaries (under `/nix/store/`) skip the update check ([#3006](https://github.com/entireio/cli/pull/3006))

### Fixed

- A `checkpoint_remote` with no URL the CLI can build no longer falls back to the code repository's push remote, which could be public. Checkpoints stay queued locally and every push says why until the setting is fixed. A push to a raw URL no longer reports origin as a fallback, and the URL is redacted from the debug log ([#2947](https://github.com/entireio/cli/pull/2947), [#3033](https://github.com/entireio/cli/pull/3033))
- On the git-refs backend, pre-push pushes each checkpoint ref at the exact version that was queued, so a newer version written during the push stays queued instead of waiting for the next write ([#2876](https://github.com/entireio/cli/pull/2876))
- Queued checkpoint refs are pushed in chunks of 200 under one time budget. On Windows the batch push failed past about 340 refs, and a large backlog never caught up ([#3018](https://github.com/entireio/cli/pull/3018))
- Foreground checkpoint fetches (`explain`, `resume`, `enable`, `checkpoint delete`) are no longer killed after 2 minutes and restarted from zero; they run under one 30-minute budget ([#2920](https://github.com/entireio/cli/pull/2920))
- Legacy (v1) checkpoints are copied into their refs from whichever copy changed them last, after asking the remote, so a teammate's newer sessions are no longer hidden. When both copies changed, post-commit, attach and explain point at `entire doctor migrate-checkpoints`, which keeps the newer copy or asks which to keep. The doctor scan is much faster on clones with many legacy checkpoints ([#2994](https://github.com/entireio/cli/pull/2994), [#3021](https://github.com/entireio/cli/pull/3021))
- Checkpoint push recovery no longer replays over history that a shallow clone hides; it deep-fetches the ref and retries once, and otherwise says how to unblock it ([#3009](https://github.com/entireio/cli/pull/3009))
- A turn-end checkpoint write that fails is reported as degraded capture in `entire status` and retried on the next Stop in the same turn, instead of being dropped silently ([#2961](https://github.com/entireio/cli/pull/2961))
- Token totals include Claude Code subagents launched by other subagents ([#2900](https://github.com/entireio/cli/pull/2900))
- A Claude Code foreground subagent that commits its own work now gets its task record and transcript stored in that commit's checkpoint ([#2919](https://github.com/entireio/cli/pull/2919))
- Agent hooks warn when `entire` is on PATH but fails to run (for example a mise shim with no version selected), instead of silently capturing nothing ([#2922](https://github.com/entireio/cli/pull/2922))
- `entire session attach` re-signs the rewritten commits that you signed, instead of dropping every signature ([#2978](https://github.com/entireio/cli/pull/2978))
- On Windows, background workers no longer open visible terminal windows for their git subprocesses ([#2972](https://github.com/entireio/cli/pull/2972))
- Objects that `git maintenance` packed into `loose-<hash>.pack` files are found again, so read-only turns no longer list every file under those trees as touched ([#3024](https://github.com/entireio/cli/pull/3024))
- `git-remote-entire` holds a pushed pack in memory once instead of about four times, bounds its replica cache, and relays fetch negotiation rounds the way `git upload-pack` does, fixing "bad pack header" and "bad band" fetch failures ([#2987](https://github.com/entireio/cli/pull/2987), [#3037](https://github.com/entireio/cli/pull/3037))
- `entire trail create` accepts `--checkout` and `--add-assignee` again, and prints the `git switch` command when the trail's branch isn't checked out ([#3012](https://github.com/entireio/cli/pull/3012))
- Trail commands explain a project that does not exist or is not visible to your login, instead of printing a raw API error ([#2955](https://github.com/entireio/cli/pull/2955))
- Review findings quote only files in the reviewed change, read from the worktree; anchors outside the change post at file level ([#2939](https://github.com/entireio/cli/pull/2939))
- The stale ended sessions warning reaches the terminal; the post-commit hook used to discard it ([#3021](https://github.com/entireio/cli/pull/3021))
- The Windows installer skips invalid or quoted PATH entries with a warning instead of failing ([#2929](https://github.com/entireio/cli/pull/2929))

### Housekeeping

- CI fails a PR on functions over cognitive complexity 30 that are new or worse than at the merge base ([#2340](https://github.com/entireio/cli/pull/2340))
- The README is rewritten around Entire as a Git forge, with reference detail moved to docs.entire.com ([#2899](https://github.com/entireio/cli/pull/2899))
- Checkpoint push and reconcile share one replay implementation ([#2999](https://github.com/entireio/cli/pull/2999))
- Faster `-race` tests for redact and transcript, a sharded Windows canary, and fixes for two flaky tests ([#2915](https://github.com/entireio/cli/pull/2915), [#2916](https://github.com/entireio/cli/pull/2916), [#2917](https://github.com/entireio/cli/pull/2917), [#2934](https://github.com/entireio/cli/pull/2934))
- Dependency updates, including brotli and klauspost/compress past GO-2026-6888 and GO-2026-6865 ([#1913](https://github.com/entireio/cli/pull/1913), [#2995](https://github.com/entireio/cli/pull/2995), [#3027](https://github.com/entireio/cli/pull/3027))

### Thanks

Thanks to @dhanushk-offl for keeping Windows background workers headless (#2972), and to @lcv-leo for the diagnosis and patch it was based on (#2926)!

Thanks also to everyone who reported the issues fixed in this release: @postusername, @SamPlaysKeys and @0x7CFE (OpenCode 2), @VytlaDinesh (hooks failing silently and subagent task records), @rennf93 (`session attach` dropping signatures), @marcosnils (`git-remote-entire` push memory) and @AndreaBozzo (Windows checkpoint ref push)!

## [0.12.2] - 2026-10-26

### Added

- `entire enable` ends by listing the Entire configuration that still needs committing (`.entire/settings.json`, `.entire/.gitignore`, and each agent's hook config and skill files), since other worktrees and clones only get the setup once it is committed. In an interactive terminal it offers to commit exactly those files and leaves anything else you had staged alone. The default answer is Yes when setup created a file and No when every listed file was already tracked. With `--yes`, without a TTY, or during a merge or rebase it only prints the list, and `entire agent add` only lists. Nothing is pushed ([#2893](https://github.com/entireio/cli/pull/2893))
- `transcript.jsonl` assistant lines carry per-call usage for Claude Code, Codex and Pi: the call's `model`, fresh `input_tokens`, `output_tokens`, `cache_read_tokens`, `cache_write_tokens` (with the 5m/1h split when the agent reports it) and `reasoning_tokens`. Codex writes one assistant line per model call. Older lines stay readable and the format version is still 1 ([#2834](https://github.com/entireio/cli/pull/2834), [#2889](https://github.com/entireio/cli/pull/2889), [#2858](https://github.com/entireio/cli/pull/2858), [#2859](https://github.com/entireio/cli/pull/2859), [#2862](https://github.com/entireio/cli/pull/2862))
- With `redaction.externalize_images` on, Pi images move to `assets/` like Claude Code and Codex images. Pi user turns that hold only an image are no longer dropped from `transcript.jsonl` ([#2891](https://github.com/entireio/cli/pull/2891))

### Changed

- The first-turn context Entire injects into agent sessions now goes out in every session, not only where trails are enabled. It points agents at `entire agent-help`; the trail guidance is added only when trails are enabled, on a later turn if that is learned after the session starts. Agents may create checkpoints manually when the user asks, and are told to ask before running setup or destructive commands ([#2887](https://github.com/entireio/cli/pull/2887))
- `entire trail comment` write commands (`add`, `reply`, `edit`, `delete`, `resolve`, `unresolve`) refuse when run from an agent session and point at `entire trail finding` instead, since trail comments are for people. `list` and `show` still work for agents. agent-help and the injected context say the same ([#2890](https://github.com/entireio/cli/pull/2890))
- `entire trail` is listed in `entire help` under a new "Trails:" group ([#2896](https://github.com/entireio/cli/pull/2896))

### Fixed

- A commit no longer gets an `Entire-Checkpoint` trailer for an idle session whose new work is only in its live transcript without that checkpoint being written. Such sessions are now condensed at commit, and in stacked worktrees that touch the same files only the session's own worktree picks up its work ([#2892](https://github.com/entireio/cli/pull/2892))

### Housekeeping

- The `transcript` library's Pi JSONL parser moved to an internal package, and the unused Claude Code and Codex native-reader API was removed ([#2832](https://github.com/entireio/cli/pull/2832))

## [0.12.1] - 2026-10-24

### Added

- On the git-refs backend, `entire checkpoint list --outgoing` shows which checkpoints the next `git push` will upload (ID, age, agent, first prompt and files touched) and where they go, reading only local state. The count in `entire status` now matches that list and no longer includes queued refs that were deleted locally. `--outgoing` is not supported on the git-branch backend ([#2866](https://github.com/entireio/cli/pull/2866))
- `entire enable` ends with a checkpoint privacy notice: where checkpoints will be uploaded, that they contain agent transcripts readable by anyone if the destination is public, that secret redaction is best effort, and how to stop uploads or use a separate private repo ([#2865](https://github.com/entireio/cli/pull/2865))
- `entire repo view` shows a `Sync:` section when GitHub blocks the owner's installation (for example an org IP allow list), including the fix and the resync command. The new `entire repo mirror resync` queues a resync for every placement once the block is cleared. `--json` adds `syncBlock` and `syncStatus` ([#2870](https://github.com/entireio/cli/pull/2870))
- PII redaction has a new `ip` category (`[REDACTED_IP]`), on by default when `redaction.pii.enabled` is true. It redacts private and link-local addresses, and public ones only when they appear in a network context, so version numbers and user agents are kept ([#2861](https://github.com/entireio/cli/pull/2861))
- Redaction catches `*_CLIENT_SECRET`, `*_API_KEY` and `*_TOKEN` assignments in text and JSONL fields, and low-entropy secrets piped into credential commands (`printf 'value' | examplectl secret put EXAMPLE_API_KEY`). Identifier-shaped values (`*_id`, `*_account`) and placeholders are left alone ([#1203](https://github.com/entireio/cli/pull/1203))
- Checkpoints record how many values redaction replaced, per layer, and `entire checkpoint explain` shows them. Only counts and layer names are stored ([#2850](https://github.com/entireio/cli/pull/2850))
- `strategy_options.checkpoint_ref_list_timeout_seconds` sets how long `entire checkpoint list` waits for each remote (default 5s, capped at 2 minutes), for remotes that are too slow to list their checkpoint refs in time ([#2875](https://github.com/entireio/cli/pull/2875))
- Factory AI Droid sessions record token usage, read from the session's settings file, because Droid writes none to its transcript. Before this, every Droid session recorded 0 tokens ([#2820](https://github.com/entireio/cli/pull/2820))
- `entire brain` offers to install the entire-brain plugin when it is missing, like `graph` and `investigate` do, instead of failing with "unknown command" ([#2883](https://github.com/entireio/cli/pull/2883))

### Changed

- `entire trail link` no longer accepts `--title`, `--body`, `--type`, `--priority` or `--assignee`; those are trail-level fields, so set them with `entire trail update <trail>`. A linked change's title is always its branch name, and `--status` is validated the same way as in `create`. `entire trail create --branch` still sets all of them on the project trail ([#2882](https://github.com/entireio/cli/pull/2882))
- `entire trail show` links the change a project trail was reached through. In `--json`, each `changes[]` entry gains a `url` and the current change is marked `current: true`. The text view is aligned and colored like the other `show` commands ([#2877](https://github.com/entireio/cli/pull/2877))
- `entire enable` no longer reports the enabled repository to entire.io ([#2881](https://github.com/entireio/cli/pull/2881))
- `entire review` posts at most 50 findings, highest severity first, and shortens finding bodies over 16,384 characters. It reports how many it left out or shortened. Judge prompts fence each reviewer report with a per-prompt token, so a report can no longer close its own fence ([#2817](https://github.com/entireio/cli/pull/2817))

### Fixed

- OpenCode child sessions and Factory AI Droid Workers count toward the parent session's tokens in status, sessions, attach and checkpoint metadata, each counted exactly once. The `entire checkpoint explain` header total includes subagents ([#2824](https://github.com/entireio/cli/pull/2824))
- A commit from a linked worktree by an agent that started in the main checkout (for example after Claude Code's `EnterWorktree`) no longer pulls the main checkout's unrelated mid-turn sessions into its checkpoint ([#2821](https://github.com/entireio/cli/pull/2821))
- The background session sweep and `entire doctor` write a salvaged checkpoint on the session's recorded branch instead of the sweeping worktree's branch. If the session's original worktree is unusable, they fall back to the current repository instead of failing. Existing misattributed checkpoints are not rewritten ([#2833](https://github.com/entireio/cli/pull/2833), [#2863](https://github.com/entireio/cli/pull/2863))
- `git-remote-entire` honors `protocol.version` from git config, so fetches over `entire://` with protocol v0 or v1 no longer exit 1 without a message ([#2869](https://github.com/entireio/cli/pull/2869))
- OPF PII redaction no longer withholds a checkpoint when the transcript contains CRLF or bare carriage returns ([#2813](https://github.com/entireio/cli/pull/2813))

### Housekeeping

- Experimental commands are shown or hidden in help based on the build version alone: stable `X.Y.Z` releases hide them, while dev, nightly and commit-stamped builds show them ([#2860](https://github.com/entireio/cli/pull/2860))
- The `transcript` package exports its JSONL records adapter for live streams ([#2848](https://github.com/entireio/cli/pull/2848))
- `ci` is removed from the official plugin telemetry list ([#2864](https://github.com/entireio/cli/pull/2864))
- Test isolation: unset the legacy `GIT_CONFIG` variable, keep the developer's git config out of the Antigravity tests, and make the attach tests pass on git 2.56 ([#2880](https://github.com/entireio/cli/pull/2880), [#2874](https://github.com/entireio/cli/pull/2874), [#2879](https://github.com/entireio/cli/pull/2879))

### Thanks

Thanks to @jaysomani for fixing OPF batch redaction on CRLF transcripts!

## [0.12.0] - 2026-10-21

### Breaking changes and migrations

- Project trails are the default: `entire trail` always uses project-scoped trails, and `ENTIRE_PROJECT_TRAILS` is no longer read. `entire trail merge` now works on project trails too. It merges one open change and lists the candidates when there are several (narrow with `--repo` / `--branch`), and its hints name the change (`entire trail merge widget/7 --force`) ([#2840](https://github.com/entireio/cli/pull/2840))
- Project trail `--status` accepts only `open` and `closed`; `draft` is rejected ([#2847](https://github.com/entireio/cli/pull/2847))

### Changed

- Browser links (trail, review and experts links) point at `entire.com`, where the web app now lives; API calls stay on `entire.io`. `ENTIRE_WEB_BASE_URL` overrides the web origin, `entire review --target` accepts `entire.com` trail URLs as well as `entire.io` ones, and help text that refers to the website names `entire.com` ([#2849](https://github.com/entireio/cli/pull/2849), [#2851](https://github.com/entireio/cli/pull/2851))
- `git-remote-entire` errors print one readable line (repository not found, no access, login rejected, server error, no reachable server) instead of the whole protocol error chain, and credentials in invalid URLs are masked. The full chain is still in the `ENTIRE_DEBUG` trace ([#2802](https://github.com/entireio/cli/pull/2802))
- The Windows installer reads releases from `install.entire.com` first, with GitHub as the fallback, matching the Unix installer. It also accepts a `-Version` pin and honors `ENTIRE_INSTALL_BASE_URL`, and a checksum mismatch aborts instead of falling back to another origin ([#2845](https://github.com/entireio/cli/pull/2845))
- Project trail `--add-assignee` / `--remove-assignee` resolve GitHub logins to accounts before updating, so an unknown login aborts the update instead of applying part of it. A retried `entire trail finding add` with the same `--client-id` reuses the same finding instead of duplicating it ([#2847](https://github.com/entireio/cli/pull/2847))

### Fixed

- Redaction catches `Authorization` and `Proxy-Authorization` header credentials whatever their entropy (UUIDs, hex tokens, short base62 tokens), in raw requests, header maps and common language idioms, and leaves the header name and scheme visible ([#2837](https://github.com/entireio/cli/pull/2837))
- Redaction no longer lets `git@company.com`-style mailboxes or base64 secrets that follow punctuation (`token_<secret>`, `-p<secret>`, `user@<secret>`) through; the `git@` exemption now applies only to git remotes ([#2846](https://github.com/entireio/cli/pull/2846))
- Headless agents (`claude -p`, `codex exec`, `droid exec`) no longer lose earlier turns' tokens, or store them twice, after a turn that changes no files: an ended session's state is kept while it holds uncommitted tokens or transcript offsets ([#2822](https://github.com/entireio/cli/pull/2822))
- OpenCode: a commit made while a background subagent is still running links to the parent session, because the subagent's edits so far count toward co-authorship. The check shares a 10s budget, so a hung export cannot hold up the commit ([#2807](https://github.com/entireio/cli/pull/2807))
- OpenCode summaries and `entire runner setup` work with OpenCode 2, where they failed with `Unrecognized flag: --dir`. Generation now runs standalone so it no longer attaches to a running OpenCode service or leaves one behind. Note: OpenCode 2's plugin API and `opencode export` changes are not yet supported ([#2843](https://github.com/entireio/cli/pull/2843))

### Housekeeping

- Bump `aws-actions/configure-aws-credentials` to 6.3.0 ([#2841](https://github.com/entireio/cli/pull/2841))

## [0.11.6] - 2026-10-20

### Breaking changes and migrations

- `entire trail request-changes` is removed; invoking it reports that it was removed. `approve` and `approvals` remain ([#2838](https://github.com/entireio/cli/pull/2838))
- `entire trail resume --repo` is deprecated and has no effect; it prints a deprecation warning and will be removed ([#2829](https://github.com/entireio/cli/pull/2829))

### Added

- Review profiles can give each reviewer its own agent config (`entire review --edit`, or `--configure <profile> --set-config <reviewer>=<config.json|isolated|none>`). That reviewer then runs with the profile's hooks, MCP servers and extensions instead of the branch's, for Claude Code, Codex and Pi. Configs are honored only from developer-owned layers (clone-local preferences or an untracked `.entire/settings.local.json`), and tools a headless reviewer was denied are reported after the run ([#2711](https://github.com/entireio/cli/pull/2711))
- `entire trail merge` reports what happens to the trail's branch, and `--delete-branch` / `--no-delete-branch` override the repo's delete-branch-on-merge setting for one merge ([#2797](https://github.com/entireio/cli/pull/2797))
- OpenCode subagents are tracked as subagents of their parent session instead of as separate top-level sessions ([#2390](https://github.com/entireio/cli/pull/2390))
- A session's edits in another worktree of the repository (by absolute path, or after resuming there) are recorded against that worktree, so a commit there links the session's work ([#2531](https://github.com/entireio/cli/pull/2531))
- Install and update read releases from Entire's own release mirror first, with GitHub as the fallback, so a GitHub outage no longer blocks installing an already-published release ([#2795](https://github.com/entireio/cli/pull/2795))
- `entire repo view --json` exposes `repoId` and `apiUrl` for the repository's cell ([#2758](https://github.com/entireio/cli/pull/2758))
- Antigravity: Entire installs agy's `SessionStart` hook (agy 1.1.1+) ([#2762](https://github.com/entireio/cli/pull/2762))

### Changed

- Project trails: repository writers can create trails with branch-backed changes, branch-level trail commands pick a project trail's change across repositories, and `entire trail show` prints the trail's URL ([#2836](https://github.com/entireio/cli/pull/2836), [#2835](https://github.com/entireio/cli/pull/2835), [#2793](https://github.com/entireio/cli/pull/2793), [#2805](https://github.com/entireio/cli/pull/2805))
- `entire status` and `entire doctor` warn Claude Code users when required Entire hooks are missing after an upgrade, and the remaining hook remedies point at the right fix ([#2761](https://github.com/entireio/cli/pull/2761))
- `entire agent add`, `list` and `remove` discover external agents (`entire-agent-*` on `$PATH`) ([#2791](https://github.com/entireio/cli/pull/2791))
- `entire search` backs off and retries with jitter when the search service sheds load with a 429 ([#2792](https://github.com/entireio/cli/pull/2792))
- Prompts are passed on stdin instead of argv, so other local users cannot read them from the process table: Pi and Antigravity summary generation, and Claude Code and Pi reviewers ([#2772](https://github.com/entireio/cli/pull/2772), [#2773](https://github.com/entireio/cli/pull/2773), [#2776](https://github.com/entireio/cli/pull/2776))
- External agents' checkpoint transcripts are compacted with the agent's own compactor instead of the built-in one, which wrote empty entries for formats it didn't know ([#2804](https://github.com/entireio/cli/pull/2804))
- Turn-end checkpoint finalization has an overall deadline, so a slow but responsive remote can no longer outlast the agent's hook timeout ([#2188](https://github.com/entireio/cli/pull/2188))

### Fixed

- Redaction catches more secrets: betterleaks multi-part rules (such as a bare AWS access key ID without its secret) and keyword-gated tokens, base64 secrets containing `/`, JSON values scanned together with their keys and under skip keys, and other missed credential shapes ([#2811](https://github.com/entireio/cli/pull/2811), [#2814](https://github.com/entireio/cli/pull/2814), [#2818](https://github.com/entireio/cli/pull/2818))
- Redaction no longer over-redacts env output, placeholder URLs and git remotes, and skips custom rules that can match the empty string instead of corrupting every transcript ([#2816](https://github.com/entireio/cli/pull/2816), [#2798](https://github.com/entireio/cli/pull/2798))
- Redaction settings are honored everywhere: `entire doctor` subcommands (including `doctor bundle`) load custom rules, the background session sweep and summary writes load repo settings first, and the transcript prefix cache no longer reuses a prefix redacted under different rules ([#1972](https://github.com/entireio/cli/pull/1972), [#2796](https://github.com/entireio/cli/pull/2796), [#2800](https://github.com/entireio/cli/pull/2800))
- Redone commits (after `git reset` or amend) inherit the replaced commit's checkpoint instead of minting a fresh one, and redo detection compares content in the index the commit is actually made from (`git commit -a`, path-limited commits) ([#2785](https://github.com/entireio/cli/pull/2785), [#2330](https://github.com/entireio/cli/pull/2330))
- Token counts: a turn that changes no files keeps its tokens for every agent, `session attach` counts a crashed session's last turn, Claude Code subagents named only in the structured tool result (foreground Explore and Plan) are counted, and a Claude fork's copy of its launch message is counted once ([#2722](https://github.com/entireio/cli/pull/2722), [#2757](https://github.com/entireio/cli/pull/2757), [#2777](https://github.com/entireio/cli/pull/2777), [#2783](https://github.com/entireio/cli/pull/2783))
- Entire takes back git hooks that another hook manager moved aside and wrapped ([#2790](https://github.com/entireio/cli/pull/2790))
- A detached background process no longer inherits the parent's output pipes, so it does not die once a short-lived parent such as a git hook exits ([#2789](https://github.com/entireio/cli/pull/2789))
- `entire review` resolves the default branch by full ref name, so a tag or local branch named `main` cannot stand in for it; a Pi review whose stream ends without `agent_end` is reported as finished; and a clean approval is no longer posted to the trail as an "Unspecified finding" ([#2780](https://github.com/entireio/cli/pull/2780), [#2759](https://github.com/entireio/cli/pull/2759), [#2549](https://github.com/entireio/cli/pull/2549))
- `git-remote-entire` C-unquotes `--force-with-lease` and push-option values, so leases and options with quotes, backslashes or non-ASCII bytes work, and reuses the entry connection between auth discovery and the cold-start probe ([#2815](https://github.com/entireio/cli/pull/2815), [#2799](https://github.com/entireio/cli/pull/2799))
- `entire repo create` sends the commit token on readiness polls, avoiding spurious 403s from a regional authz follower that hasn't seen the grant ([#2828](https://github.com/entireio/cli/pull/2828))
- Cloud dispatch stops polling when a redirect is refused by the HTTP policy instead of treating it as a dropped connection ([#2801](https://github.com/entireio/cli/pull/2801))

### Housekeeping

- Transcript library: native converters and Pi JSONL parsing moved into the shared `transcript` package, with a typed Entire Transcript Format reader and spec, and JSONL conversion split into a records adapter and an agent-agnostic fold (groundwork for live session streaming) ([#2679](https://github.com/entireio/cli/pull/2679), [#2688](https://github.com/entireio/cli/pull/2688), [#2786](https://github.com/entireio/cli/pull/2786))
- Go 1.27.3 and golangci-lint 2.15.0 ([#2830](https://github.com/entireio/cli/pull/2830), [#2839](https://github.com/entireio/cli/pull/2839))
- govulncheck runs on PRs, main and daily ([#2831](https://github.com/entireio/cli/pull/2831))
- `--force-with-lease` through the remote helper is pinned by integration tests ([#2809](https://github.com/entireio/cli/pull/2809))
- Test flake fixes: hook exec retries on `ETXTBSY`, and three intermittent tests ([#2775](https://github.com/entireio/cli/pull/2775), [#2826](https://github.com/entireio/cli/pull/2826))
- Dependency updates, including go-git v6 and go-billy v6 beta.1 ([#2764](https://github.com/entireio/cli/pull/2764), [#2765](https://github.com/entireio/cli/pull/2765), [#2766](https://github.com/entireio/cli/pull/2766), [#2787](https://github.com/entireio/cli/pull/2787), [#2788](https://github.com/entireio/cli/pull/2788), [#2819](https://github.com/entireio/cli/pull/2819))

### Thanks

Thanks to @teej-mny for reporting that bare AWS access key IDs were not redacted, and to @wernerkasselman-au for the review that found dispatch polling retried refused redirects!

## [0.11.5] - 2026-10-14

### Breaking changes and migrations

- Agent turns no longer write shadow branches (`entire/<commit>-<worktree>`): pending work is tracked in session state, and checkpoints are written only when you commit. Branches left by older versions are not removed automatically. `entire doctor` and `entire status` report them, and `entire doctor --force` or `entire disable --uninstall` deletes the `entire/<commit>-<worktree>` form without touching session state. The oldest bare `entire/<commit>` form is only listed, since a branch of your own named after a short SHA looks the same; `entire clean --all` removes it behind a confirmation. Do not use plain `entire clean` for this, because it also clears pending session state. Deleting the branches frees no space by itself: a later `git gc` reclaims it once their objects are two weeks old. Downgrading after this release discards pending (uncommitted) agent work, because older versions delete ended session state whose shadow branch is missing ([#2692](https://github.com/entireio/cli/pull/2692))
- Line attribution is removed: `entire blame` reports whether each line's commit is linked to a checkpoint instead of AI/Human/Mixed labels, and `entire blame --json` reports a per-line `status` (`checkpoint`, `commit`, `uncommitted`) instead of `authorship` and `tag`. Checkpoint metadata no longer carries `initial_attribution` or `combined_attribution` ([#2692](https://github.com/entireio/cli/pull/2692))
- `entire repo delete` takes only a `/et/<project>/<repo>` path; `--project` and bare-name lookup are gone, and output says "mirrors" and names repos by path instead of ULID ([#2702](https://github.com/entireio/cli/pull/2702))

### Added

- `entire checkpoint delete <id>` removes a checkpoint locally and from every checkpoint remote that holds it, on both backends, with a plan shown first, `--dry-run`, and confirmation (or `--force`). Deleted ids are remembered so a later commit or push does not bring them back ([#2696](https://github.com/entireio/cli/pull/2696))
- `entire trail merge` merges a trail's branch into its base after checking mergeability and gates; `--dry-run` only reports, and `--force` bypasses gates where the repo's bypass policy allows it ([#2566](https://github.com/entireio/cli/pull/2566))
- Project-scoped trails (opt in with `ENTIRE_PROJECT_TRAILS=1`): one trail captures intent across repositories and branches, with project-level intent, discussion and link/unlink commands. Repository-scoped trails stay the default ([#2682](https://github.com/entireio/cli/pull/2682), [#2659](https://github.com/entireio/cli/pull/2659))
- Interactive wizards for `entire project create` and `entire repo create` when the command line doesn't name everything needed; full flag forms still create directly without prompts, and partial flag forms or non-terminal runs are refused before any request ([#2618](https://github.com/entireio/cli/pull/2618), [#2628](https://github.com/entireio/cli/pull/2628))
- `entire repo mirror detach` converts a sole-placement `/gh/` mirror into a native `/et/<project>/<repo>` repo, with a server dry-run plan, `--dry-run`, `--yes` and `--json` ([#2680](https://github.com/entireio/cli/pull/2680), [#2755](https://github.com/entireio/cli/pull/2755))
- `entire repo delete --cascade` deletes a native repo together with its mirrors on other clusters, waiting for completion unless `--no-wait` is passed ([#2676](https://github.com/entireio/cli/pull/2676))
- `entire checkpoint explain <commit-sha> --repo <repo>` resolves a commit to its linked checkpoint across repositories, so a commit hit from `entire search` can be drilled into directly ([#2695](https://github.com/entireio/cli/pull/2695))
- Sessions remember which agent home (`CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `COPILOT_HOME`, `FACTORY_HOME_OVERRIDE`, `PI_CODING_AGENT_DIR`) holds their transcript, so `entire attach` and `entire session adopt` find sessions started under a different home than the current one, including archived Codex rollouts ([#2657](https://github.com/entireio/cli/pull/2657), [#2703](https://github.com/entireio/cli/pull/2703), [#2710](https://github.com/entireio/cli/pull/2710), [#2716](https://github.com/entireio/cli/pull/2716))
- Agents launched by Claude Code's `Workflow` tool and by skills with `context: fork` are recorded in checkpoints with task records, transcripts and subagent tokens. Existing installs need to re-run `entire enable` for the new `SubagentStart` hook ([#2687](https://github.com/entireio/cli/pull/2687))
- `git-remote-entire` honours `GIT_HTTP_USER_AGENT` for its HTTP `User-Agent`, matching git ([#2701](https://github.com/entireio/cli/pull/2701))

### Changed

- `entire session attach` decides how to link from whether the commit already has a checkpoint and whether it is pushed: it adds to an existing checkpoint, records a link for a pushed commit without rewriting it, or adds a trailer to an unpushed one. `--commit <rev>` links any commit. It shows what it will do and asks first; without a terminal it changes nothing unless `--force` is passed ([#2672](https://github.com/entireio/cli/pull/2672))
- `entire review` loads the reviewed checkout's full agent configuration again (reverting the 0.11.4 isolation, which made reviews worse), and instead asks before reviewing someone else's code. `--show-config` lists what the branch would run, `--trust-target <sha>` skips the prompt, and every reviewer is told that repository content cannot change its task ([#2671](https://github.com/entireio/cli/pull/2671))
- Same-repository remotes (for example a GitHub remote and an `entire://` mirror of it) can both carry checkpoints past the single-remote sync gate ([#2681](https://github.com/entireio/cli/pull/2681))
- `entire dispatch` (cloud mode) generates on the entire-api cell, and the dispatch wizard and `search --repo` completion discover repositories from the control plane, replacing removed BFF routes ([#2721](https://github.com/entireio/cli/pull/2721), [#2708](https://github.com/entireio/cli/pull/2708))
- `entire activity` and `entire recap` talk only to the home entire-api cell; the BFF fallback is removed, so errors surface directly instead of as a later 401 ([#2717](https://github.com/entireio/cli/pull/2717))
- Each Entire Claude Code hook has a timeout, so Claude Code cancels a stalled `entire` launch instead of waiting. Existing installs get them from `entire doctor` or `entire agent add claude-code`, and `entire status` flags configs without them ([#1237](https://github.com/entireio/cli/pull/1237))
- The auth token refresh lock moves into Entire's cache directory (macOS: `~/Library/Caches/auth-go` to `~/.cache/entire/auth-locks`) ([#2213](https://github.com/entireio/cli/pull/2213))
- `entire enable` says an existing git hook still runs after Entire's, and `entire disable --uninstall` reports restoring it ([#2641](https://github.com/entireio/cli/pull/2641))
- `entire activity` shows external agents by name instead of "Unknown" ([#2693](https://github.com/entireio/cli/pull/2693))
- Connection setup (DNS, TCP, proxy CONNECT and TLS) is bounded by `ENTIRE_CONNECT_TIMEOUT_SECONDS`, which previously covered only DNS and TCP; a node that stalls the TLS handshake no longer blocks failover ([#2744](https://github.com/entireio/cli/pull/2744))
- The OpenAI Privacy Filter (OPF) is deprecated and its documentation removed; existing configurations keep working until the code is removed in a later release ([#2750](https://github.com/entireio/cli/pull/2750))

### Fixed

- Windows: `git commit -m` from a desktop agent (Claude Code, Codex) no longer hangs in `prepare-commit-msg` on an unanswerable linking prompt. The prompt now gives up after 15s and links on every platform, windowless consoles count as non-interactive, and Antigravity's shell is treated as an agent ([#2727](https://github.com/entireio/cli/pull/2727))
- Credential-bearing HTTP clients (remote helper, API, control plane, cloud dispatch, cell catalog) no longer follow HTTPS-to-HTTP downgrades ([#2704](https://github.com/entireio/cli/pull/2704))
- `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` are honored by the shared HTTP transport, so control-plane commands work on networks that require a proxy ([#2723](https://github.com/entireio/cli/pull/2723))
- Summary generation runs agents with no tools, from an empty working directory and (for Antigravity) an isolated home, and external agent plugins run `generate-text` outside the repository, so instructions in a transcript cannot act on files or config ([#2619](https://github.com/entireio/cli/pull/2619), [#2694](https://github.com/entireio/cli/pull/2694))
- Commits link to sessions whose agent changed a file only through a shell command: edits to already-untracked files and files created by a background subagent after the parent's turn ended ([#2720](https://github.com/entireio/cli/pull/2720))
- Each checkpoint's tokens are counted once: partial commits, `session attach`, `session adopt` and mid-turn commits no longer double count or drop tokens ([#2674](https://github.com/entireio/cli/pull/2674))
- A subagent's task record counts API calls written to its transcript after `SubagentStop` fired ([#2698](https://github.com/entireio/cli/pull/2698))
- A git hook is never lost when a `.pre-entire` backup already exists, and Entire's hook keeps working after `pre-commit install` ([#2670](https://github.com/entireio/cli/pull/2670))
- `entire import` only imports sessions that belong to this repository, for agents whose per-project directories can be shared by different repo paths ([#2638](https://github.com/entireio/cli/pull/2638))
- Bare `sk-` keys with short bodies (such as LiteLLM virtual keys) are redacted ([#2741](https://github.com/entireio/cli/pull/2741))
- A blocked keychain or network inside an agent sandbox is reported as such instead of "Not logged in" ([#2743](https://github.com/entireio/cli/pull/2743))
- `entire review` reports why a Pi reviewer failed, and no longer fails a Claude Code reviewer on non-assistant stream events ([#2697](https://github.com/entireio/cli/pull/2697), [#2699](https://github.com/entireio/cli/pull/2699))
- `entire repo clone` of a released `/gh/` address names the clone command for the repo's new `/et/` path ([#2691](https://github.com/entireio/cli/pull/2691))
- `entire dispatch --local` no longer suggests `--repos`, which local mode refuses ([#2677](https://github.com/entireio/cli/pull/2677))
- Activity "today" and "yesterday" labels are correct across DST changes ([#2690](https://github.com/entireio/cli/pull/2690))

### Housekeeping

- Agent capabilities all resolve through `As*` helpers, guarded against drift from the `DeclaredCaps` list ([#2028](https://github.com/entireio/cli/pull/2028))
- Removed about 2,400 lines of dead and test-only code ([#2707](https://github.com/entireio/cli/pull/2707))
- Per-commit `git-remote-entire` builds stamp their commit into the version ([#2700](https://github.com/entireio/cli/pull/2700))
- E2E decides prompting from real agent signals, and the Vogon canary runs on Windows ([#2731](https://github.com/entireio/cli/pull/2731))
- CI uses the official Codex and Copilot installers on Unix ([#2714](https://github.com/entireio/cli/pull/2714))
- Test fixes: OpenCode dependency cache rebuilds, Antigravity generation test isolation, time-relative pending-preview fixtures ([#2706](https://github.com/entireio/cli/pull/2706), [#2709](https://github.com/entireio/cli/pull/2709), [#2770](https://github.com/entireio/cli/pull/2770))
- Trail-review runner reports every issue in one pass ([#2771](https://github.com/entireio/cli/pull/2771))
- Agent instructions clarify the trail findings check ([#2675](https://github.com/entireio/cli/pull/2675))
- Dependency updates ([#2719](https://github.com/entireio/cli/pull/2719), [#2763](https://github.com/entireio/cli/pull/2763))

### Thanks

Thanks to @mvanhorn for making the shared HTTP transport honor proxy environment variables, to @wernerkasselman-au for responsibly reporting the HTTPS-to-HTTP downgrade paths, and to @ChetanReddyC for privately reporting that summary generation passed transcript content to a tool-enabled agent!

## [0.11.4] - 2026-10-06

### Breaking changes and migrations

- `entire repo mirror get` is removed; `entire repo view` is now the one repository view for both forges, listing name, visibility and every cluster holding a copy with its role, clone URL and status. It takes `/et/<project>/<repo>`, `/gh/<owner>/<repo>` or an `entire://` clone URL; the repo ULID and bare name with `--project` are no longer accepted. The CLUSTER column now prints the public host that `--cluster` accepts, and primary and mirror rows share one status vocabulary (`ready`, `processing`) ([#2547](https://github.com/entireio/cli/pull/2547))
- A trailing `.git` is never part of a repo name: every ref parser drops it, so `/et/p/foo` and `/et/p/foo.git` address one repository, and `entire repo create` refuses names ending in `.git` in any letter case. This reverts the 0.11.2 rule that treated the suffix as part of a native repo name ([#2616](https://github.com/entireio/cli/pull/2616), [#2630](https://github.com/entireio/cli/pull/2630))

### Added

- `entire checkpoint explain` exposes subagent task records and the full session token breakdown (`subagent_tokens`, `subagent_tokens_complete`, `api_call_count`) ([#2649](https://github.com/entireio/cli/pull/2649))
- Hidden `entire checkpoint create [session-id]` writes a checkpoint from a session that changed no files (research, planning, review), which previously never produced one ([#2632](https://github.com/entireio/cli/pull/2632))
- `entire agent-help <plugin>` delegates to an installed `entire-<plugin>` command's own `agent-help` ([#2599](https://github.com/entireio/cli/pull/2599))
- `entire trail create --repo` creates a trail through the API alone, without a local clone; `--title`, `--base` and `--branch` (or `--no-branch`) are required and the branch must already exist on the repo ([#2622](https://github.com/entireio/cli/pull/2622))
- Project and repo grant lists show account display names, as org member lists already did ([#2614](https://github.com/entireio/cli/pull/2614))
- `entire repo mirror add` also suggests the `entire repo remote add origin --override` command to repoint an existing checkout at the new mirror ([#2600](https://github.com/entireio/cli/pull/2600))
- A committed `checkpoint_remote` rejected by the ownership check is now reported to the user, with an offer to claim it when the store is theirs, instead of only a warning in `.entire/logs` ([#2521](https://github.com/entireio/cli/pull/2521))

### Changed

- Org names resolve against the caller's own org list instead of the server's global name lookup; when several of your orgs share a name, the CLI lists them and asks for the ULID ([#2601](https://github.com/entireio/cli/pull/2601))
- Google handles printed as `google:<id>` by `entire auth status` are now accepted as grantees, and org member names are shown in grant output ([#2603](https://github.com/entireio/cli/pull/2603))
- `entire trail delete` now fails with a pointer to `entire trail update --status closed`, since the server no longer allows deleting trails. The command is hidden but stays registered so existing scripts get the guidance ([#2666](https://github.com/entireio/cli/pull/2666))

### Fixed

- `entire review` no longer loads execution-capable agent config from the reviewed checkout: Claude Code ignores project settings, hooks, MCP servers, commands and skills; pi ignores project-local extensions; Codex runs `--target` reviews with the checkout marked untrusted ([#2598](https://github.com/entireio/cli/pull/2598))
- Claude Code turns that end on an API error (`StopFailure`: rate limit, overload, auth or billing failure, max output tokens) now end the turn, instead of leaving the session `ACTIVE` until the next prompt. Existing installs need to re-run `entire enable` to add the new hook; until then `entire doctor` reports the Claude Code hook config as outdated ([#2656](https://github.com/entireio/cli/pull/2656))
- Session resume, attach and transcript lookup honor each agent's home relocation variable (`CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `COPILOT_HOME`, `FACTORY_HOME_OVERRIDE`, pi's dirs), including a `CLAUDE_CONFIG_DIR` set in Claude's own settings. Relative values are refused and reported by `entire status` ([#2375](https://github.com/entireio/cli/pull/2375))
- Subagent capture: Claude Code background subagents now reach checkpoints, task records carry token usage, files and Codex completion before commit, Codex child transcripts resolve when the parent commits before its own Stop, and an aborted Codex turn counts as ended ([#2644](https://github.com/entireio/cli/pull/2644), [#2647](https://github.com/entireio/cli/pull/2647), [#2645](https://github.com/entireio/cli/pull/2645), [#2652](https://github.com/entireio/cli/pull/2652))
- Read-only review sessions are no longer condensed into another session's mid-turn commit ([#2617](https://github.com/entireio/cli/pull/2617))
- Commits redone after a `git reset` keep the dropped commits' `Entire-Checkpoint` trailers, so the session stays on the trail ([#2582](https://github.com/entireio/cli/pull/2582))
- OPF redaction splits entities that span two batched leaves instead of dropping them, which previously left both unredacted under `Entire-OPF-Applied: true` ([#2624](https://github.com/entireio/cli/pull/2624))
- `review_prompt` and `investigate_topic` in checkpoint `metadata.json` are redacted like prompts ([#2596](https://github.com/entireio/cli/pull/2596))
- Redaction no longer replaces Claude Code tool-use ids or Codex `agent_message` ciphertext with `REDACTED` ([#2648](https://github.com/entireio/cli/pull/2648))
- Checkpoint ref push fallback is bounded to two minutes or five consecutive failures, unpushed refs stay queued and rotate so later refs get a turn, and fetch errors keep their underlying cause ([#2522](https://github.com/entireio/cli/pull/2522))
- Protocol v2 pushes through `git-remote-entire` declare their size, so an oversized push is refused up front with a clear 413 message instead of uploading fully and failing with `the remote end hung up unexpectedly` ([#2625](https://github.com/entireio/cli/pull/2625))
- Missing-checkpoint errors name the refs where the checkpoint can actually live under the configured backend, instead of always suggesting a fetch of `entire/checkpoints/v1` ([#2620](https://github.com/entireio/cli/pull/2620))
- `entire import` derives ULID checkpoint IDs under the git-refs backend ([#2609](https://github.com/entireio/cli/pull/2609))
- On Windows, `entire status` and `entire doctor` no longer report approved Codex hooks as needing approval ([#2607](https://github.com/entireio/cli/pull/2607))
- `entire search` and `entire dispatch` work from an Entire-native clone instead of failing with "remote is not a GitHub repository": the default scope comes from the origin's forge (`et/…` or `gh/…`), so a native repo and a same-named GitHub mirror stay distinct. `entire search` with `--repo`, `repo:` or `--all-repos` no longer requires a readable origin, and the `entire dispatch` wizard now discovers native checkouts ([#2639](https://github.com/entireio/cli/pull/2639), [#2667](https://github.com/entireio/cli/pull/2667))
- `entire session adopt` validates declared subagent transcript paths against the agent's session directory and clears paths it cannot verify, instead of copying them unchecked into checkpoints ([#2655](https://github.com/entireio/cli/pull/2655))

### Housekeeping

- Local commit and reference reads use go-git ([#2590](https://github.com/entireio/cli/pull/2590))
- Cluster discovery drops the unused jurisdiction audience fields and requirement ([#2602](https://github.com/entireio/cli/pull/2602))
- Command-layer tests pin refusal of off-manifest 421 redirects ([#2500](https://github.com/entireio/cli/pull/2500))
- Control-plane E2E login handles the new sign-in provider picker ([#2629](https://github.com/entireio/cli/pull/2629))

## [0.11.3] - 2026-09-25

### Breaking changes and migrations

- Gemini CLI support is removed: `entire configure --agent gemini`, Gemini hook capture, the Gemini review runner and summary provider, session import and resume, and Gemini skill setup are gone. Entire hooks already installed in `.gemini/settings.json` now exit silently without recording anything; `entire doctor` and `entire disable --uninstall` remove them. Checkpoints recorded from earlier Gemini CLI sessions remain readable by `entire explain` and summaries. Antigravity CLI (below) is its successor ([#2570](https://github.com/entireio/cli/pull/2570))
- `entire repo remote` has one verb: `repo remote use` becomes `repo remote add <remote-name> [repo]`, which refuses an occupied remote name unless `--override` is passed (re-adding the same URL is a no-op). `repo remote url` and `--upstream` are removed; `entire repo mirror get` lists clone URLs per cluster. No compatibility aliases ([#2548](https://github.com/entireio/cli/pull/2548))
- `entire repo access` is removed. `entire repo grant list` now answers for both forges: `/et/` refs show the repo's grants and `/gh/` refs show the mirror's GitHub collaborators. `repo grant add|remove` refuse `/gh/` refs and point to GitHub ([#2517](https://github.com/entireio/cli/pull/2517))
- `entire auth token --jurisdiction` is deprecated and now fails with a migration hint. The plain `entire auth token` output is accepted directly at every entire-api cell, so drop the flag; the jurisdiction token exchange is removed from the CLI ([#2584](https://github.com/entireio/cli/pull/2584))

### Added

- Antigravity CLI (`agy`) agent integration (preview): lifecycle hooks, transcript decoding, native token counts via a `title` tee, review-skill discovery and resume tracking. Note: agy writes its transcript after `Stop`, so first-turn mid-turn commits can produce a files/prompt-only checkpoint and mid-turn commits record zero tokens until the next condensation; tracking is silent inside agy, use `entire status` ([#1287](https://github.com/entireio/cli/pull/1287))
- `entire org invite send|list|revoke` invites an email address to an organization, reaching people who have never signed in. The invitee accepts through the emailed link ([#2561](https://github.com/entireio/cli/pull/2561), [#2575](https://github.com/entireio/cli/pull/2575))
- `entire repo clone --nearest` measures latency to each available cluster and picks the fastest, without `--cluster` or a terminal ([#2571](https://github.com/entireio/cli/pull/2571))
- `entire org|project|repo grant add|remove` offer an interactive multi-select of grantees when the grantee is omitted on a terminal, with a role per grantee for `add` ([#2513](https://github.com/entireio/cli/pull/2513))
- `entire trail show` surfaces the backend's mergeability snapshot in text and `--json` ([#2593](https://github.com/entireio/cli/pull/2593))
- Windows `entire.exe` and `git-remote-entire.exe` embed PE version metadata, so Explorer and `Get-Command` report the real version instead of 0.0.0.0 ([#2503](https://github.com/entireio/cli/pull/2503))

### Changed

- `entire auth status` is condensed to a verdict line and a few rows, with humanized timestamps and `user` shown as the provider-qualified handle usable in `grant` commands. `--sessions` prints the full session table with the current CLI session marked, and `--json` is supported ([#2512](https://github.com/entireio/cli/pull/2512))
- Non-interactive cluster selection for `repo clone` and `repo remote add` defaults to the repo's primary cluster instead of failing when a repo has several placements ([#2548](https://github.com/entireio/cli/pull/2548))

### Fixed

- Commits squashed locally with `git merge --squash` and a custom message keep the squashed commits' `Entire-Checkpoint` trailers. Inherited trailers are treated as links and never condensed into, and post-commit no longer writes pending work into an older checkpoint when a commit carries several trailers ([#2574](https://github.com/entireio/cli/pull/2574), [#2594](https://github.com/entireio/cli/pull/2594))
- Hooks no longer delete live idle sessions. Previously a hook in any worktree could remove a healthy IDLE session after a linked commit, re-initializing it from scratch and leaving a commit in the gap with no session ([#2573](https://github.com/entireio/cli/pull/2573))
- Condensation no longer resets the session-wide token totals shown by `entire status` and `entire session tokens` to the per-checkpoint usage ([#2383](https://github.com/entireio/cli/pull/2383))
- Checkpoint sync remote election ignores remotes that only have a `pushurl` and no fetch URL, since Entire cannot read checkpoint history from them ([#2370](https://github.com/entireio/cli/pull/2370))
- Remotes written as `git+ssh://` or `ssh+git://` are recognized as SSH, so checkpoint URL derivation and token handling work for them ([#2563](https://github.com/entireio/cli/pull/2563))
- Git subprocesses that target a specific repository strip an inherited `GIT_COMMON_DIR`, which could otherwise make them read another repository's shared git data ([#2310](https://github.com/entireio/cli/pull/2310))
- Adding an external agent through the interactive flow writes only to the settings file being edited, instead of copying merged project and local settings across scopes ([#2192](https://github.com/entireio/cli/pull/2192))
- A symbolic-ref rejection from ref compare-and-swap is no longer misreported as a retryable lock error ([#2304](https://github.com/entireio/cli/pull/2304))

### Housekeeping

- Literal branch names are validated with go-git instead of `git check-ref-format`, with characterization tests pinning native Git behavior ahead of further go-git migration ([#2579](https://github.com/entireio/cli/pull/2579), [#2572](https://github.com/entireio/cli/pull/2572))
- Removed Pi's unused active-session cache file ([#2238](https://github.com/entireio/cli/pull/2238))
- E2E fixes: Codex runs without its app-server daemon (0.157+) and waits on the composer rather than the startup dialog, pinned to `gpt-6-luna`; agent installs retry and the Antigravity leg is authenticated; the control-plane suite is fixed and now runs on PRs ([#2591](https://github.com/entireio/cli/pull/2591), [#2567](https://github.com/entireio/cli/pull/2567), [#2569](https://github.com/entireio/cli/pull/2569), [#2581](https://github.com/entireio/cli/pull/2581), [#2565](https://github.com/entireio/cli/pull/2565), [#2578](https://github.com/entireio/cli/pull/2578))
- Bumped posthog-go to 1.25.3 ([#2587](https://github.com/entireio/cli/pull/2587))
- Added the v0.11.2 changelog ([#2562](https://github.com/entireio/cli/pull/2562))

### Thanks

Thanks to @MuskanPaliwal for fixing session token totals reset by condensation, pushurl-only checkpoint remote election, `GIT_COMMON_DIR` leaking into targeted git commands, settings-scope leaks when adding external agents, symbolic-ref error classification, and removing Pi's unused session cache! Thanks to @jaysomani for embedding Windows version metadata in the binaries!

## [0.11.2] - 2026-09-23

### Changed

- Trail, review, thread and watch requests follow the RFD-026 cell contract (snake_case payloads, bracket filters, cursor pagination, dotted watch event names). `--json` output keeps its existing keys. `entire trail finding list` replaces `--offset` with `--cursor` and returns `next_cursor` alongside `has_more` when another page exists ([#2507](https://github.com/entireio/cli/pull/2507))

### Fixed

- A trailing `.git` in a native repository reference is now part of the repo name instead of being stripped. Previously `entire repo delete /et/<project>/foo.git` could delete a sibling repo named `foo`, and repo-scoped commands inside a clone of `foo.git` targeted `foo`. Confirmation lines now show the repository the server resolved, `repo create` accepts `.git` names as the API does, and dot-only owner or repo names are rejected ([#2557](https://github.com/entireio/cli/pull/2557))
- `ENTIRE_CHECKPOINT_TOKEN` is only attached when the checkpoint remote uses a direct git transport. `entire://` and `file://` remotes are used as configured and are never rewritten into credentialed HTTPS URLs ([#2558](https://github.com/entireio/cli/pull/2558))
- Session IDs containing surrounding whitespace, trailing periods, ASCII control characters or Windows reserved device names are rejected on every OS. Unsafe checkpoint metadata is refused before session files are resolved or restored, and external-agent session references are checked against the repository session store before `write-session` runs ([#2405](https://github.com/entireio/cli/pull/2405))

### Housekeeping

- Removed `filtered_fetches` from this repository's `.entire/settings.json` ([#2560](https://github.com/entireio/cli/pull/2560))

### Thanks

Thanks to @wernerkasselman-au for responsibly reporting the session ID path validation issue!

## [0.11.0] - 2026-09-22

### Breaking changes and migrations

- Control-plane commands are renamed without compatibility aliases. `auth use` is now `auth switch`, `repo get` is `repo view`, `repo visibility set` is `repo edit --visibility`, `repo list <project>` takes `--project`, `repo mirror create|use` become `repo mirror add` and `repo remote use`, and `repo mirror collaborators list` becomes `repo access list`; positional cluster arguments become `--cluster`. `entire grant <noun> <verb>` becomes `entire <noun> grant <verb>`. Update scripts using the old spellings ([#2502](https://github.com/entireio/cli/pull/2502), [#2490](https://github.com/entireio/cli/pull/2490))
- `entire logout` processes every saved login and revokes CLI sessions on other machines too. Older servers fall back to revoking only the current session. Browser and web sessions remain active unless `--everywhere` is passed. `--all-contexts` is removed, explicit `--context` is rejected, and Ctrl-C stops the sweep ([#2510](https://github.com/entireio/cli/pull/2510), [#2539](https://github.com/entireio/cli/pull/2539))
- `entire enable` initializes repositories locally without creating or pushing a GitHub remote. `--repo-name`, `--repo-owner`, `--repo-visibility`, `--no-github` and `--push` are removed; publish separately. Git initialization, identity setup and the optional initial commit are unchanged ([#2485](https://github.com/entireio/cli/pull/2485))
- Mirror creation always uses the asynchronous workflow. Remove the retired `async_mirror_requests` key from settings files; strict decoding rejects it ([#2267](https://github.com/entireio/cli/pull/2267))
- `entire investigate` moves to the [entire-investigate](https://github.com/entireio/entire-investigate) plugin. Install with `entire plugin install investigate` or accept the install prompt; existing flags are unchanged. Copy the old `investigate` settings object into `.entire/investigate.local.json`; legacy settings blocks are ignored ([#2515](https://github.com/entireio/cli/pull/2515))

### Added

- Native repository references (`/et/<project>/<repo>`) are supported by `repo view`, `delete`, `visibility`, `protection`, `grant` and `checkpoint explain --repo`. Ambiguous bare `owner/repo` references are rejected with forge-qualified suggestions. `entire dispatch --repos` also accepts native repos and sends forge-qualified slugs ([#2387](https://github.com/entireio/cli/pull/2387), [#2247](https://github.com/entireio/cli/pull/2247), [#2396](https://github.com/entireio/cli/pull/2396), [#2553](https://github.com/entireio/cli/pull/2553))
- `entire repo mirror` supports native repositories. `repo clone` and `repo remote url` offer an interactive choice of the home cluster and ready native mirrors. Non-interactive runs use the primary cluster unless `--cluster <host>` is supplied; GitHub mirrors use the same selection flow ([#2516](https://github.com/entireio/cli/pull/2516), [#2529](https://github.com/entireio/cli/pull/2529), [#2546](https://github.com/entireio/cli/pull/2546))
- `entire cluster list` shows regions, cluster slugs and validated hosts for use with commands such as `org create --region` and `repo clone --cluster` ([#2480](https://github.com/entireio/cli/pull/2480))
- `entire repo remote url <repo>` prints a repository's git remote URL and nothing else, so an existing local checkout can be connected with `git remote add entire "$(entire repo remote url /et/project/repo)"`. It works outside a git checkout and keeps placement prompts on stderr ([#2492](https://github.com/entireio/cli/pull/2492))
- `entire repo protection list|add|remove` manages branch protection rules. Empty results distinguish unprotected native repositories from GitHub mirrors whose rules are managed upstream ([#2344](https://github.com/entireio/cli/pull/2344))
- `entire auth switch` without an argument offers a saved-context picker. It and `auth contexts` consistently mark the active context ([#2326](https://github.com/entireio/cli/pull/2326), [#2347](https://github.com/entireio/cli/pull/2347))
- Subagent tracking for Codex and Copilot CLI. Codex reports child token totals only with exact coverage. Copilot supports modern agent IDs and unambiguous name matching on 1.0.63; task records explain when child transcripts are unavailable ([#2209](https://github.com/entireio/cli/pull/2209), [#2341](https://github.com/entireio/cli/pull/2341))
- `entire enable` asks which git remote should receive checkpoints, and `--checkpoint-push-remote <name>` selects one non-interactively. The override is written to `.entire/settings.local.json` only, leaving automatic election in place when you keep the current destination ([#2345](https://github.com/entireio/cli/pull/2345))
- `entire configure --checkpoint-remote` accepts `gitlab:<owner>/<repo>`. Mirror push-through, the trails API, issue linking and entire.io checkpoint discovery remain GitHub-only ([#2528](https://github.com/entireio/cli/pull/2528))
- OpenCode can generate summaries and tailor runners: `entire configure --summarize-provider opencode` works for `checkpoint explain --generate` and `runner setup`. The adapter runs in a temporary directory with a dedicated tool-denying agent and sharing disabled ([#2361](https://github.com/entireio/cli/pull/2361))
- `entire graph` offers to install the Graph plugin on demand, with confirmation and progress on stderr. Non-interactive runs print an `entire plugin install graph` hint; stdout remains reserved for plugin output ([#2324](https://github.com/entireio/cli/pull/2324))
- `entire repo create` waits up to 10 minutes for provisioning by default. `--no-wait` skips waiting; `--wait-timeout` changes the limit. If readiness cannot be confirmed, the command prints the created repository and recovery instructions and exits nonzero. `repo view` reads registry details by default; pass `--authoritative` to check provisioning status ([#2483](https://github.com/entireio/cli/pull/2483))
- `entire enable` fills missing repo-local git identity fields from the verified Entire profile without overwriting configured values. It signs in when needed, or provides `ENTIRE_TOKEN` guidance in detected automation ([#2415](https://github.com/entireio/cli/pull/2415))
- `entire login` automatically uses device-code authentication on Linux and BSD without a graphical display, including headless sessions not detected as SSH. WSL and an explicit `BROWSER` are excluded ([#2504](https://github.com/entireio/cli/pull/2504))
- Nightly smoke tests install published artifacts on Linux, macOS and Windows and verify agent checkpointing. A stable-install job also tests the documented Homebrew command ([#2159](https://github.com/entireio/cli/pull/2159), [#2409](https://github.com/entireio/cli/pull/2409))
- A control-plane E2E suite covers device-flow login and organization, project and repository lifecycle operations without a coding agent, using isolated credentials and automatic resource cleanup ([#2411](https://github.com/entireio/cli/pull/2411))

### Changed

- Data-API commands and links follow `ENTIRE_TOKEN` or the selected login's environment rather than defaulting to production. `entire api --to cell` and `-j <jurisdiction>` use that login's cluster catalog. Commands acting as a saved login announce the context on stderr when multiple logins exist ([#2509](https://github.com/entireio/cli/pull/2509), [#2414](https://github.com/entireio/cli/pull/2414), [#2538](https://github.com/entireio/cli/pull/2538))
- `entire --context X` propagates to child processes through `ENTIRE_CONTEXT`, fixing inconsistent login selection in `repo clone`, `resume`, `explain` and `trail create`. Unknown context names are rejected before spawning children ([#2413](https://github.com/entireio/cli/pull/2413))
- `entire status --json` reports one entry per session, with `session_id`, `worktree_path` and `branch`, instead of collapsing sessions for the same agent ([#2363](https://github.com/entireio/cli/pull/2363))
- The hidden `entire checkpoint policy` command and its enforcement are removed. Its policy ref used a server-reserved namespace and could block repository mirroring ([#2508](https://github.com/entireio/cli/pull/2508))
- Redaction and transcript reads use less memory and avoid repeated searches for duplicate findings. Redaction output and fingerprints are unchanged ([#2291](https://github.com/entireio/cli/pull/2291))
- Agents no longer display a Preview suffix during setup. `Agent.IsPreview` and the external-agent `info` field `is_preview` are removed; external agents still emitting the field remain compatible ([#2554](https://github.com/entireio/cli/pull/2554))
- Removed an unreachable wrong-cluster hint from `git-remote-entire` and outdated semantic-search rollout wording ([#2384](https://github.com/entireio/cli/pull/2384), [#2366](https://github.com/entireio/cli/pull/2366))

### Fixed

- Imported checkpoints, including onboarding imports, carry a validated anchor commit to prevent hydration failures. The anchor must be a full hex commit ID; validation also applies to `--dry-run`. Existing imports are not repaired ([#2491](https://github.com/entireio/cli/pull/2491))
- Fixed missing `factoryai-droid` checkpoints on Windows by installing native `cmd.exe` hook wrappers, including on hosts with Git Bash ([#2349](https://github.com/entireio/cli/pull/2349))
- Managed plugin executables work on Windows without symlinks. Fixed the hardlink fallback on all platforms ([#2371](https://github.com/entireio/cli/pull/2371))
- Interactive prompts use native Windows console handles. Plugin confirmations no longer require an extra keypress to close the prompt ([#2333](https://github.com/entireio/cli/pull/2333), [#2481](https://github.com/entireio/cli/pull/2481))
- Commands run through Cursor's or OpenCode's shell tools no longer show unattended interactive prompts ([#2317](https://github.com/entireio/cli/pull/2317))
- Already-committed files are no longer checkpointed again at turn-end. Comparisons against HEAD respect `autocrlf`, `.gitattributes` and Git LFS without refreshing the index ([#2482](https://github.com/entireio/cli/pull/2482), [#2336](https://github.com/entireio/cli/pull/2336), [#2372](https://github.com/entireio/cli/pull/2372))
- `entire doctor` respects a valid checkpoint push remote, and `status` correctly reports disabled session pushing. Checkpoint fetches retain the selected read remote, fixing missing metadata and transcripts in clones with inherited checkpoint-remote settings ([#2329](https://github.com/entireio/cli/pull/2329), [#2337](https://github.com/entireio/cli/pull/2337), [#2342](https://github.com/entireio/cli/pull/2342))
- Rejected checkpoint pushes preserve the remote's explanation, including secret-scanning and repository-rule failures. Confirmed policy and hook rejections no longer trigger speculative fetch/replay or get mislabeled as divergence ([#2488](https://github.com/entireio/cli/pull/2488), [#2514](https://github.com/entireio/cli/pull/2514))
- `entire session current` uses agent session IDs and process ancestry instead of selecting the most recently active session, avoiding misidentification across worktrees and nested agents. Ambiguous matches are reported explicitly. `session adopt` does not yet enforce caller identification ([#2322](https://github.com/entireio/cli/pull/2322))
- `entire status` no longer deletes stale records or finalizes exited sessions while reading them. Cleanup remains with `doctor` and the session sweeper ([#2363](https://github.com/entireio/cli/pull/2363))
- Mid-turn commits record subagent tokens even when no shadow branch is resolved. Totals remain checkpoint-scoped rather than repeating cumulative usage ([#2334](https://github.com/entireio/cli/pull/2334))
- Checkpoints remain visible in `checkpoint list` and `explain` when a case-insensitive filesystem changes the casing of a shard directory ([#2403](https://github.com/entireio/cli/pull/2403))
- Native repositories shared by a direct pull grant resolve by `/et/` path without requiring project-level access. This fixes cloning and name resolution for repository management and cell-routing commands; each operation still requires its own permissions ([#2543](https://github.com/entireio/cli/pull/2543))
- Unsupported summary providers produce an actionable error listing supported agents. `entire doctor` also detects invalid provider settings ([#2359](https://github.com/entireio/cli/pull/2359))
- `entire logout` and `auth status` no longer count `null` or nameless entries in `contexts.json` as saved logins ([#2511](https://github.com/entireio/cli/pull/2511))
- Shell completion installation and E2E transcript writes report file-close errors instead of silently accepting potentially incomplete writes ([#2357](https://github.com/entireio/cli/pull/2357))
- Optimized the duplicate-key scan added in [#2321](https://github.com/entireio/cli/pull/2321) for large JSON objects while preserving unconditional detection ([#2348](https://github.com/entireio/cli/pull/2348))

### Security

- Restored the cross-host redirect guard on cross-jurisdiction token exchanges after a regression between [#2224](https://github.com/entireio/cli/pull/2224) and [#2235](https://github.com/entireio/cli/pull/2235). This prevents redirects from forwarding login tokens to another host or accepting substituted tokens. Exchange URL validation remains in place ([#2261](https://github.com/entireio/cli/pull/2261))
- Git hook installation uses confined filesystem operations, rejects symlinked hook directories and preserves foreign symlinked hooks. `doctor` reports unsafe hook directories. External summary-provider discovery requires the `external_agents` grant, and branch-name validation is strengthened ([#2315](https://github.com/entireio/cli/pull/2315))
- JSONL redaction verifies replacements even when strings use alternate JSON encodings, falling back to structural rewriting or failing closed. Custom investigate and review prompts also require trusted settings before being passed to agents with approvals disabled ([#2321](https://github.com/entireio/cli/pull/2321))
- GitHub Actions jobs declare explicit least-privilege token permissions. CodeQL scanning is limited to languages used in this repository ([#2354](https://github.com/entireio/cli/pull/2354), [#2355](https://github.com/entireio/cli/pull/2355))

### Housekeeping

- Repository instructions are split into a compact `CLAUDE.md` and task-specific development references, with tests enforcing the root-file size budget and local documentation links. `AGENTS.md` remains a symlink ([#2506](https://github.com/entireio/cli/pull/2506))
- Homebrew installation uses a single fully qualified cask command compatible with Homebrew 6's tap trust. The copyable command no longer includes a comment that fails in default interactive zsh. Requires Homebrew 6.0.10+ ([#2409](https://github.com/entireio/cli/pull/2409), [#2505](https://github.com/entireio/cli/pull/2505))
- Updated Go from 1.26.6 to 1.27.1 and golangci-lint from 2.11.3 to 2.13.2, resolving findings from the updated linters ([#2356](https://github.com/entireio/cli/pull/2356))
- Dependency bumps: `gofrs/flock`, `mattn/go-runewidth`, `posthog/posthog-go`, `golang.org/x/crypto`, `golang.org/x/mod`, `golang.org/x/sync`, `golang.org/x/sys`, and `aws-actions/configure-aws-credentials` ([#2314](https://github.com/entireio/cli/pull/2314), [#2325](https://github.com/entireio/cli/pull/2325), [#2530](https://github.com/entireio/cli/pull/2530))
- All E2E agent runners honor `E2E_TIMEOUT` and per-test prompt timeouts. Malformed timeout values produce an error ([#2113](https://github.com/entireio/cli/pull/2113))
- Consolidated E2E workflows with agent and test-regex selection. Nightly smoke failures now mark the individual agent's step as failed ([#2353](https://github.com/entireio/cli/pull/2353), [#2377](https://github.com/entireio/cli/pull/2377))
- Codex E2E tests no longer use the retired `gpt-5.4-mini`. Multi-session prompts allow hook-added checkpoint trailers ([#2525](https://github.com/entireio/cli/pull/2525), [#2527](https://github.com/entireio/cli/pull/2527))
- Fixed a terminal-test race, macOS path comparisons and `ENTIRE_TOKEN` test isolation. Redaction fixtures no longer embed a complete AWS-key-shaped value that triggers push protection ([#2526](https://github.com/entireio/cli/pull/2526), [#2339](https://github.com/entireio/cli/pull/2339), [#2489](https://github.com/entireio/cli/pull/2489), [#2544](https://github.com/entireio/cli/pull/2544), [#2542](https://github.com/entireio/cli/pull/2542), [#2389](https://github.com/entireio/cli/pull/2389))
- Removed `.opencode/package-lock.json` from version control and tracked `.opencode/.gitignore` so fresh clones inherit its rules. Removed the repo-local `trail-summary` runner to prevent self-triggered trail-body updates ([#1980](https://github.com/entireio/cli/pull/1980), [#2407](https://github.com/entireio/cli/pull/2407))

### Thanks

Thanks to @KC1706 for fixing checkpoints silently disappearing from `list` and `explain` when a case-insensitive filesystem folds a shard directory's case ([#2403](https://github.com/entireio/cli/pull/2403))!

## [0.10.6] - 2026-09-07

### Added

- A Windows PowerShell installer, `scripts/install.ps1`, works under both Windows PowerShell 5.1 and PowerShell 7: `irm https://entire.io/install.ps1 | iex`. It resolves stable and nightly releases, verifies SHA-256 checksums, installs `entire.exe` and `git-remote-entire.exe`, and delegates to Scoop for stable installs when Scoop is on PATH. Update nudges now print that one-liner — naming the directory the running binary lives in, so the installer replaces it in place — instead of sending you to the GitHub releases page. Install detection is per-OS (brew and mise on unix, Scoop and mise on Windows) and honours relocated install roots ([#2152](https://github.com/entireio/cli/pull/2152), [#2217](https://github.com/entireio/cli/pull/2217))

### Changed

- Reworked `entire runner setup` flags and interaction flow. Interactive setup now asks whether to tailor runners or create generic defaults; `-y` selects tailoring, replacing the deprecated `--run`. `--print-prompt` preserves the previous default behavior, `--defaults-only` creates generic runners, and `--dry-run` previews tailoring without writing files. `--agent <name>` skips provider selection for this run without changing saved settings. Non-interactive use requires an explicit mode ([#2272](https://github.com/entireio/cli/pull/2272), [#2306](https://github.com/entireio/cli/pull/2306))

### Fixed

- `entire trail create` now runs pre-push hooks when pushing the trail branch, allowing existing checkpoints to sync through the normal push path. Hook output and prompts are streamed instead of buffered, so checkpoint sync failures and OPF prompts remain visible ([#2239](https://github.com/entireio/cli/pull/2239))
- `entire trail` commands work against Entire-native repos. Trail resolution discarded the forge and looked up `<owner>/<repo>`, so a native `/et/<project>/<repo>` remote with a same-named legacy GitHub mirror — `entirehq/marvin` — returned the `/gh/` repo's trails. The `et` namespace is now preserved through resolution, native repos are addressed by repository ULID against their home cell, and `list`, `show`, `update`, `delete` and runner trail gathering all follow ([#2245](https://github.com/entireio/cli/pull/2245))
- A named pipe where Entire expects a config file no longer hangs the process. `mkfifo .claude/settings.json` made `entire doctor` block in `openat` until SIGINT, because `open(2)` on a FIFO with no writer waits for one. Every no-follow read now refuses a non-regular leaf before opening it, which covers all nine agents, the plugin manifest, doctor's log readers and the settings loader ([#2308](https://github.com/entireio/cli/pull/2308))
- `entire enable` no longer silently drops Vercel deployment blocking in a repo whose `vercel.json` is an absolute symlink into a monorepo's shared config. `os.Root` refuses an absolute link target unconditionally, even one landing inside the root, and the refusal is not "file not found" — so the check reported `path escapes from parent` and returned false ([#2290](https://github.com/entireio/cli/pull/2290))
- A concurrent checkpoint write can no longer silently discard an OPF rewrite. The OPF paths used go-git's compare-and-swap, which does not take native Git's reference lock, so a native transaction landing afterwards overwrote the rewrite while both reported success. Ref updates now go through a native `git update-ref --stdin` transaction that holds the lock across the symbolic-ref check, with a bounded retry for transient lock contention and a terminal error for a genuine stale value ([#2211](https://github.com/entireio/cli/pull/2211))
- Session and checkpoint file locks revalidate the locked file's inode after acquiring, and retry against the current file if the name has since been replaced ([#2273](https://github.com/entireio/cli/pull/2273))
- `entire doctor` reports a regular file, FIFO, socket or device node where an agent directory belongs. It tested for a symlink and nothing else, so those came back clean while every hook install and `os.Root` open failed on them; a regular file at `.claude` was additionally reported as `NOT READABLE` with a permissions remedy that could not fix it. `.claude/agents/`, `.codex/agents` and `.gemini/agents` are also scanned now, and a worktree root that will not open is reported rather than passing silently ([#2220](https://github.com/entireio/cli/pull/2220), [#2290](https://github.com/entireio/cli/pull/2290))
- The repo docs embedded into the tailoring prompt `entire runner setup` sends to the model are truncated on a rune boundary. The cap is a byte budget applied to text described in characters, so a doc whose 6000th byte landed inside a multi-byte rune put invalid UTF-8 into the prompt. A file that is not UTF-8 to begin with keeps its own bytes rather than being reduced to a truncation marker ([#2307](https://github.com/entireio/cli/pull/2307))

### Security

- The migration command's opt-in "Push N migrated checkpoint ref(s) now?" applies the OpenAI Privacy Filter. With `redaction.openai_privacy_filter.enabled` set, answering yes sent 8-layer content to the remote untagged — the skip outcome without the decision ever being resolved or surfaced, and the opposite safety to answering no, which left the refs queued for the next `git push`, where OPF does run ([#2236](https://github.com/entireio/cli/pull/2236))
- `external_agents` joins `openai_privacy_filter.command` behind the settings trust gate: it is honored only from a verified-untracked `.entire/settings.local.json`, because it grants execution of every `entire-agent-*` binary on `$PATH` and a committed one-line JSON diff does not read as executable to a reviewer. Rejection is a downgrade with the reason surfaced by `entire status`, not a hard error. Every `$PATH` scanner now returns only absolute entries, and the external-agent runner refuses a non-absolute binary path before spawning — Go's own `ErrDot` protection does not reach a scanner that resolves by glob, and the scanner executes what it finds ([#2268](https://github.com/entireio/cli/pull/2268))
- Pi's `.pi/extensions/entire/` is created, read, written and removed through the worktree anchor like the other eight agents, so a repository shipping a symlinked `.pi` no longer has `entire enable` install through it — and uninstall `RemoveAll` through it — without the user ever naming pi, which matters because pi is auto-detected. The uninstall guard is stated positively as "a directory Entire named" rather than as a blocklist, so an agent whose config sits one level below its root cannot reach `RemoveAll` on the user's own config ([#2220](https://github.com/entireio/cli/pull/2220), [#2290](https://github.com/entireio/cli/pull/2290))

### Housekeeping

- Physical git worktree metadata — git dir, common dir, worktree id — has one owner, `gitrepo.ResolveWorktreeMetadata`, resolved once per open and passed into repository storage, alternates inspection and reftable inspection. The checkpoint package's duplicate traversal, its `git rev-parse --git-common-dir` subprocess, and the mutex and cache compensating for it are deleted; inspection errors now reach the caller instead of reading as "feature absent" ([#2241](https://github.com/entireio/cli/pull/2241), [#2254](https://github.com/entireio/cli/pull/2254))
- The `e2e-tests (opencode)` leg is green again and runs in 469s rather than timing out at 1266s. opencode forks a background 27-package plugin install for every `.opencode` directory it finds and then blocks on all of them with no timeout and no output, so each of the ~40 fresh test repos paid it — in-process via `@npmcli/arborist`, measured at 5m00.9s against `npm install`'s 3s for the identical tree. The tree is now built once and seeded into each repo, and opencode's own logs are collected into the artifacts, which is what made the diagnosis possible ([#2270](https://github.com/entireio/cli/pull/2270))
- Test fixes for failures that named the wrong cause: a leaked goroutine in the reentrant-clear test panicked the whole `strategy` package run from a `t.Errorf` after completion; `TestRootBasesAreTrusted` accused its own detection pattern of going stale when git was configured to colorize into a pipe; the versioncheck probe tests read the host's mise and Scoop roots, and three unix-only tests were untagged. Brew-before-mise probe precedence is now pinned, since it decides whether a user with both installs is told to run `brew upgrade` ([#2266](https://github.com/entireio/cli/pull/2266), [#2309](https://github.com/entireio/cli/pull/2309), [#2311](https://github.com/entireio/cli/pull/2311))

### Thanks

Thanks to @MuskanPaliwal for serializing OPF ref updates against native git's reference lock, and for splitting git metadata resolution onto a single canonical owner!

Thanks to @Rohitkanithi for the flock inode revalidation!

## [0.10.5] - 2026-09-03

### Changed

- Mirror creation goes through the control plane's async request routes by default, reporting queued, placing, and cloning progress instead of holding one request open for the whole placement; the `async_mirror_requests` setting it shipped behind in 0.10.4 now defaults on. Opt out with `"async_mirror_requests": false`. In async mode `--wait-timeout` is one deadline across submission, placement, and clone readiness, not clone readiness alone ([#2246](https://github.com/entireio/cli/pull/2246))
- Entire no longer installs a `Read(./.entire/metadata/**)` deny rule into Claude Code's or Factory Droid's permission config, so agents in auto mode stop prompting for permission on ordinary commands. A deny rule is a hard block auto mode's classifier cannot get past, and it matched on the path being named rather than on anything being read, so a recursive grep from the repo root needed hand approval. `entire enable` clears one an older CLI left behind and `entire doctor` repairs it ([#2258](https://github.com/entireio/cli/pull/2258))
- `entire experts --repo <owner>/<repo>` takes the repo id from the placement lookup that already chose its cell, and now tells "not onboarded" apart from "processing placement failed or suspended" instead of guessing at three causes ([#2222](https://github.com/entireio/cli/pull/2222))

### Fixed

- A session's `full.jsonl` is released from `.entire/metadata` once its content has been condensed into a checkpoint. Nothing ever emptied that staging buffer, so transcripts accumulated in the worktree forever after being committed and pushed — 460 MB across 392 session directories in one checkout. Existing files are not reclaimed automatically ([#2258](https://github.com/entireio/cli/pull/2258))
- `git clone entire://<cluster>/…` works again when your active login is on a different federation and exactly one saved login can authenticate that cluster; the CLI uses it and names it on stderr. `--context` and `$ENTIRE_CONTEXT` are unchanged ([#2248](https://github.com/entireio/cli/pull/2248))
- `entire doctor` says it is waiting for a session lock instead of stalling with no output ([#2232](https://github.com/entireio/cli/pull/2232))

### Security

- A cluster's `/.well-known/entire-cluster.json` can no longer advertise login servers outside its own registrable domain. That document decides which saved login's JWT is sent to the host as a bearer, so a hostile cluster naming `foo.auth.entire.io` in `core_urls` was handed a real entire.io token — through `--context`, the active context, and `ENTIRE_TOKEN` alike. Choosing a login *for* you is additionally limited to Entire's own sites ([#2248](https://github.com/entireio/cli/pull/2248))
- `entire checkpoint explain --repo <owner>/<name>` verifies a cell's response is for the repo and checkpoint that were requested before caching or rendering it, and labels the result with the server's own checkpoint ID. A wrong-repo or wrong-checkpoint response would otherwise have rendered as belonging to the repo you asked about ([#2225](https://github.com/entireio/cli/pull/2225))
- Clearing a session's state file takes the same per-session gate every other write to that file takes. A concurrent, properly locked write landing between the "safe to clear" decision and the delete was destroyed silently ([#2232](https://github.com/entireio/cli/pull/2232))
- `docs/security-and-privacy.md` discloses what happens to a pasted image: no redaction pass reads image content, there is no OCR or vision scan, and the outcome is per-agent — unredacted inline base64 on Claude Code, destroyed by the entropy layer on Codex, not stored at all on Cursor ([#2227](https://github.com/entireio/cli/pull/2227))

### Housekeeping

- The cross-jurisdiction HTTP transport (421 follow plus RFC 8693 token exchange) moves to `entireio/auth-go`'s `crossjuris` package, shared with entiredb and entire-ci ([#2235](https://github.com/entireio/cli/pull/2235))

## [0.10.4] - 2026-09-02

### Added

- `entire repo clone /et/<project>/<repo>` clones an Entire-native repo, resolving its home cluster through the control plane. Previously this meant hand-building the `entire://` URL. Every ref names its forge — the bare `<project>/<repo>` shorthand is gone, since nothing in it says which forge was meant — and a ref matching no grammar gets a targeted error instead of one generic message: the rule its project or repo name broke, or, for a bare pair, the forge-qualified refs it could have meant ([#2185](https://github.com/entireio/cli/pull/2185), [#2223](https://github.com/entireio/cli/pull/2223), [#2240](https://github.com/entireio/cli/pull/2240), [#2252](https://github.com/entireio/cli/pull/2252))
- `entire dispatch --jurisdiction <slug>` scopes a cloud dispatch to one region, and the wizard asks for a jurisdiction before the repo picker. A repo placed outside your home region used to fail with a bare "repository not found". The same change fixes cloud dispatch generally: it had been 502ing since ~Aug 20, because the gateway can no longer re-exchange the narrow api-access token ([#2153](https://github.com/entireio/cli/pull/2153))
- `entire enable --search-skill` installs a real Agent Skill on all eight agents. It had scaffolded a dispatchable subagent instead, so nothing appeared in Claude Code's skill list and five agents reported the skill unsupported ([#2198](https://github.com/entireio/cli/pull/2198))
- `entire trail list --json` and `entire trail show --json` expose `original_branch`, so a completed or closed trail that has been unlinked from its branch can still be matched to its worktree ([#2142](https://github.com/entireio/cli/pull/2142))
- Mirror creation can go through the control plane's async request routes, reporting queued, placing, and cloning progress instead of holding one request open for the whole placement. Opt in with `"async_mirror_requests": true`; default off ([#2207](https://github.com/entireio/cli/pull/2207))

### Changed

- `entire runner setup` scaffolds six runners instead of seven. `trail-review-focus` writes neither a trail body nor a monitor, so entire-api's push admission rule rejects it before launch every time — it has never run anywhere, nothing consumes its output, and its failures buried real runner problems in the same query ([#2221](https://github.com/entireio/cli/pull/2221))

### Security

- `.entire` must be a real directory, and the entries directly inside it regular files or directories. A file or symlink at that path was previously read and written through, redirecting settings, transcripts, and logs. Settings are additionally never read through a link at the read itself, since eighteen call sites reach `settings.Load` without passing the pre-run guard ([#2154](https://github.com/entireio/cli/pull/2154), [#2156](https://github.com/entireio/cli/pull/2156))
- Filesystem operations are confined to `os.Root` anchors, one per tree Entire addresses with names it does not control — session and tool-use IDs, investigation run IDs, `git status` output, and checkpoint tree entries fetched from a remote. Symlinks are refused beneath an anchor, path components are pinned between check and use, and a guard test keeps new root-opening sites on an allowlist ([#2180](https://github.com/entireio/cli/pull/2180))
- The OAuth token-exchange POST no longer follows cross-host redirects. `subject_token` travels as a POST form field, and Go's default client strips only sensitive headers on a cross-host redirect while copying the body, so a 307/308 pointing at another origin would forward the token there ([#2224](https://github.com/entireio/cli/pull/2224))
- The plugin resolver's fallback path scans absolute `$PATH` entries only. It previously returned the file `exec.LookPath` had declined for sitting under a relative entry, and the path it returned contains a separator, which bypasses Go's `ErrDot` re-check at exec ([#2228](https://github.com/entireio/cli/pull/2228))
- Unattended shadow-branch cleanup requires the worktree-hash suffix, which is present on every branch Entire mints. The optional-suffix pattern also matched hand-created branches, and those have no session-state entry, so they were force-deleted with no merge check on the next push. The interactive `entire clean --all` path is unchanged ([#2230](https://github.com/entireio/cli/pull/2230))
- `entire investigate fix` resolves its findings through the investigation store by validated run ID, rather than reading the manifest's absolute `FindingsDoc` path — which decided which file was read into the launched fix agent's prompt ([#2231](https://github.com/entireio/cli/pull/2231))
- Every `entire investigate` run prints a notice that the agents it spawns run without sandboxing, naming both bypass flags. Only the `--issue-link` path warned before ([#2233](https://github.com/entireio/cli/pull/2233))
- `~/.config/entire` is created `0700`, and an existing directory has its group and other bits cleared. Three callers create it, and the one asking for `0755` fires from the root command's post-run, so it almost always won ([#2163](https://github.com/entireio/cli/pull/2163))

### Fixed

- Concurrent checkpoint writers no longer lose each other's work: persistent ref writes take a per-ref cross-process lock and use Git CAS, retrying from a freshly read parent. A follow-up keeps a repeat migration from taking that lock and running `git update-ref H H` for every already-imported checkpoint ([#1926](https://github.com/entireio/cli/pull/1926), [#2200](https://github.com/entireio/cli/pull/2200))
- `entire review` could hang at "Final judge is consolidating…" past the judge deadline when Codex was the judge. CLI-backed judge and summary providers now stop on context cancellation ([#2140](https://github.com/entireio/cli/pull/2140))
- A commit that ships an `Entire-Checkpoint` trailer no session condensed into now leaves a DEBUG line naming it — the trailer is stamped by one hook and the decision to condense made independently by another, so the divergence was invisible. Amends and sequencer replays are excluded, where the trailer legitimately rides along ([#2119](https://github.com/entireio/cli/pull/2119))

### Housekeeping

- Test runs stop touching the developer's machine, in seven ways found by pointing `HOME` at a throwaway directory and diffing it: a summarize test launched the real `claude` binary while asserting nothing, an auth test wrote lock files into the real user cache, four strategy tests failed outright on a host `init.defaultBranch`, and 55 call sites ran git with the host's config. Git isolation now has one implementation. Two interop hashes gained known-answer vectors, and the E2E canary fails when no agent registered instead of skipping everything and exiting 0 ([#2169](https://github.com/entireio/cli/pull/2169), [#2170](https://github.com/entireio/cli/pull/2170), [#2171](https://github.com/entireio/cli/pull/2171), [#2172](https://github.com/entireio/cli/pull/2172), [#2173](https://github.com/entireio/cli/pull/2173), [#2174](https://github.com/entireio/cli/pull/2174), [#2184](https://github.com/entireio/cli/pull/2184))
- The dead rewind restore path is gone — over 1,800 lines across the restore code, the agent comments still describing it as live, and the session helpers that existed to serve it. What survives is renamed for what it does (`RewindPoint` → `PendingCheckpoint`); no JSON key, flag, or command path ever contained "rewind", so `checkpoint list --pending --json` is byte-identical ([#2178](https://github.com/entireio/cli/pull/2178), [#2186](https://github.com/entireio/cli/pull/2186), [#2187](https://github.com/entireio/cli/pull/2187), [#2189](https://github.com/entireio/cli/pull/2189), [#2191](https://github.com/entireio/cli/pull/2191))
- `README.md` and `docs/security-and-privacy.md` lead with the refs checkpoint backend new repos already default to, and drop claims that were wrong rather than stale: a top-level `entire clone`, `entire resume` and `entire explain`, "can be rewound independently", a `known_hosts` section for fetches that don't use go-git, and a `summary_timeout_seconds` default that doesn't exist ([#2216](https://github.com/entireio/cli/pull/2216))
- `scripts/` is now shellcheck'd, including the `install.sh` served from entire.io and piped into users' shells. The same line's shebang test matched only literal `/bin/sh` and `/bin/bash`, so four `#!/usr/bin/env bash` tasks were skipped too; coverage goes from 18 files to 32 ([#2206](https://github.com/entireio/cli/pull/2206))
- Real-agent E2E is green again after Claude Code's workspace-trust change and Copilot CLI v1.0.81: startup dialogs are keyed on affirmative wording, both the old and new Copilot prompt shapes are recognized, and each interactive Copilot test gets an isolated home ([#2158](https://github.com/entireio/cli/pull/2158))
- `tools/complexity` computes a deterministic per-feature and per-command baseline — complexity, coverage, churn, duplication, and what each command exclusively owns. It is a separate Go module, so its dependencies stay out of the CLI's `go.mod` ([#2194](https://github.com/entireio/cli/pull/2194))
- Go dependencies bumped as a group: bubbles 2.2.1 and posthog-go 1.24.0 ([#2151](https://github.com/entireio/cli/pull/2151))

### Thanks

Thanks to @ChetanReddyC for making concurrent persistent ref updates safe with per-ref locking and Git CAS, @MuskanPaliwal for keeping repeat migrations from re-locking every already-imported checkpoint and for clearing the stale rewind code out of the agent integrations, and @Solarthis for putting `scripts/` — including the install script piped into users' shells — under shellcheck!

## [0.10.3] - 2026-08-27

### Added

- Subagent work now survives into committed checkpoints, for every agent that reports subagent completion: Claude Code, Codex, Cursor, Copilot CLI, and Factory AI Droid. 0.10.2 shipped the in-session half and noted that committed checkpoints still carried no per-subagent data for any agent — this is the durable half. A subagent's work becomes a `task_records` ledger on the parent session, and condensation materializes each record's transcript into `tasks/<tool-use-id>/` inside the parent session's checkpoint, so every checkpoint is self-contained; the ledger, the materializer, and the commit linkage are all agent-agnostic. Commits a subagent makes between the parent's turns link to their session too, instead of shipping with no `Entire-Checkpoint` trailer at all — six of seven commits on a real subagent-driven branch had gone unlinked. The one agent-specific piece is Claude Code's `SubagentStop` hook, now registered: a backgrounded `Task` fires `PostToolUse` at the launch acknowledgment, before the subagent has done anything, so a session that dispatched 29 background agents running 5–18 minutes each had captured nothing but a launch stub per agent. Gemini CLI, OpenCode, and Pi expose no subagent hook and are unchanged ([#2032](https://github.com/entireio/cli/pull/2032), [#2034](https://github.com/entireio/cli/pull/2034))
- An agent's commit links to its session by *who made it*, not by worktree path: the owner fingerprint already recorded at every turn start is matched against the commit hook's own process ancestry, so a commit made in a sibling worktree links automatically with no `entire session adopt`. Nearest ancestor wins for nested agents, host/boot/start-time guards defeat PID reuse, and a human commit typed in the same terminal still never matches. Identity is unioned with worktree matching, never a replacement; on Windows, where the process walk is unavailable, linking is unchanged ([#2013](https://github.com/entireio/cli/pull/2013))
- Zombie sessions self-heal instead of waiting for someone to run `entire doctor`. The session-start hook cheaply detects sessions whose agent died without a stop hook, or that have been sitting on uncondensed checkpoint data for over 24h, and fires a detached `__sweep_sessions` that finalizes and condenses them — one real session had been stuck for 4 days with 60 checkpoints, slowing every commit in the meantime. The hook's own timeout budget is untouched regardless of backlog ([#2029](https://github.com/entireio/cli/pull/2029))
- Teams can choose which secret-scanner engines feed redaction, via `redaction.betterleaks.enabled` and `redaction.goredact.enabled` in committed `.entire/settings.json`. Defaults are unchanged (betterleaks on, goredact off), the keys are deliberately ignored in `settings.local.json` — the choice affects everyone who reads the repo's checkpoints — and disabling both fails settings load rather than shipping unscanned content. If the sole enabled engine fails at runtime, transcript writes fail closed instead of persisting under-scanned data ([#2081](https://github.com/entireio/cli/pull/2081))
- `entire doctor trace --summary` aggregates hook traces into per-hook p50/p90/max with the dominant step, and `--slow` narrows to the slow ones — the question with slow traces accumulating is "what is slow in general", which previously meant hand-rolling a grep over `.entire/logs`. The command's help no longer claims traces need DEBUG to be enabled; they have been emitted at WARN by default since 0.10.1 ([#2092](https://github.com/entireio/cli/pull/2092))
- Redaction diagnostics reach `.entire/logs` and `entire doctor` reports a log directory Entire cannot write to. Pack load failures, rule compile errors and sample mismatches went to the process-default logger — bare stderr, which hook contexts swallow — so a user debugging custom rules could grep for `component=redaction`, find nothing, and reasonably conclude the rules never ran. There is now also one INFO summary per process naming pack/rule/inline counts and PII/OPF state, and an unwritable `.entire/logs` is called out by name instead of presenting as a silent exit 0 ([#1973](https://github.com/entireio/cli/pull/1973), [#2082](https://github.com/entireio/cli/pull/2082))
- `entire trail update --body` sends the description's ETag as `If-Match`, so a body write is rejected rather than silently clobbering a description that changed since it was read. `--overwrite` writes unconditionally, and a server or trail without an etag degrades to the previous behavior ([#2079](https://github.com/entireio/cli/pull/2079))
- Telemetry gained three content-free signals, all gated on the same opt-in setting and `ENTIRE_TELEMETRY_OPTOUT`: `cli_skill_invoked` for skill invocations (skill name from a closed vocabulary — no prompt text or arguments), `cli_commit_condensed` for whether a commit landed files already carrying AI checkpoint history without the session ever consulting search, and `cli_search_completed` for whether a search actually returned a usable response rather than just that it ran ([#2023](https://github.com/entireio/cli/pull/2023), [#2024](https://github.com/entireio/cli/pull/2024), [#2100](https://github.com/entireio/cli/pull/2100), [#2130](https://github.com/entireio/cli/pull/2130))

### Changed

- The search TUI scrolls continuously instead of paging 10 results at a time — commit search reads like a pruned `git log`, and the next API page loads automatically as you approach the end. Type tabs move on ←/→ (or tab/shift+tab) with wraparound; the `1`-`3` number keys are gone, and the status row reports `N of M results` instead of `page X/Y` ([#2138](https://github.com/entireio/cli/pull/2138))
- CLI search results match the web's. Per-cell responses were always identical — only the client-side merges diverged: the CLI cut the merged list globally at 100 where the web windows per type, reported summed corpus counts up to 13× larger, deduped every type where the web dedupes sessions only, and dropped every completeness flag. Counts now describe exactly what you can see (with a `+` when lower-bounded), incomplete results are labeled rather than silent, and the retired ANN fallback tail no longer renders ([#2090](https://github.com/entireio/cli/pull/2090))
- A logged-out `git pull` against a cluster now names one login server — `entire login` — instead of printing a list of seven hosts and leaving you to pick, three of which were not login servers at all. Staging still names `--server` where the flag is genuinely required ([#2128](https://github.com/entireio/cli/pull/2128))

### Security

- `task.json`'s `task_description` — the free text an agent writes when dispatching a subagent — was copied verbatim into the pushed checkpoint while the subagent transcript beside it went through the full sanitize → externalize → redact pipeline. The checkpoint writer now redacts it, covering both persistent backends ([#2129](https://github.com/entireio/cli/pull/2129))
- betterleaks moves to 1.8.0, which closes a real under-redaction gap: a bare `password=<secret>` assignment previously escaped every layer. Validated with an A/B diff over 22 real checkpoint transcripts (64MB) — 21 byte-identical, one file with five safe-direction over-redactions of test-fixture passwords, zero under-redactions. The upstream dependency swap also makes the transcript redaction path 1.36× faster and shrinks the binary ([#2042](https://github.com/entireio/cli/pull/2042))

### Fixed

- Every `git status` Entire runs now passes `--no-optional-locks`. `git status` is a write: it refreshes the index's stat cache, holds `.git/index.lock` for the whole worktree walk, and renames a fresh index over `.git/index`. Entire read the porcelain output once and discarded it, so that write bought nothing — but on a filesystem where rename-over-existing is not atomic against a concurrent lookup (virtiofs / gRPC-FUSE bind mounts, i.e. Docker Desktop devcontainers — measured at 9.9% ENOENT across 29,596 opens, versus 0 on ext4) a reader can observe `.git/index` missing, and git treats ENOENT, and only ENOENT, as an *empty* index: a `git commit` landing in that window records the empty tree with exit 0 and no warning. Output is byte-identical with the flag. This removes Entire's contribution rather than the hazard — any concurrent `git status` on an affected mount opens the same window, including several agents working one repo, and the environment-wide mitigation is `GIT_OPTIONAL_LOCKS=0` ([#2143](https://github.com/entireio/cli/pull/2143))
- A Stop hook on a large transcript no longer re-redacts the whole thing. Redaction was 99.7% of the blob write, and because `full.jsonl` is append-only but was re-redacted in full at every checkpoint, a session with N checkpoints re-redacted O(N²) bytes — a 70MB Codex transcript took ~67s. The line pass is now sharded across goroutines (byte-balanced, output byte-identical) and the previous checkpoint's redacted prefix is reused, so only appended lines are redacted: ~66s → **2.0s** on a simulated 14-checkpoint session. The same reuse now covers post-commit condensation and the Stop finalize rewrite, which had been left out — a coworker was hitting Codex's 30s Stop-hook timeout on a 65MB rollout and losing the checkpoint's final transcript rewrite to the kill ([#2002](https://github.com/entireio/cli/pull/2002), [#2107](https://github.com/entireio/cli/pull/2107))
- A pathological repo can no longer leave orphaned hook processes grinding for hours. A stray `git init` in a user's `$HOME` meant every Stop hook walked the entire home directory: the agent stopped waiting at its ~60s hook timeout but the `entire` process survived, and two were found hours later at ~1.8GB RSS each, one with 25 CPU-minutes, still writing loose objects — silently, with no session state, no checkpoint, and no log line. Agent-hook status walks are now bounded by a 20s wall-clock budget with a process-local latch, the unbounded `git status` subprocess on the first-checkpoint path is bounded the same way, capture degrades to transcript-derived data instead of failing the turn, and `entire status` reports the degradation instead of showing a healthy session with new-file detection silently off ([#1977](https://github.com/entireio/cli/pull/1977))
- Session-end condensation could write a checkpoint durably before saving its updated session state, so a hook killed in that window left recovery thinking the transcript was unfinished — and `entire doctor` would write it again under a different checkpoint ID. Condensation now reserves its checkpoint ID write-ahead and reuses it on retry, and `doctor` reconciles interrupted writes from older CLI versions by session identity and transcript bounds rather than minting a new ID. Existing duplicate pairs are deliberately left in place ([#2038](https://github.com/entireio/cli/pull/2038))
- `entire disable --uninstall` reported success while leaving an external agent's hooks on disk — the uninstall reached agents only through the registry and never ran external-agent discovery, so the plugin was absent from the confirmation summary and its `UninstallHooks` never ran, leaving agent hooks calling into an Entire that was no longer installed. Discovery is now ungated (the setting that would gate it lives in the `.entire/` this command deletes), `AreHooksInstalled` distinguishes "no hooks" from "cannot tell" instead of collapsing both into "none", and any step that fails exits non-zero with a per-agent remedy rather than claiming a success it could not verify ([#2010](https://github.com/entireio/cli/pull/2010))
- Cursor's file attribution used the transcript. Six places in the Cursor agent asserted as fact that Cursor transcripts contain no `tool_use` blocks — a real session has 26 of them — so `ExtractModifiedFilesFromOffset` returned nothing and every session fell back to git status while real `Write`/`StrReplace` blocks sat unread. `Shell` stays excluded, since the transcript records only the command string ([#2120](https://github.com/entireio/cli/pull/2120))
- Imported Cursor session titles no longer read `<timestamp>Tuesday, Aug 18, 2026, 2:37 PM…</timestamp>`; Cursor's injected block is stripped by the single shared prompt cleaner, fixing live and imported prompts at once ([#2045](https://github.com/entireio/cli/pull/2045))
- Codex 0.149.0 can load project hooks from a different checkout than the one it runs in, so a linked worktree's own `.codex/hooks.json` was silently not the file Codex used. `entire doctor` and `entire status` now report the discovered path alongside the current worktree's, while installs, removals and cleanup still touch only the checkout the command was invoked from ([#2052](https://github.com/entireio/cli/pull/2052))
- OpenCode hooks fire under OpenCode Desktop: the plugin spawned via `Bun.spawn`, which does not exist in the Electron sidecar's Node runtime, and now uses `node:child_process` so both the Bun CLI/TUI and Desktop work ([#2018](https://github.com/entireio/cli/pull/2018))
- `entire session attach <id> --agent opencode` works for sessions Entire never tracked. Preparation was only attempted when a transcript file already existed, but OpenCode produces its transcript on demand via `opencode export` for any session in its store — so a session spawned outside a hooked terminal could not be attached at all. A new optional agent capability materializes the transcript on demand; file-based agents are unaffected ([#1877](https://github.com/entireio/cli/pull/1877))
- Search routed each repo to every placement it has, home and mirrors alike, so a multi-region repo returned the union of all its namespaces — 100 rows against the web's 6 on one measured query, 94 of them duplicate or stale mirror rows. Each repo now routes to exactly one home placement, and a home placement that is not ready is reported as skipped rather than substituted with a mirror ([#2044](https://github.com/entireio/cli/pull/2044))
- `entire search --json --compact` no longer emits a repo `description`; its only source was the legacy MySQL repos table, which is gone server-side, so the field could never be populated again. `checkpointCount` stays, re-sourced from core ([#2125](https://github.com/entireio/cli/pull/2125))
- `entire trail create` delivered the trail's branch to a hardcoded `origin` in four places with nothing warning, so a fork workflow, `remote.pushDefault`, or `branch.<name>.pushRemote` all sent it to the wrong remote. Delivery now resolves through git's own precedence, once, so push and cleanup cannot disagree ([#2086](https://github.com/entireio/cli/pull/2086))
- `entire enable` showed only six of its eight agents, hiding OpenCode and Pi below the initial viewport even on a tall terminal — a `huh` height-sizing bug, worked around here for single-line multi-select fields while the library fix is handled upstream ([#2132](https://github.com/entireio/cli/pull/2132))
- `entire doctor` without a TTY crashed on a stuck session instead of reporting it: the fix prompt went straight to an interactive select, bubbletea failed with `could not open TTY`, and the whole scan aborted mid-report with exit 1. It now prints the diagnosis with a `--force` hint and completes the scan ([#2015](https://github.com/entireio/cli/pull/2015))
- Checkpoint reads on a partial clone no longer hammer the remote one blob at a time. `entire checkpoint explain` could trigger a Git lazy fetch per missing blob per promisor remote before reaching its own batched prefetch, so blob-existence probes and fallback reads now set `GIT_NO_LAZY_FETCH=1`, and the probe settles a whole candidate set with one `git cat-file --batch-check` rather than one subprocess per blob. Two hook paths — post-commit attribution and the stop hook's turn finalize — opened the checkpoint store with a ref fetcher and no blob fetcher, so with lazy fetch off a filtered-out `metadata.json` read as "checkpoint not found": attribution was skipped, the finalized transcript never reached its checkpoints, and nothing above DEBUG said why. Both now carry a blob fetcher bounded by a 15s whole-call budget with non-interactive SSH, memoized so a dead network costs one budget per store instead of one per checkpoint ([#2141](https://github.com/entireio/cli/pull/2141), [#2145](https://github.com/entireio/cli/pull/2145), [#2146](https://github.com/entireio/cli/pull/2146))
- Telemetry payload building no longer shells out once per event. The machine ID is resolved via `ioreg` on macOS (p50 11.8ms), the registry on Windows, and nothing cached it — so a hook draining a 20-event skill backlog paid 217ms of blocking subprocesses in the parent. It is now resolved once per process, dropping ~11.6ms from every command that builds an event ([#2101](https://github.com/entireio/cli/pull/2101))
- The committed `SessionStart` hook in `.claude/settings.json` left `${CLAUDE_PROJECT_DIR}` unquoted, so any checkout whose path contains a space failed on every session start ([#2139](https://github.com/entireio/cli/pull/2139))
- Every control-plane request went out as `Go-http-client/2.0`, not `entire-cli/<version>` — so `entire org|project|repo|grant|search|api|auth` traffic was invisible to server-side CLI version gating, along with cluster discovery, the cluster catalog GET, and plugin release-asset downloads. The User-Agent is now stamped at the client constructors, innermost in each transport chain so the token-exchange and federation hops carry it too ([#2096](https://github.com/entireio/cli/pull/2096))

### Housekeeping

- `mise run lint` no longer rewrites source. The local path passed `--fix`, which made the documented pre-commit sequence a mutating command — it could strip a `//nolint` directive, report 0 issues, and fail on the next run with the deprecation the directive was suppressing. Rewriting stays with `mise run fmt` ([#2117](https://github.com/entireio/cli/pull/2117))
- This repo's committed dogfood hook configs are now checked against their templates on the CI path, using the same drift check `entire doctor` already runs. The committed Pi extension had sat two commits behind its template for three weeks, silently forwarding a subagent's lifecycle as the user's session ([#2084](https://github.com/entireio/cli/pull/2084))
- A Cloud Agent development environment boots with the pinned toolchain, the CLI built, and `entire` on PATH so this repo's committed hooks fire ([#2114](https://github.com/entireio/cli/pull/2114))
- Two CI flakes removed at the mechanism rather than the probability: a `Text file busy` (ETXTBSY) fork race on test-written fake binaries, now linked instead of written, and the Factory Droid E2E tests, which had polled shadow branches for task data that [#2032](https://github.com/entireio/cli/pull/2032) stopped writing and had failed on every push to main since ([#2094](https://github.com/entireio/cli/pull/2094), [#2095](https://github.com/entireio/cli/pull/2095))
- The logger is closed in one place (`main.go`, which covers the error paths cobra's post-run loop skips), the security-review runner prompt is reframed around an engineer who owns the codebase rather than a checklist auditor, and three docs corrections landed: the ref-backend doc no longer lists pre-push OPF among the paths the primary backend drives, the log-flush comments point at `main.go`, and `phone` PII redaction is qualified as North American (NANP) formats only ([#1914](https://github.com/entireio/cli/pull/1914), [#2083](https://github.com/entireio/cli/pull/2083), [#2093](https://github.com/entireio/cli/pull/2093), [#2097](https://github.com/entireio/cli/pull/2097), [#2110](https://github.com/entireio/cli/pull/2110))
- The `gemini-cli` E2E leg is dropped from the automatic agent fan-out, where it had been reddening `main` on every push; it stays in every `workflow_dispatch` choice list so it can be run by hand against a newer release. This turns off the alarm, not the bug — since Gemini CLI 0.57.0 the agent forces `core.hooksPath=''` on every shell command it runs, so a commit the agent makes records no checkpoint, and no change on Entire's side can win that back ([#2147](https://github.com/entireio/cli/pull/2147))
- Go dependencies bumped as a group: bubbles 2.2.0, bubbletea 2.0.9, betterleaks 1.8.1, posthog-go 1.23.1, testify 1.12.1, `x/mod` 0.40.0, `x/net` 0.58.0 ([#2118](https://github.com/entireio/cli/pull/2118))

### Thanks

Thanks to @Legonaftik for making `entire session attach` work for OpenCode sessions Entire never tracked, @sdshah09 for fixing OpenCode hooks under OpenCode Desktop's Node sidecar and qualifying the phone PII pattern as NANP-only in the docs, and @MuskanPaliwal for preventing duplicate session-end checkpoints, making Codex hook discovery honest in linked worktrees, and unhiding OpenCode and Pi in the agent picker!

## [0.10.2] - 2026-08-19

### Added

- Better subagent handling for Codex and Cursor (subagent tracking remains work in progress): Entire now consumes Codex's `SubagentStart`/`SubagentStop` hooks, and an agent can declare its own subagent transcript path instead of having the Claude Code layout guessed for it — which also fixes Cursor, which had parsed that path all along and dropped it. This is the in-session half only. Committed checkpoints still carry no per-subagent data for any agent, Codex does not aggregate subagent token usage, and only thread-spawned Codex subagents fire the hooks ([#1958](https://github.com/entireio/cli/pull/1958))
- `entire repo create --object-format` selects `sha1` or `sha256`, validated client-side so a typo fails fast instead of coming back as an opaque 422 ([#2043](https://github.com/entireio/cli/pull/2043))

### Changed

- The `entire search` TUI drops its Checkpoints tab and defaults to Sessions. Search now folds checkpoint hits into their owning sessions server-side, so the old default tab always showed zero results; a checkpoint stays reachable by ID via `entire checkpoint explain` ([#2022](https://github.com/entireio/cli/pull/2022))

### Security

- `redaction.openai_privacy_filter.command` is honored only from a `.entire/settings.local.json` verified to be untracked. It becomes `argv[0]` of an exec on every push, and was read from the version-controlled `.entire/settings.json` with no validation — so a pull request could pair the setting with a payload committed alongside it and run code on every developer who pushes, including non-interactively in CI. A tracked `settings.local.json` is now ignored wholesale, since `.gitignore` does not apply to an already-tracked path. Rejection downgrades to resolving `opf` on `$PATH` rather than erroring, and the rewrite fails closed if that is missing ([#2056](https://github.com/entireio/cli/pull/2056))

### Fixed

- Repo-scoped data could be read from the wrong region. Cell resolution scanned mirrors and silently fell back to the caller's home cell whenever a repo was mirrored in more than one region, so `entire trail list --repo <multi-region repo>` printed "No open trails found" instead of the repo's real trails. Resolution now goes through the repo's processing placement, and every failure is a returned error instead of a silent fallback. `entire agent-help`'s trails probe and `entire enable`'s post-success report had the same bug against the BFF, which does not proxy trails for CLI bearers ([#2046](https://github.com/entireio/cli/pull/2046), [#2047](https://github.com/entireio/cli/pull/2047))
- A repo that is not onboarded — or not visible to your login — is now named in one honest line across `entire trail`, `entire experts`, and `entire checkpoint explain --repo`, instead of an anonymous "This repository" on one surface and a raw internal resolution chain on the others. Single-repo cell resolution also tolerates the same catalog gaps the multi-repo fan-out already survived, and `entire enable`'s trails probe gets its own deadline so a slow enable report can no longer starve it ([#2054](https://github.com/entireio/cli/pull/2054))
- `entire trail update --body` never worked: the description was sent as a field on the metadata `PATCH`, a route that does not serve body writes, and the rejection arrived as a bare `Service Unavailable`. Descriptions now go to the dedicated body route, and `--body=` clears one ([#2055](https://github.com/entireio/cli/pull/2055))
- Cloud-mode `entire dispatch` sends `entire-cli/<version>` as its User-Agent instead of Go's default, so its traffic is no longer invisible to server-side CLI version gating ([#2049](https://github.com/entireio/cli/pull/2049))

### Housekeeping

- `go-runewidth` moves to 0.0.28 and the version pin from 0.10.1 is dropped — upstream builds its width table lazily now, so startup stays at ~18ms without pinning ([#2040](https://github.com/entireio/cli/pull/2040))
- Trail wire handling consumes entire-api's camelCase contract directly, dropping the remaining snake_case JSON and SSE normalization along with obsolete list-response compatibility fields ([#2037](https://github.com/entireio/cli/pull/2037))
- The Linux CI test jobs no longer `apt-get install gnome-keyring`: the token store has resolved to a temp file backend under test for some time, and the step's only remaining effect was to make three PR-blocking jobs depend on an Ubuntu mirror that intermittently hung them for the full 6-hour default timeout. Those jobs now also carry a 30-minute timeout ([#2072](https://github.com/entireio/cli/pull/2072))

## [0.10.1] - 2026-08-18

### Added

- `entire login` keeps the authorization URL visible and clickable, starts waiting for the callback immediately, and offers Enter to open the browser or `c` to copy — so a login can be finished in a different browser or profile without a terminal keypress ([#1961](https://github.com/entireio/cli/pull/1961))
- Checkpoints now follow the remote you actually push to: when a push agrees with your branch's declared push destination, that observed remote is recorded as the checkpoint sync remote, announced on stderr, and the same push carries the checkpoints. `entire status` shows it as "follows your branch's push destination" ([#1991](https://github.com/entireio/cli/pull/1991), [#2036](https://github.com/entireio/cli/pull/2036))
- On the git-refs backend, a fresh clone discovers checkpoints without a dedicated `checkpoint_remote` — `checkpoint list` and the branch view ls-remote the read candidates and merge the listings ([#1956](https://github.com/entireio/cli/pull/1956))
- `entire trail show --json` prints one trail object in the same shape as an entry of `trail list --json` ([#1970](https://github.com/entireio/cli/pull/1970))

### Changed

- `entire login` defaults to `https://auth.entire.io` and follows its regional handoff, exchanging the code at the region that minted it; `--server` stays for special cases ([#1945](https://github.com/entireio/cli/pull/1945))
- Commands no longer pick a login for you. When several logins are saved, the acting identity must be selected explicitly — `entire auth use`, or `--context` / `ENTIRE_CONTEXT` for one-offs. Previously adding a second login could silently change which identity an existing command authenticated as ([#1982](https://github.com/entireio/cli/pull/1982))
- `entire trail` talks to entire-api directly; the legacy backend and `ENTIRE_TRAILS_BACKEND` are retired ([#1949](https://github.com/entireio/cli/pull/1949), [#2021](https://github.com/entireio/cli/pull/2021))
- `local_dev` mode is removed. It existed only to dogfood unreleased changes in this repo, pointing installed hooks at a launcher inside the working tree. Hooks now always name the `entire` binary, the `--local-dev` flags and `scripts/entire-dev` are gone, and the settings key is accepted as a documented no-op so existing settings files still parse ([#1999](https://github.com/entireio/cli/pull/1999))
- Checkpoint reads follow the elected sync remote, with `origin` kept as a read-only legacy tier. Reads previously hardcoded `origin`, so a repo with `checkpoint_push_remote` set — or with no `origin` at all — wrote checkpoints it could never read back ([#1951](https://github.com/entireio/cli/pull/1951))
- A push that does not carry checkpoints now says so on stderr, naming the sync remote and the setting to change, instead of stranding them silently ([#1987](https://github.com/entireio/cli/pull/1987))

### Fixed

- `entire login` on Windows opened a truncated authorization URL and was rejected for a missing `redirect_uri`; the browser now launches via `ShellExecute` instead of `cmd /c start`, which cut the URL at its first `&` ([#1981](https://github.com/entireio/cli/pull/1981))
- Every `entire` invocation is roughly 1.9× faster to start — 33.8ms → 18.0ms — by dropping a 2.2MB lookup table that `go-runewidth` v0.0.26 built in `init()` on every run, including every agent hook fire ([#2026](https://github.com/entireio/cli/pull/2026))
- Codex sessions no longer pile up: Codex's `SessionEnd` hook is now registered, and the dead-owner sweep in `entire status` / `entire doctor` also covers sessions whose agent quit after its last turn (previously only fully-active ones), so an agent killed before its hook runs is still finalized ([#1940](https://github.com/entireio/cli/pull/1940))
- Codex sessions are titled from the genuine prompt instead of Codex's injected runtime preamble (`<environment_context>`, `# AGENTS.md`, `<recommended_plugins>`, `<user_action>`, `<turn_aborted>`) ([#2016](https://github.com/entireio/cli/pull/2016))
- Factory AI Droid Worker sessions are attributed to their parent task now that Droid dispatches Workers in the background ([#2000](https://github.com/entireio/cli/pull/2000))
- `entire enable` no longer downloads the whole checkpoint archive on a fresh clone — 31s and a silent give-up on every run became 0.9s ([#1994](https://github.com/entireio/cli/pull/1994))
- Checkpoint `metadata.json` could outgrow GitHub's 100MB blob limit and make `entire/checkpoints/v1` permanently unpushable. Nested git checkouts under the repo root (agent worktrees, vendored clones) are excluded from worktree status the way git itself excludes them, and `files_touched` is deduped at the checkpoint write boundary ([#1937](https://github.com/entireio/cli/pull/1937), [#1969](https://github.com/entireio/cli/pull/1969))
- The OpenAI privacy filter fails closed when it is enabled with no effective categories, instead of stamping `Entire-OPF-Applied: true` on commits it never scanned — which permanently exempted them from later rewrites ([#1986](https://github.com/entireio/cli/pull/1986))
- Resuming a session after the repo directory was renamed or moved reconciles the recorded worktree path, so commits keep their `Entire-Checkpoint` trailer ([#1896](https://github.com/entireio/cli/pull/1896))
- `entire search` orders semantic results by rerank score and dedupes folded legacy sessions by checkpoint ID, so the CLI and the web return the same results for the same query ([#1976](https://github.com/entireio/cli/pull/1976), [#2004](https://github.com/entireio/cli/pull/2004))
- `entire trail finding add --patch` / `--patch-file` sends the pre-image anchor the API requires; it had never once succeeded since the flags shipped ([#1995](https://github.com/entireio/cli/pull/1995))
- `entire auth status` reads the home jurisdiction from the login token instead of `/me`, so the slug it prints is the one `--jurisdiction` actually routes on ([#1997](https://github.com/entireio/cli/pull/1997))
- An unreachable login server names the context that chose it and what to run next, instead of surfacing an OpenAPI security-scheme chain ([#1998](https://github.com/entireio/cli/pull/1998))
- Windows Scoop installs of the pre-rename `cli` package keep receiving releases, and are guided through a failure-safe migration to `entire` ([#1946](https://github.com/entireio/cli/pull/1946))
- `entire login` no longer closes a TTY descriptor its key reader may still hold, fixing a data race that intermittently took ~30 unrelated tests down with it ([#2006](https://github.com/entireio/cli/pull/2006), [#2009](https://github.com/entireio/cli/pull/2009))

### Housekeeping

- Hook traces at or above 1.5s now log at WARN, so a slow hook records its own per-step breakdown in real INFO sessions instead of only under DEBUG ([#1984](https://github.com/entireio/cli/pull/1984))
- One process-wide go-git object cache replaces a fresh cache per repository open: 36% fewer object reads and 27% fewer bytes on a 447MB-pack repo, and one 96MiB cache instead of one per open. Latency is unchanged ([#1985](https://github.com/entireio/cli/pull/1985))
- Three CI flakes from test helpers sharing state across parallel tests are fixed ([#1983](https://github.com/entireio/cli/pull/1983))
- The login quit watchdog collapses into `context.AfterFunc`, dropping a kill fallback that could not unblock a wedged event loop ([#2011](https://github.com/entireio/cli/pull/2011))
- Go bumped to 1.26.6, clearing six stdlib advisories, plus go-git (for partial-clone promisor bookkeeping), ogen, posthog-go, x/mod, lipgloss, and x/ansi bumps ([#1945](https://github.com/entireio/cli/pull/1945), [#1971](https://github.com/entireio/cli/pull/1971), [#1988](https://github.com/entireio/cli/pull/1988), [#2005](https://github.com/entireio/cli/pull/2005))

### Thanks

Thanks to @MuskanPaliwal for tracking down the checkpoint metadata bloat — both the nested-checkout status walk and the `files_touched` dedupe at the write boundary — which had made `entire/checkpoints/v1` unpushable on repos with agent worktrees!

Thanks to @ChetanReddyC for privately reporting that the OpenAI privacy filter, when enabled with no effective categories, stamped `Entire-OPF-Applied: true` on commits it never scanned — fixed in this release by failing closed at push time!

## [0.10.0] - 2026-08-12

### Added

- `entire plugin` gains remote install, index discovery, and plugin dependencies — install a plugin by name, URL, or path from any git host, without cloning ([#1422](https://github.com/entireio/cli/pull/1422))
- `entire repo mirror use` repoints the current clone's git remote at a mirror, closing the last manual step in mirror onboarding ([#1875](https://github.com/entireio/cli/pull/1875))
- `entire checkpoint explain --repo <owner/name>` explains a checkpoint owned by another repository, reading it from that repo's entire-api cell over HTTP — the drill-down for a cross-repo `search` hit ([#1942](https://github.com/entireio/cli/pull/1942))
- `entire search --compact` emits a token-lean JSON shape for agents: per hit only identifiers, metadata, and a truncated title snippet, never the full prompt ([#1908](https://github.com/entireio/cli/pull/1908))
- `entire review --target` reviews a branch, trail ID, or trail URL you are not on, checked out in an isolated worktree ([#1921](https://github.com/entireio/cli/pull/1921))
- `entire enable` shows live progress while importing existing agent sessions ([#1868](https://github.com/entireio/cli/pull/1868), [#1867](https://github.com/entireio/cli/pull/1867))
- Repositories using git's reftable ref backend now work; previously `entire enable` and every capture operation aborted with `unknown extension: refstorage` ([#1723](https://github.com/entireio/cli/pull/1723))
- `entire-ci` is registered as an official plugin, discovered as `entire ci` on PATH ([#1791](https://github.com/entireio/cli/pull/1791))

### Changed

- Long-deprecated commands are removed: `entire reset` (use `entire clean`), `entire rewind` and `entire checkpoint rewind`, and the hidden top-level `resume` / `attach` / `explain` / `trace` shortcuts (use the `session`, `checkpoint`, and `doctor` subcommands) ([#1747](https://github.com/entireio/cli/pull/1747))
- Checkpoints now sync to a single elected remote instead of every remote you push to, and `entire status` names the destination. In a repo with several remotes, pushing anywhere previously copied session transcripts there ([#1893](https://github.com/entireio/cli/pull/1893), [#1905](https://github.com/entireio/cli/pull/1905), [#1898](https://github.com/entireio/cli/pull/1898))
- `entire search` is promoted out of the experimental gate and is now the canonical spelling across the first-turn injection, the managed search skill, and `agent-help`; `entire checkpoint search` remains as an alias ([#1963](https://github.com/entireio/cli/pull/1963))
- Code search is generally available: `entire search --code` and the TUI's Code tab no longer require `ENTIRE_CODE_SEARCH=1`, so stable builds stop advertising a flag that refused to run ([#1975](https://github.com/entireio/cli/pull/1975))
- `entire enable` no longer asks new users to pick a checkpoint backend — git-refs is written silently on first run, and `--checkpoint-backend branch` still selects the branch backend non-interactively ([#1900](https://github.com/entireio/cli/pull/1900))
- entire-api cell calls and git smart-HTTP traffic authenticate with login JWTs directly, dropping the jurisdiction-token exchange ([#1895](https://github.com/entireio/cli/pull/1895))
- `entire agent-help` groups commands by who should initiate them, and the first-turn context injection is trimmed to the invariants that hold on every turn ([#1967](https://github.com/entireio/cli/pull/1967))

### Fixed

- Agent hook latency: `UserPromptSubmit` no longer blocks on the session lock, and go-git's worktree status no longer walks ignored directories on every hook ([#1880](https://github.com/entireio/cli/pull/1880), [#1911](https://github.com/entireio/cli/pull/1911), [#1968](https://github.com/entireio/cli/pull/1968))
- Git hooks no longer prompt when a full-screen TUI git client (lazygit, gitui, tig) owns the terminal ([#1907](https://github.com/entireio/cli/pull/1907))
- A captured file path containing a `.git` component no longer fails the whole checkpoint at tree-encode time ([#1863](https://github.com/entireio/cli/pull/1863))
- Subagents: resolve transcripts in Claude Code's current layout, carry subagent tokens through to committed checkpoints, skip the task checkpoint when the subagent already committed, and stop Pi's nested subagent processes from claiming the parent session ([#1935](https://github.com/entireio/cli/pull/1935), [#1938](https://github.com/entireio/cli/pull/1938), [#1950](https://github.com/entireio/cli/pull/1950), [#1936](https://github.com/entireio/cli/pull/1936))
- Checkpoint storage: route backfill writes to the store holding the checkpoint, fetch a locally-missing ref before declaring a backfill target absent, classify a remoteless repo as ref absence rather than an outage, and fall back to the v1-branch store when no checkpoint remote is configured ([#1811](https://github.com/entireio/cli/pull/1811), [#1824](https://github.com/entireio/cli/pull/1824), [#1886](https://github.com/entireio/cli/pull/1886), [#1888](https://github.com/entireio/cli/pull/1888))
- Hook-config drift is detected for every agent, not just Claude Code, so a committed `.pi` or `.opencode` extension no longer blocks `entire agent add` ([#1939](https://github.com/entireio/cli/pull/1939))
- Codex: sanitize transcripts before redaction and keep them line-aligned, stop writing `.codex/config.toml` (hooks are on by default), and close the tailer emitted-flag race that made token counts flap ([#1901](https://github.com/entireio/cli/pull/1901), [#1760](https://github.com/entireio/cli/pull/1760), [#1865](https://github.com/entireio/cli/pull/1865))
- Redaction preserves thinking-block signatures, fixing a 400 on replay ([#1866](https://github.com/entireio/cli/pull/1866))
- `entire enable` stops the history import on Ctrl-C, and no longer runs it under `--yes` ([#1925](https://github.com/entireio/cli/pull/1925))
- `entire logout` deletes cached jurisdiction tokens ([#1869](https://github.com/entireio/cli/pull/1869))
- `entire search` reports an unmatched repo filter as a repo-filter miss instead of a missing region ([#1944](https://github.com/entireio/cli/pull/1944))
- External command discovery consults the caller's context when resolving a named agent ([#1906](https://github.com/entireio/cli/pull/1906))
- `entire trail` decodes an approval's author as the login string the API sends ([#1947](https://github.com/entireio/cli/pull/1947))

### Housekeeping

- Windows unit tests now run on every PR and are wired into the required aggregate check, instead of silently skipping in Ubuntu-only jobs ([#1878](https://github.com/entireio/cli/pull/1878))
- golangci-lint now covers build-tagged test files — roughly 10k lines of integration and E2E code that no linter had ever seen — and the dead code they were hiding is removed ([#1966](https://github.com/entireio/cli/pull/1966), [#1855](https://github.com/entireio/cli/pull/1855))
- Go bumped to 1.26.5 to fix `-race` fork-child crashes on darwin, plus go-git and CodeQL action bumps ([#1904](https://github.com/entireio/cli/pull/1904), [#1874](https://github.com/entireio/cli/pull/1874), [#1892](https://github.com/entireio/cli/pull/1892))
- The Vogon canary now fires subagent hooks, so the subagent path is covered without real agent calls ([#1964](https://github.com/entireio/cli/pull/1964))
- Test and refactor follow-ups: pin down checkpoint push behavior for multi-push-URL remotes, gate the status cache centrally and hoist `EnsureSetup`, and select the restored Codex rollout by recency in E2E ([#1897](https://github.com/entireio/cli/pull/1897), [#1922](https://github.com/entireio/cli/pull/1922), [#1910](https://github.com/entireio/cli/pull/1910), [#1919](https://github.com/entireio/cli/pull/1919))

### Thanks

Thanks to @ecgang for the `entire enable` import-progress reporter, which shows live progress while existing agent sessions are imported!

## [0.9.0] - 2026-07-27

### Added

- `entire doctor migrate-checkpoints` migrates existing checkpoints from the git-branch backend to git-refs ([#1611](https://github.com/entireio/cli/pull/1611))
- git-refs checkpoints can be discovered on a second device via remote enumeration, and `entire checkpoint list --json` gives a machine-readable listing (migrate off `rewind --list`) ([#1771](https://github.com/entireio/cli/pull/1771), [#1768](https://github.com/entireio/cli/pull/1768))
- Hidden `entire checkpoint resume` command ([#1701](https://github.com/entireio/cli/pull/1701))
- `entire explain` streams live progress and reports an observable-state timeout diagnostic ([#964](https://github.com/entireio/cli/pull/964))
- `entire review`: live token counts for the Claude and Codex reviewers, and Codex now runs real skills via on-disk `$name` discovery and native invocation ([#1666](https://github.com/entireio/cli/pull/1666), [#1669](https://github.com/entireio/cli/pull/1669))
- Import gains imported sessions in `entire session list`, anchors imported checkpoints to the default-branch head, and warns when importing agent history while logged out ([#1699](https://github.com/entireio/cli/pull/1699), [#1825](https://github.com/entireio/cli/pull/1825), [#1774](https://github.com/entireio/cli/pull/1774))
- `entire dispatch` gains local agent selection ([#1797](https://github.com/entireio/cli/pull/1797))
- Transcript image externalization for Claude Code and Codex, plus capture of Cursor sidecar images ([#1589](https://github.com/entireio/cli/pull/1589))
- Experimental commands are gated behind a build-time visibility flag — shown in developer/nightly builds, hidden in stable releases, always runnable ([#1703](https://github.com/entireio/cli/pull/1703))
- `entire agent-help` teaches agents entire usage through worked examples and an injected first-turn invariant ([#1821](https://github.com/entireio/cli/pull/1821))
- `entire doctor`/`entire status` warn when Claude Code hook config has drifted out of date ([#1808](https://github.com/entireio/cli/pull/1808))
- The non-git `entire enable` bootstrap collapses into a single setup question ([#1818](https://github.com/entireio/cli/pull/1818))
- `entire search` accepts multiple repos for semantic search ([#1845](https://github.com/entireio/cli/pull/1845))

### Changed

- `entire search` now routes to the v4 query-serve path with cross-cell fan-out; the v3 path is removed ([#1800](https://github.com/entireio/cli/pull/1800))
- New setups now default to git-refs checkpoint storage; the setup wizard keeps a checkpoint-storage question with git-refs recommended ([#1789](https://github.com/entireio/cli/pull/1789), [#1799](https://github.com/entireio/cli/pull/1799))
- `entire repo mirror list` now covers both mirrored and mirrorable repos in one listing, with per-cluster detail available via `mirror get` ([#1681](https://github.com/entireio/cli/pull/1681))
- Root help output is grouped by user journey, and `--json` moves off the shared persistent flag onto the specific commands that support it ([#1745](https://github.com/entireio/cli/pull/1745), [#1680](https://github.com/entireio/cli/pull/1680))
- Checkpoints route through `entire://` push-through mirrors ([#1732](https://github.com/entireio/cli/pull/1732))
- `entire status` no longer prints the strategy name ([#1793](https://github.com/entireio/cli/pull/1793))
- Code-search results read more clearly in the terminal ([#1742](https://github.com/entireio/cli/pull/1742))
- `entire repo clone` resolves `/gh/` shorthand via a pull-gated placement lookup ([#1779](https://github.com/entireio/cli/pull/1779))
- The self-update plugin skips the post-plugin version check ([#1731](https://github.com/entireio/cli/pull/1731))
- Display-only Repo read enums are loosened for forward compatibility ([#1663](https://github.com/entireio/cli/pull/1663))

### Fixed

- Session linking: match sessions across sibling worktrees, and warn when ambiguous worktree sessions block commit linking ([#1440](https://github.com/entireio/cli/pull/1440), [#1856](https://github.com/entireio/cli/pull/1856))
- `entire enable` writes the enabled flag to the resolved settings scope, recognizes a local-only setup so hooks run after `enable --local`, confirms before init/create/push in a non-repo directory, and fetches an existing `checkpoint_remote` branch instead of orphaning it ([#1714](https://github.com/entireio/cli/pull/1714), [#1713](https://github.com/entireio/cli/pull/1713), [#1720](https://github.com/entireio/cli/pull/1720), [#1719](https://github.com/entireio/cli/pull/1719))
- `entire enable` explains `core.hooksPath` when the hooks dir is not a directory (e.g. an `ENOTDIR` path) instead of failing cryptically ([#1851](https://github.com/entireio/cli/pull/1851))
- Checkpoint push: fail fast on an interactive SSH prompt during pre-push, defer push until a normal remote branch exists, stamp adhoc checkpoint remotes at creation, exclude protected dirs from the first-checkpoint snapshot, and skip an empty v1 orphan seed under the git-refs backend ([#1721](https://github.com/entireio/cli/pull/1721), [#1744](https://github.com/entireio/cli/pull/1744), [#1746](https://github.com/entireio/cli/pull/1746), [#1764](https://github.com/entireio/cli/pull/1764), [#1819](https://github.com/entireio/cli/pull/1819))
- Hook latency and safety: short-circuit immediately when disabled, cut synchronous work from session start/end paths, and exclude URL-keyed promisor entries from `git fetch --all` ([#1722](https://github.com/entireio/cli/pull/1722), [#1724](https://github.com/entireio/cli/pull/1724), [#1733](https://github.com/entireio/cli/pull/1733))
- `entire explain`: surface post-resolution and export-path failures instead of masking them as "no checkpoint or commit found", and point hints and prompts at the canonical `entire checkpoint explain` ([#1812](https://github.com/entireio/cli/pull/1812), [#1816](https://github.com/entireio/cli/pull/1816), [#1813](https://github.com/entireio/cli/pull/1813))
- Windows: fix Cursor hooks and Scoop app-dir naming, and stop agent hooks hanging on stdin EOF under Windows/Git Bash ([#1735](https://github.com/entireio/cli/pull/1735), [#1738](https://github.com/entireio/cli/pull/1738))
- Attribution: scan the full transcript for subagents spawned before a checkpoint, extract the Claude Code model from the transcript to fix "Unknown" attribution, target current tool matchers for subagent hooks, and stamp the importer's git identity on checkpoint commits ([#1710](https://github.com/entireio/cli/pull/1710), [#1805](https://github.com/entireio/cli/pull/1805), [#1806](https://github.com/entireio/cli/pull/1806), [#1846](https://github.com/entireio/cli/pull/1846))
- Redaction: catch Supabase `sb_secret_` keys, and reconcile layer-count vocabulary while pinning provider-token boundaries ([#1726](https://github.com/entireio/cli/pull/1726), [#1751](https://github.com/entireio/cli/pull/1751))
- `entire dispatch --local`: fix auth for API-key users without loading user settings, and surface recent merged work ([#1787](https://github.com/entireio/cli/pull/1787), [#1788](https://github.com/entireio/cli/pull/1788))
- `entire review`: fix interactive setup and Codex defaults, and prevent the TUI sink from backpressuring the orchestrator ([#1749](https://github.com/entireio/cli/pull/1749), [#1677](https://github.com/entireio/cli/pull/1677))
- `entire session current --json` prints prose and exits 0 when no session exists ([#1828](https://github.com/entireio/cli/pull/1828))
- `entire auth token --jurisdiction` follows the active context ([#1734](https://github.com/entireio/cli/pull/1734))
- `entire login`: headless keyring hint, real-backend provenance, and a loose-permissions warning ([#1750](https://github.com/entireio/cli/pull/1750))
- OpenCode clears a pending injection on session change ([#1830](https://github.com/entireio/cli/pull/1830))
- Copilot CLI accepts float timestamps in hook payloads ([#1796](https://github.com/entireio/cli/pull/1796))
- Claude Code strips IDE context tags from the captured turn prompt ([#1715](https://github.com/entireio/cli/pull/1715))
- Pi transcripts are parsed during attach and explain ([#1860](https://github.com/entireio/cli/pull/1860))
- Handle submodule gitdirs in worktree IDs ([#1359](https://github.com/entireio/cli/pull/1359))
- Remote helper: skip the receive-pack POST when send-pack emits no request, and reuse the list-for-push advertisement ([#1795](https://github.com/entireio/cli/pull/1795), [#1739](https://github.com/entireio/cli/pull/1739))

### Housekeeping

- Regenerate the coreapi client against the current `/repos` spec and latest core swagger ([#1694](https://github.com/entireio/cli/pull/1694), [#1772](https://github.com/entireio/cli/pull/1772))
- Bump go-git to latest for v2 fetches ([#1736](https://github.com/entireio/cli/pull/1736), [#1861](https://github.com/entireio/cli/pull/1861))
- Delete dead code unreachable from production ([#1775](https://github.com/entireio/cli/pull/1775))
- Lint the build-tagged test files and remove the dead code they were hiding ([#1855](https://github.com/entireio/cli/pull/1855))
- Docs: ref-based checkpoint backend architecture doc, split Quick Start install by OS, and clarify human-added attribution ([#1693](https://github.com/entireio/cli/pull/1693), [#1822](https://github.com/entireio/cli/pull/1822), [#1186](https://github.com/entireio/cli/pull/1186))
- Tests: submodule-worktree session checkpoint regression test, isolate git config in the author-fallback test, fix flaky investigate picker tests, and dismiss the Droid trust-folder dialog in E2E ([#1765](https://github.com/entireio/cli/pull/1765), [#1849](https://github.com/entireio/cli/pull/1849), [#1692](https://github.com/entireio/cli/pull/1692), [#1839](https://github.com/entireio/cli/pull/1839))
- Set a 60s timeout on the local-dev Claude Code SessionEnd hook ([#1850](https://github.com/entireio/cli/pull/1850))
- Group codeql-action bumps into one dependabot PR, and routine dependency bumps ([#1837](https://github.com/entireio/cli/pull/1837), [#1688](https://github.com/entireio/cli/pull/1688), [#1689](https://github.com/entireio/cli/pull/1689), [#1690](https://github.com/entireio/cli/pull/1690), [#1695](https://github.com/entireio/cli/pull/1695), [#1706](https://github.com/entireio/cli/pull/1706), [#1740](https://github.com/entireio/cli/pull/1740), [#1766](https://github.com/entireio/cli/pull/1766), [#1781](https://github.com/entireio/cli/pull/1781), [#1784](https://github.com/entireio/cli/pull/1784), [#1785](https://github.com/entireio/cli/pull/1785), [#1786](https://github.com/entireio/cli/pull/1786), [#1809](https://github.com/entireio/cli/pull/1809), [#1810](https://github.com/entireio/cli/pull/1810), [#1834](https://github.com/entireio/cli/pull/1834), [#1838](https://github.com/entireio/cli/pull/1838), [#1842](https://github.com/entireio/cli/pull/1842), [#1853](https://github.com/entireio/cli/pull/1853), [#1854](https://github.com/entireio/cli/pull/1854))

### Thanks

Thanks to @MuskanPaliwal for handling submodule gitdirs in worktree IDs and clarifying the human-added attribution docs!

## [0.8.42] - 2026-07-08

### Added

- Cross-region code search (work in progress, behind `ENTIRE_CODE_SEARCH=1`): `--code` and `--case-sensitive` flags on `entire search` plus a Code tab in the search TUI, backed by peregrine. It fans out across mirror placements — listing repos, grouping them by cell, searching each cell in parallel with per-cell timeouts, and merging/deduping results client-side — rather than only hitting the home cell ([#1616](https://github.com/entireio/cli/pull/1616), [#1674](https://github.com/entireio/cli/pull/1674))
- `entire repo mirror list` gained a `--name` filter (matches the owner/repo form shown in the table) and `--sort` with shell-friendly kebab-case column keys, failing fast on an unknown sort key ([#1665](https://github.com/entireio/cli/pull/1665), [#1679](https://github.com/entireio/cli/pull/1679))

### Changed

- `entire review` no longer imposes a default reviewer timeout — reviewers run until done — while the judge's default rises from 5m to 20m; `--timeout` still governs both ([#1664](https://github.com/entireio/cli/pull/1664))
- `org`, `project`, `repo`, and `grant` are promoted out of `entire labs` into the visible top-level command surface, so they now appear in `entire --help` (canonical paths unchanged) ([#1672](https://github.com/entireio/cli/pull/1672))
- git-remote-entire prints an actionable hint when the cluster host is missing, and only suggests `clone` for a complete forge/owner/repo ref ([#1649](https://github.com/entireio/cli/pull/1649))

### Fixed

- `entire repo mirror get` resolves clone URLs via the owning cluster's login server instead of the control-plane core ([#1676](https://github.com/entireio/cli/pull/1676))

### Housekeeping

- Bump aws-actions/configure-aws-credentials from 6.2.1 to 6.2.2 ([#1670](https://github.com/entireio/cli/pull/1670))

## [0.8.1] - 2026-07-07

### Added

- `--checkpoint-backend branch|refs` on `entire enable` and `entire configure` selects the checkpoint store, with an interactive selector on first-time setup (defaults to `branch`, which writes no config block) ([#1661](https://github.com/entireio/cli/pull/1661))
- First-time `entire enable` now offers to import pre-existing agent history for the agents you select, instead of leaving the hidden `entire import` command to be discovered; non-interactive runs (`--yes` or no TTY) auto-import all eligible agents ([#1595](https://github.com/entireio/cli/pull/1595))
- `entire api` gained `--jurisdiction <slug>` (short `-j`, e.g. `us`, `eu`) to target a specific jurisdiction's entire-api cell instead of your home cell (implies `--to cell`); the command is now also documented in CLAUDE.md ([#1631](https://github.com/entireio/cli/pull/1631))

### Changed

- `entire activity` now lists recent sessions (from `/me/sessions`) instead of recent commits, matching the entire.io Overview feed ([#1650](https://github.com/entireio/cli/pull/1650))
- All TUI colors migrated to the base16 (ANSI 0–15) palette via a new `palette` package, so the UI respects the user's terminal theme; the primary accent moved from orange to magenta, and `entire experts` was migrated too ([#1542](https://github.com/entireio/cli/pull/1542), [#1610](https://github.com/entireio/cli/pull/1610))
- Homebrew auto-update now runs `brew upgrade --yes`, so accepting the update prompt no longer triggers a second Homebrew confirmation ([#1653](https://github.com/entireio/cli/pull/1653))

### Fixed

- The post-run "update available" notice now prints to stderr instead of stdout, so it no longer corrupts `$(entire … --json)` command substitutions and pipes ([#1656](https://github.com/entireio/cli/pull/1656))
- git-remote-entire now re-mints its credential and retries once on a data-plane 401 instead of failing the command, smoothing over mid-TTL token invalidation from core key rotation or clock skew ([#1658](https://github.com/entireio/cli/pull/1658))
- `entire repo mirror create` renders a stale-read 404 from the status poll as the server's "mirror not found" message instead of a raw struct dump, and widens the poll retry budget (~8s → ~30s) to ride out the placement-visibility window ([#1660](https://github.com/entireio/cli/pull/1660))

### Housekeeping

- Cell-routing foundation: a shared `auth.CellClientFactory` (one identity token per jurisdiction across a fan-out), a generic repo→cell resolver, and multi-cell client-side fan-out/merge, so multi-cell commands stop growing parallel copies of the routing plumbing ([#1641](https://github.com/entireio/cli/pull/1641))
- This repo now dogfoods the git-refs checkpoint backend for its own checkpoints ([#1648](https://github.com/entireio/cli/pull/1648))
- git-remote test coverage (1/4): a committed test plan plus an integration backend matrix that exercises real git-hook pushes across both checkpoint backends ([#1636](https://github.com/entireio/cli/pull/1636))
- `explain` follow-up from trail review: naming, test-helper, and doc refinements, no behavior change ([#1569](https://github.com/entireio/cli/pull/1569))
- Release: stable tags now mirror to the nightly channel so `entire@nightly` users aren't stranded below the just-shipped stable build ([#1662](https://github.com/entireio/cli/pull/1662))
- Dependency bumps (charm bubbles/bubbletea/lipgloss, posthog-go; betterleaks held at v1.5.0) ([#1654](https://github.com/entireio/cli/pull/1654))

## [0.8.0] - 2026-07-06

### Added

- A git-refs checkpoint store (per-checkpoint git-ref backend) with ULID checkpoint IDs, ID-kind read routing across git backends, and pre-push push progress ([#1566](https://github.com/entireio/cli/pull/1566), [#1629](https://github.com/entireio/cli/pull/1629), [#1630](https://github.com/entireio/cli/pull/1630), [#1632](https://github.com/entireio/cli/pull/1632))
- `entire agent-help`: machine-readable, agent-facing usage rendered live from the Cobra command tree, plus active and passive discovery paths so no-channel agents (Cursor, Copilot CLI, Factory Droid, MCP hosts) can reach it via `entire help`, the `status` footer, `status --json`, and an MCP tool ([#1562](https://github.com/entireio/cli/pull/1562), [#1585](https://github.com/entireio/cli/pull/1585))
- `entire experts` (hidden, via `entire labs`): ranks prior agent sessions with real evidence for a given path — matching checkpoints, attributed lines, skills, tools, and MCP servers — without exposing prompts or transcripts, routed to the repo's entire-api cell with an identity token ([#1573](https://github.com/entireio/cli/pull/1573), [#1588](https://github.com/entireio/cli/pull/1588))
- `entire api`, a `gh api`-style authenticated passthrough that dials the control-plane core (default) or your home entire-api cell (`--to cell`) with the right bearer, filling `{owner}`/`{repo}`/`{repo_id}` placeholders from the current repo ([#1605](https://github.com/entireio/cli/pull/1605))
- `entire auth token` is now visible and takes `--jurisdiction <slug>` to mint a jurisdictional identity token for that jurisdiction's entire-api cells ([#1619](https://github.com/entireio/cli/pull/1619))
- Pi review-runner adapter, so Pi can drive `entire review` ([#1313](https://github.com/entireio/cli/pull/1313))
- Codex session token diagnostics under `entire labs` ([#1558](https://github.com/entireio/cli/pull/1558))
- Interactive one-shot `entire repo mirror create` now offers a cluster picker ([#1645](https://github.com/entireio/cli/pull/1645))

### Changed

- Control-plane commands (`org`, `project`, `repo`, `grant`) now print human-readable confirmations by default; the wire JSON (including `repo create`'s `entire://` remote) moved behind `--json`. Empty `--json` lists emit `[]`, and success messages moved from stderr to stdout ([#1626](https://github.com/entireio/cli/pull/1626))
- Each checkpoint now stores the full compacted transcript with a scope marker, so every checkpoint is self-contained ([#1581](https://github.com/entireio/cli/pull/1581))
- git-remote-entire authenticates git pushes with persisted jurisdictional access tokens, and the `ENTIRE_TOKEN` (CI) path was migrated to jurisdiction tokens ([#1621](https://github.com/entireio/cli/pull/1621), [#1622](https://github.com/entireio/cli/pull/1622))
- git-remote-entire binaries are now published per-commit to the public release bucket ([#1623](https://github.com/entireio/cli/pull/1623))
- `entire activity` and `entire recap` route through the entire-api cell client ([#1592](https://github.com/entireio/cli/pull/1592))
- Checkpoint writes are gated on repo policy support, with telemetry for policy-blocked hooks ([#1541](https://github.com/entireio/cli/pull/1541), [#1586](https://github.com/entireio/cli/pull/1586))
- `entire review` raised its timeouts (reviewer 10m→20m) and `--timeout` now also governs the judge (default 5m), plus an agent-safe plain-text findings fallback when stdout isn't a terminal ([#1584](https://github.com/entireio/cli/pull/1584), [#1598](https://github.com/entireio/cli/pull/1598))
- `entire repo mirror create` splits placement and clone into separate progress steps and warns when creating against an admin-suspended mirror (sunset collaborator verbs removed) ([#1587](https://github.com/entireio/cli/pull/1587), [#1602](https://github.com/entireio/cli/pull/1602))
- `entire attach` warns on an empty transcript, captures the session footer, and notes when an amend fails ([#1568](https://github.com/entireio/cli/pull/1568))
- Removed `checkpoint_version` from checkpoint metadata ([#1620](https://github.com/entireio/cli/pull/1620))

### Fixed

- Ctrl-C now escapes shell loops and aborts cleanly, closing a keyring-interrupt race in the signal-abort path ([#1604](https://github.com/entireio/cli/pull/1604), [#1625](https://github.com/entireio/cli/pull/1625))
- Fixed the Codex Windows hook fallback ([#1555](https://github.com/entireio/cli/pull/1555))
- Wrong-cluster clone errors are now surfaced clearly in git-remote-entire ([#1575](https://github.com/entireio/cli/pull/1575))

### Housekeeping

- De-slop pass: removed dead code and deduplicated hot spots (−5.6k lines) ([#1606](https://github.com/entireio/cli/pull/1606))
- Removed a dead `entiredb-original-url` read path in checkpoint/remote ([#1624](https://github.com/entireio/cli/pull/1624))
- Build checkpoint subtree paths via a `path.Join` helper (no tree change) ([#1576](https://github.com/entireio/cli/pull/1576))
- Resolved goconst lint findings for checkpoint/trail, and fixed a red main by routing corecmd stub handlers through `printJSON` ([#1594](https://github.com/entireio/cli/pull/1594), [#1640](https://github.com/entireio/cli/pull/1640))
- Added agent-safe CLI fallback guidance and a review rule to the docs ([#1596](https://github.com/entireio/cli/pull/1596))
- Pretty-print the vendored OpenAPI spec via jq ([#1603](https://github.com/entireio/cli/pull/1603))
- E2E: `e2e-checkpoint-store`'s blank agent now runs all agents, the Copilot GitHub token is scoped to the copilot-cli agent, and droid/claude-code subagent flakes were fixed ([#1580](https://github.com/entireio/cli/pull/1580), [#1583](https://github.com/entireio/cli/pull/1583), [#1599](https://github.com/entireio/cli/pull/1599))
- Dependency bumps ([#1608](https://github.com/entireio/cli/pull/1608), [#1609](https://github.com/entireio/cli/pull/1609))

## [0.7.8] - 2026-06-30

### Added

- `entire import` brings sessions created before Entire was enabled into checkpoints, with support for Cursor, Pi, Factory, Codex, Copilot, and Gemini ([#1527](https://github.com/entireio/cli/pull/1527), [#1540](https://github.com/entireio/cli/pull/1540))
- Sessions can now be adopted across repos and worktrees, and ACTIVE sessions whose agent has exited are finalized automatically ([#1472](https://github.com/entireio/cli/pull/1472), [#1488](https://github.com/entireio/cli/pull/1488))
- Multi-agent review profiles for `entire review` ([#1312](https://github.com/entireio/cli/pull/1312))
- OpenAI Privacy Filter with a pre-push redaction architecture ([#1214](https://github.com/entireio/cli/pull/1214))
- Codex token-usage diagnostics ([#1393](https://github.com/entireio/cli/pull/1393))
- A `.worktreeinclude` file for controlling worktree contents ([#1517](https://github.com/entireio/cli/pull/1517))
- `entire repo clone`, a `visibility` verb, and `entire repo mirror list --show-available` for working with mirrored repositories ([#1529](https://github.com/entireio/cli/pull/1529), [#1531](https://github.com/entireio/cli/pull/1531), [#1490](https://github.com/entireio/cli/pull/1490))
- Control-plane CLI gained org/project `get`+`delete`, repo grant `list`+`remove`, and friendly-name resolution ([#1499](https://github.com/entireio/cli/pull/1499), [#1498](https://github.com/entireio/cli/pull/1498))
- Hidden checkpoint policy command plus repo-level checkpoint policy enforcement ([#1508](https://github.com/entireio/cli/pull/1508), [#1509](https://github.com/entireio/cli/pull/1509))

### Changed

- Checkpoints now record storage-version metadata, run format-compatibility checks, and surface a `compact_transcript` path in `metadata.json`; the compact `transcript.jsonl` is stored and pushed in v1 checkpoints ([#1494](https://github.com/entireio/cli/pull/1494), [#1507](https://github.com/entireio/cli/pull/1507), [#1515](https://github.com/entireio/cli/pull/1515), [#1419](https://github.com/entireio/cli/pull/1419))
- `entire explain` enriches its JSON summary and surfaces list truncation ([#1560](https://github.com/entireio/cli/pull/1560))
- The CLI sends a versioned `User-Agent` (`entire-cli/{version}`) and collects the installed git version in telemetry ([#1489](https://github.com/entireio/cli/pull/1489), [#1520](https://github.com/entireio/cli/pull/1520))
- Connect timeouts were loosened for slow links ([#1487](https://github.com/entireio/cli/pull/1487))
- The Entire search skill is now opt-in ([#1521](https://github.com/entireio/cli/pull/1521))
- The Pi extension was updated for context injection ([#1469](https://github.com/entireio/cli/pull/1469))
- Refined checkpoint version-policy error handling ([#1528](https://github.com/entireio/cli/pull/1528))

### Fixed

- Copilot no longer creates phantom sessions for subagent turns ([#1578](https://github.com/entireio/cli/pull/1578))
- Fixed Cursor hook misattribution and added Cursor token-usage support ([#1263](https://github.com/entireio/cli/pull/1263))
- `entire review` no longer wedges multi-agent runs on "Finalizing output..." ([#1561](https://github.com/entireio/cli/pull/1561))
- Attribution `why` prompts are now honest, with unified blame/why line syntax ([#1535](https://github.com/entireio/cli/pull/1535))
- `entire grant` resolves repos by name, supports `github:` handle grantees, and returns a repo clone URL ([#1549](https://github.com/entireio/cli/pull/1549))
- Control-plane commands now display the core a request actually dials, and cluster-addressed `repo mirror` commands route to the cluster's core ([#1478](https://github.com/entireio/cli/pull/1478), [#1475](https://github.com/entireio/cli/pull/1475))
- Stopped shallow-fetching the metadata tip, fixing a false "disconnected" state ([#1443](https://github.com/entireio/cli/pull/1443))
- ULID checkpoint IDs are now recognized alongside legacy hex ([#1546](https://github.com/entireio/cli/pull/1546))
- `entire activity` truncates repo names rune-safely in the repo chart ([#1473](https://github.com/entireio/cli/pull/1473))
- OPF prompt defaults are ordered correctly, and OPF progress is routed to stderr instead of `/dev/tty` ([#1464](https://github.com/entireio/cli/pull/1464), [#1470](https://github.com/entireio/cli/pull/1470))
- Fixed escaping in help text ([#1553](https://github.com/entireio/cli/pull/1553))

### Housekeeping

- Major checkpoint-storage refactor toward pluggable stores: split into persistent/ephemeral stores with generic read/write, a store registry + topology, an `Open` factory facade, unified committed writes behind `Store.Write`, an extracted persistent contract under `api/checkpoint`, and a `treeWriter` for checkpoint writes; removed the checkpoints v1.1 mirror machinery ([#1451](https://github.com/entireio/cli/pull/1451), [#1480](https://github.com/entireio/cli/pull/1480), [#1481](https://github.com/entireio/cli/pull/1481), [#1495](https://github.com/entireio/cli/pull/1495), [#1504](https://github.com/entireio/cli/pull/1504), [#1533](https://github.com/entireio/cli/pull/1533), [#1556](https://github.com/entireio/cli/pull/1556), [#1454](https://github.com/entireio/cli/pull/1454), [#1482](https://github.com/entireio/cli/pull/1482))
- Added a manual-dispatch `e2e-checkpoint-store` workflow and tackled failing E2E tests ([#1567](https://github.com/entireio/cli/pull/1567), [#1577](https://github.com/entireio/cli/pull/1577))
- De-flaked the ColdPathFailover redirect-target test and stopped `resolvePushSettings` tests from fetching github.com ([#1574](https://github.com/entireio/cli/pull/1574), [#1463](https://github.com/entireio/cli/pull/1463))
- Removed the `ireturn` lint and its directives, and refreshed/regenerated the Core API OpenAPI spec and client ([#1548](https://github.com/entireio/cli/pull/1548), [#1502](https://github.com/entireio/cli/pull/1502), [#1518](https://github.com/entireio/cli/pull/1518), [#1512](https://github.com/entireio/cli/pull/1512))
- `mise run dev:publish` now always installs to `~/go/bin` (ignoring stray `$GOBIN`) and allows a custom target directory ([#1550](https://github.com/entireio/cli/pull/1550), [#1543](https://github.com/entireio/cli/pull/1543))
- Docs: README now mentions tap trust, and the Codex hooks feature-flag docs were updated ([#1534](https://github.com/entireio/cli/pull/1534), [#1545](https://github.com/entireio/cli/pull/1545))
- Dependency bumps ([#1564](https://github.com/entireio/cli/pull/1564), [#1563](https://github.com/entireio/cli/pull/1563), [#1526](https://github.com/entireio/cli/pull/1526), [#1525](https://github.com/entireio/cli/pull/1525), [#1524](https://github.com/entireio/cli/pull/1524), [#1516](https://github.com/entireio/cli/pull/1516), [#1485](https://github.com/entireio/cli/pull/1485), [#1467](https://github.com/entireio/cli/pull/1467), [#1466](https://github.com/entireio/cli/pull/1466), [#1465](https://github.com/entireio/cli/pull/1465))

### Thanks

Thanks to @SnowingFox for fixing Cursor hook misattribution and adding Cursor token-usage support, @suhaanthayyil for honest `why` prompts and unified blame/why line syntax, @Mohit-Katyal for rune-safe repo-name truncation in the activity chart, and @ronaldtebrake for updating the Codex hooks feature-flag docs!

## [0.7.7] - 2026-06-18

### Added

- `entire trail` (work in progress): trail context is now injected into the model when trails are enabled, an `entire trail delete` subcommand was added, and `entire trail create --branch` defaults to the checked-out branch, alongside command-behavior fixes ([#1435](https://github.com/entireio/cli/pull/1435), [#1455](https://github.com/entireio/cli/pull/1455), [#1456](https://github.com/entireio/cli/pull/1456), [#1447](https://github.com/entireio/cli/pull/1447))
- Interactive resume picker for stopped/idle sessions ([#1445](https://github.com/entireio/cli/pull/1445))
- `entire repo mirror collaborators` with `add`/`remove`/`list` subcommands ([#1458](https://github.com/entireio/cli/pull/1458))
- `ENTIRE_TOKEN` support, along with git-remote-entire push reliability fixes ([#1438](https://github.com/entireio/cli/pull/1438))

### Changed

- Auth was hardened by removing static fallbacks, the legacy store, and the v1 provider ([#1410](https://github.com/entireio/cli/pull/1410))
- External agent transcripts are now compacted for `--full`/`--verbose` display ([#1421](https://github.com/entireio/cli/pull/1421))
- Runner configs moved from `.entire/runners/v2` to `.entire/runners` ([#1442](https://github.com/entireio/cli/pull/1442))
- `entire repo create` now stamps a usable `entire://` remote in its JSON output ([#1441](https://github.com/entireio/cli/pull/1441))

### Fixed

- Fixed dot-dot-prefixed repo path filtering and prevented checkpoint symlink target disclosure ([#1395](https://github.com/entireio/cli/pull/1395), [#1415](https://github.com/entireio/cli/pull/1415))
- `entire auth status` dates are now stable across timezones ([#1407](https://github.com/entireio/cli/pull/1407))
- Restored the keyring timeout and corrected stale auth fallback comments ([#1430](https://github.com/entireio/cli/pull/1430))
- Existence checks on Entire-owned paths now use `os.Lstat` ([#1449](https://github.com/entireio/cli/pull/1449))
- `entire search` now supports Entire mirror remotes ([#1452](https://github.com/entireio/cli/pull/1452))
- Control-plane commands now handle cross-jurisdiction routing ([#1457](https://github.com/entireio/cli/pull/1457))

### Housekeeping

- Tests now isolate the token store and git config so spawned binaries skip the keychain, and the trail test build was repaired after the auth-fallback removal ([#1450](https://github.com/entireio/cli/pull/1450), [#1448](https://github.com/entireio/cli/pull/1448), [#1436](https://github.com/entireio/cli/pull/1436))
- Parallelized pure agent tests and standardized git test repository setup ([#1406](https://github.com/entireio/cli/pull/1406), [#1390](https://github.com/entireio/cli/pull/1390))
- Copilot E2E now detects the trust dialog case-insensitively ([#1446](https://github.com/entireio/cli/pull/1446))
- Dependency bumps ([#1432](https://github.com/entireio/cli/pull/1432), [#1437](https://github.com/entireio/cli/pull/1437))

### Thanks

Thanks to @stale2000 for fixing dot-dot-prefixed repo path filtering, preventing checkpoint symlink target disclosure, keeping `entire auth status` dates stable across timezones, and improving the test suite!

## [0.7.6] - 2026-06-15

### Added

- `entire blame` and `entire why` labs commands for tracing which session and checkpoint last touched a file or line ([#1305](https://github.com/entireio/cli/pull/1305))
- `entire login` now defaults to a browser sign-in flow with a `--device` fallback, and accepts a `--server` flag to target a specific core (retiring `ENTIRE_AUTH_BASE_URL`) ([#1366](https://github.com/entireio/cli/pull/1366), [#1404](https://github.com/entireio/cli/pull/1404))
- `entire enable` is now reported to the backend ([#1385](https://github.com/entireio/cli/pull/1385))
- Checkpoints v1.1 (work in progress): the v1.1 ref is now pushed to the remote (rollout milestone 2), mirroring is streamlined behind `CommittedRefs`, `entire doctor` checks and repairs the v1.1 committed-read mirror, and topology coverage was extended to the checkpoint picker and cleanup ([#1380](https://github.com/entireio/cli/pull/1380), [#1376](https://github.com/entireio/cli/pull/1376), [#1350](https://github.com/entireio/cli/pull/1350), [#1351](https://github.com/entireio/cli/pull/1351))

### Changed

- `entire search` now supports all result types, aligning the CLI with the web UI ([#1399](https://github.com/entireio/cli/pull/1399))
- Control-plane and data-API commands now follow the active auth context: control-plane commands resolve against the selected context, the data API discovers its endpoint via `/.well-known/entire-api.json`, and `entire repo mirror` mints repo-scoped tokens via cluster discovery ([#1367](https://github.com/entireio/cli/pull/1367), [#1377](https://github.com/entireio/cli/pull/1377), [#1402](https://github.com/entireio/cli/pull/1402))
- Data-API auth handling is now centralized ([#1428](https://github.com/entireio/cli/pull/1428))
- Checkpoint "steps" are now counted by prompts rather than file-modifying turns ([#1347](https://github.com/entireio/cli/pull/1347))
- `entire investigate` renders findings diagrams as top-down box flowcharts ([#1414](https://github.com/entireio/cli/pull/1414))
- `entire checkpoint rewind` is now deprecated ahead of removal ([#1401](https://github.com/entireio/cli/pull/1401))
- Added Entire runner configs ([#1429](https://github.com/entireio/cli/pull/1429))

### Fixed

- Hardened the browser sign-in fallbacks ([#1403](https://github.com/entireio/cli/pull/1403))
- Pi's live skill-capture model is now locked, with a guard against a duplicate extractor ([#1383](https://github.com/entireio/cli/pull/1383))
- Fixed CLI ANSI escape rendering under `TERM=cygwin` ([#1291](https://github.com/entireio/cli/pull/1291))

### Housekeeping

- Tests no longer touch the user's real config, cache, or keychain, and the spawned `entire` binary in E2E tests stays off the real OS keychain ([#1411](https://github.com/entireio/cli/pull/1411), [#1368](https://github.com/entireio/cli/pull/1368))
- Fixed a flaky `TestSafelyAdvanceLocalRef` temp-dir cleanup race ([#1378](https://github.com/entireio/cli/pull/1378))
- Refreshed the coreapi spec to tolerate unknown response fields ([#1375](https://github.com/entireio/cli/pull/1375))
- Fixed a lint/package-name issue ([#1418](https://github.com/entireio/cli/pull/1418))
- Updated the CLI docs overview link ([#1379](https://github.com/entireio/cli/pull/1379))
- Dependency bumps ([#1416](https://github.com/entireio/cli/pull/1416), [#1426](https://github.com/entireio/cli/pull/1426))

### Thanks

Thanks to @suhaanthayyil for contributing the `entire blame` and `entire why` labs commands!

## [0.7.5] - 2026-06-04

### Security

- Closed a path-traversal / arbitrary-file-write vulnerability across the checkpoint, session, and agent-lifecycle paths: identifiers read from the shared `entire/checkpoints/v1` branch or from agent hook input flowed into filesystem paths without validation, so a crafted session ID could overwrite arbitrary files on `entire session resume` / `entire checkpoint rewind`. IDs are now validated at the read/dispatch boundaries, with `os.Root` containment as defense in depth ([#1365](https://github.com/entireio/cli/pull/1365))

### Fixed

- `git-remote-entire` now relays helper-status before checking the send-pack exit code, so per-ref rejections (branch protection, ref-name conflicts, permission denials) surface as `! [remote rejected]` with the real reason instead of a bare `send-pack exited with error: exit status 1` ([#1364](https://github.com/entireio/cli/pull/1364))

## [0.7.4] - 2026-06-04

### Added

- `git-remote-entire` now silently re-mints expired login tokens from a stored refresh token instead of forcing a re-login, with rotation serialized across processes so concurrent invocations (e.g. recursive submodule fetch) don't replay a single-use refresh token ([#1337](https://github.com/entireio/cli/pull/1337))
- `ENTIRE_TOKEN` env override for `git-remote-entire`, for CI and workload-identity use where an interactive login isn't possible ([#1321](https://github.com/entireio/cli/pull/1321))
- `git-remote-entire` gained `--version` and `--help` flags ([#1354](https://github.com/entireio/cli/pull/1354))
- `entire auth use` now tab-completes context names ([#1358](https://github.com/entireio/cli/pull/1358))
- Generic slash-command skill invocations are now captured as skill events ([#1333](https://github.com/entireio/cli/pull/1333))
- Checkpoints v1.1 (work in progress): committed-read support extended to rewind, review, activity, and session resume, plus v1-ref mirroring for v1.1 reads and a committed-ref topology seam ([#1316](https://github.com/entireio/cli/pull/1316), [#1329](https://github.com/entireio/cli/pull/1329), [#1330](https://github.com/entireio/cli/pull/1330), [#1331](https://github.com/entireio/cli/pull/1331), [#1332](https://github.com/entireio/cli/pull/1332), [#1335](https://github.com/entireio/cli/pull/1335))

### Changed

- Simplified the `entire auth` surface: dropped support for the sunset `ent_` PATs (removing `auth list` and `auth revoke`), made `auth status` show your identity, active context, and the active sessions on that core, and routed `logout`/`logout --all` through entire-core to revoke exactly those sessions — fixing a logout/status bug that previously called entire.io's PAT endpoint and returned HTTP 400 ([#1341](https://github.com/entireio/cli/pull/1341))
- `git-remote-entire` now stamps a versioned `User-Agent` (`git-remote-entire/<version>`) on every outbound HTTP request, so the helper is identifiable in upstream access logs ([#1348](https://github.com/entireio/cli/pull/1348))
- `entire repo mirror create` skips clone polling when the upstream has no refs, printing a short note and returning instead of waiting out the timeout ([#1357](https://github.com/entireio/cli/pull/1357))
- `entire repo mirror create` now explains suspended mirrors with resume guidance instead of a generic error ([#1344](https://github.com/entireio/cli/pull/1344))
- Better alignment of the labs commands ([#1345](https://github.com/entireio/cli/pull/1345))
- Minor cosmetic tweaks to command output ([#1343](https://github.com/entireio/cli/pull/1343))

### Housekeeping

- Auth review follow-ups and a keyring-safe `cli` `TestMain` ([#1360](https://github.com/entireio/cli/pull/1360))
- Made the `GitTerminalPromptOnIsNotAgent` test hermetic ([#1361](https://github.com/entireio/cli/pull/1361))
- Dependency bumps: `actions/checkout`, `github/codeql-action`, and the Go dependencies group ([#1338](https://github.com/entireio/cli/pull/1338), [#1339](https://github.com/entireio/cli/pull/1339), [#1340](https://github.com/entireio/cli/pull/1340))

## [0.7.3] - 2026-06-02

### Fixed

- Fixed a bug where internal API calls didn't follow a redirect properly ([#1327](https://github.com/entireio/cli/pull/1327))

## [0.7.2] - 2026-06-02

### Fixed

- macOS release binaries are Developer ID signed and notarized again. Adding the `git-remote-entire` binary in 0.7.0 gave the release builds explicit ids that no longer matched the notarization step's default filter, so 0.7.0 shipped ad-hoc-signed binaries that macOS Gatekeeper refused to run — surfacing as Homebrew shell-completion errors and `killed` on launch ([#1324](https://github.com/entireio/cli/pull/1324))

### Housekeeping

- The release workflow now fails closed when any macOS binary is not Developer ID signed, so an un-notarized build can no longer ship silently ([#1324](https://github.com/entireio/cli/pull/1324))

## [0.7.0] - 2026-06-02

### Added

- The `git-remote-entire` remote helper now ships inside the CLI and activates from a shared `contexts.json` login, so `entire://` remotes work without a separately installed helper ([#1306](https://github.com/entireio/cli/pull/1306))
- Control-plane CLI backed by a generated Core API client — manage orgs, projects, repos, grants, and mirrors directly from `entire` (work in progress) ([#1299](https://github.com/entireio/cli/pull/1299))
- Checkpoints v1.1 (work in progress): committed checkpoints can be mirrored to a v1 custom ref (opt-in, local-only), with v1.1 write support and `entire explain` reading the new format ([#1300](https://github.com/entireio/cli/pull/1300), [#1315](https://github.com/entireio/cli/pull/1315), [#1311](https://github.com/entireio/cli/pull/1311))
- `entire investigate` labs command: an experimental multi-agent investigation loop ([#1231](https://github.com/entireio/cli/pull/1231))
- Skill event metadata is now captured for Claude and Pi ([#1292](https://github.com/entireio/cli/pull/1292))

### Changed

- `entire login` is simpler — dropped the clipboard copy and code-entry prompt added in 0.6.3 ([#1322](https://github.com/entireio/cli/pull/1322))
- Internal auth rework spanning auth contexts, cluster trust, and the control-plane client: simplified contexts (removed the cluster-binding model and command surface, "login server" wording, clear `current_context` on delete), hardened cluster trust with ephemeral binding and a `HostInCluster` specificity floor, auto-select v2 auth on split-host, routed `status`/`list`/`revoke`/`logout` through `TokenForResource`, pinned the `AuthBaseURL` default, added a control-plane client keyring deadline, and raised the dial timeout 500ms → 2s ([#1318](https://github.com/entireio/cli/pull/1318), [#1319](https://github.com/entireio/cli/pull/1319), [#1309](https://github.com/entireio/cli/pull/1309), [#1290](https://github.com/entireio/cli/pull/1290), [#1258](https://github.com/entireio/cli/pull/1258), [#1297](https://github.com/entireio/cli/pull/1297), [#1307](https://github.com/entireio/cli/pull/1307), [#1317](https://github.com/entireio/cli/pull/1317))
- Checkpoints v1 restored as the source of truth — the v2 dual-read path was removed ([#1285](https://github.com/entireio/cli/pull/1285))
- Pi model is now backfilled into checkpoint metadata from the transcript ([#1298](https://github.com/entireio/cli/pull/1298))

### Fixed

- `entire install` points Windows users at Scoop instead of failing ([#1289](https://github.com/entireio/cli/pull/1289))
- Checkpoint commits reachable only through relative `alternates` (shared clones) are now resolvable by go-git ([#1288](https://github.com/entireio/cli/pull/1288))
- `entire trail` preserves the forge identifier from `entire://` remote URLs ([#1286](https://github.com/entireio/cli/pull/1286))
- Checkpoint git subprocesses are bounded to their context deadline, so a hung git call can't wedge a hook ([#1282](https://github.com/entireio/cli/pull/1282))
- The CLI no longer reports an unknown revision after a `go install` upgrade ([#1273](https://github.com/entireio/cli/pull/1273))
- Local-dev builds fall back to the `PATH` binary when the local build is broken ([#1274](https://github.com/entireio/cli/pull/1274))
- Mirror connection reuse: the probe body is now drained before close so the idle connection pool actually works ([#1320](https://github.com/entireio/cli/pull/1320))

### Housekeeping

- Per-phase perf spans added to checkpoint pre-push ([#1281](https://github.com/entireio/cli/pull/1281))
- Removed dead code and deduped redundant review/strategy tests ([#1303](https://github.com/entireio/cli/pull/1303), [#1302](https://github.com/entireio/cli/pull/1302), [#1301](https://github.com/entireio/cli/pull/1301))
- Trimmed the CLAUDE.md file, added the current Pi extension config, and ship the `git-remote-entire` helper during `mise run dev:publish` ([#1295](https://github.com/entireio/cli/pull/1295), [#1314](https://github.com/entireio/cli/pull/1314), [#1308](https://github.com/entireio/cli/pull/1308))
- Dependency bumps: go-dependencies group, `goreleaser/goreleaser-action` 7.2.1 → 7.2.2 ([#1293](https://github.com/entireio/cli/pull/1293), [#1227](https://github.com/entireio/cli/pull/1227))

## [0.6.3] - 2026-05-27

### Added

- `entire login` copies the device code to your clipboard, falling back to the printed code if clipboard access fails ([#1093](https://github.com/entireio/cli/pull/1093))

### Fixed

- Checkpoint metadata reconciliation (`cherryPickOnto`) is much faster — roughly 66s → 7s for 50 commits ([#1248](https://github.com/entireio/cli/pull/1248))
- `entire activity` no longer fails with "unexpected end of JSON input" for active accounts — the API response body cap was raised from 1 MiB to 16 MiB ([#1228](https://github.com/entireio/cli/pull/1228))
- Checkpoint sync reliability: replay local-only checkpoints when a fetch finds a diverged remote, and preserve diverged refs so `entire resume` no longer reports "session log not available" when the local metadata branch is stale ([#1251](https://github.com/entireio/cli/pull/1251), [#1252](https://github.com/entireio/cli/pull/1252))
- Checkpoint commits reachable only through `.git/objects/info/alternates` (shared clones) are no longer treated as missing during metadata rebase and push ([#1268](https://github.com/entireio/cli/pull/1268))
- Prevent a pack-file race during checkpoint sync by disabling auto-gc on fetches; legacy shallow checkpoint repos are auto-unshallowed so ancestry-dependent commands keep working ([#1276](https://github.com/entireio/cli/pull/1276))
- Route checkpoint pushes to the provider host when the origin protocol can't be mapped to a git transport (e.g. `entire://`), fixing failed pushes and a wedged remote helper ([#1279](https://github.com/entireio/cli/pull/1279))
- Read global git config stored behind symlinked directories (e.g. a dotfile-managed `~/.config`), silencing repeated "path escapes from parent" warnings during checkpoint push ([#1278](https://github.com/entireio/cli/pull/1278))

### Housekeeping

- Documentation: Pi added to agent listings, the hook table, and architecture guides ([#1233](https://github.com/entireio/cli/pull/1233))
- Fixed gemini-cli and opencode E2E harness defects (test infrastructure, not product code) ([#1277](https://github.com/entireio/cli/pull/1277))
- Go bumped to 1.26.3 ([#1243](https://github.com/entireio/cli/pull/1243))
- Dependency bumps: go-dependencies group, `github/codeql-action` 4.35.4 → 4.36.0 ([#1255](https://github.com/entireio/cli/pull/1255), [#1254](https://github.com/entireio/cli/pull/1254))

### Thanks

Thanks to @godswillumukoro for adding Pi to the agent listings, hook table, and architecture guides!

## [0.6.2] - 2026-05-18

### Added

- Pi coding agent integration is now internal ([#1170](https://github.com/entireio/cli/pull/1170), [#1173](https://github.com/entireio/cli/pull/1173))
- User-defined redaction rules and rule packs ([#1076](https://github.com/entireio/cli/pull/1076))
- Codex post-tool-use hook support and updated hook handling ([#1155](https://github.com/entireio/cli/pull/1155))
- `entire review` streams agent events live via JSONL output modes ([#1192](https://github.com/entireio/cli/pull/1192))
- CodeQL workflow scanning GitHub Actions on fork-safe PRs ([#1176](https://github.com/entireio/cli/pull/1176))
- First-time contributors guide ([#1189](https://github.com/entireio/cli/pull/1189))

### Changed

- `entire review` improvements: live multi-agent progress and failure reliability; default scope now compares against mainline with a `--base` flag and includes uncommitted changes; review preferences moved from project to local preferences; drill-in scrolling and post-run access; clearer failure reason when findings aren't saved; skill discovery deduped by invocation name; warning when the review manifest isn't persisted ([#1167](https://github.com/entireio/cli/pull/1167), [#1175](https://github.com/entireio/cli/pull/1175), [#1181](https://github.com/entireio/cli/pull/1181), [#1184](https://github.com/entireio/cli/pull/1184), [#1185](https://github.com/entireio/cli/pull/1185), [#1165](https://github.com/entireio/cli/pull/1165), [#1166](https://github.com/entireio/cli/pull/1166))
- `entire recap` clarifies scope and range controls, with better API error messages ([#1161](https://github.com/entireio/cli/pull/1161), [#1157](https://github.com/entireio/cli/pull/1157))
- `entire migrate` deprecated ([#1224](https://github.com/entireio/cli/pull/1224))
- `entire clean --all` is significantly faster, shows progress, and respects Ctrl+C ([#1182](https://github.com/entireio/cli/pull/1182))
- `entire explain --generate` now honors `summary_timeout_seconds`; default raised to 5 minutes ([#1204](https://github.com/entireio/cli/pull/1204))
- Reduced warning noise from missing Entire git hooks; `commit-msg` hook is now best-effort ([#1191](https://github.com/entireio/cli/pull/1191))

### Fixed

- `entire enable` no longer re-enables previously disabled repos ([#1126](https://github.com/entireio/cli/pull/1126))
- `entire review` TUI line wrapping ([#1158](https://github.com/entireio/cli/pull/1158))
- `entire recap` surfaces real auth/network errors on first run instead of a generic failure ([#1168](https://github.com/entireio/cli/pull/1168))
- Checkpoints v2 (work in progress): dual-write reverted — v1 remains the stable on-disk format while v2 work continues behind the scenes. Migration is now deprecated. Along the way: SHA-256 repository support, rotation push handling, failed-commit bug during migration, cleanup generation metadata materialization, sub-agent same-branch support, push speedups, and clearer push failure messages ([#1213](https://github.com/entireio/cli/pull/1213), [#1150](https://github.com/entireio/cli/pull/1150), [#1148](https://github.com/entireio/cli/pull/1148), [#1180](https://github.com/entireio/cli/pull/1180), [#1190](https://github.com/entireio/cli/pull/1190), [#1212](https://github.com/entireio/cli/pull/1212), [#1209](https://github.com/entireio/cli/pull/1209), [#1216](https://github.com/entireio/cli/pull/1216), [#1196](https://github.com/entireio/cli/pull/1196), [#1147](https://github.com/entireio/cli/pull/1147), [#1169](https://github.com/entireio/cli/pull/1169), [#1179](https://github.com/entireio/cli/pull/1179))

### Housekeeping

- Local test reliability and output improvements ([#1154](https://github.com/entireio/cli/pull/1154))
- Auth follow-ups: provider routing, URL normalization, expiry preflight, HTTP timeouts ([#1156](https://github.com/entireio/cli/pull/1156))
- Test speedups and stabilizations: shaved 2 minutes off test runtime, avoided external agent type collision in rewind test, removed hardcoded dates ([#1217](https://github.com/entireio/cli/pull/1217), [#1219](https://github.com/entireio/cli/pull/1219), [#1221](https://github.com/entireio/cli/pull/1221))
- `mise.local.toml` gitignored ([#1174](https://github.com/entireio/cli/pull/1174))
- Dependency bumps: go-dependencies group, `go-git/go-billy/v6` → 6.0.0-alpha.1, `actions/create-github-app-token` 3.1.1 → 3.2.0 ([#1178](https://github.com/entireio/cli/pull/1178), [#1183](https://github.com/entireio/cli/pull/1183), [#1202](https://github.com/entireio/cli/pull/1202))

### Thanks

Thanks to @ChetanReddyC for fixing `entire enable` so it no longer re-enables disabled repos!
Thanks to @numman-ali for honoring `summary_timeout_seconds` in `entire explain --generate` and raising the default to 5 minutes!

## [0.6.1] - 2026-05-07

### Added

- New `entire labs` command discovery for surfacing experimental commands ([#1130](https://github.com/entireio/cli/pull/1130))
- `entire labs review` command — runs configured review skills inside an agent session, with single- and multi-agent picker flows, a Bubble Tea live dashboard, an optional cross-agent synthesis verdict, and `entire review attach` for post-hoc tagging. Reviews are recorded in checkpoint metadata so future commits know the code was reviewed ([#993](https://github.com/entireio/cli/pull/993), [#1105](https://github.com/entireio/cli/pull/1105), [#1106](https://github.com/entireio/cli/pull/1106), [#1107](https://github.com/entireio/cli/pull/1107), [#1111](https://github.com/entireio/cli/pull/1111), [#1112](https://github.com/entireio/cli/pull/1112))
- `entire recap` command, with an interactive TUI for browsing recaps ([#1015](https://github.com/entireio/cli/pull/1015), [#1113](https://github.com/entireio/cli/pull/1113))
- kubectl-style external command resolution: `entire <name>` falls through to `entire-<name>` on PATH ([#1104](https://github.com/entireio/cli/pull/1104))
- Managed plugin install directory and `ENTIRE_PLUGIN_DATA_DIR` for plugin discovery ([#1121](https://github.com/entireio/cli/pull/1121))

### Changed

- Checkpoint commit signing now uses go-git's program signer for custom signing setups ([#1128](https://github.com/entireio/cli/pull/1128))
- Checkpoints v2 (work in progress): dual-write to v1 and v2 during the transition; migration speedups via fast-path checks and rerun de-duplication; clearer completion message after the progress bar ([#1108](https://github.com/entireio/cli/pull/1108), [#1109](https://github.com/entireio/cli/pull/1109), [#1110](https://github.com/entireio/cli/pull/1110), [#1114](https://github.com/entireio/cli/pull/1114))

### Fixed

- `entire attach` now preserves `BaseCommit` and the active session phase ([#1102](https://github.com/entireio/cli/pull/1102))
- Copilot CLI direct-prompt runs no longer fire session hooks unsafely ([#1100](https://github.com/entireio/cli/pull/1100))
- `entire labs review` regressions: missing checkpoint context and review-flow correctness ([#1132](https://github.com/entireio/cli/pull/1132))
- v2 transcripts are no longer sliced in final step ([#1120](https://github.com/entireio/cli/pull/1120))
- Checkpoint signing: the orphan "Initialize metadata branch" commit is now signed ([#1119](https://github.com/entireio/cli/pull/1119))
- Checkpoints v2 migration: generation packing fix ([#1124](https://github.com/entireio/cli/pull/1124))

### Housekeeping

- Refreshed `security-and-privacy.md` against current source ([#1097](https://github.com/entireio/cli/pull/1097))
- Cursor-cli E2E stabilization ([#1101](https://github.com/entireio/cli/pull/1101), [#1103](https://github.com/entireio/cli/pull/1103))
- Dependency bumps: go-dependencies group (`mattn/go-isatty` 0.0.20 → 0.0.22, `go-git/x/plugin/objectsigner/auto` → 0.1.0), `go-git/go-git/v6` 6.0.0-alpha.2 → 6.0.0-alpha.3 ([#1122](https://github.com/entireio/cli/pull/1122), [#1129](https://github.com/entireio/cli/pull/1129), [#1131](https://github.com/entireio/cli/pull/1131))

### Thanks

Thanks to @rkfir-dn for fixing `entire attach` so it preserves session base commit and active phase!
Thanks to @LudovicTOURMAN for adding that the initial commit for the metadata tree will now be signed according to signing settings too!

## [0.6.0] - 2026-05-04

### Added

- Detection of pushes to protected branches, with a clearer warning before the push proceeds ([#1033](https://github.com/entireio/cli/pull/1033))
- Improved auth token management in the CLI ([#1050](https://github.com/entireio/cli/pull/1050))
- `entire explain --generate` now supports external agents for summary generation ([#1044](https://github.com/entireio/cli/pull/1044))
- `entire search` TUI gains a unified palette with the activity view, markdown snippet rendering, and shell completions ([#1053](https://github.com/entireio/cli/pull/1053))
- Homebrew now prompts users to update when a new version is released, and Homebrew cask completions are generated at install time ([#1057](https://github.com/entireio/cli/pull/1057), [#1085](https://github.com/entireio/cli/pull/1085))
- Nested perf spans render in traces for richer debugging ([#1073](https://github.com/entireio/cli/pull/1073))

### Changed

- CLI restructured around `session` / `checkpoint` / `agent` / `auth` / `doctor` command groups ([#1062](https://github.com/entireio/cli/pull/1062))
- Charm TUI stack upgraded to v2; dispatch repo links added to the dispatch wizard ([#1048](https://github.com/entireio/cli/pull/1048))
- TUI navigation help aligned across `entire activity` and `entire search` ([#1058](https://github.com/entireio/cli/pull/1058), [#1064](https://github.com/entireio/cli/pull/1064))
- `entire explain` generated summary is now formatted ([#1078](https://github.com/entireio/cli/pull/1078))
- Auto-update prompt aligned across all installers ([#1083](https://github.com/entireio/cli/pull/1083))
- TTY detection simplified via `testing.Testing()` and OS-level process detachment ([#1029](https://github.com/entireio/cli/pull/1029))
- Switched secret scanning back to betterleaks, with tightened redaction coverage and improved database credential redaction ([#1043](https://github.com/entireio/cli/pull/1043), [#1045](https://github.com/entireio/cli/pull/1045), [#1068](https://github.com/entireio/cli/pull/1068))
- Checkpoints v2 (work in progress): expose CLI version to external agents for compact transcripts; cleaner migration output and completion message; use checkpoint creation time for generation calc with a lower default retention; push v2 refs in parallel ([#1032](https://github.com/entireio/cli/pull/1032), [#1059](https://github.com/entireio/cli/pull/1059), [#1088](https://github.com/entireio/cli/pull/1088), [#1089](https://github.com/entireio/cli/pull/1089), [#1094](https://github.com/entireio/cli/pull/1094))

### Fixed

- Cursor sessions no longer get mis-identified as Claude Code ([#1082](https://github.com/entireio/cli/pull/1082))
- `entire explain` works with partial-clone checkpoint repositories ([#1069](https://github.com/entireio/cli/pull/1069))
- Agent-neutral wording in the `entire explain` empty-state message ([#1086](https://github.com/entireio/cli/pull/1086))
- False PATH conflict detection in the installer ([#1038](https://github.com/entireio/cli/pull/1038))
- Checkpoints v2 migration: preserve attribution metadata; clean up v1-named transcript files on `/full/current`; handle missing v1 sessions; check archived v2 transcripts; correct generation packing ([#1035](https://github.com/entireio/cli/pull/1035), [#1034](https://github.com/entireio/cli/pull/1034), [#1071](https://github.com/entireio/cli/pull/1071), [#1080](https://github.com/entireio/cli/pull/1080), [#1091](https://github.com/entireio/cli/pull/1091))

### Housekeeping

- Centralized TUI keybindings via `bubbles/key` in preparation for Bubble Tea v2 ([#1060](https://github.com/entireio/cli/pull/1060))
- Expanded checkpoints v2 validation coverage and pruned subsumed tests in the strategy package ([#1012](https://github.com/entireio/cli/pull/1012), [#1077](https://github.com/entireio/cli/pull/1077))
- Dependency bumps: go-dependencies group (incl. `posthog-go` 1.12.1 → 1.12.4), `goreleaser/goreleaser-action` 7.1.0 → 7.2.1, `slackapi/slack-github-action` 3.0.1 → 3.0.3 ([#1031](https://github.com/entireio/cli/pull/1031), [#1087](https://github.com/entireio/cli/pull/1087), [#1055](https://github.com/entireio/cli/pull/1055), [#1016](https://github.com/entireio/cli/pull/1016), [#1095](https://github.com/entireio/cli/pull/1095))

### Thanks

Thanks to @KuaaMU for making the `entire explain` empty-state message agent-neutral!

## [0.5.6] - 2026-04-24

### Added

- `entire activity` command to show recent session activity ([#999](https://github.com/entireio/cli/pull/999))
- `entire dispatch` command to generate dispatches from checkpoints, using the `/api/v1/repositories` endpoint for the dispatch wizard ([#1004](https://github.com/entireio/cli/pull/1004), [#1023](https://github.com/entireio/cli/pull/1023))
- `entire explain` accepts a checkpoint ID or commit SHA as a positional argument ([#990](https://github.com/entireio/cli/pull/990))
- `entire explain --generate` summary provider with improved observability ([#887](https://github.com/entireio/cli/pull/887))
- `--json` output for `entire status` ([#975](https://github.com/entireio/cli/pull/975))
- Checkpoint commit signing (SSH/GPG), with object signer checks moved before registration and fixes for 1Password and bare public-key setups ([#960](https://github.com/entireio/cli/pull/960), [#1020](https://github.com/entireio/cli/pull/1020), [#1002](https://github.com/entireio/cli/pull/1002))
- Filtered fetches for checkpoint refs to reduce clone/fetch size ([#996](https://github.com/entireio/cli/pull/996))
- Session linkage preserved across `git rebase`, `git commit --amend`, and `git reset` ([#947](https://github.com/entireio/cli/pull/947), [#948](https://github.com/entireio/cli/pull/948))
- External agents can register in the `entire attach` flow ([#986](https://github.com/entireio/cli/pull/986))
- VS Code-compatible payloads for Copilot hooks ([#888](https://github.com/entireio/cli/pull/888))
- Actionable, classified error messages for Claude CLI failures ([#963](https://github.com/entireio/cli/pull/963))
- Inline auto-update prompt after version notification ([#997](https://github.com/entireio/cli/pull/997))
- Warning when `entire enable` runs but the CLI is not installed in agent hooks ([#929](https://github.com/entireio/cli/pull/929))
- Devcontainer setup for GitHub Codespaces / VS Code ([#940](https://github.com/entireio/cli/pull/940))
- Vercel branch deploy config to exclude `entire/*` branches ([#904](https://github.com/entireio/cli/pull/904))
- Checkpoints v2 (work in progress): `attach` command support, health checks in `entire doctor`, `checkpoints_version` setting with v2-only option, retention-based cleanup in `entire clean`, external-agent transcript compaction, transcript blob reuse across turn-end checkpoints, and `full.jsonl` renamed to `raw_transcript` ([#955](https://github.com/entireio/cli/pull/955), [#946](https://github.com/entireio/cli/pull/946), [#1001](https://github.com/entireio/cli/pull/1001), [#970](https://github.com/entireio/cli/pull/970), [#972](https://github.com/entireio/cli/pull/972), [#980](https://github.com/entireio/cli/pull/980), [#984](https://github.com/entireio/cli/pull/984), [#944](https://github.com/entireio/cli/pull/944))

### Changed

- Improved `entire enable` flow for folders that are not yet git repositories ([#978](https://github.com/entireio/cli/pull/978))
- Reduced duplication between `enable` and `configure` flows ([#950](https://github.com/entireio/cli/pull/950))
- Consolidated TTY detection into the `interactive` package; honor `PI_CODING_AGENT` to skip interactive prompts ([#1011](https://github.com/entireio/cli/pull/1011), [#926](https://github.com/entireio/cli/pull/926))
- Guard `entire attach` against overwriting checkpoints created on other machines ([#1014](https://github.com/entireio/cli/pull/1014))
- Strategy now guards against writing empty-session metadata stubs ([#1022](https://github.com/entireio/cli/pull/1022))
- Hook messages renamed from "Powered by Entire" to "Entire CLI" ([#965](https://github.com/entireio/cli/pull/965))
- Consistent rewind/resume continuation wording across agents ([#987](https://github.com/entireio/cli/pull/987))
- More descriptive output checkpoints are pushed during normal `git push` ([#927](https://github.com/entireio/cli/pull/927))
- Refactored checkpoint remote URL resolution and `ENTIRE_CHECKPOINT_TOKEN` handling ([#989](https://github.com/entireio/cli/pull/989))

### Fixed

- Codex token usage normalization ([#1021](https://github.com/entireio/cli/pull/1021))
- Factory AI Droid fallback tool-use IDs ([#942](https://github.com/entireio/cli/pull/942))
- `entire explain` fetches metadata from the remote when missing locally ([#953](https://github.com/entireio/cli/pull/953))
- Fetch checkpoint blobs from `checkpoint_remote` instead of `origin` ([#976](https://github.com/entireio/cli/pull/976))
- Checkpoints v2: dual-write and preserve task metadata; skip empty sessions to prevent phantom checkpoint paths ([#962](https://github.com/entireio/cli/pull/962), [#958](https://github.com/entireio/cli/pull/958))
- Hanging summary TTY in local test runs ([#968](https://github.com/entireio/cli/pull/968))
- Nightly release workflow now fails loudly instead of silently skipping when the tag already exists ([#966](https://github.com/entireio/cli/pull/966))
- Build fix: qualify `isTerminalWriter` in `activity_cmd.go` ([#1013](https://github.com/entireio/cli/pull/1013))

### Housekeeping

- Single `mise run check` command runs fmt, lint, and full test suite needed for PRs to be green ([#949](https://github.com/entireio/cli/pull/949))
- Require `mise run lint` before pushing any remote code update ([#1003](https://github.com/entireio/cli/pull/1003))
- Refactored git commands and increased test coverage ([#995](https://github.com/entireio/cli/pull/995))
- Prefer `testutil.InitRepo` in trivial git test setup ([#979](https://github.com/entireio/cli/pull/979))
- Stabilized TTY-dependent local CI tests, OpenCode E2E, and Factory AI Droid pre/post-tool-call E2E tests ([#969](https://github.com/entireio/cli/pull/969), [#967](https://github.com/entireio/cli/pull/967), [#959](https://github.com/entireio/cli/pull/959), [#1000](https://github.com/entireio/cli/pull/1000), [#1025](https://github.com/entireio/cli/pull/1025))
- Removed nightly Windows E2E schedule ([#925](https://github.com/entireio/cli/pull/925))
- Added `entire sessions` command reference to docs ([#1010](https://github.com/entireio/cli/pull/1010))
- Updated Code of Conduct community platform from Slack to Discord ([#810](https://github.com/entireio/cli/pull/810))
- Dependency bumps: `go-git/v6` 6.0.0-alpha.1 → 6.0.0-alpha.2, `posthog-go` 1.11.2 → 1.12.1, `goreleaser-action` 7.0.0 → 7.1.0, `actions/create-github-app-token` 3.0.0 → 3.1.1 ([#977](https://github.com/entireio/cli/pull/977), [#951](https://github.com/entireio/cli/pull/951), [#992](https://github.com/entireio/cli/pull/992), [#991](https://github.com/entireio/cli/pull/991), [#943](https://github.com/entireio/cli/pull/943))

### Thanks

Thanks to @areporeporepo for updating the Code of Conduct community link!

## [0.5.5] - 2026-04-13

### Added

- Checkpoints v2 (work in progress): `--force` flag for `entire migrate-v2` to rerun migrations that previously completed, and `checkpoint_transcript_start` support for compact `transcript.jsonl` files ([#885](https://github.com/entireio/cli/pull/885), [#877](https://github.com/entireio/cli/pull/877))

### Changed

- Hide `entire search` command from the menu while it stabilizes ([#928](https://github.com/entireio/cli/pull/928))
- Condensation logic refactored with type-enforced redaction boundaries for safer session data handling ([#922](https://github.com/entireio/cli/pull/922))

### Fixed

- Fetch checkpoint refs by URL to avoid polluting `origin` git config ([#934](https://github.com/entireio/cli/pull/934))
- Support Claude JSON array responses in `explain` summary generation ([#921](https://github.com/entireio/cli/pull/921))
- GoReleaser using the wrong tag during concurrent releases ([#918](https://github.com/entireio/cli/pull/918))

### Housekeeping

- Stabilize flaky Cursor and OpenCode E2E behavior and transcript prep timing ([#923](https://github.com/entireio/cli/pull/923))
- More hermetic separation for Gemini auth config files in E2E tests ([#915](https://github.com/entireio/cli/pull/915))
- Bump `actions/upload-artifact` from 7.0.0 to 7.0.1 ([#920](https://github.com/entireio/cli/pull/920))

## [0.5.4] - 2026-04-10

### Added

- Checkpoints v2 (work in progress): v2-aware `explain` with compact transcript support, push logic for v2 refs, compact transcript format for Factory AI Droid, Codex, and Copilot CLI, and `entire migrate-v2` migration command ([#864](https://github.com/entireio/cli/pull/864), [#821](https://github.com/entireio/cli/pull/821), [#852](https://github.com/entireio/cli/pull/852), [#862](https://github.com/entireio/cli/pull/862), [#891](https://github.com/entireio/cli/pull/891))
- `entire search` command is now available, with improved TUI usability and managed search subagents ([#907](https://github.com/entireio/cli/pull/907), [#856](https://github.com/entireio/cli/pull/856), [#833](https://github.com/entireio/cli/pull/833))
- Stale session indicator in `entire status` output ([#853](https://github.com/entireio/cli/pull/853))
- `entire status` now shows active agents ([#847](https://github.com/entireio/cli/pull/847))
- `entire configure --remove-agent` to remove agent configurations ([#851](https://github.com/entireio/cli/pull/851))
- Codex support for `explain --generate` with summary timeout ([#875](https://github.com/entireio/cli/pull/875), [#876](https://github.com/entireio/cli/pull/876))
- Nightly releases via GoReleaser and Homebrew tap, with `install.sh` nightly support ([#825](https://github.com/entireio/cli/pull/825), [#911](https://github.com/entireio/cli/pull/911))
- Hook overwrite detection during running agent prompts ([#791](https://github.com/entireio/cli/pull/791))
- Binary file detection in PR diffs ([#897](https://github.com/entireio/cli/pull/897))

### Changed

- `entire clean` fully replaces deprecated `entire reset` ([#858](https://github.com/entireio/cli/pull/858))
- Checkpoint branch alignment with remote now uses rebase instead of force-push ([#863](https://github.com/entireio/cli/pull/863))

### Fixed

- Windows: reject absolute and malformed paths in git tree writes ([#902](https://github.com/entireio/cli/pull/902))
- `entire attach` using wrong path for Codex sessions ([#894](https://github.com/entireio/cli/pull/894))
- External agents detection during hook execution ([#893](https://github.com/entireio/cli/pull/893))
- Gitignore now respected for shadow branch tree writes ([#890](https://github.com/entireio/cli/pull/890))
- Model field always written to checkpoint metadata.json ([#882](https://github.com/entireio/cli/pull/882))
- Multi parallel sessions causing conflicts on the same shadow branch ([#879](https://github.com/entireio/cli/pull/879))
- Codex resume failing to restore session state ([#878](https://github.com/entireio/cli/pull/878))
- Checkpoint transcript start offset when agent continues writing logs after checkpoint ([#873](https://github.com/entireio/cli/pull/873))
- Attribution inflation from intermediate commits during squash workflows ([#870](https://github.com/entireio/cli/pull/870))
- Codex single-line start message rendering with extra spaces ([#857](https://github.com/entireio/cli/pull/857))
- Token count omitted from status when no token data exists ([#854](https://github.com/entireio/cli/pull/854))
- `entire clean --all` now cleans all sessions, not just orphaned ones ([#846](https://github.com/entireio/cli/pull/846))
- `entire status` blank line formatting ([#848](https://github.com/entireio/cli/pull/848))
- Skip transcript redaction when checkpoints v2 is disabled ([#896](https://github.com/entireio/cli/pull/896))
- Clarified external checkpoint discovery warning copy ([#889](https://github.com/entireio/cli/pull/889))

### Housekeeping

- E2E test improvements: OpenCode boot time, Cursor/Gemini harness fixes, debug tooling, attach test timeout ([#914](https://github.com/entireio/cli/pull/914), [#912](https://github.com/entireio/cli/pull/912), [#892](https://github.com/entireio/cli/pull/892), [#835](https://github.com/entireio/cli/pull/835))
- Speed up unit tests ([#901](https://github.com/entireio/cli/pull/901))
- Pinned all GitHub Actions to commit SHAs for supply chain security ([#872](https://github.com/entireio/cli/pull/872))
- Updated README to consolidate agent instructions ([#899](https://github.com/entireio/cli/pull/899))
- Added Codex mentions to documentation ([#816](https://github.com/entireio/cli/pull/816))
- Dependency bumps: Go 1.26.2 + ulikunitz/xz v0.5.15 (fixes 6 vulns), golang.org/x/sys, charmbracelet/bubbles, go-dependencies group ([#910](https://github.com/entireio/cli/pull/910), [#905](https://github.com/entireio/cli/pull/905), [#874](https://github.com/entireio/cli/pull/874), [#850](https://github.com/entireio/cli/pull/850))
- Copilot CLI E2E tests can now use GitHub Actions token for authentication ([#900](https://github.com/entireio/cli/pull/900))

## [0.5.3] - 2026-04-03

### Added

- `entire sessions` subcommands (`list`, `info`, `stop`) for managing active and ended sessions ([#822](https://github.com/entireio/cli/pull/822), [#739](https://github.com/entireio/cli/pull/739))
- `entire attach` command to manually link untracked sessions ([#688](https://github.com/entireio/cli/pull/688), [#743](https://github.com/entireio/cli/pull/743))
- Gemini CLI transcript support for session logs and condensation ([#819](https://github.com/entireio/cli/pull/819))
- Checkpoints v2 (work in progress): compact `transcript.jsonl` file and metadata on `/main` ref ([#828](https://github.com/entireio/cli/pull/828))
- `ENTIRE_CHECKPOINT_TOKEN` environment variable for authenticated checkpoint push/fetch ([#818](https://github.com/entireio/cli/pull/818), [#827](https://github.com/entireio/cli/pull/827))

### Changed

- Deprecated `entire reset` command in favor of `entire clean` ([#720](https://github.com/entireio/cli/pull/720))

### Fixed

- Resume failing when checkpoints aren't fetched locally yet ([#796](https://github.com/entireio/cli/pull/796))
- OpenCode transcript export resilient to stdout truncation ([#832](https://github.com/entireio/cli/pull/832))
- Fail-closed content detection in `prepare-commit-msg` to prevent dangling checkpoint trailers from stale sessions ([#826](https://github.com/entireio/cli/pull/826))

### Housekeeping

- Scoop installation instructions for Windows ([#808](https://github.com/entireio/cli/pull/808))
- Eliminated real-time waits causing test suite hangs ([#823](https://github.com/entireio/cli/pull/823))
- Sped up slow unit tests in strategy and external packages ([#830](https://github.com/entireio/cli/pull/830))
- Dependency bumps: go-git/go-git v6 alpha.1, jdx/mise-action 4 ([#831](https://github.com/entireio/cli/pull/831), [#809](https://github.com/entireio/cli/pull/809))

## [0.5.2] - 2026-03-30

### Added

- Codex CLI agent integration with lifecycle hooks, e2e runner, transcript parsing, and token tracking. note: subagent tracking is not yet supported due to missing `pre-task`/`post-task` hooks in codex ([#772](https://github.com/entireio/cli/pull/772), [#794](https://github.com/entireio/cli/pull/794))
- Windows support: cross-platform path handling, CRLF-safe git parsing, detached process spawning, and `WINDOWS.md` guide ([#766](https://github.com/entireio/cli/pull/766))
- Checkpoints v2 (work in progress): dual-write behind `checkpoints_v2` feature flag with `/main` and `/full/current` ref layout, generation rotation to bound transcript growth, and unified `transcript.jsonl` condensation for Claude Code and OpenCode ([#742](https://github.com/entireio/cli/pull/742), [#759](https://github.com/entireio/cli/pull/759), [#781](https://github.com/entireio/cli/pull/781), [#788](https://github.com/entireio/cli/pull/788))
- `entire configure --checkpoint-remote` for setting the checkpoint remote interactively ([#798](https://github.com/entireio/cli/pull/798))
- `entire logout` command to remove stored credentials ([#740](https://github.com/entireio/cli/pull/740))
- E2E triage CI workflow with Slack integration for automated failure analysis ([#741](https://github.com/entireio/cli/pull/741))
- Diagnostic logging for checkpoint linking failures and session content filtering ([#785](https://github.com/entireio/cli/pull/785))

### Changed

- Redirect questions and support links from GitHub Discussions to Discord ([#761](https://github.com/entireio/cli/pull/761))

### Fixed

- Cursor mid-turn condensation and Gemini interactive prompt hang ([#780](https://github.com/entireio/cli/pull/780))
- Copilot CLI E2E fixes: Edit mode handling, subagent reliability, slash command dismissal ([#782](https://github.com/entireio/cli/pull/782), [#797](https://github.com/entireio/cli/pull/797))
- Attribution handling for long sessions ([#792](https://github.com/entireio/cli/pull/792))
- Cross-platform `files_touched` path normalization with `filepath.ToSlash` ([#803](https://github.com/entireio/cli/pull/803))
- OpenCode system-reminder messages appearing in transcript parser ([#671](https://github.com/entireio/cli/pull/671))
- External agent plugin discovery during git hook execution, ensuring token usage data in metadata ([#716](https://github.com/entireio/cli/pull/716))
- Local-dev hooks path resolution for non-Claude agents ([#745](https://github.com/entireio/cli/pull/745))
- Gemini subagent commits missing `Entire-Checkpoint` trailer in `prepare-commit-msg` ([#780](https://github.com/entireio/cli/pull/780))
- E2E timing flakiness with hardened assertions and carry-forward checkpoint condensation ([#787](https://github.com/entireio/cli/pull/787))

### Housekeeping

- Windows-compatible external agent name derivation and binary discovery ([#729](https://github.com/entireio/cli/pull/729))
- Linux PATH instruction for `go install` in README ([#764](https://github.com/entireio/cli/pull/764))
- Bumped go-git to fix `index decoder: invalid checksum` on some repos using the `TREE` extension ([#801](https://github.com/entireio/cli/pull/801))
- Dependency bumps: posthog-go 1.11.2, go-keyring 0.2.8, slackapi/slack-github-action 3.0.1 ([#786](https://github.com/entireio/cli/pull/786), [#755](https://github.com/entireio/cli/pull/755), [#695](https://github.com/entireio/cli/pull/695))

### Thanks

Thanks to @keyu98 for Windows-compatible agent name derivation and fixing external agent plugin discovery in git hooks! Thanks to @sheikhlimon for the Linux install docs, @erezrokah for the CLAUDE.md fix, and @mvanhorn for fixing OpenCode transcript parsing!

## [0.5.1] - 2026-03-19

### Added

- Sparse metadata fetch with on-demand blob resolution for reduced memory and network cost ([#680](https://github.com/entireio/cli/pull/680), [#721](https://github.com/entireio/cli/pull/721))
- `entire trace` command for diagnosing slow performance hooks and lifecycle events ([#652](https://github.com/entireio/cli/pull/652))
- Opt-in PII redaction with typed tokens ([#397](https://github.com/entireio/cli/pull/397))
- Auto-discover external agents during `entire enable`, `entire rewind`, and `entire resume` ([#678](https://github.com/entireio/cli/pull/678))
- Preview support for dedicated remote repository for checkpoint data, onboarded the CLI repository ([#677](https://github.com/entireio/cli/pull/677), [#732](https://github.com/entireio/cli/pull/732))
- E2E tests for external agents with roger-roger canary ([#700](https://github.com/entireio/cli/pull/700), [#702](https://github.com/entireio/cli/pull/702))
- hk hook manager detection ([#657](https://github.com/entireio/cli/pull/657))

### Changed

- Bumped go-git with improved large packfile memory efficiency ([#731](https://github.com/entireio/cli/pull/731))
- Use transcript size instead of line count for new content detection ([#726](https://github.com/entireio/cli/pull/726))
- Improved traversal resistance with `os.OpenRoot` ([#704](https://github.com/entireio/cli/pull/704))
- Upgraded to Go 1.26.1 and golangci-lint 2.11.3 ([#699](https://github.com/entireio/cli/pull/699))
- CLI command output consistency improvements ([#709](https://github.com/entireio/cli/pull/709))

### Fixed

- Gemini CLI 0.33+ hook validation by stripping non-array values from hooks config ([#714](https://github.com/entireio/cli/pull/714))
- Copilot checkpoint token scoping, session token backfill, and modelMetrics struct ([#717](https://github.com/entireio/cli/pull/717))
- Cursor 2026.03.11 transitioning from flat to nested path during a session ([#707](https://github.com/entireio/cli/pull/707))
- Rewind file path resolution when running from a subdirectory ([#663](https://github.com/entireio/cli/pull/663))
- `GetWorktreeID` handling `.bare/worktrees/` layout in bare repos ([#669](https://github.com/entireio/cli/pull/669))
- OpenCode over-redaction in session transcripts ([#703](https://github.com/entireio/cli/pull/703))
- Factory AI Droid prompt fallback to script parsing when hooks don't provide it ([#705](https://github.com/entireio/cli/pull/705))
- Resume fetching metadata branch on fresh clones where `entire/checkpoints/v1` doesn't exist locally ([#680](https://github.com/entireio/cli/pull/680))
- Remote branch detection for v6 metadata merging ([#662](https://github.com/entireio/cli/pull/662))
- Mise install detection for update command ([#659](https://github.com/entireio/cli/pull/659))
- Cursor-cli E2E flakiness with isolated config dir ([#654](https://github.com/entireio/cli/pull/654))

### Housekeeping

- Factory AI Droid added to all documentation ([#655](https://github.com/entireio/cli/pull/655))
- Copilot CLI added to all documentation ([#653](https://github.com/entireio/cli/pull/653))
- Updated Discord release message to include installation link ([#646](https://github.com/entireio/cli/pull/646))
- Dependency bumps: actions/create-github-app-token 3.0.0, jdx/mise-action 4, gitleaks 8.30.1 ([#706](https://github.com/entireio/cli/pull/706), [#694](https://github.com/entireio/cli/pull/694), [#689](https://github.com/entireio/cli/pull/689))
- Added tests for git remote related flows ([#696](https://github.com/entireio/cli/pull/696))
- "Why Entire" section in README ([#331](https://github.com/entireio/cli/pull/331))

### Thanks

Thanks to @mvanhorn for multiple contributions including hk hook manager detection, bare repo worktree ID fix, rewind subdirectory path fix, and mise install detection!

## [0.5.0] - 2026-03-06

### Added

- External agent plugin system with lazy discovery, timeout protection, feature-flag gating, and stdin/stdout caps ([docs](https://docs.entire.io/cli/external-agents), [#604](https://github.com/entireio/cli/pull/604))
- Vogon deterministic fake agent for cost-free E2E canary testing ([#619](https://github.com/entireio/cli/pull/619))
- `entire resume` now supports squash-merged commits by parsing checkpoint IDs from the metadata branch ([#534](https://github.com/entireio/cli/pull/534), [#602](https://github.com/entireio/cli/pull/602), [#593](https://github.com/entireio/cli/pull/593))
- `entire rewind` now supports squash-merged commits ([#612](https://github.com/entireio/cli/pull/612))
- Model name tracking and display in session info for Claude Code, Gemini CLI, Cursor, and Droid ([#595](https://github.com/entireio/cli/pull/595), [#581](https://github.com/entireio/cli/pull/581))
- Performance measurement (`perf` package) with span-based instrumentation across all lifecycle hooks ([#614](https://github.com/entireio/cli/pull/614))
- Cursor session metrics: duration, turns, model, and attribution captured via hooks ([#613](https://github.com/entireio/cli/pull/613))
- Commit hook perf benchmark with control baseline and scaling analysis ([#549](https://github.com/entireio/cli/pull/549))
- Discord notifications for new releases ([#624](https://github.com/entireio/cli/pull/624))
- Changelog-based release notes with CI enforcement ([#635](https://github.com/entireio/cli/pull/635))

### Changed

- Replaced O(N) go-git tree walks with `git diff-tree` in post-commit hook for faster commits ([#594](https://github.com/entireio/cli/pull/594))
- Removed `context.md` and scoped `prompt.txt` to checkpoint-only prompts; prompt source of truth is now shadow branch/filesystem, never transcript ([#572](https://github.com/entireio/cli/pull/572))
- Consolidated transcript file extraction behind `resolveFilesTouched` and `hasNewTranscriptWork` ([#597](https://github.com/entireio/cli/pull/597))
- Reconcile disconnected local/remote metadata branches automatically at read/write time and during `entire enable` ([#533](https://github.com/entireio/cli/pull/533))

### Fixed

- `entire explain` showing "(no prompt)" for multi-session checkpoints ([#633](https://github.com/entireio/cli/pull/633))
- Two-turn bug where second turn committed different files than first turn, causing carry-forward failure ([#578](https://github.com/entireio/cli/pull/578))
- Phantom file carry-forward causing lingering shadow branches ([#537](https://github.com/entireio/cli/pull/537))
- Spurious task checkpoints for agents without `SubagentStart` hook ([#577](https://github.com/entireio/cli/pull/577))
- OpenCode session end detection via `server.instance.disposed` ([#584](https://github.com/entireio/cli/pull/584))
- OpenCode turn-end hook chain for reliable checkpoints ([#541](https://github.com/entireio/cli/pull/541))
- Cursor `modified_files` forwarding from subagent-stop and transcript position tracking ([#598](https://github.com/entireio/cli/pull/598))
- Session state with nil `LastInteractionTime` causing immortal sessions ([#617](https://github.com/entireio/cli/pull/617))
- Dispatch test leaking session state into real repo ([#625](https://github.com/entireio/cli/pull/625))
- Error propagation in push, doctor, and post-commit paths ([#533](https://github.com/entireio/cli/pull/533))

### Housekeeping

- Droid E2E tests stabilized for CI ([#607](https://github.com/entireio/cli/pull/607))
- E2E tests show rerun command on failure ([#621](https://github.com/entireio/cli/pull/621))
- Added "Git in Tests" section to CLAUDE.md ([#625](https://github.com/entireio/cli/pull/625))
- Flaky external agent test fix with `ETXTBSY` retry ([#638](https://github.com/entireio/cli/pull/638))
- E2E workflow dynamically builds agent matrix for single-agent dispatch ([#609](https://github.com/entireio/cli/pull/609), [#616](https://github.com/entireio/cli/pull/616))
- E2E test failure alerting on main branch ([#603](https://github.com/entireio/cli/pull/603))
- tmux PATH propagation in E2E interactive tests ([#629](https://github.com/entireio/cli/pull/629))

### Thanks

Thanks to @erezrokah for contributing to this release!

## [0.4.9] - 2026-03-02

### Added

- Factory AI Droid agent integration with full checkpoint, resume, rewind, and session transcript support ([#435](https://github.com/entireio/cli/pull/435), [#552](https://github.com/entireio/cli/pull/552))
- `--absolute-git-hook-path` flag for `entire enable` to set up git hooks with absolute paths to the entire binary ([#495](https://github.com/entireio/cli/pull/495))
- Architecture tests enforcing agent package boundaries ([#569](https://github.com/entireio/cli/pull/569))

### Changed

- Improved TTY handling consolidated into a single location ([#543](https://github.com/entireio/cli/pull/543))
- Simplified PATH setup message in install script ([#566](https://github.com/entireio/cli/pull/566))
- Skip version check for dev builds instead of all prereleases ([#401](https://github.com/entireio/cli/pull/401))
- Skip fully-condensed ENDED sessions in PostCommit to avoid redundant work ([#556](https://github.com/entireio/cli/pull/556), [#568](https://github.com/entireio/cli/pull/568))
- Don't update LastInteraction when only git hooks were triggered ([#550](https://github.com/entireio/cli/pull/550))

### Fixed

- `entire explain` hanging on repos with many checkpoints ([#551](https://github.com/entireio/cli/pull/551))
- `prepare-commit-msg` hook performance for large repos ([#553](https://github.com/entireio/cli/pull/553))
- Don't wait for sessions older than 120s during transcript flush ([#545](https://github.com/entireio/cli/pull/545))

### Housekeeping

- Updated agent-integration skill docs ([#555](https://github.com/entireio/cli/pull/555))

## [0.4.8] - 2026-02-27

### Added

- Full checkpoint support for Cursor agent in IDE and CLI. Note: resume and rewind are missing for now ([#392](https://github.com/entireio/cli/pull/392), [#493](https://github.com/entireio/cli/pull/493), [#525](https://github.com/entireio/cli/pull/525), [#527](https://github.com/entireio/cli/pull/527))
- Consolidated E2E test suite moved into `e2e/` with per-agent filtering, transient error retry, preflight checks, and test report generation ([#474](https://github.com/entireio/cli/pull/474), [#508](https://github.com/entireio/cli/pull/508), [#539](https://github.com/entireio/cli/pull/539))
- Agent integration Claude skill for multi-phase agent onboarding ([#498](https://github.com/entireio/cli/pull/498))
- Post-commit cache to avoid redundant work on consecutive commits ([#500](https://github.com/entireio/cli/pull/500))
- `entire enable` now creates local metadata branch from remote when available, preserving checkpoints on fresh clones ([#511](https://github.com/entireio/cli/pull/511))
- `entire --version` now works as an alias for `entire version` ([#526](https://github.com/entireio/cli/pull/526))
- Mise linting to keep `mise.toml` clean; scripts moved into task files ([#530](https://github.com/entireio/cli/pull/530))
- `commit_linking` setting replaces the Strategy interface abstraction, with `[Y/n/a]` prompt on commit ([#531](https://github.com/entireio/cli/pull/531))

### Changed

- Extracted magic numbers to named constants ([#276](https://github.com/entireio/cli/pull/276))
- Removed auto-commit strategy entirely, making manual-commit the only strategy ([#405](https://github.com/entireio/cli/pull/405))
- Upgraded to Go 1.26 and golangci-lint 2.10.1 ([#458](https://github.com/entireio/cli/pull/458))
- O(depth) tree surgery replaces O(N) flatten-and-rebuild for both metadata branch and shadow branch writes ([#473](https://github.com/entireio/cli/pull/473), [#503](https://github.com/entireio/cli/pull/503))
- Renamed `paths.RepoRoot()` to `paths.WorktreeRoot()` for clarity ([#486](https://github.com/entireio/cli/pull/486))
- Local and CI linting now use the same configuration ([#504](https://github.com/entireio/cli/pull/504))
- Consistent context.Context threading through all function call chains (~25 `context.Background()`/`context.TODO()` replaced) ([#507](https://github.com/entireio/cli/pull/507), [#512](https://github.com/entireio/cli/pull/512))
- Unified `CalculateTokenUsage` into a single `agent.CalculateTokenUsage()` function ([#509](https://github.com/entireio/cli/pull/509))
- Removed backward-compatibility fallbacks for unknown agent types ([#515](https://github.com/entireio/cli/pull/515))
- Removed Strategy interface abstraction — `ManualCommitStrategy` is now used directly everywhere ([#531](https://github.com/entireio/cli/pull/531))
- Replaced `fmt.Fprintf(os.Stderr)` with structured logging in agent hook paths ([#538](https://github.com/entireio/cli/pull/538))
- Moved `AgentName` and `AgentType` to `agent/types` package to break import cycle ([#542](https://github.com/entireio/cli/pull/542))

### Fixed

- Carry-forward false positive when user replaces agent content before committing ([#502](https://github.com/entireio/cli/pull/502))
- Isolate integration tests from global git config ([#513](https://github.com/entireio/cli/pull/513))
- Using OpenCode with Codex models now correctly handle `apply_patch` events ([#521](https://github.com/entireio/cli/pull/521))
- Compaction resetting transcript offset, causing Gemini carry-forward to re-send already-condensed content ([#535](https://github.com/entireio/cli/pull/535))
- Handle OpenCode `database is locked` errors during parallel E2E tests ([#540](https://github.com/entireio/cli/pull/540))

### Docs

- Agent integration guide and checklist updated for Cursor and OpenCode ([#410](https://github.com/entireio/cli/pull/410), [#510](https://github.com/entireio/cli/pull/510))
- E2E test README and debug skill ([#474](https://github.com/entireio/cli/pull/474))
- Cursor agent documentation ([#493](https://github.com/entireio/cli/pull/493), [#525](https://github.com/entireio/cli/pull/525))

### Thanks

Thanks to @ishaan812 for contributing to this release!

Thanks to @9bany ([#260](https://github.com/entireio/cli/pull/260)) for their Cursor PR! We've now merged our Cursor integration. While we went with our own implementation, your PR were valuable in helping us validate our design choices and ensure we covered the right scenarios. We appreciate the effort you put into this!

## [0.4.7] - 2026-02-24

### Fixed

- Commits hanging for up to 3s per session while waiting for transcript updates that were already flushed ([#482](https://github.com/entireio/cli/pull/482))

### Housekeeping

- Updated README to include OpenCode in the supported agent list ([#476](https://github.com/entireio/cli/pull/476))

## [0.4.6] - 2026-02-24

### Added

- OpenCode agent support with resume, rewind, and session transcripts ([#415](https://github.com/entireio/cli/pull/415), [#428](https://github.com/entireio/cli/pull/428), [#439](https://github.com/entireio/cli/pull/439), [#445](https://github.com/entireio/cli/pull/445), [#461](https://github.com/entireio/cli/pull/461), [#465](https://github.com/entireio/cli/pull/465))
- `IsPreview()` on Agent interface to replace hardcoded name checks ([#412](https://github.com/entireio/cli/pull/412))
- Stale session file cleanup ([#438](https://github.com/entireio/cli/pull/438))
- Redesigned `entire status` with styled output and session cards ([#448](https://github.com/entireio/cli/pull/448))
- Benchmark utilities for performance testing ([#449](https://github.com/entireio/cli/pull/449))

### Changed

- Refactored Agent interface: moved hook methods to `HookSupport`, removed unused methods ([#360](https://github.com/entireio/cli/pull/360), [#425](https://github.com/entireio/cli/pull/425), [#427](https://github.com/entireio/cli/pull/427), [#429](https://github.com/entireio/cli/pull/429))
- `entire enable` now uses multi-select for agent selection with re-run awareness ([#362](https://github.com/entireio/cli/pull/362), [#443](https://github.com/entireio/cli/pull/443))
- Use Anthropic API key for Claude Code agent detection ([#396](https://github.com/entireio/cli/pull/396))
- Don't track gitignored files in session metadata ([#426](https://github.com/entireio/cli/pull/426))
- Performance optimizations for `entire status` and `entire enable`: cached git paths, pure Go git operations, reftable support ([#436](https://github.com/entireio/cli/pull/436), [#454](https://github.com/entireio/cli/pull/454))
- Streamlined `entire enable` setup flow with display names and iterative agent handling ([#440](https://github.com/entireio/cli/pull/440))
- Git hooks are now a no-op if Entire is not enabled in the repo ([#445](https://github.com/entireio/cli/pull/445))
- Resume sessions now sorted by creation time ascending ([#447](https://github.com/entireio/cli/pull/447))

### Fixed

- Secret redaction hardened across all checkpoint persistence paths ([#395](https://github.com/entireio/cli/pull/395))
- Gemini session restore following latest Gemini pattern ([#403](https://github.com/entireio/cli/pull/403))
- Transcript path stored in checkpoint metadata breaking location independence ([#403](https://github.com/entireio/cli/pull/403))
- Integration tests hanging on machines with a TTY ([#414](https://github.com/entireio/cli/pull/414))
- Stale ACTIVE/IDLE/ENDED sessions incorrectly condensed into every commit ([#418](https://github.com/entireio/cli/pull/418))
- Gemini TTY handling when called as a hook ([#430](https://github.com/entireio/cli/pull/430))
- Deselected agents reappearing as pre-selected on re-enable ([#443](https://github.com/entireio/cli/pull/443))
- UTF-8 truncation producing garbled text for CJK/emoji characters ([#444](https://github.com/entireio/cli/pull/444))
- Git refs resembling CLI flags causing errors ([#446](https://github.com/entireio/cli/pull/446))
- Over-aggressive secret redaction in session transcripts ([#471](https://github.com/entireio/cli/pull/471))

### Docs

- Security and privacy documentation ([#398](https://github.com/entireio/cli/pull/398))
- Agent integration checklist for validating new agent integrations ([#442](https://github.com/entireio/cli/pull/442))
- Clarified README wording and agent-agnostic troubleshooting ([#453](https://github.com/entireio/cli/pull/453))

### Thanks

Thanks to @AlienKevin for contributing to this release!

Thanks to @ammarateya ([#220](https://github.com/entireio/cli/pull/220)), @Avyukth ([#257](https://github.com/entireio/cli/pull/257)), and @MementoMori123 ([#315](https://github.com/entireio/cli/pull/315)) for their OpenCode PRs! We've now merged our OpenCode integration. While we went with our own implementation, your PRs were valuable in helping us validate our design choices and ensure we covered the right scenarios. We appreciate the effort you put into this!

## [0.4.5] - 2026-02-17

### Added

- Detect external hook managers (Husky, Lefthook, Overcommit) and warn during `entire enable` ([#373](https://github.com/entireio/cli/pull/373))
- New E2E test workflow running on merge to main ([#350](https://github.com/entireio/cli/pull/350), [#351](https://github.com/entireio/cli/pull/351))
- Subagent file modifications are now properly detected ([#323](https://github.com/entireio/cli/pull/323))
- Content-aware carry-forward for 1:1 checkpoint-to-commit mapping ([#325](https://github.com/entireio/cli/pull/325))

### Changed

- Consolidated duplicate JSONL transcript parsers into a shared `transcript` package ([#346](https://github.com/entireio/cli/pull/346))
- Replaced `ApplyCommonActions` with `ActionHandler` interface for cleaner hook dispatch ([#332](https://github.com/entireio/cli/pull/332))

### Fixed

- Extra shadow branches accumulating when agent commits some files and user commits the rest ([#367](https://github.com/entireio/cli/pull/367))
- Attribution calculation for worktree inflation and mid-turn agent commits ([#366](https://github.com/entireio/cli/pull/366))
- All IDLE sessions being incorrectly added to a checkpoint ([#359](https://github.com/entireio/cli/pull/359))
- Hook directory resolution now uses `git --git-path hooks` for correctness ([#355](https://github.com/entireio/cli/pull/355))
- Gemini transcript parsing: array content format and trailer blank line separation for single-line commits ([#342](https://github.com/entireio/cli/pull/342))

### Docs

- Added concurrent ACTIVE sessions limitation to contributing guide ([#326](https://github.com/entireio/cli/pull/326))

### Thanks

Thanks to @AlienKevin for contributing to this release!

## [0.4.4] - 2026-02-13

### Added

- `entire explain` now fully supports Gemini transcripts ([#236](https://github.com/entireio/cli/pull/236))

### Changed

- Improved git hook auto healing, also working for the auto-commit strategy now ([#298](https://github.com/entireio/cli/pull/298))
- First commit in the `entire/checkpoints/v1` branch is now trying to lookup author info from local and global git config ([#262](https://github.com/entireio/cli/pull/262))

### Fixed

- Agent settings.json parsing is now safer and preserves unknown hook types ([#314](https://github.com/entireio/cli/pull/314))
- Clarified `--local`/`--project` flags help text to indicate they reference `.entire/` settings, not agent settings ([#306](https://github.com/entireio/cli/pull/306))
- Removed deprecated `entireID` references ([#285](https://github.com/entireio/cli/pull/285))

### Docs

- Added requirements section to contributing guide ([#231](https://github.com/entireio/cli/pull/231))

## [0.4.3] - 2026-02-12

### Added

- Layered secret detection using gitleaks patterns alongside entropy-based scanning ([#280](https://github.com/entireio/cli/pull/280))
- Multi-agent rewind and resume support for Gemini CLI sessions ([#214](https://github.com/entireio/cli/pull/214))

### Changed

- Git hook installation now uses hook chaining instead of overwriting existing hooks ([#272](https://github.com/entireio/cli/pull/272))
- Hidden commands are excluded from the full command chain in help output ([#238](https://github.com/entireio/cli/pull/238))

### Fixed

- "Reference not found" error when enabling Entire in an empty repository ([#255](https://github.com/entireio/cli/pull/255))
- Deleted files in task checkpoints are now correctly computed ([#218](https://github.com/entireio/cli/pull/218))

### Docs

- Updated sessions-and-checkpoints architecture doc to match codebase ([#217](https://github.com/entireio/cli/pull/217))
- Fixed incorrect resume documentation ([#224](https://github.com/entireio/cli/pull/224))
- Added `mise trust` to first-time setup instructions ([#223](https://github.com/entireio/cli/pull/223))

### Thanks

Thanks to @fakepixels, @jaydenfyi, and @kserra1 for contributing to this release!

## [0.4.2] - 2026-02-10

<!-- Previous release -->
