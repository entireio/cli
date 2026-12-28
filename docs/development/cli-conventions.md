# CLI development conventions

Command implementation details and CLI interaction patterns. For installed command usage, run `entire agent-help`; this reference is for changing the implementation.

Repository paths in code spans are relative to the repository root unless stated otherwise.

### Command Layout

The visible CLI is organized around a set of noun groups plus a small set of
top-level verbs. The groups are the canonical home for each verb. Newer
experimental command families are discoverable through `entire labs` and
their canonical paths are always runnable.

Experimental commands are gated by the build's version (the
`cmd/entire/cli/experimental` package): they are shown — grouped under an
"Experimental commands:" help section — in developer and nightly builds, and
hidden in stable release builds. `experimental.IsVisible()` derives this from
`versioninfo.Version` after `versioninfo.Load()`: a plain semver release
(`X.Y.Z`, no prerelease, no build metadata) hides them; `dev`, nightly
(`X.Y.Z-nightly.*`), and commit-stamped (`0.0.0+<commit>`) builds show them.
There is no separate ldflag, so any packager that stamps the version (GoReleaser,
nixpkgs, `go install @<tag>`) gets release behavior. Register a command as
experimental with `experimental.Register(parent, child)` instead of
`parent.AddCommand(child)`. Gating only controls visibility — the commands are
always runnable in every build.

- `session` (alias: `sessions`): `list`, `info`, `tokens`, `stop`, `attach`, `adopt`, `resume`, `current`.
  `resume` with a branch arg switches to it and resumes its session; with no arg
  it opens an interactive picker of stopped sessions (across all worktrees),
  resolving each to its branch and pointing at the owning worktree when the
  branch is checked out elsewhere. Resume keeps an existing local session log
  as-is by default (`--force` overwrites it from the checkpoint).
  `adopt` moves an active session from another repo or worktree into the current
  worktree and resets target-local checkpoint bookkeeping so future commits link
  to the adopted session from the new location.
  `current` and a bare `tokens` answer "which session is running this command?"
  through `strategy.ResolveCallerSession`, not "which state file moved last" —
  see [Resolving the calling session](caller-session-resolution.md#resolving-the-calling-session).
- `checkpoint` (aliases: `cp`, `checkpoints`): `list`, `explain`, `tokens`, `search`, `delete`.
  `delete` is user-owned in `agent-help` (agents must not run it unprompted) and
  confirms through `confirmControlPlaneDeletion`; see
  [Deleting a Checkpoint](../architecture/sessions-and-checkpoints.md#deleting-a-checkpoint).
  `explain` also takes a forge-qualified `--repo` (`gh/<owner>/<name>` or
  `et/<project>/<name>`), the drill-down for a cross-repo `search` hit: it
  reads the checkpoint from that repo's entire-api cell over
  HTTP (`/repos/{repo_id}/checkpoints/{id}` plus `.../transcript/raw`) rather
  than fetching git objects, so a foreign checkpoint never enters this repo's
  object store, ref namespace, or `tokens profile`. It takes a full checkpoint
  ID or a full commit SHA — the SHA is resolved through
  `/repos/{repo_id}/commits/{sha}/checkpoints`, the cross-repo stand-in for the
  local `Entire-Checkpoint` trailer read; zero linked checkpoints is an error,
  and several is an error that names them, unlike the local path which reads
  the first trailer — and a pushed checkpoint; prefixes are rejected. `--commit`
  is accepted with a full SHA only; `--session`, `--search-all`, and `--generate`
  are rejected with it, and naming the current repo is a no-op that falls
  through to the local path. See `checkpoint_api_reader.go`
  (`apiCheckpointReader`, which implements the two checkpoint reader tiers and
  deliberately not `Writer`) and `explain_repo.go`.
  For a local checkpoint, `explain --json` also lists the subagent task records
  stored at `tasks/<tool_use_id>/` under `tasks` (metadata only), and
  `--transcript --task <tool_use_id|agent_id>` streams one subagent's stored
  transcript; both read through `checkpoint.TaskReader`. The cell does not
  serve task records, so under `--repo` the `tasks` key is omitted (not
  reported empty) and `--task` fails with `ErrTaskRecordsUnsupported`.
  `list --outgoing` lists what the next push sends, from local state only: the
  git-refs push queue, minus refs missing locally, which pre-push drops
  (`strategy.ListOutgoingCheckpoints`). It refuses the git-branch backend, whose
  push sends `entire/checkpoints/v1` as one branch rather than per checkpoint.
- `agent`: bare opens the interactive agent selector, plus `list`, `add`, `remove`
- `configure`: bare prints help and a hint pointing at `entire agent`; flags
  manage non-agent settings (telemetry, git-hook installation mode, strategy
  options, summary provider). Agent CRUD lives under `entire agent`.
- `auth`: `login`, `logout`, `status`, `contexts`, `switch`, plus
  `token` (prints the active control-plane bearer to stdout for scripting/curl;
  honors `ENTIRE_TOKEN`, else the refreshed active-context login JWT). That
  token is also accepted directly at every entire-api cell (e.g.
  `https://aws-us-east-2.api.entire.io/api/v1`), so `token --jurisdiction
  <slug>` is deprecated: the flag stays registered but hidden and fails with
  a migration hint. `auth status` takes no positional
  arguments (`auth status sessions` is refused rather than silently read as the
  default view). It shows the caller's
  home jurisdiction. A login served by a core
  outside that home region reaches `--json` as `foreign_region` and is not
  called out in the text view: the note that used to sit there existed mostly
  to explain the display name and email a foreign core withholds, neither of
  which this view renders any more, and what remained restated the
  `jurisdiction` row beside it. It reports a count of active
  sessions rather than the list — `--sessions` prints the full table, and
  `--json` reports the same facts without the text view's collapse; timestamps
  stay RFC3339 there, since the relative form the text view shows is a reading
  aid. A second count row, `available contexts`,
  does the same for saved logins and replaces the trailing "N login contexts
  saved" sentence. **Both count rows are dropped at exactly one**, and with the
  context count goes the `context` row naming the active login. Both of those
  rows exist to say "this login, not the others", so both wait until there are
  others: a sole login is not a choice, and describing it as one costs two lines
  to tell the reader nothing they can act on. The **login server** is held to the
  same test: the `context` row appends the host only when the saved logins are
  spread across more than one server, because logins that all sit on one server
  are told apart by their names and the host they share names none of them. A
  sole login therefore shows neither row, and `--json` still carries `server`
  for anyone who needs it. ENTIRE_TOKEN mode is the one place the host is stated
  outright, having no context to carry it. The sole session is likewise
  already described by the verdict line's expiry. The session half
  additionally requires that sole session to have been
  *identified* as the caller's: without a `fid` match there is no expiry on the
  verdict line to stand in for it, and dropping the row would leave the default
  view with no count, no expiry and no route to `--sessions` — while the one
  session listed is the login that replaced yours, which is the one worth
  looking at. That window is reachable whenever a family is revoked inside its
  access token's lifetime: `resolveStatusTarget` falls back to the stale bearer,
  `/me` honours it, and `fid` names a family the listing no longer holds. That
  state is named rather than left to be inferred — `! this login was ended
  elsewhere and cannot be renewed`, with the verdict line carrying the *bearer's*
  remaining life instead of a session lifetime, since with nothing left to renew
  it that is when the user is logged out (`login_revoked` / `token_expires_at`
  in JSON; `expires_at` stays absent, no session having been attributed).
  What settles it differs by listing. **Zero sessions settles it alone**: the
  endpoint includes the caller's own session — that is how a matched `fid` finds
  itself — so none listed means none exist, the caller's included, and no
  truncation explains zero. **With sessions listed**, absence is the only
  evidence, so a `fid` must have actually named something; a core too old to
  mint one is evidence of nothing and stays quiet. Do not gate this on the
  refresh having failed: that only becomes known when a refresh is *attempted
  and fails*, and a token still far from expiry is returned without contacting
  the server, so requiring it left the notice silent in the commonest case —
  every session revoked while the current bearer still had hours to run. Zero sessions still reports, being a contradiction worth seeing.
  `logout --everywhere` is offered **only alongside the table**: it ends every
  session at once, browser logins included, and in the collapsed view those
  sessions are a count the reader cannot inspect. It is named as a flag and
  never sized by a number: `logout` sweeps every saved login on every login
  server, while the rows on screen are one server's, so a count there would
  understate what the command destroys. The whole logout hint is
  withheld once a login is known revoked — any session still listed belongs to
  the login that replaced this one, so there is nothing here worth ending, and
  the notice above already names `entire login` as the action.
  The verdict line's deadline is tense-checked before it is printed: a lapsed
  instant renders as a flat `expired` rather than `expires 19h ago`, which would
  contradict the "Logged in" beside it, and an unreadable one is dropped rather
  than echoed mid-sentence (the session table still shows it verbatim in a cell
  of its own, and `--json` carries it untouched). The `--sessions` table's
  `EXPIRES` column is held to the same tense rule and for a sharper reason: its
  heading supplies the verb, so a cell reading `19h ago` says "expired" only by
  implication, which a reader scanning the column will not pick up. `CREATED`
  and `LAST USED` keep the plain relative form, the past being the tense they
  report. Because that deadline is the
  sole-session row's whole premise, the drop is gated on it having actually
  rendered — a session whose `expires_at` is empty or unparseable keeps its
  count row, or the default view would carry no session information at all.
  The drop-at-one collapse is text-only — `--json` never applies it. What the
  JSON does omit is anything it could not determine, which is why
  `active_sessions`, `available_contexts` and `sessions` are **pointers**:
  absent means "not known", never zero. An unreadable listing omits
  `active_sessions` while a real zero emits `0`; ENTIRE_TOKEN mode omits
  `available_contexts`, never having read contexts.json, while every other path
  emits its genuine count; and `sessions` is emitted whenever `--sessions`
  reached the listing, as `[]` when empty, so a satisfied request stays
  distinguishable from the default where the key is absent. Paths that return
  before the listing — not logged in, env token, a failed fetch — omit it
  along with the rest. `env_token` and `token_source` are the exception: where
  the bearer came from is settled before `/me` is consulted, so they are emitted
  even for a bearer `/me` rejected — a script told only `logged_in:false` could
  not otherwise see that `ENTIRE_TOKEN` supplied the token and is still winning
  over every stored context. Every runtime failure reachable once `--json`
  is set likewise prints an envelope carrying `error`, so `--json | jq
  .logged_in` parses: a hard fetch failure (network, DNS, 5xx), an unresolvable
  target (malformed `ENTIRE_TOKEN`, unreadable `contexts.json`, unknown
  `--context`) and the TLS refusal on an `http://` login server all route
  through one helper. A usage error is the deliberate exception: `auth status
  --json sessions` is refused by `cobra.NoArgs` before `RunE` runs, so it exits
  non-zero with empty stdout and a suggestion on stderr. The command keeps its
  non-zero exit and prints nothing further to stderr. The JSON carries the provider-qualified
  `user` and deliberately not a split `handle`/`provider`: one field beats two a
  caller has to rejoin. **Identity is split across providers**, so the view takes
  whichever half each one has. GitHub supplies a human handle
  (`github:gtrrz-victor`); Google supplies a display name and a handle
  minted as `google-<subject id>`, which would qualify to `google:google-100…`
  — the provider twice. How each provider's handle is shown and typed is owned
  by `providerIdentity` (`provider_identity.go`): GitHub handles pass through
  unchanged (so a user genuinely named `github-foo` keeps that name), while
  Google's render as `google:<subject id>`. A `name` row
  carries the display name, and earns its line only where the handle is not
  already that name — the test is the value, not the provider, so a GitHub
  account that does carry a display name grows the row like any other. In JSON
  the field is `display_name`, not `name`: `sessions[].name` in the same
  envelope is a session's name, and one document must not spell two subjects
  the same way — it also matches /me's own `displayName`.
  It is uncollapsed, as `--json` never applies a text-view collapse.
  The same mapping runs in reverse wherever a grantee is typed:
  `/identity/handles` resolves only the stored `google-<subject id>`, so
  `entire grant` restores the prefix before resolving and accepts either
  spelling. `grant … list` tables and pickers show the display form too, so
  `user`, list rows and the accepted grantee are one spelling for every
  provider in text output. Every `--json` surface keeps the wire value instead
  — `auth status --json` `user` included (`google:google-100…`) — so a script
  can compare it with `grant … list --json` grantee names directly. `auth status` also marks the caller's
  own row `(current)`, matching the login JWT's `fid` (refresh-token family id)
  claim against the listed session ids, since a session IS a refresh-token
  family. That match is the only thing entitling the verdict line to state an
  expiry: an unmatched claim renders neither marker nor expiry rather than
  borrowing another session's, because everything reachable from here
  (`logout`, `logout --everywhere`) ends sessions. `logout` sweeps every saved
  login: one `DELETE /api/auth/tokens` per login server ends every CLI session
  there (core tells them apart by `issuer_client_id`), then the login is
  removed locally. Nothing narrows it: an explicit `--context` is refused
  (`errContextFlagOnLogout`) rather than ignored, since it reads as a request
  to end one login, and `$ENTIRE_CONTEXT` is ignored as ambient state.
  `--everywhere` sends `?scope=all`, which also ends browser and web sessions.
  An older server answers 405; bare `logout` then ends only the bearer's own
  session and `--everywhere` falls back to list + delete-by-id. Each login gets
  its own deadline (`logoutLoginTimeout`); a cancelled context stops the sweep
  with the unreached logins intact, and a failed local removal or an interrupt
  fails the command
- `doctor`: bare runs the scan-and-fix flow, plus `trace`, `logs`, `bundle` and
  `migrate-checkpoints`, which is also where every message about a legacy
  checkpoint whose `v1` copies diverged points
- `cluster`: the control plane's data-plane cluster catalog — `list` only, since
  clusters are provisioned by Entire rather than by users. It renders `GET
  /clusters` (`coreapi.ListClusters`, the same call the mirror wizard and
  `repo mirror list` already make to map slugs to hosts) sorted by region then
  slug. The table's columns are the values other commands take: REGION is the
  jurisdiction slug behind `org create --region` and `project create
  --region`; CLUSTER is the catalog slug the native-mirror API is addressed by;
  HOST is the bare public host every targeting `--cluster` takes (`repo mirror
  add`/`remove`, `repo clone`, `repo remote add`), reduced through
  `hostFromPublicURL` so a publicUrl that fails validation renders `-` rather
  than a spoofable host. It is also what goes into an `entire://` clone URL and
  what `runCoreForCluster` dials. `--json` is the wire model, `apiUrl` and `isDefault`
  included, plus a synthesized `host` merged into each object
  (`clusterJSON`, via the additive-only `mergeSynthesizedField` that `repo
  create` uses for `remote`): the same validated host the table shows, absent
  rather than dashed when `publicUrl` fails validation, so a script never has
  to re-implement the guard over the raw URL. `apiUrl` is never a table
  column, because the CLI dials the API URL itself. `isDefault` becomes a
  DEFAULT column only when the catalog holds a non-default cluster
  (`clusterTable`): that is the catalog in which a reader needs telling where
  a region falls back to when a command names the region alone, and in a
  catalog with one cluster per region the column would read yes on every
  row. The catalog carries no health, capacity or usage data — nothing
  server-side does — and hidden or decommissioned clusters never reach it.
- `org`: control-plane organization management — `create`, `list`, `get`, `delete`,
  plus `grant` (`list`/`remove`): org membership for a `provider:handle`
  grantee, roles owner/admin/member (default member). `invite`
  (`send`/`list`/`revoke`) manages the org's invitations. `send` takes
  `--email <address>` or `--account <provider:handle>`, exactly one: the
  account form is the org add with the invitation allowed. On the customer API
  no org add is direct (a non-member is invited, a member refused), so
  `invite send --account` is the one documented way to add someone. `org grant
  add` makes the same call and is a **hidden** spelling of it
  (`grantTarget.addDocumentedAs`, cobra `Hidden`): it keeps its arguments,
  output lines and exit codes for scripts, is absent from `org grant --help`,
  completions and `agent-help`, and its own help and the `org grant` help name
  `invite send`. The repo has no alias helper; a compatibility spelling is a
  hidden command, as `trail delete` is.
  `team` (`list`/`create`/`rename`/`delete`, and `member`
  `list`/`add`/`remove`) manages the org's teams. A team is addressed by name.
  Core routes take the team ULID, so each command resolves the name through
  the org's team list (`resolveOrgTeam`). A member is a `provider:handle`,
  resolved to its account ULID. `member add` without a user opens a picker of
  the org's active members who are not on the team (`teamMemberPicker`).
  Without a terminal it is refused before any request. `member remove`
  confirms on a terminal unless `--yes` is given; without a terminal it
  removes unprompted, like a typed `grant remove`. `delete` confirms like
  `org delete`. Core's 409 types (`team/name-in-use`,
  `team/directory-managed`, `invitation/required`) become messages that say
  what to do next
- `project`: control-plane project management — `create`, `list`, `get`, `delete`,
  plus `agent` (`list`/`add`): the project's review agents, configured in
  entire-api rather than repository files (they replaced the trail runners).
  `add` creates a preset agent for the current repository, or extends the
  project's existing agent of that preset to it (one agent per preset per
  project), refusing `--disabled`/`--environment` an existing agent cannot
  honor. Creates send a fresh `Idempotency-Key` and replaces the agent's
  `If-Match` etag, as entire-api requires. `agent run`
  (`list`/`show`/`cancel`/`retry`) reads and acts on the agents' runs through
  `/{host}/{project}/runs`; `list` prints one page with its cursor, run IDs
  must be ULIDs before any request, `retry` sends an `Idempotency-Key`, and
  `--json` passes the server's runs through. What the agents did on one trail
  change is `trail finding`, and `trail rerun-review` starts them.
  `agent setup` explicitly confirms a service-account repository grant and managed
  self-hosted Environment binding; `agent serve` executes claimed jobs in the
  foreground (`--once` processes at most one). These are user-owned commands,
  separate from local `entire agent` integrations. See
  [self-hosted project Agents](../architecture/self-hosted-project-agents.md)
  for identity, isolation and recovery contracts. Also
  `grant` (`add`/`list`/`remove`): project access for a `provider:handle`
  grantee, roles reader/writer/admin; both `add` and `remove` take the grantee
  optionally (see the grant-subtree notes below), and `invite` (`list`/`revoke`)
  for the project's invitations. `create <name> --owner <ref>`
  creates without prompting even in a terminal, leaving an omitted `--region`
  to the server's jurisdiction. Without `--owner`, `--owner-type` or
  `--region` (bare, or with just the name as the name field's starting text),
  a terminal gets one paged wizard (owner → name → region → summary; Shift+Tab
  goes back). Those flags always mean the flag form and never seed the wizard,
  as `dispatch` opens its wizard only with no flags: one given with a missing
  name or `--owner` is refused before any request, as is a missing input with
  no terminal, and the refusal spells out both `--owner` forms (a handle needs
  `--owner-type account`). `--json` and `--context` do not count. The success
  line names the project by its name (what every command takes) and the
  region it landed in, never by ULID. The personal account is listed first,
  then only orgs whose `canCreateProject` is set; the wizard suggests the
  owner's region (the flag form's default is the server's jurisdiction). The
  name must have the server's create shape (`projectCreateNameRe`: 3-32
  lowercase letters, digits or hyphens, and not ULID-shaped; not the
  case-insensitive lookup pattern `nativeProjectRe`), checked on both paths
  before any request. The wizard lowercases a typed name and says so on the
  Name page and in the summary; the flag form refuses uppercase. A folder-name
  suggestion is normalized or dropped. The wizard also checks the name against
  the caller's visible projects, fetched once up front because huh validates
  on the UI loop. Accessible mode runs each stage as its own form, built only when it
  runs, since huh's accessible runner evaluates neither `OptionsFunc` nor
  `DescriptionFunc`. The "Using context" notice is shown on the owner page
  instead of above the form, under the same several-logins rule, and not at
  all under `ENTIRE_TOKEN`. An owner with no `--owner` spelling but its ULID
  (an account with no handle, an org sharing its name) gets no command in the
  summary, which says why
- `service-account` (alias: `sa`): a project's service accounts — `create`,
  `list`, `get`, `delete`, `grant`, `revoke`, `grants`, `providers`, `bind`,
  `bindings`, `unbind`. A service account is addressed by its `svc_` ID or as
  `<project>/<name>`. Names are unique per project only, so the name form lists
  the project's accounts and matches exactly. Errors branch on core's RFC 9457
  `type`, never on its prose (`coreapi.APIErrorType`). `grant` and `revoke`
  take `--repo` or `--project`. A bare repo name resolves inside the account's
  own project, because core refuses a grant outside it with 422. Like `repo
  grant`, a bare value is always a name, never a ULID; a slash path goes
  through the shared resolver, which takes `/et/` and `/gh/` paths and suggests both for a forgeless one.
  Nothing here is provider-specific: `providers` and `bind --provider <name>`
  render core's provider descriptors from `GET /oidc-providers`. A provider is
  matched by `name`, then by the deprecated `displayName` an older core sends.
  Only `self_serve` providers are listed or bound. An older core sends no
  `self_serve`, so the CLI lists every provider and core decides. `bind`
  checks each `--pin` against the descriptor's attributes (unknown name, a
  `*` in an exact attribute, a pattern mismatch, a missing required pin, a
  value of only `*`) before it calls core. Prompted pins get the same checks
  inside the form. Core stays the authority, so a provider without
  attributes gets only the provider-independent only-`*` check. `unbind`
  upper-cases an `eib_` ID, as lookups do for `svc_`: core answers 204 for an
  unknown binding, so a lower-case ID would report a removal that never
  happened. A terminal asks for missing required
  pins. The `github-actions` success output adds a setup-entire workflow
  snippet. `revoke` and `unbind` take an explicit target, so they never
  prompt. A typed `grant remove` does not prompt either. `delete` confirms
  like `project delete`.
- `repo`: control-plane repository lifecycle — `create`, `list --project`,
  `view`, `edit`, `delete`, `clone`, `default-branch`, plus the `mirror`, `remote`,
  `visibility`, `protection`, `grant` and `invite` subtrees (`repo grant` and
  `repo invite` mirror their `project` counterparts, addressing the repo by its
  `/et/<project>/<repo>` path; `grant list` alone also takes a `/gh/` mirror ref). Verb names follow the GitHub CLI where the job is the same (`view`,
  `edit --visibility`, `auth switch`), per the unified-repo-commands proto.
  Git content operations (log, diff, …) are intentionally out of scope.
  **A targeting `--cluster` names a cluster by its public host**
  (`aws-us-east-2.entire.io`, the HOST column of `entire cluster list`) — the
  same coordinate the `entire://` URL carries and `runCoreForCluster` dials. The
  native-mirror API is keyed by the catalog *slug* instead, so the native path
  resolves host → slug through one `GET /clusters` rather than asking for a
  second spelling. `repo mirror list --cluster` takes the host too, and
  must: it is a **client-side** filter over the rows that command prints, so it
  can only match the spelling its CLUSTER column carries — naming a host there
  returned "No repos found" for as long as that column printed a slug.
  `entire cluster list` is now the last place a column headed CLUSTER prints a
  slug; settling that is worth doing on its own and is not this change.
  `repo create` takes no cluster at all: a repo's home cluster is the primary
  cell of its owning project's region. `create <name> --project <project>`
  creates without prompting even in a terminal. With at most a name and no
  create flags, a terminal gets the same kind of paged wizard as `project
  create` (project → name → visibility → advanced → object format →
  summary); only the positional name is carried in. Flags mean the flag
  form: `--project`, `--visibility` or `--object-format` with an input
  missing is refused before any request, even in a terminal, and so is any
  missing input without a terminal (`--json` still prompts, as `grant add` does:
  stdout carries only the result). Projects reporting
  `canCreateRepository: false` are hidden (one reporting no capabilities is
  offered and the server decides, as with `project create`'s orgs). The
  duplicate-name check reads each project's repo
  names, loaded in the background when the project is picked, since huh
  validates on the UI loop; a check before they arrive passes, and a 409 at
  create reopens the wizard on the same answers. Client-side name validation
  stays minimal — the server owns the rules (COR-1891). The create endpoint
  takes no visibility, so `--visibility` (and the wizard's answer, default
  private, which is also what core gives a new repo) is a second call after
  the create — after the readiness wait, or straight away with `--no-wait`,
  which core accepts on a provisioning repo — skipped when the create already
  reports it; its failure keeps the repo and prints the `repo edit` that
  finishes the job. Output names the repo by its reference, `et/<project>/<repo>`:
  from the server's full name or `/et/`
  path, else the resolved project name, else (a ULID `--project` with neither)
  one project lookup, made only then and only when the output would use it.
  The ID is shown only when none of those names it, and in the support line. Recovery
  `repo view` lines name the repo's path and are dropped when there is none,
  since that verb takes no ULID.
  `protection` (`list`, `add [--server-side-merge-only]`, `remove`) edits a
  native repo's branch-protection rules through core's
  `/repos/{repoId}/branch-protection` resource: `add` and `remove` are one
  PATCH each (`addRules` upserts by ref), never a read-modify-write of the
  list. `add` sends `serverSideMergeOnly` only when the flag was given: the
  server keeps an existing rule's level when it is absent, so re-adding a
  branch without the flag never lowers it and `--server-side-merge-only=false`
  is the explicit way down. A short branch name expands to `refs/heads/`,
  `HEAD` and `refs/...` pass through.
  `default-branch <repo> <branch>` is one PUT to core's
  `/repos/{repoId}/default-branch`. It sends the branch as typed; the server
  accepts a short name or a `refs/heads/` ref. A 409 on a GitHub mirror reads
  as a plain message; any other 409 keeps the server's detail. The `mirror` subtree is
  server-side (`add`, `list`, `remove`; `add` and `remove` name clusters
  with `--cluster <host>`, repeatable or comma-separated, and place or tear down
  every named cluster in parallel through one engine — `mirrorTargets` →
  `createMirrors`/`removeMirrors` → a summary table — so a one-shot verb reports
  exactly like the wizard. A failure on one cluster never stops the others; the
  command exits non-zero naming the ones that failed. An `add` whose wait ends
  while the latest poll still saw the initial clone `processing` (and no poll
  failed since) is not a failure: the row reads `still syncing`, the command
  names `entire repo view <repo>` to check on it, and it exits 0 like
  `--no-wait`'s `registered`. A deadline in any other state stays `timed out`
  and fails. A poll interrupted by the wait's own deadline preserves the last
  answer; a credential failure clears it even if its independent timeout returns
  after the wait's deadline.
  `add` defaults to one
  fixed cluster without a terminal so scripts stay stable; `remove` has no
  default at all, because which clusters a repo is on is a property of the repo
  and guessing one would delete a copy nobody named — a terminal gets a
  multi-select of the repo's actual placements with nothing pre-ticked, which is
  also the confirmation) and serves **both forges**. A GitHub mirror
  is a clone of an upstream, created through the asynchronous mirror-request
  resource and addressed by `(provider, owner, repo, clusterHost)`. An
  Entire-native mirror is an extra placement of a repo Entire already holds,
  addressed by `(repoId, clusterSlug)` under `/repos/{repoId}/native-mirrors`,
  and three things follow from that: the primary placement is **not** in the
  native-mirror list (so any "where does this repo live" view joins the repo's
  own `clusterSlug` onto it), a replica is **never promoted** (removing one
  tears down that copy alone, and the primary is not in the list to remove),
  and v1 places them **cross-jurisdiction only**. Those last two are why
  `add`/`remove` refuse the repo's own primary cluster and a same-region target
  before writing anything, and why `--cluster` has no default on the native
  path. Pushing and fetching both work through any placement, so a remote
  pointed at one needs no special handling. `list` stays GitHub-only by default; `--forge et|all` opts native rows
  in, classified by the entry's `provider` (falling back to the placements'
  `mirror` flag when the optional field is absent — never the other way round,
  since `mirror` must not decide which placement *routes* a repo). The
  native-mirror routes are home-core-scoped and answer 421 for a repo in another
  jurisdiction, which `coreapi`'s transport follows and re-authenticates on its
  own, so they run on the plain active-context client with no cluster-fronting
  detour. `mirror resync <repo>` (`/gh/` only, `POST /mirrors/resync`) queues one
  publish that fans out to every placement, and doubles as the check after an
  org fixes a GitHub-side block: the server probes GitHub first and answers
  409 with the reason at `errors[].location == "body.owner"` while the block
  holds, which `resyncError` renders with the same wording `repo view` uses.
  That block (`Mirror.syncBlock`: an org IP allow list, or a suspension core
  hit while minting a token — a suspension GitHub reports by webhook is NOT
  a block, it is placement status `suspended`) is per GitHub installation
  and the `/repos` placements do not carry it, so only `repo view` reads it,
  with one exact read scoped to the repo (`lookupMirrorSyncBlock`:
  `GET /mirrors/{id}` by the entry's own `id`, its canonical home-jurisdiction
  placement, falling back to the first placement ID — not `/mirrors/placements`,
  which is pull-gated and would withhold the block from a metadata-only
  viewer), and prints a `Sync:` section with the fix and the resync command;
  `--json` adds `syncBlock` on the row, or `syncStatus: "unavailable"` when
  the read failed. `mirror list` shows
  no block: a per-repo read per row is too much for a directory, and
  `GET /mirrors` cannot answer "mirrors of owner X" cheaply (core applies its
  owner filter *after* cutting the page from the caller's whole visible set).
  Revisit when core puts `syncBlock` on `RepoPlacement`. A failed read is a
  stderr note, never a failed view — except a cancelled context, which
  `noteSyncStatusUnavailable` returns so an interrupted command still exits as
  interrupted.
  `mirror detach <repo> --into /et/<project>/<repo>` serves
  `/gh/` refs only and is the one mirror verb that converts rather than places:
  it turns the mirror's sole placement into the native repo `--into` names
  (one native ref instead of `--project`/`--name`: its project is resolved
  by name, its repo is the name the detach is asked to use). It is
  keyed by the placement ID from `/mirrors/placements`, and with several
  placements it sends the first so the server's `single-placement`
  precondition explains the refusal. Every run asks for the dry-run plan first
  and shows its preconditions. It shows no access list: after the detach only
  the target project grants member access, and the plan, the prompt and the
  help say so. `--json` still prints any `access` an older core sends;
  an ineligible plan stops before the write with the failed precondition slugs
  (under `--json`, after printing the plan). A real detach is confirmed through
  `confirmPrompt` (shared with `grant remove`'s revoke prompt), which writes the
  plan on the prompt's own writer ahead of the form; `--yes`/`-y` (`addYesFlag`)
  skips it (there is no `--force`: nothing
  overrides an ineligible plan), and without a terminal the command
  refuses before any request (tests reach the prompt with `ENTIRE_TEST_TTY`).
  `--json` prints the plan on `--dry-run` or a
  refusal, and the result otherwise. The real call announces that it takes
  a few minutes and runs `startUpdatableSpinner` from the call itself (which
  catches the mirror up with GitHub) through the wait; core's internal steps
  are not shown. An `in_progress` or `stalled` answer is
  waited on through `GET /repos/{repoId}/detach` (`--no-wait`, `--timeout`,
  sharing `mirrorPollInterval` with `add`): a resumable stall keeps the wait
  going because core's sweep resumes it, a non-resumable one ends it non-zero,
  and the final state is merged into the result so `--json` reports where it
  ended. Once the write happened the `/gh/` ref answers "moved", so re-running
  the command cannot reach the detach: every exit that leaves it unfinished
  prints the `entire api` call that follows (or resumes) it — a real call
  that got no answer, a 5xx, or an interruption included, since only a 4xx
  proves nothing changed — and a polling
  failure is rendered in place so the problem detail does not hide that the
  detach ran. The precondition, access and status enums are loosened in
  `normalize.go`, since core documents them as growing. `remote add <remote-name> [repo]` is the whole `remote` subtree: it
  writes one git remote in the *current clone* (local git config only — it
  creates nothing server-side). It serves both forges: for a native repo the
  placements are its primary plus each **ready** mirror. One URL per remote
  either way — a placement serves pushes as well as fetches, so there is no
  split fetch/push remote to maintain. An occupied `<remote-name>` is refused
  the way `git remote add` refuses one; `--override` repoints it instead. A
  remote already carrying that exact URL is a reported no-op, not a collision,
  so re-running is safe. `--override` writes exactly the remote it names and
  copies the replaced URL nowhere — the report echoes it (redacted) and that is
  its only record. Saving it under a second remote the caller never named was
  the previous design, and its failure mode was a name collision that reported
  a clean ✓ over a URL that had left git config for good.
  `repo view [repo]` lists a clone URL per cluster for both forges, in a table
  and in `--json`. Without an argument it resolves `origin`; an Entire clone
  URL retains its cluster's login-server routing. JSON also carries top-level
  `repoId` and `apiUrl` for the responsible API cell. For GitHub repos these
  come from the processing placement; for native repos they are the repo ID
  and its home cluster's API URL. The fields use the shared routing resolver's
  selection and catalog joins, with no additional requests. Both are omitted
  when coordinates cannot resolve, so an unready repo remains inspectable.
  Consumers must require both fields before making a repo-scoped API call.
  `repo view --web` opens `<web-origin>/<forge>/<owner>/<repo>` (`repoWebURL`)
  without a control-plane read, and `--authoritative` is noted as ignored. An
  `entire://` URL whose cluster is on a known Entire site opens on that site's
  web app (`auth.WebOrigin`, checked through `openInWebOn`), so a clone URL from
  another federation does not land on a same-named repo of the active login's
  site; `ENTIRE_WEB_BASE_URL` still wins. Every other ref, and a cluster on a
  custom host, uses the active login's origin (`auth.WebBaseURL`).
  `remote add` and `clone` choose a placement through the shared
  `selectPlacement` picker, each passing its own `placementPicker` wording. The
  picker matches on the cluster host, which is what `--cluster` takes, and both
  verbs resolve native placements — a repo's primary and its ready mirrors —
  identically. With several placements and no `--cluster`, a terminal gets the
  picker and a script gets the **primary**, passed to `selectPlacement` by host
  rather than inferred from list order. For a native repo that is the cluster it
  lives on. For a GitHub repo it is `defaultClusterHost`, the
  cluster onboarding always places a mirror on, so it is the one every mirror
  set has in common. That is an assumption, not a lookup: a repo mirrored only
  elsewhere matches nothing and still gets the `--cluster` pointer. The server
  can name the real one (POST `/repos/resolve` returns `primaries.processing`,
  an id from the same space as `ResolvedPlacement.MirrorId`), at the cost of a
  second round trip. The picker renders on stderr when that is a terminal and on the
  controlling terminal otherwise (`openPlacementPromptTerminal`), because Bubble
  Tea fails *silently* on a redirected writer — no window size, a 0x0 viewport,
  and stdin still in raw mode. The cancellation message follows the same writer,
  so it is never explained into a stream the user is not reading.
  `edit --visibility` sets a native repo's visibility;
  `visibility get` reads it.
  **"Who can reach this repo?" is one verb, `repo grant`,** because a user
  asking it need not know which backend the repo has. `grant list` branches on
  the ref's forge before resolving anything: a `/et/` ref lists the repo's
  grants, a `/gh/` ref lists the placement's collaborators from
  `GET /mirrors/collaborators` (live GitHub-admin gated against the caller's own
  GitHub identity, so a service-account token cannot answer it). The mirror
  branch renders `GRANTEE`/`ROLE` — `grantColumns` without `NAME` and the
  provenance columns, neither of which the mirror endpoint reports — and its `--json` rewrites the
  collaborator model into the grant vocabulary through `mergeSynthesizedFields`
  — `accountId` → `granteeId`, `handle` → `granteeName`, plus `source` =
  `github`, where a mirror's access does come from — so one script reads either
  ref and no value is printed twice under two names. The merge (rather than a
  struct of our own) is what keeps any field the server adds later.
  `granteeType` stays absent — the endpoint reports an `accountId` and no kind,
  so `account` would be a guess about a principal whose kind it never gave, and
  a sentinel would add a value no server emits; absence carries the fact
  unambiguously, since the schema makes `granteeType` required on the native
  rows. `granteeName` is merged only when a name resolved, which is what the
  native rows do with theirs. That endpoint is served by the core fronting
  one cluster, so the branch resolves the repo's placements through
  `resolvePullablePlacements` (the pull-gated lookup `repo clone` and
  `remote add` share) and reads the collaborators on a cluster the repo
  actually has — preferring the default, else the first in sorted order. That
  lookup is a **hint, never a gate**: the two endpoints answer to different
  authorities, `/mirrors/placements` being pull-gated while
  `/mirrors/collaborators` runs a live GitHub-admin check, so a GitHub admin
  holding no Entire grant resolves no placement and must still be answered. A
  lookup that resolves nothing, names no dialable host, or fails outright falls
  back to `defaultClusterHost`; what the hint buys is the repo mirrored only
  outside that default. A fallback is a guess, so it never passes for a chosen
  cluster: every error names the host and the reason, and an empty read says so
  on **stderr**, which is the only channel `--json` shares — an empty array
  exits 0 and otherwise reads exactly like a mirror with no collaborators. The
  reason decides the next step, because only one of them has one that can
  answer: placements that resolved but named no dialable host point at `repo
  view`, while a placement no login of yours can see points at `--context`,
  since `repo view` reads the affiliation-scoped directory and is narrower than
  the pull-gated lookup that just came back empty. There is no region flag either: every placement
  materializes the same upstream collaborators, so the caller has nothing to
  choose. What the removed `--cluster` named was the cell — `clusterHost` is a
  required parameter of that endpoint — and the cell is now read from the
  repo's own placements. The login was never the flag's to pick and still is
  not: `runCoreForCluster` auto-selects whichever saved login the cluster
  trusts, which is what `docs/architecture/upstream-host-resolution.md`
  describes. `grant add` and
  `grant remove` keep the native path as their whole grammar: a mirror's access
  is the upstream GitHub repository's, so a `/gh/` ref is refused before any
  request — and before required flags are validated, through the target's
  `unwritableRef` PreRunE hook, so the answer is the repo rather than a missing
  `--role` — with a message naming `grant list`, rather than accepted into the
  grammar and always failing. A `github.com` URL is claimed by that refusal too,
  though it is not an accepted spelling: it names the repository unambiguously,
  so answering it with the native path's grammar would send the reader to
  rewrite the ref as the one shape that repository can never have. The branch is one optional `listBranch` field on
  `grantTarget`, so the shared builder stays forge-unaware for `org` and
  `project`.
  **A repository is named `/<forge>/<a>/<b>`, or by its `entire.com` URL**,
  across the mirror subtree and `clone` alike. `https://entire.com/et/<project>/<repo>`
  and the scheme-less `entire.com/gh/<owner>/<repo>` are an accepted second
  spelling of the `/et/...` and `/gh/...` paths: it is the product's own origin
  and what a browser shows, so refusing it costs more than the extra spelling.
  The host is exactly `entire.com`, read from `api.DefaultWebBaseURL`;
  `ENTIRE_WEB_BASE_URL` is not honored, and `http://`, `www.` or any subdomain,
  userinfo, a port, and extra path segments are refused. A bare `<a>/<b>` is
  still refused because both forges take that shape, and a `https://github.com/...`
  URL is still refused because it is another vendor's origin and `/gh/` is how
  a mirror is named. Both are recognised only to name the ref they should have
  been. The URL names its forge like any other ref, so `entire.com/foo/bar` is
  refused with the usual hint (see the namesquatting guard below). The URL
  spelling covers the typed repo refs of the commands named here only: `trail`
  and `search` `--repo`, and the org and project grant refs, do not take it.

  A typed ref is canonicalized **once, at the command's typed argument**
  (`newTypedRef`, over `canonicalizeRepoRef`), before anything dispatches on its
  forge. The strict parsers (`parseNativeCloneRef`, `parseMirrorCloneRef`) and
  every parser of server text (detached answers, `entire://` clone URLs) never
  accept the URL form, so a URL in a server answer is never read as a ref the
  user typed. `TestCanonicalizeRepoRefSitesAreAudited` keeps the list of
  canonicalizing files: add a site there with a reason, and do not
  canonicalize deeper. Errors echo the ref as typed, with credentials
  redacted; success output is the canonical path.

  One parser reads both grammars, `parseMirrorRepoRef`, and
  it takes the forges the *calling verb* serves — the same contract
  `bareRefSuggestions` uses, so a verb can never suggest a ref it refuses on the
  next line. A ref naming a forge the verb does not serve is refused **without
  being parsed**: declaring the forge is the whole answer, and quoting a name
  rule would send the reader to fix something that would be refused again.
  No verb narrows those forges today: the mirror subtree's own verbs read both
  and branch on what they get, and `repo grant list` serves both as well, so
  `unsupportedForgeErr` is reached only by the tests that pin the refusal — the
  parser keeps the narrowing because it is its contract, not because a caller
  exercises it. `repo view` takes an `entire://` clone URL besides, because it is
  the only form naming its own cluster and so the only one that reaches a repo
  in another federation. It takes nothing else: a repo ULID and a bare name with
  `--project` both FIND a repository without NAMING one, so neither is a
  spelling this verb accepts, and `--project` left with the bare name it scoped.
  The other repo verbs still take both, since narrowing the shared resolver is
  its own change.
  `clone`
  accepts a native `/et/<project>/<repo>` ref, a mirror `/gh/<owner>/<repo>`
  ref (either also as its `entire.com` URL), or a full `entire://` URL passed
  through verbatim. **Every ref names its
  forge**: the leading token alone decides which grammar is tried, and the bare
  `<project>/<repo>` shorthand was removed because both forges take that shape
  and nothing in it says which was meant (#2252).
  Requiring the prefix is a **namesquatting** guard, not tidiness: without it,
  whichever namespace the CLI defaulted to could shadow the other, and
  `TestCloneRefAlwaysRequiresItsForgePrefix` pins that no forge-less pair
  resolves in either parser, in `repo clone`, or in `resolveRepoRef` — the last
  being the surface every other repo-ref command shares. It holds only for
  *intent* —
  lookups are already unambiguous because native rows are stored prefixed in the
  same `full_name` index (`et/<project>/<repo>`), which is why the bare-pair
  `--repo` filters on `search`/`explain` cannot cross namespaces
  either.
  The native `/et/<project>/<repo>` path is **not** clone-only: it is the
  `path` the API returns, and `resolveRepoRef` accepts it for every command
  that takes a repo ref — `view`, `edit`, `delete`, and the `visibility` and
  `protection` subtrees (COR-1632). It accepts the mirror `/gh/<owner>/<repo>`
  path the same way, as does a bare name with `--project gh/<owner>`: both
  ask `POST /repos/resolve` for the GitHub repo, never the Entire one, so
  `--project gh/acme web` can't resolve `/et/acme/web`. A `/gh/` path takes
  only its own `gh/<owner>` as `--project`; an address Core reports as moved
  (detached into an Entire project) is refused with its new path. Core answers
  the writes a mirror doesn't take (visibility, default branch, protection)
  with its own refusal. `repo grant` takes that path or its `entire.com` URL spelling — no
  `--project`, no bare name, no ULID (its `list` reads a `/gh/` mirror ref from
  the mirror endpoint instead, never through this resolver) — through
  `resolveRepoPath`, which parses
  with `parseNativeCloneRef` and resolves both segments by name only (a project
  or repo can be *named* like a ULID, so path segments never touch the
  `looksLikeULID` passthrough); `repo delete` refuses a
  `/gh/` ref. An `entire://` URL is not parsed by the resolver.
  `repo view` serves it, and `/gh/` refs, by routing on the ref before the
  resolver is reached: a `/gh/` ref
  goes to the mirror directory, and an `entire://` URL to the core fronting the
  cluster it names — in **either** forge, since the CLONE URL column prints the
  native `entire://<host>/et/<project>/<repo>` form and a URL a view prints has
  to be one it takes back. `parseEntireCloneURL` reads the path with
  `parseMirrorRepoRef`, the same grammar the bare refs take, so a URL and the
  ref it was built from can never disagree about what a name may contain —
  a trailing `.git` included, which is decoration on either forge and dropped on
  the way in. `--authoritative` says nothing about a GitHub
  upstream — Entire holds no repo record for one — so the `/gh/` route warns
  that it ignored the flag rather than exiting 0 with the check it promised
  never performed.
  `repo view --json` answers with the repo record the server returned plus the
  keys this view computed (`repo`, `private`, `status`, `placements`,
  `project`), the way `repo create --json` adds `remote`
  (`mergeSynthesizedField`). It is a superset, never a substitution: replacing
  the record dropped `capabilities`, `provider` and `owningProjectId` to `null`
  at exit 0, and `.capabilities.canPush` is a permissions answer. The added
  keys are the ones a GitHub upstream also carries, so the common core parses
  the same for either forge, while the record's own keys are present exactly
  when there is a record behind them. Three details a consumer must know:
  `placements[]` is the VIEW's per-cluster shape and deliberately replaces the
  record's own list of the same name — one key cannot carry two shapes — and is
  omitted entirely when nothing holds the repo, as a GitHub candidate omits it;
  `.state` is the repo's own lifecycle word while `placements[].status` is the
  placement vocabulary, **different spellings of related facts** (`active`
  there is `ready` here) so both are carried rather than one folded into the
  other; and `.private` is **absent** when the server stated no visibility,
  because an absent field must not read as `false` on a question asked to
  confirm a repo is restricted.
  Every `<project>/<repo>` name pair resolves through **one** call,
  `POST /repos/resolve` (`resolveRepoByForgePath`), because that route needs
  `repo#pull` alone. The project-scoped routes (`GET /projects?name=`,
  `GET /projects/{id}/repos?name=`) need `project#inspect`, which a direct
  repo grant does not confer, so a repo shared with one person must never
  resolve through them. Only a `--project` **ULID** with a bare name takes the
  project-scoped listing, since there is no ULID→name route. Alongside the
  path form, `--project` is checked for agreement: a name compares
  case-insensitively before any request, a ULID against the resolved repo's
  owning project at the cost of one `GetRepo`.
  Every project input (positional, `--project`, or the project half of a
  service account's `<project>/<name>`) takes `et/<name>` or `gh/<owner>`,
  with an optional leading `/` as repo references take it.
  `et/<name>` is always a name, even one shaped like a ULID; `gh/<owner>`
  resolves through Core's project resolver. Control-plane commands also take
  a bare name or project ULID, unadvertised; a bare name that misses offers
  `gh/<name>`. Trail and agent `--project` refuse a bare name but take a
  project ULID, pinned: every later resolution of the project must return
  that ID or the command stops before reading or writing. A GitHub owner's
  project is refused by `project delete` in any form, and by `repo create` (a ULID is left to Core, which refuses it);
  other writes are left to Core. Project IDs are not shown to people: tables
  show REF and the owner's name, messages name the reference, and `--json`
  keeps the server's record whole and adds `ref` (project) or `projectRef`
  (repo).
  Repos print the same way, as `et/<project>/<repo>` and
  `gh/<owner>/<repo>` with no leading `/` (input takes either), including
  the `repo` field `repo list` and `repo mirror list` add to `--json`;
  Core's own `path` field keeps its `/`.
  Native names are validated client-side against the server's own rules
  (`nativeProjectRe`/`nativeRepoRe`, mirroring `normalizeName` in entiredb
  `core/resource/project_name.go`); those bounds are server parity only and buy
  a local error instead of a control-plane round trip, so a failure is phrased
  as what the server accepts rather than as a rule of ours — drift is
  one-directional and only a *looser* server would make us wrong. A ref matching
  no grammar gets a targeted error (`invalidCloneRefError`) in descending
  confidence: a ref naming `github.com` is pointed at its `/gh/` form, a ref
  that declared a forge token keeps its own parser's reason, a bare pair is
  offered the forge-qualified readings that would actually parse
  (`bareRefSuggestions`), and anything left lists the accepted shapes.
  A native ref resolves name → repo ULID → `GetRepo`, whose response is the
  only one carrying both `clusterHost` and `path`, then picks among the repo's
  readable placements — the home cluster plus ready native mirrors
  (`nativePlacements`, joining mirror slugs against the cluster catalog) —
  through the same `selectPlacement`/`--cluster` flow as `/gh/` refs, and
  clones `entire://<chosen host><path>` (a native mirror serves the same
  public path as its data primary). The mirror listing and the cluster catalog
  are best-effort without `--cluster`: if either fails (a core that 404s or
  503s the listing, a catalog hiccup), resolution degrades to the home cluster
  instead of failing a clone that has always worked.
  A trailing `.git` is **never part of a repo name**, on either backend
  (`gitDirSuffix` documents the mechanics). One rule, three mechanics. Every ref
  parser drops it on the way in — `parseNativeCloneRef`, `parseMirrorCloneRef`,
  `parseTrailRepoShape`, `parseEntireCloneURL`, and
  `gitremote.splitOwnerRepo` for a remote read back from git config; the one
  deliberate exception is a bare name under `--project`, which is a name and not
  a path, so `resolveRepoRef` looks it up verbatim and names the suffix in its
  miss hint rather than stripping it. Nothing appends it to an Entire path, so an
  `entire://` URL, an `/et/` or `/gh/` ref, an API argument and anything the CLI
  echoes back are all suffix-free — appending stays correct only on a
  third-party forge clone URL, where it is that host's convention (the
  checkpoint-remote URL builders). And `repo create` refuses a name ending in it.
  `/et/p/foo` and `/et/p/foo.git` therefore address one repository, spelled `foo`.
  Order matters where a URL is parsed: `splitOwnerRepo` strips trailing
  separators **before** the suffix, the order canonical git uses in
  `git_url_basename`, so a pasted `…/foo.git/` resolves like `…/foo.git` and
  `…/o/../` cannot carry a `..` past the dot-only guard still wearing a slash.
  That guard is the other thing to know — a trim can *manufacture* a dot-only
  segment (`..git` → `.`), a path-traversal shape for any caller that joins it,
  and both the `/gh/` grammar and `splitOwnerRepo` refuse it.
- The three `grant` subtrees (`org grant`, `project grant`, `repo grant`) are one
  generic builder plus three target descriptions in `grant.go`; a new target is
  a `grantTarget` value, not a fourth copy of the leaves.

  **A project or repo grantee can be a team, spelled `team:<name>`.** The name
  resolves in the org that owns the target (`owningOrg`), so an account-owned
  target refuses a team before any write. A team grant is always direct and
  sends no `allow_invitation`. `remove` revokes it through the typed-id route
  with `granteeType=team`, and the remove picker offers direct team grants.
  `grant list` shows a team row as `team:<name>`. `org grant` refuses a team
  before any request (`grantTeam` is nil there).

  **`add` and `remove` take the grantee optionally**: omitted on a terminal,
  they open a multi-select (`grant_picker.go`). `add` then collects a role **per
  grantee**, so one run can add a reader and an admin; `--role` fixes every row,
  rendered as a non-focusable `huh` note so the pairing is shown but not
  editable. The forms sit behind the `grantPicker`, `removePicker` and
  `revokeConfirmed` seams, because `go test` has no terminal to answer them on.

  **The two pools are mirror images, and the axis is `source`.** `add` offers
  the owning org's members with **no direct grant** on the target; `remove`
  offers the **direct** grants revoking would remove. A `project:<name>` row is
  neither: project access reaches the project's repos (`push = writer +
  project->write`), but it is not a grant on the repo, so it does not block
  adding one and cannot be revoked there — revoking it really does answer "no
  such grant; nothing to revoke". `directHolders` is the one place `source` is
  read for this. `remove` also drops the `owner` row, the owning org itself,
  which holds the target through the authz schema rather than a grant.

  **The `list` table shows one row per grantee; `--json` shows one per source.**
  ROLE is the effective (strongest) role. SOURCE names every source, strongest
  first and `direct` first among equals; a weaker source carries its own role,
  e.g. `project:web, direct (reader)`. `effectiveGrants` does the fold; org
  membership has one row per member already.

  Both earlier versions of the add pool were wrong in opposite directions, so do
  not "simplify" back to either. Subtracting every holder emptied the pool on any
  repo whose project already covered the org, and subtracting none meant every
  row was a possible silent role change — `grant add` **upserts**, which is why
  a direct holder has nothing to add and why changing a role is the typed form's
  job.

  **An add can invite instead of grant** (ENT-2652). Core grants directly only
  to an account already inside the parent scope (an active member of the
  owning org, or a project grant for a repo); any other account, and on the
  org add (`org invite send --account`, or the hidden `org grant add`) every
  non-member, gets an invitation it must accept. All three adds send `allow_invitation: true`, so Core answers 202 with
  `AccountInvited` rather than refusing with the `invitation/required` 409.
  The text line then says `Invited … No access until they accept` with the
  invitation id and expiry, and `--json` emits the 202 body (`status:
  "invited"`, `invitation_id`, `expires_at`) where a grant emits its 201 body.
  An invitation is a success for the exit code. Refusals (open invitation with
  another role, SSO-only org, invitation mail cooldown, already a member) are
  Core's problem `detail`. A typed grantee's refusal is the command's error. A
  picker run **continues past a refusal**, because each is a condition of that
  person: it prints `✗ <grantee> was not added to <scope>: <detail>` on stderr
  and moves on. It stops only at a failure that would repeat for every grantee
  (`grantFailureIsFatal`: 401, a 403 other than `sso-required`, an unfollowed
  421, 5xx, and anything that is not a Core problem response, such as a
  transport failure). It ends with a `N granted, N invited, N refused` tally
  (`N failed, N not attempted` after a fatal failure) and exits 1 unless
  everyone was granted or invited. `--json` prints the array of what landed;
  refusals and the tally go to stderr. The role-mismatch refusal is followed by
  a line naming `entire <noun> invite list <ref>` and `entire <noun> invite
  revoke <ref> --id <id>`.

  **`invite list` and `invite revoke`** are one builder over three scopes
  (`invite_scope.go`), as the grant subtrees are. A listing's INVITEE is the
  email address, or for an account-targeted invitation the account's primary
  handle from `inviteeIdentity`, or its `inviteeAccountId` when Core resolved
  no identity. `revoke` takes `--id` (what `invite list` and the `✓ Invited …
  (<id>)` line print) or `--email`, exactly one; an email is matched only
  against open email invitations.

  **The org add has no picker** (it never had one, so hiding `org grant add`
  removed no way to reach one) (`candidates` is nil, which also keeps it at
  two required args): everyone eligible is by definition absent from the only
  list there is. `org grant remove` does have one, because the members to remove
  ARE that list. There is no user search or global account listing in the API —
  the only enumerable people endpoints are `/orgs/{id}/members`,
  `/projects/{id}/members` and `/repos/{id}/grants`, none filterable — so the
  filtering is client-side. Org membership is also the only pool whose entries
  are directly grantable: project and repo rows carry a grantee ULID and no
  provider identity, with no reverse lookup, while a `Membership` carries the
  `provider:handle` that `resolveGranteeProvider` already takes. `remove` uses
  the ULID where a typed-id route exists, since it needs no lookup and survives
  a rename, so a candidate carries a `ref` to act on and a `label` to show, plus
  `byID` saying which route it takes. **A grantee is a provider-qualified handle
  and nothing else** (`ensureGranteeIsHandle`, checked before the target is
  resolved so a grantee that cannot work costs no lookup): a ULID is an internal
  id the interface does not ask anyone to copy, and routing on `byID` rather
  than on the ref's shape is what keeps the typed-id route reachable only by the
  picker, which reads the id off a listing.

  **`--role` is not a cobra-required flag**, because cobra enforces those before
  `RunE` and a role that cannot reach `RunE` cannot be prompted for. The
  guarantee it gave — an omitted role never reaching validation, a lookup, or
  the API — moved into the `RunE`, which settles both non-interactive refusals
  from the command line **before any request**: an unanswerable prompt must not
  cost a lookup.

  **An empty pool exits 0; a missing one does not.** Having nobody to add is not
  a failure — nothing went wrong and, in the common case, the state the user
  wanted already holds, the same reasoning that makes revoking an
  already-revoked grant a success rather than a 404. Selecting nobody in the
  picker is the same and also exits 0. What stays an error is a command that
  cannot run as asked: an account-owned target, which has no membership list
  anywhere, and a non-interactive run with no grantee. Those two spell out the
  `provider:handle` form because the user is stuck without it; the empty-pool
  messages do not, there being nobody left to add. Under `--json` the reason
  moves to stderr and stdout gets the empty array, so a caller parsing stdout is
  never handed a sentence.

  **Only the picker confirms a `remove`, and there is no flag to bypass it.** A
  typed grantee already names exactly who to revoke and is the form a script
  uses, so `<noun> grant remove <ref> github:alice` revokes unprompted whether or
  not a terminal is attached — gating it on terminal *detection* instead made a
  redirected stdin reach a form, read EOF, take the default of "no", and exit 0
  having revoked nothing. What a confirmation is for is the set clicked off a
  list. Gating only that path is also what leaves nothing to bypass: no caller
  who would want `--force` ever meets the prompt. Do not "finish the job" by
  adding a refusal and the flag; that is `delete`'s bargain, and the difference
  is blast radius — a deleted repo is gone, a revoked grant is one command from
  being restored. The prompt comes after the picker so it names what was chosen,
  and covers the whole set at once: a count in the title with the grantees listed
  under it, never a bare number.

  No candidate is auto-picked even when only one is eligible, unlike
  `selectPlacement`, which returns a lone cluster without prompting: this writes
  access.

  **Prompts go where the user can see them**, via `runPromptForm`: stderr when
  that is a terminal, and otherwise the controlling terminal for input *and*
  output, with the cancellation message following the prompt to the same writer.
  Pinning to stdout is wrong because `huh` writes there in accessible mode and
  these commands can be asked for `--json`; pinning to stderr is wrong because
  `... 2>log` then renders an invisible prompt on an apparently hung command.
  `selectPlacement` uses the same helper.

  **The prompt moves; the result does not.** Anything that asks a question or
  qualifies what the question is showing — the form, its cancellation line, the
  truncated-pool caveat — follows the prompt to whatever writer it rendered on.
  Anything that reports what the command DID (`✓ Revoked …`, `✓ Granted …`)
  stays on `cmd.OutOrStdout()`, because it is the command's output and a caller
  redirected it deliberately. A `--json` read piped into a parser is the case
  that settles this: the payload has to stay on stdout, so anything the command
  asks or explains goes to the terminal instead. Do not "fix" results onto the
  terminal.

  **A cancelled context is an interruption, not an answer.** A confirmation
  gate's `(false, nil)` means the user declined, and the caller exits 0 on it,
  so nothing else may borrow that pair: a context cancelled out from under the
  gate comes back as an error wrapping `ctx.Err()`. `main.go` matches
  `errors.Is(err, context.Canceled)` against the signal it recorded and
  re-raises it, which is what gives Ctrl+C its usual quiet 130 (143 for
  SIGTERM) and breaks an enclosing shell loop — swallowing the cancellation
  throws that away and exits 0 having done nothing, silently. Check either side
  of the form, as `plugin_confirm.go` does: `huh` opens the TTY during startup
  regardless of context state, and the far-side check must come before the form
  error is inspected, because `handleFormCancellation` treats `context.Canceled`
  as a clean abort. An abort from *inside* the form (`huh.ErrUserAborted`) is
  the opposite case — that one IS an answer. `confirmControlPlaneDeletion` is
  the outlier here and carries the same bug for `delete`.

  A caveat that belongs to a form goes IN the form — for the pool note, in the
  field's `Title`. `huh`'s accessible mode renders a field's title and options
  and nothing else, so a `Description` is silently dropped for exactly the
  readers who cannot see the styled version.

  **A pool is bounded; a filter is not.** A listing that IS a pool
  (`boundedList` at `coreListFetchBudget`) is read in full before a single row
  can be shown, so an unbounded walk would cost one round trip per page on a
  large org — and a truncated pool is disclosed on stderr by `reportPartialPool`
  along with the way past it. The grant rows *subtracted* from the add pool stay
  unbounded: a partial filter would offer someone the target they already hold.
  The grantee multi-select is `Filterable`, the pool being a whole org's
  membership.

  **A bounded walk cannot make a statement about the whole thing.** `listWindow`
  carries how many rows were READ (never how many survived filtering, which was
  never "the first" anything) and whether more remain, and the empty-pool
  branches consult it *before* they speak. "Every member of the org already has
  a grant on it" and "has no grants that can be revoked here" are claims about
  an org and a target; on a truncated walk neither is known, so both become an
  error naming the explicit `provider:handle` form instead — the one empty pool
  that is not a clean success, because the state the user wanted was never
  looked for past the budget.

  **The least-privileged role is named, not indexed.** `grantTarget.leastRole`
  feeds `grantPickerTarget.least`, which is what an unanswered role row starts on
  and what a refusal's example suggests. Help order runs in opposite directions —
  reader/writer/admin is least-first, owner/admin/member last — so `roles[0]` is
  right for two targets and backwards for the third.

Forge tokens (`gh`, `et`) are the path segments of an `entire://` URL, and
`gitremote.pathForges` owns the *set* — `IsForgePathToken` answers "is this a
forge token", `ForgePathLabels` gives the placeholder spelling of the segments
after it (`<owner>/<repo>` vs `<project>/<repo>`) so messages read correctly for
both. The token strings are still spelled in a dozen call sites; only the set
lives in one place. It is deliberately **not** `hostToForge`, which maps an
*upstream* git host to its id: a native repo has no upstream host, so `et` is
absent there, and conflating the two made `entire://et/<project>/<repo>` dial a
cluster named `et` while `entire://gh/...` got an actionable message.
`CanonicalHost` still reads `forgeToHost`, so a native remote falls back to its
cluster host rather than inventing a forge host. The legacy `/git/` prefix is
excluded because `repo clone` cannot act on such a ref.

**Being a forge token says nothing about which route accepts it** — the name
says syntax on purpose. Repository Changes are addressed by the resolved
processing-placement ID for **both** GitHub and native repositories:
`api.RepoChangesPath` builds `/api/v1/repos/{repo_id}/changes` and rejects a
missing ID, never falling back to a forge/name route. Resolution covers both
explicit `--repo` references and the origin remote. Project Trail APIs and
browser URLs keep their separate routing conventions.

Experimental commands (gated by the build version as described above — visible
and grouped under "Experimental commands:" in developer/nightly builds, hidden
in stable releases, always runnable): `tokens`, `import`, `review`,
`blame`, and `why`.
`tokens` is also advertised through `entire labs`.

Top-level lifecycle and standalone commands: `enable`, `disable`, `status`,
`login`, `logout`, `clean`, `version`, `dispatch`, `activity`, `help`,
`configure`, `agent-help`, `api`, `search`. `search` is the canonical
spelling (visible in every build, grouped with Sessions & Checkpoints);
`checkpoint search` stays a working alias of the same command.

`api` is an authenticated passthrough to Entire's HTTP APIs (gh-style): it
attaches the right bearer and dials the right host so callers don't plumb auth
themselves. `--to core` (default) hits the control plane; `--to cell` hits an
entire-api cell. `--jurisdiction <slug>` (e.g. `us`, `eu`) targets a specific
jurisdiction's cell instead of the caller's home cell and implies `--to cell`
(cell routing lives in `auth.NewEntireAPICellClient` via `auth.CellTarget`;
the login JWT is the bearer). **The cell path acts as the same login
`--to core` does** — `ENTIRE_TOKEN` when set, else the selected context: with no
`ENTIRE_API_BASE_URL`, the cell `apiUrl` is read from the cluster catalog of
that login's core, so a staging login lands on a staging cell and a local-dev
login on the cell its local core advertises (never on the core itself); only an
explicit `ENTIRE_API_BASE_URL` switches to discovering a login against that
named data host (`auth.resolveCellClientSubject` has the history, COR-1634). A
`-j` slug the environment has no cell for fails naming the core consulted and
the jurisdictions it does serve. **The data API follows the acting login the
same way** (`auth.ResolveDataAPI`): `ENTIRE_TOKEN` when set (verbatim, to its
`aud`'s site), else the selected login — its JWT as the bearer and its login
server's site as the host (`us.auth.partial.to` → `https://partial.to`; a
loopback dev core has no site and needs `ENTIRE_API_BASE_URL`), so `entire
enable`, `search`, `dispatch`, `recap` and the printed trail links all land in
the login's own environment; only `ENTIRE_API_BASE_URL` switches to discovering
a saved login against a named host (an env token is sent to it verbatim), and
even then the sole eligible saved login is *named*, never used unasked —
auto-selection is a cluster rule (git remotes and the cluster-addressed
`repo mirror` commands, where the cluster pins the host), which is why
`clusterdiscovery.loginTargets.autoSelect` is set only by
`ResolveContextForCluster`. Whenever several logins are saved, every command
that acts as one says which on stderr (`Using context 'x'.`,
`auth.AnnounceContext` via `auth.ActingContext`, once per process;
`git-remote-entire` keeps its own auto-select notice) — but not when the user
named the identity with `--context`/`$ENTIRE_CONTEXT`. Resolve with
`auth.ActiveContext` instead when the login is only being described rather than
acted as, and call `auth.SilenceContextNotice` when a command must stay quiet
for its whole run (`entire agent-help` does). `activity`/`recap` fall back from
the cell to the data API freely, since both apply that precedence.
`{owner}`/`{repo}`/`{repo_id}` in the path are filled
from the current repo's origin remote. It is an escape hatch, so it is absent
from `agent-help`'s curated listing but stays in `entire help` and agent-help's
footer — an agent that needs raw access must find it rather than hand-roll curl
with a token.

`agent-help` renders machine-readable, agent-facing usage live from the Cobra
command tree (so it always matches the installed binary): bare prints a curated
"when to use entire" map; `agent-help <command>` drills into one command's
current flags; `--json` emits structured output. Bare text also names the
installed plugins that declare agent guidance (`entire agent-help <plugin>`
runs a plugin's own; see
[external commands](../architecture/external-commands.md#agent-help)). It is the single source of
truth the first-turn context injection and the `--agent-help-skill` skill point
agents at, instead of enumerating a surface that goes stale.

When trails are enabled, the first-turn injection introduces a trail as
project-level intent across repositories and branches. It asks agents to inspect
the current branch's trail, reuse intent where appropriate, and keep the trail's
intent current. Command details come from `entire agent-help trail`; the
injection retains auto-detected repository context without listing unrelated
checkpoint or setup workflows.

#### Where agent-facing text goes

| What you have | Where it goes |
| --- | --- |
| A new command | `agentHelpClassification` in `agent_help_cmd.go` — one entry, keyed by command path, carrying `audience` and `listed` |
| "When to use this at all" advice for agents | `agentHelpGuidance` — **never** cobra `Short`/`Long` |
| A fact humans need too (e.g. "this output is not stable") | cobra `Long`. Human help is a reference, not a lecture: whoever typed `--help` already chose the command |
| A per-task command recommendation | `agent-help`, which is pulled on demand. The first-turn injection stays focused on the project-trail workflow below |

**Flag it; don't decide it.** Whether a command is `listed`, and whether it is
read-only / task-driven / user-owned, are product judgment calls — they change
what agents do unprompted in every user's repo. Take the safe default
(unlisted, user-owned), then say in the PR what you picked and why so a human
can move it. Never quietly promote a command into the listing or into
read-only.

CI enforces the mechanical parts, so trust these rather than re-deriving them:
every advertised top-level command and every child of a listed group is
classified; a read-only group contains no writing subcommand; guidance text
never appears in a command's `Short`/`Long`.

Hidden commands opt into being advertised here by setting
`Annotations[agentHelpAnnotation] = "true"` (e.g. `why`). Because `agent-help`
renders live and lists non-hidden commands, the experimental commands appear in
`agent-help` in developer/nightly builds and are absent in stable releases — the
advertised surface is build-dependent, matching what `entire help` shows.
No-channel agents (Cursor, Copilot CLI, Factory Droid — no
context-injection channel and no agent-help skill template) reach it without an
active push. All of them can discover it passively: it is visible in `entire
help`, the `entire status` footer points at it, and `entire status --json`
exposes it as the `agent_help` field. On top of that, Factory AI Droid (which is
banner-only) gets the pointer appended to its SessionStart hook banner.
Enabling a no-channel agent with `--agent-help-skill` reports the skill
unsupported and points the agent at this passive path instead.

Cobra-native aliases (no hint): `sessions` → `session`, `cp`/`checkpoints` →
`checkpoint`.

Hidden infrastructure commands: `hooks`,
`curl-bash-post-install`, `__send_analytics`, `__sweep_sessions`.

Diagnostic subcommands live alongside `doctor.go` as `doctor_logs.go` and
`doctor_bundle.go`. Group roots and noun-group children live in files
named `<noun>_group.go` and `<noun>_<verb>.go` respectively.

A group root must fail on an unknown subcommand instead of printing help and exiting 0, so a typo in a script or an agent's tool call does not look like success. Return a help-only group through `requireSubcommand` (in `root.go`); a group with its own `RunE` sets `Args: cobra.NoArgs`. Giving a group a `RunE` makes cobra run the persistent hooks before it, so `requireSubcommand` annotates the group and the root's hooks skip a bare help-only group (`isBareHelpOnlyGroup`): its help stays free of the config and `.entire` checks, telemetry and the version check. A group whose verbs need a git repository uses `requireWorktreeBelow` for its `PersistentPreRunE`, so the bare group still prints its help outside a repository. `TestCommandGroupsRejectUnknownSubcommands` walks the command trees and checks every group; the hidden `entire hooks <agent>` groups stay lenient on purpose, so hook configs written by a newer binary don't break an older one.

### Codex Cloud capture in status

In a configured checkout, `entire status` and `entire status --json` report
Codex Cloud capture evidence when both `CODEX_CAAS_SESSION_ID` and
`CODEX_ENVIRONMENT_ID` are nonempty. These are observed environment hints.
A nested CLI can inherit them. They never enable recording, trust hooks,
authorize a push, or alter the checkpoint backend.

The optional JSON object `codex_cloud` has a `state` and a human-readable
`message`. Use the state for automation. The
[caller resolution rules](caller-session-resolution.md) still apply.

- `unidentified` means no unique Codex caller. Never attribute another
  worktree's recent session to this caller. `unobserved` means the identified
  caller has no matching Codex record. Check the profile used by the running
  host and review `/hooks` where available. A hosted coordinator may not
  dispatch plugin commands, even when a shell in its workspace lists them.
- `disabled`, `unavailable`, `worktree_mismatch`, `profile_mismatch`,
  `ended`, `stale`, `degraded`, and `no_turn` explain why the record cannot
  establish current capture. See `codex_hooks` for separate trust and
  discovery diagnostics.
- `active` reports a recorded turn start. `recorded` reports previously
  completed turns. Neither proves that every event reached Entire.

To probe a fresh hosted task, enable only a disposable checkout with consent,
review the hooks in the host, and submit a synthetic prompt. Compare
`entire session current --json` before and after a turn. Expect an identified
caller, the same session ID, and one additional completed turn. Repeat after
resume. Check the session record after exit from an independent process.
Record which of SessionStart, UserPromptSubmit, PostToolUse, Stop, SessionEnd,
SubagentStart and SubagentStop the host actually emitted. Mark events without
evidence unverified. A nested CLI run only verifies that CLI.

For delivery, use a private sandbox with a synthetic transcript. Commit a
sample file and check the Entire-Checkpoint trailer. Review the checkpoint
before an authorized push. Honor manual push settings. Check
`unpushed_checkpoints` before discarding the workspace. This local estimate
cannot prove remote delivery. From a fresh clone configured with the same
backend and remote, run `entire checkpoint explain --checkpoint <full-id>`
and verify the session ID and synthetic prompt. Record any proxy rejection
separately from hook delivery.

### `--web` on view and show commands

A `view` / `show` command that has a page in the Entire web app takes
`--web` / `-w`, as `gh repo view --web` does. The helper lives in
`cmd/entire/cli/web_open.go`:

- `addWebFlag(cmd)` registers the flag. Call it after `addJSONFlag`: when the
  command has `--json`, the two are marked mutually exclusive.
- `webRequested(cmd)` reads it, mirroring `jsonRequested`.
- `openInWeb(cmd, url)` prints the URL on its own line to stdout, then opens
  the browser. A browser that cannot be launched is a stderr note and exit 0,
  since the URL was delivered; an empty URL is an error. When an agent runs
  the command (`review.DetectAgentSession`), only the URL is printed, with a
  stderr note saying the browser was skipped for the agent session: the
  browser is opened only for a person. Tests that expect an open use
  `stubWebOpenURL`, which clears the agent-caller environment.
  Before printing or opening anything it requires valid UTF-8 with only
  printable runes (no control or bidi-control runes) and an http(s) URL on the
  `auth.WebBaseURL()` origin, both sides compared through
  `api.NormalizeOriginURL`, so a server-supplied link cannot reach the terminal
  or the browser unchecked. The base is validated as an http(s) origin first;
  `ENTIRE_WEB_BASE_URL` is the way to point the CLI at another web origin.
  One exception covers local dev, where the API and the web app run on
  different ports: when the origin is a loopback data host used as-is (no
  `ENTIRE_WEB_BASE_URL`), a loopback URL of the same scheme on any port is
  accepted. A self-hosted setup with separate API and web hosts still needs
  `ENTIRE_WEB_BASE_URL`. The query is kept as the server wrote it, so the page
  opened is the page linked; only a raw space is percent-encoded. An opener
  failure is logged at debug level without the URL.

Build the URL from `auth.WebBaseURL()` with path-escaped segments, and prefer
resolving it without an API call when the reference already names the page.
When the server supplies a URL, open that and fall back to the built one only
for servers that omit it, as `trailDisplayURL` does for `trail show`. Extend a
server URL by parsing it (`url.JoinPath`), never by string concatenation, as
`projectTrailChangeURL` does.

Only add `--web` where the resource itself has a page, or a query parameter
that selects it. A command whose resource lives inside another page does not
take the flag: `trail finding show` and `trail comment show` have none, since
it could only open the trail's page.
Tests stub the package-level `webOpenURL` seam and so must not be parallel.
`--web` is for people: do not add it to `agentHelpGuidance`.

### Error Handling

The CLI uses a specific pattern for error output to avoid duplication between Cobra and main.go.

**How it works:**

- `root.go` sets `SilenceErrors: true` globally - Cobra never prints errors
- `main.go` prints errors to stderr, unless the error is a `SilentError`
- Commands return `NewSilentError(err)` when they've already printed a custom message

**When to use `SilentError`:**
Use `NewSilentError()` when you want to print a custom, user-friendly error message instead of the raw error:

```go
// In a command's RunE function:
if _, err := paths.WorktreeRoot(); err != nil {
    cmd.SilenceUsage = true  // Don't show usage for prerequisite errors
    fmt.Fprintln(cmd.ErrOrStderr(), "Not a git repository. Please run 'entire enable' from within a git repository.")
    return NewSilentError(errors.New("not a git repository"))
}
```

**When NOT to use `SilentError`:**
For normal errors where the default error message is sufficient, return the error directly. main.go will print it:

```go
// Normal error - main.go will print "unknown strategy: foo"
return fmt.Errorf("unknown strategy: %s", name)
```

**Key files:**

- `errors.go` - Defines `SilentError` type and `NewSilentError()` constructor
- `root.go` - Sets `SilenceErrors: true` on root command
- `main.go` - Checks for `SilentError` before printing

### `entire review` Command

`entire review` runs a configured review profile. Keep documentation brief and user-facing.

See [Review Command](../architecture/review-command.md) for usage, minimal profile config, and key files.

### Agent-Safe CLI Fallbacks

When building CLI features, do not make useful output available only through a
TUI, picker, wizard, terminal selection menu, confirmation dialog, or stdin
question. Agents must be able to complete the same read-only workflow from a
non-interactive terminal.

Plain text output is acceptable when it contains the full information needed for
the workflow. JSON is preferred for structured data, following existing patterns
such as `--json` on `status`, `agent-help`, `sessions`, `search`, and trail
finding commands. Long human-readable output may use a pager in TTY mode, but
must provide a bypass like the existing `--no-pager` pattern on `explain`.

For interactive browsing flows, provide one of these non-interactive shapes:

- a list command that prints stable identifiers, plus a show/detail command that
  accepts an identifier
- a flag or positional argument that selects the item directly
- a complete text or JSON fallback when stdout is not a terminal, like existing
  static/text fallbacks for TUI-backed commands

When reviewing CLI changes, inspect terminal-gated paths such as
`IsTerminalWriter`, `CanPromptInteractively`, Bubble Tea, `huh`, direct stdin
reads, terminal selection menus, confirmation dialogs, and wizard flows. Flag
the change if a non-interactive agent can only see a menu, preview, truncated
summary, or cannot select the item whose details matter.

Tests for interactive CLI features should cover the non-interactive path. See
[Spawning subprocesses in tests](testing.md#spawning-subprocesses-in-tests-tty-detection)
for the `execx.NonInteractive` pattern when testing a real `entire` command.

Existing good patterns:

- `entire review --findings`-style listings print a complete plain-text list and
  include a `view: ...` hint naming the detail command.
- `entire repo clone /gh/...` prompts only when several clusters are possible;
  without a TTY it asks for `--cluster`.
- `entire explain --no-pager` is the local pattern for avoiding pager-only long
  text output.
- `entire status --json`, `entire agent-help --json`, `entire sessions list --json`,
  and trail finding commands show the local `--json` convention.

Do not require JSON everywhere. Human-readable text is fine if it contains the
complete information an agent needs. The failure mode is requiring an
interactive terminal to select something or reveal details.

## Accessibility

The CLI supports an accessibility mode for users who rely on screen readers. This mode uses simpler text prompts instead of interactive TUI elements.

### Environment Variable

- `ACCESSIBLE=1` (or any non-empty value) enables accessibility mode
- Users can set this in their shell profile (`.bashrc`, `.zshrc`) for persistent use

### Implementation Guidelines

When adding new interactive forms or prompts using `huh`:

**In the `cli` package:**
Use `NewAccessibleForm()` instead of `huh.NewForm()`:

```go
// Good - respects ACCESSIBLE env var
form := NewAccessibleForm(
    huh.NewGroup(
        huh.NewSelect[string]().
            Title("Choose an option").
            Options(...).
            Value(&choice),
    ),
)

// Bad - ignores accessibility setting
form := huh.NewForm(...)
```

**Outside the `cli` package (including `strategy`):**
Use `uiform.New(...)` from `cmd/entire/cli/uiform`. It applies the standard theme
and accessibility mode centrally; `NewAccessibleForm` is the CLI wrapper around
it. Wrap confirmations and other fields in a form, and do not duplicate the
`IsAccessibleMode` / `WithAccessible` wiring at call sites.

### Key Points

- Always use the accessibility helpers for any `huh` forms/prompts
- Test new interactive features with `ACCESSIBLE=1` to ensure they work
- The accessible mode is documented in `--help` output

### Product changelog

`entire changelog` lists product announcements and CLI releases without login or
repository setup. `changelog search` searches their full text; `--only-cli` limits
either command to CLI releases. See [Product changelog](../changelog-command.md).
