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
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/cmd/entire/cli/testutil/gitenv"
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
		agent.AgentNameGrok:       {{"session-start", `{"hookEventName":"session_start","sessionId":"grok-1","session_id":"grok-1","cwd":"/tmp"}`}},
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

// After the move, the hook confirms it landed in the session's home: git
// resolves the home and the same common dir there, and the worktree holds the
// session's marker (the home itself, or where `git worktree move` took it).
// A worktree git added at the home's path after removing it is not the home,
// even though it has the home's path and worktree ID.
// Uses t.Chdir — do NOT add t.Parallel().
func TestLandedAtHome(t *testing.T) {
	gitenv.IsolateRepository(t)
	root, home, sessionID := newBareCloneWithSession(t)
	ctx := context.Background()
	commonDir := filepath.Join(root, ".bare")
	landed := func(dir, want string) bool {
		t.Helper()
		t.Chdir(dir)
		paths.ClearWorktreeRootCache()
		gitdir.ClearCache()
		return landedAtHome(ctx, sessionID, want, commonDir)
	}

	assert.True(t, landed(home, home), "the home itself")
	assert.False(t, landed(home, filepath.Join(root, "elsewhere")), "git resolves a root other than the home")
	assert.False(t, landedAtHome(ctx, sessionID, home, t.TempDir()), "another repository's common dir")

	moved := filepath.Join(root, "moved")
	testutil.RunGit(t, root, "worktree", "move", home, moved)
	assert.True(t, landed(moved, moved), "the home where git worktree move took it")

	testutil.RunGit(t, root, "worktree", "add", home, "-b", "feature/replacement")
	assert.False(t, landed(home, home), "a worktree git added at the home's old path")
}

// followSessionHome moves an agent hook fired in the bare root into its
// session's confirmed home. Uses t.Chdir — do NOT add t.Parallel().
func TestFollowSessionHome_MovesIntoTheHome(t *testing.T) {
	gitenv.IsolateRepository(t)
	root, home, sessionID := newBareCloneWithSession(t)
	t.Chdir(root)
	paths.ClearWorktreeRootCache()

	require.NoError(t, followSessionHome(agentHookCmdForTest(t, `{"session_id":"`+sessionID+`"}`)))
	cwd, err := os.Getwd()
	require.NoError(t, err)
	assert.True(t, sameDirectory(cwd, home), "the hook did not move into its home %s (cwd %s)", home, cwd)
}

// A home the lookup confirms but that git does not resolve once the hook is
// there (here core.worktree in its own config sends git elsewhere) is
// rejected on landing, and the hook goes back to the directory it fired in:
// it never runs in a home it rejected. Uses t.Chdir — do NOT add t.Parallel().
func TestFollowSessionHome_ReturnsWhenTheMoveDoesNotHold(t *testing.T) {
	gitenv.IsolateRepository(t)
	root, home, sessionID := newBareCloneWithSession(t)
	testutil.RunGit(t, root, "config", "extensions.worktreeConfig", "true")
	testutil.RunGit(t, home, "config", "--worktree", "core.worktree", t.TempDir())
	t.Chdir(root)
	paths.ClearWorktreeRootCache()

	require.NoError(t, followSessionHome(agentHookCmdForTest(t, `{"session_id":"`+sessionID+`"}`)))
	cwd, err := os.Getwd()
	require.NoError(t, err)
	assert.True(t, sameDirectory(cwd, root), "the hook stayed in %s, a home it rejected (cwd %s)", home, cwd)
}

// newBareCloneWithSession lays out a bare clone (root/.bare, a .git file, and
// the worktree root/work) and saves a live session whose home is the worktree,
// marked as its home.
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
	marker, err := strategy.MarkWorktree(context.Background(), home, id)
	require.NoError(t, err)
	require.NoError(t, store.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		WorktreePath:        home,
		WorktreeID:          id,
		WorktreeIncarnation: marker,
		StartedAt:           now,
		LastInteractionTime: &now,
	}))
	return root, home, sessionID
}

// Inherited repository selectors are dropped only in a bare repository: where
// git, asked without them, says the directory is one, or refuses it as one
// under safe.bareRepository=explicit, whatever work tree the selectors name.
// Elsewhere they are honoured.
// Uses t.Chdir and t.Setenv — do NOT add t.Parallel().
func TestDropSelectorsInBareRepository(t *testing.T) {
	gitenv.IsolateRepository(t)
	root := t.TempDir()
	bare := filepath.Join(root, ".bare")
	testutil.RunGit(t, root, "init", "--bare", "-q", bare)
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: ./.bare\n"), 0o600))
	plain := t.TempDir()
	testutil.InitRepo(t, plain)

	for name, tc := range map[string]struct {
		dir, global string
		selectors   map[string]string
		dropped     bool
	}{
		"bare root, common dir": {dir: root, selectors: map[string]string{"GIT_COMMON_DIR": bare}, dropped: true},
		"bare root, work tree and index": {dir: root, selectors: map[string]string{
			"GIT_WORK_TREE": root, "GIT_INDEX_FILE": filepath.Join(bare, "index"),
		}, dropped: true},
		"inside .bare, git dir": {dir: bare, selectors: map[string]string{"GIT_DIR": bare, "GIT_COMMON_DIR": bare}, dropped: true},
		"inside .bare, explicit policy": {
			dir: bare, global: "[safe]\n\tbareRepository = explicit\n",
			selectors: map[string]string{"GIT_DIR": bare, "GIT_COMMON_DIR": bare}, dropped: true,
		},
		"inside .bare, explicit policy, work tree outside": {
			dir: bare, global: "[safe]\n\tbareRepository = explicit\n",
			selectors: map[string]string{"GIT_DIR": bare, "GIT_WORK_TREE": root}, dropped: true,
		},
		"explicit policy, non-bare repository": {
			dir: plain, global: "[safe]\n\tbareRepository = explicit\n",
			selectors: map[string]string{"GIT_DIR": filepath.Join(plain, ".git")},
		},
		"non-bare repository": {dir: plain, selectors: map[string]string{"GIT_DIR": filepath.Join(plain, ".git")}},
		"no repository": {dir: t.TempDir(), selectors: map[string]string{
			"GIT_DIR": filepath.Join(plain, ".git"), "GIT_WORK_TREE": plain,
		}},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.global != "" {
				global := filepath.Join(t.TempDir(), "gitconfig")
				require.NoError(t, os.WriteFile(global, []byte(tc.global), 0o600))
				t.Setenv("GIT_CONFIG_GLOBAL", global)
			}
			t.Chdir(tc.dir)
			for k, v := range tc.selectors {
				t.Setenv(k, v)
			}

			require.NoError(t, dropSelectorsInBareRepository(context.Background()))
			for k, v := range tc.selectors {
				got, set := os.LookupEnv(k)
				if tc.dropped {
					assert.False(t, set, "%s was kept: %s", k, got)
				} else {
					assert.Equal(t, v, got, "%s was dropped", k)
				}
			}
		})
	}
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
