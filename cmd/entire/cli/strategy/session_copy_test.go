package strategy

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
	"github.com/entireio/cli/redact"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	copySessionID = "sess-copy"
	refsSettings  = `{"enabled": true, "checkpoints": {"primary": {"type": "git-refs"}}%s}`
)

var copyT0 = time.Date(2026, time.December, 20, 10, 0, 0, 0, time.UTC)

// copyEnv isolates the user directories, records the copy children started,
// and returns the path of a recorded repository B (the working directory)
// on the git-refs backend whose origin is a local bare remote. extra is
// appended inside B's settings object.
func copyEnv(t *testing.T, extra string) (b, remoteDir string, spawned *[]SessionCopyRequest) {
	t.Helper()
	t.Setenv(userdirs.EnvDataDir, filepath.Join(t.TempDir(), "data"))
	t.Setenv(userdirs.EnvConfigDir, t.TempDir())
	remoteDir = filepath.Join(t.TempDir(), "remote.git")
	out, err := exec.CommandContext(t.Context(), "git", "init", "--bare", "--quiet", remoteDir).CombinedOutput()
	require.NoError(t, err, string(out))
	b = newCopyRepo(t, extra, remoteDir)
	t.Chdir(b)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	resetRedactionConfiguredForTest()
	t.Cleanup(resetRedactionConfiguredForTest)
	var calls []SessionCopyRequest
	prevSpawn, prevPush := spawnSessionCopy, spawnSessionCopyPush
	spawnSessionCopy = func(_ string, req SessionCopyRequest) { calls = append(calls, req) }
	spawnSessionCopyPush = func(string, string) {}
	t.Cleanup(func() { spawnSessionCopy, spawnSessionCopyPush = prevSpawn, prevPush })
	return b, remoteDir, &calls
}

// newCopyRepo creates a recorded repository with extra settings and origin.
func newCopyRepo(t *testing.T, extra, origin string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	testutil.InitRepo(t, dir)
	testutil.WriteFile(t, dir, "f.txt", "init")
	testutil.GitAdd(t, dir, "f.txt")
	testutil.GitCommit(t, dir, "init")
	testutil.RunGit(t, dir, "remote", "add", "origin", origin)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".entire"), 0o755))
	writeCopyRepoSettings(t, dir, extra)
	return dir
}

func writeCopyRepoSettings(t *testing.T, dir, extra string) {
	t.Helper()
	settingsJSON := strings.Replace(refsSettings, "%s", extra, 1)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".entire", "settings.json"), []byte(settingsJSON), 0o600))
}

// writePersonal writes the session's personal store ref at time at, holding
// transcript, and returns its logID.
func writePersonal(t *testing.T, transcript string, at time.Time) string {
	t.Helper()
	ctx := context.Background()
	repo, dir, err := openPersonalStore(ctx)
	require.NoError(t, err)
	defer repo.Close()
	ref, logID, err := cpkg.ResolveSessionRef(ctx, dir, agent.AgentNameClaudeCode, copySessionID)
	require.NoError(t, err)
	_, err = cpkg.WriteSessionRef(ctx, repo, ref, cpkg.SessionRefContent{
		SessionID: copySessionID, Agent: agent.AgentTypeClaudeCode, AgentName: agent.AgentNameClaudeCode, LogID: logID,
		StartedAt: copyT0, Transcript: redact.AlreadyRedacted([]byte(transcript)), Now: at,
	})
	require.NoError(t, err)
	return logID
}

func numberedLines(n int) string {
	var sb strings.Builder
	for i := range n {
		sb.WriteString(`{"type":"assistant","n":` + strings.Repeat("1", i+1) + `}` + "\n")
	}
	return sb.String()
}

func homelessSource() *crossRepoSource {
	return &crossRepoSource{SessionID: copySessionID, Agent: agent.AgentTypeClaudeCode}
}

func copyRequest(t *testing.T) SessionCopyRequest {
	t.Helper()
	cd, err := gitrepo.OpenPath(".")
	require.NoError(t, err)
	defer cd.Close()
	commonDir, err := cpkg.RepositoryCommonDir(cd)
	require.NoError(t, err)
	return SessionCopyRequest{Agent: agent.AgentNameClaudeCode, SessionID: copySessionID, CommonDir: resolvedPath(commonDir)}
}

func copyKeySHA() string {
	return cpkg.SessionKeyHash(string(agent.AgentNameClaudeCode) + ":" + copySessionID)
}

func readTargets(t *testing.T) sessionCopyTargets {
	t.Helper()
	f, _, err := readSessionCopyTargets(copyKeySHA())
	require.NoError(t, err)
	return f
}

// linkCopy links B, as post-commit does.
func linkCopy(t *testing.T, b string) {
	t.Helper()
	cpID, err := id.Generate()
	require.NoError(t, err)
	linkSessionCopy(context.Background(), b, homelessSource(), cpID)
}

func openB(t *testing.T) *git.Repository {
	t.Helper()
	repo, err := gitrepo.OpenPath(".")
	require.NoError(t, err)
	t.Cleanup(func() { _ = repo.Close() })
	return repo
}

// The copy holds the whole session, turns before the link included, under
// the personal store's ref name and logID, with this machine's writer.
func TestSessionCopy_HoldsTheWholeSessionUnderThePersonalLogID(t *testing.T) {
	b, _, spawned := copyEnv(t, "")
	writePersonal(t, numberedLines(2), copyT0)
	linkCopy(t, b)
	require.Len(t, *spawned, 1, "the link starts the copy")
	logID := writePersonal(t, numberedLines(4), copyT0.Add(2*time.Minute))

	wrote, err := WriteSessionRefCopy(context.Background(), copyRequest(t))
	require.NoError(t, err)
	require.True(t, wrote)
	ref, err := cpkg.SessionRefName(agent.AgentNameClaudeCode, copySessionID, logID)
	require.NoError(t, err)
	snap, ok, err := cpkg.ReadSessionRefTip(openB(t), ref)
	require.NoError(t, err)
	require.True(t, ok, "B holds the session under the personal ref's name")
	assert.Equal(t, numberedLines(4), string(snap.Transcript), "turns before the link are in B's copy too")
	assert.Equal(t, logID, snap.Meta.LogID)
	assert.Equal(t, readTargets(t).Targets[0].Writer, snap.Writer)
	assert.Equal(t, 1, queuedSessionCopies(context.Background(), openB(t)))
	assert.NotContains(t, snap.Meta.RedactionRuleset, ":", "the ruleset leaves out the CLI version")
}

// The copy's metadata and prompts match the personal ref's, token usage
// included. The whole struct is compared, so a field added to it cannot be
// dropped from the copy unnoticed; only what each writer decides may differ.
func TestSessionCopy_CarriesThePersonalMetadata(t *testing.T) {
	b, _, _ := copyEnv(t, "")
	linkCopy(t, b)
	ctx := context.Background()
	store, dir, err := openPersonalStore(ctx)
	require.NoError(t, err)
	defer store.Close()
	ref, logID, err := cpkg.ResolveSessionRef(ctx, dir, agent.AgentNameClaudeCode, copySessionID)
	require.NoError(t, err)
	complete := true
	_, err = cpkg.WriteSessionRef(ctx, store, ref, cpkg.SessionRefContent{
		SessionID: copySessionID, Agent: agent.AgentTypeClaudeCode, AgentName: agent.AgentNameClaudeCode, LogID: logID,
		StartedAt: copyT0, Ended: true, Turns: 1, Prompt: "fix the bug",
		TokenUsage: &types.TokenUsage{
			InputTokens: 11, CacheCreationTokens: 12, CacheReadTokens: 13, OutputTokens: 14, APICallCount: 2,
			SubagentTokens: &types.TokenUsage{InputTokens: 5, OutputTokens: 6, APICallCount: 1}, SubagentTokensComplete: &complete,
		},
		Transcript: redact.AlreadyRedacted([]byte(`{"type":"user","message":{"role":"user","content":"fix the bug"}}` + "\n")),
		Now:        copyT0.Add(time.Minute),
	})
	require.NoError(t, err)
	want, ok, err := cpkg.ReadSessionRefTip(store, ref)
	require.NoError(t, err)
	require.True(t, ok)

	wrote, err := WriteSessionRefCopy(ctx, copyRequest(t))
	require.NoError(t, err)
	require.True(t, wrote)
	got, ok, err := cpkg.ReadSessionRefTip(openB(t), ref)
	require.NoError(t, err)
	require.True(t, ok)

	require.NotNil(t, got.Meta.TokenUsage, "the copy has the session's token usage")
	want.Meta.UpdatedAt, want.Meta.RedactionRuleset = got.Meta.UpdatedAt, got.Meta.RedactionRuleset
	assert.Equal(t, want.Meta, got.Meta)
	assert.Equal(t, want.Prompt, got.Prompt)
	assert.Equal(t, string(want.Transcript), string(got.Transcript))
}

// B's rules redact what the personal rules let through; they cannot undo a
// redaction already made.
func TestSessionCopy_RedactsWithTheRepositorysRules(t *testing.T) {
	b, _, _ := copyEnv(t, `, "redaction": {"custom_redactions": {"codename": "PROJECTX[0-9]+"}}`)
	linkCopy(t, b)
	logID := writePersonal(t, `{"type":"assistant","text":"PROJECTX42 and [REDACTED]"}`+"\n", copyT0.Add(time.Minute))
	_, err := WriteSessionRefCopy(context.Background(), copyRequest(t))
	require.NoError(t, err)
	ref, err := cpkg.SessionRefName(agent.AgentNameClaudeCode, copySessionID, logID)
	require.NoError(t, err)
	snap, _, err := cpkg.ReadSessionRefTip(openB(t), ref)
	require.NoError(t, err)
	assert.NotContains(t, string(snap.Transcript), "PROJECTX42")
	assert.Contains(t, string(snap.Transcript), "[REDACTED]")
}

// The child writes only to a repository the targets file lists as active.
func TestSessionCopy_RefusesARepositoryNotListed(t *testing.T) {
	_, _, _ = copyEnv(t, "")
	writePersonal(t, numberedLines(1), copyT0)
	_, err := WriteSessionRefCopy(context.Background(), copyRequest(t))
	require.ErrorIs(t, err, ErrSessionCopyNotTarget)

	req := copyRequest(t)
	req.CommonDir = t.TempDir()
	_, err = WriteSessionRefCopy(context.Background(), req)
	require.ErrorIs(t, err, ErrSessionCopyNotTarget)
}

// No personal ref: nothing to copy, and no logID is minted.
func TestSessionCopy_NoPersonalRefWritesNothing(t *testing.T) {
	b, _, _ := copyEnv(t, "")
	linkCopy(t, b)
	wrote, err := WriteSessionRefCopy(context.Background(), copyRequest(t))
	require.NoError(t, err)
	assert.False(t, wrote)
	refs, err := gitrepo.ListRefs(context.Background(), b, cpkg.SessionRefPrefix)
	require.NoError(t, err)
	assert.Empty(t, refs)
}

func TestLinkSessionCopy_RepositoryGates(t *testing.T) {
	for name, tc := range map[string]struct {
		extra string
		state sessionCopyState
	}{
		"refused by the repository": {extra: `, "strategy_options": {"accept_session_copies": false}`},
		"pushes off":                {extra: `, "strategy_options": {"push_sessions": false}`},
		"dedicated checkpoint_remote": {
			extra: `, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "acme/checkpoints"}}`,
			state: copySkippedCheckpointRemote,
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, _, spawned := copyEnv(t, tc.extra)
			linkCopy(t, b)
			assert.Empty(t, *spawned)
			f := readTargets(t)
			if tc.state == "" {
				assert.Empty(t, f.Targets, "no target at all")
				return
			}
			require.Len(t, f.Targets, 1)
			assert.Equal(t, tc.state, f.Targets[0].State)
		})
	}
}

// A git-branch backend repository gets its marker only, and its next push
// says so once.
func TestLinkSessionCopy_BranchBackendWarnsOnce(t *testing.T) {
	b, _, spawned := copyEnv(t, "")
	require.NoError(t, os.WriteFile(filepath.Join(b, ".entire", "settings.json"),
		[]byte(`{"enabled": true, "checkpoints": {"primary": {"type": "git-branch"}}}`), 0o600))
	linkCopy(t, b)
	assert.Empty(t, *spawned)
	require.Equal(t, copySkippedBranchBackend, readTargets(t).Targets[0].State)

	var buf bytes.Buffer
	prev := stderrWriter
	stderrWriter = &buf
	t.Cleanup(func() { stderrWriter = prev })
	warnSkippedSessionCopies(context.Background())
	warnSkippedSessionCopies(context.Background())
	assert.Equal(t, 1, strings.Count(buf.String(), "entire doctor migrate-checkpoints"), buf.String())
}

// Opted out: no target is recorded.
func TestLinkSessionCopy_OptedOut(t *testing.T) {
	b, _, spawned := copyEnv(t, "")
	require.NoError(t, settings.SaveSessionCopies(context.Background(), false, copyT0))
	linkCopy(t, b)
	assert.Empty(t, *spawned)
	assert.Empty(t, readTargets(t).Targets)
}

// A second repository pushing to the same forge repository gets no second
// writer under the same ref name.
func TestLinkSessionCopy_SharedDestinationHasOneWriter(t *testing.T) {
	const forge = "git@github.com:acme/widgets.git"
	_, _, spawned := copyEnv(t, "")
	first := newCopyRepo(t, "", forge)
	second := newCopyRepo(t, "", forge)
	for _, dir := range []string{first, second} {
		t.Chdir(dir)
		paths.ClearWorktreeRootCache()
		linkCopy(t, dir)
	}
	f := readTargets(t)
	require.Len(t, f.Targets, 2)
	assert.Equal(t, copyActive, f.Targets[0].State)
	assert.Equal(t, copySharedDestination, f.Targets[1].State)
	assert.Equal(t, f.Targets[0].CommonDir, f.Targets[1].DestOwner)
	assert.Equal(t, "repo:gh/acme/widgets", f.Targets[0].Dest)
	assert.Len(t, *spawned, 1)
}

func TestLinkSessionCopy_CapsTargets(t *testing.T) {
	b, _, _ := copyEnv(t, "")
	require.NoError(t, updateSessionCopyTargets(context.Background(), copyKeySHA(), func(f *sessionCopyTargets) (bool, error) {
		for i := range maxSessionCopyTargets {
			f.Targets = append(f.Targets, sessionCopyTarget{CommonDir: "/elsewhere/" + string(rune('a'+i)), State: copyActive})
		}
		return true, nil
	}))
	linkCopy(t, b)
	assert.Len(t, readTargets(t).Targets, maxSessionCopyTargets, "past the cap a commit gets its marker only")
}

func remoteRef(t *testing.T, remoteDir string, ref plumbing.ReferenceName) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "git", "-C", remoteDir, "rev-parse", "--verify", "--quiet", ref.String()).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// Nothing is pushed before the acknowledgement; after it the copy lands, and
// a rewrite (a parentless commit) replaces it under a lease.
func TestDrainSessionCopies_AcknowledgedPushAndOwnRewrite(t *testing.T) {
	b, remoteDir, _ := copyEnv(t, "")
	linkCopy(t, b)
	logID := writePersonal(t, numberedLines(2), copyT0.Add(time.Minute))
	ctx := context.Background()
	_, err := WriteSessionRefCopy(ctx, copyRequest(t))
	require.NoError(t, err)
	ref, err := cpkg.SessionRefName(agent.AgentNameClaudeCode, copySessionID, logID)
	require.NoError(t, err)

	res, err := DrainSessionCopies(ctx, "origin")
	require.NoError(t, err)
	assert.NotEmpty(t, res.Held)
	assert.Empty(t, remoteRef(t, remoteDir, ref), "not shared yet: nothing leaves the machine")

	require.NoError(t, settings.SaveSessionCopies(ctx, true, copyT0))
	res, err = DrainSessionCopies(ctx, "origin")
	require.NoError(t, err)
	assert.Equal(t, 1, res.Pushed)
	first := remoteRef(t, remoteDir, ref)
	require.NotEmpty(t, first)
	assert.Zero(t, queuedSessionCopies(ctx, openB(t)))

	// New rules rewrite the copy without a parent.
	writeCopyRepoSettings(t, b, `, "redaction": {"custom_redactions": {"word": "assistant"}}`)
	resetRedactionConfiguredForTest()
	_, err = WriteSessionRefCopy(ctx, copyRequest(t))
	require.NoError(t, err)
	res, err = DrainSessionCopies(ctx, "origin")
	require.NoError(t, err)
	assert.Equal(t, 1, res.Pushed, "this machine's own rewrite replaces the remote copy")
	second := remoteRef(t, remoteDir, ref)
	assert.NotEqual(t, first, second)
	assert.Equal(t, readTargets(t).Targets[0].PushedTip, second)
}

// A remote whose one pushurl differs from its fetch URL: the takeover after
// a rewrite reads the tip from where the copy was pushed, not the fetch URL.
func TestDrainSessionCopies_OwnRewriteWithSeparatePushURL(t *testing.T) {
	b, remoteDir, _ := copyEnv(t, "")
	fetchDir := filepath.Join(t.TempDir(), "fetch.git")
	testutil.RunGit(t, b, "init", "--quiet", "--bare", fetchDir)
	testutil.RunGit(t, b, "remote", "set-url", "origin", fetchDir)
	testutil.RunGit(t, b, "remote", "set-url", "--push", "origin", remoteDir)
	ctx := context.Background()
	require.NoError(t, settings.SaveSessionCopies(ctx, true, copyT0))
	linkCopy(t, b)
	logID := writePersonal(t, numberedLines(2), copyT0.Add(time.Minute))
	_, err := WriteSessionRefCopy(ctx, copyRequest(t))
	require.NoError(t, err)
	ref, err := cpkg.SessionRefName(agent.AgentNameClaudeCode, copySessionID, logID)
	require.NoError(t, err)
	res, err := DrainSessionCopies(ctx, "origin")
	require.NoError(t, err)
	require.Equal(t, 1, res.Pushed)
	first := remoteRef(t, remoteDir, ref)
	require.NotEmpty(t, first)

	writeCopyRepoSettings(t, b, `, "redaction": {"custom_redactions": {"word": "type"}}`)
	resetRedactionConfiguredForTest()
	_, err = WriteSessionRefCopy(ctx, copyRequest(t))
	require.NoError(t, err)
	res, err = DrainSessionCopies(ctx, "origin")
	require.NoError(t, err)
	assert.Equal(t, 1, res.Pushed, "the rewrite replaces the copy at the push URL")
	assert.NotEqual(t, first, remoteRef(t, remoteDir, ref))
	assert.Empty(t, remoteRef(t, fetchDir, ref), "nothing goes to the fetch URL")
}

// A remote tip another writer made is never overwritten: the ref stays
// unpushed, and after three rejections the target stops and its local copy
// is deleted.
func TestDrainSessionCopies_ForeignWriterIsRejected(t *testing.T) {
	b, remoteDir, _ := copyEnv(t, "")
	ctx := context.Background()
	require.NoError(t, settings.SaveSessionCopies(ctx, true, copyT0))
	linkCopy(t, b)
	logID := writePersonal(t, numberedLines(2), copyT0.Add(time.Minute))
	ref, err := cpkg.SessionRefName(agent.AgentNameClaudeCode, copySessionID, logID)
	require.NoError(t, err)

	// Another machine's copy is already on the remote under the same name.
	other := newCopyRepo(t, "", remoteDir)
	otherRepo, err := gitrepo.OpenPath(other)
	require.NoError(t, err)
	_, err = cpkg.WriteSessionRef(ctx, otherRepo, ref, cpkg.SessionRefContent{
		SessionID: copySessionID, Agent: agent.AgentTypeClaudeCode, AgentName: agent.AgentNameClaudeCode, LogID: logID,
		Transcript: redact.AlreadyRedacted([]byte(numberedLines(1))), Writer: "someone-else",
	})
	require.NoError(t, err)
	otherRepo.Close()
	testutil.RunGit(t, other, "push", "--quiet", "--no-verify", "origin", ref.String())
	foreign := remoteRef(t, remoteDir, ref)

	_, err = WriteSessionRefCopy(ctx, copyRequest(t))
	require.NoError(t, err)
	for range maxSessionCopyRejections {
		_, err = DrainSessionCopies(ctx, "origin")
		require.NoError(t, err)
		assert.Equal(t, foreign, remoteRef(t, remoteDir, ref))
	}
	assert.Equal(t, copyRejected, readTargets(t).Targets[0].State)
	_, err = openB(t).Reference(ref, true)
	require.Error(t, err, "a rejected target's local copy is deleted")
}

// Turning copies off deletes the local copies and empties the queue.
func TestReconcileSessionCopies_OptOutDeletesLocalCopies(t *testing.T) {
	b, _, _ := copyEnv(t, "")
	ctx := context.Background()
	linkCopy(t, b)
	logID := writePersonal(t, numberedLines(2), copyT0.Add(time.Minute))
	_, err := WriteSessionRefCopy(ctx, copyRequest(t))
	require.NoError(t, err)
	require.NoError(t, settings.SaveSessionCopies(ctx, false, copyT0))
	repo := openB(t)
	reconcileSessionCopies(ctx, repo, copyRequest(t).CommonDir)
	ref, err := cpkg.SessionRefName(agent.AgentNameClaudeCode, copySessionID, logID)
	require.NoError(t, err)
	_, err = repo.Reference(ref, true)
	require.Error(t, err)
	assert.Zero(t, queuedSessionCopies(ctx, repo))
}

// The user's own push may not carry session copies that are not shared.
func TestCheckOuterPushSessionCopies(t *testing.T) {
	_, _, _ = copyEnv(t, "")
	ctx := context.Background()
	mirror := []PrePushRef{{LocalRef: cpkg.SessionRefPrefix + "ab/x/y", LocalSHA: strings.Repeat("1", 40), RemoteRef: cpkg.SessionRefPrefix + "ab/x/y", RemoteSHA: strings.Repeat("0", 40)}}
	branch := []PrePushRef{{LocalRef: "refs/heads/main", LocalSHA: strings.Repeat("1", 40), RemoteRef: "refs/heads/main", RemoteSHA: strings.Repeat("0", 40)}}
	require.NoError(t, checkOuterPushSessionCopies(ctx, branch))
	require.ErrorIs(t, checkOuterPushSessionCopies(ctx, mirror), ErrOuterPushCarriesHeldCheckpoints)
	require.NoError(t, settings.SaveSessionCopies(ctx, true, copyT0))
	require.NoError(t, checkOuterPushSessionCopies(ctx, mirror))
}

func TestStripOutsidePaths(t *testing.T) {
	t.Parallel()
	root := filepath.FromSlash("/work/repo")
	in := `{"cwd":"/work/repo/sub","gitBranch":"main","n":1}` + "\n" +
		`{"cwd":"/home/u/other","gitBranch":"secret-branch","n":2}` + "\n" +
		`not json with "cwd"` + "\n" +
		`{"n":3}`
	got := string(stripOutsidePaths([]byte(in), []string{root}))
	lines := strings.Split(got, "\n")
	require.Len(t, lines, 4)
	assert.Contains(t, lines[0], `"gitBranch":"main"`, "a cwd inside the repository stays")
	assert.Equal(t, `{"n":2}`, lines[1], "a cwd outside it is dropped with its branch")
	assert.Equal(t, `not json with "cwd"`, lines[2])
	assert.Equal(t, `{"n":3}`, lines[3])
}

// Codex records the turn's folder under payload.cwd (session_meta,
// turn_context) and the repository under payload.git; outside every root,
// both go, and the rest of the payload stays.
func TestStripOutsidePaths_CodexPayload(t *testing.T) {
	t.Parallel()
	root := filepath.FromSlash("/work/repo")
	meta := func(cwd string) string {
		return `{"timestamp":"2026-03-25T11:31:11.752Z","type":"session_meta","payload":{"id":"019d24c3","cwd":"` + cwd + `","originator":"codex_exec","git":{"commit_hash":"abc","branch":"secret-branch","repository_url":"git@example.com:me/other.git"}}}`
	}
	turn := func(cwd string) string {
		return `{"timestamp":"2026-03-25T11:32:00.000Z","type":"turn_context","payload":{"cwd":"` + cwd + `","model":"gpt-5"}}`
	}
	in := meta("/home/u/other") + "\n" + turn("/home/u/other") + "\n" + meta("/work/repo") + "\n" + turn("/work/repo/sub")
	lines := strings.Split(string(stripOutsidePaths([]byte(in), []string{root})), "\n")
	require.Len(t, lines, 4)
	for _, l := range lines[:2] {
		assert.NotContains(t, l, "/home/u/other", "an outside folder is dropped")
		assert.NotContains(t, l, "secret-branch", "an outside repository's branch is dropped")
		assert.NotContains(t, l, "me/other.git", "an outside repository's remote is dropped")
	}
	assert.Contains(t, lines[0], `"id":"019d24c3"`, "the rest of the payload stays")
	assert.Contains(t, lines[1], `"model":"gpt-5"`, "the rest of the payload stays")
	assert.Equal(t, meta("/work/repo"), lines[2], "a folder inside the repository stays")
	assert.Equal(t, turn("/work/repo/sub"), lines[3], "a folder inside the repository stays")
}

func TestSessionCopyPushEnv_DropsOneOffConfig(t *testing.T) {
	t.Setenv("GIT_CONFIG_PARAMETERS", "'http.extraheader=Authorization: x'")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "http.extraheader")
	t.Setenv("GIT_CONFIG_VALUE_0", "Authorization: x")
	t.Setenv("GIT_DIR", "/somewhere")
	env := strings.Join(sessionCopyPushEnv(), "\n")
	for _, name := range []string{"GIT_CONFIG_PARAMETERS=", "GIT_CONFIG_COUNT=", "GIT_CONFIG_KEY_0=", "GIT_CONFIG_VALUE_0=", "GIT_DIR="} {
		assert.NotContains(t, env, name)
	}
	assert.Contains(t, env, "GIT_TERMINAL_PROMPT=0")
}

// A local copy whose session no longer lists this repository (its targets
// file collected) is deleted before a push could send it.
func TestReconcileSessionCopies_OrphanCopyIsDeleted(t *testing.T) {
	b, _, _ := copyEnv(t, "")
	ctx := context.Background()
	linkCopy(t, b)
	logID := writePersonal(t, numberedLines(2), copyT0.Add(time.Minute))
	_, err := WriteSessionRefCopy(ctx, copyRequest(t))
	require.NoError(t, err)
	require.NoError(t, updateSessionCopyTargets(ctx, copyKeySHA(), func(f *sessionCopyTargets) (bool, error) {
		f.Targets = nil
		return true, nil
	}))
	repo := openB(t)
	reconcileSessionCopies(ctx, repo, copyRequest(t).CommonDir)
	ref, err := cpkg.SessionRefName(agent.AgentNameClaudeCode, copySessionID, logID)
	require.NoError(t, err)
	_, err = repo.Reference(ref, true)
	require.Error(t, err)
	assert.Zero(t, queuedSessionCopies(ctx, repo))
}

// A target linked before the repository had a forge remote moves to the
// forge key instead of stopping.
func TestSessionCopyDestStill_RepositoryKeyMovesToForge(t *testing.T) {
	b, _, _ := copyEnv(t, "")
	ctx := context.Background()
	testutil.RunGit(t, b, "remote", "remove", "origin")
	linkCopy(t, b)
	commonDir := copyRequest(t).CommonDir
	f := readTargets(t)
	require.Equal(t, "dir:"+commonDir, f.Targets[0].Dest)
	same, err := sessionCopyDestStill(ctx, copyKeySHA(), commonDir, f.Targets[0].Dest, "repo:gh/acme/widgets")
	require.NoError(t, err)
	assert.True(t, same)
	assert.Equal(t, "repo:gh/acme/widgets", readTargets(t).Targets[0].Dest)
	same, err = sessionCopyDestStill(ctx, copyKeySHA(), commonDir, "repo:gh/acme/widgets", "repo:gh/acme/other")
	require.NoError(t, err)
	assert.False(t, same, "a forge repository change is a different destination")
}

// A personal write starts a copy only in a worktree that still opens the
// target's repository.
func TestSessionCopySpawns_SkipsGoneWorktrees(t *testing.T) {
	b, _, _ := copyEnv(t, "")
	ctx := context.Background()
	linkCopy(t, b)
	spawns := SessionCopySpawns(ctx, agent.AgentNameClaudeCode, copySessionID)
	require.Len(t, spawns, 1)
	assert.Equal(t, b, spawns[0].Worktree)

	require.NoError(t, updateSessionCopyTargets(ctx, copyKeySHA(), func(f *sessionCopyTargets) (bool, error) {
		f.Targets[0].Worktrees = []string{t.TempDir()} // another directory, no repository
		return true, nil
	}))
	assert.Empty(t, SessionCopySpawns(ctx, agent.AgentNameClaudeCode, copySessionID))
}

// Settings that cannot be read leave the target active: the next write
// retries instead of stopping the copy.
func TestSessionCopy_SettingsReadErrorKeepsTarget(t *testing.T) {
	b, _, _ := copyEnv(t, "")
	linkCopy(t, b)
	writePersonal(t, numberedLines(1), copyT0.Add(time.Minute))
	require.NoError(t, os.WriteFile(filepath.Join(b, ".entire", "settings.json"), []byte(`{"enabled": tru`), 0o600))
	_, err := WriteSessionRefCopy(context.Background(), copyRequest(t))
	require.Error(t, err)
	assert.Equal(t, copyActive, readTargets(t).Targets[0].State)
}

// GC removes a session's targets file only after it has been idle for the
// whole period; each copy write counts as activity.
func TestGCSessionCopyTargets(t *testing.T) {
	b, _, _ := copyEnv(t, "")
	ctx := context.Background()
	linkCopy(t, b)
	updated := readTargets(t).UpdatedAt
	gcSessionCopyTargets(ctx, updated.Add(sessionCopyTargetsMaxAge-time.Hour))
	_, found, err := readSessionCopyTargets(copyKeySHA())
	require.NoError(t, err)
	require.True(t, found)

	writePersonal(t, numberedLines(1), copyT0.Add(time.Minute))
	_, err = WriteSessionRefCopy(ctx, copyRequest(t))
	require.NoError(t, err)
	assert.True(t, readTargets(t).UpdatedAt.After(updated), "a copy write refreshes the file")

	gcSessionCopyTargets(ctx, time.Now().Add(sessionCopyTargetsMaxAge+time.Hour))
	_, found, err = readSessionCopyTargets(copyKeySHA())
	require.NoError(t, err)
	assert.False(t, found)
}

// A destination move that cannot take the targets lock pushes nothing and
// stops nothing: the copy stays queued for the next drain.
func TestSessionCopyDrainAdmit_BusyTargetsLockKeepsCopyQueued(t *testing.T) {
	b, _, _ := copyEnv(t, "")
	ctx := context.Background()
	linkCopy(t, b)
	writePersonal(t, numberedLines(1), copyT0.Add(time.Minute))
	_, err := WriteSessionRefCopy(ctx, copyRequest(t))
	require.NoError(t, err)
	repo := openB(t)
	queue, err := cpkg.SessionRefPushQueueForRepo(ctx, repo)
	require.NoError(t, err)
	entries, err := queue.PeekEntries()
	require.NoError(t, err)
	require.Len(t, entries, 1)

	locks, err := openPersonalLocks()
	require.NoError(t, err)
	defer locks.Close()
	release, err := flock.AcquireContextIn(ctx, locks, sessionCopyTargetsLock)
	require.NoError(t, err)
	d := sessionCopyDrain{repo: repo, queue: queue, commonDir: copyRequest(t).CommonDir, dest: "repo:gh/acme/widgets"}
	assert.Empty(t, d.admit(ctx, entries), "a move it could not record is not pushed")
	release()

	assert.Equal(t, copyActive, readTargets(t).Targets[0].State)
	assert.Equal(t, 1, queuedSessionCopies(ctx, repo))
}

// A copy waiting behind another copy that holds the run lock longer than
// sessionRefLockTimeout (another repository's rules can take minutes) still
// runs: it is the one that reads the newest tip, and after the session ends
// nothing starts another.
func TestSessionCopy_OutwaitsASlowCopy(t *testing.T) {
	b, _, _ := copyEnv(t, "")
	linkCopy(t, b)
	writePersonal(t, numberedLines(2), copyT0.Add(time.Minute))
	prev := sessionRefLockTimeout
	sessionRefLockTimeout = 50 * time.Millisecond
	t.Cleanup(func() { sessionRefLockTimeout = prev })
	key, err := cpkg.SessionRefKey(agent.AgentNameClaudeCode, copySessionID)
	require.NoError(t, err)
	root, err := openPersonalLocks()
	require.NoError(t, err)
	defer root.Close()
	release, err := flock.AcquireIn(root, sessionLockName(key+"\x00"+copyRequest(t).CommonDir, "run"))
	require.NoError(t, err)
	time.AfterFunc(300*time.Millisecond, release)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	wrote, err := WriteSessionRefCopy(ctx, copyRequest(t))
	require.NoError(t, err)
	assert.True(t, wrote)
}

// A remote no forge names keys by its push URL too: pointing it elsewhere is
// a different destination, which needs a new commit there, not a quiet
// switch of where the copy goes.
func TestSessionCopy_NonForgeRemoteURLChangeIsANewDestination(t *testing.T) {
	b, _, _ := copyEnv(t, "")
	linkCopy(t, b)
	writePersonal(t, numberedLines(2), copyT0.Add(time.Minute))
	elsewhere := filepath.Join(t.TempDir(), "elsewhere.git")
	out, err := exec.CommandContext(t.Context(), "git", "init", "--bare", "--quiet", elsewhere).CombinedOutput()
	require.NoError(t, err, string(out))
	testutil.RunGit(t, b, "remote", "set-url", "origin", elsewhere)

	wrote, err := WriteSessionRefCopy(context.Background(), copyRequest(t))
	require.NoError(t, err)
	assert.False(t, wrote)
	assert.Equal(t, copyDestChanged, readTargets(t).Targets[0].State)
}

// With safe.bareRepository=explicit in the user's Git config, the copy still
// reads the session from the bare personal store, which it names with
// --git-dir.
func TestSessionCopy_ReadsTheStoreUnderExplicitBareRepository(t *testing.T) {
	b, _, _ := copyEnv(t, "")
	writePersonal(t, numberedLines(2), copyT0)
	linkCopy(t, b)
	global := filepath.Join(t.TempDir(), "gitconfig")
	require.NoError(t, os.WriteFile(global, []byte("[safe]\n\tbareRepository = explicit\n"), 0o600))
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	wrote, err := WriteSessionRefCopy(context.Background(), copyRequest(t))
	require.NoError(t, err)
	assert.True(t, wrote)
}
