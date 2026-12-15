package strategy

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/remote"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// Origins for hintRepo, one per ownership verdict against acme/checkpoints.
const (
	ownedOrigin      = "git@github.com:acme/main-repo.git"
	forkOrigin       = "git@github.com:alice/main-repo.git"
	unprovableOrigin = "git@git.internal:main-repo.git" // single segment: no owner
)

// hintRepo builds a repo whose committed settings name a checkpoint_remote,
// with origin supplied by the caller: a matching owner is a store this
// developer owns, a differing one is a fork, and no owner at all is unprovable.
func hintRepo(t *testing.T, originURL string) string {
	t.Helper()
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.WriteFile(t, dir, "f.txt", "init")
	testutil.GitAdd(t, dir, "f.txt")
	testutil.GitCommit(t, dir, "init")
	testutil.RunGit(t, dir, "remote", "add", "origin", originURL)

	entireDir := filepath.Join(dir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "acme/checkpoints"}}}`),
		0o644,
	))
	// Seed the local v1 branch so the adopted case does not dial github.com to
	// fetch a metadata branch it has never seen.
	testutil.RunGit(t, dir, "branch", paths.MetadataBranchName)
	return dir
}

// captureHintStderr redirects the writer the pre-push hints print to.
func captureHintStderr(t *testing.T) *bytes.Buffer {
	t.Helper()
	old := stderrWriter
	var buf bytes.Buffer
	stderrWriter = &buf
	t.Cleanup(func() { stderrWriter = old })
	return &buf
}

// TestPrePushNamesTheCommandThatClaimsAnIgnoredCheckpointRemote is the point of
// the warning: before it, the ownership rejection reached the user only as a
// Warn in .entire/logs, and the visible symptom — checkpoints landing in the
// code repository — looks like a working setup. Unprovable ownership is the
// case only a human can settle, so it is the one pre-push speaks for.
//
// Not parallel: t.Chdir.
func TestPrePushNamesTheCommandThatClaimsAnIgnoredCheckpointRemote(t *testing.T) {
	dir := hintRepo(t, unprovableOrigin)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	out := captureHintStderr(t)

	ctx := context.Background()
	ps := resolvePushSettings(ctx, "origin")
	require.False(t, ps.hasCheckpointURL(), "fixture must be the rejected case")
	warnIgnoredCheckpointRemote(ctx, ps)

	got := out.String()
	assert.Contains(t, got, "acme/checkpoints", "the store the user configured is named")
	assert.Contains(t, got, `"origin"`, "so is the store their checkpoints are actually going to")
	assert.Contains(t, got, "entire enable --local --checkpoint-remote github:acme/checkpoints",
		"the remedy is a command to run, not a file to go and edit")
}

// TestPrePushStripsTerminalEscapesFromTheCheckpointRemote: the repo comes from
// the committed settings file, so it must not be able to drive the terminal.
// settings.ValidCheckpointRepo rejects such a value, so pre-push reports it
// through the malformed-setting warning, which must strip the escapes too.
//
// Not parallel: t.Chdir.
func TestPrePushStripsTerminalEscapesFromTheCheckpointRemote(t *testing.T) {
	dir := hintRepo(t, unprovableOrigin)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, ".entire", "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "acme/store\u001b[2J\u001b]0;pwned\u0007"}}}`),
		0o644,
	))
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	out := captureHintStderr(t)

	ctx := context.Background()
	warnIgnoredCheckpointRemote(ctx, resolvePushSettings(ctx, "origin"))

	got := out.String()
	assert.Contains(t, got, "checkpoint_remote setting is ignored")
	assert.Contains(t, got, "acme/store")
	assert.NotContains(t, got, "\x1b")
	assert.NotContains(t, got, "\a")
}

// TestPrePushSaysNothingWhenTheCheckpointRemoteIsInUse is the control: the
// warning prints on every push while the condition holds, so a false positive
// is noise on every push of a correctly configured repo.
//
// Not parallel: t.Chdir.
func TestPrePushSaysNothingWhenTheCheckpointRemoteIsInUse(t *testing.T) {
	dir := hintRepo(t, ownedOrigin)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	out := captureHintStderr(t)

	ctx := context.Background()
	ps := resolvePushSettings(ctx, "origin")
	require.True(t, ps.hasCheckpointURL(), "fixture must be the adopted case")
	warnIgnoredCheckpointRemote(ctx, ps)

	assert.Empty(t, out.String(), "a store that is in use has nothing to report")
}

// TestPrePushSaysNothingToAForkContributor: a committed checkpoint_remote owned
// by someone else is disproved, not unprovable, and for a fork contributor
// checkpoints landing in their fork is the correct outcome. Warning on every one
// of their pushes is noise they could silence only by claiming a store that is
// not theirs; `entire status` still reports it.
//
// Not parallel: t.Chdir.
func TestPrePushSaysNothingToAForkContributor(t *testing.T) {
	dir := hintRepo(t, forkOrigin)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	out := captureHintStderr(t)

	ctx := context.Background()
	ps := resolvePushSettings(ctx, "origin")
	require.False(t, ps.hasCheckpointURL(), "fixture must be the rejected case")
	warnIgnoredCheckpointRemote(ctx, ps)

	assert.Empty(t, out.String(), "a disproved store is left to entire status")
}

// TestPrePushSaysNothingWithoutACheckpointRemote pins the other half of the
// free gate: an empty checkpointURL means "none configured" as often as
// "configured and refused", and only the second is worth a line.
//
// Not parallel: t.Chdir.
func TestPrePushSaysNothingWithoutACheckpointRemote(t *testing.T) {
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.WriteFile(t, dir, "f.txt", "init")
	testutil.GitAdd(t, dir, "f.txt")
	testutil.GitCommit(t, dir, "init")
	testutil.RunGit(t, dir, "remote", "add", "origin", "git@github.com:acme/main-repo.git")
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	out := captureHintStderr(t)

	ctx := context.Background()
	ps := resolvePushSettings(ctx, "origin")
	require.False(t, ps.checkpointRemoteConfigured)
	warnIgnoredCheckpointRemote(ctx, ps)

	assert.Empty(t, out.String(), "no checkpoint_remote, nothing ignored")
}

// bareOriginHintRepo builds a repo whose origin is a local bare repo — itself
// an unprovable-ownership reason, since a path URL has no owner to compare —
// which keeps a real PrePush off the network. seedCheckpoints creates the local
// v1 branch, so the push has checkpoints to carry.
func bareOriginHintRepo(t *testing.T, seedCheckpoints bool) string {
	t.Helper()
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.WriteFile(t, dir, "f.txt", "init")
	testutil.GitAdd(t, dir, "f.txt")
	testutil.GitCommit(t, dir, "init")

	bare := filepath.Join(t.TempDir(), "origin.git")
	_, err := git.PlainInit(bare, true)
	require.NoError(t, err)
	testutil.RunGit(t, dir, "remote", "add", "origin", bare)

	entireDir := filepath.Join(dir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "acme/checkpoints"}}}`),
		0o644,
	))
	if seedCheckpoints {
		testutil.RunGit(t, dir, "branch", paths.MetadataBranchName)
	}
	return dir
}

// TestPrePushSurfacesTheIgnoredCheckpointRemoteToTheUser proves the warning is
// wired into the push the user actually runs, not merely callable.
//
// Not parallel: t.Chdir.
func TestPrePushSurfacesTheIgnoredCheckpointRemoteToTheUser(t *testing.T) {
	t.Chdir(bareOriginHintRepo(t, true))
	paths.ClearWorktreeRootCache()
	out := captureHintStderr(t)

	require.NoError(t, NewManualCommitStrategy().PrePush(context.Background(), "origin"))

	assert.Contains(t, out.String(), "entire enable --local --checkpoint-remote github:acme/checkpoints",
		"a user pushing must see the fix in their own push output")
}

// TestPrePushSaysNothingWhenThePushCarriesNoCheckpoints: the warning claims
// checkpoints are going somewhere, so a push that carried none — a contributor
// who never ran an agent here — must not print it.
//
// Not parallel: t.Chdir.
func TestPrePushSaysNothingWhenThePushCarriesNoCheckpoints(t *testing.T) {
	t.Chdir(bareOriginHintRepo(t, false))
	paths.ClearWorktreeRootCache()
	out := captureHintStderr(t)

	require.NoError(t, NewManualCommitStrategy().PrePush(context.Background(), "origin"))

	assert.NotContains(t, out.String(), "checkpoint_remote",
		"nothing was pushed, so nothing was misdirected")
}

// withheldStoreRepo is a git-refs clone with one queued checkpoint ref whose
// locally declared checkpoint_remote has a provider no URL can be built for.
// Its origin is a bare repository on disk: reachable, so a regressed withhold
// actually delivers there instead of failing quietly on the network. That path
// is no URL, so ownership rests on settings.local.json alone, and there is no
// transport to derive a store URL from either.
func withheldStoreRepo(t *testing.T) (dir, bare string, refs []plumbing.ReferenceName) {
	t.Helper()
	return withheldStoreRepoWith(t, `{"strategy_options": {"checkpoint_remote": {"provider": "bitbucket", "repo": "acme/checkpoints"}}}`)
}

// withheldStoreRepoWith is withheldStoreRepo with the settings.local.json
// content supplied.
func withheldStoreRepoWith(t *testing.T, localSettings string) (dir, bare string, refs []plumbing.ReferenceName) {
	t.Helper()
	dir, bare, refs = setupRepoWithNCheckpointRefs(t, 1)
	testutil.RunGit(t, dir, "remote", "add", "origin", bare)
	entireDir := filepath.Join(dir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, "settings.json"),
		[]byte(`{"enabled": true, "checkpoints": {"primary": {"type": "git-refs"}}}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, "settings.local.json"), []byte(localSettings), 0o644))
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	// Should the withhold regress into routing to a provider host instead,
	// refuse every transport but file so the failure stays local.
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")

	repo, err := gitrepo.OpenPath(dir)
	require.NoError(t, err)
	t.Cleanup(func() { repo.Close() })
	enqueueRefs(t, repo, refs)
	return dir, bare, refs
}

// TestPrePushWithholdsCheckpointsWhenTheCheckpointRemoteHasNoURL: a
// checkpoint_remote the developer declared locally, for a provider no URL can
// be built for, must keep checkpoints local and say so — not deliver them to
// the code repository's push remote.
//
// Not parallel: t.Chdir, t.Setenv.
func TestPrePushWithholdsCheckpointsWhenTheCheckpointRemoteHasNoURL(t *testing.T) {
	dir, bare, refs := withheldStoreRepo(t)
	out := captureHintStderr(t)

	ctx := context.Background()
	require.NoError(t, NewManualCommitStrategy().PrePush(ctx, "origin"))
	assertRefsAbsentFromRemote(t, bare, refs, "a withheld store's checkpoints must not reach the push remote")
	assert.Contains(t, out.String(), "Checkpoints were not pushed and stay local")
	assert.Contains(t, out.String(), `provider "bitbucket"`)

	ps := resolvePushSettings(ctx, "origin")
	require.ErrorIs(t, ps.withheld, remote.ErrCheckpointRemoteUnroutable)
	require.False(t, ps.hasCheckpointURL())

	// Attach confirms delivery against this target; there must be none, or a
	// stale copy on the push remote would read as delivered.
	_, _, err := CheckpointPushTarget(ctx, "origin")
	require.ErrorIs(t, err, remote.ErrCheckpointRemoteUnroutable)

	repo, err := gitrepo.OpenPath(dir)
	require.NoError(t, err)
	defer repo.Close()
	_, _, err = PushQueuedCheckpointRefs(ctx, repo, "origin")
	require.ErrorIs(t, err, remote.ErrCheckpointRemoteUnroutable)

	_, err = flushCheckpointRefs(ctx, repo, ps, checkpointRefSelection{})
	require.ErrorIs(t, err, remote.ErrCheckpointRemoteUnroutable)
	assertRefsAbsentFromRemote(t, bare, refs, "a withheld store's checkpoints must not reach the push remote")
}

// TestPrePushWithholdsCheckpointsWhenTheLocalCheckpointRemoteIsMalformed: a
// checkpoint_remote the developer declared locally but mistyped (a trailing
// slash the old flag parser accepted) names a separate store all the same, so
// it is withheld rather than delivered to the code repository's push remote.
// A malformed committed entry still falls back; see
// TestPrePushStripsTerminalEscapesFromTheCheckpointRemote.
//
// Not parallel: t.Chdir, t.Setenv.
func TestPrePushWithholdsCheckpointsWhenTheLocalCheckpointRemoteIsMalformed(t *testing.T) {
	_, bare, refs := withheldStoreRepoWith(t,
		`{"strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "acme/private-checkpoints/"}}}`)
	out := captureHintStderr(t)

	ctx := context.Background()
	require.NoError(t, NewManualCommitStrategy().PrePush(ctx, "origin"))
	assertRefsAbsentFromRemote(t, bare, refs, "a mistyped local store's checkpoints must not reach the push remote")
	assert.Contains(t, out.String(), "Checkpoints were not pushed and stay local")
	assert.Contains(t, out.String(), ".entire/settings.local.json")

	ps := resolvePushSettings(ctx, "origin")
	require.ErrorIs(t, ps.withheld, remote.ErrCheckpointRemoteUnroutable)
	assert.Empty(t, ps.malformedCheckpointRemote, "a withheld entry is not reported as falling back")

	// A push to a raw URL never carries checkpoints, so nothing is withheld
	// for it, here as in PushURL.
	raw := resolvePushSettings(ctx, bare)
	require.NoError(t, raw.withheld, "a raw-URL push must not report checkpoints as withheld")
	_, enabled, err := remote.PushURL(ctx, bare)
	require.NoError(t, err)
	assert.False(t, enabled)
}

// TestPushCheckpointsWithholdsWhenTheCheckpointRemoteHasNoURL: naming
// checkpoints bypasses the push policy, not the withhold.
//
// Not parallel: t.Chdir, t.Setenv.
func TestPushCheckpointsWithholdsWhenTheCheckpointRemoteHasNoURL(t *testing.T) {
	_, bare, refs := withheldStoreRepo(t)

	_, err := PushCheckpoints(context.Background(), []CheckpointPushRequest{{Ref: refs[0]}})
	require.ErrorIs(t, err, remote.ErrCheckpointRemoteUnroutable)
	assertRefsAbsentFromRemote(t, bare, refs, "a withheld store's checkpoints must not reach the push remote")
}
