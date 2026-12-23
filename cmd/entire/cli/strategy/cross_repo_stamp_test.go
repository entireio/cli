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
