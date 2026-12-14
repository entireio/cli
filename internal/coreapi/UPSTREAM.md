# Upstream Core API fixes

This client carries workarounds for bugs/gaps in the control-plane
OpenAPI document and its surface. Each item below should be fixed at the
source (the control-plane service's spec generation / route design);
doing so lets us delete the corresponding workaround here and regenerate
a cleaner client. This file is the running checklist.

When an item is fixed upstream, remove its workaround (cited by file) and
delete the entry.

## 1. Operations enumerate every error status with no shared `default`

**Symptom:** each operation declares its real success code (good — 201
for creates, 200 for reads, 204 for deletes) but then lists every error
status separately (`400`, `401`, `403`, `422`, `500`, …) with no
`default` response. ogen turns that into a per-operation sum-type result,
forcing a type switch at every call site instead of the ergonomic
`(*T, error)`.

**Fix upstream:** emit a single `default` error response (every error
already references the same `ErrorModel`, so a `default` is lossless).
ogen then generates "convenient errors" — `(*T, error)` with non-2xx as a
typed `*ErrorModelStatusCode` — straight from the spec.

**Workaround:** `spec/normalize.go` (`foldErrorResponses`) folds each
operation's explicit 4xx/5xx into one `default`, keeping the real success
code untouched. This is the one transform that is a deliberate
ergonomics choice rather than a pure bug workaround; a shared `default`
upstream retires it.

## 2. Display-only read enums hard-fail on unknown values

**Symptom:** read-model string fields the CLI only displays (`Repo.state`,
`Repo.visibility`, `Repo.objectFormat`) are declared as `enum`. ogen turns
each into a named type with a strict `Validate()` that the response decoder
calls unconditionally, so the day the server adds a new value (a new repo
lifecycle state, say) the whole `repo list` / `repo view` request fails to
decode — even though the client never branches on the value.

**Fix upstream:** model client-display fields that may grow new values as
plain strings (drop `enum`), or have ogen treat them as open enums. Enums
the *client sends* (request bodies like `SetRepoVisibilityInputBody`) should
stay strict.

`Membership.role`/`status` and `Invitation.role`/`status` are the same shape:
`entire org grant list` displays memberships. `entire org invite list`
displays invitations, and the generated `ListOrgInvitations` client decodes
them. A new role or lifecycle state must display rather than fail either
listing.

**Workaround:** `spec/normalize.go` (`loosenReadModelEnums`, allowlist
`readModelEnumFields`) deletes the `enum` constraint from those response
read-model fields, so ogen emits plain strings with no `Validate()` and
unknown values pass through for display. Only response read models are
loosened; request-body enums stay strict — `CreateOrgInvitationInputBody.role`
keeps its enum for outgoing requests. Locked in
by `TestListProjectRepos_UnknownEnumValuesPassThrough`,
`TestListOrgInvitations_UnknownEnumValuesPassThrough` and
`TestListOrgMembers_UnknownEnumValuesPassThrough` in `client_test.go`.

The detach result is the same shape: `entire repo mirror detach` displays each
`DetachPrecondition.precondition` slug, and `DetachRepoResult.status` and
`RepoDetachState.status`, and the server documents both the
precondition list and the status set as growing. The CLI no longer reads
`DetachAccessEntry`, but its `source` and `subjectType` stay loosened while
core still sends `access`: a new value would otherwise fail the whole result.
Locked in by
`TestDetachRepo_UnknownEnumValuesPassThrough` and
`TestGetRepoDetach_UnknownStatusPassesThrough`.
Retire the allowlist entries as upstream loosens the corresponding fields.

## 2b. New read-model fields ship as `required`

**Symptom:** `capabilities` on `Org`, `Project` and `Repo`, `Repo.provider`,
`org`/`provider` on `RepoIndexEntry`, and `ListReposOutputBody.candidatesIncomplete`
were added as `required`. ogen's
decoder then fails the whole response when a field is absent, so a core that
predates the field, or a mixed-version roll, breaks every list, get and
repo-routing call in a client that does not depend on any of them.

The create responses (`CreatedOrg`, `CreatedProject`, `CreatedRepo`) repeat the
shape of their read models and so repeat the problem.

**Fix upstream:** add read-model fields as optional until every deployment
sends them, then tighten.

**Workaround:** `spec/normalize.go` (`loosenReadModelRequired`, allowlist
`readModelOptionalFields`) drops the listed fields from `required`. The new
`provider` and `RepoIndexEntry.permission` enums are also in
`readModelEnumFields`, since the CLI displays them or tests for the values it
knows and treats everything else as unknown (`repo protection list` tests
`Repo.provider` for `"github"` and `"entire"` separately, with a third
rendering for anything else — an absent or unrecognized provider must not
fall into either known value's branch). Remove an entry when the CLI needs
the field to be *present* to be correct — reading it through its `Opt`
accessor with a safe default is not that.

Locked in by `TestListRepos_UnsentRequiredReadFieldsDecode` and
`TestListOrgsAndProjects_UnsentCapabilitiesDecode` in `client_test.go`.
`RepoIndexEntry` gets the dedicated test because `ListRepos` is the widest
consumer: the consolidated index is what `resolveRepoCellPlacement` routes with
and what `search`, `repo mirror` and the dispatch wizard page through, so a
decode failure there takes out cell routing and search together rather than
one command.

`DetachRepoResult.access` is on the same list for the opposite reason: core
drops the field, and the CLI no longer reads it. Locked in by
`TestDetachRepo_UnsentAccessDecodes`.

## 2c. Nullable objects are typed as the object alone

**Symptom:** `ResourcePerson.directGrant` is a `$ref` to
`ResourcePersonDirectGrant`, but the server sends `"directGrant": null` for
everyone without a direct grant, which is every GitHub-synced collaborator.
ogen's decoder then rejects the whole `GET /repos/{repoId}/people` (and
`/projects/{projectId}/people`) response.

**Fix upstream:** declare the field nullable (`anyOf: [$ref, {type: null}]`),
or omit it instead of sending null.

**Workaround:** `spec/normalize.go` (`allowReadModelNulls`, allowlist
`readModelNullableFields`) rewrites the listed `$ref` fields into that
`anyOf`, so ogen generates a `Nil…` wrapper. Locked in by
`TestListRepoPeople_NullDirectGrantDecodes`.

## 3. Every operation advertises the interactive login schemes

**Symptom:** the spec lists four security alternatives on every operation
(`oauth2`, `oidc`, `bearerAuth`, `sessionAuth`). `oauth2` and `oidc`
describe how a browser or device obtains a token; a client that already
holds a bearer never drives them. ogen has no generator for `openIdConnect`
and aborts on it, so the spec cannot be consumed as published.

**Fix upstream:** advertise `oauth2`/`oidc` in `components.securitySchemes`
for documentation, but list only `bearerAuth` and `sessionAuth` as the
per-operation requirements, since those are what a request actually carries.

**Workaround:** `spec/normalize.go` (`dropInteractiveSecurity`,
`interactiveSecuritySchemes`) removes the two schemes from the components
and from every security list, so the generated `SecuritySource` keeps the
`BearerAuth` and `SessionAuth` methods the client implements.

The transform refuses to *empty* a security list that had entries. An empty
operation-level `security` means "no authentication required" in OpenAPI, so
filtering an oauth2-only operation down to nothing would silently generate a
client that stops sending the bearer to it. Nothing in today's spec has that
shape; a device-code or authorize endpoint added upstream would, and it is
the only failure mode here that would not announce itself (a requirement
mixing `oauth2` with `bearerAuth` survives whole and makes ogen abort at
generate time on the now-dangling scheme).

## 4. Hand-spliced ahead of a full refresh: ENT-3417 sync block and resync

**Symptom:** the control plane has moved well past the vendored spec (new
security schemes, dozens of new operations), and a full `curl` refresh no
longer compiles without unrelated client work. `core.openapi.json` carries
the ENT-3417 contract spliced in from the live spec: `MirrorSyncBlock`,
`Mirror.syncBlock`, and `POST /mirrors/resync` with its two bodies.

**Fix upstream:** nothing — the pieces are verbatim from the published spec.
The next full refresh carries them on its own, and this entry goes.

`PUT /repos/{repoId}/default-branch` (`setDefaultBranch`) and its two bodies
(`SetDefaultBranchInputBody`, `SetDefaultBranchOutputBody`) are spliced the
same way, verbatim from the published spec (entiredb#5136).

`GET /project-resolver/{forge_prefix}/{project}` (`resolveProject`) replaces
`GET /projects/resolve/{host}/{project}`, verbatim from the published spec
except that its `automationToken` security alternative is dropped: the vendored
spec does not define that scheme yet, and ogen aborts on a dangling one. Core
still serves the old path.

`CreateServiceAccountInputBody`, `ServiceAccount`, `ServiceAccountWithGrants`
and `GET /service-accounts` are spliced verbatim from the published spec. They
carry `project_id`: service accounts belong to a project, and `orgId` is
deprecated and optional.

`OIDCProvider` (`name`, `label`, `docs_url`, `self_serve`, `attributes`) and
`OIDCProviderAttribute` are written by hand from `api/corev1/identity.go`
(https://entire.com/gh/entirehq/-/trails/23562, entiredb#5327). That change is
merged and prod US serves these fields. Every new field is optional, so a core
that predates them still decodes. Replace both schemas with the published ones
at the next spec refresh.

`MeGlobal.kind`, `MeGlobal.service_account`, the `MeServiceAccount` schema and
the `MeGlobal.homeJurisdiction` description are written by hand from
`api/corev1/identity.go` (https://entire.com/gh/entirehq/-/trails/27060,
entiredb#6042). That change is merged; prod US does not serve the fields yet.
`kind` is in `readModelEnumFields` and `readModelOptionalFields`: `auth status`
reports it verbatim and omits `account_type` without it, so a core that
predates it still decodes. Replace the fragment with the published one at the
next spec refresh.

`CreateProjectInputBody.cell` is spliced from the entiredb change in
https://entire.com/gh/entirehq/-/trails/23479. A core without it ignores the
field and assigns the default cell, so `project create` prints the cell the
server chose.

The three add operations, `POST /orgs/{orgId}/members` (`addOrgMember`),
`POST /projects/{projectId}/grants` (`grantProjectAccess`) and
`POST /repos/{repoId}/grants` (`grantRepoAccess`), are spliced *ahead* of the
deployed spec from the ENT-2652 branch of entiredb#5546 at
`77278396ace5e41f97e8955d21fcbc39ca63850d`: the whole `post`
operation of each, the `allow_invitation` property of `AddOrgMemberInputBody`
and `GrantAccessBody`, and the new `AccountInvited` schema (the 202 body). The
421 responses reference `JurisdictionRedirectError`, which the deployed spec
already has, so it is copied verbatim. Every piece is the branch's generated
`/api/v1/openapi.json`, not hand-written. Core answers the old 201 to a request
that carries `allow_invitation`, so the client works on either side of the
deploy. Once entiredb#5546 ships, a normal refresh reproduces these parts; drop
this paragraph then.

`GET /projects/{projectId}/invitations` (`listProjectInvitations`),
`DELETE /projects/{projectId}/invitations/{id}` (`revokeProjectInvitation`),
`GET /repos/{repoId}/invitations` (`listRepoInvitations`) and
`DELETE /repos/{repoId}/invitations/{id}` (`revokeRepoInvitation`), with
`ListResourceInvitationsOutputBody` and `ResourceInvitation`, are spliced
verbatim from the published spec for `project invite` and `repo invite`. So is
its `Invitation`, which makes `email` optional and adds `inviteeAccountId` and
`inviteeIdentity`: Core lists account-targeted invitations with no email, and
the older schema required one, so `org invite list` failed to decode them. The
create operations on those two paths are not spliced; the CLI does not call
them. A normal refresh carries all of it.

The eight team operations under `/orgs/{orgId}/teams` (`createTeam`,
`listTeams`, `getTeam`, `updateTeam`, `deleteTeam`, `listTeamMembers`,
`addTeamMember`, `removeTeamMember`), their schemas (`Team`, `TeamMember`,
`ListTeamsOutputBody`, `ListTeamMembersOutputBody`, `CreateTeamInputBody`,
`UpdateTeamInputBody`) and `GrantAccessBody` (the `team` grantee type and
`team_id`) are spliced verbatim from the published spec for `org team` and
`team:<name>` grantees. `TeamMember.status` is in `readModelEnumFields`. A
normal refresh carries all of it.

The legacy Buildkite routes are spliced *out* the same way. Core no longer
serves them (entiredb#4868, #4982). The splice removes the seven
`/orgs/{orgId}/ci/buildkite/...` operations and
`POST /repos/{repoId}/ci-webhooks` (`createRepoCIWebhook`). It also removes the
schemas that only those operations referenced. The CLI never called them.

**Workaround:** none in `normalize.go` beyond the `ResyncMirrorOutputBody.status`
enum loosening. entiredb#4961 is on main and in prod, so any refresh from a
current core keeps the three schemas and the route.

<!-- Resolved upstream and removed:
  - Nullable arrays (`"type": ["array","null"]`) — entiredb now emits
    non-nullable arrays (`"type": "array"`, absent ⇒ `[]`), so the
    `collapseTypeUnions` transform is gone.
  - by-mirror lookup vs mirrorId delete — entiredb ENT-741 replaced the
    two-call lookup→delete with a single delete-by-coords route
    (`DELETE /mirrors?provider&owner&repo&clusterHost`); `mirror remove`
    now calls it directly and surfaces the new 404/403/503 contract. -->
