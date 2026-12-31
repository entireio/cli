package strategy

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"

	ulid "github.com/oklog/ulid/v2"
)

// newEnabledRepo creates a repository with one commit and Entire enabled.
func newEnabledRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.WriteFile(t, dir, "f.txt", "x")
	testutil.GitAdd(t, dir, "f.txt")
	testutil.GitCommit(t, dir, "init")
	testutil.WriteFile(t, dir, ".entire/settings.json", `{"enabled": true}`)
	return dir
}

func chdirRepo(t *testing.T, dir string) {
	t.Helper()
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	gitdir.ClearCache()
	session.ClearGitCommonDirCache()
}

// writeHomelessRef creates the personal store under dataDir, as the session
// ref child would, holding a ref for the agent's session.
func writeHomelessRef(t *testing.T, dataDir string, agentName types.AgentName, sessionID string) {
	t.Helper()
	store := filepath.Join(dataDir, "personal", "sessions.git")
	require.NoError(t, os.MkdirAll(filepath.Dir(store), 0o700))
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"--git-dir", store}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.Output()
		require.NoError(t, err, "git %v", args)
		return string(out)
	}
	if _, err := os.Stat(store); os.IsNotExist(err) {
		run("init", "--bare", "--quiet")
	}
	tree := run("mktree")
	commit := run("commit-tree", tree[:len(tree)-1], "-m", "Session "+sessionID)
	ref, err := cpkg.SessionRefName(agentName, sessionID, ulid.Make().String())
	require.NoError(t, err)
	run("update-ref", ref.String(), commit[:len(commit)-1])
}

// Each session an agent names in the environment is linked when known,
// whether or not its agent is an ancestor of the commit: one homed in another
// repository by its pointer, one started outside any by its session ref. A
// session with live state here is left to the normal path.
func TestCrossRepoCommitSources_ClaimsLinkHomedAndHomeless(t *testing.T) {
	// Not parallel: t.Setenv and t.Chdir.
	globalOn(t)
	dataDir := t.TempDir()
	t.Setenv(userdirs.EnvDataDir, dataDir)
	clearCallerSessionEnv(t)
	home, here := newEnabledRepo(t), newEnabledRepo(t)
	ctx := context.Background()

	chdirRepo(t, home)
	homeCommon, err := gitdir.CommonDir(ctx)
	require.NoError(t, err)
	store, err := session.NewStateStoreForCommonDir(homeCommon)
	require.NoError(t, err)
	require.NoError(t, store.Save(ctx, &session.State{SessionID: "sess-homed", AgentType: agent.AgentTypeClaudeCode, WorktreePath: home, StartedAt: time.Now()}))
	// The owner is no ancestor of this test: ancestry plays no part.
	require.NoError(t, writeCrossRepoPointer(crossRepoPointer{
		SessionID: "sess-homed", AgentType: agent.AgentTypeClaudeCode, Worktree: home,
		Owner: proclive.Identity{PID: 1, Start: "not-an-ancestor", Host: "h"},
	}))
	writeHomelessRef(t, dataDir, "codex", "sess-free")

	chdirRepo(t, here)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sess-homed")
	t.Setenv("CODEX_SESSION_ID", "sess-free")
	got, claimed := crossRepoCommitSources(ctx)
	assert.True(t, claimed)
	ids := make([]string, 0, len(got))
	for _, src := range got {
		ids = append(ids, src.SessionID)
		switch src.SessionID {
		case "sess-homed":
			assert.Equal(t, home, src.HomeWorktree)
		case "sess-free":
			assert.True(t, src.homeless())
			assert.Equal(t, "codex", string(src.AgentName))
		}
	}
	slices.Sort(ids)
	assert.Equal(t, []string{"sess-free", "sess-homed"}, ids)

	t.Setenv("CODEX_SESSION_ID", "sess-unknown")
	got, _ = crossRepoCommitSources(ctx)
	require.Len(t, got, 1, "an unknown session is skipped")
	assert.Equal(t, "sess-homed", got[0].SessionID)

	require.NoError(t, SaveSessionState(ctx, &SessionState{SessionID: "sess-homed", StartedAt: time.Now()}))
	got, _ = crossRepoCommitSources(ctx)
	assert.Empty(t, got, "state here: the normal path links it")
}

// No store, no git call, no source; a store without the session's ref
// either.
func TestHomelessSessionRefsFor(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv(userdirs.EnvDataDir, dataDir)
	ctx := context.Background()
	claims := []agent.CallerSessionCandidate{
		{SessionID: "a", AgentName: "claude-code"}, {SessionID: "b", AgentName: "codex"}, {SessionID: "a", AgentName: "codex"},
	}
	assert.Empty(t, homelessSessionRefsFor(ctx, claims))
	writeHomelessRef(t, dataDir, "codex", "b")
	writeHomelessRef(t, dataDir, "claude-code", "a")
	assert.Equal(t, map[string]bool{"codex:b": true, "claude-code:a": true}, homelessSessionRefsFor(ctx, claims))
	assert.Empty(t, homelessSessionRefsFor(ctx, nil))
}

// When every session the environment names is unknown (an OpenCode
// subagent names its own session, which Entire tracks under its parent),
// ancestry picks the homed session as if no agent named one. A named session
// live here leaves the commit to the normal path instead.
func TestCrossRepoCommitSources_UnknownClaimsFallBackToAncestry(t *testing.T) {
	// Not parallel: t.Setenv and t.Chdir.
	// The ancestry starts at the test's parent, which stands in for the agent.
	parent, ok := proclive.IdentityOf(os.Getppid())
	if !ok {
		t.Skip("process identity is not available")
	}
	globalOn(t)
	t.Setenv(userdirs.EnvDataDir, t.TempDir())
	clearCallerSessionEnv(t)
	home, here := newEnabledRepo(t), newEnabledRepo(t)
	ctx := context.Background()

	chdirRepo(t, home)
	homeCommon, err := gitdir.CommonDir(ctx)
	require.NoError(t, err)
	store, err := session.NewStateStoreForCommonDir(homeCommon)
	require.NoError(t, err)
	require.NoError(t, store.Save(ctx, &session.State{SessionID: "parent", AgentType: agent.AgentTypeClaudeCode, WorktreePath: home, StartedAt: time.Now()}))
	require.NoError(t, writeCrossRepoPointer(crossRepoPointer{SessionID: "parent", AgentType: agent.AgentTypeClaudeCode, Worktree: home, Owner: parent}))

	chdirRepo(t, here)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "child-unknown")
	got, claimed := crossRepoCommitSources(ctx)
	require.Len(t, got, 1, "ancestry picks the parent")
	assert.Equal(t, "parent", got[0].SessionID)
	assert.False(t, claimed, "picked by ancestry, not named")

	require.NoError(t, SaveSessionState(ctx, &SessionState{SessionID: "child-unknown", StartedAt: time.Now()}))
	got, claimed = crossRepoCommitSources(ctx)
	assert.Empty(t, got, "a named session live here: the normal path's")
	assert.True(t, claimed)
}

// finishCrossRepoCommitMsg stamps a trailer for the pending sessions from
// outside this repository, recorded as the commit's only sessions, when the
// normal path stamped none for them; it stamps nothing when the normal path
// already recorded them, or when the user declined the link at the prompt.
func TestFinishCrossRepoCommitMsg(t *testing.T) {
	// Not parallel: t.Chdir.
	sources := []crossRepoSource{{SessionID: "free", Agent: agent.AgentTypeCodex, AgentName: "codex"}}
	tests := map[string]struct {
		pending   *crossRepoPending
		decline   bool
		wantStamp bool
	}{
		"nothing stamped for them":   {pending: &crossRepoPending{sources: sources}, wantStamp: true},
		"normal path recorded them":  {pending: &crossRepoPending{sources: sources, recorded: true}},
		"user declined the link":     {pending: &crossRepoPending{sources: sources}, decline: true},
		"no sessions from outside":   {pending: &crossRepoPending{}},
		"not under PrepareCommitMsg": {decline: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			chdirRepo(t, newEnabledRepo(t))
			msgFile := filepath.Join(t.TempDir(), "COMMIT_EDITMSG")
			require.NoError(t, os.WriteFile(msgFile, []byte("agent commit\n"), 0o600))
			ctx := context.Background()
			if tc.pending != nil {
				ctx = context.WithValue(ctx, crossRepoPendingKey{}, tc.pending)
			}
			if tc.decline {
				markCommitLinkDeclined(ctx) // the prompt's "no"
			}
			finishCrossRepoCommitMsg(ctx, msgFile)

			msg, err := os.ReadFile(msgFile)
			require.NoError(t, err)
			_, _, stamps := takeStampRecords(ctx)
			if !tc.wantStamp {
				assert.Equal(t, "agent commit\n", string(msg))
				assert.Empty(t, stamps)
				return
			}
			require.Len(t, stamps, 1)
			for cpID, stamp := range stamps {
				assert.Contains(t, string(msg), "Entire-Checkpoint: "+cpID.String())
				assert.True(t, stamp.only, "the outside sessions are the commit's only ones")
				assert.Equal(t, sources, stamp.sources)
			}
		})
	}
}

// A trailer the normal path stamps for this repository's sessions records
// the pending sessions from outside it too, as sharing the commit, and marks
// them recorded so finishCrossRepoCommitMsg stamps nothing more.
func TestRecordStampedTrailer_RecordsPendingCrossRepoSources(t *testing.T) {
	// Not parallel: t.Chdir.
	chdirRepo(t, newEnabledRepo(t))
	sources := []crossRepoSource{{SessionID: "free", Agent: agent.AgentTypeCodex, AgentName: "codex"}}
	pending := &crossRepoPending{sources: sources}
	ctx := withLinkedSessions(context.WithValue(context.Background(), crossRepoPendingKey{}, pending), []string{"own"})
	cpID, err := id.Generate()
	require.NoError(t, err)
	require.True(t, recordStampedTrailer(ctx, cpID))
	assert.True(t, pending.recorded)

	linked, _, stamps := takeStampRecords(ctx)
	assert.Equal(t, []string{"own"}, linked[cpID])
	assert.Equal(t, crossRepoStamp{sources: sources, only: false}, stamps[cpID])
}
