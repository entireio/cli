//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// bareRootEnv is a bare-clone layout: root holds only .bare (the repository)
// and a .git file pointing at it, and the work happens in a linked worktree
// under root. Entire is on through global enable, as for the developers who
// use this layout, and hooks are the user-level ones.
type bareRootEnv struct {
	*TestEnv

	root string
}

func newBareRootEnv(t *testing.T) *bareRootEnv {
	t.Helper()
	src := newNeverEnabledRepo(t)
	base := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(base); err == nil {
		base = resolved
	}
	root := filepath.Join(base, "clone")
	testutil.RunGit(t, base, "clone", "--bare", src.RepoDir, filepath.Join(root, ".bare"))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: ./.bare\n"), 0o644))
	// What InitRepo sets on the harness's own repositories: the clone does not
	// copy them, and the developer's global config must not reach the commit.
	for _, kv := range [][2]string{
		{"user.name", testAuthorName}, {"user.email", testAuthorEmail},
		{"commit.gpgsign", "false"}, {"core.hooksPath", filepath.Join(root, ".bare", "hooks")},
	} {
		testutil.RunGit(t, root, "config", kv[0], kv[1])
	}
	worktree := filepath.Join(root, "work")
	testutil.RunGit(t, root, "worktree", "add", "-b", "feature/bare", worktree)

	env := NewTestEnv(t)
	env.RepoDir = worktree
	extra, _ := userTierEnv(t, `{"global_enable": true}`)
	env.ExtraEnv = slices.Concat(extra, agentFreeEnv())
	return &bareRootEnv{TestEnv: env, root: root}
}

// userHook runs `entire hooks <agent> --scope=user/v2 <verb>` in dir, as an
// agent's user-level config does. override replaces variables of the same
// name in the environment (a duplicate would resolve to the first one).
func (b *bareRootEnv) userHook(dir, agentName, verb string, payload any, override ...string) HookOutput {
	b.T.Helper()
	input, err := json.Marshal(payload)
	require.NoError(b.T, err)
	cmd := execx.NonInteractive(context.Background(), getTestBinary(), "hooks", agentName, "--scope=user/v2", verb)
	cmd.Dir = dir
	cmd.Stdin = bytes.NewReader(input)
	cmd.Env = withEnvOverrides(b.cliEnv(), override)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	return HookOutput{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), Err: err}
}

func withEnvOverrides(env, override []string) []string {
	out := make([]string, 0, len(env)+len(override))
	for _, kv := range env {
		replaced := false
		for _, o := range override {
			if name, _, _ := strings.Cut(o, "="); strings.HasPrefix(kv, name+"=") {
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, kv)
		}
	}
	return append(out, override...)
}

// runIn runs the CLI in dir and returns combined output and the error.
func (b *bareRootEnv) runIn(dir string, args ...string) (string, error) {
	b.T.Helper()
	cmd := execx.NonInteractive(context.Background(), getTestBinary(), args...)
	cmd.Dir = dir
	cmd.Env = b.cliEnv()
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// rootSnapshot lists root's entries and the .git file's content: what any
// write into the bare root would change.
func (b *bareRootEnv) rootSnapshot() string {
	b.T.Helper()
	entries, err := os.ReadDir(b.root)
	require.NoError(b.T, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	gitFile, err := os.ReadFile(filepath.Join(b.root, ".git"))
	require.NoError(b.T, err)
	return strings.Join(names, ",") + "|" + string(gitFile)
}

// startTurnAtHome starts a session's turn in the worktree and writes f.txt,
// the file the agent edits, so only the turn end is left to fire.
func (b *bareRootEnv) startTurnAtHome() *Session {
	const file = "f.txt"
	b.T.Helper()
	sess := b.NewSession()
	out := b.userHook(b.RepoDir, agentClaudeCode, "user-prompt-submit", map[string]string{
		"session_id": sess.ID, "transcript_path": sess.TranscriptPath, "prompt": "write " + file,
	})
	require.NoError(b.T, out.Err, "user-prompt-submit at home: %s", out.Stderr)
	b.WriteFile(file, "agent content\n")
	sess.CreateTranscript("write "+file, []FileChange{{Path: file, Content: "agent content\n"}})
	return sess
}

// A session that started in a worktree and whose agent then cd'd into the
// bare root (or into .bare itself) keeps recording to the same session: the
// turn end fired from there is recorded at the session's home, the commit
// links to a checkpoint, and nothing is written into the root, not even
// through a .entire planted there.
func TestBareRoot_TurnEndFollowsSessionHome(t *testing.T) {
	t.Parallel()
	for name, sub := range map[string]string{"root": "", "git dir": ".bare"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBareRootEnv(t)
			planted := t.TempDir()
			require.NoError(t, os.Symlink(planted, filepath.Join(b.root, ".entire")))
			before := b.rootSnapshot()

			sess := b.startTurnAtHome()
			out := b.userHook(filepath.Join(b.root, sub), agentClaudeCode, "stop", map[string]string{
				"session_id": sess.ID, "transcript_path": sess.TranscriptPath,
			})
			require.NoError(t, out.Err, "stop from the bare root failed: %s", out.Stderr)
			assert.Empty(t, string(out.Stderr))

			state := b.AssertTurnEndRecorded(sess.ID, "f.txt")
			assert.Equal(t, resolved(t, b.RepoDir), resolved(t, state.WorktreePath), "the session must stay homed in its worktree")
			assert.Empty(t, state.OtherWorktrees)

			b.GitCommitWithHooks("Add f.txt", "f.txt")
			assert.NotEmpty(t, b.GetCheckpointIDFromCommitMessage(b.GetHeadHash()), "the commit of the turn's file was not linked")

			assert.Equal(t, before, b.rootSnapshot(), "the bare root was written to")
			left, err := os.ReadDir(planted)
			require.NoError(t, err)
			assert.Empty(t, left, "a .entire planted in the bare root was written through")
		})
	}
}

// A hook from the bare root for a session Entire has no state for (one that
// started there) records nothing and stays silent, for every agent with
// user-level hooks.
func TestBareRoot_UnknownSessionIsSilentNoOp(t *testing.T) {
	t.Parallel()
	b := newBareRootEnv(t)
	before := b.rootSnapshot()
	hooks := map[string][]string{
		agentClaudeCode: {"session-start", "user-prompt-submit", "pre-task", "post-task", "stop", "session-end"},
		"codex":         {"session-start", "user-prompt-submit", "stop"},
		"opencode":      {"session-start", "turn-start", "turn-end"},
		"pi":            {"session_start", "before_agent_start", "agent_end"},
	}
	for agentName, verbs := range hooks {
		for _, verb := range verbs {
			out := b.userHook(b.root, agentName, verb, map[string]string{"session_id": "never-seen-" + agentName})
			require.NoError(t, out.Err, "%s %s from the bare root: %s", agentName, verb, out.Stderr)
			assert.Empty(t, string(out.Stderr), "%s %s", agentName, verb)
		}
	}
	sessions, err := os.ReadDir(filepath.Join(b.root, ".bare", "entire-sessions"))
	if err == nil {
		assert.Empty(t, sessions, "a session was recorded from the bare root")
	}
	assert.Equal(t, before, b.rootSnapshot(), "the bare root was written to")
}

// A session whose home worktree is gone is not re-homed anywhere: its hook
// from the bare root is a silent no-op.
func TestBareRoot_RemovedHomeIsSilentNoOp(t *testing.T) {
	t.Parallel()
	b := newBareRootEnv(t)
	sess := b.startTurnAtHome()
	transcript := copyTranscript(t, sess)
	testutil.RunGit(t, b.root, "worktree", "remove", "--force", b.RepoDir)
	before := b.rootSnapshot()

	out := b.userHook(b.root, agentClaudeCode, "stop", map[string]string{
		"session_id": sess.ID, "transcript_path": transcript,
	})
	require.NoError(t, out.Err, "stop from the bare root: %s", out.Stderr)
	assert.Empty(t, string(out.Stderr))
	assert.Equal(t, before, b.rootSnapshot(), "the bare root was written to")
}

// The home's .entire is validated as strictly as for a hook fired there: a
// symlinked one stops the hook even when it fires from the bare root.
func TestBareRoot_HomeEntireSymlinkStillStops(t *testing.T) {
	t.Parallel()
	b := newBareRootEnv(t)
	sess := b.startTurnAtHome()
	transcript := copyTranscript(t, sess)
	entire := filepath.Join(b.RepoDir, ".entire")
	require.NoError(t, os.RemoveAll(entire))
	require.NoError(t, os.Symlink(t.TempDir(), entire))

	out := b.userHook(b.root, agentClaudeCode, "stop", map[string]string{
		"session_id": sess.ID, "transcript_path": transcript,
	})
	require.Error(t, out.Err, "a symlinked home .entire must stop the hook")
	assert.Contains(t, string(out.Stderr), "symbolic link")
}

// Setup commands in the bare root refuse with a message naming the cause and
// the way out, and write nothing: no git init, no agent config, no .entire.
func TestBareRoot_SetupCommandsRefuse(t *testing.T) {
	t.Parallel()
	b := newBareRootEnv(t)
	before := b.rootSnapshot()
	for _, args := range [][]string{
		{"enable", "--agent", agentClaudeCode, "--init-repo"},
		{"agent", "add", agentClaudeCode},
		{"configure"},
	} {
		out, err := b.runIn(b.root, args...)
		require.Error(t, err, "%v succeeded in the bare root:\n%s", args, out)
		assert.Contains(t, out, "no work tree; run it from a worktree", "%v", args)
		assert.NotContains(t, out, "Initialized", "%v", args)
	}
	assert.Equal(t, before, b.rootSnapshot(), "the bare root was written to")
}

// status and doctor say why nothing is recorded in the bare root. status
// reports it as a state; doctor, like for the other conditions that stop it,
// reports it and exits non-zero.
func TestBareRoot_StatusAndDoctorExplain(t *testing.T) {
	t.Parallel()
	b := newBareRootEnv(t)
	out, err := b.runIn(b.root, "status")
	require.NoError(t, err, "status in the bare root:\n%s", out)
	assert.Contains(t, out, "no work tree")
	out, err = b.runIn(b.root, "status", "--json")
	require.NoError(t, err, "status --json in the bare root:\n%s", out)
	assert.Contains(t, out, "no work tree")
	out, err = b.runIn(b.root, "doctor")
	require.Error(t, err, "doctor stops in the bare root:\n%s", out)
	assert.Contains(t, out, "NO WORK TREE")
}

// Inside a non-bare repository's .git, git also says "must be run in a work
// tree", but that is not a bare repository: the hook still fails closed.
func TestBareRoot_NonBareGitDirStillFailsClosed(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	b := &bareRootEnv{TestEnv: env}
	out := b.userHook(filepath.Join(env.RepoDir, ".git"), agentClaudeCode, "stop", map[string]string{"session_id": "x"})
	require.Error(t, out.Err)
	assert.Contains(t, string(out.Stderr), "cannot determine which repository")
}

// copyTranscript copies a session's transcript out of its worktree, for tests
// that move or remove the worktree before the turn ends.
func copyTranscript(t *testing.T, sess *Session) string {
	t.Helper()
	data, err := os.ReadFile(sess.TranscriptPath)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

// A home moved with `git worktree move`, with another worktree then added at
// its old path, is followed to where it went, by its marker: the turn is
// recorded as the moved home's, not as an edit in the worktree now at the old
// path, and its stored transcript copy lands in the moved home, with nothing
// in the worktree now at the old path: no transcript, and no prompt backfilled
// there for want of one. The move comes mid-turn, so turn start never saw it;
// the turn ends from the bare root and in the moved home.
func TestBareRoot_MovedHomeIsFollowedNotItsReplacement(t *testing.T) {
	t.Parallel()
	for name, inMovedHome := range map[string]bool{"from the bare root": false, "in the moved home": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBareRootEnv(t)
			sess := b.startTurnAtHome()
			transcript := copyTranscript(t, sess)
			replacement := b.RepoDir
			moved := filepath.Join(b.root, "moved")
			testutil.RunGit(t, b.root, "worktree", "move", replacement, moved)
			testutil.RunGit(t, b.root, "worktree", "add", "-b", "feature/replacement", replacement)

			hookDir := b.root
			if inMovedHome {
				hookDir = moved
			}
			out := b.userHook(hookDir, agentClaudeCode, "stop", map[string]string{
				"session_id": sess.ID, "transcript_path": transcript,
			})
			require.NoError(t, out.Err, "stop: %s", out.Stderr)
			assert.Empty(t, string(out.Stderr))

			b.RepoDir = moved
			state := b.AssertTurnEndRecorded(sess.ID, "f.txt")
			assert.Empty(t, state.OtherWorktrees, "the turn was recorded as another worktree's")

			assertStoredCopyOnlyIn(t, sess.ID, moved, replacement)
		})
	}
}

// A turn ending in the worktree git added at a moved home's old path, the
// path its state still records, stores the session's transcript in the moved
// home: the worktree at the old path is not the home, by its marker.
func TestBareRoot_TurnEndInTheReplacementStoresTheCopyAtHome(t *testing.T) {
	t.Parallel()
	b := newBareRootEnv(t)
	sess := b.startTurnAtHome()
	transcript := copyTranscript(t, sess)
	replacement := b.RepoDir
	moved := filepath.Join(b.root, "moved")
	testutil.RunGit(t, b.root, "worktree", "move", replacement, moved)
	testutil.RunGit(t, b.root, "worktree", "add", "-b", "feature/replacement", replacement)

	out := b.userHook(replacement, agentClaudeCode, "stop", map[string]string{
		"session_id": sess.ID, "transcript_path": transcript,
	})
	require.NoError(t, out.Err, "stop in the replacement: %s", out.Stderr)
	assertStoredCopyOnlyIn(t, sess.ID, moved, replacement)
}

// assertStoredCopyOnlyIn asserts that sessionID's stored transcript is in
// home's .entire and that other holds no metadata for the session.
func assertStoredCopyOnlyIn(t *testing.T, sessionID, home, other string) {
	t.Helper()
	metadataDir := paths.SessionMetadataDirFromSessionID(sessionID)
	assert.FileExists(t, filepath.Join(home, metadataDir, paths.TranscriptFileName))
	assert.NoDirExists(t, filepath.Join(other, metadataDir), "the worktree at the old path received the session's files")
}

// The legacy post-todo verb reads the payload the follow already buffered,
// rather than stdin again.
func TestBareRoot_PostTodoReadsTheBufferedPayload(t *testing.T) {
	t.Parallel()
	b := newBareRootEnv(t)
	sess := b.startTurnAtHome()
	out := b.userHook(b.root, agentClaudeCode, "post-todo", map[string]any{
		"session_id": sess.ID, "transcript_path": sess.TranscriptPath,
		"tool_name": "TodoWrite", "tool_use_id": "toolu_todo",
		"tool_input": map[string]any{"todos": []any{}}, "tool_response": map[string]any{},
	})
	require.NoError(t, out.Err, "post-todo from the bare root: %s", out.Stderr)
	assert.Empty(t, string(out.Stderr))
}

// With git's safe.bareRepository=explicit, git still accepts the root's .git
// file and lists the worktrees from there, so the session is still followed.
func TestBareRoot_ExplicitBareRepositoryPolicy(t *testing.T) {
	t.Parallel()
	b := newBareRootEnv(t)
	global := filepath.Join(t.TempDir(), "gitconfig")
	require.NoError(t, os.WriteFile(global, []byte("[safe]\n\tbareRepository = explicit\n"), 0o600))
	sess := b.startTurnAtHome()

	out := b.userHook(b.root, agentClaudeCode, "stop", map[string]string{
		"session_id": sess.ID, "transcript_path": sess.TranscriptPath,
	}, "GIT_CONFIG_GLOBAL="+global)
	require.NoError(t, out.Err, "stop from the bare root: %s", out.Stderr)
	assert.Empty(t, string(out.Stderr))
	b.AssertTurnEndRecorded(sess.ID, "f.txt")
}

// A session with no home marker (state from a release before markers) is not
// followed from the bare root: git gives a removed worktree's path and ID to
// the next one added there, so the worktree now at the recorded path may not
// be the home. The hook records nothing, anywhere, and stays silent.
func TestBareRoot_UnmarkedSessionIsNotFollowed(t *testing.T) {
	t.Parallel()
	b := newBareRootEnv(t)
	sess := b.startTurnAtHome()
	transcript := copyTranscript(t, sess)

	statePath := filepath.Join(b.root, ".bare", "entire-sessions", sess.ID+".json")
	data, err := os.ReadFile(statePath)
	require.NoError(t, err)
	var state map[string]any
	require.NoError(t, json.Unmarshal(data, &state))
	require.Contains(t, state, "worktree_incarnation", "the session was not marked at home")
	delete(state, "worktree_incarnation")
	data, err = json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(statePath, data, 0o600))

	testutil.RunGit(t, b.root, "worktree", "remove", "--force", b.RepoDir)
	testutil.RunGit(t, b.root, "worktree", "add", "-b", "feature/newcomer", b.RepoDir)
	before := b.rootSnapshot()

	out := b.userHook(b.root, agentClaudeCode, "stop", map[string]string{
		"session_id": sess.ID, "transcript_path": transcript,
	})
	require.NoError(t, out.Err, "stop from the bare root: %s", out.Stderr)
	assert.Empty(t, string(out.Stderr))
	assert.Equal(t, before, b.rootSnapshot(), "the bare root was written to")
	_, err = os.Stat(filepath.Join(b.RepoDir, ".entire", "metadata"))
	assert.ErrorIs(t, err, os.ErrNotExist, "the turn was recorded into the worktree re-added at the home's path")
}

// Repository selectors a hook inherits can make git describe the bare root
// (or .bare) as a work tree: with GIT_COMMON_DIR alone, git reports the root
// as the top level of a non-bare repository. The directory is still the bare
// repository, so the hook acts as one fired there: it follows the session
// home and writes nothing into the root.
func TestBareRoot_InheritedRepoSelectorsDoNotMakeTheRootAWorkTree(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		sub       string
		selectors func(root string) []string
	}{
		"common dir": {"", func(root string) []string {
			return []string{"GIT_COMMON_DIR=" + filepath.Join(root, ".bare")}
		}},
		"work tree": {"", func(root string) []string {
			return []string{"GIT_WORK_TREE=" + root}
		}},
		"worktree git dir": {"", func(root string) []string {
			return []string{"GIT_DIR=" + filepath.Join(root, ".bare", "worktrees", "work")}
		}},
		"git dir in .bare": {".bare", func(root string) []string {
			bare := filepath.Join(root, ".bare")
			return []string{"GIT_DIR=" + bare, "GIT_COMMON_DIR=" + bare}
		}},
		"git dir alone naming .bare": {"", func(root string) []string {
			return []string{"GIT_DIR=" + filepath.Join(root, ".bare")}
		}},
		"git dir alone in .bare": {".bare", func(root string) []string {
			return []string{"GIT_DIR=" + filepath.Join(root, ".bare")}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBareRootEnv(t)
			sess := b.startTurnAtHome()
			before := b.rootSnapshot()

			out := b.userHook(filepath.Join(b.root, tc.sub), agentClaudeCode, "stop", map[string]string{
				"session_id": sess.ID, "transcript_path": sess.TranscriptPath,
			}, tc.selectors(b.root)...)
			require.NoError(t, out.Err, "stop from the bare root: %s", out.Stderr)
			assert.Empty(t, string(out.Stderr))
			assert.Equal(t, before, b.rootSnapshot(), "the bare root was written to")
			_, err := os.Lstat(filepath.Join(b.root, ".bare", ".entire"))
			require.ErrorIs(t, err, os.ErrNotExist, "the hook wrote .entire into the bare repository")
			b.AssertTurnEndRecorded(sess.ID, "f.txt")
		})
	}
}

// Under safe.bareRepository=explicit git refuses .bare as a bare repository,
// and with an inherited GIT_DIR naming it, plus GIT_COMMON_DIR or
// GIT_WORK_TREE, git takes .bare itself, or whatever GIT_WORK_TREE names, as
// the work tree. The refusal still identifies a bare repository, so the
// selectors are dropped: the hook then fails closed, as it does there without
// them, and writes nothing into .bare or the root.
func TestBareRoot_InheritedSelectorsInsideBareUnderExplicitPolicy(t *testing.T) {
	t.Parallel()
	for name, selectors := range map[string]func(root string) []string{
		"git dir": func(root string) []string {
			bare := filepath.Join(root, ".bare")
			return []string{"GIT_DIR=" + bare, "GIT_COMMON_DIR=" + bare}
		},
		"git dir and the root as work tree": func(root string) []string {
			return []string{"GIT_DIR=" + filepath.Join(root, ".bare"), "GIT_WORK_TREE=" + root}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBareRootEnv(t)
			sess := b.startTurnAtHome()
			global := filepath.Join(t.TempDir(), "gitconfig")
			require.NoError(t, os.WriteFile(global, []byte("[safe]\n\tbareRepository = explicit\n"), 0o600))
			bare := filepath.Join(b.root, ".bare")
			before := b.rootSnapshot()

			out := b.userHook(bare, agentClaudeCode, "stop", map[string]string{
				"session_id": sess.ID, "transcript_path": sess.TranscriptPath,
			}, append(selectors(b.root), "GIT_CONFIG_GLOBAL="+global)...)
			require.Error(t, out.Err, "a hook git refuses to place must fail closed")
			assert.Contains(t, string(out.Stderr), "bareRepository")
			assert.Equal(t, before, b.rootSnapshot(), "the bare root was written to")
			_, err := os.Lstat(filepath.Join(bare, ".entire"))
			require.ErrorIs(t, err, os.ErrNotExist, "the hook wrote .entire into the bare repository")
		})
	}
}

// GIT_DIR alone, naming .bare, is explicit enough for git under
// safe.bareRepository=explicit: git already reports a bare repository with no
// work tree. The selector misdescribes nothing, so it is kept, and the hook
// records nothing and succeeds rather than failing on git's refusal of .bare.
func TestBareRoot_InheritedGitDirInsideBareUnderExplicitPolicy(t *testing.T) {
	t.Parallel()
	b := newBareRootEnv(t)
	sess := b.startTurnAtHome()
	global := filepath.Join(t.TempDir(), "gitconfig")
	require.NoError(t, os.WriteFile(global, []byte("[safe]\n\tbareRepository = explicit\n"), 0o600))
	bare := filepath.Join(b.root, ".bare")
	before := b.rootSnapshot()

	out := b.userHook(bare, agentClaudeCode, "stop", map[string]string{
		"session_id": sess.ID, "transcript_path": sess.TranscriptPath,
	}, "GIT_DIR="+bare, "GIT_CONFIG_GLOBAL="+global)
	require.NoError(t, out.Err, "stop with GIT_DIR naming .bare: %s", out.Stderr)
	assert.Equal(t, before, b.rootSnapshot(), "the bare root was written to")
	_, err := os.Lstat(filepath.Join(bare, ".entire"))
	require.ErrorIs(t, err, os.ErrNotExist, "the hook wrote .entire into the bare repository")
}
