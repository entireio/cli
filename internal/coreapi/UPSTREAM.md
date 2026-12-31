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
precondition list and the status set as growing. Locked in by
`TestDetachRepo_UnknownEnumValuesPassThrough` and
`TestGetRepoDetach_UnknownStatusPassesThrough`.
The `provider` fields and `RepoIndexEntry.permission` are loosened the same
way. `repo protection list` treats any provider other than `github` and
`entire` as unknown. `TestListRepos_UnknownPermissionPassesThrough` locks in
`permission`.
Retire the allowlist entries as upstream loosens the corresponding fields.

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

## 4. Core lists `totalCount` beside `total_count`

**Symptom:** `ListOrgPeopleOutputBody` and `ResourcePeopleOutputBody` carry
both `total_count` and its deprecated alias `totalCount`. ogen maps both to the
Go field `TotalCount` and aborts on the conflict.

**Fix upstream:** none. Core keeps the alias until its 14 June 2027 sunset.

**Workaround:** `spec/normalize.go` (`dropLegacyTotalCount`) drops `totalCount`
from every schema that also has `total_count`. Delete the transform after the
sunset.

## 5. Plugin-only operations and security schemes

**Symptom:** the spec lists operations that accept only `pluginToken`,
`pluginUserToken` or `automationToken`. The CLI never holds those tokens, and
the generated `SecuritySource` would need a method for each.

**Fix upstream:** none needed. These are not CLI endpoints.

**Workaround:** `spec/normalize.go` (`dropPluginOperations`) removes those
operations and the three schemes.

<!-- Resolved upstream and removed:
  - Nullable arrays (`"type": ["array","null"]`) — entiredb now emits
    non-nullable arrays (`"type": "array"`, absent ⇒ `[]`), so the
    `collapseTypeUnions` transform is gone.
  - by-mirror lookup vs mirrorId delete — entiredb ENT-741 replaced the
    two-call lookup→delete with a single delete-by-coords route
    (`DELETE /mirrors?provider&owner&repo&clusterHost`); `mirror remove`
    now calls it directly and surfaces the new 404/403/503 contract. -->
