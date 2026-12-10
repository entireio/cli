package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// followSessionHome reads the session from the payload before the agent's
// handler runs, so each agent with user-level hooks must name the same
// session its own parser would.
func TestHookSessionID_MatchesTheAgentsParser(t *testing.T) {
	t.Parallel()
	type sample struct{ verb, payload string }
	samples := map[types.AgentName][]sample{
		agent.AgentNameClaudeCode: {{"session-start", `{"session_id":"claude-1","transcript_path":"/tmp/t.jsonl"}`}},
		agent.AgentNameCodex:      {{"session-start", `{"session_id":"codex-1","transcript_path":null,"cwd":"/tmp","hook_event_name":"SessionStart","model":"m","source":"startup"}`}},
		agent.AgentNameOpenCode:   {{"session-start", `{"session_id":"opencode-1"}`}},
		agent.AgentNamePi: {
			{"session_start", `{"type":"session_start","session_file":"/tmp/2026-01-01T00-00-00_pi-1.jsonl"}`},
			{"session_start", `{"type":"session_start","session_id":"pi-2","session_file":"/tmp/x_other.jsonl"}`},
		},
	}
	covered := 0
	for _, name := range agent.List() {
		ag, err := agent.Get(name)
		require.NoError(t, err)
		installer, ok := agent.AsUserHookInstaller(ag)
		if !ok {
			continue
		}
		require.NotEmpty(t, samples[name], "%s has user-level hooks: add a payload sample", name)
		covered++
		handler, ok := agent.AsHookSupport(ag)
		require.True(t, ok, name)
		for _, s := range samples[name] {
			event, err := handler.ParseHookEvent(context.Background(), s.verb, strings.NewReader(s.payload))
			require.NoError(t, err, "%s %s", name, s.verb)
			require.NotNil(t, event, "%s %s", name, s.verb)
			assert.Equal(t, event.SessionID, installer.HookSessionID([]byte(s.payload)), "%s %s", name, s.verb)
		}
	}
	assert.Equal(t, len(samples), covered, "a sampled agent no longer has user-level hooks")
}

// An agent hook from a bare repository whose session's home git does not
// resolve once moved there (an exported GIT_DIR still selects the bare
// repository) goes back to the directory it fired in: it never runs in a
// home it rejected.
func TestFollowSessionHome_ReturnsWhenTheMoveDoesNotHold(t *testing.T) {
	root, home, sessionID := newBareCloneWithSession(t)
	t.Chdir(root)
	t.Setenv("GIT_DIR", filepath.Join(root, ".bare"))
	paths.ClearWorktreeRootCache()

	cmd := agentHookCmdForTest(t, `{"session_id":"`+sessionID+`"}`)
	require.NoError(t, followSessionHome(cmd))

	cwd, err := os.Getwd()
	require.NoError(t, err)
	assert.True(t, sameDirectory(cwd, root), "the hook stayed in %s, a home it rejected (cwd %s)", home, cwd)
}

// newBareCloneWithSession lays out a bare clone (root/.bare, a .git file, and
// the worktree root/work) and saves a live session whose home is the worktree.
func newBareCloneWithSession(t *testing.T) (root, home, sessionID string) {
	t.Helper()
	src := t.TempDir()
	testutil.InitRepo(t, src)
	testutil.WriteFile(t, src, "a.txt", "a")
	testutil.GitAdd(t, src, "a.txt")
	testutil.GitCommit(t, src, "init")

	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	testutil.RunGit(t, root, "clone", "--bare", src, ".bare")
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: ./.bare\n"), 0o600))
	home = filepath.Join(root, "work")
	testutil.RunGit(t, root, "worktree", "add", home, "-b", "feature/home")

	id, err := paths.GetWorktreeID(home)
	require.NoError(t, err)
	sessionID = "home-session"
	t.Chdir(home)
	paths.ClearWorktreeRootCache()
	store, err := session.NewStateStore(context.Background())
	require.NoError(t, err)
	now := time.Now()
	require.NoError(t, store.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		WorktreePath:        home,
		WorktreeID:          id,
		StartedAt:           now,
		LastInteractionTime: &now,
	}))
	return root, home, sessionID
}

// agentHookCmdForTest is a Claude Code hook verb as the hooks command tree
// builds it, reading payload on stdin.
func agentHookCmdForTest(t *testing.T, payload string) *cobra.Command {
	t.Helper()
	parent := &cobra.Command{Use: string(agent.AgentNameClaudeCode)}
	cmd := &cobra.Command{Use: "stop", Annotations: map[string]string{agentHookAnnotation: agentHookEnabled}}
	parent.AddCommand(cmd)
	cmd.SetIn(bytes.NewBufferString(payload))
	cmd.SetContext(context.Background())
	return cmd
}
