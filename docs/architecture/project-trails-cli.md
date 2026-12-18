# Project trails CLI

Project trails are the only trail model the CLI offers; `ENTIRE_PROJECT_TRAILS`
is no longer read. The legacy repository-scoped tree is still in the code,
reachable only through `newTrailCmdForMode(false)` in tests, until it is
deleted.

**Selector migration.** A bare number is now a project trail number. Under the
old default, `entire trail merge 7` (or `approve 7`, `finding list 7`) meant
repository trail #7; it now means project trail #7, which a command resolves to
that trail's sole open change, in whichever repository it is. To name one
repository's work, pass `<repo>/<number>` (`cli/7`) with `--project` when the
project is not origin's owner, or `--branch`.

Assignment and editable intent belong to the parent Trail. The legacy Change
create/update commands and description PUT client are removed. Change response/output
contracts omit assignees and aggregate comment/unresolved counts. Legacy
descriptions, checkpoints, reviewers, approvals, and finding-dashboard counts
remain readable.

## Code layout

The model is chosen in one place, `newTrailCmdForMode` (`trail_cmd.go`), and
by the first-turn injection, both through `projectTrailsEnabled`.

- Commands whose meaning differs are separate trees: legacy `show`, `list`,
  `delete`, `comment` in `trail_*.go`; project `show`,
  `list`, `create`, `update`, `link`, `unlink`, `comment` in
  `project_trail_*.go`, and `description` in `trail_description_cmd.go`.
- Commands that act on one repository branch in both models (`checkout`,
  `resume`, `finding`, `watch`, `approve`, `approvals`, `merge`, `ready`,
  `retarget`, `update-branch`, `ci-pr`, `rerun-review`) are shared. Each receives a `trailMode` (`trail_mode.go`) that resolves the
  selector to that branch and supplies the model's help text.

Shared command bodies do not check the mode. Retiring legacy means deleting
`legacyTrailMode`, the legacy tree, and the legacy argument of each
`trailMode.help` call, then renaming `project_trail_*.go` to `trail_*.go`.

## Usage

```sh
entire trail list --project gh/entireio --json
entire trail list --project gh/entireio --limit 50 --page-token '<nextPageToken>'
entire trail list --mine --phase building   # yours, across every project and region
entire trail show 42 --project gh/entireio
entire trail create --title 'Cross-repository work' --intent 'What we want to accomplish'
entire trail create --title 'Repository-scoped plan' --no-branch
entire trail create --repo gh/entireio/cli --title 'Repository-scoped plan' --no-branch
entire trail create --project gh/entireio --title 'Unscoped plan' --no-branch
entire trail update 42 --intent 'Updated intent'
entire trail link 42 --repo gh/entireio/api --branch feature/api
entire trail unlink 42 --repo gh/entireio/api --branch feature/api
entire trail finding list 42 --repo gh/entireio/cli --branch feature/work
entire trail finding list cli/1503 --project gh/entireio
entire trail comment add --trail 42 --body 'Cross-repository plan'
```

Use `--phase` to filter by lifecycle before pagination. The legacy `--status`
filter still matches stored status, not activity: a trail with changes can have
status `open` even when its phase is `complete` or `closed`.

Use `--intent` (or its hidden alias `--body`, not both). On update, omit the
flag to keep the current intent or pass `--intent=` to clear it.

## Change descriptions

A change's description is the Markdown on one repository branch's page in a
trail. It is the Change's own editor document, separate from the parent
trail's intent, which `trail update --intent` edits for every repository.

```sh
entire trail description show cli/1503 --project gh/entireio --json
entire trail description set cli/1503 --project gh/entireio --body-file notes.md --if-match 'W/"…"'
entire trail description set --branch feature/work -m '## Summary' --overwrite
entire trail description set 42 --repo gh/entireio/cli --body= --overwrite   # clear it
```

Both select a change like the other branch-level commands (`<repo>/<number>`,
a project trail number with `--repo`/`--branch`, or the current branch's
change); `set` is in `trailChangeWriteCommands`, so a trail with several
changes is never narrowed by the checked-out branch. Requests go to the
repository's processing primary cell through `newTrailAPIClient`, which also
returns the bare processing-placement ID. The two routes name the repository
differently:

- `show` reads `GET /api/v1/repos/{placement}/changes/{number}`, like every
  other Change read, and prints `body_document.text_snapshot`; `--json` adds
  `contentJson` (the editor document) and `etag`.
- `set` sends `PUT /api/v1/repos/repo_<group ULID>/changes/{number}/body`. The
  body route rejects a bare placement ID, and `repo_<placement ULID>` would
  name a different repository, so `set` first reads the placement from Core
  (`GET /api/v1/repos/{placement}`), requires the response to name that same
  placement and carry a ULID `repoGroupId`, and addresses the write as
  `repo_<repoGroupId>`. A failed or unverifiable lookup refuses the write;
  nothing falls back to the placement. `api.ChangeBodyPath` also refuses any
  ID that is not `repo_<ULID>` before sending. The request still goes to the
  placement's cell (a `wrong_cell` refusal says to retry against the
  processing primary). The body is
  `{"markdown": …}`, always present so `--body=` clears. A description that is
  empty is set directly. A non-empty one is replaced only with `--if-match
  <etag>` (sent as `If-Match`; 412 when it changed since) or `--overwrite`
  (`"overwrite": true`); without either the server answers 409 and the CLI
  names the `show --json` command to read the etag. The two flags are mutually
  exclusive. `--body-file -` reads stdin. Markdown over 100,000 bytes is
  refused before anything is sent. `--json` reports the saved `etag` from the
  response's `ETag` header.

The command is project-tree only, and the parent trail's intent is never
written. It is classified user-owned in agent-help (`show` read-only).

Selectors are project-local numbers or trail ULIDs, or `<repo>/<number>` for one repository's branch work, the form a change's web URL ends in (`…/trails/2074/changes/cli/1503` → `cli/1503`). The repository is looked up in `--project`, or origin's owner without it; the work's parent names the trail, so no collection lookup is needed, and merged work whose branch is gone still resolves. Branch-level commands act on that work; `show`, `update`, and `comment` act on its trail. A `<repo>/<number>` selector cannot be combined with `--branch`, and an explicit `--repo` must name the same repository. Legacy mode does not accept it: there a slash-containing selector is a branch name and a bare number is already repository-local work. Without a selector, commands follow the current branch's parent. `update` with a bare project trail number (no `--branch`) from a clone of a repository in that project sends the checked-out branch and the repository's id with `branch_check=required`. The trail's cell refuses atomically (409, nothing written) when that branch's work, live or merged, belongs to a different project trail, since a change or pull request number typed bare would otherwise replace another trail's fields, or when it cannot compare. Its message says what happened and names the branch's change as `<repo>/<n>` when its number matches; the CLI shows it sanitized, then its reruns (without the number for this branch's trail; the trail's ULID with `--project` to update it anyway). `--repo` naming the clone's own repository keeps the branch; naming another repository skips it, as does running outside such a clone or a repository not onboarded to Entire. A detached HEAD has no branch to send, so the CLI refuses, suggesting `--branch` or the ULID with `--project`; a repository that does not resolve fails the update. A server without the check ignores the parameters, so this ships only after every cell has it. The branch sent is the local branch name. `--branch` selects branch work. When `update` reaches the trail through a change (no selector, `--branch`, or a `<repo>/<number>` selector), it first prints on stderr which trail it is updating and that its fields apply to the whole trail. Given a project trail, a command acts on its only open change, in any repository; with several, it lists them as `<repo>/<number> - <title>` with each reviewer's latest decision (`approved by …`, `changes requested by …`, or `no reviews yet`) and names the command to re-run with one; for `approve` that is the first change nobody has approved. Review state is read only when listing, from each change's repository approvals route, at most 20 lookups within 3 seconds; a change whose lookup fails is listed without state. `--repo` narrows the candidates to that repository. Read commands first prefer the change on the checked-out branch; `approve`, `unlink`, `merge`, `ready`, `retarget`, `update-branch`, `ci-pr`, `rerun-review`, and `description set` never do, since they change the work they select or spend its agent budget. Checkout and resume consider only this clone's repository and list changes elsewhere as needing another clone. Findings, approvals, and watch apply to the selected branch; comments apply to the whole trail. Project mode has `link`/`unlink`, not `delete` or a `change` subgroup. `merge` merges one change through its repository's merge route; merging a project trail never merges its other changes. Messages name the change as `change <repo>/<number> of trail #N`, and every retry hint passes `<repo>/<number> --project <forge>/<project>`: a bare number there means a project trail, and a change selector without `--project` resolves in origin's owner, which a fork does not share. `--json` reports `change`, `project`, and `trail` alongside the change's repository-local `number`. In `show` and `update` `--json`, each `changes[]` entry gains its page as `url` (`<trail url>/changes/<repo>/<number>`) beside the trail's own `url`; when the trail was reached through a change, that entry has `current: true`. The text view, styled like the legacy `trail show` (yellow title and aligned labels, colored statuses, `Intent:` heading, `Priority: none` and empty assignees hidden), lists changes under `Changes:` in the metadata block as `<repo>/<number>` with branch, status, and URL, marking that one `(current)`.

## API and safety

The CLI reads and writes `body` on the API and keeps `body` in `--json`.
Updated cells return `body` and `intent` with the same value.

- List requires `--project` and reads `GET /api/v1/trails?projectId=<ID>` from
  Core's assigned project cell. `--repo` only filters within that project.
  Server pagination tokens pass through unchanged. A numeric selector is one
  `GET /{host}/{project}/trails/{number}` (the detail route accepts a
  project-local number); later requests use the returned ULID. JSON preserves counts, groups, jurisdiction, and capabilities.
- `--project` follows the project input contract in
  [CLI conventions](../development/cli-conventions.md).
- Explicit selectors normally resolve through Core `/project-resolver/{forge_prefix}/{project}`.
  Creation and `link` instead use the destination repository's placement and
  ownership, so repo-only writers need no project inspection. Branch discovery
  follows the backing row's parent. None falls back to legacy semantics or
  another cell on failure.
- Branch operations verify project membership before using repository-local
  IDs for subresource requests. Permission-filtered detail may be incomplete.
- Project commands retain the standard login and repository-onboarding hints.
  Branch reads refresh the local trails-enablement cache only when their
  repository is known to be this clone; foreign change selectors never do.
  `link` takes a project trail number or ULID, not `<repo>/<number>`.
- `create` first creates a Trail scoped to the current or explicit `--repo`
  repository (`repoIds` plus verified `project_id`, no initial Changes or
  idempotency header). It then creates/links a branch-backed Change using the
  parent's ETag and a Change idempotency key. Both steps support repo writers;
  creating a Change cannot extend scope without project management.
  `--no-branch` skips the Change. `--no-branch --project` without `--repo`
  instead creates unscoped intent, which requires project management.
- `attachment add|list|download|remove` work on trail attachments through
  `/{host}/{project}/trails/{trail}/attachments`. `add` reads the type from the
  file's bytes and accepts only PNG, JPEG, GIF, and WebP up to 10 MiB, since
  the cell trusts the declared type and only those render inline. It
  registers the upload, PUTs the bytes to the presigned URL without the
  caller's token (HTTPS only, except loopback), and completes it, then
  prints `![image](attachment:<id>)`: the line that displays the image in
  the intent. Keep these lines when editing intent read from `show --json`. `remove` requires `--force`.
  `download` saves all ready attachments or just the one selected by `--id`.
  It uses the same trail selector as `list`, requests a fresh authorized redirect
  per file and fetches storage bytes without the API bearer. Files in the current
  directory use `<attachment-id>-<filename>` and existing files are never replaced.
- Project intent has only `open` and `closed` lifecycle states. `draft` is
  rejected locally by project create/update/link/list; legacy branch-work
  lifecycle values are unchanged.
- Assignee add/remove flags compare canonical account identities, not a login
  against the `ulid:<account id>` references returned by project reads. GitHub
  logins resolve through the active control plane before the conditional PATCH;
  known account IDs need no lookup. A failed lookup aborts the entire write.
  `--assignee=` still clears the list without resolving identities.
- Project discussion write JSON includes only resources the server returned:
  reply/edit can contain a message without a discussion. ETags remain internal.
- Comment writes in both trail models refuse a self-identified agent session
  (`review.DetectAgentSession`; `GIT_TERMINAL_PROMPT=0` alone does not count)
  before resolving the trail, pointing at `entire trail finding`; discussions
  are for people. `list` and `show` stay open to agents.
- Finding creation derives a bounded, deterministic review-start
  `Idempotency-Key` from the finding client IDs. The server replays that review
  for 24 hours; its review-local `client_id` checks then deduplicate the findings.
  Retrying `finding add --client-id <key>` with the same fields reuses both
  resources, including after a batch failure. A changed payload with the same
  key conflicts; use a new key for new work. In-flight conflicts are returned
  to the caller, never retried without the key.
- Updates and linking require the resource's ETag; a 412 never triggers an
  unconditional retry. With a branch, `--idempotency-key` applies only to the
  Change, not to parent creation. If linking fails, the command reports the
  created Trail ID and a complete, shell-quoted `trail link` retry command,
  including the resolved repository (even when originally implicit), project,
  branch action, base, creation fields and retry key. Copy that command instead
  of rerunning `trail create`; it preserves the Change request hash. The hint
  names the target shell: POSIX on Unix, PowerShell on Windows.
  A successful link is followed by a fresh parent read for the final output.
  Neither stage retries automatically or deletes the parent/branch on failure.
  After an uncertain parent-create result, inspect Trails before creating again.
  For intent-only creation, an explicit key retains the manager-only idempotent
  request; the CLI never downgrades a denied request.
- Local create publishes the branch but never commits, force-pushes, or deletes
  it on failure. `--repo`, `--no-branch`, and `--branch-action create` skip local
  publication. Unlink preserves the branch and its work.
- Create leaves the checkout alone by default. When the linked branch is not
  the one checked out before publishing, it prints `Next: git switch <branch>`
  on stderr. `--checkout` instead switches to it after the
  trail is printed, including an existing branch named with `--branch` (the 0.9
  command switched only to a branch it had just created). Git carries
  uncommitted work over when it can; if Git refuses, the command fails, says
  the trail was created and not to rerun create, and names the `git switch`
  command. `--checkout` is rejected with `--no-branch`,
  `--repo` and `--branch-action create`. The hidden `--add-assignee` alias is
  merged with `--assignee` for legacy scripts.

Project-wide streaming and batch multi-repository creation are not supported.
