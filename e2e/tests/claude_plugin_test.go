//go:build e2e

package tests

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/review"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/e2e/agents"
	"github.com/entireio/cli/e2e/entire"
	"github.com/entireio/cli/e2e/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const claudePluginPrompt = "create a markdown file at docs/plugin.md with a paragraph about the colour green. Do not ask for confirmation, just make the change. Do not commit."

// TestClaudePluginProjectCapture checks that the claude-code-plugin leg
// records through the Entire plugin rather than committed hooks: the project
// turns the plugin on and holds no Entire hook, the plugin's hooks report
// themselves in the presence record, and a turn still ends in a checkpoint at
// commit. Without it the leg could quietly test the committed hooks again.
func TestClaudePluginProjectCapture(t *testing.T) {
	testutil.ForEachNamedAgent(t, 3*time.Minute, []string{agents.ClaudePluginAgentName}, func(t *testing.T, s *testutil.RepoState, ctx context.Context) {
		settings := readJSONObject(t, filepath.Join(s.Dir, ".claude", "settings.json"))
		require.NotContains(t, settings, "hooks", "the plugin leg's project settings still hold Claude Code hooks")
		plugins, ok := settings["enabledPlugins"].(map[string]any)
		require.True(t, ok, "project settings have no enabledPlugins: %v", settings)
		require.Equal(t, true, plugins[agents.ClaudePluginID], "project settings do not turn %s on", agents.ClaudePluginID)

		home := newClaudeHome(t, s)
		_, err := s.RunPrompt(t, ctx, claudePluginPrompt, agents.WithHome(home))
		require.NoError(t, err, "agent failed")

		s.Git(t, "add", ".")
		s.Git(t, "commit", "-m", "Add a file through the plugin")
		assertClaudeCheckpoint(t, s)
		assertNoProjectClaudeHooks(t, s.Dir)

		profile := readPluginProfile(t, os.Getenv("ENTIRE_CONFIG_DIR"), home)
		assertPluginSeen(t, s, profile)
		assert.Empty(t, profile["claude_capture"], "a project opt-in must not record a global plugin choice")
	})
}

// TestClaudePluginGlobalCapture covers the shipped way to record Claude Code
// through the plugin: `entire enable --global --claude-capture=plugin` in a
// repository Entire was never enabled in. Global enable pins its binary and
// records the plugin choice for the Claude profile instead of installing
// user-level hooks; on the first turn the plugin's hooks find the pinned
// binary, install the repository's git hooks, and a commit gets a checkpoint.
//
// Global enable writes user-level state for every agent it finds, so the test
// gives entire and Claude Code their own config directories and agent homes,
// and every process it starts gets them; the run's shared ENTIRE_CONFIG_DIR
// never sees global_enable.
func TestClaudePluginGlobalCapture(t *testing.T) {
	testutil.ForEachNamedAgent(t, 4*time.Minute, []string{agents.ClaudePluginAgentName}, func(t *testing.T, s *testutil.RepoState, ctx context.Context) {
		unEnableRepo(t, s.Dir)

		sandbox := t.TempDir()
		home := newClaudeHome(t, s)
		writeJSONObject(t, filepath.Join(home, "settings.json"), map[string]any{
			"enabledPlugins": map[string]any{agents.ClaudePluginID: true},
		})
		configDir := filepath.Join(sandbox, "entire-config")
		cacheDir := filepath.Join(sandbox, "entire-cache")
		// A repository enabled only through global enable logs under the cache
		// directory, not .entire/logs, so neither CaptureArtifacts nor the
		// suite's prompt guard sees those logs. Registered after the sandbox's
		// own removal, this runs first, failed test or not.
		t.Cleanup(func() { keepGlobalLogsAndCheckPrompts(t, s, filepath.Join(cacheDir, "entire", "logs")) })
		// Every process gets these: the agent, its hooks, and the harness's
		// git and entire commands.
		env := []string{
			"ENTIRE_CONFIG_DIR=" + configDir,
			"XDG_CACHE_HOME=" + cacheDir,
			"CLAUDE_CONFIG_DIR=" + home,
		}
		for _, name := range agent.RelocationEnvVars() {
			if name != "CLAUDE_CONFIG_DIR" {
				env = append(env, name+"="+filepath.Join(sandbox, "agent-homes", name))
			}
		}
		// The harness's own entire commands also get a home of their own, so a
		// visible command (which tops up global enable's user-level hooks) cannot
		// reach the developer's real one. The agent keeps the real HOME: Claude
		// Code's local login may live there, and its hooks run hidden commands.
		harnessEnv := append(slices.Clone(env), "HOME="+filepath.Join(sandbox, "home"))

		bin := installedEntire(t)
		runAsUser(t, sandbox, bin, harnessEnv, "enable", "--global", "--claude-capture=plugin", "--yes")
		runAsUser(t, sandbox, bin, harnessEnv, "configure", "--global", "--session-intent=false")

		profile := readPluginProfile(t, configDir, home)
		require.Equal(t, "plugin", profile["claude_capture"], "global enable did not record the plugin choice for the Claude profile")
		assertNoClaudeHooks(t, home)

		_, err := s.RunPrompt(t, ctx, claudePluginPrompt, agents.WithHome(home), agents.WithEnv(env...))
		require.NoError(t, err, "agent failed")

		s.GitEnv(t, harnessEnv, "add", ".")
		s.GitEnv(t, harnessEnv, "commit", "-m", "Add a file through the globally enabled plugin")
		assertClaudeCheckpoint(t, s)
		// The plugin's first turn set the repository up: git hooks, but no
		// Claude Code hooks of the project's own.
		assertNoProjectClaudeHooks(t, s.Dir)
		assertEntireGitHooks(t, s.Dir)

		profile = readPluginProfile(t, configDir, home)
		assertPluginSeen(t, s, profile)
		assert.Equal(t, "plugin", profile["claude_capture"])

		// Through the pinned binary: only the binary global enable pinned tops
		// up its user-level hooks on a visible command, and for a profile that
		// records through the plugin it must leave Claude Code out.
		out := runAsUser(t, s.Dir, bin, harnessEnv, "status", "--json")
		var status struct {
			PluginCapture      []string          `json:"plugin_capture"`
			PluginCaptureState map[string]string `json:"plugin_capture_state"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &status), "parse entire status --json:\n%s", out)
		claude := string(agent.AgentTypeClaudeCode)
		assert.Equal(t, string(agent.PluginCaptureRecording), status.PluginCaptureState[claude], "status --json:\n%s", out)
		assert.Contains(t, status.PluginCapture, claude, "status does not report Claude Code as recorded by the plugin:\n%s", out)
		assertNoClaudeHooks(t, home)
	})
}

// newClaudeHome makes a Claude Code config directory that every prompt of the
// test reuses, so the plugin's presence record has a known profile key.
func newClaudeHome(t *testing.T, s *testutil.RepoState) string {
	t.Helper()
	homed, ok := s.Agent.(agents.HomedAgent)
	require.True(t, ok, "%s has no per-run home", s.Agent.Name())
	home, err := homed.NewHome(s.Dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	return home
}

func assertClaudeCheckpoint(t *testing.T, s *testutil.RepoState) {
	t.Helper()
	testutil.WaitForCheckpoint(t, s, 30*time.Second)
	testutil.AssertCheckpointAdvanced(t, s)
	cpID := testutil.AssertHasCheckpointTrailer(t, s.Dir, "HEAD")
	testutil.AssertCheckpointExists(t, s.Dir, cpID)
	testutil.AssertCheckpointMetadataComplete(t, s.Dir, cpID)
	meta := testutil.WaitForSessionMetadata(t, s.Dir, cpID, 0, 30*time.Second)
	assert.Equal(t, string(agent.AgentTypeClaudeCode), meta.Agent, "checkpoint %s was not recorded for Claude Code", cpID)
}

// assertPluginSeen checks that the plugin's hooks wrote their presence record
// for the profile, with the version of the plugin the run loaded.
func assertPluginSeen(t *testing.T, s *testutil.RepoState, profile map[string]any) {
	t.Helper()
	manifest := readJSONObject(t, filepath.Join(agents.ClaudePluginDir(s.Agent), ".claude-plugin", "plugin.json"))
	assert.Equal(t, manifest["version"], profile["plugin_version"], "presence record: %v", profile)
	assert.NotEmpty(t, profile["last_seen"], "the plugin's hooks never reported in: %v", profile)
}

// readPluginProfile returns the presence record entire keeps in configDir for
// the Claude Code profile home (keyed by its resolved path), or fails.
func readPluginProfile(t *testing.T, configDir, home string) map[string]any {
	t.Helper()
	path := filepath.Join(configDir, "claude-plugin.json")
	record := readJSONObject(t, path)
	profiles, ok := record["profiles"].(map[string]any)
	require.True(t, ok, "%s has no profiles: %v", path, record)
	key := filepath.Clean(home)
	if resolved, err := filepath.EvalSymlinks(key); err == nil {
		key = resolved
	}
	profile, ok := profiles[key].(map[string]any)
	require.True(t, ok, "%s has no profile for %s: %v", path, key, profiles)
	return profile
}

// assertNoClaudeHooks fails when the Claude Code profile home has user-level
// hooks: a profile global enable moved to the plugin must have none, or every
// event would be recorded twice.
func assertNoClaudeHooks(t *testing.T, home string) {
	t.Helper()
	settings := readJSONObject(t, filepath.Join(home, "settings.json"))
	assert.NotContains(t, settings, "hooks", "the Claude profile got user-level hooks beside the plugin")
}

// assertNoProjectClaudeHooks fails when the repository's project settings hold
// Entire Claude Code hooks, which the plugin path must never write. (The
// plugin runner's VerifyRepo checks the same at the end of every test.)
func assertNoProjectClaudeHooks(t *testing.T, dir string) {
	t.Helper()
	hooks, err := agents.ProjectClaudeHooks(dir)
	require.NoError(t, err)
	assert.Empty(t, hooks, "the repository has Entire Claude Code hooks of its own")
}

// assertEntireGitHooks checks that the git hooks a checkpoint depends on are
// Entire's: prepare-commit-msg adds the trailer, post-commit condenses.
func assertEntireGitHooks(t *testing.T, dir string) {
	t.Helper()
	hooksDir := testutil.GitOutput(t, dir, "rev-parse", "--git-path", "hooks")
	if !filepath.IsAbs(hooksDir) {
		hooksDir = filepath.Join(dir, hooksDir)
	}
	for _, name := range []string{"prepare-commit-msg", "post-commit"} {
		data, err := os.ReadFile(filepath.Join(hooksDir, name))
		if assert.NoError(t, err, "git hook %s was not installed", name) {
			assert.Contains(t, string(data), "entire hooks git "+name, "git hook %s is not Entire's", name)
		}
	}
}

// unEnableRepo turns the harness's repository back into one Entire was never
// enabled in: no .entire, no project Claude settings, and none of the git
// hooks `entire enable` installed. Nothing of them is committed yet.
func unEnableRepo(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.RemoveAll(filepath.Join(dir, ".entire")))
	require.NoError(t, os.RemoveAll(filepath.Join(dir, ".claude")))
	hooksDir := filepath.Join(dir, ".git", "hooks")
	entries, err := os.ReadDir(hooksDir)
	require.NoError(t, err)
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".sample") {
			require.NoError(t, os.RemoveAll(filepath.Join(hooksDir, e.Name())))
		}
	}
	status := testutil.GitOutput(t, dir, "status", "--porcelain")
	require.Empty(t, status, "the repository is not clean after undoing entire enable")
}

// installedEntire copies the run's entire binary to a directory global enable
// accepts as an install: it refuses to pin a binary in the temporary directory
// or Go's build cache, which a test build (and a checkout under /tmp) can be.
// The directory is ~/.cache/entire-e2e-bin, from the home directory rather
// than os.UserCacheDir, which on Linux follows the XDG_CACHE_HOME TestMain
// points into the run's artifacts. Copies a killed run left behind are removed
// first.
func installedEntire(t *testing.T) string {
	t.Helper()
	userHome, err := os.UserHomeDir()
	require.NoError(t, err)
	root := filepath.Join(userHome, ".cache", "entire-e2e-bin")
	if tmp, err := filepath.EvalSymlinks(os.TempDir()); err == nil {
		resolved := root
		if r, err := filepath.EvalSymlinks(filepath.Dir(root)); err == nil {
			resolved = filepath.Join(r, filepath.Base(root))
		}
		if rel, err := filepath.Rel(tmp, resolved); err == nil && !strings.HasPrefix(rel, "..") {
			t.Fatalf("%s is under the temporary directory %s, where global enable refuses to pin a binary", root, tmp)
		}
	}
	require.NoError(t, os.MkdirAll(root, 0o755))
	if stale, err := filepath.Glob(filepath.Join(root, "global-*")); err == nil {
		for _, dir := range stale {
			if info, err := os.Stat(dir); err == nil && time.Since(info.ModTime()) > 6*time.Hour {
				_ = os.RemoveAll(dir)
			}
		}
	}
	dir, err := os.MkdirTemp(root, "global-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	src, err := os.Open(entire.BinPath())
	require.NoError(t, err)
	defer src.Close()
	bin := filepath.Join(dir, "entire")
	dst, err := os.OpenFile(bin, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o755)
	require.NoError(t, err)
	_, err = io.Copy(dst, src)
	require.NoError(t, dst.Close())
	require.NoError(t, err)
	return bin
}

// runAsUser runs bin with args in dir as the person at the keyboard would,
// and returns its stdout. It drops the variables entire takes for a sign that
// an agent is running it (review.AgentCallerEnvVars), which make
// `entire enable --global` refuse when the suite itself runs inside an agent,
// and adds extraEnv after the test process's environment.
func runAsUser(t *testing.T, dir, bin string, extraEnv []string, args ...string) string {
	t.Helper()
	markers := review.AgentCallerEnvVars()
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(markers, name)
	})
	env = append(env, extraEnv...)
	cmd := execx.NonInteractive(context.Background(), bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	t.Logf("entire %s:\n%s%s", strings.Join(args, " "), out, stderr.String())
	require.NoError(t, err, "entire %s failed:\n%s%s", strings.Join(args, " "), out, stderr.String())
	return string(out)
}

// keepGlobalLogsAndCheckPrompts keeps the logs of a repository enabled only
// through global enable, which go under the cache directory instead of
// .entire/logs, with the test's artifacts, and is the suite's prompt guard
// (testutil's failIfPrompted) for them.
func keepGlobalLogsAndCheckPrompts(t *testing.T, s *testutil.RepoState, logsRoot string) {
	t.Helper()
	_ = filepath.WalkDir(logsRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil //nolint:nilerr // best-effort walk of the log tree
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil //nolint:nilerr // best-effort walk of the log tree
		}
		rel, _ := filepath.Rel(logsRoot, path)
		dst := filepath.Join(s.ArtifactDir, "global-entire-logs", rel)
		if os.MkdirAll(filepath.Dir(dst), 0o755) == nil {
			_ = os.WriteFile(dst, data, 0o644)
		}
		for line := range strings.Lines(string(data)) {
			if strings.Contains(line, strategy.CommitLinkingPromptLogMsg) || strings.Contains(line, strategy.CheckpointPushQuestionLogMsg) {
				t.Errorf("a git hook prompted an agent (%s): %s", rel, strings.TrimSpace(line))
			}
		}
		return nil
	})
}

func readJSONObject(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var obj map[string]any
	require.NoError(t, json.Unmarshal(data, &obj), "parse %s:\n%s", path, data)
	return obj
}

func writeJSONObject(t *testing.T, path string, obj map[string]any) {
	t.Helper()
	data, err := json.Marshal(obj)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o644))
}
